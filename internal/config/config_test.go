package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadExampleConfig(t *testing.T) {
	examplePath := filepath.Join("..", "..", "config.example.yaml")
	cfg, err := Load(examplePath)
	if err != nil {
		t.Fatalf("Load(%s): %v", examplePath, err)
	}
	if cfg.Server.Host != "127.0.0.1" || cfg.Server.Port != 8765 {
		t.Fatalf("unexpected server config: %+v", cfg.Server)
	}
	if cfg.UI.BorderColor != "#1D6BF3" {
		t.Fatalf("expected unified default BorderColor #1D6BF3, got %q", cfg.UI.BorderColor)
	}
}

func TestLoadMissingExplicitPathFails(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.yaml")
	if _, err := Load(missing); err == nil {
		t.Fatal("expected error when explicit --config file does not exist")
	}
}

func TestLoadUnknownFieldRejected(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.yaml")
	content := "policy:\n  denied_path:\n    - /secret\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("expected unknown YAML field to be rejected")
	}
}

func TestLoadEmptyFileUsesDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "empty.yaml")
	if err := os.WriteFile(p, []byte("# comment only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load empty yaml: %v", err)
	}
	if cfg.UI.BorderColor != "#1D6BF3" {
		t.Fatalf("BorderColor = %q, want #1D6BF3", cfg.UI.BorderColor)
	}
	if !cfg.UI.OverlayActive() || !cfg.UI.SmoothMouseActive() || cfg.UI.TrayActive() {
		t.Fatalf("unexpected UI defaults: overlay=%v smooth=%v tray=%v",
			cfg.UI.OverlayActive(), cfg.UI.SmoothMouseActive(), cfg.UI.TrayActive())
	}
}

func TestLoadEnvOverridesAndInvalidPort(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := Save(p, DefaultConfig()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	t.Setenv("GEMINI_PC_MCP_HOST", "localhost")
	t.Setenv("GEMINI_PC_MCP_PORT", "9090")
	t.Setenv("GEMINI_PC_MCP_PUBLIC_URL", "https://pc.example.com/")
	t.Setenv("GEMINI_PC_MCP_TUNNEL", "cloudflared")
	t.Setenv("GEMINI_PC_MCP_PASSPHRASE", "secret-pass")
	t.Setenv("GEMINI_PC_MCP_PROFILE", "readonly")

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load with env: %v", err)
	}
	if cfg.Server.Host != "localhost" || cfg.Server.Port != 9090 || cfg.Server.PublicURL != "https://pc.example.com" ||
		cfg.Tunnel.Provider != "cloudflared" || cfg.Auth.Passphrase != "secret-pass" || cfg.Policy.Profile != ProfileReadOnly {
		t.Fatalf("unexpected env-overridden config: %+v", cfg)
	}

	t.Setenv("GEMINI_PC_MCP_PORT", "not-a-number")
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "GEMINI_PC_MCP_PORT") {
		t.Fatalf("expected invalid GEMINI_PC_MCP_PORT error, got %v", err)
	}
}

func TestValidateConstraints(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "::1", "[::1]", "127.0.0.2"} {
		cfg := DefaultConfig()
		cfg.Server.Host = host
		if err := cfg.Validate(); err != nil {
			t.Errorf("expected loopback host %q to pass, got %v", host, err)
		}
	}
	for _, host := range []string{"0.0.0.0", "::", "192.168.1.5", "example.com", ""} {
		cfg := DefaultConfig()
		cfg.Server.Host = host
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected non-loopback host %q to fail validation", host)
		}
	}

	for _, dom := range []string{"my-pc.ngrok-free.app", "sub.example.com", ""} {
		cfg := DefaultConfig()
		cfg.Tunnel.NgrokDomain = dom
		if err := cfg.Validate(); err != nil {
			t.Errorf("expected ngrok_domain %q to pass, got %v", dom, err)
		}
	}
	for _, dom := range []string{"--config=evil", "-flag", "bad domain", "a..b", "bad/path"} {
		cfg := DefaultConfig()
		cfg.Tunnel.NgrokDomain = dom
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected invalid ngrok_domain %q to fail validation", dom)
		}
	}

	for _, u := range []string{"https://my-pc.ts.net", "http://127.0.0.1:8765", ""} {
		cfg := DefaultConfig()
		cfg.Server.PublicURL = u
		if err := cfg.Validate(); err != nil {
			t.Errorf("expected public_url %q to pass, got %v", u, err)
		}
	}
	for _, u := range []string{"javascript:alert(1)", "https://user:pass@host", "https://host?q=1", "https://host#frag", "ftp://host"} {
		cfg := DefaultConfig()
		cfg.Server.PublicURL = u
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected invalid public_url %q to fail validation", u)
		}
	}

	badCases := []func(*Config){
		func(c *Config) { c.Server.Port = 0 },
		func(c *Config) { c.Server.Port = 70000 },
		func(c *Config) { c.Tunnel.Provider = "invalid" },
		func(c *Config) { c.Policy.Profile = "admin" },
		func(c *Config) { c.Auth.AccessTokenTTL = "-5m" },
		func(c *Config) { c.Auth.RefreshTokenTTL = "0s" },
		func(c *Config) { c.Policy.RateLimitPerMin = -1 },
		func(c *Config) { c.UI.OverlayMode = "none" },
	}
	for i, mutate := range badCases {
		cfg := DefaultConfig()
		mutate(cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("badCase[%d] unexpectedly passed Validate", i)
		}
	}
}

func TestListenAddrFormatting(t *testing.T) {
	tests := []struct {
		host string
		port int
		want string
	}{
		{"127.0.0.1", 8765, "127.0.0.1:8765"},
		{"localhost", 9000, "localhost:9000"},
		{"::1", 8765, "[::1]:8765"},
		{"[::1]", 8765, "[::1]:8765"},
	}
	for _, tc := range tests {
		cfg := DefaultConfig()
		cfg.Server.Host = tc.host
		cfg.Server.Port = tc.port
		if got := cfg.ListenAddr(); got != tc.want {
			t.Errorf("ListenAddr(%q, %d) = %q, want %q", tc.host, tc.port, got, tc.want)
		}
	}
}
