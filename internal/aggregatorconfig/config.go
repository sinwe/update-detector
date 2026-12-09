// Package aggregatorconfig loads the update-aggregator's runtime
// configuration from environment variables.
package aggregatorconfig

import (
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"update-detector/internal/version"
)

const (
	defaultTailscaledSocket = "/var/run/tailscale/tailscaled.sock"
	// Same tailnet ranges wz-auth defaults to: Tailscale's IPv4 CGNAT block
	// and its IPv6 ULA.
	defaultTailnetPrefixes = "100.64.0.0/10,fd7a:115c:a1e0::/48"
	// Peers whose forwarded-IP headers are honored by the /admin gate:
	// loopback, RFC1918 and IPv6 ULA cover nginx on the same host and the
	// Docker bridge it proxies through. Tailnet addresses are deliberately
	// NOT here -- a tailnet peer is resolved by its own address.
	defaultAdminTrustedProxies = "127.0.0.0/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7"
)

type Config struct {
	ListenAddr   string
	RegistryFile string

	TelegramBotToken string
	TelegramChatID   string

	// TelegramApplyButtons turns an agent's "Apply all updates" inline
	// button into a working action here. The aggregator is the only
	// process that long-polls the bot (Telegram allows one getUpdates
	// consumer per token), so this must be on for any such button to do
	// anything. Defaults to true; it additionally requires the bot to be
	// configured and ADMIN_APPLY_SHARED_SECRET to be set, since pressing
	// it triggers a real package upgrade.
	TelegramApplyButtons bool

	// TelegramApplyUserIDs is an optional allowlist of Telegram user IDs
	// permitted to press the apply button. Empty accepts any member of
	// TELEGRAM_CHAT_ID (fine for a private chat; set this in a group so
	// pressing apply stays an admin action).
	TelegramApplyUserIDs []int64

	// AdminApplySharedSecret gates POST /admin/agents/{id}/apply. Empty
	// (the default) disables the endpoint entirely (501) -- triggering an
	// actual package upgrade is opt-in, unlike the rest of /admin which
	// trusts the network path alone. Intended to be injected by a
	// reverse-proxy (e.g. Authentik) after successful auth; the aggregator
	// checks it independently rather than trusting the proxy alone.
	AdminApplySharedSecret string

	// AdminAuth selects how /admin authenticates: "none" (the default,
	// historical behavior -- the network path alone is trusted),
	// "tailscale", which requires the caller's address to resolve to a
	// tailnet user via tailscaled's whois API, or "wz-auth", which reads
	// the X-Auth-* headers nginx forwards from an already-running wz-auth
	// instance. Both authenticated modes are Tailscale-only: there is
	// deliberately no Clerk/JWT fallback.
	AdminAuth string
	// TailscaledSocket is the tailscaled unix socket used by
	// AdminAuth=tailscale.
	TailscaledSocket string
	// TailnetPrefixes are the address ranges eligible for whois lookup.
	TailnetPrefixes []netip.Prefix
	// TailscaleAuthTimeout bounds each whois call.
	TailscaleAuthTimeout time.Duration
	// AdminTrustedProxies are the peers whose X-Real-IP / X-Forwarded-For
	// headers the /admin gate honors (nginx in front of the aggregator,
	// a Docker bridge, ...). Requests from anywhere else are resolved by
	// their own peer address, so a client cannot choose its identity.
	AdminTrustedProxies []netip.Prefix

	// SelfUpdateCheckInterval controls how often the aggregator checks
	// GitHub for a newer update-detector release (see
	// internal/selfupdate). Losing this on a restart is fine -- it's
	// purely an in-memory cache, re-fetched fresh either way.
	SelfUpdateCheckInterval time.Duration

	// SelfUpdateChannel selects the minimum stage self-update version
	// checks consider (one of version.Channels: "alpha", "beta", "rc",
	// "release"): "release" (the default) only ever surfaces a real
	// release; a pre-release channel also considers tags at that stage or
	// more stable, and treats a newer one as available even over an older
	// real release. See internal/selfupdate.New.
	SelfUpdateChannel string

	// OfflineAlertAfter is how long an approved host must stay
	// continuously disconnected (no agent or companion stream -- the
	// same condition the admin page renders as Host offline) before
	// the presence watcher sends an offline alert, and a recovery
	// alert when it comes back. Zero or negative disables both.
	// The debounce exists so companion/aggregator restarts and other
	// brief flaps stay silent.
	OfflineAlertAfter time.Duration
}

func Load() (Config, error) {
	selfUpdateCheckInterval, err := parseDuration("SELF_UPDATE_CHECK_INTERVAL", "24h")
	if err != nil {
		return Config{}, err
	}
	selfUpdateChannel, err := loadSelfUpdateChannel()
	if err != nil {
		return Config{}, err
	}
	offlineAlertAfter, err := parseDuration("OFFLINE_ALERT_AFTER", "5m")
	if err != nil {
		return Config{}, err
	}
	telegramApplyButtons, err := parseBool("TELEGRAM_APPLY_BUTTONS", true)
	if err != nil {
		return Config{}, err
	}
	telegramApplyUserIDs, err := parseIDList("TELEGRAM_APPLY_USER_IDS")
	if err != nil {
		return Config{}, err
	}
	adminAuth := getEnv("ADMIN_AUTH", "none")
	switch adminAuth {
	case "none", "tailscale", "wz-auth":
	default:
		return Config{}, fmt.Errorf("invalid ADMIN_AUTH %q (want none, tailscale or wz-auth)", adminAuth)
	}
	tailnetPrefixes, err := parsePrefixList("TAILNET_PREFIXES", defaultTailnetPrefixes)
	if err != nil {
		return Config{}, err
	}
	adminTrustedProxies, err := parsePrefixList("ADMIN_TRUSTED_PROXIES", defaultAdminTrustedProxies)
	if err != nil {
		return Config{}, err
	}
	tailscaleAuthTimeout, err := parseDuration("TAILSCALE_AUTH_TIMEOUT", "3s")
	if err != nil {
		return Config{}, err
	}
	if tailscaleAuthTimeout <= 0 {
		return Config{}, fmt.Errorf("TAILSCALE_AUTH_TIMEOUT must be positive")
	}

	return Config{
		ListenAddr:   getEnv("LISTEN_ADDR", ":8080"),
		RegistryFile: getEnv("REGISTRY_FILE", "/var/lib/update-aggregator/registry.json"),

		TelegramBotToken: os.Getenv("TELEGRAM_BOT_TOKEN"),
		TelegramChatID:   os.Getenv("TELEGRAM_CHAT_ID"),

		TelegramApplyButtons: telegramApplyButtons,
		TelegramApplyUserIDs: telegramApplyUserIDs,

		AdminApplySharedSecret: os.Getenv("ADMIN_APPLY_SHARED_SECRET"),

		AdminAuth:            adminAuth,
		TailscaledSocket:     getEnv("TAILSCALED_SOCKET", defaultTailscaledSocket),
		TailnetPrefixes:      tailnetPrefixes,
		TailscaleAuthTimeout: tailscaleAuthTimeout,
		AdminTrustedProxies:  adminTrustedProxies,

		SelfUpdateCheckInterval: selfUpdateCheckInterval,
		SelfUpdateChannel:       selfUpdateChannel,

		OfflineAlertAfter: offlineAlertAfter,
	}, nil
}

// loadSelfUpdateChannel reads SELF_UPDATE_CHANNEL (one of version.Channels),
// defaulting to "release". Falls back to the older, now-removed
// SELF_UPDATE_INCLUDE_PRERELEASE boolean when SELF_UPDATE_CHANNEL isn't
// set, so an existing deployment's env file keeps working unchanged after
// this upgrade: true mapped to "alpha" (its old behavior -- admit any
// pre-release stage), false to "release".
func loadSelfUpdateChannel() (string, error) {
	if raw := os.Getenv("SELF_UPDATE_CHANNEL"); raw != "" {
		if !version.ValidChannel(raw) {
			return "", fmt.Errorf("invalid SELF_UPDATE_CHANNEL %q (want one of %v)", raw, version.Channels)
		}
		return raw, nil
	}
	legacyIncludePreRelease, err := parseBool("SELF_UPDATE_INCLUDE_PRERELEASE", false)
	if err != nil {
		return "", err
	}
	if legacyIncludePreRelease {
		return "alpha", nil
	}
	return "release", nil
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseDuration(key, fallback string) (time.Duration, error) {
	raw := getEnv(key, fallback)
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", key, raw, err)
	}
	return d, nil
}

// parseIDList reads a comma-separated list of numeric IDs, e.g.
// TELEGRAM_APPLY_USER_IDS=123456789,987654321. Blank means "no allowlist".
func parseIDList(key string) ([]int64, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil, nil
	}
	var ids []int64
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid %s value %q: %w", key, part, err)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// parsePrefixList reads a comma-separated CIDR list, falling back to
// fallback when the variable is unset or empty. An empty result is an error:
// a gate with no tailnet (or no trusted proxy) range could never admit
// anyone, which is a misconfiguration worth failing fast on.
func parsePrefixList(key, fallback string) ([]netip.Prefix, error) {
	raw := getEnv(key, fallback)
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("invalid %s value %q: %w", key, part, err)
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s must contain at least one CIDR", key)
	}
	return out, nil
}

func parseBool(key string, fallback bool) (bool, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid %s %q: %w", key, raw, err)
	}
	return b, nil
}
