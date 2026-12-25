package window

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

type fakeWindowPlatform struct {
	platform.Platform
	windows  []platform.WindowInfo
	launched []string
}

func (f *fakeWindowPlatform) ListWindows(_ context.Context, _ string) ([]platform.WindowInfo, error) {
	return f.windows, nil
}

func (f *fakeWindowPlatform) ManageWindow(_ context.Context, req platform.WindowManageRequest) (*platform.WindowInfo, error) {
	return &platform.WindowInfo{Handle: req.Handle, Title: "Managed"}, nil
}

func (f *fakeWindowPlatform) LaunchApp(_ context.Context, target, _, _ string) error {
	f.launched = append(f.launched, target)
	return nil
}

func newTestWindowClient(t *testing.T, mutCfg func(*config.PolicyConfig)) (*mcp.ClientSession, *fakeWindowPlatform, *policy.Engine) {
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

	plat := &fakeWindowPlatform{
		windows: []platform.WindowInfo{
			{Handle: 42, Title: "Editor", Process: "code.exe", PID: 1234},
		},
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "win-test", Version: "1.0.0"}, nil)
	Register(srv, tools.Dependencies{
		Policy:    pol,
		Platform:  plat,
		Registry:  tools.NewRegistry(),
		Transport: "stdio",
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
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

func TestWindowListManageAndResourceAudit(t *testing.T) {
	sess, _, pol := newTestWindowClient(t, nil)

	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "window_list", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("window_list failed: err=%v res=%+v", err, res)
	}
	var out windowListOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	if out.Count != 1 || out.Windows[0].Handle != 42 {
		t.Fatalf("unexpected window_list: %+v", out)
	}

	res, err = sess.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "window_manage",
		Arguments: map[string]any{"handle": 42, "action": "focus"},
	})
	if err != nil || res.IsError {
		t.Fatalf("window_manage failed: err=%v res=%+v", err, res)
	}

	// Reading host://windows/open must succeed and record an audit event.
	readRes, err := sess.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "host://windows/open"})
	if err != nil || len(readRes.Contents) != 1 || !strings.Contains(readRes.Contents[0].Text, "Editor") {
		t.Fatalf("ReadResource failed: err=%v res=%+v", err, readRes)
	}
	found := false
	for _, ev := range pol.RecentAudit(20) {
		if ev.Tool == "resource:open_windows" && ev.OK {
			found = true
		}
	}
	if !found {
		t.Fatal("expected resource:open_windows audit entry")
	}
}

func TestAppLaunchSecurityHardening(t *testing.T) {
	dir := t.TempDir()
	secretDir := filepath.Join(dir, "secret")
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(secretDir, "keys.txt")
	if err := os.WriteFile(secretFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	deniedFileInAllowed := filepath.Join(dir, "denied.txt")
	if err := os.WriteFile(deniedFileInAllowed, []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}

	sess, plat, _ := newTestWindowClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
		c.DeniedPaths = []string{secretDir, deniedFileInAllowed}
	})

	fileURI := "file://" + filepath.ToSlash(secretFile)
	if runtime.GOOS == "windows" {
		fileURI = "file:///" + filepath.ToSlash(secretFile)
	}

	blockedCases := []map[string]any{
		{"target": fileURI},                                        // file:// URI to denied path
		{"target": "shell:Startup"},                                // dangerous Windows shell URI scheme
		{"target": "ms-msdt:/id PCWDiagnostic"},                    // dangerous URI scheme
		{"target": "search-ms:query=foo"},                          // dangerous URI scheme
		{"target": "javascript:alert(1)"},                          // dangerous URI scheme
		{"target": `"` + secretFile + `"`},                         // quoted denied path
		{"target": `%WINDIR%\system32\cmd.exe`},                    // env var expansion bypass
		{"target": "denied.txt", "working_dir": dir},               // bare relative denied file in working_dir
	}

	for _, args := range blockedCases {
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "app_launch", Arguments: args})
		if err != nil {
			t.Fatalf("CallTool transport err: %v", err)
		}
		if !res.IsError {
			t.Fatalf("expected app_launch(%+v) to be blocked, got success", args)
		}
	}
	if len(plat.launched) != 0 {
		t.Fatalf("blocked app_launch cases should never reach LaunchApp, got %v", plat.launched)
	}

	// Legitimate HTTPS URL and bare app name must succeed.
	for _, args := range []map[string]any{
		{"target": "https://example.com/search?q=hello%20world"},
		{"target": "notepad"},
	} {
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "app_launch", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("expected app_launch(%+v) to succeed, err=%v res=%+v", args, err, res)
		}
	}
}
