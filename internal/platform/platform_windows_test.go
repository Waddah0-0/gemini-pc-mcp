//go:build windows

package platform

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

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
	cases := map[string]uint16{
		"add":      0xBB,
		"plus":     0xBB,
		"+":        0xBB,
		"=":        0xBB,
		"subtract": 0xBD,
		"minus":    0xBD,
		"-":        0xBD,
		"multiply": 0x6A,
		"divide":   0x6F,
		"numpad0":  0x60,
		"numpad9":  0x69,
		"spacebar": 0x20,
		"bs":       0x08,
		"apps":     0x5D,
	}
	for k, want := range cases {
		vk, _, err := parseVirtualKey(k)
		if err != nil {
			t.Errorf("parseVirtualKey(%q) unexpected error: %v", k, err)
			continue
		}
		if vk != want {
			t.Errorf("parseVirtualKey(%q) = 0x%X, want 0x%X", k, vk, want)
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
			if got := resolveWindowsPowerShell(); got != wantHost {
				t.Fatalf("resolveWindowsPowerShell() = %q, want %q", got, wantHost)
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
