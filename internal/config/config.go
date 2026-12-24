package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	AppName = "gemini-pc-mcp"

	ProfileFull     = "full"
	ProfileBalanced = "balanced"
	ProfileReadOnly = "readonly"
)

// Config holds all runtime configuration for gemini-pc-mcp.
type Config struct {
	Server ServerConfig `yaml:"server"`
	Tunnel TunnelConfig `yaml:"tunnel"`
	Auth   AuthConfig   `yaml:"auth"`
	Policy PolicyConfig `yaml:"policy"`
	UI     UIConfig     `yaml:"ui"`
}

// UIConfig configures optional desktop overlay, system tray, and smooth mouse animation.
type UIConfig struct {
	OverlayEnabled       *bool  `yaml:"overlay_enabled"`
	OverlayMode          string `yaml:"overlay_mode"` // "gui" (default) or "all"
	HideOverlayInCapture bool   `yaml:"hide_overlay_in_capture"`
	SmoothMouse          *bool  `yaml:"smooth_mouse"`
	TrayEnabled          *bool  `yaml:"tray_enabled"`
	BorderColor          string `yaml:"border_color"`
	BorderThickness      int    `yaml:"border_thickness"`
	IdleHideSec          int    `yaml:"idle_hide_sec"`
}

// TrayActive returns whether the system tray icon is enabled (defaults false unless --tray or config).
func (u UIConfig) TrayActive() bool {
	if u.TrayEnabled == nil {
		return false
	}
	return *u.TrayEnabled
}

// OverlayActive returns whether the visual screen-edge overlay is enabled (defaults true).
func (u UIConfig) OverlayActive() bool {
	if u.OverlayEnabled == nil {
		return true
	}
	return *u.OverlayEnabled
}

// SmoothMouseActive returns whether smooth eased cursor movement is enabled (defaults true).
func (u UIConfig) SmoothMouseActive() bool {
	if u.SmoothMouse == nil {
		return true
	}
	return *u.SmoothMouse
}

// ServerConfig configures the local HTTP listener and external base URL.
type ServerConfig struct {
	Host      string `yaml:"host"`
	Port      int    `yaml:"port"`
	PublicURL string `yaml:"public_url"`
}

// TunnelConfig configures optional automatic HTTPS tunnel launching.
type TunnelConfig struct {
	Provider    string `yaml:"provider"`     // "none", "ngrok", "cloudflared", "tailscale"
	NgrokDomain string `yaml:"ngrok_domain"` // optional custom/static ngrok domain
}

// AuthConfig configures the embedded OAuth 2.1 server.
type AuthConfig struct {
	Passphrase         string `yaml:"passphrase"`
	AccessTokenTTL     string `yaml:"access_token_ttl"`
	RefreshTokenTTL    string `yaml:"refresh_token_ttl"`
	AllowDCR           bool   `yaml:"allow_dcr"`
	StaticClientID     string `yaml:"static_client_id"`
	StaticClientSecret string `yaml:"static_client_secret"`
}

// PolicyConfig configures safety guardrails, limits, and auditing.
type PolicyConfig struct {
	Profile                string   `yaml:"profile"`
	RateLimitPerMin        int      `yaml:"rate_limit_per_min"`
	DefaultShellTimeoutSec int      `yaml:"default_shell_timeout_sec"`
	MaxOutputBytes         int      `yaml:"max_output_bytes"`
	DisabledTools          []string `yaml:"disabled_tools"`
	AllowedPaths           []string `yaml:"allowed_paths"`
	DeniedPaths            []string `yaml:"denied_paths"`
	AuditLogPath           string   `yaml:"audit_log_path"`
}

// DataDir returns the platform-appropriate application data directory.
func DataDir() (string, error) {
	if runtime.GOOS == "windows" {
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			return filepath.Join(localAppData, AppName), nil
		}
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(cfgDir, AppName), nil
}

// DefaultConfigPath returns the default config.yaml path.
func DefaultConfigPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.yaml"), nil
}

// DefaultConfig returns sensible production defaults with full control enabled.
func DefaultConfig() *Config {
	t := true
	return &Config{
		Server: ServerConfig{
			Host: "127.0.0.1",
			Port: 8765,
		},
		Tunnel: TunnelConfig{
			Provider: "none",
		},
		Auth: AuthConfig{
			AccessTokenTTL:  "15m",
			RefreshTokenTTL: "720h",
			AllowDCR:        true,
		},
		Policy: PolicyConfig{
			Profile:                ProfileFull,
			RateLimitPerMin:        120,
			DefaultShellTimeoutSec: 60,
			MaxOutputBytes:         32768,
		},
		UI: UIConfig{
			OverlayEnabled:  &t,
			OverlayMode:     "gui",
			SmoothMouse:     &t,
			BorderColor:     "#1D6BF3",
			BorderThickness: 10,
			IdleHideSec:     7,
		},
	}
}

// Load reads configuration from path (if it exists), applies defaults and env overrides, and validates it.
// When path is explicitly specified and does not exist, Load returns an error instead of falling back to defaults.
func Load(path string) (*Config, error) {
	cfg := DefaultConfig()

	explicitPath := strings.TrimSpace(path) != ""
	if !explicitPath {
		defaultPath, err := DefaultConfigPath()
		if err == nil {
			if _, statErr := os.Stat(defaultPath); statErr == nil {
				path = defaultPath
			}
		}
	}

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			if explicitPath || !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read config %q: %w", path, err)
			}
		} else if len(bytes.TrimSpace(data)) > 0 {
			dec := yaml.NewDecoder(bytes.NewReader(data))
			dec.KnownFields(true)
			if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("parse config %q: %w", path, err)
			}
		}
	}

	if err := cfg.applyEnvOverrides(); err != nil {
		return nil, err
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Save writes cfg as YAML to path, creating parent directories if needed.
func Save(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write config %q: %w", path, err)
	}
	return nil
}

func (c *Config) applyEnvOverrides() error {
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_HOST")); v != "" {
		c.Server.Host = v
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_PORT")); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("invalid GEMINI_PC_MCP_PORT %q: must be an integer", v)
		}
		c.Server.Port = p
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_PUBLIC_URL")); v != "" {
		c.Server.PublicURL = v
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_TUNNEL")); v != "" {
		c.Tunnel.Provider = v
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_PASSPHRASE")); v != "" {
		c.Auth.Passphrase = v
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_PROFILE")); v != "" {
		c.Policy.Profile = v
	}
	return nil
}

func (c *Config) applyDefaults() {
	c.Server.Host = strings.TrimSpace(c.Server.Host)
	if c.Server.Host == "" {
		c.Server.Host = "127.0.0.1"
	}
	if c.Server.Port == 0 {
		c.Server.Port = 8765
	}
	c.Server.PublicURL = strings.TrimRight(strings.TrimSpace(c.Server.PublicURL), "/")
	c.Tunnel.NgrokDomain = strings.TrimSpace(c.Tunnel.NgrokDomain)
	if c.Tunnel.Provider == "" {
		c.Tunnel.Provider = "none"
	}
	c.Tunnel.Provider = strings.ToLower(strings.TrimSpace(c.Tunnel.Provider))
	if c.Auth.AccessTokenTTL == "" {
		c.Auth.AccessTokenTTL = "15m"
	}
	if c.Auth.RefreshTokenTTL == "" {
		c.Auth.RefreshTokenTTL = "720h"
	}
	if c.Policy.Profile == "" {
		c.Policy.Profile = ProfileFull
	}
	c.Policy.Profile = strings.ToLower(strings.TrimSpace(c.Policy.Profile))
	if c.Policy.DefaultShellTimeoutSec <= 0 {
		c.Policy.DefaultShellTimeoutSec = 60
	}
	if c.Policy.MaxOutputBytes <= 0 {
		c.Policy.MaxOutputBytes = 32768
	}
	if c.Policy.AuditLogPath == "" {
		if dir, err := DataDir(); err == nil {
			c.Policy.AuditLogPath = filepath.Join(dir, "audit.jsonl")
		}
	}
	if c.UI.OverlayMode == "" {
		c.UI.OverlayMode = "gui"
	}
	c.UI.OverlayMode = strings.ToLower(strings.TrimSpace(c.UI.OverlayMode))
	if c.UI.BorderColor == "" {
		c.UI.BorderColor = "#1D6BF3"
	}
	if c.UI.BorderThickness <= 0 {
		c.UI.BorderThickness = 10
	}
	if c.UI.IdleHideSec <= 0 {
		c.UI.IdleHideSec = 7
	}
}

var ngrokDomainRx = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)

func isLoopbackHost(raw string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(raw), "[]"))
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// Validate checks configuration values for safety and correctness.
func (c *Config) Validate() error {
	if !isLoopbackHost(c.Server.Host) {
		return fmt.Errorf("invalid server.host %q: must be a loopback address (127.0.0.1, localhost, or ::1)", c.Server.Host)
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server.port %d: must be 1-65535", c.Server.Port)
	}
	if c.Server.PublicURL != "" {
		u, err := url.Parse(c.Server.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("invalid server.public_url %q: must be a clean http(s) base URL", c.Server.PublicURL)
		}
	}
	switch c.Tunnel.Provider {
	case "none", "ngrok", "cloudflared", "tailscale":
	default:
		return fmt.Errorf("invalid tunnel.provider %q: must be none, ngrok, cloudflared, or tailscale", c.Tunnel.Provider)
	}
	if c.Tunnel.NgrokDomain != "" {
		if len(c.Tunnel.NgrokDomain) > 253 || !ngrokDomainRx.MatchString(c.Tunnel.NgrokDomain) {
			return fmt.Errorf("invalid tunnel.ngrok_domain %q: must be a valid hostname", c.Tunnel.NgrokDomain)
		}
	}
	switch c.Policy.Profile {
	case ProfileFull, ProfileBalanced, ProfileReadOnly:
	default:
		return fmt.Errorf("invalid policy.profile %q: must be full, balanced, or readonly", c.Policy.Profile)
	}
	if _, err := c.AccessTokenDuration(); err != nil {
		return fmt.Errorf("invalid auth.access_token_ttl: %w", err)
	}
	if _, err := c.RefreshTokenDuration(); err != nil {
		return fmt.Errorf("invalid auth.refresh_token_ttl: %w", err)
	}
	if c.Policy.RateLimitPerMin < 0 {
		return fmt.Errorf("invalid policy.rate_limit_per_min %d: must be >= 0", c.Policy.RateLimitPerMin)
	}
	switch c.UI.OverlayMode {
	case "gui", "all":
	default:
		return fmt.Errorf("invalid ui.overlay_mode %q: must be gui or all", c.UI.OverlayMode)
	}
	return nil
}

// AccessTokenDuration parses auth.access_token_ttl.
func (c *Config) AccessTokenDuration() (time.Duration, error) {
	d, err := time.ParseDuration(c.Auth.AccessTokenTTL)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("must be a positive duration (got %q)", c.Auth.AccessTokenTTL)
	}
	return d, nil
}

// RefreshTokenDuration parses auth.refresh_token_ttl.
func (c *Config) RefreshTokenDuration() (time.Duration, error) {
	d, err := time.ParseDuration(c.Auth.RefreshTokenTTL)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("must be a positive duration (got %q)", c.Auth.RefreshTokenTTL)
	}
	return d, nil
}

// ListenAddr returns host:port properly formatted for IPv4, hostnames, and IPv6.
func (c *Config) ListenAddr() string {
	host := strings.Trim(strings.TrimSpace(c.Server.Host), "[]")
	return net.JoinHostPort(host, strconv.Itoa(c.Server.Port))
}
