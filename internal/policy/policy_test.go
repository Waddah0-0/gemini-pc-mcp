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

func TestCheckPathTreeBlocksParentOfDeniedPath(t *testing.T) {
	root := t.TempDir()
	secretDir := filepath.Join(root, "secret")
	if err := os.Mkdir(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileFull
	cfg.AuditLogPath = ""
	cfg.AllowedPaths = []string{root}
	cfg.DeniedPaths = []string{secretDir}

	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	// Accessing root itself is allowed, but CheckPathTree must reject bulk delete/move of root.
	if err := eng.CheckPath(root, false); err != nil {
		t.Fatalf("expected CheckPath(root) allowed, got %v", err)
	}
	if err := eng.CheckPathTree(root, true); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected CheckPathTree(root) to be denied when child is in denied_paths, got %v", err)
	}
}

func TestWindowsExtendedAndDevicePaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific path normalization")
	}
	root := t.TempDir()
	secretDir := filepath.Join(root, "secret")
	if err := os.Mkdir(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileBalanced
	cfg.AuditLogPath = ""
	cfg.DeniedPaths = []string{secretDir}

	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	// \\?\ extended-length prefix must not bypass denied_paths or balanced WINDIR protection.
	if err := eng.CheckPath(`\\?\`+filepath.Join(secretDir, "id_rsa"), false); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected extended-length denied path to be blocked, got %v", err)
	}
	if winDir := os.Getenv("WINDIR"); winDir != "" {
		if err := eng.CheckPath(`\\?\`+filepath.Join(winDir, "system32", "test.dll"), true); !errors.Is(err, ErrPathDenied) {
			t.Fatalf("expected extended-length WINDIR write to be blocked, got %v", err)
		}
	}
	// \\.\ device paths and \\?\GLOBALROOT / \\?\Volume{...} namespace paths must be rejected outright.
	for _, blocked := range []string{
		`\\.\PhysicalDrive0`,
		`\\?\GLOBALROOT\Device\HarddiskVolume1\Windows\win.ini`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890ab}\Windows\win.ini`,
	} {
		if err := eng.CheckPath(blocked, false); err == nil {
			t.Fatalf("expected Windows namespace/device path %q to be rejected", blocked)
		}
	}
	// Policy New must fail closed if a configured path is invalid.
	badCfg := config.DefaultConfig().Policy
	badCfg.AuditLogPath = ""
	badCfg.DeniedPaths = []string{`\\.\PhysicalDrive0`}
	if _, err := New(badCfg); err == nil {
		t.Fatal("expected policy.New to fail closed on invalid denied_paths entry")
	}
}
