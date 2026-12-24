package tunnel

import (
	"bytes"
	"context"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStartNoneAndUnsupported(t *testing.T) {
	for _, prov := range []string{"", "none", "NONE"} {
		tun, err := Start(context.Background(), Options{Provider: prov})
		if err != nil {
			t.Fatalf("Start(%q): %v", prov, err)
		}
		if tun.Provider() != "none" || tun.PublicURL() != "" {
			t.Fatalf("unexpected noop tunnel: provider=%q url=%q", tun.Provider(), tun.PublicURL())
		}
		if err := tun.Close(); err != nil {
			t.Fatalf("noop Close: %v", err)
		}
	}

	if _, err := Start(context.Background(), Options{Provider: "bogus"}); err == nil {
		t.Fatal("expected error for unsupported provider")
	}
}

func TestNgrokDomainFlagInjectionRejected(t *testing.T) {
	for _, bad := range []string{"--config=evil.yml", "-flag", "bad domain.ngrok.app"} {
		if _, err := Start(context.Background(), Options{
			Provider:    "ngrok",
			LocalAddr:   "127.0.0.1:8765",
			NgrokDomain: bad,
		}); err == nil {
			t.Errorf("expected invalid ngrok domain %q to be rejected", bad)
		}
	}
}

func TestNgrokAddrMatches(t *testing.T) {
	good := [][2]string{
		{"http://127.0.0.1:8765", "127.0.0.1:8765"},
		{"127.0.0.1:8765", "127.0.0.1:8765"},
		{"http://localhost:8765/", "127.0.0.1:8765"},
		{"http://[::1]:8765", "127.0.0.1:8765"},
		{"http://127.0.0.1:8765", "[::1]:8765"},
	}
	for _, pair := range good {
		if !ngrokAddrMatches(pair[0], pair[1]) {
			t.Errorf("expected ngrokAddrMatches(%q, %q) = true", pair[0], pair[1])
		}
	}
	bad := [][2]string{
		{"http://localhost:8001", "127.0.0.1:8765"},
		{"http://192.168.1.10:8765", "127.0.0.1:8765"},
		{"not-an-addr", "127.0.0.1:8765"},
		{"", "127.0.0.1:8765"},
	}
	for _, pair := range bad {
		if ngrokAddrMatches(pair[0], pair[1]) {
			t.Errorf("expected ngrokAddrMatches(%q, %q) = false", pair[0], pair[1])
		}
	}
}

func TestParseNgrokLogLine(t *testing.T) {
	u, e := parseNgrokLogLine(`{"lvl":"info","msg":"started tunnel","url":"https://abc.ngrok-free.app/"}`)
	if u != "https://abc.ngrok-free.app" || e != "" {
		t.Fatalf("got url=%q err=%q", u, e)
	}
	u, e = parseNgrokLogLine(`{"lvl":"eror","err":"authentication failed"}`)
	if u != "" || e != "authentication failed" {
		t.Fatalf("got url=%q err=%q", u, e)
	}
	u, e = parseNgrokLogLine(`{"lvl":"crit","msg":"session closed"}`)
	if u != "" || e != "session closed" {
		t.Fatalf("got url=%q err=%q", u, e)
	}
	u, e = parseNgrokLogLine(`not json`)
	if u != "" || e != "" {
		t.Fatalf("expected empty for non-json, got url=%q err=%q", u, e)
	}
}

func TestTunnelRegexPatterns(t *testing.T) {
	if m := tryCloudflareRx.FindString("INF |  https://foo-bar-123.trycloudflare.com  |"); m != "https://foo-bar-123.trycloudflare.com" {
		t.Fatalf("tryCloudflareRx mismatch: %q", m)
	}
	if m := tsURLRx.FindString("Available on https://my-pc.tail1234.ts.net."); m != "https://my-pc.tail1234.ts.net" {
		t.Fatalf("tsURLRx mismatch: %q", m)
	}
	if m := tsActivateRx.FindString("Visit https://login.tailscale.com/f/funnel?node=abc to enable"); m != "https://login.tailscale.com/f/funnel?node=abc" {
		t.Fatalf("tsActivateRx mismatch: %q", m)
	}
}

func TestScanAndDrainLargeLines(t *testing.T) {
	// Line > 64KB (default bufio.Scanner limit) but < 1MB must be scanned cleanly.
	bigLine := strings.Repeat("a", 200*1024)
	var seen []string
	scanAndDrain(strings.NewReader(bigLine+"\nsecond\n"), func(line string) {
		seen = append(seen, line)
	})
	if len(seen) != 2 || len(seen[0]) != 200*1024 || seen[1] != "second" {
		t.Fatalf("unexpected scanned lines: count=%d firstLen=%d", len(seen), len(seen[0]))
	}

	// Line > 1MB must still drain the underlying reader to EOF so child pipes cannot deadlock.
	oversized := bytes.NewReader(append(bytes.Repeat([]byte("x"), 2*1024*1024), '\n'))
	scanAndDrain(oversized, func(string) {})
	if oversized.Len() != 0 {
		t.Fatalf("reader was not drained to EOF: %d bytes left", oversized.Len())
	}
}

func TestProcTunnelEarlyExitAndIdempotentClose(t *testing.T) {
	procCtx, cancel := context.WithCancel(context.Background())
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(procCtx, "cmd.exe", "/c", "exit", "1")
	} else {
		cmd = exec.CommandContext(procCtx, "sh", "-c", "exit 1")
	}
	configureTunnelCmd(cmd)
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("cmd.Start: %v", err)
	}
	pt := newProcTunnel("test", cmd, cancel)
	select {
	case <-pt.waitDone:
	case <-time.After(5 * time.Second):
		_ = pt.Close()
		t.Fatal("waitDone did not close after process exited")
	}
	if pt.waitErr == nil {
		t.Fatal("expected non-nil waitErr from exit 1")
	}
	// Close must be safe and idempotent even after waitDone already closed.
	_ = pt.Close()
	if err := pt.Close(); err != nil {
		t.Fatalf("second Close should return nil, got %v", err)
	}
}

func TestProcTunnelReadsPipesBeforeWait(t *testing.T) {
	procCtx, cancel := context.WithCancel(context.Background())
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(procCtx, "cmd.exe", "/c", "echo stdout-before-exit & echo stderr-before-exit 1>&2 & exit 1")
	} else {
		cmd = exec.CommandContext(procCtx, "sh", "-c", "echo stdout-before-exit; echo stderr-before-exit >&2; exit 1")
	}
	configureTunnelCmd(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatalf("StdoutPipe: %v", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		t.Fatalf("StderrPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("cmd.Start: %v", err)
	}

	outCh := make(chan string, 4)
	errCh := make(chan string, 4)
	pt := newProcTunnel(
		"test",
		cmd,
		cancel,
		func() {
			scanAndDrain(stdout, func(line string) {
				outCh <- strings.TrimSpace(line)
			})
		},
		func() {
			scanAndDrain(stderr, func(line string) {
				errCh <- strings.TrimSpace(line)
			})
		},
	)
	defer pt.Close()

	select {
	case <-pt.waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for process exit")
	}
	if pt.waitErr == nil {
		t.Fatal("expected non-nil waitErr from exit 1")
	}
	// Both stdout and stderr must already have been fully drained before waitDone closed.
	close(outCh)
	close(errCh)
	var gotOut, gotErr bool
	for line := range outCh {
		if strings.Contains(line, "stdout-before-exit") {
			gotOut = true
		}
	}
	for line := range errCh {
		if strings.Contains(line, "stderr-before-exit") {
			gotErr = true
		}
	}
	if !gotOut || !gotErr {
		t.Fatalf("missing pipe output before waitDone: gotOut=%v gotErr=%v", gotOut, gotErr)
	}
}
