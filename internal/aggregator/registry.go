// Package aggregator implements the central service that per-host agents
// push their status to: a trust-on-first-contact enrollment/approval flow,
// and read-only endpoints for Homepage widgets.
package aggregator

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"update-detector/internal/checker"
	"update-detector/internal/notifier"
)

type Status string

const (
	StatusPending  Status = "pending"
	StatusApproved Status = "approved"
	StatusRejected Status = "rejected"
)

// AgentRecord is one agent's registry entry. TokenHash is a sha256 digest —
// the plaintext token is never stored here.
type AgentRecord struct {
	ID         string          `json:"id"`
	Hostname   string          `json:"hostname"`
	TokenHash  string          `json:"token_hash"`
	Status     Status          `json:"status"`
	FirstSeen  time.Time       `json:"first_seen"`
	LastSeen   time.Time       `json:"last_seen,omitempty"`
	LastReport *checker.Status `json:"last_report,omitempty"`
	// LastRemoteAddr is the peer IP the agent last contacted us from
	// (enroll, report, or stream connect) -- shown on /admin so an
	// operator can tell where each host is reaching us from (LAN,
	// tailnet, ...). Empty for records written before this field
	// existed, until that host next checks in.
	LastRemoteAddr string `json:"last_remote_addr,omitempty"`
	// NotifyDown is whether the PresenceWatcher sends offline/recovery
	// alerts for this host. True by default (set on Enroll, migrated on
	// Load for records written before this field existed) — toggling it
	// off in /admin only silences that host's down/up messages, never
	// update or apply-result notifications (those have their own
	// toggles below).
	NotifyDown bool `json:"notify_down"`
	// NotifyUpdates is whether update-available/status-change alerts
	// fire for this host: the aggregator's per-host diff message (own
	// bot hosts) and the agent's own Telegram message (everyone else —
	// the agent reads the desired state from the report response, same
	// channel as CVEEnabled). True by default (set on Enroll, migrated
	// on Load like NotifyDown).
	NotifyUpdates bool `json:"notify_updates"`
	// NotifyResults is whether apply/self-update/recheck outcome
	// messages fire for this host. True by default (set on Enroll,
	// migrated on Load like NotifyDown).
	NotifyResults bool `json:"notify_results"`
	// CVEEnabled is whether CVE/vulnerability detection is turned on for
	// this host. False by default (opt-in). The agent reads the desired
	// state from the report response and enables/disables its CVE scan
	// accordingly, so the toggle takes effect on the next check cycle
	// without restarting the agent.
	CVEEnabled bool `json:"cve_enabled"`
	// MutedUntil, when non-nil, temporarily suppresses the same alerts
	// until that time (the /admin "mute for" control) — after which
	// alerts resume on their own. Only meaningful while NotifyDown is
	// true; toggling NotifyDown off clears it, toggling on clears it.
	// Nil for records written before this field existed (no migration
	// needed: nil already means "no temporary mute").
	MutedUntil *time.Time `json:"muted_until,omitempty"`
}

// NotifyMode classifies this record's offline-alert state for the admin
// page's segmented control: "on", "snooze" (a temporary mute that hasn't
// expired yet), or "off".
func (r AgentRecord) NotifyMode(now time.Time) string {
	if !r.NotifyDown {
		return "off"
	}
	if r.MutedUntil != nil && now.Before(*r.MutedUntil) {
		return "snooze"
	}
	return "on"
}

// NotifyDownEffective reports whether offline/recovery alerts currently
// fire for this record: the master switch, minus a temporary mute that
// hasn't expired yet. The expiry is evaluated lazily against now, so a
// mute lifts itself without any write — an aggregator restart in the
// middle of a mute just resumes the same evaluation.
func (r AgentRecord) NotifyDownEffective(now time.Time) bool {
	if !r.NotifyDown {
		return false
	}
	if r.MutedUntil != nil && now.Before(*r.MutedUntil) {
		return false
	}
	return true
}

// NotifyKindEnabled reports whether a notification of the given kind
// currently fires for this record, per the host's /admin toggles.
// Presence defers to NotifyDownEffective (master switch + snooze);
// fleet summaries and test messages are never per-host gated. An empty
// kind is an update alert from a caller that predates kinds.
func (r AgentRecord) NotifyKindEnabled(kind notifier.Kind, now time.Time) bool {
	switch kind {
	case notifier.KindPresence:
		return r.NotifyDownEffective(now)
	case notifier.KindResult:
		return r.NotifyResults
	case notifier.KindFleet, notifier.KindTest:
		return true
	default: // KindUpdate and ""
		return r.NotifyUpdates
	}
}

var ErrNotFound = errors.New("agent not found")

// Registry holds every known agent in memory, guarded by a mutex, and
// rewrites the whole backing file atomically on every mutation. No database
// — appropriate for a fleet of a handful to dozens of hosts.
type Registry struct {
	mu     sync.RWMutex
	path   string
	agents map[string]*AgentRecord
}

func NewRegistry(path string) *Registry {
	return &Registry{path: path, agents: map[string]*AgentRecord{}}
}

// Load reads the backing file if it exists. Safe to call once at startup;
// a missing file just means an empty registry.
func (r *Registry) Load() error {
	data, err := os.ReadFile(r.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("registry: reading %s: %w", r.path, err)
	}
	var agents map[string]*AgentRecord
	if err := json.Unmarshal(data, &agents); err != nil {
		return fmt.Errorf("registry: parsing %s: %w", r.path, err)
	}
	// Records written before NotifyDown/NotifyUpdates/NotifyResults
	// existed have no such keys (unmarshal to false) but must keep the
	// old behavior — alert. Detect this with a second pass over the
	// raw JSON rather than pointer fields, so the in-memory type stays
	// plain bools.
	var raw map[string]map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("registry: parsing %s: %w", r.path, err)
	}
	for id, rec := range agents {
		if _, ok := raw[id]["notify_down"]; !ok {
			rec.NotifyDown = true
		}
		if _, ok := raw[id]["notify_updates"]; !ok {
			rec.NotifyUpdates = true
		}
		if _, ok := raw[id]["notify_results"]; !ok {
			rec.NotifyResults = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.agents = agents
	return nil
}

// saveLocked persists the registry; callers must hold r.mu for writing.
func (r *Registry) saveLocked() error {
	data, err := json.MarshalIndent(r.agents, "", "  ")
	if err != nil {
		return fmt.Errorf("registry: encoding: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return fmt.Errorf("registry: creating directory for %s: %w", r.path, err)
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("registry: writing %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, r.path); err != nil {
		return fmt.Errorf("registry: renaming %s to %s: %w", tmp, r.path, err)
	}
	return nil
}

// EnrollOutcome tells the HTTP handler which response to send.
type EnrollOutcome int

const (
	EnrollCreatedPending EnrollOutcome = iota
	EnrollAlreadyKnown
	EnrollConflict
)

// Enroll registers a new agent as pending, or — if the id is already
// known — confirms the token matches (idempotent re-announce) or reports a
// conflict if it doesn't (a different token claiming an existing id).
func (r *Registry) Enroll(id, hostname, token string) (EnrollOutcome, Status, error) {
	hash := hashToken(token)

	r.mu.Lock()
	defer r.mu.Unlock()

	existing, ok := r.agents[id]
	if !ok {
		rec := &AgentRecord{
			ID:            id,
			Hostname:      hostname,
			TokenHash:     hash,
			Status:        StatusPending,
			FirstSeen:     time.Now(),
			NotifyDown:    true,
			NotifyUpdates: true,
			NotifyResults: true,
		}
		r.agents[id] = rec
		if err := r.saveLocked(); err != nil {
			return EnrollCreatedPending, StatusPending, err
		}
		return EnrollCreatedPending, StatusPending, nil
	}

	if !tokensMatch(hash, existing.TokenHash) {
		return EnrollConflict, "", nil
	}

	existing.Hostname = hostname
	if err := r.saveLocked(); err != nil {
		return EnrollAlreadyKnown, existing.Status, err
	}
	return EnrollAlreadyKnown, existing.Status, nil
}

// ReportOutcome tells the HTTP handler which response to send.
type ReportOutcome int

const (
	ReportUnknownAgent ReportOutcome = iota
	ReportUnauthorized
	ReportNotApproved
	ReportAccepted
)

// Report records status as id's latest report, if id is a known, approved
// agent presenting the correct token.
func (r *Registry) Report(id, token string, status checker.Status) (ReportOutcome, error) {
	hash := hashToken(token)

	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.agents[id]
	if !ok {
		return ReportUnknownAgent, nil
	}
	if !tokensMatch(hash, rec.TokenHash) {
		return ReportUnauthorized, nil
	}
	if rec.Status != StatusApproved {
		return ReportNotApproved, nil
	}

	rec.LastSeen = time.Now()
	statusCopy := status
	rec.LastReport = &statusCopy
	if err := r.saveLocked(); err != nil {
		return ReportAccepted, err
	}
	return ReportAccepted, nil
}

// AuthOutcome mirrors ReportOutcome for endpoints that need the same
// agent_id+token trust check /report uses, but don't mutate the registry
// (the companion stream and result endpoints).
type AuthOutcome int

const (
	AuthUnknownAgent AuthOutcome = iota
	AuthUnauthorized
	AuthNotApproved
	AuthOK
)

// Authenticate checks id+token against the registry without mutating
// anything.
func (r *Registry) Authenticate(id, token string) (AgentRecord, AuthOutcome) {
	hash := hashToken(token)

	r.mu.RLock()
	defer r.mu.RUnlock()

	rec, ok := r.agents[id]
	if !ok {
		return AgentRecord{}, AuthUnknownAgent
	}
	if !tokensMatch(hash, rec.TokenHash) {
		return AgentRecord{}, AuthUnauthorized
	}
	if rec.Status != StatusApproved {
		return *rec, AuthNotApproved
	}
	return *rec, AuthOK
}

// SetStatus transitions an existing agent's approval status (approve,
// reject, or revoke-by-rejecting an already-approved agent).
func (r *Registry) SetStatus(id string, status Status) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.agents[id]
	if !ok {
		return ErrNotFound
	}
	rec.Status = status
	return r.saveLocked()
}

// Forget permanently removes id from the registry -- unlike SetStatus,
// there's no way back short of the agent re-enrolling from scratch
// (which starts it over as pending). Intended for rejected/pending
// entries an operator wants gone rather than just parked; works
// regardless of an entry's current status, since deleting bookkeeping
// carries none of the "is this host currently live" risk that removing
// an approved, actively-connected host's *service* would.
func (r *Registry) Forget(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.agents[id]; !ok {
		return ErrNotFound
	}
	delete(r.agents, id)
	return r.saveLocked()
}

// SetNotifyDown toggles whether this host's offline/recovery alerts
// fire (see PresenceWatcher). Disabling clears any temporary mute;
// enabling clears it too, so the checkbox is always an explicit,
// indefinite choice. Persists like every other mutation.
func (r *Registry) SetNotifyDown(id string, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.agents[id]
	if !ok {
		return ErrNotFound
	}
	rec.NotifyDown = enabled
	rec.MutedUntil = nil
	return r.saveLocked()
}

// SetCVEEnabled toggles CVE/vulnerability detection for this host.
// Persists like every other mutation. The agent reads the desired state
// from the report response and applies it on the next check cycle.
func (r *Registry) SetCVEEnabled(id string, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.agents[id]
	if !ok {
		return ErrNotFound
	}
	rec.CVEEnabled = enabled
	return r.saveLocked()
}

// SetNotifyUpdates toggles update-available/status-change alerts for
// this host (see AgentRecord.NotifyUpdates). Persists like every other
// mutation; the agent picks the desired state up from its next report
// response.
func (r *Registry) SetNotifyUpdates(id string, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.agents[id]
	if !ok {
		return ErrNotFound
	}
	rec.NotifyUpdates = enabled
	return r.saveLocked()
}

// SetNotifyResults toggles apply/self-update/recheck outcome messages
// for this host (see AgentRecord.NotifyResults). Persists like every
// other mutation.
func (r *Registry) SetNotifyResults(id string, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.agents[id]
	if !ok {
		return ErrNotFound
	}
	rec.NotifyResults = enabled
	return r.saveLocked()
}

// SetMutedUntil temporarily suppresses this host's offline/recovery
// alerts until the given time (nil clears the mute). Implies the master
// switch stays on: a temporary mute replaces an indefinite one, so after
// the expiry alerts resume without further action.
func (r *Registry) SetMutedUntil(id string, until *time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.agents[id]
	if !ok {
		return ErrNotFound
	}
	rec.NotifyDown = true
	rec.MutedUntil = until
	return r.saveLocked()
}

// NoteContact records addr as id's most recent peer address. Callers
// must only pass addresses from requests that already passed the token
// check (enroll, report, stream connect) -- this performs none itself.
// Persists like every other mutation.
func (r *Registry) NoteContact(id, addr string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.agents[id]
	if !ok {
		return ErrNotFound
	}
	rec.LastRemoteAddr = addr
	return r.saveLocked()
}

// Get returns a snapshot of one agent by id.
func (r *Registry) Get(id string) (AgentRecord, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec, ok := r.agents[id]
	if !ok {
		return AgentRecord{}, false
	}
	return *rec, true
}

// List returns a snapshot of every agent, sorted by hostname.
func (r *Registry) List() []AgentRecord {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]AgentRecord, 0, len(r.agents))
	for _, rec := range r.agents {
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hostname < out[j].Hostname })
	return out
}

// FindApprovedByHostname returns the most-recently-seen approved agent
// claiming hostname, if any.
func (r *Registry) FindApprovedByHostname(hostname string) (AgentRecord, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var best *AgentRecord
	for _, rec := range r.agents {
		if rec.Status != StatusApproved || rec.Hostname != hostname {
			continue
		}
		if best == nil || rec.LastSeen.After(best.LastSeen) {
			best = rec
		}
	}
	if best == nil {
		return AgentRecord{}, false
	}
	return *best, true
}
