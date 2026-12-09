package aggregatorconfig

import (
	"testing"
	"time"
)

func TestLoadAdminTailscaleAuth(t *testing.T) {
	t.Setenv("ADMIN_AUTH", "tailscale")
	t.Setenv("TAILSCALED_SOCKET", "/tmp/tailscaled.sock")
	t.Setenv("TAILNET_PREFIXES", "100.64.0.0/10,fd7a:115c:a1e0::/48")
	t.Setenv("ADMIN_TRUSTED_PROXIES", "127.0.0.1/32,172.16.0.0/12")
	t.Setenv("TAILSCALE_AUTH_TIMEOUT", "5s")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AdminAuth != "tailscale" {
		t.Errorf("AdminAuth = %q, want tailscale", cfg.AdminAuth)
	}
	if cfg.TailscaledSocket != "/tmp/tailscaled.sock" {
		t.Errorf("TailscaledSocket = %q", cfg.TailscaledSocket)
	}
	if len(cfg.TailnetPrefixes) != 2 || cfg.TailnetPrefixes[0].String() != "100.64.0.0/10" {
		t.Errorf("TailnetPrefixes = %v", cfg.TailnetPrefixes)
	}
	if len(cfg.AdminTrustedProxies) != 2 {
		t.Errorf("AdminTrustedProxies = %v", cfg.AdminTrustedProxies)
	}
	if cfg.TailscaleAuthTimeout != 5*time.Second {
		t.Errorf("TailscaleAuthTimeout = %s, want 5s", cfg.TailscaleAuthTimeout)
	}
}

func TestLoadAdminAuthDefaults(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AdminAuth != "none" {
		t.Errorf("AdminAuth = %q, want none", cfg.AdminAuth)
	}
	if len(cfg.TailnetPrefixes) == 0 || len(cfg.AdminTrustedProxies) == 0 {
		t.Errorf("expected non-empty default prefixes, got %v / %v", cfg.TailnetPrefixes, cfg.AdminTrustedProxies)
	}
}

func TestLoadAdminWZAuth(t *testing.T) {
	t.Setenv("ADMIN_AUTH", "wz-auth")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AdminAuth != "wz-auth" {
		t.Errorf("AdminAuth = %q, want wz-auth", cfg.AdminAuth)
	}
}

func TestLoadAdminAuthInvalid(t *testing.T) {
	t.Setenv("ADMIN_AUTH", "clerk")
	if _, err := Load(); err == nil {
		t.Fatal("want error for unsupported ADMIN_AUTH, got nil")
	}
}

func TestLoadTailnetPrefixesInvalid(t *testing.T) {
	t.Setenv("TAILNET_PREFIXES", "not-a-cidr")
	if _, err := Load(); err == nil {
		t.Fatal("want error for invalid TAILNET_PREFIXES, got nil")
	}
}
