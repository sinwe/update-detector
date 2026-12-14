package aggregator

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"update-detector/internal/checker"
	"update-detector/internal/notifier"
	"update-detector/internal/selfupdate"
	"update-detector/internal/version"
	"update-detector/openapi"
)

type Server struct {
	// shutdownCtx is the process's own top-level lifetime context (see
	// cmd/update-aggregator/main.go's run) -- deliberately not just
	// relying on each request's own r.Context(), which is *not*
	// cancelled by http.Server.Shutdown() alone (a well-known net/http
	// gotcha: Shutdown waits for in-flight handlers to return on their
	// own, it doesn't signal them to). Without this, every open
	// /companion/stream connection (agent or companion) sits blocked in
	// its select loop through Shutdown's own grace period and only
	// actually gets closed once the old process calls os.Exit -- meaning
	// a plain restart (e.g. self-update) leaves every connected
	// agent/companion waiting several extra, unnecessary seconds before
	// they even notice the disconnect and start reconnecting. Confirmed
	// as a real (if bounded) slow-reconnect symptom in practice.
	shutdownCtx context.Context
	registry    *Registry
	hub         *CompanionHub
	notifyMgr   *notifier.Manager
	// adminApplySecret gates POST /admin/agents/{id}/apply. Empty means the
	// endpoint is disabled (501) -- this higher-stakes capability is
	// opt-in, unlike the rest of /admin which trusts the network path.
	adminApplySecret string
	// adminWhoIs, when non-nil, gates every /admin route behind a Tailscale
	// identity (ADMIN_AUTH=tailscale): the caller's address must resolve to
	// a tailnet user via tailscaled's whois API. adminTrustedProxies lists
	// the peers whose forwarded-IP headers are honored. Nil keeps the
	// historical behavior of trusting the network path. See
	// SetAdminTailscaleAuth.
	adminWhoIs          TailscaleWhoIs
	adminTrustedProxies []netip.Prefix
	// adminTrustHeaders selects the header-based variant instead: identity
	// comes from X-Auth-* headers forwarded by wz-auth through nginx, again
	// only from adminTrustedProxies peers, and again tailscale-only. See
	// SetAdminWZAuthHeaders.
	adminTrustHeaders bool
	// selfUpdate is nil when self-update version checking is disabled
	// (or, in tests, simply not exercised) -- every read of it must be
	// nil-checked, never assumed non-nil.
	selfUpdate *selfupdate.Client
	// outputHub fans a companion's live action output out to browser
	// subscribers -- never nil (unlike selfUpdate, every server has one).
	outputHub *OutputHub
	adminHub  *AdminHub
	mux       *http.ServeMux
	// offlineAlertAfter + notifyChannels describe the fleet-wide offline
	// alert setup for the admin page's status strip (see SetAlertInfo).
	// Zero values render as off, which is also what tests get by default.
	offlineAlertAfter time.Duration
	notifyChannels    []string
	// alerts, when non-nil, is the live fleet-wide switch + grace period
	// (see AlertStore). The strip, the per-host dimming, and the watcher
	// all read it; nil keeps the env-only behavior (tests).
	alerts *AlertStore
	// notifyStore, when non-nil, holds per-host Telegram targets (see
	// NotifyStore) — the /admin/notifications page edits it and NotifyHost
	// consults it before falling back to notifyMgr. Nil means every host
	// uses the fleet-wide bot, exactly as before.
	notifyStore *NotifyStore
	// auditLog, when non-nil, is the presence audit trail the
	// PresenceWatcher records into; /admin/audit renders it. Nil
	// renders an empty page (tests, or a server that never set one).
	auditLog *AuditLog
	// silentActions holds action IDs triggered by the fleet ("update all")
	// buttons, whose per-host Telegram notifications are suppressed in
	// favor of a single consolidated notification sent at trigger time.
	silentActions map[string]struct{}
	silentMu      sync.Mutex
	// newTelegram builds the notifier for one token/chat pair. Swappable
	// so tests can assert delivery without touching the network.
	newTelegram func(botToken, chatID string) notifier.Notifier
}

func NewServer(shutdownCtx context.Context, registry *Registry, hub *CompanionHub, notifyMgr *notifier.Manager, adminApplySecret string, selfUpdate *selfupdate.Client, outputHub *OutputHub) *Server {
	return NewServerWithAdminHub(shutdownCtx, registry, hub, notifyMgr, adminApplySecret, selfUpdate, outputHub, NewAdminHub())
}

func NewServerWithAdminHub(shutdownCtx context.Context, registry *Registry, hub *CompanionHub, notifyMgr *notifier.Manager, adminApplySecret string, selfUpdate *selfupdate.Client, outputHub *OutputHub, adminHub *AdminHub) *Server {
	s := &Server{
		shutdownCtx:      shutdownCtx,
		registry:         registry,
		hub:              hub,
		notifyMgr:        notifyMgr,
		adminApplySecret: adminApplySecret,
		selfUpdate:       selfUpdate,
		outputHub:        outputHub,
		adminHub:         adminHub,
		silentActions:    map[string]struct{}{},
		mux:              http.NewServeMux(),
		newTelegram: func(botToken, chatID string) notifier.Notifier {
			return notifier.NewTelegram(botToken, chatID)
		},
	}
	s.mux.HandleFunc("/", s.handleRoot)
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("/enroll", s.handleEnroll)
	s.mux.HandleFunc("/report", s.handleReport)
	s.mux.HandleFunc("/companion/stream", s.handleCompanionStream)
	s.mux.HandleFunc("/companion/result", s.handleCompanionResult)
	s.mux.HandleFunc("/companion/output", s.handleCompanionOutput)
	s.mux.HandleFunc("/companion/status", s.handleCompanionStatus)
	s.mux.HandleFunc("/admin", s.handleAdmin)
	s.mux.HandleFunc("/admin/events", s.handleAdminEvents)
	s.mux.HandleFunc("/admin/self-update-channel", s.handleAdminSelfUpdateChannel)
	s.mux.HandleFunc("/admin/self-update-all", s.handleAdminSelfUpdateAll)
	s.mux.HandleFunc("/admin/alert-settings", s.handleAdminAlertSettings)
	s.mux.HandleFunc("/admin/notifications", s.handleAdminNotifications)
	s.mux.HandleFunc("/admin/audit", s.handleAdminAudit)
	s.mux.HandleFunc("/admin/agents/", s.handleAdminAction)
	s.mux.HandleFunc("/widgets/summary", s.handleWidgetSummary)
	s.mux.HandleFunc("/widgets/hosts", s.handleWidgetHosts)
	s.mux.HandleFunc("/widgets/hosts/", s.handleWidgetHost)
	s.mux.HandleFunc("/widgets/packages", s.handleWidgetPackages)
	s.mux.HandleFunc("/openapi.yaml", s.handleOpenAPISpec)
	return s
}

func (s *Server) Handler() http.Handler {
	if s.adminWhoIs == nil && !s.adminTrustHeaders {
		return s.mux
	}
	// Gate the whole /admin surface in one place (rather than wrapping each
	// registration) so a future /admin route can't be added ungated.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/") {
			s.adminOnly(s.mux).ServeHTTP(w, r)
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

// SetAlertInfo tells the admin page how to describe fleet-wide offline
// alerts: after how long down they fire, and through which channels.
// Called once at startup (see cmd/update-aggregator/main.go); the zero
// value renders as off, which is also what test servers get by default.
func (s *Server) SetAlertInfo(after time.Duration, channels []string) {
	s.offlineAlertAfter = after
	s.notifyChannels = channels
}

// alertState resolves the effective fleet-wide alert setup: the store's
// live values when attached, else the env-seeded constructor values.
func (s *Server) alertState() (enabled bool, after time.Duration) {
	after = s.offlineAlertAfter
	enabled = after > 0
	if s.alerts != nil {
		st := s.alerts.Get()
		enabled = st.Enabled
		if d, ok := st.AfterDuration(); ok {
			after = d
		}
	}
	return enabled, after
}

// alertSummary renders the admin page's fleet-wide offline-alert strip
// in plain words: whether alerts can fire at all, through what, and
// after how long down. Four states: nothing configured, switched off,
// env-disabled (no store, e.g. tests), or live.
func (s *Server) alertSummary() (state, detail string) {
	enabled, after := s.alertState()
	if len(s.notifyChannels) == 0 {
		return "Not configured", "set TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID to enable"
	}
	if !enabled {
		if s.alerts != nil {
			return "Off", "fleet switch is off"
		}
		return "Off", "OFFLINE_ALERT_AFTER=0"
	}
	return "On", fmt.Sprintf("via %s · after %s down",
		strings.Join(s.notifyChannels, ", "), formatAlertAfter(after))
}

// alertsLive reports whether an offline alert could actually fire right
// now — channels configured, switch on, usable grace. The admin page
// dims per-host notify blocks when this is false.
func (s *Server) alertsLive() bool {
	if len(s.notifyChannels) == 0 {
		return false
	}
	enabled, after := s.alertState()
	return enabled && after > 0
}

// alertControls resolves the global control row's current values: the
// switch position and the grace select's selected option. The stored raw
// string is preferred over re-formatting so the select keeps matching
// exactly ("5m", not "5m0s").
func (s *Server) alertControls() (enabled bool, after string) {
	enabled, afterDur := s.alertState()
	after = formatAlertAfter(afterDur)
	if s.alerts != nil {
		if raw := s.alerts.Get().After; raw != "" {
			if d, err := time.ParseDuration(raw); err == nil && d >= alertAfterMin && d <= alertAfterMax {
				after = raw
			}
		}
	}
	return enabled, after
}

type alertSettingsRequest struct {
	Enabled *bool   `json:"enabled,omitempty"`
	After   *string `json:"after,omitempty"`
}

type alertSettingsResponse struct {
	Enabled bool   `json:"enabled"`
	After   string `json:"after"`
}

// handleAdminAlertSettings reads (GET) or updates (POST) the fleet-wide
// offline-alert switch + grace period. POSTs are partial: whichever of
// enabled/after is present applies, so the page's switch and grace select
// can share one endpoint. The grace must parse as a Go duration within
// [1m, 24h]. Same trust as the rest of /admin: no secret (it can't change
// anything on a host). Changes persist across restarts and reach the
// watcher within a minute — no restart needed.
func (s *Server) handleAdminAlertSettings(w http.ResponseWriter, r *http.Request) {
	if s.alerts == nil {
		http.Error(w, "alert settings unavailable", http.StatusNotImplemented)
		return
	}
	if r.Method == http.MethodGet {
		st := s.alerts.Get()
		writeJSON(w, http.StatusOK, alertSettingsResponse{Enabled: st.Enabled, After: st.After})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req alertSettingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Enabled == nil && req.After == nil {
		http.Error(w, "enabled and/or after are required", http.StatusBadRequest)
		return
	}
	cur := s.alerts.Get()
	enabled := cur.Enabled
	after := cur.After
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	if req.After != nil {
		d, err := time.ParseDuration(*req.After)
		if err != nil || d < alertAfterMin || d > alertAfterMax {
			http.Error(w, "after must be a duration between 1m and 24h", http.StatusBadRequest)
			return
		}
		after = *req.After
	}
	candidate := AlertSettings{Enabled: enabled, After: after}
	if _, ok := candidate.AfterDuration(); !ok {
		// The stored file drifted out of range (hand-edited) while only
		// the switch is being flipped — reset the grace to default
		// rather than 500ing a legitimate request.
		after = formatAlertAfter(defaultAlertAfter)
	}
	if err := s.alerts.Set(enabled, after); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.adminHub.Notify()
	writeJSON(w, http.StatusOK, alertSettingsResponse{Enabled: enabled, After: after})
}

// SetAlertStore attaches the live fleet-wide alert settings (see
// AlertStore). Called once at startup alongside SetAlertInfo.
func (s *Server) SetAlertStore(store *AlertStore) {
	s.alerts = store
}

// formatAlertAfter renders a debounce like 5m or 36h without Go's
// unavoidably precise String() ("5m0s", "36h0m0s") — this only ever
// feeds a human status line, never a decision.
func formatAlertAfter(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// handleHealthz mirrors the agent's own GET /healthz
// (internal/httpserver/server.go) -- this is what the admin page's
// Jenkins-style banner polls after triggering a self-update of the
// aggregator itself, to know when it's actually back up and confirm
// which version it's now running (not just "got any response," since a
// stale response during the restart window shouldn't look like success).
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version.Version})
}

type enrollRequest struct {
	AgentID  string `json:"agent_id"`
	Hostname string `json:"hostname"`
	Token    string `json:"token"`
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req enrollRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.AgentID == "" || req.Hostname == "" || req.Token == "" {
		http.Error(w, "agent_id, hostname, and token are required", http.StatusBadRequest)
		return
	}

	outcome, status, err := s.registry.Enroll(req.AgentID, req.Hostname, req.Token)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if outcome == EnrollConflict {
		http.Error(w, "agent_id already registered with a different token", http.StatusConflict)
		return
	}
	if err := s.registry.NoteContact(req.AgentID, clientIP(r)); err != nil {
		log.Printf("aggregator: recording contact address for %s: %v", req.AgentID, err)
	}
	if outcome == EnrollCreatedPending {
		s.adminHub.Notify()
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": string(status)})
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	agentID := r.Header.Get("X-Agent-ID")
	token := bearerToken(r)
	if agentID == "" || token == "" {
		http.Error(w, "missing X-Agent-ID or Authorization: Bearer token", http.StatusUnauthorized)
		return
	}

	var status checker.Status
	if err := json.NewDecoder(r.Body).Decode(&status); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// Read the previous report before Report() overwrites it -- the diff
	// for per-host update alerts needs both sides.
	prevRec, hadPrev := s.registry.Get(agentID)
	var previous *checker.Status
	// Only a genuinely older report counts as "previous": an agent
	// retrying the same report (identical CheckedAt) must not be diffed
	// against itself, which would be a no-op anyway, and a replayed stale
	// report must not become the baseline.
	if hadPrev && prevRec.LastReport != nil && prevRec.LastReport.CheckedAt.Before(status.CheckedAt) {
		previous = prevRec.LastReport
	}

	outcome, err := s.registry.Report(agentID, token, status)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	switch outcome {
	case ReportUnknownAgent:
		http.Error(w, "unknown agent", http.StatusUnauthorized)
	case ReportUnauthorized:
		http.Error(w, "invalid token", http.StatusUnauthorized)
	case ReportNotApproved:
		http.Error(w, "agent not approved", http.StatusForbidden)
	default:
		if err := s.registry.NoteContact(agentID, clientIP(r)); err != nil {
			log.Printf("aggregator: recording contact address for %s: %v", agentID, err)
		}
		s.adminHub.Notify()
		// Per-host update alerts, if this host has its own bot (see
		// maybeNotifyUpdate) -- the diff runs off the request path.
		if rec, ok := s.registry.Get(agentID); ok {
			s.maybeNotifyUpdate(rec, previous, status)
		}
		cveEnabled := false
		notifyUpdates := true
		if rec, ok := s.registry.Get(agentID); ok {
			cveEnabled = rec.CVEEnabled
			notifyUpdates = rec.NotifyUpdates
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":         "accepted",
			"cve_enabled":    cveEnabled,
			"notify_updates": notifyUpdates,
		})
	}
}

// clientIP returns the peer IP for r with the port stripped. Deliberately
// RemoteAddr only -- there is no reverse proxy in front of this service
// to trust an X-Forwarded-For from, and honoring a client-controlled
// header would let anyone spoof the address shown on /admin.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// authenticateCompanion applies the same X-Agent-ID/Bearer-token trust
// check /report uses to a companion transport endpoint (stream or result),
// writing an appropriate error response and returning ok=false if it
// fails.
func (s *Server) authenticateCompanion(w http.ResponseWriter, r *http.Request) (AgentRecord, bool) {
	agentID := r.Header.Get("X-Agent-ID")
	token := bearerToken(r)
	if agentID == "" || token == "" {
		http.Error(w, "missing X-Agent-ID or Authorization: Bearer token", http.StatusUnauthorized)
		return AgentRecord{}, false
	}
	rec, outcome := s.registry.Authenticate(agentID, token)
	switch outcome {
	case AuthUnknownAgent, AuthUnauthorized:
		http.Error(w, "invalid agent_id or token", http.StatusUnauthorized)
		return AgentRecord{}, false
	case AuthNotApproved:
		http.Error(w, "agent not approved", http.StatusForbidden)
		return AgentRecord{}, false
	}
	return rec, true
}

// handleCompanionStream is the SSE endpoint a host-native companion (or,
// when no companion is running, the agent itself) holds open long-term:
// one Action at a time, pushed down whenever an admin triggers an action
// for this agent. Plain HTTP/1.1, not HTTP/2, to avoid TLS/ALPN complexity
// for what's meant to run over a private network.
func (s *Server) handleCompanionStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rec, ok := s.authenticateCompanion(w, r)
	if !ok {
		return
	}

	// hub.Connect must be called -- and its result checked -- before any
	// header is written: a status code can't be un-written once sent, and
	// a rejected connect (companion already holds this agent's slot, and
	// this request is from the lower-priority agent) needs to come back
	// as a plain 409, never an SSE upgrade.
	kind := ParseClientKind(r.Header.Get("X-Client-Kind"))
	result := s.hub.Connect(rec.ID, kind, r.Header.Get("X-Companion-Version"))
	if !result.Accepted {
		http.Error(w, "superseded: a companion is already connected for this agent", http.StatusConflict)
		return
	}
	if err := s.registry.NoteContact(rec.ID, clientIP(r)); err != nil {
		log.Printf("aggregator: recording contact address for %s: %v", rec.ID, err)
	}
	// Connect/Disconnect change what the admin page's "connected"/"offline"
	// badges show for this agent, independently of any registry mutation
	// (enroll/report/approve) -- without notifying here too, a reconnect
	// (e.g. every agent/companion in the fleet, right after an aggregator
	// restart) was invisible until something else happened to trigger a
	// reload, or the operator refreshed manually.
	s.adminHub.Notify()
	defer func() {
		s.hub.Disconnect(rec.ID, result.Ch)
		s.adminHub.Notify()
	}()
	// Only meaningful for a real companion (see SetAggregatorPresent) --
	// an agent-only connection has never run the aggregator-colocation
	// check at all, so a missing/unparseable header here (including one
	// from an older companion binary that predates this header entirely)
	// defaults to false, same "hide rather than show incorrectly" posture
	// as AggregatorPresent's own zero value.
	if kind == KindCompanion {
		present, _ := strconv.ParseBool(r.Header.Get("X-Aggregator-Present"))
		s.hub.SetAggregatorPresent(rec.ID, present)
		agentPresent, _ := strconv.ParseBool(r.Header.Get("X-Agent-Present"))
		s.hub.SetAgentPresent(rec.ID, agentPresent)
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCtx.Done():
			// See shutdownCtx's own doc comment: without this, this
			// handler would sit blocked here through the entire process
			// shutdown, needlessly delaying how soon the connected
			// agent/companion notices and starts reconnecting.
			return
		case <-result.Superseded:
			// A companion just connected and preempted this (necessarily
			// agent-kind) stream -- one last distinguishing frame so the
			// client knows not to hot-loop reconnecting, then tear down.
			io.WriteString(w, "event: superseded\ndata: {}\n\n")
			flusher.Flush()
			return
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case action := <-result.Ch:
			payload, err := json.Marshal(action)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

type companionResultRequest struct {
	ActionID string `json:"action_id"`
	Success  bool   `json:"success"`
	Message  string `json:"message,omitempty"`
	Staged   bool   `json:"staged,omitempty"`
}

// handleCompanionResult records the outcome of a previously pushed Action
// and, if a notifier is configured, alerts on it (e.g. "update applied on
// web01").
func (s *Server) handleCompanionResult(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rec, ok := s.authenticateCompanion(w, r)
	if !ok {
		return
	}

	var req companionResultRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.ActionID == "" {
		http.Error(w, "action_id is required", http.StatusBadRequest)
		return
	}

	s.hub.RecordResult(rec.ID, ActionResult{
		ActionID:    req.ActionID,
		Success:     req.Success,
		Message:     req.Message,
		CompletedAt: time.Now(),
		Staged:      req.Staged,
	})
	s.outputHub.End(rec.ID, req.ActionID, EventDone, req.Staged)

	// When the companion reports a staged self-update (downloaded .exe.new
	// but can't swap because stopping itself would kill the process),
	// auto-push ActionCompleteCompanionSwap to the agent on the same host
	// so it can stop the companion, swap the binary, and restart it.
	if req.Staged && req.Success {
		swapAction := Action{
			ID:        newActionID(),
			Type:      ActionCompleteCompanionSwap,
			CreatedAt: time.Now(),
		}
		if err := s.hub.Push(rec.ID, swapAction); err != nil {
			log.Printf("handleCompanionResult: failed to push ActionCompleteCompanionSwap for %s: %v", rec.ID, err)
		} else {
			s.beginAgentOutput(rec.ID, swapAction.ID)
		}
	}

	actionType, known := s.hub.PendingType(rec.ID, req.ActionID)
	// Suppress per-host notifications for actions triggered by the
	// fleet ("update all") buttons -- those get a single consolidated
	// notification at trigger time instead of one per host. NotifyHost
	// applies the host's NotifyResults toggle and own-bot preference.
	if !s.isSilentAction(req.ActionID) {
		s.NotifyHost(r.Context(), rec, resultEvent(rec, actionType, known, req.Success, req.Message))
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
}

// resultEvent turns a completed action into a notifier event. The action
// type comes from the hub's in-flight record (see PendingType) rather than
// the result payload, so older agents/companions that only report an
// action ID still get the right wording.
//
// Deliberately Brief, with no Status attached: rec.LastReport is the last
// *reported* status, which can predate the action by hours. A recheck on
// the companion path is fire-and-forget -- its result lands before the new
// report does -- so echoing the old counts (a "12 upgradable" that had
// really been 24) is worse than omitting them. The next regular change
// alert carries accurate numbers.
func resultEvent(rec AgentRecord, actionType ActionType, known, success bool, detail string) notifier.Event {
	ev := notifier.Event{
		Hostname: rec.Hostname,
		Kind:     notifier.KindResult,
		Title:    resultTitle(actionType, known, success),
		Brief:    true,
	}
	if detail != "" {
		ev.Changes = []string{detail}
	}
	return ev
}

// resultTitle names what actually happened. Any successful action used to
// be announced as "update applied", which mislabelled rechecks (their
// message really says "recheck triggered") and failed actions.
func resultTitle(t ActionType, known, success bool) string {
	if !known {
		// A result can arrive after an aggregator restart, which drops
		// the in-memory pending maps -- fall back to the old wording.
		if success {
			return "update applied"
		}
		return "update failed"
	}
	if t == ActionRecheck {
		if success {
			return "recheck"
		}
		return "recheck failed"
	}
	if !success {
		return "update failed"
	}
	switch t {
	case ActionPackages:
		return "package update applied"
	case ActionSelfUpdate:
		return "self-update applied"
	case ActionCompleteCompanionSwap:
		return "companion update applied"
	default:
		return "update applied"
	}
}

type companionOutputFrame struct {
	ActionID string `json:"action_id"`
	Line     string `json:"line"`
}

// handleCompanionOutput receives a companion's live action output as it's
// produced: one newline-delimited JSON {"action_id","line"} frame per
// output line, POSTed with a chunked (streaming) request body held open
// for the entire lifetime of that action (see
// internal/companion/outputstream.go). Fans each line out to any browser
// subscribers via outputHub.Publish. However this request body ends --
// cleanly, once the action's own final result already arrived via
// handleCompanionResult, or abruptly, e.g. the companion process was
// killed mid-action while self-updating itself -- outputHub.End's own
// compare-and-clear decides which of those two actually gets reported to
// subscribers; see OutputHub.End.
func (s *Server) handleCompanionOutput(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rec, ok := s.authenticateCompanion(w, r)
	if !ok {
		return
	}

	actionID := r.URL.Query().Get("action_id")
	if actionID == "" {
		http.Error(w, "action_id is required", http.StatusBadRequest)
		return
	}
	// Defense in depth, not just a UI nicety: a stream for an action this
	// agent doesn't currently have in flight (stale retry, mismatched ID)
	// must not be allowed to publish anything. IsPending, not Pending --
	// this agent's own recheck (agentPending) and a companion's own apply
	// (pending) can be in flight at the same time, each with its own
	// actionID, and both need to check out correctly here.
	if !s.hub.IsPending(rec.ID, actionID) {
		http.Error(w, "action_id does not match this agent's in-flight action", http.StatusConflict)
		return
	}

	// Begin already happened when the action was pushed (handleAdminApply
	// et al.) -- uniformly, whether or not this stream ever actually
	// arrives, so an old companion that predates output streaming
	// entirely still resolves to a correct "done" via
	// handleCompanionResult instead of a live pane that never closes.
	defer s.outputHub.End(rec.ID, actionID, EventDisconnected, false)

	scanner := bufio.NewScanner(r.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		var frame companionOutputFrame
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			continue
		}
		if frame.ActionID != actionID {
			continue
		}
		s.outputHub.Publish(rec.ID, actionID, frame.Line)
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
}

// handleCompanionStatus returns the companion's own agent's merged status
// from the aggregator. This lets the companion access the full merged view
// (packages from agent + any supplementary data) rather than just the
// agent's local /status.
func (s *Server) handleCompanionStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rec, ok := s.authenticateCompanion(w, r)
	if !ok {
		return
	}
	if rec.LastReport == nil {
		http.Error(w, "no report yet", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, rec.LastReport)
}

// handleAdminEvents is the SSE endpoint the admin page holds open to get
// push events. Two event shapes flow through it: "registry" means
// "something changed -- reload" (enroll/report/approve, friend/foe
// presence), while "action" carries {agent_id, action_id} for an action
// now in flight whose push source was outside the page (Telegram
// apply-all button, apply API, self-update, another tab) -- openLiveOutput
// in templates.go opens that host's live console instead of reloading.
// Mirrors handleAdminOutputStream's shape (flusher, heartbeat,
// context-done) but subscribes to adminHub.
func (s *Server) handleAdminEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch, cancel := s.adminHub.Subscribe()
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream")
	// Defense in depth for reverse proxies (the updater.winar.to vhost
	// already sets proxy_buffering off for this server): nginx and friends
	// buffer proxy responses by default, which would hold SSE frames back
	// until a buffer fills or the connection ends -- the browser would
	// then only ever see pushes via its fallback polling instead of the
	// immediate push this endpoint exists for.
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCtx.Done():
			return
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ch_event := <-ch:
			if err := writeAdminEvent(w, ch_event); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// writeAdminEvent writes one SSE frame on the admin events stream, in the
// exact shape a browser's EventSource listeners expect (see
// connectAdminStream in templates.go): "event: registry" (empty JSON body)
// means reload; "event: action" carries {agent_id, action_id} for an
// action now in flight, handled by opening that host's live console.
// Split from handleAdminEvents so the frame format is unit-testable.
func writeAdminEvent(w io.Writer, ev adminEvent) error {
	switch ev.Kind {
	case adminEventAction:
		data, err := json.Marshal(struct {
			AgentID  string `json:"agent_id"`
			ActionID string `json:"action_id"`
		}{ev.AgentID, ev.ActionID})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "event: action\ndata: %s\n\n", data)
		return err
	default:
		_, err := io.WriteString(w, "event: registry\ndata: {}\n\n")
		return err
	}
}

// handleAdminOutputStream is the SSE endpoint a browser holds open to
// watch one agent's live action output -- mirrors handleCompanionStream's
// exact shape (flusher, heartbeat, context-done) but subscribes to
// outputHub instead of pushing Actions.
func (s *Server) handleAdminOutputStream(w http.ResponseWriter, r *http.Request, id string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	backlog, ch, cancel := s.outputHub.Subscribe(id)
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream")
	// Same proxy-buffering rationale as handleAdminEvents: this console
	// stream must reach the browser as lines happen, not whenever a proxy
	// buffer happens to fill.
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// Replay whatever was already published for the currently in-flight
	// action before forwarding anything live -- see OutputHub.Subscribe.
	// A reconnecting browser (e.g. a page refresh mid-recheck/apply) gets
	// caught up first instead of just missing everything before it
	// (re)connected.
	for _, line := range backlog {
		if err := writeOutputEvent(w, string(EventLine), id, line, false); err != nil {
			return
		}
	}
	flusher.Flush()

	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCtx.Done():
			// See shutdownCtx's own doc comment on Server.
			return
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case event := <-ch:
			if err := writeOutputEvent(w, string(event.Kind), event.ActionID, event.Line, event.Staged); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// writeOutputEvent writes one SSE frame in the exact shape a browser's
// EventSource listener expects (see openLiveOutput in templates.go).
// Shared by handleAdminOutputStream's backlog replay and its live-forward
// loop so a replayed line is byte-identical to a live one -- the browser
// must not be able to tell the difference. staged is only meaningful on
// a "done" event -- see outputEvent.Staged's own doc comment.
func writeOutputEvent(w io.Writer, kind, actionID, line string, staged bool) error {
	payload, err := json.Marshal(struct {
		ActionID string `json:"action_id"`
		Line     string `json:"line,omitempty"`
		Staged   bool   `json:"staged,omitempty"`
	}{ActionID: actionID, Line: line, Staged: staged})
	if err != nil {
		return nil // malformed payload is skipped, not fatal to the stream
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, payload)
	return err
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data := adminPageData{AggregatorVersion: version.Version}
	if id, ok := adminIdentityFromContext(r.Context()); ok {
		data.AdminUser = id.Email
	}
	data.AlertState, data.AlertDetail = s.alertSummary()
	data.AlertsLive = s.alertsLive()
	data.AlertEnabled, data.AlertAfter = s.alertControls()
	if s.selfUpdate != nil {
		data.SelfUpdateConfigured = true
		data.SelfUpdateChannel = s.selfUpdate.Channel()
		if latest, _, ok := s.selfUpdate.Latest(); ok {
			data.LatestVersion = latest
			if cmp, err := version.Compare(latest, version.Version); err == nil && (cmp > 0 || outOfChannel(version.Version, data.SelfUpdateChannel)) {
				data.AggregatorUpdateAvailable = true
			}
		}
	}
	for _, rec := range s.registry.List() {
		v := toAgentView(rec, s.hub, data.LatestVersion, data.SelfUpdateChannel)
		switch rec.Status {
		case StatusPending:
			data.Pending = append(data.Pending, v)
		case StatusApproved:
			data.Approved = append(data.Approved, v)
		case StatusRejected:
			data.Rejected = append(data.Rejected, v)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := renderAdminPage(w, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// handleAdminAction serves POST /admin/agents/{id}/approve, .../reject,
// and .../forget, among others, plus (the one GET among otherwise
// all-POST actions here) /admin/agents/{id}/output/stream.
// Revoking an approved agent reuses reject — there's no separate state for it.
// forget, unlike approve/reject, isn't a status transition -- it deletes
// the registry entry outright, so a rejected (or stale pending) host can
// actually be cleared instead of parked in that section forever.
func (s *Server) handleAdminAction(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/admin/agents/")
	parts := strings.Split(trimmed, "/")

	// Peeled off before the POST-only gate below, since this one's a GET
	// -- everything else this function dispatches to is POST-only.
	if r.Method == http.MethodGet && len(parts) == 3 && parts[1] == "output" && parts[2] == "stream" {
		s.handleAdminOutputStream(w, r, parts[0])
		return
	}
	if r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "version" {
		s.handleAdminAgentVersion(w, r, parts[0])
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if len(parts) != 2 {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	id, action := parts[0], parts[1]

	if action == "apply" {
		s.handleAdminApply(w, r, id)
		return
	}
	if action == "recheck" {
		s.handleAdminRecheck(w, r, id)
		return
	}
	if action == "notify-down" {
		s.handleAdminNotifyDown(w, r, id)
		return
	}
	if action == "notify-updates" {
		s.handleAdminNotifyPref(w, r, id, "notify_updates", s.registry.SetNotifyUpdates)
		return
	}
	if action == "notify-results" {
		s.handleAdminNotifyPref(w, r, id, "notify_results", s.registry.SetNotifyResults)
		return
	}
	if action == "self-update" {
		s.handleAdminSelfUpdate(w, r, id)
		return
	}
	if action == "cve-enabled" {
		s.handleAdminCVEEnabled(w, r, id)
		return
	}
	if action == "forget" {
		if err := s.registry.Forget(id); err != nil {
			if err == ErrNotFound {
				http.Error(w, "agent not found", http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}

	var status Status
	switch action {
	case "approve":
		status = StatusApproved
	case "reject":
		status = StatusRejected
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}

	if err := s.registry.SetStatus(id, status); err != nil {
		if err == ErrNotFound {
			http.Error(w, "agent not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.adminHub.Notify()

	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

type applyRequest struct {
	Type     ActionType `json:"type"`
	Packages []string   `json:"packages,omitempty"`
}

// handleAdminApply is the human-triggered counterpart to the companion's
// SSE stream: it pushes an upgrade Action down to a connected companion.
// Fails closed (501) until ADMIN_APPLY_SHARED_SECRET is configured, so this
// higher-stakes capability is opt-in rather than on by default. Works with
// no reverse-proxy setup at all by default -- the admin page's own JS
// prompts for this secret once and remembers it client-side, sending it
// as this same header. If a reverse proxy (e.g. Authentik) fronts this
// endpoint instead and injects the header itself, that works too; either
// way the secret is checked here independently, so a compromised proxy or
// network path alone must not be enough to trigger an apply.
func (s *Server) handleAdminApply(w http.ResponseWriter, r *http.Request, id string) {
	if s.adminApplySecret == "" {
		http.Error(w, "apply is disabled: ADMIN_APPLY_SHARED_SECRET is not configured", http.StatusNotImplemented)
		return
	}
	presented := r.Header.Get("X-Admin-Apply-Secret")
	if presented == "" || subtle.ConstantTimeCompare([]byte(presented), []byte(s.adminApplySecret)) != 1 {
		http.Error(w, "invalid or missing X-Admin-Apply-Secret", http.StatusForbidden)
		return
	}

	var req applyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	actionID, _, err := s.PushApply(id, req.Type, req.Packages)
	switch {
	case errors.Is(err, ErrAgentNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, ErrInvalidAction):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"action_id": actionID})
	}
}

// Sentinel errors PushApply returns so each caller can map them onto its
// own protocol (HTTP status codes here, an alert popup in telegrambot).
var (
	// ErrAgentNotFound means the id isn't a known, approved agent.
	ErrAgentNotFound = errors.New("agent not found or not approved")
	// ErrInvalidAction means the request names an action type this
	// endpoint doesn't accept (notably ActionRecheck, which deliberately
	// has its own no-secret-required endpoint -- handleAdminRecheck).
	ErrInvalidAction = errors.New("invalid action")
)

// PushApply validates and pushes an upgrade action down to a connected
// companion, returning the new action's ID and the host's display name.
//
// This is the shared core of the secret-gated HTTP endpoint and the
// Telegram "apply all updates" button (see cmd/update-aggregator): the
// Telegram path is authenticated by the bot (configured chat plus an
// optional user allowlist) rather than the shared secret, so it must not
// be able to skip any of the checks here.
func (s *Server) PushApply(id string, t ActionType, packages []string) (actionID, hostname string, err error) {
	rec, ok := s.registry.Get(id)
	if !ok || rec.Status != StatusApproved {
		return "", "", ErrAgentNotFound
	}

	switch t {
	case ActionPackages, ActionUpgrade, ActionFullUpgrade:
	default:
		return "", "", fmt.Errorf("%w: type must be one of: packages, upgrade, full-upgrade", ErrInvalidAction)
	}
	if t == ActionPackages && len(packages) == 0 {
		return "", "", fmt.Errorf("%w: packages must be non-empty for type=packages", ErrInvalidAction)
	}

	action := Action{
		ID:        newActionID(),
		Type:      t,
		Packages:  packages,
		CreatedAt: time.Now(),
	}
	if err := s.hub.Push(id, action); err != nil {
		return "", "", err
	}
	s.beginAgentOutput(id, action.ID)

	return action.ID, rec.Hostname, nil
}

// beginAgentOutput marks actionID as agentID's in-flight live output and
// tells every open admin page a new action just started -- including ones
// pushed from outside the browser (Telegram apply-all button, the
// secret-gated apply endpoint, self-updates, another tab): an open page
// can open that host's live console the moment the action is pushed,
// instead of waiting for its next reload to re-derive the pane state.
// Every outputHub.Begin call site goes through this so no push source can
// forget the notification half.
func (s *Server) beginAgentOutput(agentID, actionID string) {
	s.outputHub.Begin(agentID, actionID)
	if s.adminHub != nil {
		s.adminHub.NotifyAction(agentID, actionID)
	}
}

type recheckRequest struct {
	// Verbose, if true, asks the agent to stream the recheck's real shell
	// command output instead of synthetic progress narration -- see
	// Action.Verbose.
	Verbose bool `json:"verbose,omitempty"`
}

// handleAdminRecheck pushes a recheck Action to a connected companion, so
// the agent runs an out-of-band detection cycle instead of waiting for the
// next CHECK_INTERVAL -- e.g. after the admin page's data still looks
// stale a while after a manual apply. Unlike handleAdminApply, this needs
// no shared secret: it can't change anything on the host, only make it
// report what's already true sooner, so it gets the same trust model as
// the rest of /admin (approve/reject/view).
func (s *Server) handleAdminRecheck(w http.ResponseWriter, r *http.Request, id string) {
	rec, ok := s.registry.Get(id)
	if !ok || rec.Status != StatusApproved {
		http.Error(w, "agent not found or not approved", http.StatusNotFound)
		return
	}

	// Best-effort decode: an empty/missing body (e.g. a bare POST with no
	// content) is not an error here, just means verbose=false -- unlike
	// handleAdminApply's request body, which is mandatory (it selects
	// which packages to touch), this one's body is purely an optional
	// preference.
	var req recheckRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}

	action := Action{ID: newActionID(), Type: ActionRecheck, Verbose: req.Verbose, CreatedAt: time.Now()}
	if err := s.hub.Push(id, action); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.beginAgentOutput(id, action.ID)

	writeJSON(w, http.StatusAccepted, map[string]string{"action_id": action.ID})
}

type notifyDownRequest struct {
	Enabled bool `json:"enabled"`
	// MuteFor, when non-empty, is a Go duration string ("8h", "72h")
	// that mutes until now+that instead of toggling off indefinitely.
	// Only valid together with enabled=false; capped at maxMuteFor.
	MuteFor string `json:"mute_for,omitempty"`
}

// maxMuteFor caps a temporary mute at 30 days — beyond that, turn the
// master switch off instead of pretending a month-long snooze is temporary.
const maxMuteFor = 720 * time.Hour

// handleAdminNotifyDown toggles one host's offline/recovery alerts (the
// PresenceWatcher's "went offline"/"is back online" messages), or snoozes
// them for a duration after which they resume on their own. Same trust
// model as the rest of /admin (approve/reject/recheck): no shared secret,
// since it can't change anything on a host — unlike apply/self-update,
// which stay secret-gated.
func (s *Server) handleAdminNotifyDown(w http.ResponseWriter, r *http.Request, id string) {
	var req notifyDownRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
	}

	if req.Enabled && req.MuteFor != "" {
		http.Error(w, "mute_for is only valid with enabled=false", http.StatusBadRequest)
		return
	}

	if !req.Enabled && req.MuteFor != "" {
		dur, err := time.ParseDuration(req.MuteFor)
		if err != nil || dur <= 0 || dur > maxMuteFor {
			http.Error(w, "mute_for must be a positive duration up to 720h", http.StatusBadRequest)
			return
		}
		until := time.Now().Add(dur)
		if err := s.registry.SetMutedUntil(id, &until); err != nil {
			if err == ErrNotFound {
				http.Error(w, "agent not found", http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	} else if err := s.registry.SetNotifyDown(id, req.Enabled); err != nil {
		if err == ErrNotFound {
			http.Error(w, "agent not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.adminHub.Notify()

	rec, _ := s.registry.Get(id)
	resp := map[string]any{"notify_down": rec.NotifyDownEffective(time.Now())}
	if rec.MutedUntil != nil {
		resp["muted_until"] = rec.MutedUntil.Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAdminNotifyPref toggles one host's per-kind notification
// preference (update alerts or apply results; offline/recovery has
// handleAdminNotifyDown above, with its snooze). Same trust model as
// the rest of /admin: no shared secret, since it can't change anything
// on a host. field names the JSON response key, matching the registry
// field; set is the matching Registry setter.
func (s *Server) handleAdminNotifyPref(w http.ResponseWriter, r *http.Request, id, field string, set func(string, bool) error) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := set(id, req.Enabled); err != nil {
		if err == ErrNotFound {
			http.Error(w, "agent not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.adminHub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{field: req.Enabled})
}

type selfUpdateRequest struct {
	Component     string `json:"component"`
	TargetVersion string `json:"target_version"`
	Silent        bool   `json:"silent"`
}

// handleAdminSelfUpdate pushes an ActionSelfUpdate to the companion
// connected for id, asking it to update its own host's agent,
// aggregator (if one happens to be co-located there), or itself to
// TargetVersion. Gated by the same shared secret as handleAdminApply --
// self-update is at least as high-stakes as an apply, since it can
// restart the aggregator process serving this very request.
//
// The dependency-ordering rule lives here, not just in the admin page's
// UI: agent/companion must never be pushed to a version newer than the
// aggregator's own currently-running version.Version, to avoid the exact
// protocol-mismatch confusion a newer agent talking to an older
// aggregator can cause (confirmed live earlier -- a new agent connecting
// to an old aggregator that doesn't know about X-Client-Kind at all just
// gets silently mistreated as a companion). This is the actual trust
// boundary; greying out a button client-side is UX on top of this, not
// a substitute for it.
func (s *Server) handleAdminCVEEnabled(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	// CVE detection is only implemented for Debian/Ubuntu hosts today.
	// Reject the toggle for anything else so an unsupported platform can't
	// end up with CVEEnabled=true (which would never produce results).
	if rec, ok := s.registry.Get(id); ok {
		platform := ""
		if rec.LastReport != nil {
			platform = rec.LastReport.Platform
		}
		if !cveSupportedPlatform(platform) {
			http.Error(w, "CVE detection is not supported on this platform", http.StatusBadRequest)
			return
		}
	}
	if err := s.registry.SetCVEEnabled(id, req.Enabled); err != nil {
		if err == ErrNotFound {
			http.Error(w, "agent not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.adminHub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"cve_enabled": req.Enabled})
}

func (s *Server) handleAdminSelfUpdate(w http.ResponseWriter, r *http.Request, id string) {
	if s.adminApplySecret == "" {
		http.Error(w, "self-update is disabled: ADMIN_APPLY_SHARED_SECRET is not configured", http.StatusNotImplemented)
		return
	}
	presented := r.Header.Get("X-Admin-Apply-Secret")
	if presented == "" || subtle.ConstantTimeCompare([]byte(presented), []byte(s.adminApplySecret)) != 1 {
		http.Error(w, "invalid or missing X-Admin-Apply-Secret", http.StatusForbidden)
		return
	}

	rec, ok := s.registry.Get(id)
	if !ok || rec.Status != StatusApproved {
		http.Error(w, "agent not found or not approved", http.StatusNotFound)
		return
	}

	var req selfUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	switch req.Component {
	case "agent", "aggregator", "companion":
	default:
		http.Error(w, "component must be one of: agent, aggregator, companion", http.StatusBadRequest)
		return
	}
	if req.TargetVersion == "" {
		http.Error(w, "target_version is required", http.StatusBadRequest)
		return
	}

	if req.Component != "aggregator" {
		cmp, err := version.Compare(req.TargetVersion, version.Version)
		if err != nil {
			http.Error(w, fmt.Sprintf("target_version %q: %v", req.TargetVersion, err), http.StatusBadRequest)
			return
		}
		if cmp > 0 {
			http.Error(w, fmt.Sprintf(
				"target_version %s is newer than this aggregator's own version %s -- update the aggregator first",
				req.TargetVersion, version.Version), http.StatusConflict)
			return
		}
	}

	action := Action{
		ID:            newActionID(),
		Type:          ActionSelfUpdate,
		Component:     req.Component,
		TargetVersion: req.TargetVersion,
		CreatedAt:     time.Now(),
	}
	if err := s.hub.Push(id, action); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.beginAgentOutput(id, action.ID)

	writeJSON(w, http.StatusAccepted, map[string]string{"action_id": action.ID})
}

// handleAdminSelfUpdateAll triggers a self-update for every approved host
// whose agent (or companion) version is behind data.LatestVersion, and
// sends a single consolidated notification instead of one per host.
func (s *Server) handleAdminSelfUpdateAll(w http.ResponseWriter, r *http.Request) {
	if s.adminApplySecret == "" {
		http.Error(w, "self-update is disabled: ADMIN_APPLY_SHARED_SECRET is not configured", http.StatusNotImplemented)
		return
	}
	presented := r.Header.Get("X-Admin-Apply-Secret")
	if presented == "" || subtle.ConstantTimeCompare([]byte(presented), []byte(s.adminApplySecret)) != 1 {
		http.Error(w, "invalid or missing X-Admin-Apply-Secret", http.StatusForbidden)
		return
	}
	var req struct {
		Component     string `json:"component"`
		TargetVersion string `json:"target_version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	switch req.Component {
	case "agent", "companion":
	default:
		http.Error(w, "component must be one of: agent, companion", http.StatusBadRequest)
		return
	}
	if req.TargetVersion == "" {
		http.Error(w, "target_version is required", http.StatusBadRequest)
		return
	}
	// Target must not be newer than the aggregator itself.
	cmp, err := version.Compare(req.TargetVersion, version.Version)
	if err != nil {
		http.Error(w, fmt.Sprintf("target_version %q: %v", req.TargetVersion, err), http.StatusBadRequest)
		return
	}
	if cmp > 0 {
		http.Error(w, fmt.Sprintf(
			"target_version %s is newer than this aggregator's own version %s -- update the aggregator first",
			req.TargetVersion, version.Version), http.StatusConflict)
		return
	}

	type triggered struct {
		ID       string `json:"id"`
		ActionID string `json:"action_id"`
	}
	var triggeredList []triggered
	for _, rec := range s.registry.List() {
		if rec.Status != StatusApproved {
			continue
		}
		agentVersion := ""
		companionVersion := ""
		if rec.LastReport != nil {
			agentVersion = rec.LastReport.AgentVersion
			companionVersion = s.hub.CompanionVersion(rec.ID)
		}
		var current string
		if req.Component == "agent" {
			current = agentVersion
		} else {
			current = companionVersion
		}
		channel := "release"
		if s.selfUpdate != nil {
			channel = s.selfUpdate.Channel()
		}
		if !(updateAvailable(req.TargetVersion, current) || outOfChannel(current, channel)) {
			continue
		}
		// Trigger per-host self-update with silent=true so no per-host
		// Telegram fires; the single consolidated notification below covers it.
		action := Action{
			ID:            newActionID(),
			Type:          ActionSelfUpdate,
			Component:     req.Component,
			TargetVersion: req.TargetVersion,
			CreatedAt:     time.Now(),
		}
		if err := s.hub.Push(rec.ID, action); err != nil {
			continue
		}
		s.markSilentAction(action.ID)
		s.beginAgentOutput(rec.ID, action.ID)
		triggeredList = append(triggeredList, triggered{ID: rec.ID, ActionID: action.ID})
	}

	if s.notifyMgr != nil && len(triggeredList) > 0 {
		ev := notifier.Event{
			Kind:    notifier.KindFleet,
			Title:   fmt.Sprintf("fleet self-update: %d %s(s) triggered to %s", len(triggeredList), req.Component, req.TargetVersion),
			Brief:   true,
			Changes: []string{fmt.Sprintf("%d host(s) updating", len(triggeredList))},
		}
		s.notifyMgr.Send(r.Context(), ev)
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"triggered": len(triggeredList),
		"actions":   triggeredList,
	})
}

func (s *Server) markSilentAction(id string) {
	s.silentMu.Lock()
	defer s.silentMu.Unlock()
	s.silentActions[id] = struct{}{}
}

func (s *Server) isSilentAction(id string) bool {
	s.silentMu.Lock()
	defer s.silentMu.Unlock()
	_, ok := s.silentActions[id]
	if ok {
		delete(s.silentActions, id)
	}
	return ok
}

// handleAdminAgentVersion reports id's currently-known agent/companion
// versions and its last report time, straight from the registry/hub --
// polled by the admin page's own JS after an action's live-output stream
// reports "done", instead of blindly reloading. Both an apply's
// out-of-band recheck and a self-update's restart/redeploy return long
// before the *new* agent process has actually finished its own detection
// cycle and reported back in -- for a self-update of "agent"/"companion"
// specifically, AgentVersion/CompanionVersion only change once that
// happens; for a plain package apply, the shrunk upgradable list only
// shows up in that same report. A fixed short delay before reloading
// routinely lands before either arrives, so the admin page polls this
// until LastSeen actually advances (or, for self-update, until the
// version actually matches) rather than guessing.
func (s *Server) handleAdminAgentVersion(w http.ResponseWriter, _ *http.Request, id string) {
	rec, ok := s.registry.Get(id)
	if !ok {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}
	agentVersion := ""
	if rec.LastReport != nil {
		agentVersion = rec.LastReport.AgentVersion
	}
	lastSeen := ""
	if !rec.LastSeen.IsZero() {
		lastSeen = rec.LastSeen.Format(time.RFC3339Nano)
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"agent_version":     agentVersion,
		"companion_version": s.hub.CompanionVersion(id),
		"last_seen":         lastSeen,
	})
}

type selfUpdateChannelRequest struct {
	Channel string `json:"channel"`
}

// handleAdminSelfUpdateChannel switches which release channel
// internal/selfupdate's Latest() considers "available" -- e.g. to test
// a pre-release cut against a live fleet without waiting for a real
// release. Gated by the same shared secret as apply/self-update: it
// can't change anything on a host directly, but it does control which
// "Update available" buttons appear, so it gets the same trust level as
// everything else that shapes what those buttons will do.
func (s *Server) handleAdminSelfUpdateChannel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.selfUpdate == nil {
		http.Error(w, "self-update checking is disabled", http.StatusNotImplemented)
		return
	}
	if s.adminApplySecret == "" {
		http.Error(w, "self-update is disabled: ADMIN_APPLY_SHARED_SECRET is not configured", http.StatusNotImplemented)
		return
	}
	presented := r.Header.Get("X-Admin-Apply-Secret")
	if presented == "" || subtle.ConstantTimeCompare([]byte(presented), []byte(s.adminApplySecret)) != 1 {
		http.Error(w, "invalid or missing X-Admin-Apply-Secret", http.StatusForbidden)
		return
	}

	var req selfUpdateChannelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if err := s.selfUpdate.SetChannel(req.Channel); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Refresh synchronously so the very next GET /admin reflects the new
	// channel right away, instead of waiting for the next
	// SELF_UPDATE_CHECK_INTERVAL tick. A refresh failure here doesn't undo
	// the channel switch -- it just means the operator sees a stale
	// LatestVersion until the next successful refresh, same as any other
	// transient Refresh failure.
	resp := map[string]any{"channel": req.Channel}
	if err := s.selfUpdate.Refresh(r.Context()); err != nil {
		// Also logged server-side, not just returned in the response body --
		// the admin page's JS surfaces this to whoever triggered the switch,
		// but a channel switch made once and never revisited would
		// otherwise leave a stale LatestVersion with no trace anywhere an
		// operator might look afterwards.
		log.Printf("handleAdminSelfUpdateChannel: switched to %q but the immediate refresh failed (stale LatestVersion until the next scheduled check): %v", req.Channel, err)
		resp["refresh_error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

type summaryResponse struct {
	HostsTotal                 int       `json:"hosts_total"`
	HostsReporting             int       `json:"hosts_reporting"`
	HostsOK                    int       `json:"hosts_ok"`
	HostsRebootRequired        int       `json:"hosts_reboot_required"`
	HostsOSUpgradeAvailable    int       `json:"hosts_os_upgrade_available"`
	PackagesUpgradableTotal    int       `json:"packages_upgradable_total"`
	PackagesUpgradableSecurity int       `json:"packages_upgradable_security"`
	HostsCriticalCVEs          int       `json:"hosts_critical_cves"`
	HostsHighCVEs              int       `json:"hosts_high_cves"`
	CVEsCritical               int       `json:"cves_critical"`
	CVEsHigh                   int       `json:"cves_high"`
	GeneratedAt                time.Time `json:"generated_at"`
}

func (s *Server) handleWidgetSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	resp := summaryResponse{GeneratedAt: time.Now()}
	for _, rec := range s.registry.List() {
		if rec.Status != StatusApproved {
			continue
		}
		resp.HostsTotal++
		if rec.LastReport == nil {
			continue
		}
		resp.HostsReporting++
		if rec.LastReport.OK {
			resp.HostsOK++
		}
		if rec.LastReport.RebootRequired {
			resp.HostsRebootRequired++
		}
		if rec.LastReport.OS.UpdateAvailable {
			resp.HostsOSUpgradeAvailable++
		}
		resp.PackagesUpgradableTotal += rec.LastReport.Packages.UpgradableTotal
		resp.PackagesUpgradableSecurity += rec.LastReport.Packages.UpgradableSecurity
		if rec.LastReport.Vulnerabilities.Critical > 0 {
			resp.HostsCriticalCVEs++
		}
		if rec.LastReport.Vulnerabilities.High > 0 {
			resp.HostsHighCVEs++
		}
		resp.CVEsCritical += rec.LastReport.Vulnerabilities.Critical
		resp.CVEsHigh += rec.LastReport.Vulnerabilities.High
	}
	writeJSON(w, http.StatusOK, resp)
}

type hostSummary struct {
	Hostname           string     `json:"hostname"`
	AgentID            string     `json:"agent_id"`
	HasReport          bool       `json:"has_report"`
	OK                 bool       `json:"ok,omitempty"`
	LastSeen           *time.Time `json:"last_seen,omitempty"`
	UpgradableTotal    int        `json:"upgradable_total,omitempty"`
	UpgradableSecurity int        `json:"upgradable_security,omitempty"`
	RebootRequired     bool       `json:"reboot_required,omitempty"`
	OSUpdateAvailable  bool       `json:"os_update_available,omitempty"`
}

func (s *Server) handleWidgetHosts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	out := []hostSummary{}
	for _, rec := range s.registry.List() {
		if rec.Status != StatusApproved {
			continue
		}
		hs := hostSummary{Hostname: rec.Hostname, AgentID: rec.ID}
		if !rec.LastSeen.IsZero() {
			t := rec.LastSeen
			hs.LastSeen = &t
		}
		if rec.LastReport != nil {
			hs.HasReport = true
			hs.OK = rec.LastReport.OK
			hs.UpgradableTotal = rec.LastReport.Packages.UpgradableTotal
			hs.UpgradableSecurity = rec.LastReport.Packages.UpgradableSecurity
			hs.RebootRequired = rec.LastReport.RebootRequired
			hs.OSUpdateAvailable = rec.LastReport.OS.UpdateAvailable
		}
		out = append(out, hs)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleWidgetHost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	hostname := strings.TrimPrefix(r.URL.Path, "/widgets/hosts/")
	if hostname == "" {
		http.Error(w, "hostname required", http.StatusBadRequest)
		return
	}
	rec, ok := s.registry.FindApprovedByHostname(hostname)
	if !ok || rec.LastReport == nil {
		http.Error(w, `{"error":"no report for this host yet"}`, http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, rec.LastReport)
}

type pendingPackage struct {
	Hostname         string `json:"hostname"`
	Name             string `json:"name"`
	CurrentVersion   string `json:"current_version,omitempty"`
	CandidateVersion string `json:"candidate_version"`
	Security         bool   `json:"security,omitempty"`
}

// handleWidgetPackages flattens every approved, reporting agent's pending
// package upgrades into one fleet-wide list, so a single Homepage widget
// (or any other consumer) can show "what needs updating" across every host
// without querying each one individually. ?security=true filters to only
// packages flagged as security updates.
func (s *Server) handleWidgetPackages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	securityOnly := r.URL.Query().Get("security") == "true"

	out := []pendingPackage{}
	for _, rec := range s.registry.List() {
		if rec.Status != StatusApproved || rec.LastReport == nil {
			continue
		}
		for _, u := range rec.LastReport.Packages.Upgrades {
			if securityOnly && !u.Security {
				continue
			}
			out = append(out, pendingPackage{
				Hostname:         rec.Hostname,
				Name:             u.Name,
				CurrentVersion:   u.CurrentVersion,
				CandidateVersion: u.CandidateVersion,
				Security:         u.Security,
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleOpenAPISpec serves the OpenAPI 3.0 spec for this API (openapi/update-aggregator.yaml).
func (s *Server) handleOpenAPISpec(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(openapi.UpdateAggregatorSpec)
}

func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, prefix) {
		return ""
	}
	return strings.TrimPrefix(h, prefix)
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}
