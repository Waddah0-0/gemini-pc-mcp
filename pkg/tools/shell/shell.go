package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

const (
	maxCaptureBytes   = 4 * 1024 * 1024 // 4 MB in-memory cap per stream
	maxSpillFiles     = 50
	spillFileTTL      = 30 * time.Minute
	commandWaitDelay  = 2 * time.Second
)

// Register adds shell, interactive session, and process management tools to the MCP server.
func Register(srv *mcp.Server, deps tools.Dependencies) {
	registerShellExec(srv, deps)
	registerInteractiveSessions(srv, deps)
	registerProcessList(srv, deps)
	registerProcessKill(srv, deps)
}

type limitedBuffer struct {
	buf     bytes.Buffer
	limit   int
	dropped int64
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if w.limit > 0 {
		rem := w.limit - w.buf.Len()
		if rem <= 0 {
			w.dropped += int64(origLen)
			return origLen, nil
		}
		if len(p) > rem {
			w.dropped += int64(len(p) - rem)
			p = p[:rem]
		}
	}
	_, _ = w.buf.Write(p)
	return origLen, nil
}

func (w *limitedBuffer) String() string {
	s := w.buf.String()
	if w.dropped > 0 {
		s += fmt.Sprintf("\n... [dropped %d additional output bytes past %dMB capture cap] ...", w.dropped, w.limit/(1024*1024))
	}
	return s
}

type shellExecInput struct {
	Command    string            `json:"command" jsonschema:"The shell command to execute on the host computer"`
	Shell      string            `json:"shell,omitempty" jsonschema:"Optional shell to use: powershell (default on Windows), pwsh, cmd, or sh"`
	Cwd        string            `json:"cwd,omitempty" jsonschema:"Optional working directory for the command"`
	TimeoutSec int               `json:"timeout_sec,omitempty" jsonschema:"Optional execution timeout in seconds (default from config, max 600)"`
	Env        map[string]string `json:"env,omitempty" jsonschema:"Optional extra environment variables to inject"`
}

type shellExecOutput struct {
	ExitCode      int    `json:"exit_code"`
	Stdout        string `json:"stdout"`
	Stderr        string `json:"stderr"`
	TimedOut      bool   `json:"timed_out"`
	Truncated     bool   `json:"truncated,omitempty"`
	FullOutputLog string `json:"full_output_log,omitempty"`
	DurationMs    int64  `json:"duration_ms"`
}

func registerShellExec(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "shell_exec",
		Title:       "Execute Shell Command",
		Description: "Execute a command in PowerShell, cmd, or sh on the host computer and return stdout, stderr, and exit code.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			IdempotentHint:  false,
			OpenWorldHint:   tools.BoolPtr(true),
		},
	}, func(ctx context.Context, in shellExecInput) (shellExecOutput, error) {
		var out shellExecOutput
		if strings.TrimSpace(in.Command) == "" {
			return out, errors.New("command is required")
		}
		if err := deps.Policy.CheckCommand(in.Command); err != nil {
			return out, err
		}
		if in.Cwd != "" {
			if err := deps.Policy.CheckPath(in.Cwd, false); err != nil {
				return out, err
			}
		}

		timeoutSec := in.TimeoutSec
		if timeoutSec <= 0 {
			timeoutSec = deps.Policy.Config().DefaultShellTimeoutSec
		}
		if timeoutSec <= 0 {
			timeoutSec = 60
		}
		if timeoutSec > 600 {
			timeoutSec = 600
		}

		execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()

		bin, args := resolveShell(in.Shell, in.Command)
		cmd := exec.CommandContext(execCtx, bin, args...)
		hideWindow(cmd)
		cmd.WaitDelay = commandWaitDelay
		if in.Cwd != "" {
			cmd.Dir = in.Cwd
		}
		if len(in.Env) > 0 {
			env := os.Environ()
			for k, v := range in.Env {
				env = append(env, k+"="+v)
			}
			cmd.Env = env
		}

		stdoutBuf := &limitedBuffer{limit: maxCaptureBytes}
		stderrBuf := &limitedBuffer{limit: maxCaptureBytes}
		cmd.Stdout = stdoutBuf
		cmd.Stderr = stderrBuf

		start := time.Now()
		err := cmd.Run()
		out.DurationMs = time.Since(start).Milliseconds()

		// Check parent context cancellation first so user Esc cancellation is never
		// masked as a regular non-zero ExitError.
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			out.TimedOut = true
			out.ExitCode = -1
		} else if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				out.ExitCode = exitErr.ExitCode()
			} else {
				return out, fmt.Errorf("failed to start shell %q: %w", bin, err)
			}
		}

		maxBytes := deps.Policy.Config().MaxOutputBytes
		if maxBytes <= 0 {
			maxBytes = 32768
		}
		stdoutStr, trunc1, log1 := truncateOutput(stdoutBuf.String(), maxBytes, "stdout", true)
		stderrStr, trunc2, log2 := truncateOutput(stderrBuf.String(), maxBytes/2, "stderr", true)
		out.Stdout = stdoutStr
		out.Stderr = stderrStr
		out.Truncated = trunc1 || trunc2 || stdoutBuf.dropped > 0 || stderrBuf.dropped > 0
		if log1 != "" {
			out.FullOutputLog = log1
		} else if log2 != "" {
			out.FullOutputLog = log2
		}

		return out, nil
	})
}

// lookPwsh caches the PowerShell 7 lookup so repeat shell_exec calls avoid repeated PATH scans.
var lookPwsh = sync.OnceValue(func() string {
	p, err := exec.LookPath("pwsh")
	if err != nil {
		return ""
	}
	return p
})

func resolveShell(requested, command string) (string, []string) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if runtime.GOOS == "windows" {
		switch req {
		case "cmd", "cmd.exe":
			return resolveSystemShellBinary("cmd.exe"), []string{"/C", command}
		case "pwsh":
			if p := lookPwsh(); p != "" {
				return p, []string{"-NoProfile", "-NonInteractive", "-Command", command}
			}
			return resolveSystemShellBinary("powershell.exe"), []string{"-NoProfile", "-NonInteractive", "-Command", command}
		default:
			if p := lookPwsh(); p != "" && req == "" {
				return p, []string{"-NoProfile", "-NonInteractive", "-Command", command}
			}
			return resolveSystemShellBinary("powershell.exe"), []string{"-NoProfile", "-NonInteractive", "-Command", command}
		}
	}
	switch req {
	case "bash":
		return "bash", []string{"-c", command}
	case "zsh":
		return "zsh", []string{"-c", command}
	default:
		return "sh", []string{"-c", command}
	}
}

type spillEntry struct {
	path  string
	timer *time.Timer
}

var spillTracker = struct {
	mu      sync.Mutex
	entries []spillEntry
}{}

func trackSpillFile(path string) {
	var timer *time.Timer
	timer = time.AfterFunc(spillFileTTL, func() {
		_ = os.Remove(path)
		spillTracker.mu.Lock()
		for i, e := range spillTracker.entries {
			if e.path == path {
				spillTracker.entries = append(spillTracker.entries[:i], spillTracker.entries[i+1:]...)
				break
			}
		}
		spillTracker.mu.Unlock()
	})

	spillTracker.mu.Lock()
	spillTracker.entries = append(spillTracker.entries, spillEntry{path: path, timer: timer})
	for len(spillTracker.entries) > maxSpillFiles {
		oldest := spillTracker.entries[0]
		spillTracker.entries = spillTracker.entries[1:]
		oldest.timer.Stop()
		_ = os.Remove(oldest.path)
	}
	spillTracker.mu.Unlock()
}

func truncateOutput(s string, maxBytes int, label string, spill bool) (trimmed string, truncated bool, spillPath string) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false, ""
	}
	if spill {
		if f, err := os.CreateTemp("", "gemini-pc-mcp-"+label+"-*.log"); err == nil {
			tmpPath := f.Name()
			_, wErr := f.WriteString(s)
			cErr := f.Close()
			if wErr == nil && cErr == nil {
				spillPath = tmpPath
				trackSpillFile(tmpPath)
			} else {
				_ = os.Remove(tmpPath)
			}
		}
	}
	headLen := maxBytes * 2 / 3
	tailLen := maxBytes / 3
	head := policy.TruncateUTF8(s, headLen)
	tailStart := len(s) - tailLen
	if tailStart < len(head) {
		tailStart = len(head)
	}
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	tail := s[tailStart:]

	var msg string
	if spillPath != "" {
		msg = fmt.Sprintf("\n\n... [truncated %d bytes; full output saved to %s] ...\n\n", len(s)-maxBytes, spillPath)
	} else {
		msg = fmt.Sprintf("\n\n... [truncated %d bytes] ...\n\n", len(s)-maxBytes)
	}
	return head + msg + tail, true, spillPath
}

type processListInput struct {
	Filter string `json:"filter,omitempty" jsonschema:"Optional case-insensitive substring filter on process name"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Maximum number of processes to return (default 50, max 200)"`
}

type processListOutput struct {
	Total     int                    `json:"total"`
	Processes []platform.ProcessInfo `json:"processes"`
}

func registerProcessList(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "process_list",
		Title:       "List Running Processes",
		Description: "List running processes on the host computer sorted by memory usage, optionally filtered by name.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in processListInput) (processListOutput, error) {
		procs, err := deps.Platform.ListProcesses(ctx, in.Filter)
		if err != nil {
			return processListOutput{}, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > 200 {
			limit = 200
		}
		total := len(procs)
		if len(procs) > limit {
			procs = procs[:limit]
		}
		return processListOutput{Total: total, Processes: procs}, nil
	})
}

type processKillInput struct {
	PID   uint32 `json:"pid" jsonschema:"Process ID (PID) to terminate"`
	Force bool   `json:"force,omitempty" jsonschema:"Force terminate the process"`
}

type processKillOutput struct {
	KilledPID uint32 `json:"killed_pid"`
	Status    string `json:"status"`
}

func registerProcessKill(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "process_kill",
		Title:       "Kill Process",
		Description: "Terminate a running process by PID.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in processKillInput) (processKillOutput, error) {
		if in.PID == 0 {
			return processKillOutput{}, errors.New("pid must be > 0")
		}
		if in.PID == uint32(os.Getpid()) {
			return processKillOutput{}, errors.New("refusing to terminate the MCP server process itself")
		}
		if runtime.GOOS == "windows" && in.PID == 4 {
			return processKillOutput{}, errors.New("refusing to terminate Windows System process (PID 4)")
		}
		if runtime.GOOS != "windows" && in.PID == 1 {
			return processKillOutput{}, errors.New("refusing to terminate init process (PID 1)")
		}
		if err := deps.Platform.KillProcess(ctx, in.PID, in.Force); err != nil {
			return processKillOutput{}, err
		}
		return processKillOutput{KilledPID: in.PID, Status: "terminated"}, nil
	})
}
