package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/auth"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/overlay"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/server"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/tray"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/tunnel"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	var err error
	switch os.Args[1] {
	case "start":
		err = cmdStart(os.Args[2:])
	case "init":
		err = cmdInit(os.Args[2:])
	case "doctor":
		err = cmdDoctor(os.Args[2:])
	case "revoke":
		err = cmdRevoke(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Printf("gemini-pc-mcp %s (%s/%s, %s)\n", server.Version, runtime.GOOS, runtime.GOARCH, runtime.Version())
		return
	case "help", "-h", "--help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "Unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`gemini-pc-mcp — Full-control Computer-Use MCP Server for the Gemini App & MCP Clients

Usage:
  gemini-pc-mcp <command> [flags]

Commands:
  start      Start the MCP server (Streamable HTTP + OAuth 2.1, or local stdio)
  init       Generate a default config.yaml file
  doctor     Run diagnostics (OS, desktop session, shell, tunnels, config)
  revoke     Revoke all paired OAuth clients and active tokens
  version    Print version information

Quickstart (Gemini Web / Mobile App):
  gemini-pc-mcp start --tunnel ngrok

Quickstart (Local Stdio — Gemini CLI / Claude Desktop / Cursor):
  gemini-pc-mcp start --transport stdio
`)
}

func cmdStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ExitOnError)
	cfgPath := fs.String("config", "", "Path to config.yaml")
	transport := fs.String("transport", "http", "Transport mode: http (Gemini App / remote) or stdio (local CLI/IDE)")
	host := fs.String("host", "", "Local bind host (default 127.0.0.1)")
	port := fs.Int("port", 0, "Local listen port (default 8765)")
	tunnelProv := fs.String("tunnel", "", "HTTPS tunnel provider: none, ngrok, cloudflared, or tailscale")
	ngrokDomain := fs.String("ngrok-domain", "", "Optional static ngrok domain")
	publicURL := fs.String("public-url", "", "External HTTPS base URL (when using your own tunnel/proxy)")
	profile := fs.String("profile", "", "Permission profile: full, balanced, or readonly")
	passphrase := fs.String("passphrase", "", "Optional consent passphrase (overrides random Pairing PIN; prefer GEMINI_PC_MCP_PASSPHRASE or config.yaml to avoid CLI exposure)")
	noOverlay := fs.Bool("no-overlay", false, "Disable the glowing screen-edge overlay while Gemini controls your PC")
	noSmoothMouse := fs.Bool("no-smooth-mouse", false, "Disable smooth eased mouse animation (teleport cursor instantly)")
	enableTray := fs.Bool("tray", false, "Show system tray controls when supported by the platform")
	_ = fs.Parse(args)

	portFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			portFlagSet = true
		}
	})

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *host != "" {
		cfg.Server.Host = *host
	}
	if portFlagSet {
		cfg.Server.Port = *port
	}
	if *tunnelProv != "" {
		cfg.Tunnel.Provider = strings.ToLower(strings.TrimSpace(*tunnelProv))
	}
	if *ngrokDomain != "" {
		cfg.Tunnel.NgrokDomain = *ngrokDomain
	}
	if *publicURL != "" {
		cfg.Server.PublicURL = strings.TrimRight(strings.TrimSpace(*publicURL), "/")
	}
	if *profile != "" {
		cfg.Policy.Profile = strings.ToLower(strings.TrimSpace(*profile))
	}
	if *passphrase != "" {
		cfg.Auth.Passphrase = *passphrase
	}
	if *noOverlay {
		f := false
		cfg.UI.OverlayEnabled = &f
	}
	if *noSmoothMouse {
		f := false
		cfg.UI.SmoothMouse = &f
	}
	if *enableTray {
		t := true
		cfg.UI.TrayEnabled = &t
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	plat := platform.New()
	defer plat.Close()
	_ = plat.InitDPI()
	plat.SetSmoothMouse(cfg.UI.SmoothMouseActive())

	pol, err := policy.New(cfg.Policy)
	if err != nil {
		return err
	}
	defer pol.Close()

	cancelCtrl := tools.NewCancelController(3500 * time.Millisecond)

	ov := overlay.New(overlay.Options{
		Enabled:         cfg.UI.OverlayActive(),
		HideInCapture:   cfg.UI.HideOverlayInCapture,
		BorderColorHex:  cfg.UI.BorderColor,
		BorderThickness: cfg.UI.BorderThickness,
		IdleHideAfter:   time.Duration(cfg.UI.IdleHideSec) * time.Second,
		OnCancel: func() {
			cancelCtrl.Trigger()
		},
	})
	defer ov.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mode := strings.ToLower(strings.TrimSpace(*transport))
	buildMCPServer := func(pubURL string) *mcp.Server {
		return server.NewMCPServer(tools.Dependencies{
			Policy:    pol,
			Platform:  plat,
			Transport: mode,
			PublicURL: pubURL,
			Cancel:    cancelCtrl,
			OnActivity: func(toolName, label string) {
				if toolName == "notify" {
					// Notifications typically signal the end of a task; drop the border right away.
					ov.Hide()
					return
				}
				if cfg.UI.OverlayMode == "all" || tools.IsGUITool(toolName) {
					ov.Pulse(label)
				} else {
					// Keep an already-active GUI overlay alive across mid-task shell/window lookups,
					// while keeping pure background tasks completely invisible.
					ov.Extend(label)
				}
			},
		})
	}

	if mode == "stdio" {
		mcpSrv := buildMCPServer(cfg.Server.PublicURL)
		if w, ok := plat.(interface{ Warmup() }); ok {
			w.Warmup()
		}
		return server.RunStdio(ctx, mcpSrv)
	}
	if mode != "http" {
		return fmt.Errorf("unsupported --transport %q: must be http or stdio", mode)
	}

	dataDir, err := config.DataDir()
	if err != nil {
		return err
	}
	authStore, err := auth.NewStore(filepath.Join(dataDir, "oauth_state.dat"))
	if err != nil {
		return err
	}
	authSrv, err := auth.NewServer(auth.Options{
		Config:        cfg.Auth,
		PolicyProfile: cfg.Policy.Profile,
		PublicURL:     cfg.Server.PublicURL,
		Store:         authStore,
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr())
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddr(), err)
	}
	if w, ok := plat.(interface{ Warmup() }); ok {
		w.Warmup()
	}

	liveHandler := &swappableHandler{}
	httpSrv := &http.Server{
		Handler:           liveHandler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	if cfg.Tunnel.Provider != "none" {
		fmt.Printf("Starting %s tunnel to %s...\n", cfg.Tunnel.Provider, ln.Addr().String())
		t, tErr := tunnel.Start(ctx, tunnel.Options{
			Provider:    cfg.Tunnel.Provider,
			LocalAddr:   ln.Addr().String(),
			NgrokDomain: cfg.Tunnel.NgrokDomain,
		})
		if tErr != nil {
			_ = httpSrv.Close()
			return tErr
		}
		defer t.Close()
		if cfg.Server.PublicURL == "" && t.PublicURL() != "" {
			cfg.Server.PublicURL = t.PublicURL()
			authSrv.SetPublicURL(t.PublicURL())
		}
	}

	// Construct the MCP server after tunnel discovery so Implementation.Icons
	// includes the live HTTPS /icon.png and /icon.svg URLs.
	mcpSrv := buildMCPServer(authSrv.PublicURL())
	liveHandler.Set(server.NewHTTPHandler(mcpSrv, authSrv, pol))

	printBanner(cfg, ln.Addr().String(), authSrv)

	if cfg.UI.TrayActive() {
		dashURL := fmt.Sprintf("http://%s/ui", ln.Addr().String())
		trayIcon := tray.New(tray.Callbacks{
			IsPaused: pol.Paused,
			TogglePause: func() bool {
				next := !pol.Paused()
				pol.SetPaused(next)
				return next
			},
			OpenDashboard: func() {
				_ = plat.LaunchApp(context.Background(), dashURL, "", "")
			},
			CopyMCPURL: func() {
				u := authSrv.PublicURL()
				if u != "" {
					u += "/mcp"
				} else {
					u = fmt.Sprintf("http://%s/mcp", ln.Addr().String())
				}
				_ = plat.ClipboardSet(context.Background(), u)
			},
			CopyPIN: func() {
				pin, isPass := authSrv.PairingSecret()
				if !isPass && pin != "" {
					_ = plat.ClipboardSet(context.Background(), pin)
				}
			},
			Quit: stop,
		})
		defer trayIcon.Close()
	}

	select {
	case <-ctx.Done():
		fmt.Println("\nShutting down gemini-pc-mcp...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			_ = httpSrv.Close()
			return err
		}
		return nil
	case serveErr := <-errCh:
		return serveErr
	}
}

type swappableHandler struct {
	h atomic.Pointer[http.Handler]
}

func (s *swappableHandler) Set(h http.Handler) {
	s.h.Store(&h)
}

func (s *swappableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p := s.h.Load(); p != nil {
		(*p).ServeHTTP(w, r)
		return
	}
	http.Error(w, "server starting", http.StatusServiceUnavailable)
}

func printBanner(cfg *config.Config, listenAddr string, authSrv *auth.Server) {
	pub := authSrv.PublicURL()
	pin, isPass := authSrv.PairingSecret()

	fmt.Println()
	fmt.Printf("  gemini-pc-mcp %s is running\n", server.Version)
	fmt.Println("  ──────────────────────────────────────────────────────────")
	fmt.Printf("  Policy Profile  : %s\n", cfg.Policy.Profile)
	fmt.Printf("  Local Dashboard : http://%s/ui\n", listenAddr)
	if pub != "" {
		fmt.Printf("  Public MCP URL  : %s/mcp\n", pub)
	} else {
		fmt.Printf("  Local MCP URL   : http://%s/mcp (expose via HTTPS tunnel for Gemini App)\n", listenAddr)
	}
	if isPass {
		fmt.Println("  Auth Gate       : Custom passphrase (from config/flag)")
	} else {
		fmt.Printf("  Pairing PIN     : %s  (enter on OAuth consent page)\n", pin)
	}
	if cfg.Policy.AuditLogPath != "" {
		fmt.Printf("  Audit Log       : %s\n", cfg.Policy.AuditLogPath)
	}
	fmt.Println("  ──────────────────────────────────────────────────────────")
	if pub != "" {
		fmt.Println("  In Gemini (gemini.google.com): Settings -> Connected Apps -> Add a custom app")
		fmt.Printf("  Paste: %s/mcp\n", pub)
	}
	fmt.Println("  Press Ctrl+C to stop (instant kill-switch).")
	fmt.Println()
}

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	output := fs.String("output", "", "Output config path (default: per-user application config directory)")
	force := fs.Bool("force", false, "Overwrite existing config file")
	_ = fs.Parse(args)

	target := *output
	if target == "" {
		p, err := config.DefaultConfigPath()
		if err != nil {
			return err
		}
		target = p
	}
	if !*force {
		if _, err := os.Stat(target); err == nil {
			return fmt.Errorf("config already exists at %s (pass --force to overwrite)", target)
		}
	}
	if err := config.Save(target, config.DefaultConfig()); err != nil {
		return err
	}
	fmt.Printf("Created default configuration at %s\n", target)
	return nil
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	cfgPath := fs.String("config", "", "Path to config.yaml")
	_ = fs.Parse(args)

	fmt.Printf("gemini-pc-mcp doctor (%s/%s)\n", runtime.GOOS, runtime.GOARCH)
	fmt.Println("────────────────────────────────────────")

	plat := platform.New()
	defer plat.Close()
	if err := plat.InitDPI(); err != nil {
		if runtime.GOOS == "linux" {
			fmt.Printf("[WARN] X11 desktop session: %v\n", err)
		} else {
			fmt.Printf("[WARN] DPI awareness: %v\n", err)
		}
	} else if runtime.GOOS == "linux" {
		displays, err := plat.ListDisplays(context.Background())
		if err != nil {
			fmt.Printf("[WARN] X11 displays: %v\n", err)
		} else {
			fmt.Printf("[OK]   X11 desktop session (%d display(s))\n", len(displays))
		}
	} else {
		fmt.Println("[OK]   DPI awareness initialized")
	}

	info, err := plat.SystemInfo(context.Background())
	if err != nil {
		fmt.Printf("[FAIL] System info: %v\n", err)
	} else {
		fmt.Printf("[OK]   Host: %s (%d CPUs, %d MB RAM)\n", info.Hostname, info.NumCPU, info.TotalMemoryMB)
	}

	if _, err := plat.ClipboardGet(context.Background()); err != nil {
		fmt.Printf("[WARN] Clipboard access: %v\n", err)
	} else {
		fmt.Println("[OK]   Clipboard accessible")
	}

	shellBins := []string{"pwsh", "powershell.exe", "cmd.exe"}
	if runtime.GOOS == "linux" {
		shellBins = []string{"sh", "bash", "zsh", "pwsh"}
	}
	for _, shellBin := range shellBins {
		if p, err := exec.LookPath(shellBin); err == nil {
			fmt.Printf("[OK]   Shell available: %s (%s)\n", shellBin, p)
		}
	}

	foundTunnel := false
	for _, tBin := range []string{"ngrok", "cloudflared", "tailscale"} {
		if p, err := exec.LookPath(tBin); err == nil {
			fmt.Printf("[OK]   Tunnel available: %s (%s)\n", tBin, p)
			foundTunnel = true
		}
	}
	if !foundTunnel {
		fmt.Println("[WARN] No tunnel CLI found in PATH (install ngrok, cloudflared, or tailscale for remote Gemini App access)")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Printf("[FAIL] Config: %v\n", err)
	} else {
		fmt.Printf("[OK]   Config valid (profile=%s, listen=%s)\n", cfg.Policy.Profile, cfg.ListenAddr())
	}

	if dir, err := config.DataDir(); err == nil {
		if st, err := auth.NewStore(filepath.Join(dir, "oauth_state.dat")); err == nil {
			c, a, r := st.Stats()
			fmt.Printf("[OK]   OAuth store: %d clients, %d access tokens, %d refresh tokens\n", c, a, r)
		}
	}
	return nil
}

func revokeViaRunningDaemon(listenAddr string) (handled bool, err error) {
	client := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequest(http.MethodPost, "http://"+listenAddr+"/api/revoke", nil)
	if err != nil {
		return false, nil
	}
	req.Header.Set("X-Requested-With", "gemini-pc-mcp")
	resp, err := client.Do(req)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return true, fmt.Errorf("running daemon returned HTTP %d on /api/revoke", resp.StatusCode)
	}
	return true, nil
}

func cmdRevoke(args []string) error {
	fs := flag.NewFlagSet("revoke", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to config.yaml")
	host := fs.String("host", "", "Local bind host of running daemon (default from config)")
	port := fs.Int("port", 0, "Local listen port of running daemon (default from config)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		if *cfgPath != "" {
			return err
		}
		cfg = config.DefaultConfig()
	}
	if *host != "" {
		cfg.Server.Host = *host
	}
	if *port > 0 {
		cfg.Server.Port = *port
	}

	if handled, err := revokeViaRunningDaemon(cfg.ListenAddr()); handled {
		if err != nil {
			return err
		}
		fmt.Println("All OAuth tokens and dynamically registered clients have been revoked (active daemon updated).")
		return nil
	}

	dir, err := config.DataDir()
	if err != nil {
		return err
	}
	st, err := auth.NewStore(filepath.Join(dir, "oauth_state.dat"))
	if err != nil {
		return err
	}
	if err := st.RevokeAll(); err != nil {
		return err
	}
	fmt.Println("All OAuth tokens and dynamically registered clients have been revoked.")
	return nil
}
