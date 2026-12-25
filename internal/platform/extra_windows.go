//go:build windows

package platform

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// uiaWorker keeps a warm PowerShell + UIAutomationClient fallback process alive if
// native COM UIA is unavailable. Embedded on windowsBackend so instances stay isolated.
type uiaWorker struct {
	mu         sync.Mutex
	closed     bool
	stopCtx    context.Context
	stopCancel context.CancelFunc
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdoutPipe io.ReadCloser
	stdout     *bufio.Reader
}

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

function Escape-JsonStr([string]$s) {
  if ([string]::IsNullOrEmpty($s)) { return "" }
  $sb = New-Object System.Text.StringBuilder($s.Length + 8)
  for ($k = 0; $k -lt $s.Length; $k++) {
    $ch = $s[$k]
    $code = [int]$ch
    if ($code -lt 32) { [void]$sb.Append(' ') }
    elseif ($ch -eq '"') { [void]$sb.Append('\"') }
    elseif ($ch -eq '\') { [void]$sb.Append('\\') }
    else { [void]$sb.Append($ch) }
  }
  return $sb.ToString()
}

function Normalize-Query([string]$s) {
  if ([string]::IsNullOrEmpty($s)) { return "" }
  return ($s.ToLowerInvariant() -replace '[\u2018\u2019]', "'" -replace '[\u201C\u201D]', '"' -replace '\s+', ' ').Trim()
}

[Console]::Out.WriteLine("READY")
[Console]::Out.Flush()

while ($null -ne ($line = [Console]::In.ReadLine())) {
  try {
    $parts = $line.Split('|', 4)
    if ($parts.Length -lt 3) {
      [Console]::Out.WriteLine("[]")
      [Console]::Out.Flush()
      continue
    }
    $hwndVal = [Int64]$parts[0]
    $maxElems = [int]$parts[1]
    $interactiveFlag = ($parts[2] -eq '1')
    $qNorm = ""
    if ($parts.Length -ge 4 -and $parts[3].Trim() -ne "") {
      $qNorm = Normalize-Query $parts[3]
    }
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
    $out = New-Object System.Text.StringBuilder(4096)
    [void]$out.Append('[')
    $emitted = 0
    $count = $found.Count
    for ($i = 0; $i -lt $count -and $emitted -lt $maxElems; $i++) {
      $el = $found.Item($i)
      $rect = $el.Cached.BoundingRectangle
      if ([double]::IsNaN($rect.X) -or [double]::IsNaN($rect.Y) -or [double]::IsNaN($rect.Width) -or [double]::IsNaN($rect.Height) -or
          [double]::IsInfinity($rect.X) -or [double]::IsInfinity($rect.Y) -or [double]::IsInfinity($rect.Width) -or [double]::IsInfinity($rect.Height) -or
          $rect.Width -le 1 -or $rect.Height -le 1) {
        continue
      }
      $name = [string]$el.Cached.Name
      $aid = [string]$el.Cached.AutomationId
      $ctype = $el.Cached.ControlType.ProgrammaticName
      if ($ctype.StartsWith('ControlType.')) { $ctype = $ctype.Substring(12) }
      if ($qNorm -ne "") {
        $nLow = Normalize-Query $name
        $aLow = Normalize-Query $aid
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
      $cx = [int]($x + [math]::Floor($w / 2))
      $cy = [int]($y + [math]::Floor($h / 2))
      $en = if ([bool]$el.Cached.IsEnabled) { "true" } else { "false" }
      if ($emitted -gt 0) { [void]$out.Append(',') }
      [void]$out.Append('{"name":"').Append((Escape-JsonStr $name))
      [void]$out.Append('","control_type":"').Append((Escape-JsonStr $ctype))
      [void]$out.Append('","automation_id":"').Append((Escape-JsonStr $aid))
      [void]$out.Append('","x":').Append($x)
      [void]$out.Append(',"y":').Append($y)
      [void]$out.Append(',"width":').Append($w)
      [void]$out.Append(',"height":').Append($h)
      [void]$out.Append(',"center_x":').Append($cx)
      [void]$out.Append(',"center_y":').Append($cy)
      [void]$out.Append(',"enabled":').Append($en).Append('}')
      $emitted++
    }
    [void]$out.Append(']')
    [Console]::Out.WriteLine($out.ToString())
  } catch {
    [Console]::Out.WriteLine("[]")
  }
  [Console]::Out.Flush()
}
`

func (w *uiaWorker) warmup() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		_ = w.ensureStartedLocked(context.Background())
	}
}

func (w *uiaWorker) close() {
	w.mu.Lock()
	cancel := w.stopCancel
	w.closed = true
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	w.resetLocked()
}

func (w *uiaWorker) ensureStartedLocked(ctx context.Context) error {
	if w.closed {
		return errors.New("UIA worker closed")
	}
	if w.cmd != nil && w.cmd.Process != nil && w.cmd.ProcessState == nil {
		return nil
	}
	w.resetLocked()

	stopCtx, stopCancel := context.WithCancel(context.Background())
	w.stopCtx = stopCtx
	w.stopCancel = stopCancel

	cmd := newHiddenPowerShellCommand(nil, uiaWorkerScript)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stopCancel()
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		stopCancel()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdoutPipe.Close()
		stopCancel()
		return fmt.Errorf("start UIA worker: %w", err)
	}

	reader := bufio.NewReaderSize(stdoutPipe, 256*1024)
	readyCh := make(chan error, 1)
	go func() {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			readyCh <- readErr
			return
		}
		if strings.TrimSpace(line) != "READY" {
			readyCh <- fmt.Errorf("unexpected UIA worker banner: %q", strings.TrimSpace(line))
			return
		}
		readyCh <- nil
	}()

	cleanupFailed := func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-readyCh
		_ = stdoutPipe.Close()
		_ = cmd.Wait()
		stopCancel()
	}

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	select {
	case startErr := <-readyCh:
		if startErr != nil {
			_ = stdin.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = stdoutPipe.Close()
			_ = cmd.Wait()
			stopCancel()
			return startErr
		}
	case <-stopCtx.Done():
		cleanupFailed()
		return errors.New("UIA worker closed during startup")
	case <-ctxDone:
		cleanupFailed()
		return ctx.Err()
	case <-timer.C:
		cleanupFailed()
		return errors.New("timed out starting UIA worker")
	}

	w.cmd = cmd
	w.stdin = stdin
	w.stdoutPipe = stdoutPipe
	w.stdout = reader
	return nil
}

func (w *uiaWorker) resetLocked() {
	if w.stopCancel != nil {
		w.stopCancel()
		w.stopCancel = nil
		w.stopCtx = nil
	}
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.stdoutPipe != nil {
		_ = w.stdoutPipe.Close()
		w.stdoutPipe = nil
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

	if err := w.ensureStartedLocked(ctx); err != nil {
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
		if err := w.ensureStartedLocked(ctx); err != nil {
			return nil, err
		}
		if _, err := fmt.Fprintf(w.stdin, "%d|%d|%d|%s\n", hwnd, maxElements, interFlag, cleanQuery); err != nil {
			return nil, err
		}
	}

	// Capture reader locally before spawning goroutine so w.resetLocked() setting w.stdout=nil cannot race.
	stdout := w.stdout
	type readRes struct {
		line string
		err  error
	}
	resCh := make(chan readRes, 1)
	go func() {
		line, err := stdout.ReadString('\n')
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
		if w.cmd != nil && w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		<-resCh
		w.resetLocked()
		return nil, errors.New("UIA inspect timed out")
	case <-ctx.Done():
		if w.cmd != nil && w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		<-resCh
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
// that accessibility labels occasionally emit into PowerShell's JSON output.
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

// InspectUI inspects the Windows UI Automation accessibility tree for the foreground or target window.
// Uses the native in-process COM UIA client first (~5-15ms), with automatic fallback to the warm PowerShell worker.
func (b *windowsBackend) InspectUI(ctx context.Context, opts UIInspectOptions) ([]UIElement, string, error) {
	maxElements := opts.MaxElements
	if maxElements <= 0 {
		maxElements = 150
	}
	if maxElements > 400 {
		maxElements = 400
	}

	if opts.WindowHandle > math.MaxInt64 {
		return nil, "", fmt.Errorf("invalid window handle %d", opts.WindowHandle)
	}
	hwnd := uintptr(opts.WindowHandle)
	if hwnd == 0 {
		hwnd, _, _ = procGetForegroundWindow.Call()
	}
	if hwnd == 0 {
		return nil, "", errors.New("no foreground window found")
	}
	if r, _, _ := procIsWindow.Call(hwnd); r == 0 {
		return nil, "", fmt.Errorf("invalid window handle %d", hwnd)
	}
	winTitle := getWindowTitle(hwnd)

	elems, err := b.comUIA.query(ctx, hwnd, maxElements, opts.InteractiveOnly, opts.Query)
	if err == nil {
		return elems, winTitle, nil
	}
	if ctx.Err() != nil {
		return nil, winTitle, ctx.Err()
	}

	elems, err = b.uia.query(ctx, uint64(hwnd), maxElements, opts.InteractiveOnly, opts.Query)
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
	if sysDir, err := windows.GetSystemDirectory(); err == nil && strings.TrimSpace(sysDir) != "" {
		candidate := filepath.Join(sysDir, "WindowsPowerShell", "v1.0", "powershell.exe")
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return candidate
		}
	}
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
func (b *windowsBackend) MediaControl(ctx context.Context, action string, steps int) error {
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
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if err := sendKeyTap(vk, ext); err != nil {
			return err
		}
		if steps > 1 && i < steps-1 {
			if ctx != nil {
				if err := sleepCtx(ctx, 25*time.Millisecond); err != nil {
					return err
				}
			} else {
				time.Sleep(25 * time.Millisecond)
			}
		}
	}
	return nil
}

func validateRecyclePath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("recycle path is required")
	}
	if strings.ContainsRune(path, 0) {
		return "", errors.New("recycle path contains NUL byte")
	}
	if strings.ContainsAny(path, "*?") {
		return "", errors.New("recycle path must not contain wildcards (* or ?)")
	}
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) {
		return "", errors.New("recycle path does not support Win32 device prefixes")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if strings.ContainsRune(abs, 0) || strings.ContainsAny(abs, "*?") {
		return "", errors.New("resolved recycle path contains invalid characters")
	}
	if strings.HasPrefix(abs, `\\`) {
		return "", errors.New("cannot recycle UNC/network path safely (no Recycle Bin)")
	}
	vol := filepath.VolumeName(abs)
	if len(vol) == 2 && vol[1] == ':' {
		rootPtr, ptrErr := windows.UTF16PtrFromString(vol + `\`)
		if ptrErr == nil {
			dt, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(rootPtr)))
			if dt != driveFixed {
				return "", fmt.Errorf("cannot safely recycle path on non-fixed drive %s (no Recycle Bin)", vol)
			}
		}
	}
	return abs, nil
}

// RecyclePath moves a file or folder safely into the Windows Recycle Bin via SHFileOperationW.
func (b *windowsBackend) RecyclePath(_ context.Context, path string) error {
	abs, err := validateRecyclePath(path)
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
	runtime.KeepAlive(encoded)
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
