package aggregator

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"update-detector/internal/checker"
	"update-detector/internal/notifier"
)

func newTestRegistry(t *testing.T) *Registry {
	return NewRegistry(filepath.Join(t.TempDir(), "registry.json"))
}

func TestNoteContactRecordsAndPersists(t *testing.T) {
	r := newTestRegistry(t)
	if _, _, err := r.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}
	if err := r.NoteContact("agent-1", "192.168.1.99"); err != nil {
		t.Fatalf("NoteContact: %v", err)
	}
	rec, ok := r.Get("agent-1")
	if !ok || rec.LastRemoteAddr != "192.168.1.99" {
		t.Fatalf("got %#v, want LastRemoteAddr 192.168.1.99", rec)
	}
	// Must survive the JSON round-trip like every other mutation.
	r2 := NewRegistry(r.path)
	if err := r2.Load(); err != nil {
		t.Fatal(err)
	}
	rec2, ok := r2.Get("agent-1")
	if !ok || rec2.LastRemoteAddr != "192.168.1.99" {
		t.Fatalf("after reload got %#v, want LastRemoteAddr 192.168.1.99", rec2)
	}
}

func TestNoteContactUnknownAgent(t *testing.T) {
	r := newTestRegistry(t)
	if err := r.NoteContact("nope", "10.0.0.1"); err != ErrNotFound {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestEnrollNewAgentIsPending(t *testing.T) {
	r := newTestRegistry(t)
	outcome, status, err := r.Enroll("agent-1", "web01", "secret-token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != EnrollCreatedPending || status != StatusPending {
		t.Fatalf("got outcome=%v status=%v, want CreatedPending/pending", outcome, status)
	}
}

func TestEnrollIdempotentSameToken(t *testing.T) {
	r := newTestRegistry(t)
	if _, _, err := r.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}
	if err := r.SetStatus("agent-1", StatusApproved); err != nil {
		t.Fatal(err)
	}

	outcome, status, err := r.Enroll("agent-1", "web01-renamed", "secret-token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != EnrollAlreadyKnown || status != StatusApproved {
		t.Fatalf("got outcome=%v status=%v, want AlreadyKnown/approved", outcome, status)
	}

	rec, ok := r.Get("agent-1")
	if !ok || rec.Hostname != "web01-renamed" {
		t.Fatalf("expected hostname to be refreshed, got %#v", rec)
	}
}

func TestEnrollConflictOnDifferentToken(t *testing.T) {
	r := newTestRegistry(t)
	if _, _, err := r.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}

	outcome, _, err := r.Enroll("agent-1", "web01", "a-different-token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != EnrollConflict {
		t.Fatalf("got outcome=%v, want Conflict", outcome)
	}
}

func TestReportRequiresApproval(t *testing.T) {
	r := newTestRegistry(t)
	if _, _, err := r.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}

	outcome, err := r.Report("agent-1", "secret-token", checker.Status{Hostname: "web01"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != ReportNotApproved {
		t.Fatalf("got %v, want ReportNotApproved", outcome)
	}

	if err := r.SetStatus("agent-1", StatusApproved); err != nil {
		t.Fatal(err)
	}

	outcome, err = r.Report("agent-1", "secret-token", checker.Status{Hostname: "web01", OK: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != ReportAccepted {
		t.Fatalf("got %v, want ReportAccepted", outcome)
	}

	rec, ok := r.Get("agent-1")
	if !ok || rec.LastReport == nil || !rec.LastReport.OK {
		t.Fatalf("expected last report to be stored, got %#v", rec)
	}
}

func TestReportRejectsWrongToken(t *testing.T) {
	r := newTestRegistry(t)
	if _, _, err := r.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}
	if err := r.SetStatus("agent-1", StatusApproved); err != nil {
		t.Fatal(err)
	}

	outcome, err := r.Report("agent-1", "wrong-token", checker.Status{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != ReportUnauthorized {
		t.Fatalf("got %v, want ReportUnauthorized", outcome)
	}
}

func TestReportUnknownAgent(t *testing.T) {
	r := newTestRegistry(t)
	outcome, err := r.Report("does-not-exist", "token", checker.Status{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != ReportUnknownAgent {
		t.Fatalf("got %v, want ReportUnknownAgent", outcome)
	}
}

func TestSetStatusNotFound(t *testing.T) {
	r := newTestRegistry(t)
	if err := r.SetStatus("nope", StatusApproved); err != ErrNotFound {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestEnrollDefaultsNotifyDownTrue(t *testing.T) {
	r := newTestRegistry(t)
	if _, _, err := r.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}
	rec, ok := r.Get("agent-1")
	if !ok || !rec.NotifyDown {
		t.Fatalf("expected NotifyDown=true on enroll, got %#v", rec)
	}
}

func TestSetNotifyDownPersistsAcrossLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r1 := NewRegistry(path)
	if _, _, err := r1.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}
	if err := r1.SetNotifyDown("agent-1", false); err != nil {
		t.Fatal(err)
	}
	if err := r1.SetNotifyDown("nope", false); err != ErrNotFound {
		t.Fatalf("got %v, want ErrNotFound", err)
	}

	r2 := NewRegistry(path)
	if err := r2.Load(); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	rec, ok := r2.Get("agent-1")
	if !ok || rec.NotifyDown {
		t.Fatalf("expected NotifyDown=false to survive reload, got %#v", rec)
	}
}

func TestLoadMigratesMissingNotifyDownToTrue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	// Registry file as written before NotifyDown existed: no notify_down key.
	old := `{"agent-1":{"id":"agent-1","hostname":"web01","token_hash":"x","status":"approved","first_seen":"2026-01-01T00:00:00Z"}}`
	// Explicit opt-out must survive the same Load untouched.
	withOptOut := `{"agent-1":{"id":"agent-1","hostname":"web01","token_hash":"x","status":"approved","first_seen":"2026-01-01T00:00:00Z"},"agent-2":{"id":"agent-2","hostname":"web02","token_hash":"y","status":"approved","first_seen":"2026-01-01T00:00:00Z","notify_down":false}}`
	for name, data := range map[string]string{"legacy": old, "mixed": withOptOut} {
		r := NewRegistry(path)
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := r.Load(); err != nil {
			t.Fatalf("%s: Load failed: %v", name, err)
		}
		if rec, _ := r.Get("agent-1"); !rec.NotifyDown {
			t.Fatalf("%s: expected legacy record to migrate to NotifyDown=true, got %#v", name, rec)
		}
		if name == "mixed" {
			if rec, _ := r.Get("agent-2"); rec.NotifyDown {
				t.Fatalf("expected explicit notify_down=false to survive Load, got %#v", rec)
			}
		}
	}
}

func TestForgetRemovesEntryRegardlessOfStatus(t *testing.T) {
	r := newTestRegistry(t)
	if _, _, err := r.Enroll("agent-1", "web01", "token-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.SetStatus("agent-1", StatusRejected); err != nil {
		t.Fatal(err)
	}

	if err := r.Forget("agent-1"); err != nil {
		t.Fatalf("Forget failed: %v", err)
	}
	if _, ok := r.Get("agent-1"); ok {
		t.Fatal("expected agent-1 to be gone after Forget")
	}

	// Re-enrolling afterward starts over as pending, not blocked by the
	// deleted record somehow lingering.
	_, status, err := r.Enroll("agent-1", "web01", "token-1")
	if err != nil {
		t.Fatal(err)
	}
	if status != StatusPending {
		t.Fatalf("got status %v after re-enrolling a forgotten agent, want StatusPending", status)
	}
}

func TestForgetNotFound(t *testing.T) {
	r := newTestRegistry(t)
	if err := r.Forget("nope"); err != ErrNotFound {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestNotifyDownEffective(t *testing.T) {
	now := time.Now()
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)
	for _, tc := range []struct {
		name string
		rec  AgentRecord
		want bool
	}{
		{"on, no mute", AgentRecord{NotifyDown: true}, true},
		{"off, no mute", AgentRecord{NotifyDown: false}, false},
		{"on, mute in future", AgentRecord{NotifyDown: true, MutedUntil: &future}, false},
		{"on, mute expired", AgentRecord{NotifyDown: true, MutedUntil: &past}, true},
		{"off, mute in future", AgentRecord{NotifyDown: false, MutedUntil: &future}, false},
	} {
		if got := tc.rec.NotifyDownEffective(now); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNotifyMode(t *testing.T) {
	now := time.Now()
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)
	for _, tc := range []struct {
		name string
		rec  AgentRecord
		want string
	}{
		{"on", AgentRecord{NotifyDown: true}, "on"},
		{"off", AgentRecord{NotifyDown: false}, "off"},
		{"snooze", AgentRecord{NotifyDown: true, MutedUntil: &future}, "snooze"},
		{"expired snooze reads on", AgentRecord{NotifyDown: true, MutedUntil: &past}, "on"},
		{"off wins over snooze", AgentRecord{NotifyDown: false, MutedUntil: &future}, "off"},
	} {
		if got := tc.rec.NotifyMode(now); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSetMutedUntilPersistsAcrossLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r1 := NewRegistry(path)
	if _, _, err := r1.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(8 * time.Hour).Truncate(time.Second)
	if err := r1.SetMutedUntil("agent-1", &until); err != nil {
		t.Fatal(err)
	}
	if err := r1.SetMutedUntil("nope", &until); err != ErrNotFound {
		t.Fatalf("got %v, want ErrNotFound", err)
	}

	r2 := NewRegistry(path)
	if err := r2.Load(); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	rec, ok := r2.Get("agent-1")
	if !ok || rec.MutedUntil == nil || !rec.MutedUntil.Equal(until) {
		t.Fatalf("expected MutedUntil=%v to survive reload, got %#v", until, rec)
	}
	if !rec.NotifyDown {
		t.Fatalf("expected temporary mute to leave the master switch on, got %#v", rec)
	}

	// Clearing with nil, and toggling off, both drop the mute.
	if err := r2.SetMutedUntil("agent-1", nil); err != nil {
		t.Fatal(err)
	}
	if rec, _ := r2.Get("agent-1"); rec.MutedUntil != nil {
		t.Fatalf("expected nil mute to clear, got %#v", rec)
	}
	if err := r2.SetMutedUntil("agent-1", &until); err != nil {
		t.Fatal(err)
	}
	if err := r2.SetNotifyDown("agent-1", false); err != nil {
		t.Fatal(err)
	}
	if rec, _ := r2.Get("agent-1"); rec.MutedUntil != nil || rec.NotifyDown {
		t.Fatalf("expected toggle-off to clear the mute, got %#v", rec)
	}
}

func TestForgetPersistsAcrossLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r1 := NewRegistry(path)
	if _, _, err := r1.Enroll("agent-1", "web01", "token-1"); err != nil {
		t.Fatal(err)
	}
	if err := r1.Forget("agent-1"); err != nil {
		t.Fatal(err)
	}

	r2 := NewRegistry(path)
	if err := r2.Load(); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if _, ok := r2.Get("agent-1"); ok {
		t.Fatal("expected agent-1 to stay gone after reloading from disk")
	}
}

func TestFindApprovedByHostnamePicksMostRecentlySeen(t *testing.T) {
	r := newTestRegistry(t)
	for _, id := range []string{"agent-1", "agent-2"} {
		if _, _, err := r.Enroll(id, "web01", "token-"+id); err != nil {
			t.Fatal(err)
		}
		if err := r.SetStatus(id, StatusApproved); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := r.Report("agent-1", "token-agent-1", checker.Status{Packages: checker.PackageInfo{UpgradableTotal: 1}}); err != nil {
		t.Fatal(err)
	}
	// FindApprovedByHostname breaks ties via LastSeen.After, strictly --
	// two Report calls back-to-back with no delay can land on the exact
	// same time.Now() value on a platform with coarse timer resolution
	// (confirmed live: Windows' default tick, unlike Linux's much finer
	// one, ties often enough to flip this test's own outcome). This
	// test's actual intent is "the more recently reported one wins," not
	// tie-breaking behavior on a collision, so force a real gap instead.
	time.Sleep(50 * time.Millisecond)
	if _, err := r.Report("agent-2", "token-agent-2", checker.Status{Packages: checker.PackageInfo{UpgradableTotal: 2}}); err != nil {
		t.Fatal(err)
	}

	rec, ok := r.FindApprovedByHostname("web01")
	if !ok {
		t.Fatal("expected to find an approved agent for web01")
	}
	if rec.ID != "agent-2" {
		t.Fatalf("got id %q, want agent-2 (most recently seen)", rec.ID)
	}
}

func TestAuthenticate(t *testing.T) {
	r := newTestRegistry(t)
	if _, _, err := r.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}

	if _, outcome := r.Authenticate("does-not-exist", "secret-token"); outcome != AuthUnknownAgent {
		t.Fatalf("got %v, want AuthUnknownAgent", outcome)
	}
	if _, outcome := r.Authenticate("agent-1", "wrong-token"); outcome != AuthUnauthorized {
		t.Fatalf("got %v, want AuthUnauthorized", outcome)
	}
	if _, outcome := r.Authenticate("agent-1", "secret-token"); outcome != AuthNotApproved {
		t.Fatalf("got %v, want AuthNotApproved before approval", outcome)
	}

	if err := r.SetStatus("agent-1", StatusApproved); err != nil {
		t.Fatal(err)
	}
	rec, outcome := r.Authenticate("agent-1", "secret-token")
	if outcome != AuthOK || rec.ID != "agent-1" {
		t.Fatalf("got rec=%#v outcome=%v, want AuthOK for agent-1", rec, outcome)
	}
}

func TestRegistryPersistsAcrossLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r1 := NewRegistry(path)
	if _, _, err := r1.Enroll("agent-1", "web01", "secret-token"); err != nil {
		t.Fatal(err)
	}
	if err := r1.SetStatus("agent-1", StatusApproved); err != nil {
		t.Fatal(err)
	}

	r2 := NewRegistry(path)
	if err := r2.Load(); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	rec, ok := r2.Get("agent-1")
	if !ok || rec.Status != StatusApproved || rec.Hostname != "web01" {
		t.Fatalf("got %#v, want approved web01 record", rec)
	}
}

func TestLoadMigratesMissingNotifyPrefsToTrue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	// Legacy record: no notify_updates/notify_results keys. agent-2 has
	// explicit opt-outs that must survive untouched.
	data := `{"agent-1":{"id":"agent-1","hostname":"web01","token_hash":"x","status":"approved","first_seen":"2026-01-01T00:00:00Z","notify_down":true},` +
		`"agent-2":{"id":"agent-2","hostname":"web02","token_hash":"y","status":"approved","first_seen":"2026-01-01T00:00:00Z","notify_down":true,"notify_updates":false,"notify_results":false}}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(path)
	if err := r.Load(); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if rec, _ := r.Get("agent-1"); !rec.NotifyUpdates || !rec.NotifyResults {
		t.Fatalf("legacy record must migrate prefs to true, got %#v", rec)
	}
	if rec, _ := r.Get("agent-2"); rec.NotifyUpdates || rec.NotifyResults {
		t.Fatalf("explicit opt-outs must survive Load, got %#v", rec)
	}
}

func TestNotifyKindEnabled(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	muted := now.Add(time.Hour)
	base := AgentRecord{NotifyDown: true, NotifyUpdates: true, NotifyResults: true}
	for _, kind := range []notifier.Kind{
		notifier.KindUpdate, "", notifier.KindPresence,
		notifier.KindResult, notifier.KindFleet, notifier.KindTest,
	} {
		if !base.NotifyKindEnabled(kind, now) {
			t.Fatalf("all-on record must enable kind %q", kind)
		}
	}

	off := AgentRecord{NotifyDown: false, NotifyUpdates: false, NotifyResults: false}
	for _, kind := range []notifier.Kind{notifier.KindUpdate, "", notifier.KindPresence, notifier.KindResult} {
		if off.NotifyKindEnabled(kind, now) {
			t.Fatalf("all-off record must disable kind %q", kind)
		}
	}
	for _, kind := range []notifier.Kind{notifier.KindFleet, notifier.KindTest} {
		if !off.NotifyKindEnabled(kind, now) {
			t.Fatalf("kind %q is never per-host gated", kind)
		}
	}

	snoozed := base
	snoozed.MutedUntil = &muted
	if snoozed.NotifyKindEnabled(notifier.KindPresence, now) {
		t.Fatal("snoozed host must not get presence alerts")
	}
	if !snoozed.NotifyKindEnabled(notifier.KindUpdate, now) {
		t.Fatal("snooze must not silence update alerts")
	}
}
