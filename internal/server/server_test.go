package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/auth"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

func TestMCPToolsAndLoopbackIsolation(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Policy.AuditLogPath = ""

	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	defer pol.Close()

	mcpSrv := NewMCPServer(tools.Dependencies{
		Policy:    pol,
		Platform:  platform.New(),
		Transport: "http",
	})

	store, _ := auth.NewStore("")
	authSrv, err := auth.NewServer(auth.Options{
		Config:        cfg.Auth,
		PolicyProfile: cfg.Policy.Profile,
		Store:         store,
	})
	if err != nil {
		t.Fatalf("auth.NewServer: %v", err)
	}

	// Verify /ui blocks proxied (tunneled) requests with 403.
	ts := httptest.NewServer(NewHTTPHandler(mcpSrv, authSrv, pol))
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/ui", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.5")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /ui proxied: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for proxied /ui, got %d", resp.StatusCode)
	}

	// Direct loopback /ui succeeds.
	resp, err = http.Get(ts.URL + "/ui")
	if err != nil {
		t.Fatalf("GET /ui direct: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for direct loopback /ui, got %d", resp.StatusCode)
	}

	// In-memory MCP client/server session test covering tools & resources.
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := mcpSrv.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	// List tools (Phase 1 + Phase 2 = 25 tools).
	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) < 24 {
		t.Fatalf("expected >= 24 Phase 1+2 tools, got %d", len(listRes.Tools))
	}

	// Test screen_info and the default screen_capture image plus coordinate metadata.
	dispRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_info",
		Arguments: map[string]any{},
	})
	if err != nil || dispRes.IsError {
		t.Fatalf("screen_info failed: err=%v res=%+v", err, dispRes)
	}

	capRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{"max_width": 640, "quality": 60},
	})
	if err != nil || capRes.IsError {
		t.Fatalf("screen_capture failed: err=%v res=%+v", err, capRes)
	}
	if len(capRes.Content) != 2 {
		t.Fatalf("expected an ImageContent and metadata from screen_capture, got %d items", len(capRes.Content))
	}
	if image, ok := capRes.Content[0].(*mcp.ImageContent); !ok || image.MIMEType != "image/jpeg" || len(image.Data) == 0 {
		t.Fatalf("expected a non-empty image/jpeg result, got %#v", capRes.Content[0])
	}
	metadataContent, ok := capRes.Content[1].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected JSON metadata from screen_capture, got %#v", capRes.Content[1])
	}
	var captureMetadata map[string]any
	if err := json.Unmarshal([]byte(metadataContent.Text), &captureMetadata); err != nil {
		t.Fatalf("decode screenshot metadata: %v", err)
	}
	for _, field := range []string{"image_width", "image_height", "origin_x", "origin_y", "source_width", "source_height", "scale_x", "scale_y"} {
		if _, ok := captureMetadata[field]; !ok {
			t.Errorf("screen_capture metadata is missing %q: %#v", field, captureMetadata)
		}
	}
	if _, ok := captureMetadata["screenshot_path"]; ok {
		t.Fatalf("default screen_capture unexpectedly saved a temporary file: %#v", captureMetadata)
	}
	if _, ok := captureMetadata["ocr_text"]; ok {
		t.Fatalf("default screen_capture unexpectedly ran OCR: %#v", captureMetadata)
	}

	// Test window_list.
	winRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "window_list",
		Arguments: map[string]any{},
	})
	if err != nil || winRes.IsError {
		t.Fatalf("window_list failed: err=%v res=%+v", err, winRes)
	}

	// Test interactive shell session lifecycle.
	startRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "shell_session_start",
		Arguments: map[string]any{"shell": "cmd"},
	})
	if err != nil || startRes.IsError {
		t.Fatalf("shell_session_start failed: err=%v res=%+v", err, startRes)
	}
	var started struct {
		SessionID string `json:"session_id"`
	}
	bStart, _ := json.Marshal(startRes.StructuredContent)
	_ = json.Unmarshal(bStart, &started)
	if started.SessionID == "" {
		t.Fatalf("empty session_id: %s", string(bStart))
	}
	sendRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "shell_session_send",
		Arguments: map[string]any{"session_id": started.SessionID, "input": "echo phase2-session-ok", "wait_ms": 600},
	})
	if err != nil || sendRes.IsError {
		t.Fatalf("shell_session_send failed: err=%v res=%+v", err, sendRes)
	}
	bSend, _ := json.Marshal(sendRes.StructuredContent)
	if !strings.Contains(string(bSend), "phase2-session-ok") {
		t.Fatalf("expected phase2-session-ok in session output, got %s", string(bSend))
	}
	if closeRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "shell_session_close",
		Arguments: map[string]any{"session_id": started.SessionID},
	}); err != nil || closeRes.IsError {
		t.Fatalf("shell_session_close failed: err=%v res=%+v", err, closeRes)
	}

	// Test fs_write -> fs_edit -> fs_read roundtrip.
	tmpFile := filepath.Join(t.TempDir(), "hello.txt")
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fs_write",
		Arguments: map[string]any{"path": tmpFile, "content": "hello world\nsecond line\n"},
	}); err != nil || res.IsError {
		t.Fatalf("fs_write failed: err=%v res=%+v", err, res)
	}

	if res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fs_edit",
		Arguments: map[string]any{"path": tmpFile, "old_text": "world", "new_text": "gemini"},
	}); err != nil || res.IsError {
		t.Fatalf("fs_edit failed: err=%v res=%+v", err, res)
	}

	readRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fs_read",
		Arguments: map[string]any{"path": tmpFile},
	})
	if err != nil || readRes.IsError {
		t.Fatalf("fs_read failed: err=%v res=%+v", err, readRes)
	}
	raw, _ := json.Marshal(readRes.StructuredContent)
	if !strings.Contains(string(raw), "hello gemini") {
		t.Fatalf("expected edited content, got %s", string(raw))
	}

	// Test fs_read returning native ImageContent for PNG files.
	tmpImg := filepath.Join(t.TempDir(), "dot.png")
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	if err := os.WriteFile(tmpImg, pngBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("write test png: %v", err)
	}
	imgRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fs_read",
		Arguments: map[string]any{"path": tmpImg},
	})
	if err != nil || imgRes.IsError {
		t.Fatalf("fs_read image failed: err=%v res=%+v", err, imgRes)
	}
	if len(imgRes.Content) < 2 {
		t.Fatalf("expected ImageContent + TextContent from fs_read(png), got %d items", len(imgRes.Content))
	}

	// Test shell_exec.
	shRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "shell_exec",
		Arguments: map[string]any{"command": "echo gemini-pc-mcp-ok"},
	})
	if err != nil || shRes.IsError {
		t.Fatalf("shell_exec failed: err=%v res=%+v", err, shRes)
	}
	shRaw, _ := json.Marshal(shRes.StructuredContent)
	if !strings.Contains(string(shRaw), "gemini-pc-mcp-ok") {
		t.Fatalf("unexpected shell_exec output: %s", string(shRaw))
	}

	// Test system_info.
	sysRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "system_info",
		Arguments: map[string]any{},
	})
	if err != nil || sysRes.IsError {
		t.Fatalf("system_info failed: err=%v res=%+v", err, sysRes)
	}
}

func newTestSession(t *testing.T, mutate func(*config.Config)) *mcp.ClientSession {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Policy.AuditLogPath = ""
	if mutate != nil {
		mutate(cfg)
	}
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	t.Cleanup(func() { _ = pol.Close() })

	mcpSrv := NewMCPServer(tools.Dependencies{
		Policy:    pol,
		Platform:  platform.New(),
		Transport: "http",
	})
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := mcpSrv.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestBatchToolAndCompactList(t *testing.T) {
	ctx := context.Background()
	session := newTestSession(t, nil)

	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tl := range listRes.Tools {
		if tl.OutputSchema != nil {
			t.Fatalf("tool %s still advertises outputSchema", tl.Name)
		}
		if tl.Annotations != nil && tl.Annotations.Title != "" {
			t.Fatalf("tool %s still duplicates annotations.title", tl.Name)
		}
	}

	tmpFile := filepath.Join(t.TempDir(), "batch.txt")
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch",
		Arguments: map[string]any{
			"calls": []map[string]any{
				{"tool": "fs_write", "args": map[string]any{"path": tmpFile, "content": "batched-content"}},
				{"tool": "fs_read", "args": map[string]any{"path": tmpFile}},
				{"tool": "does_not_exist", "args": map[string]any{}},
			},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("batch failed: err=%v res=%+v", err, res)
	}
	var out struct {
		Results []struct {
			Tool   string          `json:"tool"`
			OK     bool            `json:"ok"`
			Output json.RawMessage `json:"output"`
			Error  string          `json:"error"`
		} `json:"results"`
	}
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode batch output: %v (%s)", err, string(raw))
	}
	if len(out.Results) != 3 {
		t.Fatalf("expected 3 batch results, got %d", len(out.Results))
	}
	if !out.Results[0].OK || !out.Results[1].OK || out.Results[2].OK {
		t.Fatalf("unexpected batch ok flags: %s", string(raw))
	}
	if !strings.Contains(string(out.Results[1].Output), "batched-content") {
		t.Fatalf("expected fs_read output in batch result, got %s", string(out.Results[1].Output))
	}
	if !strings.Contains(out.Results[2].Error, "unknown or unavailable tool") {
		t.Fatalf("expected unknown tool error, got %q", out.Results[2].Error)
	}

	nested, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "batch",
		Arguments: map[string]any{"calls": []map[string]any{{"tool": "batch", "args": map[string]any{}}}},
	})
	if err == nil && !nested.IsError {
		t.Fatalf("expected nested batch to fail")
	}

	nestedRead, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "batch",
		Arguments: map[string]any{"calls": []map[string]any{{"tool": "batch_read", "args": map[string]any{}}}},
	})
	if err == nil && !nestedRead.IsError {
		t.Fatalf("expected nesting batch_read inside batch to fail")
	}

	// batch_read runs read-only tools without write permissions and rejects write/exec tools.
	readBatchRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch_read",
		Arguments: map[string]any{
			"calls": []map[string]any{
				{"tool": "fs_read", "args": map[string]any{"path": tmpFile}},
				{"tool": "fs_write", "args": map[string]any{"path": tmpFile, "content": "overwritten"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("batch_read call: %v", err)
	}
	readBatchOut := decodeBatchResults(t, readBatchRes)
	if len(readBatchOut.Results) != 2 {
		t.Fatalf("expected 2 batch_read results, got %d", len(readBatchOut.Results))
	}
	if !readBatchOut.Results[0].OK || !strings.Contains(string(readBatchOut.Results[0].Output), "batched-content") {
		t.Fatalf("expected fs_read to succeed in batch_read, got %+v", readBatchOut.Results[0])
	}
	if readBatchOut.Results[1].OK || !strings.Contains(readBatchOut.Results[1].Error, "not read-only") {
		t.Fatalf("expected fs_write to be rejected in batch_read, got %+v", readBatchOut.Results[1])
	}
	gotAfterReadBatch, err := os.ReadFile(tmpFile)
	if err != nil {
		t.Fatalf("read temp file after batch_read: %v", err)
	}
	if string(gotAfterReadBatch) != "batched-content" {
		t.Fatalf("batch_read modified file: %q", string(gotAfterReadBatch))
	}
}

func TestReadOnlyProfileHidesDisallowedTools(t *testing.T) {
	ctx := context.Background()
	session := newTestSession(t, func(cfg *config.Config) {
		cfg.Policy.Profile = config.ProfileReadOnly
	})
	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	seen := map[string]bool{}
	for _, tl := range listRes.Tools {
		seen[tl.Name] = true
	}
	for _, hidden := range []string{"batch", "fs_write", "fs_edit", "fs_manage", "shell_exec", "shell_session_start", "mouse_action", "keyboard_action", "gui_batch", "app_launch", "process_kill"} {
		if seen[hidden] {
			t.Fatalf("readonly profile should hide %s from tools/list", hidden)
		}
	}
	for _, visible := range []string{"fs_read", "fs_list", "fs_search", "ui_inspect", "screen_capture", "window_list", "batch_read"} {
		if !seen[visible] {
			t.Fatalf("readonly profile should keep %s in tools/list", visible)
		}
	}
	if len(listRes.Tools) >= 20 {
		t.Fatalf("expected readonly tools/list to be small, got %d tools", len(listRes.Tools))
	}
}

func TestDisabledToolsHidden(t *testing.T) {
	ctx := context.Background()
	session := newTestSession(t, func(cfg *config.Config) {
		cfg.Policy.DisabledTools = []string{"shell_exec"}
	})
	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tl := range listRes.Tools {
		if tl.Name == "shell_exec" {
			t.Fatalf("disabled tool shell_exec should not be listed")
		}
	}
}

type batchResultView struct {
	Results []struct {
		Tool   string          `json:"tool"`
		OK     bool            `json:"ok"`
		Output json.RawMessage `json:"output"`
		Error  string          `json:"error"`
	} `json:"results"`
}

func decodeBatchResults(t *testing.T, res *mcp.CallToolResult) batchResultView {
	t.Helper()
	if res == nil || res.IsError {
		t.Fatalf("batch call failed: %+v", res)
	}
	var out batchResultView
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode batch output: %v (%s)", err, string(raw))
	}
	return out
}

func TestBatchReadOnlyProfile(t *testing.T) {
	ctx := context.Background()
	session := newTestSession(t, func(cfg *config.Config) {
		cfg.Policy.Profile = config.ProfileReadOnly
	})

	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var batchReadTool *mcp.Tool
	for _, tl := range listRes.Tools {
		if tl.Name == "batch_read" {
			batchReadTool = tl
		}
		if tl.Name == "batch" {
			t.Fatalf("write batch tool should be hidden in readonly profile")
		}
	}
	if batchReadTool == nil || batchReadTool.Annotations == nil {
		t.Fatalf("batch_read tool missing annotations in readonly profile")
	}
	if !batchReadTool.Annotations.ReadOnlyHint {
		t.Fatalf("batch_read should be ReadOnlyHint=true")
	}
	if batchReadTool.Annotations.DestructiveHint == nil || *batchReadTool.Annotations.DestructiveHint {
		t.Fatalf("batch_read should be DestructiveHint=false")
	}

	tmpFile := filepath.Join(t.TempDir(), "ro.txt")
	if err := os.WriteFile(tmpFile, []byte("readonly-content"), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch_read",
		Arguments: map[string]any{
			"calls": []map[string]any{
				{"tool": "fs_read", "args": map[string]any{"path": tmpFile}},
				{"tool": "fs_write", "args": map[string]any{"path": tmpFile, "content": "nope"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("batch readonly call: %v", err)
	}
	out := decodeBatchResults(t, res)
	if len(out.Results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(out.Results))
	}
	if !out.Results[0].OK || !strings.Contains(string(out.Results[0].Output), "readonly-content") {
		t.Fatalf("expected fs_read to succeed in readonly batch, got %+v", out.Results[0])
	}
	if out.Results[1].OK || !strings.Contains(out.Results[1].Error, "unknown or unavailable tool") {
		t.Fatalf("expected fs_write to be rejected in readonly batch, got %+v", out.Results[1])
	}
	got, err := os.ReadFile(tmpFile)
	if err != nil {
		t.Fatalf("read temp file: %v", err)
	}
	if string(got) != "readonly-content" {
		t.Fatalf("readonly batch modified file: %q", string(got))
	}
}

func TestBatchDisabledToolRejected(t *testing.T) {
	ctx := context.Background()
	session := newTestSession(t, func(cfg *config.Config) {
		cfg.Policy.DisabledTools = []string{"shell_exec"}
	})
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch",
		Arguments: map[string]any{
			"calls": []map[string]any{
				{"tool": "shell_exec", "args": map[string]any{"command": "echo should-not-run"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("batch call: %v", err)
	}
	out := decodeBatchResults(t, res)
	if len(out.Results) != 1 || out.Results[0].OK || !strings.Contains(out.Results[0].Error, "unknown or unavailable tool") {
		t.Fatalf("expected disabled tool to be rejected via batch, got %+v", out.Results)
	}
}

func TestBatchValidationStopOnErrorAndImages(t *testing.T) {
	ctx := context.Background()
	session := newTestSession(t, nil)
	tmpFile := filepath.Join(t.TempDir(), "exists.txt")
	if err := os.WriteFile(tmpFile, []byte("fine"), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}

	// Required-field schema validation applies to batch subcalls.
	badArgs, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch",
		Arguments: map[string]any{
			"calls": []map[string]any{
				{"tool": "clipboard_set", "args": map[string]any{}},
			},
		},
	})
	if err != nil {
		t.Fatalf("batch bad args call: %v", err)
	}
	badOut := decodeBatchResults(t, badArgs)
	if len(badOut.Results) != 1 || badOut.Results[0].OK || !strings.Contains(badOut.Results[0].Error, "validating arguments for clipboard_set") {
		t.Fatalf("expected schema validation failure for clipboard_set {}, got %+v", badOut.Results)
	}

	// stop_on_error halts after the first failure.
	stopRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch",
		Arguments: map[string]any{
			"stop_on_error": true,
			"calls": []map[string]any{
				{"tool": "fs_read", "args": map[string]any{"path": filepath.Join(t.TempDir(), "missing.txt")}},
				{"tool": "fs_read", "args": map[string]any{"path": tmpFile}},
			},
		},
	})
	if err != nil {
		t.Fatalf("batch stop_on_error call: %v", err)
	}
	stopOut := decodeBatchResults(t, stopRes)
	if len(stopOut.Results) != 1 || stopOut.Results[0].OK {
		t.Fatalf("expected stop_on_error to halt after first failure, got %+v", stopOut.Results)
	}

	// Invalid trailing entries are rejected before any earlier call runs.
	blockedPath := filepath.Join(t.TempDir(), "must-not-exist.txt")
	preRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch",
		Arguments: map[string]any{
			"calls": []map[string]any{
				{"tool": "fs_write", "args": map[string]any{"path": blockedPath, "content": "written"}},
				{"tool": ""},
			},
		},
	})
	if err == nil && (preRes == nil || !preRes.IsError) {
		t.Fatalf("expected batch with blank trailing tool to fail")
	}
	if _, statErr := os.Stat(blockedPath); !os.IsNotExist(statErr) {
		t.Fatalf("batch ran earlier call before rejecting invalid trailing entry")
	}

	// Images returned by subcalls are forwarded with the batch response.
	tmpImg := filepath.Join(t.TempDir(), "batch-dot.png")
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := os.WriteFile(tmpImg, pngBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("write png: %v", err)
	}
	imgRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch",
		Arguments: map[string]any{
			"calls": []map[string]any{
				{"tool": "fs_read", "args": map[string]any{"path": tmpImg}},
			},
		},
	})
	if err != nil {
		t.Fatalf("batch image call: %v", err)
	}
	imgOut := decodeBatchResults(t, imgRes)
	if len(imgOut.Results) != 1 || !imgOut.Results[0].OK {
		t.Fatalf("expected image subcall to succeed, got %+v", imgOut.Results)
	}
	foundImage := false
	for _, c := range imgRes.Content {
		if _, ok := c.(*mcp.ImageContent); ok {
			foundImage = true
		}
	}
	if !foundImage {
		t.Fatalf("expected batch response to forward ImageContent, got %d content items", len(imgRes.Content))
	}
}

func TestShellSessionEarlyReturn(t *testing.T) {
	ctx := context.Background()
	session := newTestSession(t, nil)

	startSession := func() string {
		t.Helper()
		startRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "shell_session_start",
			Arguments: map[string]any{"shell": "cmd"},
		})
		if err != nil || startRes.IsError {
			t.Fatalf("shell_session_start failed: err=%v res=%+v", err, startRes)
		}
		var started struct {
			SessionID string `json:"session_id"`
		}
		raw, _ := json.Marshal(startRes.StructuredContent)
		if err := json.Unmarshal(raw, &started); err != nil || started.SessionID == "" {
			t.Fatalf("bad session start output: %s", string(raw))
		}
		return started.SessionID
	}

	// Exiting the process wakes the send immediately despite a long wait_ms.
	exitID := startSession()
	start := time.Now()
	exitRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "shell_session_send",
		Arguments: map[string]any{"session_id": exitID, "input": "exit", "wait_ms": 10000},
	})
	if err != nil || exitRes.IsError {
		t.Fatalf("shell_session_send exit failed: err=%v res=%+v", err, exitRes)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("send on exited session waited too long: %v", elapsed)
	}
	exitRaw, _ := json.Marshal(exitRes.StructuredContent)
	if !strings.Contains(string(exitRaw), `"running":false`) {
		t.Fatalf("expected running=false after exit, got %s", string(exitRaw))
	}
	if closeRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "shell_session_close",
		Arguments: map[string]any{"session_id": exitID},
	}); err != nil || closeRes.IsError {
		t.Fatalf("shell_session_close failed: err=%v res=%+v", err, closeRes)
	}

	// A read-only poll returns already-buffered output without waiting the full wait_ms.
	pollID := startSession()
	defer func() {
		_, _ = session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "shell_session_close",
			Arguments: map[string]any{"session_id": pollID},
		})
	}()
	delayedCommand := "ping -n 2 127.0.0.1 >nul & echo poll-ready"
	if runtime.GOOS != "windows" {
		delayedCommand = "sleep 1; echo poll-ready"
	}
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "shell_session_send",
		Arguments: map[string]any{"session_id": pollID, "input": delayedCommand, "wait_ms": 50},
	}); err != nil || res.IsError {
		t.Fatalf("shell_session_send delayed command failed: err=%v res=%+v", err, res)
	}
	time.Sleep(2 * time.Second)
	pollStart := time.Now()
	pollRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "shell_session_send",
		Arguments: map[string]any{"session_id": pollID, "wait_ms": 10000},
	})
	if err != nil || pollRes.IsError {
		t.Fatalf("shell_session_send poll failed: err=%v res=%+v", err, pollRes)
	}
	if elapsed := time.Since(pollStart); elapsed > 2*time.Second {
		t.Fatalf("read-only poll with buffered output waited too long: %v", elapsed)
	}
	pollRaw, _ := json.Marshal(pollRes.StructuredContent)
	if !strings.Contains(string(pollRaw), "poll-ready") {
		t.Fatalf("expected buffered poll-ready output, got %s", string(pollRaw))
	}
}

func TestLocalAdminCSRFAndOAuthHostValidation(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Policy.AuditLogPath = ""
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	mcpSrv := NewMCPServer(tools.Dependencies{
		Policy:    pol,
		Platform:  platform.New(),
		Transport: "http",
	})
	store, _ := auth.NewStore("")
	authSrv, err := auth.NewServer(auth.Options{
		Config:        cfg.Auth,
		PolicyProfile: cfg.Policy.Profile,
		Store:         store,
	})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHTTPHandler(mcpSrv, authSrv, pol)

	// 1. /ui must include anti-clickjacking headers and allow top-level external link navigation.
	uiReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/ui", nil)
	uiReq.RemoteAddr = "127.0.0.1:54321"
	uiReq.Header.Set("Sec-Fetch-Site", "cross-site")
	uiReq.Header.Set("Sec-Fetch-Mode", "navigate")
	uiReq.Header.Set("Sec-Fetch-Dest", "document")
	uiW := httptest.NewRecorder()
	h.ServeHTTP(uiW, uiReq)
	if uiW.Code != http.StatusOK {
		t.Fatalf("GET /ui top-level cross-site nav = %d, want 200", uiW.Code)
	}
	if uiW.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing X-Frame-Options: DENY, got %q", uiW.Header().Get("X-Frame-Options"))
	}
	if !strings.Contains(uiW.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("missing frame-ancestors 'none' CSP, got %q", uiW.Header().Get("Content-Security-Policy"))
	}

	// Cross-site /api/status must still be blocked.
	apiCrossReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/status", nil)
	apiCrossReq.RemoteAddr = "127.0.0.1:54321"
	apiCrossReq.Header.Set("Sec-Fetch-Site", "cross-site")
	apiCrossW := httptest.NewRecorder()
	h.ServeHTTP(apiCrossW, apiCrossReq)
	if apiCrossW.Code != http.StatusForbidden {
		t.Fatalf("cross-site GET /api/status = %d, want 403", apiCrossW.Code)
	}

	// 2. /api/pause must reject missing X-Requested-With and cross-origin requests.
	csrfReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/pause", strings.NewReader(`{"paused":true}`))
	csrfReq.RemoteAddr = "127.0.0.1:54321"
	csrfW := httptest.NewRecorder()
	h.ServeHTTP(csrfW, csrfReq)
	if csrfW.Code != http.StatusForbidden {
		t.Fatalf("POST /api/pause without header = %d, want 403", csrfW.Code)
	}

	crossOriginReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/pause", strings.NewReader(`{"paused":true}`))
	crossOriginReq.RemoteAddr = "127.0.0.1:54321"
	crossOriginReq.Header.Set("Origin", "https://evil.example")
	crossOriginReq.Header.Set("X-Requested-With", "gemini-pc-mcp")
	crossW := httptest.NewRecorder()
	h.ServeHTTP(crossW, crossOriginReq)
	if crossW.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST /api/pause = %d, want 403", crossW.Code)
	}

	// 3. Same-origin POST /api/pause with X-Requested-With succeeds.
	okReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/pause", strings.NewReader(`{"paused":true}`))
	okReq.RemoteAddr = "127.0.0.1:54321"
	okReq.Header.Set("Origin", "http://127.0.0.1:8765")
	okReq.Header.Set("Sec-Fetch-Site", "same-origin")
	okReq.Header.Set("X-Requested-With", "gemini-pc-mcp")
	okW := httptest.NewRecorder()
	h.ServeHTTP(okW, okReq)
	if okW.Code != http.StatusOK || !pol.Paused() {
		t.Fatalf("same-origin POST /api/pause = %d (paused=%v), want 200 (paused=true)", okW.Code, pol.Paused())
	}

	// 4. OAuth discovery and endpoints reject foreign Host headers (DNS rebinding).
	rebindReq := httptest.NewRequest(http.MethodGet, "http://evil.example/.well-known/oauth-authorization-server", nil)
	rebindReq.Host = "evil.example"
	rebindW := httptest.NewRecorder()
	h.ServeHTTP(rebindW, rebindReq)
	if rebindW.Code != http.StatusForbidden {
		t.Fatalf("DNS-rebind /.well-known/oauth-authorization-server = %d, want 403", rebindW.Code)
	}

	// 5. /api/status requires X-Requested-With, sets security headers, and never leaks client_secret_hash.
	_ = store.PutClient(&auth.Client{
		ClientID:                "gpc_secret_client",
		ClientSecretHash:        "deadbeefsecrethash",
		ClientName:              "Confidential Client",
		RedirectURIs:            []string{"https://client.example/cb"},
		TokenEndpointAuthMethod: "client_secret_post",
		Source:                  "dcr",
	})

	noHdrStatus := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/status", nil)
	noHdrStatus.RemoteAddr = "127.0.0.1:54321"
	noHdrW := httptest.NewRecorder()
	h.ServeHTTP(noHdrW, noHdrStatus)
	if noHdrW.Code != http.StatusForbidden {
		t.Fatalf("GET /api/status without X-Requested-With = %d, want 403", noHdrW.Code)
	}

	okStatus := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/status", nil)
	okStatus.RemoteAddr = "127.0.0.1:54321"
	okStatus.Header.Set("X-Requested-With", "gemini-pc-mcp")
	okStatusW := httptest.NewRecorder()
	h.ServeHTTP(okStatusW, okStatus)
	if okStatusW.Code != http.StatusOK {
		t.Fatalf("GET /api/status with header = %d, want 200", okStatusW.Code)
	}
	if okStatusW.Header().Get("Cache-Control") != "no-store" ||
		okStatusW.Header().Get("X-Content-Type-Options") != "nosniff" ||
		okStatusW.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing security headers on /api/status: %+v", okStatusW.Header())
	}
	if strings.Contains(okStatusW.Body.String(), "client_secret_hash") || strings.Contains(okStatusW.Body.String(), "deadbeefsecrethash") {
		t.Fatalf("/api/status leaked client_secret_hash: %s", okStatusW.Body.String())
	}

	// 6. /api/revoke clears dynamic clients when X-Requested-With is provided.
	revReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/revoke", nil)
	revReq.RemoteAddr = "127.0.0.1:54321"
	revReq.Header.Set("X-Requested-With", "gemini-pc-mcp")
	revW := httptest.NewRecorder()
	h.ServeHTTP(revW, revReq)
	if revW.Code != http.StatusOK {
		t.Fatalf("POST /api/revoke = %d, want 200", revW.Code)
	}
	if _, ok := store.GetClient("gpc_secret_client"); ok {
		t.Fatal("POST /api/revoke did not remove dynamic client")
	}

	// 7. /healthz, /, and icon routes enforce Host validation and minimal external /healthz.
	authSrv.SetPublicURL("https://my-tunnel.trycloudflare.com")

	for _, path := range []string{"/healthz", "/", "/icon.png", "/icon.svg", "/favicon.ico", "/apple-touch-icon.png"} {
		badHost := httptest.NewRequest(http.MethodGet, "http://evil.example"+path, nil)
		badHost.Host = "evil.example"
		bw := httptest.NewRecorder()
		h.ServeHTTP(bw, badHost)
		if bw.Code != http.StatusForbidden {
			t.Errorf("foreign Host on %s = %d, want 403", path, bw.Code)
		}
	}

	// Tunneled /healthz returns minimal {"status":"ok"} without version or paused state.
	extHealth := httptest.NewRequest(http.MethodGet, "https://my-tunnel.trycloudflare.com/healthz", nil)
	extHealth.Host = "my-tunnel.trycloudflare.com"
	extHealth.Header.Set("X-Forwarded-For", "203.0.113.10")
	extHealthW := httptest.NewRecorder()
	h.ServeHTTP(extHealthW, extHealth)
	if extHealthW.Code != http.StatusOK {
		t.Fatalf("tunneled /healthz = %d, want 200", extHealthW.Code)
	}
	if strings.Contains(extHealthW.Body.String(), "version") || strings.Contains(extHealthW.Body.String(), "paused") {
		t.Fatalf("tunneled /healthz should be minimal, got %s", extHealthW.Body.String())
	}

	// Direct loopback /healthz includes version and paused.
	locHealth := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil)
	locHealth.RemoteAddr = "127.0.0.1:54321"
	locHealthW := httptest.NewRecorder()
	h.ServeHTTP(locHealthW, locHealth)
	if locHealthW.Code != http.StatusOK || !strings.Contains(locHealthW.Body.String(), "paused") {
		t.Fatalf("loopback /healthz = %d (%s)", locHealthW.Code, locHealthW.Body.String())
	}

	// Icon routes serve valid PNG/SVG and serverIcons includes HTTPS URLs when PublicURL is set.
	pngReq := httptest.NewRequest(http.MethodGet, "https://my-tunnel.trycloudflare.com/icon.png", nil)
	pngReq.Host = "my-tunnel.trycloudflare.com"
	pngW := httptest.NewRecorder()
	h.ServeHTTP(pngW, pngReq)
	if pngW.Code != http.StatusOK || pngW.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("GET /icon.png = %d (%s)", pngW.Code, pngW.Header().Get("Content-Type"))
	}
	if _, err := png.Decode(bytes.NewReader(pngW.Body.Bytes())); err != nil {
		t.Fatalf("decoded /icon.png failed: %v", err)
	}
	icons := serverIcons("https://my-tunnel.trycloudflare.com/")
	if len(icons) != 4 || icons[0].Source != "https://my-tunnel.trycloudflare.com/icon.png" || icons[1].Source != "https://my-tunnel.trycloudflare.com/icon.svg" {
		t.Fatalf("unexpected serverIcons(publicURL): %+v", icons)
	}
	if localIcons := serverIcons(""); len(localIcons) != 2 {
		t.Fatalf("expected 2 data-URI icons when publicURL empty, got %d", len(localIcons))
	}

	// 8. isDirectLoopback rejects X-Forwarded-Proto, Via, and non-loopback RemoteAddr.
	for _, hdr := range []string{"X-Forwarded-Proto", "Via", "X-Real-IP", "Forwarded", "CF-Connecting-IP"} {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/ui", nil)
		r.RemoteAddr = "127.0.0.1:54321"
		r.Header.Set(hdr, "proxy-val")
		if isDirectLoopback(r) {
			t.Errorf("isDirectLoopback should reject header %s", hdr)
		}
	}
	nonLoop := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/ui", nil)
	nonLoop.RemoteAddr = "192.168.1.50:54321"
	if isDirectLoopback(nonLoop) {
		t.Error("isDirectLoopback should reject non-loopback RemoteAddr")
	}
	ipv6Req := httptest.NewRequest(http.MethodGet, "http://[::1]:8765/healthz", nil)
	ipv6Req.Host = "[::1]:8765"
	ipv6Req.RemoteAddr = "[::1]:54321"
	ipv6W := httptest.NewRecorder()
	h.ServeHTTP(ipv6W, ipv6Req)
	if ipv6W.Code != http.StatusOK {
		t.Fatalf("IPv6 loopback /healthz = %d, want 200", ipv6W.Code)
	}
}
