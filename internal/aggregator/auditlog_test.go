package aggregator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAuditLogRecordLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l := NewAuditLog(path)
	if err := l.Load(); err != nil {
		t.Fatalf("Load on missing file: %v", err)
	}
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	l.Record(AuditEvent{Time: t0, AgentID: "a1", Hostname: "web01", Event: AuditOffline, Reason: "last seen x"})
	l.Record(AuditEvent{Time: t0.Add(time.Hour), AgentID: "a1", Hostname: "web01", Event: AuditOnline, Notified: true})

	// Newest first, limit honoured.
	got := l.Entries(1)
	if len(got) != 1 || got[0].Event != AuditOnline {
		t.Fatalf("Entries(1) = %#v, want the online entry", got)
	}

	reloaded := NewAuditLog(path)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	got = reloaded.Entries(0)
	if len(got) != 2 || got[0].Event != AuditOnline || got[1].Event != AuditOffline {
		t.Fatalf("reloaded entries = %#v", got)
	}
	if !got[0].Notified || got[1].Reason != "last seen x" {
		t.Fatalf("fields lost in round trip: %#v", got)
	}
}

func TestAuditLogLoadSkipsCorruptLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	data := "{\"time\":\"2026-12-14T10:00:00Z\",\"agent_id\":\"a1\",\"hostname\":\"web01\",\"event\":\"offline\",\"notified\":false}\n" +
		"{\"time\":\"2026-12-14T11:00:00Z\",\"agent_id\":\"a1\",\"hos\n" // torn mid-append
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	l := NewAuditLog(path)
	if err := l.Load(); err != nil {
		t.Fatalf("Load with torn line must not fail: %v", err)
	}
	if got := l.Entries(0); len(got) != 1 || got[0].Event != AuditOffline {
		t.Fatalf("entries = %#v, want just the intact line", got)
	}
}

func TestAuditLogRetentionTrimsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l := NewAuditLog(path)
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	for i := 0; i < auditMaxEntries+5; i++ {
		l.Record(AuditEvent{Time: t0.Add(time.Duration(i) * time.Minute), AgentID: "a1", Hostname: "web01", Event: AuditOffline})
	}
	if got := l.Entries(0); len(got) != auditMaxEntries {
		t.Fatalf("retained %d entries, want cap %d", len(got), auditMaxEntries)
	}
	reloaded := NewAuditLog(path)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	got := reloaded.Entries(0)
	if len(got) != auditMaxEntries {
		t.Fatalf("file holds %d entries after trim, want %d", len(got), auditMaxEntries)
	}
	// The five oldest were dropped: newest is i=auditMaxEntries+4.
	wantNewest := t0.Add(time.Duration(auditMaxEntries+4) * time.Minute)
	if !got[0].Time.Equal(wantNewest) {
		t.Fatalf("newest entry time = %s, want %s", got[0].Time, wantNewest)
	}
}

// TestPresenceAuditRecordsSilencedHost is the core audit promise: a
// host with offline alerts off sends nothing, but its comings and
// goings are still recorded, with the reason.
func TestPresenceAuditRecordsSilencedHost(t *testing.T) {
	w, hub, rec, now := presenceFixture(t, "a1", "web01", false)
	if err := w.registry.SetNotifyDown("a1", false); err != nil {
		t.Fatal(err)
	}
	audit := NewAuditLog(filepath.Join(t.TempDir(), "audit.jsonl"))
	w.SetAuditLog(audit)
	ctx := context.Background()

	w.checkOnce(ctx) // first sighting, disconnected
	*now = now.Add(10 * time.Minute)
	w.checkOnce(ctx) // past grace, but silenced
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("silenced host must send nothing, got %#v", got)
	}

	res := hub.Connect("a1", KindCompanion, "")
	defer hub.Disconnect("a1", res.Ch)
	*now = now.Add(time.Minute)
	w.checkOnce(ctx)
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("silenced host must send no recovery either, got %#v", got)
	}

	got := audit.Entries(0) // newest first
	if len(got) != 2 {
		t.Fatalf("audit entries = %#v, want offline + online", got)
	}
	if got[1].Event != AuditOffline || got[1].Notified {
		t.Fatalf("offline entry = %#v", got[1])
	}
	if got[0].Event != AuditOnline || got[0].Notified || got[0].Reason != "offline alerts off for this host" {
		t.Fatalf("online entry = %#v", got[0])
	}
}

func TestPresenceAuditRecordsAlertedStretch(t *testing.T) {
	w, hub, rec, now := presenceFixture(t, "a1", "web01", false)
	audit := NewAuditLog(filepath.Join(t.TempDir(), "audit.jsonl"))
	w.SetAuditLog(audit)
	ctx := context.Background()

	w.checkOnce(ctx)
	*now = now.Add(6 * time.Minute)
	w.checkOnce(ctx) // alert fires
	res := hub.Connect("a1", KindCompanion, "")
	defer hub.Disconnect("a1", res.Ch)
	*now = now.Add(time.Minute)
	w.checkOnce(ctx) // recovery fires

	if got := rec.events(); len(got) != 2 {
		t.Fatalf("expected offline + recovery messages, got %#v", got)
	}
	got := audit.Entries(0)
	if len(got) != 3 {
		t.Fatalf("audit entries = %#v, want offline + alert + online", got)
	}
	if got[2].Event != AuditOffline || got[2].Notified {
		t.Fatalf("offline entry = %#v", got[2])
	}
	if got[1].Event != AuditOfflineAlert || !got[1].Notified {
		t.Fatalf("alert entry = %#v", got[1])
	}
	if got[0].Event != AuditOnline || !got[0].Notified || got[0].Reason != "" {
		t.Fatalf("online entry = %#v", got[0])
	}
}

func TestPresenceAuditRecordsSubGraceFlap(t *testing.T) {
	w, hub, rec, now := presenceFixture(t, "a1", "web01", false)
	audit := NewAuditLog(filepath.Join(t.TempDir(), "audit.jsonl"))
	w.SetAuditLog(audit)
	ctx := context.Background()

	w.checkOnce(ctx)
	res := hub.Connect("a1", KindCompanion, "")
	defer hub.Disconnect("a1", res.Ch)
	*now = now.Add(2 * time.Minute) // inside the 5m grace
	w.checkOnce(ctx)

	if got := rec.events(); len(got) != 0 {
		t.Fatalf("flap must send nothing, got %#v", got)
	}
	got := audit.Entries(0)
	if len(got) != 2 || got[0].Event != AuditOnline || got[0].Reason != "recovered within grace period" {
		t.Fatalf("audit entries = %#v", got)
	}
}

func TestAdminAuditPageRendersEntries(t *testing.T) {
	s, _ := newTestServer(t)
	audit := NewAuditLog(filepath.Join(t.TempDir(), "audit.jsonl"))
	audit.Record(AuditEvent{
		Time: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC),
		AgentID: "a1", Hostname: "web01", Event: AuditOnline,
		Reason: "offline alerts off for this host",
	})
	s.SetAuditLog(audit)

	req := httptest.NewRequest(http.MethodGet, "/admin/audit", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/audit = %d, body %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"web01", "back online", "silent", "offline alerts off for this host"} {
		if !strings.Contains(body, want) {
			t.Fatalf("audit page missing %q", want)
		}
	}
}
