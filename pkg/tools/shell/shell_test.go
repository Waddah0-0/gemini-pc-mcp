package shell

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

type fakeShellPlatform struct {
	platform.Platform
	procs     []platform.ProcessInfo
	killedPID uint32
}

func (f *fakeShellPlatform) ListProcesses(_ context.Context, _ string) ([]platform.ProcessInfo, error) {
	return f.procs, nil
}

func (f *fakeShellPlatform) KillProcess(_ context.Context, pid uint32, _ bool) error {
	f.killedPID = pid
	return nil
}

func newTestShellClient(t *testing.T, mutCfg func(*config.PolicyConfig), cc *tools.CancelController) (*mcp.ClientSession, *fakeShellPlatform, *policy.Engine) {
	t.Helper()
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	if mutCfg != nil {
		mutCfg(&cfg)
	}
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pol.Close() })

	plat := &fakeShellPlatform{
		procs: []platform.ProcessInfo{
			{PID: 100, Name: "alpha"},
			{PID: 200, Name: "beta"},
			{PID: 300, Name: "gamma"},
		},
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "shell-test", Version: "1.0.0"}, nil)
	Register(srv, tools.Dependencies{
		Policy:    pol,
		Platform:  plat,
		Cancel:    cc,
		Registry:  tools.NewRegistry(),
		Transport: "stdio",
	})

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess, plat, pol
}

func callShellTool(t *testing.T, sess *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return res
}

func fastShellName() string {
	if runtime.GOOS == "windows" {
		return "cmd"
	}
	return "sh"
}

func TestShellExecBasicAndEscCancel(t *testing.T) {
	cc := tools.NewCancelController(40 * time.Millisecond)
	sess, _, _ := newTestShellClient(t, nil, cc)

	res := callShellTool(t, sess, "shell_exec", map[string]any{
		"command": "echo hello_shell",
		"shell":   fastShellName(),
	})
	if res.IsError {
		t.Fatalf("shell_exec failed: %+v", res)
	}
	var out shellExecOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	if out.ExitCode != 0 || !strings.Contains(out.Stdout, "hello_shell") {
		t.Fatalf("unexpected shell_exec output: %+v", out)
	}

	// Trigger Esc cancellation mid-command and verify ErrUserCancelled is returned (not masked as ExitCode 1).
	sleepCmd := "ping -n 6 127.0.0.1 >nul"
	if runtime.GOOS != "windows" {
		sleepCmd = "sleep 5"
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		cc.Trigger()
	}()
	res = callShellTool(t, sess, "shell_exec", map[string]any{
		"command":     sleepCmd,
		"shell":       fastShellName(),
		"timeout_sec": 10,
	})
	if !res.IsError {
		t.Fatalf("expected Esc cancel to return IsError=true, got %+v", res)
	}
	errText := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(errText, "cancelled by user") {
		t.Fatalf("expected ErrUserCancelled, got %q", errText)
	}
}

func TestLimitedBufferAndTruncateOutputUTF8(t *testing.T) {
	lb := &limitedBuffer{limit: 16}
	_, _ = lb.Write([]byte("0123456789"))
	_, _ = lb.Write([]byte("abcdefghij"))
	if lb.dropped != 4 {
		t.Fatalf("expected 4 dropped bytes, got %d", lb.dropped)
	}
	if !strings.Contains(lb.String(), "0123456789abcdef") {
		t.Fatalf("unexpected limitedBuffer string: %q", lb.String())
	}

	// Multi-byte UTF-8 truncation without spilling.
	arabic := strings.Repeat("السلام", 80)
	trimmed, trunc, spillPath := truncateOutput(arabic, 100, "test", false)
	if !trunc || spillPath != "" {
		t.Fatalf("expected truncated=true spillPath='' got trunc=%v spill=%q", trunc, spillPath)
	}
	if !utf8.ValidString(trimmed) {
		t.Fatalf("truncated output broke UTF-8: %q", trimmed)
	}

	// Spilling creates a readable temp file.
	trimmed2, trunc2, spillPath2 := truncateOutput(arabic, 100, "test", true)
	if !trunc2 || spillPath2 == "" {
		t.Fatalf("expected spill file, got trunc=%v spill=%q", trunc2, spillPath2)
	}
	defer os.Remove(spillPath2)
	if !utf8.ValidString(trimmed2) {
		t.Fatal("spilled truncated output broke UTF-8")
	}
	if raw, err := os.ReadFile(spillPath2); err != nil || string(raw) != arabic {
		t.Fatalf("spill file mismatch: err=%v len=%d", err, len(raw))
	}
}

func TestShellSessionSplitCommandPolicyAndConcurrency(t *testing.T) {
	sess, _, _ := newTestShellClient(t, func(c *config.PolicyConfig) {
		c.Profile = config.ProfileBalanced
	}, nil)

	startRes := callShellTool(t, sess, "shell_session_start", map[string]any{
		"shell": fastShellName(),
	})
	if startRes.IsError {
		t.Fatalf("shell_session_start failed: %+v", startRes)
	}
	var started sessionStartOutput
	if err := json.Unmarshal([]byte(startRes.Content[0].(*mcp.TextContent).Text), &started); err != nil {
		t.Fatal(err)
	}

	// Split-command balanced policy bypass attempt: "disk" + "part" must be blocked on second chunk!
	res1 := callShellTool(t, sess, "shell_session_send", map[string]any{
		"session_id":     started.SessionID,
		"input":          "disk",
		"append_newline": false,
		"wait_ms":        50,
	})
	if res1.IsError {
		t.Fatalf("first benign chunk should not fail: %+v", res1)
	}
	res2 := callShellTool(t, sess, "shell_session_send", map[string]any{
		"session_id":     started.SessionID,
		"input":          "part",
		"append_newline": true,
		"wait_ms":        50,
	})
	if !res2.IsError {
		t.Fatalf("expected split command 'disk'+'part' to be blocked by balanced policy, got %+v", res2)
	}

	// Concurrent send + close must not race under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = sess.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "shell_session_send",
			Arguments: map[string]any{
				"session_id": started.SessionID,
				"input":      "echo hi",
				"wait_ms":    50,
			},
		})
	}()
	go func() {
		defer wg.Done()
		_, _ = sess.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "shell_session_close",
			Arguments: map[string]any{"session_id": started.SessionID},
		})
	}()
	wg.Wait()
}

func TestSessionManagerReapsExitedSessions(t *testing.T) {
	mgr := newSessionManager()
	now := time.Now()
	for i := 0; i < maxConcurrentSessions; i++ {
		id := "sh_dead_" + string(rune('a'+i))
		mgr.sessions[id] = &interactiveSession{
			id:         id,
			exited:     true,
			exitedAt:   now.Add(-5 * time.Second),
			lastActive: now.Add(-5 * time.Second),
		}
	}
	mgr.mu.Lock()
	reaped := mgr.reapLocked(now, true)
	remaining := len(mgr.sessions)
	mgr.mu.Unlock()
	if len(reaped) != maxConcurrentSessions || remaining != 0 {
		t.Fatalf("expected all %d drained exited sessions reaped, reaped=%d remaining=%d", maxConcurrentSessions, len(reaped), remaining)
	}
}

func TestProcessListAndKillGuards(t *testing.T) {
	sess, plat, _ := newTestShellClient(t, nil, nil)

	res := callShellTool(t, sess, "process_list", map[string]any{"limit": 2})
	if res.IsError {
		t.Fatalf("process_list failed: %+v", res)
	}
	var listOut processListOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &listOut); err != nil {
		t.Fatal(err)
	}
	if listOut.Total != 3 || len(listOut.Processes) != 2 {
		t.Fatalf("unexpected process_list output: %+v", listOut)
	}

	// PID 0 and self PID must be rejected.
	if res := callShellTool(t, sess, "process_kill", map[string]any{"pid": 0}); !res.IsError {
		t.Fatal("expected pid=0 to fail")
	}
	if res := callShellTool(t, sess, "process_kill", map[string]any{"pid": os.Getpid()}); !res.IsError {
		t.Fatal("expected self-PID kill to fail")
	}
	sysPID := 1
	if runtime.GOOS == "windows" {
		sysPID = 4
	}
	if res := callShellTool(t, sess, "process_kill", map[string]any{"pid": sysPID}); !res.IsError {
		t.Fatalf("expected critical system PID %d kill to fail", sysPID)
	}

	// Normal PID succeeds.
	if res := callShellTool(t, sess, "process_kill", map[string]any{"pid": 99999}); res.IsError || plat.killedPID != 99999 {
		t.Fatalf("expected normal process_kill to succeed, res=%+v killed=%d", res, plat.killedPID)
	}
}
