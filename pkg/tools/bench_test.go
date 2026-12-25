package tools

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
)

func BenchmarkBatchDispatch(b *testing.B) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0 // disable rate limit for throughput benchmark
	pol, err := policy.New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer pol.Close()

	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "bench", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Registry: reg, Transport: "stdio"}

	type echoIn struct {
		Path  string `json:"path"`
		Limit int    `json:"limit,omitempty"`
	}
	type echoOut struct {
		Path string `json:"path"`
		OK   bool   `json:"ok"`
	}
	Register(srv, deps, &mcp.Tool{
		Name:        "echo_bench",
		Title:       "Echo Bench",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, in echoIn) (echoOut, error) {
		return echoOut{Path: in.Path, OK: true}, nil
	})

	input := batchInput{
		Calls: []batchCallInput{
			{Tool: "echo_bench", Args: map[string]any{"path": "/tmp/a.txt", "limit": 10}},
			{Tool: "echo_bench", Args: map[string]any{"path": "/tmp/b.txt", "limit": 20}},
			{Tool: "echo_bench", Args: map[string]any{"path": "/tmp/c.txt", "limit": 30}},
		},
	}
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := runBatch(ctx, reg, input, true); err != nil {
			b.Fatal(err)
		}
	}
}
