package policy

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
)

func TestPolicyProfilesAndKillSwitch(t *testing.T) {
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "audit.jsonl")

	// Full profile allows everything until paused.
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileFull
	cfg.AuditLogPath = auditPath
	cfg.DeniedPaths = []string{filepath.Join(tmpDir, "secret")}

	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	if err := eng.CheckTool("shell_exec", false); err != nil {
		t.Fatalf("expected shell_exec allowed in full profile, got %v", err)
	}
	if err := eng.CheckPath(filepath.Join(tmpDir, "secret", "keys.txt"), false); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected ErrPathDenied for denied path, got %v", err)
	}

	// Engage kill-switch.
	eng.SetPaused(true)
	if err := eng.CheckTool("system_info", true); !errors.Is(err, ErrPaused) {
		t.Fatalf("expected ErrPaused, got %v", err)
	}
	eng.SetPaused(false)

	// Audit recording.
	eng.RecordAudit(AuditEvent{Tool: "fs_read", Transport: "http", OK: true, DurationMs: 4})
	recent := eng.RecentAudit(10)
	if len(recent) != 1 || recent[0].Tool != "fs_read" {
		t.Fatalf("unexpected recent audit: %+v", recent)
	}

	// Readonly profile blocks write/exec tools.
	roCfg := config.DefaultConfig().Policy
	roCfg.Profile = config.ProfileReadOnly
	roCfg.AuditLogPath = ""
	roEng, err := New(roCfg)
	if err != nil {
		t.Fatalf("New readonly: %v", err)
	}
	if err := roEng.CheckTool("fs_read", true); err != nil {
		t.Fatalf("expected fs_read allowed in readonly, got %v", err)
	}
	if err := roEng.CheckTool("shell_exec", false); !errors.Is(err, ErrToolDenied) {
		t.Fatalf("expected ErrToolDenied for shell_exec in readonly, got %v", err)
	}
}

func TestBalancedProfileProtectsLinuxSystemPaths(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-specific path policy")
	}
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileBalanced
	cfg.AuditLogPath = ""
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if err := eng.CheckPath("/etc/hosts", true); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected writes under /etc to be denied, got %v", err)
	}
	if err := eng.CheckPath("/home/test-user/project/file.txt", true); err != nil {
		t.Fatalf("expected user files to remain writable, got %v", err)
	}
}

func TestCheckPathResolvesSymlinkEscapes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-specific symlink policy")
	}
	root := t.TempDir()
	writable := filepath.Join(root, "writable")
	if err := os.Mkdir(writable, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(writable, "system")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileFull
	cfg.AllowedPaths = []string{writable}
	cfg.AuditLogPath = ""
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if err := eng.CheckPath(filepath.Join(link, "hosts"), true); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected symlink escape to be denied, got %v", err)
	}
}

func TestNormalizePathRejectsDanglingSymlinks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-specific dangling symlink behavior")
	}
	root := t.TempDir()
	link := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "missing"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := normalizePath(link); err == nil {
		t.Fatal("expected a dangling symlink to be rejected")
	}
}
