package system

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

type fakeSystemPlatform struct {
	platform.Platform
	clipText   string
	lastNotify string
	lastMedia  string
	lastPower  string
}

func (f *fakeSystemPlatform) SystemInfo(_ context.Context) (*platform.SystemInfo, error) {
	return &platform.SystemInfo{Hostname: "test-host", OS: "test", NumCPU: 4}, nil
}

func (f *fakeSystemPlatform) ClipboardGet(_ context.Context) (string, error) {
	return f.clipText, nil
}

func (f *fakeSystemPlatform) ClipboardSet(_ context.Context, text string) error {
	f.clipText = text
	return nil
}

func (f *fakeSystemPlatform) Notify(_ context.Context, title, message string) error {
	f.lastNotify = title + ":" + message
	return nil
}

func (f *fakeSystemPlatform) MediaControl(_ context.Context, action string, _ int) error {
	f.lastMedia = action
	return nil
}

func (f *fakeSystemPlatform) PowerAction(_ context.Context, action string, _ int) error {
	f.lastPower = action
	return nil
}

func newTestSystemClient(t *testing.T, mutCfg func(*config.PolicyConfig), clip string) (*mcp.ClientSession, *fakeSystemPlatform, *policy.Engine) {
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

	plat := &fakeSystemPlatform{clipText: clip}
	srv := mcp.NewServer(&mcp.Implementation{Name: "sys-test", Version: "1.0.0"}, nil)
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

func TestSystemToolsClipboardCapAndAuditRedaction(t *testing.T) {
	hugeClip := strings.Repeat("A", 1024)
	sess, plat, pol := newTestSystemClient(t, func(c *config.PolicyConfig) {
		c.MaxOutputBytes = 128
	}, hugeClip)

	// system_info
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "system_info", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("system_info failed: err=%v res=%+v", err, res)
	}
	var sysOut systemInfoOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &sysOut); err != nil {
		t.Fatal(err)
	}
	if sysOut.Info == nil || sysOut.Info.Hostname != "test-host" {
		t.Fatalf("unexpected system_info: %+v", sysOut)
	}

	// clipboard_get must cap output to MaxOutputBytes.
	res, err = sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "clipboard_get", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("clipboard_get failed: err=%v res=%+v", err, res)
	}
	var clipOut clipboardGetOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &clipOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(clipOut.Text, "truncated") || len(clipOut.Text) >= len(hugeClip) {
		t.Fatalf("expected truncated clipboard_get output, got len=%d", len(clipOut.Text))
	}

	// host://clipboard/text resource must also cap output AND record audit.
	readRes, err := sess.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "host://clipboard/text"})
	if err != nil || len(readRes.Contents) != 1 || !strings.Contains(readRes.Contents[0].Text, "truncated") {
		t.Fatalf("host://clipboard/text failed or uncapped: err=%v res=%+v", err, readRes)
	}

	// clipboard_set must redact secret text in audit logs!
	res, err = sess.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "clipboard_set",
		Arguments: map[string]any{"text": "my-secret-password-999"},
	})
	if err != nil || res.IsError || plat.clipText != "my-secret-password-999" {
		t.Fatalf("clipboard_set failed: err=%v res=%+v", err, res)
	}
	for _, ev := range pol.RecentAudit(20) {
		if strings.Contains(ev.Args, "my-secret-password-999") {
			t.Fatalf("clipboard_set leaked plaintext secret to audit log: %+v", ev)
		}
	}

	// notify, media_control, system_power
	if res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "notify", Arguments: map[string]any{"title": "Hi", "message": "Done"}}); err != nil || res.IsError || plat.lastNotify != "Hi:Done" {
		t.Fatalf("notify failed: err=%v res=%+v", err, res)
	}
	if res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "media_control", Arguments: map[string]any{"action": "mute"}}); err != nil || res.IsError || plat.lastMedia != "mute" {
		t.Fatalf("media_control failed: err=%v res=%+v", err, res)
	}
	if res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "system_power", Arguments: map[string]any{"action": "lock"}}); err != nil || res.IsError || plat.lastPower != "lock" {
		t.Fatalf("system_power failed: err=%v res=%+v", err, res)
	}
}

func TestDisabledClipboardToolHidesClipboardResource(t *testing.T) {
	sess, _, _ := newTestSystemClient(t, func(c *config.PolicyConfig) {
		c.DisabledTools = []string{"clipboard_get"}
	}, "secret-clip")

	listRes, err := sess.ListResources(t.Context(), &mcp.ListResourcesParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range listRes.Resources {
		if r.URI == "host://clipboard/text" {
			t.Fatal("host://clipboard/text should be hidden when clipboard_get is disabled")
		}
	}
}
