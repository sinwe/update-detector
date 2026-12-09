package aggregator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrTailscaleIdentityNotFound means tailscaled answered for the address
// but had no user behind it (not a node on this tailnet), as opposed to an
// operational failure reaching tailscaled at all.
var ErrTailscaleIdentityNotFound = errors.New("tailscale identity not found")

// TailscaleIdentity is the user record the /admin gate resolves from a
// caller's tailnet address -- the same provider-neutral shape wz-auth
// exposes to apps via X-Auth-* headers.
type TailscaleIdentity struct {
	Subject  string `json:"subject"`
	Email    string `json:"email"`
	Name     string `json:"name,omitempty"`
	Provider string `json:"provider"`
}

// TailscaleWhoIs resolves a client address to a tailnet user. The
// interface exists so tests can substitute a map for a real tailscaled
// socket, and so a future provider (e.g. reading wz-auth headers) can slot
// in without touching the HTTP layer.
type TailscaleWhoIs interface {
	Resolve(ctx context.Context, clientIP string) (TailscaleIdentity, error)
}

// TailscaleResolver implements TailscaleWhoIs by calling tailscaled's local
// whois API over its unix socket -- the same approach wz-auth's tailscale
// provider uses: no public-network calls, no Tailscale SDK, just the local
// API next to nginx.
type TailscaleResolver struct {
	client   *http.Client
	prefixes []netip.Prefix
}

var _ TailscaleWhoIs = (*TailscaleResolver)(nil)

// NewTailscaleResolver builds a resolver dialing socketPath. Addresses
// outside prefixes are rejected before any socket call. A non-positive
// timeout falls back to 3s.
func NewTailscaleResolver(socketPath string, prefixes []netip.Prefix, timeout time.Duration) *TailscaleResolver {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}
	return &TailscaleResolver{
		client:   &http.Client{Transport: transport, Timeout: timeout},
		prefixes: prefixes,
	}
}

// whoisResponse is the subset of tailscaled's /localapi/v0/whois answer the
// gate needs. Unknown fields are ignored so Tailscale can add fields
// without breaking this.
type whoisResponse struct {
	Node        *whoisNode        `json:"Node"`
	UserProfile *whoisUserProfile `json:"UserProfile"`
}

type whoisNode struct {
	StableID string `json:"StableID"`
	Name     string `json:"Name"`
}

type whoisUserProfile struct {
	ID          int64  `json:"ID"`
	LoginName   string `json:"LoginName"`
	DisplayName string `json:"DisplayName"`
}

// Resolve returns the tailnet user whose node owns clientIP.
func (t *TailscaleResolver) Resolve(ctx context.Context, clientIP string) (TailscaleIdentity, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(clientIP))
	if err != nil {
		return TailscaleIdentity{}, fmt.Errorf("invalid client IP %q: %w", clientIP, err)
	}
	addr = addr.Unmap()
	if !addrInPrefixes(addr, t.prefixes) {
		return TailscaleIdentity{}, fmt.Errorf("client IP %s is outside the configured tailnet", addr)
	}

	// tailscaled validates the Host header on its local API: anything other
	// than "local-tailscaled.sock" gets a 403, even over the unix socket.
	endpoint := "http://local-tailscaled.sock/localapi/v0/whois?addr=" + url.QueryEscape(addr.String())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return TailscaleIdentity{}, fmt.Errorf("build whois request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return TailscaleIdentity{}, fmt.Errorf("call tailscaled whois: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		// Decode below.
	case http.StatusNotFound:
		return TailscaleIdentity{}, ErrTailscaleIdentityNotFound
	default:
		return TailscaleIdentity{}, fmt.Errorf("tailscaled whois returned %s", resp.Status)
	}

	var payload whoisResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return TailscaleIdentity{}, fmt.Errorf("decode whois response: %w", err)
	}
	if payload.UserProfile == nil || payload.UserProfile.LoginName == "" {
		return TailscaleIdentity{}, ErrTailscaleIdentityNotFound
	}
	login, ok := sanitizeIdentityValue(payload.UserProfile.LoginName)
	if !ok {
		return TailscaleIdentity{}, fmt.Errorf("tailscaled returned an invalid LoginName")
	}
	name, _ := sanitizeIdentityValue(payload.UserProfile.DisplayName)

	return TailscaleIdentity{
		Subject:  strconv.FormatInt(payload.UserProfile.ID, 10),
		Email:    login,
		Name:     name,
		Provider: "tailscale",
	}, nil
}

// sanitizeIdentityValue checks a string is safe to place in an HTTP header
// or the admin page: identity providers are external, so control characters
// (CR/LF in particular) must never pass through.
func sanitizeIdentityValue(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 512 {
		return "", false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	return s, true
}

func addrInPrefixes(addr netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(addr.Unmap()) {
			return true
		}
	}
	return false
}

// adminIdentityContextKey carries the resolved TailscaleIdentity from the
// gate to the admin page handler.
type adminIdentityContextKey struct{}

func adminIdentityFromContext(ctx context.Context) (TailscaleIdentity, bool) {
	id, ok := ctx.Value(adminIdentityContextKey{}).(TailscaleIdentity)
	return id, ok
}

// SetAdminTailscaleAuth enables the Tailscale-only identity gate on every
// /admin route -- this app's equivalent of wz-auth's tailscale provider,
// deliberately with no Clerk/JWT fallback. trustedProxies are the peers
// whose X-Real-IP / X-Forwarded-For headers are honored when determining the
// caller's address (nginx in front of the aggregator, a Docker bridge, ...).
// Call before serving.
func (s *Server) SetAdminTailscaleAuth(who TailscaleWhoIs, trustedProxies []netip.Prefix) {
	s.adminWhoIs = who
	s.adminTrustedProxies = trustedProxies
}

// SetAdminWZAuthHeaders is the variant that reuses an already-running wz-auth
// instance instead of talking to tailscaled directly: identity is read from
// the X-Auth-* headers nginx forwards after a successful auth_request,
// honored only from trustedProxies peers. The provider must be "tailscale" --
// Clerk/JWT identities are rejected outright, by design. Call before serving.
func (s *Server) SetAdminWZAuthHeaders(trustedProxies []netip.Prefix) {
	s.adminTrustHeaders = true
	s.adminTrustedProxies = trustedProxies
}

// adminOnly gates an /admin handler behind the configured identity source.
// With nothing configured it is a pass-through, preserving the historical
// behavior of trusting the network path.
func (s *Server) adminOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.adminWhoIs == nil && !s.adminTrustHeaders {
			next.ServeHTTP(w, r)
			return
		}
		clientIP := s.adminClientIP(r)
		var (
			id  TailscaleIdentity
			err error
		)
		if s.adminTrustHeaders {
			id, err = s.adminIdentityFromHeaders(r)
		} else {
			id, err = s.adminWhoIs.Resolve(r.Context(), clientIP)
		}
		if err != nil {
			log.Printf("aggregator: /admin denied for %s: %v", clientIP, err)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			http.Error(w, "Tailscale identity required: connect to the tailnet and reload.", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), adminIdentityContextKey{}, id)))
	})
}

// adminIdentityFromHeaders reads the identity nginx forwarded from wz-auth.
// Headers are trusted only when the peer is one of the configured proxies,
// and only a Tailscale identity is accepted: there is no Clerk/JWT fallback
// for this app.
func (s *Server) adminIdentityFromHeaders(r *http.Request) (TailscaleIdentity, error) {
	peer := peerIP(r.RemoteAddr)
	addr, err := netip.ParseAddr(peer)
	if err != nil || !addrInPrefixes(addr, s.adminTrustedProxies) {
		return TailscaleIdentity{}, fmt.Errorf("request from %s did not come through a trusted proxy", peer)
	}
	provider := strings.TrimSpace(r.Header.Get("X-Auth-Provider"))
	if provider != "tailscale" {
		return TailscaleIdentity{}, fmt.Errorf("provider %q rejected (tailscale only)", provider)
	}
	email, ok := sanitizeIdentityValue(r.Header.Get("X-Auth-Email"))
	if !ok {
		return TailscaleIdentity{}, fmt.Errorf("missing or invalid X-Auth-Email")
	}
	subject, _ := sanitizeIdentityValue(r.Header.Get("X-Auth-Subject"))
	name, _ := sanitizeIdentityValue(r.Header.Get("X-Auth-Name"))
	return TailscaleIdentity{Subject: subject, Email: email, Name: name, Provider: provider}, nil
}

// adminClientIP returns the address the gate should resolve. The peer
// address wins unless it is one of the configured trusted proxies, in which
// case the proxy's own headers (X-Real-IP, then the first X-Forwarded-For
// entry) name the real client. Forwarded headers from any other peer are
// ignored, so a caller cannot choose the identity to look up.
func (s *Server) adminClientIP(r *http.Request) string {
	peer := peerIP(r.RemoteAddr)
	addr, err := netip.ParseAddr(peer)
	if err != nil || !addrInPrefixes(addr, s.adminTrustedProxies) {
		return peer
	}
	if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
		return realIP
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		return strings.TrimSpace(first)
	}
	return peer
}

func peerIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return host
}
