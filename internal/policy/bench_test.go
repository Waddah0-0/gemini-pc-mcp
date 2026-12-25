package policy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
)

func BenchmarkCheckPath(b *testing.B) {
	dir := b.TempDir()
	target := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(target, []byte("hello"), 0o600); err != nil {
		b.Fatal(err)
	}

	b.Run("default_read_fastpath", func(b *testing.B) {
		cfg := config.DefaultConfig().Policy
		cfg.AuditLogPath = ""
		eng, err := New(cfg)
		if err != nil {
			b.Fatal(err)
		}
		defer eng.Close()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := eng.CheckPath(target, false); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("balanced_write_cached_protected", func(b *testing.B) {
		cfg := config.DefaultConfig().Policy
		cfg.Profile = config.ProfileBalanced
		cfg.AuditLogPath = ""
		eng, err := New(cfg)
		if err != nil {
			b.Fatal(err)
		}
		defer eng.Close()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := eng.CheckPath(target, true); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("with_allowed_and_denied", func(b *testing.B) {
		cfg := config.DefaultConfig().Policy
		cfg.AuditLogPath = ""
		cfg.AllowedPaths = []string{dir}
		cfg.DeniedPaths = []string{filepath.Join(dir, "secret")}
		eng, err := New(cfg)
		if err != nil {
			b.Fatal(err)
		}
		defer eng.Close()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := eng.CheckPath(target, false); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkRecordAudit(b *testing.B) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	eng, err := New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer eng.Close()

	ev := AuditEvent{
		ClientID:   "bench-client",
		Transport:  "http",
		Tool:       "fs_read",
		Args:       `{"path":"/tmp/sample.txt","start_line":1}`,
		DurationMs: 2,
		OK:         true,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		eng.RecordAudit(ev)
	}
}
