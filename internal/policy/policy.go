package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
)

var (
	ErrPaused      = errors.New("remote access is currently paused by the host kill-switch")
	ErrRateLimited = errors.New("rate limit exceeded; slow down tool calls")
	ErrToolDenied  = errors.New("tool is disabled or not permitted under the active policy profile")
	ErrPathDenied  = errors.New("path is not permitted under the active policy")
	ErrCmdDenied   = errors.New("command blocked by balanced safety profile")
)

const (
	defaultAuditMaxBytes = 10 * 1024 * 1024 // 10 MB before rotating audit.jsonl -> audit.jsonl.1
	defaultAuditArgsCap  = 512
)

// AuditEvent captures a single tool invocation for structured logging and UI inspection.
type AuditEvent struct {
	Timestamp  time.Time `json:"ts"`
	ClientID   string    `json:"client_id,omitempty"`
	Transport  string    `json:"transport"`
	Tool       string    `json:"tool"`
	Args       string    `json:"args,omitempty"`
	DurationMs int64     `json:"duration_ms"`
	OK         bool      `json:"ok"`
	Error      string    `json:"error,omitempty"`
}

// Engine enforces kill-switch, permission profiles, rate limits, path rules, and audit logging.
type Engine struct {
	cfg            config.PolicyConfig
	paused         atomic.Bool
	disabledTools  map[string]struct{}
	allowedPaths   []string
	allowedUNC     []string
	deniedPaths    []string
	protectedPaths []string
	balancedDeny   []*regexp.Regexp

	rateMu      sync.Mutex
	rateTokens  float64
	rateLastRef time.Time

	auditMu       sync.Mutex
	hasAuditFile  bool
	auditFile     *os.File
	auditPath     string
	auditSize     int64
	auditMaxBytes int64
	recent        []AuditEvent
	recentHead    int
	recentCount   int
	recentCap     int
}

// New creates a new policy engine and opens the JSONL audit log (if configured).
func New(cfg config.PolicyConfig) (*Engine, error) {
	e := &Engine{
		cfg:           cfg,
		disabledTools: make(map[string]struct{}, len(cfg.DisabledTools)),
		recentCap:     200,
		recent:        make([]AuditEvent, 200),
		auditMaxBytes: defaultAuditMaxBytes,
		rateTokens:    float64(cfg.RateLimitPerMin),
		rateLastRef:   time.Now(),
	}

	for _, t := range cfg.DisabledTools {
		e.disabledTools[strings.ToLower(strings.TrimSpace(t))] = struct{}{}
	}
	for _, p := range cfg.AllowedPaths {
		abs, err := normalizePath(p)
		if err != nil {
			return nil, fmt.Errorf("invalid allowed_paths entry %q: %w", p, err)
		}
		e.allowedPaths = append(e.allowedPaths, abs)
		if runtime.GOOS == "windows" && isUNCPath(abs) {
			e.allowedUNC = append(e.allowedUNC, abs)
		}
	}
	for _, p := range cfg.DeniedPaths {
		abs, err := normalizePath(p)
		if err != nil {
			return nil, fmt.Errorf("invalid denied_paths entry %q: %w", p, err)
		}
		e.deniedPaths = append(e.deniedPaths, abs)
	}

	if cfg.Profile == config.ProfileBalanced {
		e.balancedDeny = []*regexp.Regexp{
			regexp.MustCompile(`(?i)\bformat(\.com|\.exe)?\s+([^&|;]*\s)?[a-z]:`),
			regexp.MustCompile(`(?i)\bdiskpart(\.exe)?\b`),
			regexp.MustCompile(`(?i)\bbcdedit(\.exe)?\b`),
			regexp.MustCompile(`(?i)\breg(\.exe)?\s+delete\s+["']?hklm\\`),
			regexp.MustCompile(`(?i)\brm\s+([^&|;]*\s)?(-[a-z]*r[a-z]*f|-[a-z]*f[a-z]*r|-r\s+-f|-f\s+-r)\s+["']?/(?:\*|\s|$|--)`),
			regexp.MustCompile(`(?i)\b(remove-item|ri|del|erase)\b.*(-r(ec(urse)?)?|/s).*["']?(c:[\\/]windows|c:[\\/]program files|\$env:windir|%windir%)`),
			regexp.MustCompile(`(?i)\b(remove-item|ri|del|erase)\b.*["']?(c:[\\/]windows|c:[\\/]program files|\$env:windir|%windir%).*(-r(ec(urse)?)?|/s)`),
			regexp.MustCompile(`(?i)\b(rd|rmdir)(\.exe)?\b.*(/s|-r).*["']?(c:[\\/]windows|c:[\\/]program files|\$env:windir|%windir%)`),
			regexp.MustCompile(`(?i)\b(rd|rmdir)(\.exe)?\b.*["']?(c:[\\/]windows|c:[\\/]program files|\$env:windir|%windir%).*(/s|-r)`),
			regexp.MustCompile(`(?i)\b(powershell|pwsh)(\.exe)?\b.*\s-(?:e|ec|enc|enco|encod|encode|encoded|encodedc|encodedco|encodedcom|encodedcomm|encodedcomma|encodedcomman|encodedcommand)(?:\s|$)`),
		}
		e.protectedPaths = buildBalancedProtectedPaths()
	}

	if cfg.AuditLogPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.AuditLogPath), 0o700); err != nil {
			return nil, fmt.Errorf("create audit log dir: %w", err)
		}
		f, err := os.OpenFile(cfg.AuditLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open audit log %q: %w", cfg.AuditLogPath, err)
		}
		e.auditFile = f
		e.hasAuditFile = true
		e.auditPath = cfg.AuditLogPath
		if info, err := f.Stat(); err == nil {
			e.auditSize = info.Size()
		}
	}

	return e, nil
}

func buildBalancedProtectedPaths() []string {
	var raw []string
	switch runtime.GOOS {
	case "windows":
		winDir := strings.TrimSpace(os.Getenv("WINDIR"))
		if winDir == "" {
			winDir = `C:\Windows`
		}
		raw = append(raw, winDir)
		for _, envKey := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramData"} {
			if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
				raw = append(raw, v)
			}
		}
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			raw = append(raw, filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs", "Startup"))
		}
	case "linux":
		raw = []string{"/bin", "/boot", "/dev", "/etc", "/lib", "/lib64", "/proc", "/root", "/sbin", "/sys", "/usr"}
	case "darwin":
		raw = []string{"/System", "/Library", "/usr", "/etc"}
	}

	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm, err := normalizePath(p)
		if err != nil {
			// Fall back to cleaned path for non-existent optional OS directories
			// (e.g. /lib64 on some distros or unit-test environments).
			clean, _, cleanErr := cleanAndValidatePath(p)
			if cleanErr != nil {
				continue
			}
			norm = canonicalCase(clean)
		}
		if _, dup := seen[norm]; !dup {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	return out
}

// Close flushes and closes the audit log file.
func (e *Engine) Close() error {
	e.auditMu.Lock()
	defer e.auditMu.Unlock()
	if e.auditFile != nil {
		err := e.auditFile.Close()
		e.auditFile = nil
		return err
	}
	return nil
}

// Profile returns the active permission profile name.
func (e *Engine) Profile() string {
	return e.cfg.Profile
}

// Config returns a deep copy of the policy configuration.
func (e *Engine) Config() config.PolicyConfig {
	cp := e.cfg
	cp.DisabledTools = slices.Clone(e.cfg.DisabledTools)
	cp.AllowedPaths = slices.Clone(e.cfg.AllowedPaths)
	cp.DeniedPaths = slices.Clone(e.cfg.DeniedPaths)
	return cp
}

// Paused returns true if the kill-switch is engaged.
func (e *Engine) Paused() bool {
	return e.paused.Load()
}

// SetPaused toggles the global kill-switch.
func (e *Engine) SetPaused(p bool) {
	e.paused.Store(p)
}

// ToolAllowed reports whether a tool is statically permitted by the active profile and disabled list.
// Tools that fail this check are neither advertised in tools/list nor callable.
func (e *Engine) ToolAllowed(toolName string, readOnly bool) bool {
	if _, disabled := e.disabledTools[strings.ToLower(toolName)]; disabled {
		return false
	}
	if e.cfg.Profile == config.ProfileReadOnly && !readOnly {
		return false
	}
	return true
}

// CheckTool verifies kill-switch, profile permissions, disabled list, and rate limit.
func (e *Engine) CheckTool(toolName string, readOnly bool) error {
	if e.paused.Load() {
		return ErrPaused
	}
	if _, disabled := e.disabledTools[strings.ToLower(toolName)]; disabled {
		return fmt.Errorf("%w: %s", ErrToolDenied, toolName)
	}
	if e.cfg.Profile == config.ProfileReadOnly && !readOnly {
		return fmt.Errorf("%w: %s requires write/exec permissions (current profile: readonly)", ErrToolDenied, toolName)
	}
	if !e.allowRate() {
		return ErrRateLimited
	}
	return nil
}

// CheckPath validates filesystem access against allowed_paths / denied_paths and profile rules.
func (e *Engine) CheckPath(target string, write bool) error {
	_, err := e.checkPathResolved(target, write, false)
	return err
}

// CheckPathTree validates access to target and ensures no denied_paths entry
// (or balanced protected directory when write=true) is a descendant of target.
// Use this for recursive/bulk operations like move and delete.
func (e *Engine) CheckPathTree(target string, write bool) error {
	needResolve := len(e.deniedPaths) > 0 || (write && len(e.protectedPaths) > 0)
	norm, err := e.checkPathResolved(target, write, needResolve)
	if err != nil {
		return err
	}
	for _, denied := range e.deniedPaths {
		if pathHasPrefix(denied, norm) {
			return fmt.Errorf("%w: %s contains denied path %s", ErrPathDenied, target, denied)
		}
	}
	if write && len(e.protectedPaths) > 0 {
		for _, protected := range e.protectedPaths {
			if pathHasPrefix(protected, norm) {
				return fmt.Errorf("%w: %s contains protected path %s", ErrPathDenied, target, protected)
			}
		}
	}
	return nil
}

func (e *Engine) checkPathResolved(target string, write bool, forceResolve bool) (string, error) {
	if e.paused.Load() {
		return "", ErrPaused
	}
	if write && e.cfg.Profile == config.ProfileReadOnly {
		return "", fmt.Errorf("%w: write denied in readonly profile", ErrPathDenied)
	}

	cleaned, isUNC, err := cleanAndValidatePath(target)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", target, err)
	}

	// Block Windows UNC paths before touching the filesystem (prevents outbound SMB/NTLM leaks)
	// unless explicitly covered by an allowed_paths UNC entry.
	if runtime.GOOS == "windows" && isUNC {
		lowerClean := canonicalCase(cleaned)
		if !e.matchesAllowedUNC(lowerClean) {
			return "", fmt.Errorf("%w: UNC path %s is not in allowed_paths", ErrPathDenied, target)
		}
	}

	needPolicyCheck := forceResolve ||
		len(e.deniedPaths) > 0 ||
		len(e.allowedPaths) > 0 ||
		(write && len(e.protectedPaths) > 0)

	if !needPolicyCheck {
		return canonicalCase(cleaned), nil
	}

	norm, err := resolvePathSymlinks(cleaned)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", target, err)
	}
	norm = canonicalCase(norm)

	// Re-check UNC after symlink/junction resolution in case a local symlink/junction targets UNC.
	if runtime.GOOS == "windows" && isUNCPath(norm) && !e.matchesAllowedUNC(norm) {
		return "", fmt.Errorf("%w: UNC path %s is not in allowed_paths", ErrPathDenied, target)
	}

	for _, denied := range e.deniedPaths {
		if pathHasPrefix(norm, denied) {
			return "", fmt.Errorf("%w: %s is in denied_paths", ErrPathDenied, target)
		}
	}
	if len(e.allowedPaths) > 0 {
		ok := false
		for _, allowed := range e.allowedPaths {
			if pathHasPrefix(norm, allowed) {
				ok = true
				break
			}
		}
		if !ok {
			return "", fmt.Errorf("%w: %s is outside allowed_paths", ErrPathDenied, target)
		}
	}
	if write && len(e.protectedPaths) > 0 {
		for _, protected := range e.protectedPaths {
			if pathHasPrefix(norm, protected) {
				return "", fmt.Errorf("%w: writes to %s blocked in balanced profile", ErrPathDenied, protected)
			}
		}
	}
	return norm, nil
}

func (e *Engine) matchesAllowedUNC(lowerPath string) bool {
	for _, allowed := range e.allowedUNC {
		if pathHasPrefix(lowerPath, allowed) {
			return true
		}
	}
	return false
}

// CheckCommand validates a shell command against profile safety rules.
func (e *Engine) CheckCommand(cmd string) error {
	if e.paused.Load() {
		return ErrPaused
	}
	if e.cfg.Profile == config.ProfileReadOnly {
		return fmt.Errorf("%w: shell execution disabled in readonly profile", ErrToolDenied)
	}
	for _, rx := range e.balancedDeny {
		if rx.MatchString(cmd) {
			return fmt.Errorf("%w: matched safety rule %q", ErrCmdDenied, rx.String())
		}
	}
	return nil
}

func (e *Engine) allowRate() bool {
	if e.cfg.RateLimitPerMin <= 0 {
		return true
	}
	e.rateMu.Lock()
	defer e.rateMu.Unlock()

	now := time.Now()
	elapsed := now.Sub(e.rateLastRef).Seconds()
	e.rateLastRef = now

	ratePerSec := float64(e.cfg.RateLimitPerMin) / 60.0
	e.rateTokens += elapsed * ratePerSec
	maxTokens := float64(e.cfg.RateLimitPerMin)
	if e.rateTokens > maxTokens {
		e.rateTokens = maxTokens
	}
	if e.rateTokens < 1.0 {
		return false
	}
	e.rateTokens -= 1.0
	return true
}

// RecordAudit writes an AuditEvent to the JSONL audit log and the in-memory ring buffer.
func (e *Engine) RecordAudit(ev AuditEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if len(ev.Args) > defaultAuditArgsCap {
		ev.Args = TruncateUTF8(ev.Args, defaultAuditArgsCap) + "...(truncated)"
	}

	// Marshal JSON outside the lock only when file logging is configured.
	var line []byte
	if e.hasAuditFile {
		if b, err := json.Marshal(ev); err == nil {
			line = append(b, '\n')
		}
	}

	e.auditMu.Lock()
	defer e.auditMu.Unlock()

	if e.recentCap > 0 {
		if e.recentCount < e.recentCap {
			idx := (e.recentHead + e.recentCount) % e.recentCap
			e.recent[idx] = ev
			e.recentCount++
		} else {
			e.recent[e.recentHead] = ev
			e.recentHead = (e.recentHead + 1) % e.recentCap
		}
	}

	if e.auditFile != nil && len(line) > 0 {
		if e.auditMaxBytes > 0 && e.auditSize+int64(len(line)) > e.auditMaxBytes {
			e.rotateAuditLocked()
		}
		if e.auditFile != nil {
			if n, err := e.auditFile.Write(line); err == nil {
				e.auditSize += int64(n)
			}
		}
	}
}

func (e *Engine) rotateAuditLocked() {
	if e.auditFile == nil || e.auditPath == "" {
		return
	}
	_ = e.auditFile.Close()
	e.auditFile = nil

	backup := e.auditPath + ".1"
	_ = os.Remove(backup)
	_ = os.Rename(e.auditPath, backup)

	f, err := os.OpenFile(e.auditPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err == nil {
		e.auditFile = f
		e.auditSize = 0
	}
}

// RecentAudit returns up to n most recent audit events (newest last).
func (e *Engine) RecentAudit(n int) []AuditEvent {
	e.auditMu.Lock()
	defer e.auditMu.Unlock()

	if n <= 0 || n > e.recentCount {
		n = e.recentCount
	}
	out := make([]AuditEvent, n)
	start := (e.recentHead + e.recentCount - n) % e.recentCap
	for i := 0; i < n; i++ {
		out[i] = e.recent[(start+i)%e.recentCap]
	}
	return out
}

// TruncateUTF8 truncates s to at most maxBytes bytes without splitting a multi-byte UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func normalizePath(p string) (string, error) {
	cleaned, _, err := cleanAndValidatePath(p)
	if err != nil {
		return "", err
	}
	resolved, err := resolvePathSymlinks(cleaned)
	if err != nil {
		return "", err
	}
	return canonicalCase(resolved), nil
}

func cleanAndValidatePath(p string) (cleaned string, isUNC bool, err error) {
	if strings.ContainsRune(p, 0) {
		return "", false, fmt.Errorf("path %q contains NUL byte", p)
	}
	if runtime.GOOS == "windows" {
		trimmed := strings.TrimSpace(p)
		slashNorm := strings.ReplaceAll(trimmed, "/", `\`)
		if strings.HasPrefix(slashNorm, `\\.\`) {
			return "", false, fmt.Errorf("Windows device path %q is not allowed", p)
		}
		if strings.HasPrefix(slashNorm, `\\?\`) {
			rest := slashNorm[4:]
			switch {
			case len(rest) >= 4 && strings.EqualFold(rest[:4], `UNC\`):
				p = `\\` + rest[4:]
			case len(rest) >= 3 && isASCIIAlpha(rest[0]) && rest[1] == ':' && rest[2] == '\\':
				p = rest
			default:
				return "", false, fmt.Errorf("Windows namespace path %q is not allowed", p)
			}
			slashNorm = strings.ReplaceAll(strings.TrimSpace(p), "/", `\`)
		}

		if err := validateWindowsPathSyntax(p, slashNorm); err != nil {
			return "", false, err
		}
	}

	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", false, err
	}
	if runtime.GOOS == "windows" {
		isUNC = isUNCPath(abs)
	}
	return abs, isUNC, nil
}

func validateWindowsPathSyntax(orig, slashNorm string) error {
	if slashNorm == "" {
		return nil
	}
	// Check for NTFS alternate data streams (any ':' after the optional drive prefix).
	afterDrive := slashNorm
	if len(slashNorm) >= 2 && isASCIIAlpha(slashNorm[0]) && slashNorm[1] == ':' {
		afterDrive = slashNorm[2:]
	}
	if strings.ContainsRune(afterDrive, ':') {
		return fmt.Errorf("Windows alternate data stream path %q is not allowed", orig)
	}

	// Inspect each path segment for reserved DOS device names and trailing dots/spaces
	// (Win32 strips trailing dots/spaces on open, which can evade denied_paths).
	body := afterDrive
	if strings.HasPrefix(body, `\\`) {
		// Skip \\server\share prefix segments when checking segments.
		trimmedUNC := strings.TrimLeft(body, `\`)
		parts := strings.Split(trimmedUNC, `\`)
		if len(parts) > 2 {
			body = strings.Join(parts[2:], `\`)
		} else {
			body = ""
		}
	}
	for _, seg := range strings.Split(body, `\`) {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return fmt.Errorf("Windows path segment with trailing dot or space in %q is not allowed", orig)
		}
		base, _, _ := strings.Cut(seg, ".")
		if isWindowsReservedDevice(base) {
			return fmt.Errorf("Windows reserved device name %q in %q is not allowed", base, orig)
		}
	}
	return nil
}

func isWindowsReservedDevice(base string) bool {
	switch strings.ToUpper(strings.TrimRight(base, " .")) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isUNCPath(p string) bool {
	return strings.HasPrefix(p, `\\`)
}

func canonicalCase(p string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

func resolvePathSymlinks(abs string) (string, error) {
	current := abs
	var missing []string
	for {
		resolved, resolveErr := filepath.EvalSymlinks(current)
		if resolveErr == nil {
			abs = resolved
			for i := len(missing) - 1; i >= 0; i-- {
				abs = filepath.Join(abs, missing[i])
			}
			break
		}
		if !errors.Is(resolveErr, os.ErrNotExist) {
			return "", fmt.Errorf("resolve path %q: %w", current, resolveErr)
		}
		if _, lstatErr := os.Lstat(current); lstatErr == nil {
			return "", fmt.Errorf("resolve existing path %q: %w", current, resolveErr)
		} else if !errors.Is(lstatErr, os.ErrNotExist) {
			return "", fmt.Errorf("inspect path %q: %w", current, lstatErr)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("resolve path %q: %w", abs, resolveErr)
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
	return abs, nil
}

func pathHasPrefix(path, prefix string) bool {
	if path == prefix {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(prefix, sep) {
		prefix += sep
	}
	return strings.HasPrefix(path, prefix)
}
