package aggregator

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Audit event names recorded by the PresenceWatcher. Every observed
// connectivity transition is recorded whether or not a notification
// fired -- that is the point of the log: a host whose offline alerts
// are silenced still leaves a trail of when it came and went.
const (
	// AuditOffline is the first poll that found the host disconnected.
	AuditOffline = "offline"
	// AuditOfflineAlert is the moment the offline alert actually fired
	// (grace period elapsed, alerts enabled). A stretch with no
	// AuditOfflineAlert entry never notified; the closing AuditOnline
	// entry's Reason says why.
	AuditOfflineAlert = "offline_alert"
	// AuditOnline is the first poll that found the host reconnected,
	// closing a disconnected stretch.
	AuditOnline = "online"
)

// auditMaxEntries caps the retained history. At three entries per
// offline stretch this is hundreds of stretches -- months for a
// homelab fleet -- while keeping the file (and the /admin/audit page)
// small enough to never matter.
const auditMaxEntries = 1000

// AuditEvent is one recorded presence transition.
type AuditEvent struct {
	Time     time.Time `json:"time"`
	AgentID  string    `json:"agent_id"`
	Hostname string    `json:"hostname"`
	// Event is one of AuditOffline, AuditOfflineAlert, AuditOnline.
	Event string `json:"event"`
	// Notified is whether this entry corresponds to a message that was
	// actually sent (the offline alert, or the recovery message).
	Notified bool `json:"notified"`
	// Reason is human detail: last-seen for an offline transition, or
	// why no notification fired ("offline alerts off for this host",
	// "snoozed until ...", "fleet alert switch off", "recovered
	// within grace period").
	Reason string `json:"reason,omitempty"`
}

// AuditLog is an append-only JSONL record of presence transitions,
// kept beside the registry (audit.jsonl). Unlike the registry and
// alert settings, a torn last line (crash mid-append) must not brick
// startup: Load skips unparsable lines with a log warning, and Record
// failures are logged, never propagated -- the audit trail must not be
// able to break alerting.
type AuditLog struct {
	mu      sync.Mutex
	path    string
	entries []AuditEvent
}

func NewAuditLog(path string) *AuditLog {
	return &AuditLog{path: path}
}

// Load reads the backing file if it exists. A missing file just means
// an empty log. Entries beyond the retention cap (a hand-grown file)
// are trimmed from the front.
func (l *AuditLog) Load() error {
	f, err := os.Open(l.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("audit: reading %s: %w", l.path, err)
	}
	defer f.Close()

	var entries []AuditEvent
	skipped := 0
	scanner := bufio.NewScanner(f)
	// Audit lines are short, but don't let a corrupt giant line wedge
	// the scanner at the 64K default.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev AuditEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			skipped++
			continue
		}
		entries = append(entries, ev)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("audit: reading %s: %w", l.path, err)
	}
	if skipped > 0 {
		log.Printf("audit: skipped %d unparsable line(s) in %s", skipped, l.path)
	}
	if len(entries) > auditMaxEntries {
		entries = entries[len(entries)-auditMaxEntries:]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = entries
	return nil
}

// Record appends one event to the log, in memory and on disk. Disk
// failures are logged and swallowed (see the type comment). When the
// retention cap is exceeded the file is rewritten atomically with
// only the retained entries, same temp+rename discipline as the
// registry.
func (l *AuditLog) Record(ev AuditEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, ev)
	if len(l.entries) > auditMaxEntries {
		l.entries = l.entries[len(l.entries)-auditMaxEntries:]
		if err := l.rewriteLocked(); err != nil {
			log.Printf("audit: trimming %s: %v", l.path, err)
		}
		return
	}
	if err := l.appendLocked(ev); err != nil {
		log.Printf("audit: appending to %s: %v", l.path, err)
	}
}

// Entries returns up to limit events, newest first. A non-positive
// limit returns everything retained.
func (l *AuditLog) Entries(limit int) []AuditEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.entries)
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]AuditEvent, 0, n)
	for i := len(l.entries) - 1; i >= len(l.entries)-n; i-- {
		out = append(out, l.entries[i])
	}
	return out
}

func (l *AuditLog) appendLocked(ev AuditEvent) error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	return err
}

func (l *AuditLog) rewriteLocked() error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return err
	}
	tmp := l.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, ev := range l.entries {
		data, err := json.Marshal(ev)
		if err != nil {
			f.Close()
			return err
		}
		if _, err := w.Write(append(data, '\n')); err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, l.path)
}
