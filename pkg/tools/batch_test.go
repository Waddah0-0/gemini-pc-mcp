package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
)

func TestRunBatchSkipsImagesOnErrorSubcall(t *testing.T) {
	reg := NewRegistry()
	reg.add("fail_with_image", true, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{
				&mcp.TextContent{Text: "something broke"},
				&mcp.ImageContent{Data: []byte{1, 2, 3}, MIMEType: "image/png"},
			},
		}, nil
	})
	reg.add("ok_with_image", true, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: `{"ok":true}`},
				&mcp.ImageContent{Data: []byte{4, 5, 6}, MIMEType: "image/png"},
			},
		}, nil
	})

	res, err := runBatch(context.Background(), reg, batchInput{
		Calls: []batchCallInput{
			{Tool: "fail_with_image"},
			{Tool: "ok_with_image"},
		},
	}, true)
	if err != nil {
		t.Fatalf("runBatch: %v", err)
	}

	var out batchOutput
	if err := json.Unmarshal(res.StructuredContent.(json.RawMessage), &out); err != nil {
		t.Fatalf("unmarshal batch output: %v", err)
	}
	if len(out.Results) != 2 || out.Results[0].OK || out.Results[0].Error != "something broke" || !out.Results[1].OK {
		t.Fatalf("unexpected batch results: %+v", out.Results)
	}

	imgCount := 0
	for _, c := range res.Content {
		if img, ok := c.(*mcp.ImageContent); ok {
			imgCount++
			if len(img.Data) != 3 || img.Data[0] != 4 {
				t.Fatalf("forwarded wrong image payload: %v", img.Data)
			}
		}
	}
	if imgCount != 1 {
		t.Fatalf("expected exactly 1 image (from ok_with_image only), got %d", imgCount)
	}
}

func TestRunBatchEmptyErrorTextAndStopOnError(t *testing.T) {
	reg := NewRegistry()
	calledSecond := false
	reg.add("empty_err", true, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{IsError: true}, nil
	})
	reg.add("second", true, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		calledSecond = true
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}}}, nil
	})

	res, err := runBatch(context.Background(), reg, batchInput{
		Calls:       []batchCallInput{{Tool: "empty_err"}, {Tool: "second"}},
		StopOnError: true,
	}, true)
	if err != nil {
		t.Fatalf("runBatch: %v", err)
	}
	if calledSecond {
		t.Fatal("StopOnError=true should not invoke second call")
	}
	var out batchOutput
	if err := json.Unmarshal(res.StructuredContent.(json.RawMessage), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 1 || out.Results[0].OK || out.Results[0].Error == "" {
		t.Fatalf("expected non-empty fallback error message, got %+v", out.Results)
	}
}

func TestBatchPropagatesEscCancelOnLastSubcallAndPause(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	cc := NewCancelController(50 * time.Millisecond)
	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Cancel: cc, Registry: reg, Transport: "stdio"}

	RegisterBatch(srv, deps)
	Register(srv, deps, &mcp.Tool{
		Name:        "slow_read",
		Title:       "Slow Read",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ struct{}) (map[string]bool, error) {
		go func() {
			time.Sleep(15 * time.Millisecond)
			cc.Trigger()
		}()
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch_read",
		Arguments: map[string]any{
			"calls": []any{map[string]any{"tool": "slow_read"}},
		},
	})
	if err != nil {
		t.Fatalf("CallTool transport error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected batch_read to return error on Esc cancel of last subcall, got %+v", res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "cancelled by user") {
		t.Fatalf("expected ErrUserCancelled message, got %q", text)
	}
}

func TestAuditArgsRedactionAndReadOnlyBatchContext(t *testing.T) {
	raw := []byte(`{"path":"/tmp/a","content":"super-secret-body","env":{"API_KEY":"123","TOKEN":"xyz"},"actions":[{"type":"type_text","text":"my-password"}]}`)
	summary := summarizeAuditArgs(raw)
	for _, leaked := range []string{"super-secret-body", "123", "xyz", "my-password"} {
		if strings.Contains(summary, leaked) {
			t.Fatalf("audit summary leaked secret %q: %s", leaked, summary)
		}
	}
	if !strings.Contains(summary, "[redacted 17 bytes]") || !strings.Contains(summary, "[redacted keys: API_KEY,TOKEN]") {
		t.Fatalf("unexpected redacted audit summary: %s", summary)
	}

	if IsReadOnlyBatch(context.Background()) {
		t.Fatal("plain context should not be read-only batch")
	}
	if !IsReadOnlyBatch(WithReadOnlyBatch(context.Background())) {
		t.Fatal("WithReadOnlyBatch context should report true")
	}
}

func TestDecodeInvokerSchemaValidationAndResourcePolicy(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.DisabledTools = []string{"clipboard_get"}
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Registry: reg, Cancel: NewCancelController(50 * time.Millisecond), Transport: "stdio"}

	type reqIn struct {
		Path string `json:"path"`
	}
	Register(srv, deps, &mcp.Tool{
		Name:        "need_path",
		Title:       "Need Path",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, in reqIn) (map[string]string, error) {
		return map[string]string{"path": in.Path}, nil
	})
	RegisterBatch(srv, deps)

	// batch and batch_read must not self-register in deps.Registry.
	if _, found, _ := reg.invoke(context.Background(), "batch", nil, false); found {
		t.Fatal("batch should not be registered in Registry")
	}

	// Missing required field must fail schema validation via decodeInvoker.
	if _, _, err := reg.invoke(context.Background(), "need_path", map[string]any{}, true); err == nil {
		t.Fatal("expected schema validation error for missing required path")
	}
	if res, found, err := reg.invoke(context.Background(), "need_path", map[string]any{"path": "/ok"}, true); !found || err != nil || res == nil {
		t.Fatalf("expected valid invoke to succeed, found=%v err=%v", found, err)
	}

	// Register a resource paired with disabled clipboard_get (must be hidden) and an enabled resource.
	RegisterResource(srv, deps, &mcp.Resource{URI: "host://clipboard/text", Name: "clip"}, "resource:clipboard", "clipboard_get",
		func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "host://clipboard/text", Text: "secret"}}}, nil
		})
	RegisterResource(srv, deps, &mcp.Resource{URI: "host://system/summary", Name: "sys"}, "resource:system_summary", "system_info",
		func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "host://system/summary", Text: "{}"}}}, nil
		})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	listRes, err := sess.ListResources(ctx, &mcp.ListResourcesParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listRes.Resources) != 1 || listRes.Resources[0].URI != "host://system/summary" {
		t.Fatalf("disabled paired tool resource should be hidden; got %+v", listRes.Resources)
	}

	// Reading enabled resource must record an audit event and honor Pause kill-switch.
	if _, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: "host://system/summary"}); err != nil {
		t.Fatalf("ReadResource failed: %v", err)
	}
	recent := pol.RecentAudit(10)
	foundAudit := false
	for _, ev := range recent {
		if ev.Tool == "resource:system_summary" && ev.OK {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("expected audit event for resource:system_summary, got %+v", recent)
	}

	pol.SetPaused(true)
	if _, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: "host://system/summary"}); err == nil {
		t.Fatal("expected paused policy to reject ReadResource")
	}
	pol.SetPaused(false)

	// Nil policy guard must not panic.
	nilSrv := mcp.NewServer(&mcp.Implementation{Name: "nil-pol", Version: "1.0.0"}, nil)
	nilReg := NewRegistry()
	Register(nilSrv, Dependencies{Registry: nilReg}, &mcp.Tool{
		Name:        "ping",
		Title:       "Ping",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ struct{}) (string, error) {
		return "pong", nil
	})
	if _, found, err := nilReg.invoke(context.Background(), "ping", nil, true); !found || err != nil {
		t.Fatalf("nil policy tool invoke failed: found=%v err=%v", found, err)
	}

	// batch_read must reject write tools.
	reg.add("writer", false, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		return nil, errors.New("should not run")
	})
	if _, _, err := reg.invoke(context.Background(), "writer", nil, true); err == nil {
		t.Fatal("expected readOnlyOnly invoke to reject write tool")
	}
}
