package aggregator

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func mustPrefixes(t *testing.T, raws ...string) []netip.Prefix {
	t.Helper()
	var out []netip.Prefix
	for _, raw := range raws {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			t.Fatalf("parsing %q: %v", raw, err)
		}
		out = append(out, p)
	}
	return out
}

// startFakeTailscaled serves handler on a unix socket and returns the
// socket path. Skipped on Windows, where the aggregator's own tests still
// run but a unix-socket fixture isn't meaningful.
func startFakeTailscaled(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake tailscaled uses a unix socket")
	}
	// macOS caps unix socket paths at 104 bytes; t.TempDir() names are
	// longer than that under Go's test layout, so use a short path in /tmp.
	dir, err := os.MkdirTemp("/tmp", "udts-")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listening on unix socket: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

func TestTailscaleResolverWhois(t *testing.T) {
	var gotAddr string
	socket := startFakeTailscaled(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "local-tailscaled.sock" {
			t.Errorf("got Host %q, want local-tailscaled.sock", r.Host)
		}
		if r.URL.Path != "/localapi/v0/whois" {
			t.Errorf("got path %q, want /localapi/v0/whois", r.URL.Path)
		}
		gotAddr = r.URL.Query().Get("addr")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Node": map[string]any{"StableID": "n1", "Name": "host.tailnet.ts.net."},
			"UserProfile": map[string]any{
				"ID":          5722730204862192,
				"LoginName":   "someone@example.com",
				"DisplayName": "Someone",
			},
		})
	})

	r := NewTailscaleResolver(socket, mustPrefixes(t, "100.64.0.0/10"), time.Second)
	id, err := r.Resolve(context.Background(), "100.68.218.115")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if gotAddr != "100.68.218.115" {
		t.Errorf("whois addr = %q, want 100.68.218.115", gotAddr)
	}
	if id.Subject != "5722730204862192" || id.Email != "someone@example.com" || id.Name != "Someone" || id.Provider != "tailscale" {
		t.Errorf("unexpected identity: %+v", id)
	}
}

func TestTailscaleResolverOutsideTailnet(t *testing.T) {
	// No socket needed: an address outside the tailnet must be rejected
	// before any dial is attempted.
	r := NewTailscaleResolver(filepath.Join(t.TempDir(), "missing.sock"), mustPrefixes(t, "100.64.0.0/10"), time.Second)
	if _, err := r.Resolve(context.Background(), "192.168.1.5"); err == nil {
		t.Fatal("want error for non-tailnet address, got nil")
	}
}

func TestTailscaleResolverNotFound(t *testing.T) {
	socket := startFakeTailscaled(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	r := NewTailscaleResolver(socket, mustPrefixes(t, "100.64.0.0/10"), time.Second)
	if _, err := r.Resolve(context.Background(), "100.68.218.115"); !errors.Is(err, ErrTailscaleIdentityNotFound) {
		t.Fatalf("got %v, want ErrTailscaleIdentityNotFound", err)
	}
}

func TestTailscaleResolverRejectsHeaderInjection(t *testing.T) {
	socket := startFakeTailscaled(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"UserProfile": map[string]any{"ID": 1, "LoginName": "evil\r\nX-Injected: 1"},
		})
	})
	r := NewTailscaleResolver(socket, mustPrefixes(t, "100.64.0.0/10"), time.Second)
	if _, err := r.Resolve(context.Background(), "100.68.218.115"); err == nil {
		t.Fatal("want error for control characters in LoginName, got nil")
	}
}

// fakeWhoIs resolves from a static map, standing in for tailscaled.
type fakeWhoIs map[string]TailscaleIdentity

func (f fakeWhoIs) Resolve(_ context.Context, clientIP string) (TailscaleIdentity, error) {
	id, ok := f[clientIP]
	if !ok {
		return TailscaleIdentity{}, ErrTailscaleIdentityNotFound
	}
	return id, nil
}

func TestAdminTailscaleGate(t *testing.T) {
	s, _ := newTestServer(t)
	s.SetAdminTailscaleAuth(fakeWhoIs{
		"100.68.218.115": {Subject: "42", Email: "operator@example.com", Provider: "tailscale"},
	}, mustPrefixes(t, "127.0.0.0/8"))

	get := func(path, remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = remoteAddr
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}

	t.Run("tailnet peer allowed", func(t *testing.T) {
		rec := get("/admin", "100.68.218.115:1234", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("got %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "operator@example.com") {
			t.Error("admin page does not show the resolved tailscale identity")
		}
	})

	t.Run("non-tailnet peer denied", func(t *testing.T) {
		if rec := get("/admin", "192.168.1.50:1234", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", rec.Code)
		}
	})

	t.Run("trusted proxy header honored", func(t *testing.T) {
		rec := get("/admin", "127.0.0.1:5555", map[string]string{"X-Real-IP": "100.68.218.115"})
		if rec.Code != http.StatusOK {
			t.Fatalf("got %d, want 200", rec.Code)
		}
	})

	t.Run("untrusted peer cannot spoof header", func(t *testing.T) {
		rec := get("/admin", "192.168.1.50:1234", map[string]string{"X-Real-IP": "100.68.218.115"})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", rec.Code)
		}
	})

	t.Run("non-admin routes ungated", func(t *testing.T) {
		if rec := get("/healthz", "192.168.1.50:1234", nil); rec.Code != http.StatusOK {
			t.Fatalf("got %d, want 200", rec.Code)
		}
	})
}

func TestAdminWZAuthHeaderGate(t *testing.T) {
	s, _ := newTestServer(t)
	s.SetAdminWZAuthHeaders(mustPrefixes(t, "127.0.0.0/8"))

	get := func(remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		req.RemoteAddr = remoteAddr
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	tailscaleHeaders := map[string]string{
		"X-Auth-Provider": "tailscale",
		"X-Auth-Subject":  "42",
		"X-Auth-Email":    "operator@example.com",
		"X-Auth-Name":     "Operator",
	}

	t.Run("tailscale identity from trusted proxy allowed", func(t *testing.T) {
		rec := get("127.0.0.1:5555", tailscaleHeaders)
		if rec.Code != http.StatusOK {
			t.Fatalf("got %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "operator@example.com") {
			t.Error("admin page does not show the forwarded identity")
		}
	})

	t.Run("clerk identity rejected", func(t *testing.T) {
		headers := map[string]string{
			"X-Auth-Provider": "clerk",
			"X-Auth-Email":    "someone@example.com",
		}
		if rec := get("127.0.0.1:5555", headers); rec.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", rec.Code)
		}
	})

	t.Run("missing headers denied", func(t *testing.T) {
		if rec := get("127.0.0.1:5555", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", rec.Code)
		}
	})

	t.Run("untrusted peer cannot spoof headers", func(t *testing.T) {
		if rec := get("192.168.1.50:1234", tailscaleHeaders); rec.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", rec.Code)
		}
	})
}
