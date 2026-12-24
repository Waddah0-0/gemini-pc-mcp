package fs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

func BenchmarkFsSearch(b *testing.B) {
	dir := b.TempDir()
	line := strings.Repeat("func example() { return 42 }\n", 100)
	for i := 0; i < 60; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("pkg%02d", i%6))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			b.Fatal(err)
		}
		content := line
		if i%10 == 0 {
			content += "// BENCH_TARGET_MATCH\n"
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("file%02d.go", i)), []byte(content), 0o600); err != nil {
			b.Fatal(err)
		}
	}

	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer pol.Close()

	reg := tools.NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "bench", Version: "1.0.0"}, nil)
	deps := tools.Dependencies{Policy: pol, Registry: reg, Transport: "stdio"}
	Register(srv, deps)
	tools.RegisterBatch(srv, deps)

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		b.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "bench-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer sess.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "fs_search",
			Arguments: map[string]any{
				"root":          dir,
				"file_glob":     "*.go",
				"content_regex": "BENCH_TARGET_MATCH",
			},
		})
		if err != nil || res.IsError {
			b.Fatalf("fs_search failed: err=%v res=%+v", err, res)
		}
	}
}

func BenchmarkFsRead(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "large.log")
	var sb strings.Builder
	for i := 0; i < 20000; i++ {
		sb.WriteString("2026-01-01T00:00:00Z INFO sample log line with payload data 0123456789abcdef\n")
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		b.Fatal(err)
	}

	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer pol.Close()

	srv := mcp.NewServer(&mcp.Implementation{Name: "bench", Version: "1.0.0"}, nil)
	Register(srv, tools.Dependencies{Policy: pol, Registry: tools.NewRegistry(), Transport: "stdio"})

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		b.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "bench-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer sess.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "fs_read",
			Arguments: map[string]any{
				"path":       path,
				"start_line": 1,
				"end_line":   50,
			},
		})
		if err != nil || res.IsError {
			b.Fatalf("fs_read failed: err=%v res=%+v", err, res)
		}
	}
}
