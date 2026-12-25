//go:build windows

package platform

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"
)

func TestWin32StructABISizes(t *testing.T) {
	// Verify exact 64-bit Windows ABI struct sizes so syscall marshaling cannot silently drift.
	if got := unsafe.Sizeof(winMouseInput{}); got != 40 {
		t.Errorf("sizeof(winMouseInput) = %d, want 40", got)
	}
	if got := unsafe.Sizeof(winKeybdInput{}); got != 40 {
		t.Errorf("sizeof(winKeybdInput) = %d, want 40", got)
	}
	if got := unsafe.Sizeof(shFileOpStructW{}); got != 56 {
		t.Errorf("sizeof(shFileOpStructW) = %d, want 56", got)
	}
	if got := unsafe.Sizeof(comVariant{}); got != 24 {
		t.Errorf("sizeof(comVariant) = %d, want 24", got)
	}
}

func TestSanitizeJSONControlChars(t *testing.T) {
	// LinkedIn accessibility labels can include raw ASCII bell (\x07 / \a) bytes.
	raw := "[{\"name\":\"Awab Ali\x07 commented\",\"control_type\":\"Button\",\"automation_id\":\"btn\x01ok\",\"center_x\":100,\"center_y\":200}]"
	clean := sanitizeJSONControlChars(raw)

	var elems []UIElement
	if err := json.Unmarshal([]byte(clean), &elems); err != nil {
		t.Fatalf("expected sanitized UIA JSON to unmarshal cleanly, got: %v", err)
	}
	if len(elems) != 1 || elems[0].CenterX != 100 || elems[0].CenterY != 200 {
		t.Fatalf("unexpected parsed elements: %+v", elems)
	}
}

func TestParseVirtualKeyAliases(t *testing.T) {
	cases := map[string]struct {
		vk  uint16
		ext bool
	}{
		"add":      {0xBB, false},
		"plus":     {0xBB, false},
		"+":        {0xBB, false},
		"=":        {0xBB, false},
		"subtract": {0xBD, false},
		"minus":    {0xBD, false},
		"-":        {0xBD, false},
		"multiply": {0x6A, false},
		"divide":   {0x6F, false},
		"numpad0":  {0x60, false},
		"numpad9":  {0x69, false},
		"spacebar": {0x20, false},
		"bs":       {0x08, false},
		"apps":     {0x5D, true},
		"rctrl":    {0xA3, true},
		"delete":   {0x2E, true},
		"f12":      {0x7B, false},
		"a":        {'A', false},
		"9":        {'9', false},
	}
	for k, want := range cases {
		vk, ext, err := parseVirtualKey(k)
		if err != nil {
			t.Errorf("parseVirtualKey(%q) unexpected error: %v", k, err)
			continue
		}
		if vk != want.vk || ext != want.ext {
			t.Errorf("parseVirtualKey(%q) = (0x%X, %t), want (0x%X, %t)", k, vk, ext, want.vk, want.ext)
		}
	}
	if _, _, err := parseVirtualKey("not_a_real_key"); err == nil {
		t.Error("expected unknown key to return error")
	}
}

func TestNormalizeMouseCoordExactPixelRoundtrip(t *testing.T) {
	configs := []struct {
		name         string
		origin, span int
	}{
		{"primary_1080p", 0, 1920},
		{"primary_4k", 0, 3840},
		{"negative_left_dual", -1920, 3840},
		{"negative_top_dual", -1080, 2160},
	}
	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			// Verify every single physical pixel in [origin, origin+span) maps back 1:1
			// under Windows' SendInput inverse formula: origin + floor(dx * span / 65536).
			for p := cfg.origin; p < cfg.origin+cfg.span; p++ {
				dx := normalizeMouseCoord(p, cfg.origin, cfg.span)
				if dx < 0 || dx > 65535 {
					t.Fatalf("dx=%d out of [0,65535] for pixel %d", dx, p)
				}
				got := cfg.origin + int((int64(dx)*int64(cfg.span))/65536)
				if got != p {
					t.Fatalf("pixel %d -> dx=%d -> Windows pixel %d (off by %d)", p, dx, got, got-p)
				}
			}
			// Out-of-bounds clamping
			if got := normalizeMouseCoord(cfg.origin-500, cfg.origin, cfg.span); got != 0 {
				t.Errorf("below origin clamped to %d, want 0", got)
			}
			if got := normalizeMouseCoord(cfg.origin+cfg.span+500, cfg.origin, cfg.span); got != 65535 {
				t.Errorf("above span clamped to %d, want 65535", got)
			}
		})
	}
}

func TestSleepCtxCancelsPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := sleepCtx(ctx, 2*time.Second)
	if err == nil {
		t.Fatal("expected sleepCtx to return context error")
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("sleepCtx did not wake promptly on cancel: %v", time.Since(start))
	}
}

func TestValidateRecyclePathRejectsUnsafeInputs(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"C:\\temp\\a.txt\x00C:\\Windows\\win.ini",
		"C:\\temp\\*",
		"C:\\temp\\file?.txt",
		`\\?\C:\temp\a.txt`,
		`\\.\PhysicalDrive0`,
		`\\fileserver\share\file.txt`,
	}
	for _, p := range bad {
		if _, err := validateRecyclePath(p); err == nil {
			t.Errorf("expected validateRecyclePath(%q) to fail", p)
		}
	}
	good := filepath.Join(t.TempDir(), "safe.txt")
	if got, err := validateRecyclePath(good); err != nil || got == "" {
		t.Errorf("expected validateRecyclePath(%q) to succeed, got (%q, %v)", good, got, err)
	}
}

func TestKillProcessGuards(t *testing.T) {
	b := New()
	defer b.Close()

	for _, pid := range []uint32{0, 4, uint32(os.Getpid())} {
		if err := b.KillProcess(context.Background(), pid, true); err == nil {
			t.Errorf("expected KillProcess(%d) to be refused", pid)
		}
	}
}

func TestListProcessesAndWindows(t *testing.T) {
	b := New()
	defer b.Close()

	procs, err := b.ListProcesses(context.Background(), "")
	if err != nil {
		t.Fatalf("ListProcesses failed: %v", err)
	}
	if len(procs) == 0 {
		t.Fatal("ListProcesses returned 0 processes")
	}
	myPID := uint32(os.Getpid())
	foundSelf := false
	for _, p := range procs {
		if p.PID == myPID {
			foundSelf = true
			if p.Threads == 0 {
				t.Errorf("expected self process PID %d to report >0 threads", myPID)
			}
			break
		}
	}
	if !foundSelf {
		t.Errorf("current process PID %d not found in ListProcesses output", myPID)
	}

	// Verify smoothMouse atomic setter/getter concurrency under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			b.SetSmoothMouse(i%2 == 0)
		}
	}()
	go func() {
		defer wg.Done()
		wb := b.(*windowsBackend)
		for i := 0; i < 100; i++ {
			_ = wb.smoothMouse.Load()
		}
	}()
	wg.Wait()
}

func TestCallbackSlotStability(t *testing.T) {
	// Go's Windows runtime has a fixed 2000-slot syscall.NewCallback table.
	// Exceeding 2000 invocations proves neither EnumDisplayMonitors nor EnumWindows leaks callback slots.
	for i := 0; i < 2100; i++ {
		if _, err := enumerateDisplays(); err != nil {
			t.Fatalf("enumerateDisplays call %d failed: %v", i, err)
		}
	}
	b := New()
	defer b.Close()
	for i := 0; i < 2100; i++ {
		if _, err := b.ListWindows(context.Background(), "unlikely-filter-xyz"); err != nil {
			t.Fatalf("ListWindows call %d failed: %v", i, err)
		}
	}
}

func TestManageWindowAndLaunchAppValidation(t *testing.T) {
	b := New()
	defer b.Close()

	if _, err := b.ManageWindow(context.Background(), WindowManageRequest{Handle: 0xDEADBEEF, Action: "focus"}); err == nil {
		t.Error("expected ManageWindow with invalid handle to fail")
	}
	if err := b.LaunchApp(context.Background(), "   ", "", ""); err == nil {
		t.Error("expected LaunchApp with blank target to fail")
	}
	if err := b.PowerAction(context.Background(), "brightness", 150); err == nil {
		t.Error("expected out-of-range brightness to fail")
	}
	if err := b.PowerAction(context.Background(), "invalid_action", 50); err == nil {
		t.Error("expected invalid power action to fail")
	}
	if err := b.MediaControl(context.Background(), "invalid_action", 1); err == nil {
		t.Error("expected invalid media action to fail")
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.MediaControl(cancelledCtx, "volume_up", 5); err == nil {
		t.Error("expected cancelled MediaControl to return context error")
	}
}

func TestUIANormalizationAndLiveCOMInspect(t *testing.T) {
	if got := normalizeUIAQuery("  \u201cHello\u201d   \u2018World\u2019\t "); got != `"hello" 'world'` {
		t.Fatalf("normalizeUIAQuery = %q, want %q", got, `"hello" 'world'`)
	}
	if got := cleanUIAText("a\x07b\x01c"); got != "a b c" {
		t.Fatalf("cleanUIAText = %q, want %q", got, "a b c")
	}

	b := New().(*windowsBackend)
	defer b.Close()

	// Invalid & overflow handles must fail cleanly without hanging.
	if _, _, err := b.InspectUI(context.Background(), UIInspectOptions{WindowHandle: math.MaxUint64}); err == nil {
		t.Error("expected overflow WindowHandle to fail")
	}
	if _, _, err := b.InspectUI(context.Background(), UIInspectOptions{WindowHandle: 0xDEADBEEF}); err == nil {
		t.Error("expected invalid WindowHandle to fail")
	}

	// Test live COM UIAutomation against real visible window(s) on this host.
	wins, err := b.ListWindows(context.Background(), "")
	if err != nil {
		t.Fatalf("ListWindows failed: %v", err)
	}
	if len(wins) == 0 {
		t.Skip("no visible top-level windows available on host")
	}
	elems, err := b.comUIA.query(context.Background(), uintptr(wins[0].Handle), 50, true, "")
	if err != nil {
		t.Fatalf("COM UIA query failed on live window %q: %v", wins[0].Title, err)
	}
	for _, el := range elems {
		if el.Width <= 1 || el.Height <= 1 {
			t.Errorf("unexpected degenerate element bounds: %+v", el)
		}
		if el.ControlType == "" {
			t.Errorf("missing control_type on element: %+v", el)
		}
	}
}

func envValues(env []string, key string) []string {
	var vals []string
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); strings.EqualFold(k, key) {
			vals = append(vals, v)
		}
	}
	return vals
}

func TestBuildNotifyCommandIsolatesUntrustedInput(t *testing.T) {
	t.Setenv(notifyTitleEnvKey, "stale-title")
	t.Setenv(notifyMessageEnvKey, "stale-message")

	titlePayload := "Alert $(whoami) $env:USERNAME \"q\" 'sq' `bt`\x00\x07\x7F\uFFFE\uFFFF"
	msgPayload := "Done \"); Start-Process calc.exe; # $(Set-Content -Path $env:TEMP\\poc.txt -Value (whoami)) `n\t\r\n\x00\x01\x1F\x7F\uFFFE\uFFFF<tag>&</tag>"

	cmd := buildNotifyCommand(context.Background(), titlePayload, msgPayload)

	wantArgs := []string{resolveWindowsPowerShell(), "-NoProfile", "-NonInteractive", "-Command", notifyToastScript}
	if len(cmd.Args) != len(wantArgs) {
		t.Fatalf("cmd.Args len = %d, want %d", len(cmd.Args), len(wantArgs))
	}
	for i := range wantArgs {
		if cmd.Args[i] != wantArgs[i] {
			t.Fatalf("cmd.Args[%d] = %q, want %q", i, cmd.Args[i], wantArgs[i])
		}
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow {
		t.Fatalf("expected cmd.SysProcAttr.HideWindow = true, got %+v", cmd.SysProcAttr)
	}
	if cmd.WaitDelay != powershellWaitDelay {
		t.Fatalf("cmd.WaitDelay = %v, want %v", cmd.WaitDelay, powershellWaitDelay)
	}
	joinedArgs := strings.Join(cmd.Args, "\n")
	for _, tok := range []string{"$(whoami)", "$env:USERNAME", "Start-Process", "Set-Content", "`bt`", "\x00"} {
		if strings.Contains(joinedArgs, tok) {
			t.Errorf("cmd.Args contains untrusted payload token %q", tok)
		}
	}
	for _, cast := range []string{"[string]$env:GEMINI_PC_NOTIFY_TITLE", "[string]$env:GEMINI_PC_NOTIFY_MESSAGE"} {
		if !strings.Contains(notifyToastScript, cast) {
			t.Errorf("notifyToastScript missing %s", cast)
		}
	}

	titles := envValues(cmd.Env, notifyTitleEnvKey)
	msgs := envValues(cmd.Env, notifyMessageEnvKey)
	wantTitle := "Alert $(whoami) $env:USERNAME \"q\" 'sq' `bt`"
	wantMsg := "Done \"); Start-Process calc.exe; # $(Set-Content -Path $env:TEMP\\poc.txt -Value (whoami)) `n\t\r\n<tag>&</tag>"
	if len(titles) != 1 || titles[0] != wantTitle {
		t.Errorf("%s = %q, want [%q]", notifyTitleEnvKey, titles, wantTitle)
	}
	if len(msgs) != 1 || msgs[0] != wantMsg {
		t.Errorf("%s = %q, want [%q]", notifyMessageEnvKey, msgs, wantMsg)
	}

	for _, emptyTitle := range []string{"", "   \t\n", "\x00\x07\x7F\uFFFE\uFFFF"} {
		emptyCmd := buildNotifyCommand(context.Background(), emptyTitle, "")
		if got := envValues(emptyCmd.Env, notifyTitleEnvKey); len(got) != 1 || got[0] != "PC Control (gemini-pc-mcp)" {
			t.Errorf("emptyTitle=%q: title env = %q, want default", emptyTitle, got)
		}
		if got := envValues(emptyCmd.Env, notifyMessageEnvKey); len(got) != 1 || got[0] != "" {
			t.Errorf("emptyTitle=%q: message env = %q, want [\"\"]", emptyTitle, got)
		}
	}
}

func TestSanitizeToastTextAndEnv(t *testing.T) {
	var raw strings.Builder
	for r := rune(0); r < 0x20; r++ {
		raw.WriteRune(r)
	}
	raw.WriteString("ok\x7F\uFFFE\uFFFFend")
	if got := sanitizeToastText(raw.String(), maxNotifyTitleRunes); got != "\t\n\rokend" {
		t.Fatalf("sanitizeToastText = %q, want %q", got, "\t\n\rokend")
	}

	cappedTitle := sanitizeToastText("\x00"+strings.Repeat("日", maxNotifyTitleRunes+50), maxNotifyTitleRunes)
	if !utf8.ValidString(cappedTitle) || utf8.RuneCountInString(cappedTitle) != maxNotifyTitleRunes {
		t.Errorf("capped title valid=%t runes=%d, want %d", utf8.ValidString(cappedTitle), utf8.RuneCountInString(cappedTitle), maxNotifyTitleRunes)
	}
	cappedMsg := sanitizeToastText(strings.Repeat("é", maxNotifyMsgRunes+100), maxNotifyMsgRunes)
	if !utf8.ValidString(cappedMsg) || utf8.RuneCountInString(cappedMsg) != maxNotifyMsgRunes {
		t.Errorf("capped msg valid=%t runes=%d, want %d", utf8.ValidString(cappedMsg), utf8.RuneCountInString(cappedMsg), maxNotifyMsgRunes)
	}

	base := []string{
		"PATH=C:\\Windows",
		"gemini_pc_notify_title=old-lower",
		"GEMINI_PC_NOTIFY_TITLE=old-upper",
		"Gemini_Pc_Notify_Message=old-mixed",
		"OTHER=keep",
	}
	orig := append([]string(nil), base...)
	env := notifyCommandEnv(base, "NewTitle", "")
	for i := range base {
		if base[i] != orig[i] {
			t.Fatalf("notifyCommandEnv mutated input slice at %d", i)
		}
	}
	want := []string{"PATH=C:\\Windows", "OTHER=keep", "GEMINI_PC_NOTIFY_TITLE=NewTitle", "GEMINI_PC_NOTIFY_MESSAGE="}
	if strings.Join(env, "\n") != strings.Join(want, "\n") {
		t.Errorf("notifyCommandEnv = %q, want %q", env, want)
	}
}

func TestPowerShellCommandHardening(t *testing.T) {
	if got := resolveWindowsPowerShellFromRoot(""); got != "powershell.exe" {
		t.Fatalf("empty SystemRoot: got %q, want powershell.exe", got)
	}
	if got := resolveWindowsPowerShellFromRoot(t.TempDir()); got != "powershell.exe" {
		t.Fatalf("missing binary under SystemRoot: got %q, want powershell.exe", got)
	}

	fakeRoot := t.TempDir()
	fakeExe := filepath.Join(fakeRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if err := os.MkdirAll(filepath.Dir(fakeExe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeExe, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveWindowsPowerShellFromRoot(fakeRoot); got != fakeExe {
		t.Fatalf("existing binary under SystemRoot: got %q, want %q", got, fakeExe)
	}

	if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
		wantHost := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		if _, err := os.Stat(wantHost); err == nil {
			if got := resolveWindowsPowerShell(); !strings.EqualFold(got, wantHost) {
				t.Fatalf("resolveWindowsPowerShell() = %q, want %q (case-insensitive)", got, wantHost)
			}
		}
	}

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"nil_ctx", nil},
		{"with_ctx", context.Background()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newHiddenPowerShellCommand(tc.ctx, "Write-Output ok")
			if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow {
				t.Fatalf("expected HideWindow=true, got %+v", cmd.SysProcAttr)
			}
			if cmd.WaitDelay != 2*time.Second {
				t.Fatalf("WaitDelay = %v, want 2s", cmd.WaitDelay)
			}
			if len(cmd.Args) != 5 || cmd.Args[0] != resolveWindowsPowerShell() || cmd.Args[4] != "Write-Output ok" {
				t.Fatalf("unexpected cmd.Args: %q", cmd.Args)
			}
		})
	}
}

func BenchmarkCaptureScreen(b *testing.B) {
	p := New()
	defer p.Close()
	ctx := context.Background()
	opts := ScreenCaptureOptions{DisplayIndex: 0, MaxWidth: 1280, Quality: 75}
	// Warm up cached DIB and display list.
	if _, err := p.CaptureScreen(ctx, opts); err != nil {
		b.Skipf("CaptureScreen unavailable in test environment: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := p.CaptureScreen(ctx, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkListProcesses(b *testing.B) {
	p := New()
	defer p.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := p.ListProcesses(ctx, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkListWindows(b *testing.B) {
	p := New()
	defer p.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := p.ListWindows(ctx, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkUIInspect(b *testing.B) {
	p := New().(*windowsBackend)
	defer p.Close()
	ctx := context.Background()
	wins, err := p.ListWindows(ctx, "")
	if err != nil || len(wins) == 0 {
		b.Skip("no visible windows to benchmark UIInspect")
	}
	opts := UIInspectOptions{WindowHandle: wins[0].Handle, MaxElements: 150, InteractiveOnly: true}
	if _, _, err := p.InspectUI(ctx, opts); err != nil {
		b.Skipf("InspectUI unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := p.InspectUI(ctx, opts); err != nil {
			b.Fatal(err)
		}
	}
}
