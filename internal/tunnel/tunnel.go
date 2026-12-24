package tunnel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Options configures a tunnel session.
type Options struct {
	Provider    string // "none", "ngrok", "cloudflared", "tailscale"
	LocalAddr   string // e.g. "127.0.0.1:8765"
	NgrokDomain string // optional static ngrok domain
}

// Tunnel represents an active external HTTPS tunnel.
type Tunnel interface {
	PublicURL() string
	Provider() string
	Close() error
}

type noopTunnel struct{}

func (n *noopTunnel) PublicURL() string { return "" }
func (n *noopTunnel) Provider() string  { return "none" }
func (n *noopTunnel) Close() error      { return nil }

// Start launches the configured tunnel provider and blocks until the public HTTPS URL is ready.
func Start(ctx context.Context, opts Options) (Tunnel, error) {
	switch strings.ToLower(strings.TrimSpace(opts.Provider)) {
	case "", "none":
		return &noopTunnel{}, nil
	case "ngrok":
		return startNgrok(ctx, opts)
	case "cloudflared":
		return startCloudflared(ctx, opts)
	case "tailscale":
		return startTailscale(ctx, opts)
	default:
		return nil, fmt.Errorf("unsupported tunnel provider %q", opts.Provider)
	}
}

type procTunnel struct {
	provider  string
	publicURL string
	cmd       *exec.Cmd
	cancel    context.CancelFunc
	waitDone  chan struct{}
	waitErr   error
	once      sync.Once
}

func newProcTunnel(provider string, cmd *exec.Cmd, cancel context.CancelFunc, readers ...func()) *procTunnel {
	pt := &procTunnel{
		provider: provider,
		cmd:      cmd,
		cancel:   cancel,
		waitDone: make(chan struct{}),
	}
	var wg sync.WaitGroup
	for _, fn := range readers {
		if fn == nil {
			continue
		}
		wg.Add(1)
		go func(f func()) {
			defer wg.Done()
			f()
		}(fn)
	}
	go func() {
		wg.Wait()
		pt.waitErr = cmd.Wait()
		close(pt.waitDone)
	}()
	return pt
}

func (p *procTunnel) PublicURL() string { return p.publicURL }
func (p *procTunnel) Provider() string  { return p.provider }
func (p *procTunnel) Close() error {
	var err error
	p.once.Do(func() {
		if p.cancel != nil {
			p.cancel()
		}
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		if p.waitDone != nil {
			<-p.waitDone
			err = p.waitErr
		}
	})
	return err
}

const maxScannerLineBytes = 1024 * 1024 // 1 MB

// scanAndDrain reads lines up to 1 MB and always drains any remaining bytes so
// the child process never deadlocks on a full stdout/stderr pipe.
func scanAndDrain(r io.Reader, onLine func(string)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxScannerLineBytes)
	for sc.Scan() {
		onLine(sc.Text())
	}
	_, _ = io.Copy(io.Discard, r)
}

func findBinary(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), name)
		if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(candidate), ".exe") {
			candidate += ".exe"
		}
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s binary not found in PATH or beside gemini-pc-mcp", name)
}

func normalizeAddr(raw string) (host, port string, ok bool) {
	s := strings.TrimSpace(raw)
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", "", false
		}
		s = u.Host
	}
	s = strings.TrimRight(s, "/")
	h, p, err := net.SplitHostPort(s)
	if err != nil {
		return "", "", false
	}
	return strings.ToLower(strings.Trim(h, "[]")), p, true
}

func isLoopbackAddrHost(h string) bool {
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ngrokAddrMatches checks whether an ngrok tunnel's config.addr targets localAddr.
func ngrokAddrMatches(tunnelAddr, localAddr string) bool {
	th, tp, tok := normalizeAddr(tunnelAddr)
	lh, lp, lok := normalizeAddr(localAddr)
	if !tok || !lok || tp != lp {
		return false
	}
	if th == lh {
		return true
	}
	return isLoopbackAddrHost(th) && isLoopbackAddrHost(lh)
}

func parseNgrokLogLine(line string) (pubURL, errMsg string) {
	var entry map[string]any
	if json.Unmarshal([]byte(line), &entry) != nil {
		return "", ""
	}
	if u, ok := entry["url"].(string); ok && strings.HasPrefix(u, "https://") {
		pubURL = strings.TrimRight(u, "/")
	}
	if lvl, _ := entry["lvl"].(string); lvl == "eror" || lvl == "crit" {
		if msg, _ := entry["err"].(string); msg != "" {
			errMsg = msg
		} else if msg, _ := entry["msg"].(string); msg != "" {
			errMsg = msg
		}
	}
	return pubURL, errMsg
}

func startNgrok(ctx context.Context, opts Options) (Tunnel, error) {
	domain := strings.TrimSpace(opts.NgrokDomain)
	if domain != "" && (strings.HasPrefix(domain, "-") || strings.ContainsAny(domain, " \t\r\n")) {
		return nil, fmt.Errorf("invalid ngrok domain %q", domain)
	}
	bin, err := findBinary("ngrok")
	if err != nil {
		return nil, errors.New("ngrok binary not found in PATH — install ngrok or choose another tunnel provider")
	}

	args := []string{"http", "http://" + opts.LocalAddr, "--log=stdout", "--log-format=json"}
	if domain != "" {
		args = append(args, "--domain="+domain)
	}

	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, bin, args...)
	configureTunnelCmd(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start ngrok: %w", err)
	}

	urlCh := make(chan string, 1)
	errCh := make(chan string, 4)

	scanNgrok := func(r io.Reader) func() {
		return func() {
			scanAndDrain(r, func(line string) {
				u, e := parseNgrokLogLine(line)
				if u != "" {
					select {
					case urlCh <- u:
					default:
					}
				}
				if e != "" {
					select {
					case errCh <- e:
					default:
					}
				}
			})
		}
	}
	pt := newProcTunnel("ngrok", cmd, cancel, scanNgrok(stdout), scanNgrok(stderr))

	// Also poll ngrok's local inspector API as a fallback, matching opts.LocalAddr.
	pollCtx, pollCancel := context.WithTimeout(ctx, 20*time.Second)
	defer pollCancel()
	go func() {
		client := &http.Client{Timeout: 1 * time.Second}
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-pt.waitDone:
				return
			case <-ticker.C:
				resp, err := client.Get("http://127.0.0.1:4040/api/tunnels")
				if err != nil {
					continue
				}
				var payload struct {
					Tunnels []struct {
						PublicURL string `json:"public_url"`
						Config    struct {
							Addr string `json:"addr"`
						} `json:"config"`
					} `json:"tunnels"`
				}
				if json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&payload) == nil {
					for _, t := range payload.Tunnels {
						if strings.HasPrefix(t.PublicURL, "https://") && ngrokAddrMatches(t.Config.Addr, opts.LocalAddr) {
							select {
							case urlCh <- strings.TrimRight(t.PublicURL, "/"):
							default:
							}
							resp.Body.Close()
							return
						}
					}
				}
				resp.Body.Close()
			}
		}
	}()

	select {
	case pubURL := <-urlCh:
		pt.publicURL = pubURL
		return pt, nil
	case errMsg := <-errCh:
		_ = pt.Close()
		return nil, fmt.Errorf("ngrok failed: %s", errMsg)
	case <-pt.waitDone:
		_ = pt.Close()
		select {
		case errMsg := <-errCh:
			return nil, fmt.Errorf("ngrok failed: %s", errMsg)
		default:
		}
		if pt.waitErr != nil {
			return nil, fmt.Errorf("ngrok exited unexpectedly: %w", pt.waitErr)
		}
		return nil, errors.New("ngrok exited before public HTTPS URL became ready")
	case <-pollCtx.Done():
		_ = pt.Close()
		return nil, errors.New("timed out waiting for ngrok public HTTPS URL (have you run `ngrok config add-authtoken <token>`?)")
	}
}

var tryCloudflareRx = regexp.MustCompile(`https://[a-zA-Z0-9-]+\.trycloudflare\.com`)

func startCloudflared(ctx context.Context, opts Options) (Tunnel, error) {
	bin, err := findBinary("cloudflared")
	if err != nil {
		return nil, errors.New("cloudflared binary not found in PATH or beside gemini-pc-mcp — install cloudflared or use --tunnel ngrok")
	}

	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, bin, "tunnel", "--url", "http://"+opts.LocalAddr, "--protocol", "http2", "--no-autoupdate")
	configureTunnelCmd(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start cloudflared: %w", err)
	}

	var mu sync.Mutex
	var discoveredURL string
	var registered bool
	readyCh := make(chan string, 1)

	scan := func(r io.Reader) func() {
		return func() {
			scanAndDrain(r, func(line string) {
				mu.Lock()
				if discoveredURL == "" {
					if match := tryCloudflareRx.FindString(line); match != "" {
						discoveredURL = strings.TrimRight(match, "/")
					}
				}
				if strings.Contains(line, "Registered tunnel connection") {
					registered = true
				}
				if discoveredURL != "" && registered {
					u := discoveredURL
					mu.Unlock()
					select {
					case readyCh <- u:
					default:
					}
					return
				}
				mu.Unlock()
			})
		}
	}
	pt := newProcTunnel("cloudflared", cmd, cancel, scan(stdout), scan(stderr))

	waitCtx, waitCancel := context.WithTimeout(ctx, 30*time.Second)
	defer waitCancel()

	select {
	case pubURL := <-readyCh:
		pt.publicURL = pubURL
		return pt, nil
	case <-pt.waitDone:
		_ = pt.Close()
		if pt.waitErr != nil {
			return nil, fmt.Errorf("cloudflared exited unexpectedly: %w", pt.waitErr)
		}
		return nil, errors.New("cloudflared exited before tunnel edge connection became ready")
	case <-waitCtx.Done():
		_ = pt.Close()
		return nil, errors.New("timed out waiting for cloudflared tunnel edge connection")
	}
}

var (
	tsURLRx      = regexp.MustCompile(`https://[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*\.ts\.net`)
	tsActivateRx = regexp.MustCompile(`https://login\.tailscale\.com/\S+`)
)

func windowsTailscaleFallbackPath() string {
	progFiles := os.Getenv("ProgramFiles")
	if progFiles == "" {
		progFiles = `C:\Program Files`
	}
	return filepath.Join(progFiles, "Tailscale", "tailscale.exe")
}

func startTailscale(ctx context.Context, opts Options) (Tunnel, error) {
	bin, err := findBinary("tailscale")
	if err != nil && runtime.GOOS == "windows" {
		fallback := windowsTailscaleFallbackPath()
		if _, statErr := os.Stat(fallback); statErr == nil {
			bin = fallback
			err = nil
		}
	}
	if err != nil {
		return nil, errors.New("tailscale binary not found in PATH or Program Files\\Tailscale — install Tailscale first")
	}

	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, bin, "funnel", "http://"+opts.LocalAddr)
	configureTunnelCmd(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start tailscale funnel: %w", err)
	}

	urlCh := make(chan string, 1)
	errCh := make(chan string, 2)
	scan := func(r io.Reader) func() {
		return func() {
			scanAndDrain(r, func(line string) {
				if match := tsURLRx.FindString(line); match != "" {
					select {
					case urlCh <- strings.TrimRight(match, "/"):
					default:
					}
				}
				if act := tsActivateRx.FindString(line); act != "" {
					select {
					case errCh <- "Tailscale Funnel is not enabled on your tailnet yet. Open this URL to enable it, then retry: " + act:
					default:
					}
				}
			})
		}
	}
	pt := newProcTunnel("tailscale", cmd, cancel, scan(stdout), scan(stderr))

	waitCtx, waitCancel := context.WithTimeout(ctx, 25*time.Second)
	defer waitCancel()

	select {
	case pubURL := <-urlCh:
		pt.publicURL = pubURL
		return pt, nil
	case msg := <-errCh:
		_ = pt.Close()
		return nil, errors.New(msg)
	case <-pt.waitDone:
		_ = pt.Close()
		select {
		case msg := <-errCh:
			return nil, errors.New(msg)
		default:
		}
		if pt.waitErr != nil {
			return nil, fmt.Errorf("tailscale funnel exited unexpectedly: %w", pt.waitErr)
		}
		return nil, errors.New("tailscale funnel exited before public URL became ready")
	case <-waitCtx.Done():
		_ = pt.Close()
		return nil, errors.New("timed out waiting for tailscale funnel URL (ensure Tailscale is signed in and Funnel is enabled)")
	}
}
