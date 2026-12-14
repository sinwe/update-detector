package aggregator

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"update-detector/internal/checker"
	"update-detector/internal/notifier"
)

// presenceCheckInterval is how often the PresenceWatcher re-evaluates
// every approved host's connectivity. One minute keeps the worst-case
// detection lag at ~1m past OFFLINE_ALERT_AFTER without waking up often
// enough to matter for a fleet of dozens of hosts.
const presenceCheckInterval = time.Minute

// presenceState is one agent's debounced connectivity as the watcher
// last left it.
type presenceState struct {
	// online is whether the agent had any live stream (agent or
	// companion -- same definition as the admin page's own Host offline
	// badge) at the last check.
	online bool
	// offlineSince is when the current uninterrupted disconnected
	// stretch started. Zero while online.
	offlineSince time.Time
	// alerted is whether an offline alert was already sent for the
	// current stretch -- guards both repeat alerts and a recovery
	// message for a flap that never alerted in the first place.
	alerted bool
}

// PresenceWatcher notifies (Telegram today, via notifyMgr) when an
// approved host's agent *and* companion are both disconnected -- the
// same condition the admin page renders as Host offline -- and again
// when it comes back. A host must stay continuously disconnected for
// offlineAfter before the first alert fires, so a companion restart,
// an aggregator restart (which empties the in-memory hub for the whole
// fleet at once), or any other brief flap stays silent.
//
// Deliberately polling, not event-driven off CompanionHub.Connect /
// Disconnect: those are per-connection hot paths, and debouncing needs
// a timer per host either way. Polling hub.Connected keeps this
// entirely out of the stream lifecycle.
//
// Each host can additionally opt out via its own NotifyDown registry
// flag (the /admin toggle), or snooze until MutedUntil (the "mute for"
// control) — either only suppresses this watcher's offline/recovery
// messages, never apply-result notifications.
//
// All state is in-memory only (same trade-off CompanionHub and
// OutputHub already accept): an aggregator restart resets every host
// to "assumed online," so a host that was already down before the
// restart gets a fresh offlineAfter grace period rather than an
// immediate alert.
type PresenceWatcher struct {
	registry     *Registry
	hub          *CompanionHub
	notifyMgr    *notifier.Manager
	offlineAfter time.Duration

	// alerts, when non-nil, is the live fleet-wide switch + grace period
	// (/admin editable, persisted by AlertStore). It is re-read every
	// round: flipping the switch or changing the grace applies within a
	// minute with no restart. Nil keeps the legacy env-only behavior.
	alerts *AlertStore

	// hostNotify, when set (see SetHostNotifier), routes each event
	// through the per-host/fleet-wide choice instead of straight to
	// notifyMgr. Nil keeps the legacy behavior for tests.
	hostNotify HostNotifier

	// audit, when set (see SetAuditLog), records every observed
	// online/offline transition -- including silenced, snoozed and
	// sub-grace ones that send nothing. Nil disables recording.
	audit *AuditLog

	mu     sync.Mutex
	states map[string]*presenceState

	// now is time.Now by default, swappable in tests to advance the
	// clock without sleeping through the debounce.
	now func() time.Time
}

func NewPresenceWatcher(registry *Registry, hub *CompanionHub, notifyMgr *notifier.Manager, offlineAfter time.Duration, alerts *AlertStore) *PresenceWatcher {
	return &PresenceWatcher{
		registry:     registry,
		hub:          hub,
		notifyMgr:    notifyMgr,
		offlineAfter: offlineAfter,
		alerts:       alerts,
		states:       map[string]*presenceState{},
		now:          time.Now,
	}
}

// Run evaluates every approved host every presenceCheckInterval until
// ctx is done. Callers must only start it when offlineAfter > 0 (see
// OFFLINE_ALERT_AFTER); checkOnce double-guards that anyway.
func (w *PresenceWatcher) Run(ctx context.Context) {
	ticker := time.NewTicker(presenceCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.checkOnce(ctx)
		}
	}
}

// checkOnce reconciles one poll round: exactly one alert per offline
// stretch (after the effective grace period of continuous disconnection),
// exactly one recovery per alerted stretch, silence otherwise. The grace
// period and master switch come from the AlertStore when one is attached
// (re-read every round — /admin edits apply without a restart) and fall
// back to the constructor's env value otherwise. Tracking continues while
// the fleet switch is off so re-enabling alerts on the next round for a
// still-down host instead of restarting its debounce.
func (w *PresenceWatcher) checkOnce(ctx context.Context) {
	after := w.offlineAfter
	alertsOn := true
	if w.alerts != nil {
		settings := w.alerts.Get()
		alertsOn = settings.Enabled
		if d, ok := settings.AfterDuration(); ok {
			after = d
		}
	}
	if after <= 0 {
		return
	}
	now := w.now()

	w.mu.Lock()
	defer w.mu.Unlock()

	seen := map[string]struct{}{}
	for _, rec := range w.registry.List() {
		if rec.Status != StatusApproved {
			continue
		}
		// Never reported (no LastSeen): a freshly approved host that
		// hasn't checked in yet, not a host that went down. Its
		// first report starts the clock like any other transition
		// to online.
		if rec.LastSeen.IsZero() {
			continue
		}
		seen[rec.ID] = struct{}{}

		st, ok := w.states[rec.ID]
		if !ok {
			st = &presenceState{online: true}
			w.states[rec.ID] = st
		}

		if w.hub.Connected(rec.ID) {
			if !st.online {
				// Reconnect closing a disconnected stretch: audit it
				// whether or not a recovery message fires, with the
				// reason when it doesn't.
				notified := st.alerted && alertsOn && rec.NotifyDownEffective(now)
				reason := ""
				if !notified {
					reason = presenceSilenceReason(rec, alertsOn, now, st.alerted)
				}
				log.Printf("presence: %s reconnected (was unreachable since %s)", rec.Hostname, st.offlineSince.Format(time.RFC3339))
				w.recordAudit(rec, now, AuditOnline, notified, reason)
			}
			if st.alerted && alertsOn && rec.NotifyDownEffective(now) {
				w.send(ctx, rec, "is back online",
					fmt.Sprintf("reachable again (was unreachable since %s)", st.offlineSince.Format(time.RFC3339)))
			}
			st.online = true
			st.offlineSince = time.Time{}
			st.alerted = false
			continue
		}

		if st.online {
			st.online = false
			st.offlineSince = now
			log.Printf("presence: %s disconnected (last seen %s)", rec.Hostname, rec.LastSeen.Format(time.RFC3339))
			w.recordAudit(rec, now, AuditOffline, false,
				fmt.Sprintf("last seen %s", rec.LastSeen.Format(time.RFC3339)))
		}
		// A muted host still advances offlineSince above (so unmuting a
		// still-down host alerts on the next round instead of restarting
		// the debounce), but neither fires while muted nor marks the
		// stretch alerted. MutedUntil is evaluated against this round's
		// clock, so a temporary mute lifts itself the moment it expires.
		if !st.alerted && alertsOn && rec.NotifyDownEffective(now) && !st.offlineSince.IsZero() && now.Sub(st.offlineSince) >= after {
			w.send(ctx, rec, "went offline",
				fmt.Sprintf("no agent or companion connected (last seen %s) — powered off?", rec.LastSeen.Format(time.RFC3339)))
			st.alerted = true
			w.recordAudit(rec, now, AuditOfflineAlert, true, "")
		}
	}

	// Drop state for agents that are gone (forgotten) or no longer
	// approved, so a re-enrolled host with a recycled... (ids are
	// never recycled, but a rejected-then-approved host shouldn't
	// inherit a stale offlineSince either -- rejection already
	// removed it here).
	for id := range w.states {
		if _, ok := seen[id]; !ok {
			delete(w.states, id)
		}
	}
}

// send fans one presence event out. The last known report (if any)
// rides along as Status so future notifiers can include it; Brief
// keeps the update-specific trailer out of what's purely a
// connectivity message.
func (w *PresenceWatcher) send(ctx context.Context, rec AgentRecord, title, change string) {
	var status checker.Status
	if rec.LastReport != nil {
		status = *rec.LastReport
	}
	log.Printf("presence: %s %s", rec.Hostname, title)
	ev := notifier.Event{
		Hostname: rec.Hostname,
		Kind:     notifier.KindPresence,
		Title:    title,
		Status:   status,
		Changes:  []string{change},
		Brief:    true,
	}
	// Per-host bots win over the fleet-wide one, and a host with neither
	// still logs above. Only fall through to notifyMgr when nothing
	// per-host is wired (tests, or a server that never set a store).
	if w.hostNotify != nil {
		w.hostNotify.NotifyHost(ctx, rec, ev)
		return
	}
	if w.notifyMgr == nil {
		return
	}
	w.notifyMgr.Send(ctx, ev)
}

// SetHostNotifier routes presence alerts through the per-host/fleet-wide
// choice. Must be called before Run to avoid racing the watcher's own
// reads.
func (w *PresenceWatcher) SetHostNotifier(h HostNotifier) {
	w.hostNotify = h
}

// SetAuditLog attaches the presence audit trail. Must be called before
// Run to avoid racing the watcher's own reads.
func (w *PresenceWatcher) SetAuditLog(l *AuditLog) {
	w.audit = l
}

// recordAudit appends one transition to the audit log, if one is
// attached. Called with w.mu held; AuditLog has its own mutex and
// never calls back, so the lock order is safe.
func (w *PresenceWatcher) recordAudit(rec AgentRecord, now time.Time, event string, notified bool, reason string) {
	if w.audit == nil {
		return
	}
	w.audit.Record(AuditEvent{
		Time:     now,
		AgentID:  rec.ID,
		Hostname: rec.Hostname,
		Event:    event,
		Notified: notified,
		Reason:   reason,
	})
}

// presenceSilenceReason explains, for the audit log, why a closing
// stretch produced no (further) notification. alerted distinguishes
// "the offline alert fired but the recovery was suppressed" from "no
// alert ever fired".
func presenceSilenceReason(rec AgentRecord, alertsOn bool, now time.Time, alerted bool) string {
	switch {
	case !alertsOn:
		return "fleet alert switch off"
	case !rec.NotifyDown:
		return "offline alerts off for this host"
	case rec.MutedUntil != nil && now.Before(*rec.MutedUntil):
		return fmt.Sprintf("snoozed until %s", rec.MutedUntil.Format(time.RFC3339))
	case !alerted:
		return "recovered within grace period"
	default:
		return ""
	}
}
