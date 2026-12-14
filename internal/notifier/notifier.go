// Package notifier defines the extension point for alerting channels.
// Telegram is the only implementation today; adding another channel (Slack,
// email, a generic webhook, ...) means implementing the Notifier interface
// and registering it in cmd/update-detector/main.go — nothing else changes.
package notifier

import (
	"context"
	"log"

	"update-detector/internal/checker"
)

// Kind classifies an Event for per-host notification preferences (see
// the aggregator's AgentRecord.NotifyKindEnabled) and the audit log.
// Rendering ignores it -- Title/Brief/Changes still decide what a
// message looks like.
type Kind string

const (
	// KindUpdate is an update-available / status-change alert, from
	// either the agent itself or the aggregator's per-host diff.
	KindUpdate Kind = "update"
	// KindPresence is an offline/recovery alert from the aggregator's
	// PresenceWatcher.
	KindPresence Kind = "presence"
	// KindResult is an apply/self-update/recheck outcome for one host.
	KindResult Kind = "result"
	// KindFleet is a fleet-wide summary (e.g. "update all" triggered);
	// not tied to one host, so per-host preferences never gate it.
	KindFleet Kind = "fleet"
	// KindTest is the /admin/notifications test message; always sent.
	KindTest Kind = "test"
)

// Event describes a meaningful change worth notifying about.
type Event struct {
	Hostname string
	// Kind classifies the event for per-host notification preferences.
	// Empty (callers that predate kinds) is treated as KindUpdate,
	// which is what every such caller sends.
	Kind Kind
	// Title overrides the default "update status changed" headline --
	// used by non-update events (e.g. presence alerts). Empty keeps
	// the default.
	Title    string
	Status   checker.Status
	Previous *checker.Status
	Changes  []string // human-readable, e.g. "3 new package updates available (1 security)"
	// Brief skips the update-specific status trailer (upgradable
	// counts, reboot flag) -- for events like presence alerts where
	// those numbers would be stale at best and misleading at worst.
	// False (the default) renders exactly as before.
	Brief bool

	// ApplyAgentID, when non-empty, identifies the host this event is
	// about so action-capable channels can offer an inline "apply all
	// updates" control. The agent sets it only when it has an
	// aggregator identity for that control to target (see
	// cmd/update-detector/main.go) -- empty (the default) renders a
	// plain, non-interactive message, exactly as before, so presence
	// alerts and apply-result notices are unaffected.
	ApplyAgentID string
}

// Notifier delivers an Event to some external channel.
type Notifier interface {
	Name() string
	Send(ctx context.Context, ev Event) error
}

// Manager fans an Event out to every configured Notifier. A failure in one
// channel is logged, not propagated, so it doesn't block the others.
type Manager struct {
	notifiers []Notifier
}

func NewManager(notifiers ...Notifier) *Manager {
	return &Manager{notifiers: notifiers}
}

// Names returns the configured channels' names ("telegram", ...) for
// status displays like the aggregator's admin page strip. Empty means
// alerts are configured nowhere — events are silently dropped.
func (m *Manager) Names() []string {
	names := make([]string, 0, len(m.notifiers))
	for _, n := range m.notifiers {
		names = append(names, n.Name())
	}
	return names
}

func (m *Manager) Send(ctx context.Context, ev Event) {
	for _, n := range m.notifiers {
		if err := n.Send(ctx, ev); err != nil {
			log.Printf("notifier %s: send failed: %v", n.Name(), err)
		}
	}
}
