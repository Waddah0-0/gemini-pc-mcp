//go:build windows

package platform

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	powrprof             = windows.NewLazySystemDLL("powrprof.dll")
	procSHFileOperationW = shell32.NewProc("SHFileOperationW")
	procLockWorkStation  = user32.NewProc("LockWorkStation")
	procSetSuspendState  = powrprof.NewProc("SetSuspendState")
)

const (
	foDelete          = 0x0003
	fofSilent         = 0x0004
	fofNoConfirmation = 0x0010
	fofAllowUndo      = 0x0040
	fofNoErrorUI      = 0x0400
)

type shFileOpStructW struct {
	Hwnd                 uintptr
	Func                 uint32
	_                    uint32
	From                 *uint16
	To                   *uint16
	Flags                uint16
	_                    uint16
	AnyOperationsAborted int32
	NameMappings         uintptr
	ProgressTitle        *uint16
}

// uiaWorker keeps a single warm PowerShell + UIAutomationClient process alive so
// InspectUI avoids the ~1.2s CLR cold-start and uses CacheRequest + FindAll for ~50ms queries.
type uiaWorker struct {
	mu     sync.Mutex
	closed bool
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
}

var globalUIA = &uiaWorker{}

const uiaWorkerScript = `
$ErrorActionPreference = 'SilentlyContinue'
Add-Type -AssemblyName UIAutomationClient
Add-Type -AssemblyName UIAutomationTypes

$cr = New-Object System.Windows.Automation.CacheRequest
$cr.TreeScope = [System.Windows.Automation.TreeScope]::Element
$cr.Add([System.Windows.Automation.AutomationElement]::NameProperty)
$cr.Add([System.Windows.Automation.AutomationElement]::AutomationIdProperty)
$cr.Add([System.Windows.Automation.AutomationElement]::ControlTypeProperty)
$cr.Add([System.Windows.Automation.AutomationElement]::BoundingRectangleProperty)
$cr.Add([System.Windows.Automation.AutomationElement]::IsEnabledProperty)
$cr.Add([System.Windows.Automation.AutomationElement]::IsOffscreenProperty)

$notOffscreen = New-Object System.Windows.Automation.PropertyCondition(
  [System.Windows.Automation.AutomationElement]::IsOffscreenProperty, $false
)

$interactiveTypes = @(
  [System.Windows.Automation.ControlType]::Button,
  [System.Windows.Automation.ControlType]::Edit,
  [System.Windows.Automation.ControlType]::ComboBox,
  [System.Windows.Automation.ControlType]::CheckBox,
  [System.Windows.Automation.ControlType]::RadioButton,
  [System.Windows.Automation.ControlType]::MenuItem,
  [System.Windows.Automation.ControlType]::TabItem,
  [System.Windows.Automation.ControlType]::Hyperlink,
  [System.Windows.Automation.ControlType]::ListItem,
  [System.Windows.Automation.ControlType]::TreeItem,
  [System.Windows.Automation.ControlType]::Slider,
  [System.Windows.Automation.ControlType]::SplitButton,
  [System.Windows.Automation.ControlType]::DataItem,
  [System.Windows.Automation.ControlType]::Document
)
$typeConds = @()
foreach ($ct in $interactiveTypes) {
  $typeConds += New-Object System.Windows.Automation.PropertyCondition(
    [System.Windows.Automation.AutomationElement]::ControlTypeProperty, $ct
  )
}
$interactiveOnlyCond = New-Object System.Windows.Automation.AndCondition(
  $notOffscreen,
  (New-Object System.Windows.Automation.OrCondition($typeConds))
)

[Console]::Out.WriteLine("READY")
[Console]::Out.Flush()

while ($null -ne ($line = [Console]::In.ReadLine())) {
  $parts = $line.Split('|', 4)
  if ($parts.Length -lt 3) {
    [Console]::Out.WriteLine("[]")
    [Console]::Out.Flush()
    continue
  }
  $hwndVal = [Int64]$parts[0]
  $maxElems = [int]$parts[1]
  $interactiveFlag = ($parts[2] -eq '1')
  $queryLower = ""
  if ($parts.Length -ge 4) { $queryLower = $parts[3].Trim().ToLowerInvariant() }
  try {
    $root = [System.Windows.Automation.AutomationElement]::FromHandle([IntPtr]::new($hwndVal))
    if ($null -eq $root) {
      [Console]::Out.WriteLine("[]")
      [Console]::Out.Flush()
      continue
    }
    $cond = if ($interactiveFlag) { $interactiveOnlyCond } else { $notOffscreen }
    $scope = $cr.Activate()
    try {
      $found = $root.FindAll([System.Windows.Automation.TreeScope]::Descendants, $cond)
    } finally {
      $scope.Dispose()
    }
    $results = New-Object System.Collections.ArrayList
    $count = $found.Count
    for ($i = 0; $i -lt $count -and $results.Count -lt $maxElems; $i++) {
      $el = $found.Item($i)
      $rect = $el.Cached.BoundingRectangle
      if ([double]::IsInfinity($rect.Width) -or [double]::IsInfinity($rect.Height) -or $rect.Width -le 1 -or $rect.Height -le 1) {
        continue
      }
      $name = ([string]$el.Cached.Name) -replace '[\x00-\x1F]', ' '
      $aid = ([string]$el.Cached.AutomationId) -replace '[\x00-\x1F]', ' '
      $ctype = ($el.Cached.ControlType.ProgrammaticName -replace '^ControlType\.', '') -replace '[\x00-\x1F]', ''
      if ($queryLower -ne "") {
        $qNorm = ($queryLower -replace '[\u2018\u2019]', "'" -replace '[\u201C\u201D]', '"' -replace '\s+', ' ').Trim()
        $nLow = ($name.ToLowerInvariant() -replace '[\u2018\u2019]', "'" -replace '[\u201C\u201D]', '"' -replace '\s+', ' ').Trim()
        $aLow = ($aid.ToLowerInvariant() -replace '[\u2018\u2019]', "'" -replace '[\u201C\u201D]', '"' -replace '\s+', ' ').Trim()
        if (-not $nLow.Contains($qNorm) -and -not $aLow.Contains($qNorm)) {
          continue
        }
      } elseif (-not $interactiveFlag -and -not $name -and -not $aid) {
        continue
      }
      $x = [int][math]::Round($rect.X)
      $y = [int][math]::Round($rect.Y)
      $w = [int][math]::Round($rect.Width)
      $h = [int][math]::Round($rect.Height)
      [void]$results.Add([pscustomobject]@{
        name = $name
        control_type = $ctype
        automation_id = $aid
        x = $x
        y = $y
        width = $w
        height = $h
        center_x = [int]($x + $w / 2)
        center_y = [int]($y + $h / 2)
        enabled = [bool]$el.Cached.IsEnabled
      })
    }
    if ($results.Count -eq 0) {
      [Console]::Out.WriteLine("[]")
    } elseif ($results.Count -eq 1) {
      [Console]::Out.WriteLine("[" + ($results[0] | ConvertTo-Json -Compress -Depth 3) + "]")
    } else {
      [Console]::Out.WriteLine(($results | ConvertTo-Json -Compress -Depth 3))
    }
  } catch {
    [Console]::Out.WriteLine("[]")
  }
  [Console]::Out.Flush()
}
`

func (w *uiaWorker) ensureStartedLocked() error {
	if w.closed {
		return errors.New("UIA worker closed")
	}
	if w.cmd != nil && w.cmd.Process != nil && w.cmd.ProcessState == nil {
		return nil
	}
	w.resetLocked()

	cmd := newHiddenPowerShellCommand(nil, uiaWorkerScript)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start UIA worker: %w", err)
	}

	reader := bufio.NewReaderSize(stdoutPipe, 256*1024)
	readyCh := make(chan error, 1)
	go func() {
		line, err := reader.ReadString('\n')
		if err != nil {
			readyCh <- err
			return
		}
		if strings.TrimSpace(line) != "READY" {
			readyCh <- fmt.Errorf("unexpected UIA worker banner: %q", strings.TrimSpace(line))
			return
		}
		readyCh <- nil
	}()

	select {
	case err := <-readyCh:
		if err != nil {
			_ = cmd.Process.Kill()
			return err
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		return errors.New("timed out starting UIA worker")
	}

	w.cmd = cmd
	w.stdin = stdin
	w.stdout = reader
	return nil
}

func (w *uiaWorker) resetLocked() {
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
		_ = w.cmd.Wait()
	}
	w.cmd = nil
	w.stdout = nil
}

func (w *uiaWorker) query(ctx context.Context, hwnd uint64, maxElements int, interactiveOnly bool, filterQuery string) ([]UIElement, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.ensureStartedLocked(); err != nil {
		return nil, err
	}

	interFlag := 0
	if interactiveOnly {
		interFlag = 1
	}
	cleanQuery := strings.NewReplacer("\r", " ", "\n", " ", "|", " ").Replace(strings.TrimSpace(filterQuery))

	if _, err := fmt.Fprintf(w.stdin, "%d|%d|%d|%s\n", hwnd, maxElements, interFlag, cleanQuery); err != nil {
		// Retry once on broken pipe.
		w.resetLocked()
		if err := w.ensureStartedLocked(); err != nil {
			return nil, err
		}
		if _, err := fmt.Fprintf(w.stdin, "%d|%d|%d|%s\n", hwnd, maxElements, interFlag, cleanQuery); err != nil {
			return nil, err
		}
	}

	type readRes struct {
		line string
		err  error
	}
	resCh := make(chan readRes, 1)
	go func() {
		line, err := w.stdout.ReadString('\n')
		resCh <- readRes{line: line, err: err}
	}()

	timeout := time.NewTimer(8 * time.Second)
	defer timeout.Stop()

	var raw string
	select {
	case r := <-resCh:
		if r.err != nil {
			w.resetLocked()
			return nil, fmt.Errorf("UIA worker read: %w", r.err)
		}
		raw = strings.TrimSpace(r.line)
	case <-timeout.C:
		w.resetLocked()
		return nil, errors.New("UIA inspect timed out")
	case <-ctx.Done():
		w.resetLocked()
		return nil, ctx.Err()
	}

	if raw == "" || raw == "[]" {
		return []UIElement{}, nil
	}
	cleanRaw := sanitizeJSONControlChars(raw)
	var elems []UIElement
	if err := json.Unmarshal([]byte(cleanRaw), &elems); err != nil {
		return nil, fmt.Errorf("parse UIA JSON: %w", err)
	}
	return elems, nil
}

// sanitizeJSONControlChars strips unescaped ASCII control bytes (< 0x20, except whitespace)
// that accessibility labels occasionally emit into PowerShell's ConvertTo-Json output.
func sanitizeJSONControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' {
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// InspectUI inspects the Windows UI Automation accessibility tree for the foreground or target window
// using a warm persistent UIA worker with native ControlType filtering and CacheRequest + FindAll.
func (b *windowsBackend) InspectUI(ctx context.Context, opts UIInspectOptions) ([]UIElement, string, error) {
	maxElements := opts.MaxElements
	if maxElements <= 0 {
		maxElements = 150
	}
	if maxElements > 400 {
		maxElements = 400
	}

	hwnd := uintptr(opts.WindowHandle)
	if hwnd == 0 {
		hwnd, _, _ = procGetForegroundWindow.Call()
	}
	if hwnd == 0 {
		return nil, "", errors.New("no foreground window found")
	}
	winTitle := getWindowTitle(hwnd)

	elems, err := globalUIA.query(ctx, uint64(hwnd), maxElements, opts.InteractiveOnly, opts.Query)
	if err != nil {
		return nil, winTitle, err
	}
	return elems, winTitle, nil
}

const (
	notifyTitleEnvKey   = "GEMINI_PC_NOTIFY_TITLE"
	notifyMessageEnvKey = "GEMINI_PC_NOTIFY_MESSAGE"
	maxNotifyTitleRunes = 256
	maxNotifyMsgRunes   = 2048
	powershellWaitDelay = 2 * time.Second
)

func resolveWindowsPowerShell() string {
	return resolveWindowsPowerShellFromRoot(os.Getenv("SystemRoot"))
}

func resolveWindowsPowerShellFromRoot(systemRoot string) string {
	root := strings.TrimSpace(systemRoot)
	if root != "" {
		candidate := filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return "powershell.exe"
}

func newHiddenPowerShellCommand(ctx context.Context, script string) *exec.Cmd {
	exe := resolveWindowsPowerShell()
	args := []string{"-NoProfile", "-NonInteractive", "-Command", script}
	var cmd *exec.Cmd
	if ctx != nil {
		cmd = exec.CommandContext(ctx, exe, args...)
	} else {
		cmd = exec.Command(exe, args...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.WaitDelay = powershellWaitDelay
	return cmd
}

const notifyToastScript = `
[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] | Out-Null
[Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType = WindowsRuntime] | Out-Null
$xml = New-Object Windows.Data.Xml.Dom.XmlDocument
$xml.LoadXml('<toast><visual><binding template="ToastText02"><text id="1"></text><text id="2"></text></binding></visual></toast>')
$nodes = $xml.GetElementsByTagName('text')
$nodes.Item(0).AppendChild($xml.CreateTextNode([string]$env:GEMINI_PC_NOTIFY_TITLE)) | Out-Null
$nodes.Item(1).AppendChild($xml.CreateTextNode([string]$env:GEMINI_PC_NOTIFY_MESSAGE)) | Out-Null
$toast = [Windows.UI.Notifications.ToastNotification]::new($xml)
$notifier = [Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier('{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe')
$notifier.Show($toast)
`

// sanitizeToastText removes XML 1.0 invalid control characters (< 0x20 except
// tab/LF/CR), ASCII DEL (0x7F), and non-characters (0xFFFE, 0xFFFF), and caps
// output to maxRunes runes when maxRunes > 0.
func sanitizeToastText(s string, maxRunes int) string {
	growCap := len(s)
	if maxRunes > 0 && growCap > maxRunes*4 {
		growCap = maxRunes * 4
	}
	var b strings.Builder
	b.Grow(growCap)
	n := 0
	for _, r := range s {
		if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0x7F {
			continue
		}
		if r == 0xFFFE || r == 0xFFFF {
			continue
		}
		if maxRunes > 0 && n >= maxRunes {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// notifyCommandEnv returns a copy of base with any pre-existing notify env
// entries removed (case-insensitively on Windows) and the new values appended.
func notifyCommandEnv(base []string, title, message string) []string {
	env := make([]string, 0, len(base)+2)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, notifyTitleEnvKey) || strings.EqualFold(k, notifyMessageEnvKey) {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		notifyTitleEnvKey+"="+title,
		notifyMessageEnvKey+"="+message,
	)
	return env
}

func buildNotifyCommand(ctx context.Context, title, message string) *exec.Cmd {
	cleanTitle := sanitizeToastText(title, maxNotifyTitleRunes)
	if strings.TrimSpace(cleanTitle) == "" {
		cleanTitle = "PC Control (gemini-pc-mcp)"
	}
	cleanMessage := sanitizeToastText(message, maxNotifyMsgRunes)

	cmd := newHiddenPowerShellCommand(ctx, notifyToastScript)
	cmd.Env = notifyCommandEnv(os.Environ(), cleanTitle, cleanMessage)
	return cmd
}

// Notify displays a native Windows toast notification.
func (b *windowsBackend) Notify(ctx context.Context, title, message string) error {
	execCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := buildNotifyCommand(execCtx, title, message)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("toast notification failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// MediaControl sends native Windows media transport and volume keys via SendInput.
func (b *windowsBackend) MediaControl(_ context.Context, action string, steps int) error {
	if steps <= 0 {
		steps = 1
	}
	if steps > 50 {
		steps = 50
	}
	var keyName string
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "play_pause", "play", "pause":
		keyName = "media_play_pause"
		steps = 1
	case "next":
		keyName = "media_next"
		steps = 1
	case "prev", "previous":
		keyName = "media_prev"
		steps = 1
	case "stop":
		keyName = "media_stop"
		steps = 1
	case "mute":
		keyName = "volume_mute"
		steps = 1
	case "volume_up":
		keyName = "volume_up"
	case "volume_down":
		keyName = "volume_down"
	default:
		return fmt.Errorf("unsupported media_control action %q (use play_pause, next, prev, stop, mute, volume_up, volume_down)", action)
	}
	vk, ext, err := parseVirtualKey(keyName)
	if err != nil {
		return err
	}
	for i := 0; i < steps; i++ {
		if err := sendKeyTap(vk, ext); err != nil {
			return err
		}
		if steps > 1 {
			time.Sleep(25 * time.Millisecond)
		}
	}
	return nil
}

// RecyclePath moves a file or folder safely into the Windows Recycle Bin via SHFileOperationW.
func (b *windowsBackend) RecyclePath(_ context.Context, path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// SHFileOperationW requires a double-null-terminated UTF-16 string.
	encoded := append(utf16.Encode([]rune(abs)), 0, 0)
	op := shFileOpStructW{
		Func:  foDelete,
		From:  &encoded[0],
		Flags: fofAllowUndo | fofNoConfirmation | fofNoErrorUI | fofSilent,
	}
	r, _, _ := procSHFileOperationW.Call(uintptr(unsafe.Pointer(&op)))
	if r != 0 {
		return fmt.Errorf("SHFileOperationW recycle failed (code %d)", r)
	}
	if op.AnyOperationsAborted != 0 {
		return errors.New("recycle operation was aborted")
	}
	return nil
}

// PowerAction locks the workstation, puts the PC to sleep, or adjusts laptop display brightness.
func (b *windowsBackend) PowerAction(ctx context.Context, action string, brightness int) error {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "lock":
		r, _, err := procLockWorkStation.Call()
		if r == 0 {
			return fmt.Errorf("LockWorkStation failed: %w", err)
		}
		return nil
	case "sleep":
		r, _, err := procSetSuspendState.Call(0, 0, 0)
		if r == 0 {
			return fmt.Errorf("SetSuspendState(sleep) failed: %w", err)
		}
		return nil
	case "brightness":
		if brightness < 0 || brightness > 100 {
			return errors.New("brightness must be between 0 and 100")
		}
		script := fmt.Sprintf(`(Get-WmiObject -Namespace root/WMI -Class WmiMonitorBrightnessMethods).WmiSetBrightness(1, %d)`, brightness)
		execCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		cmd := newHiddenPowerShellCommand(execCtx, script)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("set brightness failed (supported on laptop internal displays): %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	default:
		return fmt.Errorf("unsupported power action %q (use lock, sleep, or brightness)", action)
	}
}
