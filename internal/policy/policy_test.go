package policy

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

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
	secretFile := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("topsecret"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileBalanced
	cfg.AuditLogPath = ""
	cfg.DeniedPaths = []string{secretDir, secretFile}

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
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		if err := eng.CheckPath(filepath.Join(pf, "App", "evil.dll"), true); !errors.Is(err, ErrPathDenied) {
			t.Fatalf("expected ProgramFiles write to be blocked in balanced profile, got %v", err)
		}
	}

	// Device paths, namespace paths, ADS, trailing dot/space, reserved DOS device names, and UNC must be rejected.
	for _, blocked := range []string{
		`\\.\PhysicalDrive0`,
		`\\?\GLOBALROOT\Device\HarddiskVolume1\Windows\win.ini`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890ab}\Windows\win.ini`,
		secretFile + `::$DATA`,
		secretFile + `:hidden`,
		secretDir + `:stream`,
		secretFile + `.`,
		secretFile + ` `,
		filepath.Join(root, "CON"),
		filepath.Join(root, "NUL.txt"),
		filepath.Join(root, "COM1"),
		filepath.Join(root, "LPT9.log"),
		filepath.Join(root, "CONIN$"),
		`\\attacker.example\share\leak.txt`,
		`\\?\UNC\attacker.example\share\leak.txt`,
	} {
		if err := eng.CheckPath(blocked, false); err == nil {
			t.Fatalf("expected Windows path %q to be rejected", blocked)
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

func TestBalancedCommandRules(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileBalanced
	cfg.AuditLogPath = ""
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	blocked := []string{
		"format C:",
		"format.com /q D:",
		"diskpart",
		"diskpart.exe /s script.txt",
		"bcdedit /delete {current}",
		`reg delete HKLM\Software\Test`,
		`reg.exe delete "HKLM\Software\Test"`,
		"rm -rf /",
		"rm -fr /",
		"rm -r -f /*",
		"rm -rf / --no-preserve-root",
		`Remove-Item -Recurse C:\Windows`,
		`Remove-Item C:\Windows -Recurse`,
		`ri -r C:/Windows`,
		`del /s C:\Windows\System32`,
		`rd /s /q "C:\Program Files"`,
		`rmdir /s $env:WINDIR`,
		`powershell -EncodedCommand SQBFAFgA`,
		`pwsh.exe -enc SQBFAFgA`,
	}
	for _, cmd := range blocked {
		if err := eng.CheckCommand(cmd); !errors.Is(err, ErrCmdDenied) {
			t.Errorf("expected %q to be blocked by balanced profile, got %v", cmd, err)
		}
	}

	allowed := []string{
		"go test ./...",
		"git status",
		"Remove-Item ./tmp/build -Recurse",
		"rm -rf ./dist",
		"powershell -ExecutionPolicy Bypass -Command Get-Date",
	}
	for _, cmd := range allowed {
		if err := eng.CheckCommand(cmd); err != nil {
			t.Errorf("expected safe command %q to be allowed, got %v", cmd, err)
		}
	}
}

func TestRateLimitAndConfigDeepCopy(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 2
	cfg.DisabledTools = []string{"shell_exec"}

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Mutating returned Config slices must not affect engine state.
	cp := eng.Config()
	cp.DisabledTools[0] = "mutated"
	if eng.Config().DisabledTools[0] != "shell_exec" {
		t.Fatal("Config() did not deep-copy DisabledTools slice")
	}

	if err := eng.CheckTool("fs_read", true); err != nil {
		t.Fatalf("call 1 should pass: %v", err)
	}
	if err := eng.CheckTool("fs_read", true); err != nil {
		t.Fatalf("call 2 should pass: %v", err)
	}
	if err := eng.CheckTool("fs_read", true); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("call 3 should be rate limited, got %v", err)
	}
}

func TestAuditRingBufferUTF8AndRotation(t *testing.T) {
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "audit.jsonl")
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = auditPath

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Lower rotation threshold for deterministic test.
	eng.auditMu.Lock()
	eng.auditMaxBytes = 512
	eng.auditMu.Unlock()

	// Test UTF-8 safe truncation (multi-byte Arabic string > 512 bytes).
	longArabic := strings.Repeat("مرحبا", 120)
	eng.RecordAudit(AuditEvent{Tool: "keyboard_action", Transport: "stdio", Args: longArabic, OK: true})
	recent := eng.RecentAudit(1)
	if len(recent) != 1 {
		t.Fatalf("expected 1 audit event, got %d", len(recent))
	}
	if !utf8.ValidString(recent[0].Args) {
		t.Fatalf("truncated audit Args is invalid UTF-8: %q", recent[0].Args)
	}
	if !strings.HasSuffix(recent[0].Args, "...(truncated)") {
		t.Fatalf("expected truncated suffix, got %q", recent[0].Args)
	}

	// Push 250 events to verify circular ring buffer wraparound and log rotation.
	for i := 0; i < 250; i++ {
		eng.RecordAudit(AuditEvent{Tool: "fs_read", Transport: "http", Args: strings.Repeat("x", 40), OK: true, DurationMs: int64(i)})
	}
	all := eng.RecentAudit(0)
	if len(all) != 200 {
		t.Fatalf("expected ring buffer cap 200, got %d", len(all))
	}
	if all[0].DurationMs != 50 || all[199].DurationMs != 249 {
		t.Fatalf("ring buffer order wrong: first=%d last=%d", all[0].DurationMs, all[199].DurationMs)
	}

	// Verify rotated backup file exists.
	if _, err := os.Stat(auditPath + ".1"); err != nil {
		t.Fatalf("expected rotated audit backup %s.1 to exist: %v", auditPath, err)
	}
}
