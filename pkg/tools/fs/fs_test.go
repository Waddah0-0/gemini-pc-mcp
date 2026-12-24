package fs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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

type fakeFSPlatform struct {
	platform.Platform
	recycled []string
}

func (f *fakeFSPlatform) RecyclePath(_ context.Context, path string) error {
	f.recycled = append(f.recycled, path)
	return os.RemoveAll(path)
}

func newTestFSClient(t *testing.T, mutCfg func(*config.PolicyConfig)) (*mcp.ClientSession, *fakeFSPlatform, *policy.Engine) {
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

	plat := &fakeFSPlatform{}
	srv := mcp.NewServer(&mcp.Implementation{Name: "fs-test", Version: "1.0.0"}, nil)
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

func callFSTool(t *testing.T, sess *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return res
}

func TestFSWriteReadEdit(t *testing.T) {
	dir := t.TempDir()
	sess, _, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
	})

	file := filepath.Join(dir, "sub", "hello.txt")
	res := callFSTool(t, sess, "fs_write", map[string]any{
		"path":    file,
		"content": "line1\nline2\nline3\n",
	})
	if res.IsError {
		t.Fatalf("fs_write failed: %+v", res)
	}

	// Append.
	res = callFSTool(t, sess, "fs_write", map[string]any{
		"path":    file,
		"content": "line4\n",
		"append":  true,
	})
	if res.IsError {
		t.Fatalf("fs_write append failed: %+v", res)
	}

	// Read line range.
	res = callFSTool(t, sess, "fs_read", map[string]any{
		"path":       file,
		"start_line": 2,
		"end_line":   3,
	})
	if res.IsError {
		t.Fatalf("fs_read failed: %+v", res)
	}
	var readOut fsReadOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &readOut); err != nil {
		t.Fatal(err)
	}
	if readOut.TotalLines != 4 || readOut.StartLine != 2 || readOut.EndLine != 3 || !readOut.Truncated {
		t.Fatalf("unexpected readOut metadata: %+v", readOut)
	}
	if !strings.Contains(readOut.Content, "2: line2") || !strings.Contains(readOut.Content, "3: line3") {
		t.Fatalf("unexpected readOut content: %q", readOut.Content)
	}

	// Base64 read.
	res = callFSTool(t, sess, "fs_read", map[string]any{
		"path":     file,
		"encoding": "base64",
	})
	if res.IsError {
		t.Fatalf("fs_read base64 failed: %+v", res)
	}
	var b64Out fsReadOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &b64Out); err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(b64Out.Content)
	if err != nil || string(decoded) != "line1\nline2\nline3\nline4\n" {
		t.Fatalf("unexpected base64 content: %q err=%v", string(decoded), err)
	}

	// Edit unique + replace_all.
	res = callFSTool(t, sess, "fs_edit", map[string]any{
		"path":     file,
		"old_text": "line2",
		"new_text": "LINE_TWO",
	})
	if res.IsError {
		t.Fatalf("fs_edit unique failed: %+v", res)
	}
	res = callFSTool(t, sess, "fs_edit", map[string]any{
		"path":     file,
		"old_text": "line",
		"new_text": "row",
	})
	if !res.IsError {
		t.Fatal("expected fs_edit to fail when old_text matches multiple times without replace_all")
	}
	res = callFSTool(t, sess, "fs_edit", map[string]any{
		"path":        file,
		"old_text":    "line",
		"new_text":    "row",
		"replace_all": true,
	})
	if res.IsError {
		t.Fatalf("fs_edit replace_all failed: %+v", res)
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "row1\nLINE_TWO\nrow3\nrow4\n" {
		t.Fatalf("unexpected edited file content: %q", string(got))
	}

	// Image read returns ImageContent + metadata.
	pngPath := filepath.Join(dir, "tiny.png")
	if err := os.WriteFile(pngPath, []byte{0x89, 'P', 'N', 'G'}, 0o600); err != nil {
		t.Fatal(err)
	}
	res = callFSTool(t, sess, "fs_read", map[string]any{"path": pngPath})
	if res.IsError || len(res.Content) != 2 {
		t.Fatalf("expected 2 content blocks for image read, got %+v", res)
	}
	if _, ok := res.Content[0].(*mcp.ImageContent); !ok {
		t.Fatalf("expected ImageContent first, got %T", res.Content[0])
	}
}

func TestFSListAndSearchValidationAndBinarySkip(t *testing.T) {
	dir := t.TempDir()
	denied := filepath.Join(dir, "secret")
	if err := os.MkdirAll(denied, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(denied, "key.txt"), []byte("NEEDLE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "visible.go"), []byte("package main\n// NEEDLE مرحبا\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden"), []byte("NEEDLE"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Binary file with NUL byte should be skipped during regex search.
	if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte{0x00, 'N', 'E', 'E', 'D', 'L', 'E'}, 0o600); err != nil {
		t.Fatal(err)
	}

	sess, _, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
		c.DeniedPaths = []string{denied}
	})

	// Non-existent root must error in both fs_list and fs_search.
	if res := callFSTool(t, sess, "fs_list", map[string]any{"path": filepath.Join(dir, "nope")}); !res.IsError {
		t.Fatal("expected fs_list on non-existent dir to error")
	}
	if res := callFSTool(t, sess, "fs_list", map[string]any{"path": filepath.Join(dir, "visible.go")}); !res.IsError {
		t.Fatal("expected fs_list on regular file to error")
	}
	if res := callFSTool(t, sess, "fs_search", map[string]any{"root": filepath.Join(dir, "nope")}); !res.IsError {
		t.Fatal("expected fs_search on non-existent dir to error")
	}
	if res := callFSTool(t, sess, "fs_search", map[string]any{"root": dir, "file_glob": "[bad"}); !res.IsError {
		t.Fatal("expected fs_search with invalid glob to error")
	}

	// fs_list skips hidden & denied entries.
	res := callFSTool(t, sess, "fs_list", map[string]any{"path": dir})
	if res.IsError {
		t.Fatalf("fs_list failed: %+v", res)
	}
	var listOut fsListOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &listOut); err != nil {
		t.Fatal(err)
	}
	for _, e := range listOut.Entries {
		if e.Path == ".hidden" || e.Path == "secret" {
			t.Fatalf("fs_list leaked hidden or denied entry: %+v", e)
		}
	}

	// fs_search skips binary and denied files.
	res = callFSTool(t, sess, "fs_search", map[string]any{
		"root":          dir,
		"content_regex": "NEEDLE",
	})
	if res.IsError {
		t.Fatalf("fs_search failed: %+v", res)
	}
	var searchOut fsSearchOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &searchOut); err != nil {
		t.Fatal(err)
	}
	for _, m := range searchOut.Matches {
		if strings.HasSuffix(m.Path, "bin.dat") || strings.Contains(m.Path, "secret") {
			t.Fatalf("fs_search matched binary or denied file: %+v", m)
		}
	}
	if len(searchOut.Matches) == 0 {
		t.Fatal("expected at least one match in visible.go")
	}
}

func TestFSManageCopyOverlapSelfCopyAndNonRecursiveRecycle(t *testing.T) {
	dir := t.TempDir()
	sess, plat, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
	})

	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(srcDir, "a.txt")
	if err := os.WriteFile(file, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Self-copy must fail without truncating the file!
	res := callFSTool(t, sess, "fs_manage", map[string]any{
		"action":    "copy",
		"path":      file,
		"dest_path": file,
	})
	if !res.IsError {
		t.Fatal("expected self-copy to fail")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep-me" {
		t.Fatalf("self-copy damaged source file: %q err=%v", string(data), err)
	}

	// Recursive copy into a subdirectory of itself must fail (prevent infinite recursion).
	res = callFSTool(t, sess, "fs_manage", map[string]any{
		"action":    "copy",
		"path":      srcDir,
		"dest_path": filepath.Join(srcDir, "nested"),
		"recursive": true,
	})
	if !res.IsError {
		t.Fatal("expected recursive copy into child of src to fail")
	}

	// Valid recursive copy.
	dstDir := filepath.Join(dir, "dst")
	res = callFSTool(t, sess, "fs_manage", map[string]any{
		"action":    "copy",
		"path":      srcDir,
		"dest_path": dstDir,
		"recursive": true,
	})
	if res.IsError {
		t.Fatalf("valid copy failed: %+v", res)
	}

	// Non-recursive delete with recycle bin enabled must reject non-empty directory.
	if runtime.GOOS == "windows" || runtime.GOOS == "linux" {
		res = callFSTool(t, sess, "fs_manage", map[string]any{
			"action":    "delete",
			"path":      dstDir,
			"recursive": false,
		})
		if !res.IsError {
			t.Fatal("expected non-recursive delete of non-empty dir to fail even with recycle bin")
		}
		if len(plat.recycled) != 0 {
			t.Fatalf("RecyclePath should not have been called, got %v", plat.recycled)
		}

		// With recursive=true, RecyclePath is called.
		res = callFSTool(t, sess, "fs_manage", map[string]any{
			"action":    "delete",
			"path":      dstDir,
			"recursive": true,
		})
		if res.IsError || len(plat.recycled) != 1 {
			t.Fatalf("expected recursive recycle to succeed, res=%+v recycled=%v", res, plat.recycled)
		}
	}

	// Permanent delete of single file.
	res = callFSTool(t, sess, "fs_manage", map[string]any{
		"action":          "delete",
		"path":            file,
		"use_recycle_bin": false,
	})
	if res.IsError {
		t.Fatalf("permanent file delete failed: %+v", res)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected file to be deleted, stat err=%v", err)
	}
}
