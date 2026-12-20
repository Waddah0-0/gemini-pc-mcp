package shell

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

type interactiveSession struct {
	id        string
	shellName string
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	doneCh    chan struct{}

	mu      sync.Mutex
	buf     bytes.Buffer
	exited  bool
	exitErr error
}

func (s *interactiveSession) pump(r io.Reader) {
	tmp := make([]byte, 4096)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			s.mu.Lock()
			// Cap internal buffer at 512KB so a noisy process cannot OOM the daemon.
			if s.buf.Len() > 512*1024 {
				s.buf.Reset()
				s.buf.WriteString("...[older output dropped]...\n")
			}
			s.buf.Write(tmp[:n])
			s.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (s *interactiveSession) drain() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.buf.String()
	s.buf.Reset()
	return out, !s.exited
}

func (s *interactiveSession) hasOutput() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Len() > 0
}

func (s *interactiveSession) close() error {
	_ = s.stdin.Close()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	return nil
}

type sessionManager struct {
	mu       sync.Mutex
	sessions map[string]*interactiveSession
}

func newSessionManager() *sessionManager {
	return &sessionManager{sessions: make(map[string]*interactiveSession)}
}

func registerInteractiveSessions(srv *mcp.Server, deps tools.Dependencies) {
	mgr := newSessionManager()
	registerSessionStart(srv, deps, mgr)
	registerSessionSend(srv, deps, mgr)
	registerSessionClose(srv, deps, mgr)
}

type sessionStartInput struct {
	Shell string `json:"shell,omitempty" jsonschema:"Shell to spawn: powershell (default on Windows), pwsh, cmd, or sh"`
	Cwd   string `json:"cwd,omitempty" jsonschema:"Optional starting working directory"`
}

type sessionStartOutput struct {
	SessionID string `json:"session_id"`
	Shell     string `json:"shell"`
	Status    string `json:"status"`
}

func registerSessionStart(srv *mcp.Server, deps tools.Dependencies, mgr *sessionManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "shell_session_start",
		Title:       "Start Interactive Shell Session",
		Description: "Start a persistent interactive shell session that preserves working directory, environment variables, virtualenvs, and long-running background processes across multiple commands.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Start Interactive Shell Session",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(true),
		},
	}, func(_ context.Context, in sessionStartInput) (sessionStartOutput, error) {
		if in.Cwd != "" {
			if err := deps.Policy.CheckPath(in.Cwd, false); err != nil {
				return sessionStartOutput{}, err
			}
		}

		mgr.mu.Lock()
		if len(mgr.sessions) >= 10 {
			mgr.mu.Unlock()
			return sessionStartOutput{}, errors.New("maximum 10 concurrent interactive shell sessions reached; close an existing session first")
		}
		mgr.mu.Unlock()

		bin, args := resolveInteractiveShell(in.Shell)
		cmd := exec.Command(bin, args...)
		if in.Cwd != "" {
			cmd.Dir = in.Cwd
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return sessionStartOutput{}, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return sessionStartOutput{}, err
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			return sessionStartOutput{}, err
		}
		if err := cmd.Start(); err != nil {
			return sessionStartOutput{}, fmt.Errorf("start shell %q: %w", bin, err)
		}

		var idBytes [6]byte
		_, _ = rand.Read(idBytes[:])
		id := "sh_" + hex.EncodeToString(idBytes[:])

		sess := &interactiveSession{
			id:        id,
			shellName: bin,
			cmd:       cmd,
			stdin:     stdin,
			doneCh:    make(chan struct{}),
		}
		var pumps sync.WaitGroup
		pumps.Add(2)
		go func() {
			defer pumps.Done()
			sess.pump(stdout)
		}()
		go func() {
			defer pumps.Done()
			sess.pump(stderr)
		}()
		go func() {
			// Let both output readers reach EOF before cmd.Wait closes the pipes,
			// so final output is never lost and no send sees partial output.
			pumps.Wait()
			err := cmd.Wait()
			sess.mu.Lock()
			sess.exited = true
			sess.exitErr = err
			sess.mu.Unlock()
			close(sess.doneCh)
		}()

		mgr.mu.Lock()
		mgr.sessions[id] = sess
		mgr.mu.Unlock()

		return sessionStartOutput{SessionID: id, Shell: bin, Status: "started"}, nil
	})
}

type sessionSendInput struct {
	SessionID     string `json:"session_id" jsonschema:"Interactive session ID from shell_session_start"`
	Input         string `json:"input,omitempty" jsonschema:"Command or text to write to session stdin (leave empty to just read new output)"`
	AppendNewline *bool  `json:"append_newline,omitempty" jsonschema:"Append newline after input (default true)"`
	WaitMs        int    `json:"wait_ms,omitempty" jsonschema:"Milliseconds to wait for command output (default 1500, max 30000)"`
}

type sessionSendOutput struct {
	SessionID string `json:"session_id"`
	Output    string `json:"output"`
	Running   bool   `json:"running"`
	Truncated bool   `json:"truncated,omitempty"`
}

func registerSessionSend(srv *mcp.Server, deps tools.Dependencies, mgr *sessionManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "shell_session_send",
		Title:       "Send Input to Shell Session",
		Description: "Send a command or stdin text to an active interactive shell session and read buffered output.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Send Input to Shell Session",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(true),
		},
	}, func(ctx context.Context, in sessionSendInput) (sessionSendOutput, error) {
		if in.Input != "" {
			if err := deps.Policy.CheckCommand(in.Input); err != nil {
				return sessionSendOutput{}, err
			}
		}

		mgr.mu.Lock()
		sess, ok := mgr.sessions[in.SessionID]
		mgr.mu.Unlock()
		if !ok {
			return sessionSendOutput{}, fmt.Errorf("unknown session_id %q", in.SessionID)
		}

		if in.Input != "" {
			payload := in.Input
			appendNL := true
			if in.AppendNewline != nil {
				appendNL = *in.AppendNewline
			}
			if appendNL && !strings.HasSuffix(payload, "\n") {
				if runtime.GOOS == "windows" {
					payload += "\r\n"
				} else {
					payload += "\n"
				}
			}
			if _, err := io.WriteString(sess.stdin, payload); err != nil {
				return sessionSendOutput{}, fmt.Errorf("write to session stdin: %w", err)
			}
		}

		waitMs := in.WaitMs
		if waitMs <= 0 {
			waitMs = 1500
		}
		if waitMs > 30000 {
			waitMs = 30000
		}

		// A read-only poll returns already-buffered output immediately instead of waiting.
		if in.Input != "" || !sess.hasOutput() {
			// Wait the requested wait_ms, or return early if the session process exits
			// (in which case no more output can arrive).
			deadline := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
			defer deadline.Stop()
			select {
			case <-deadline.C:
			case <-sess.doneCh:
			case <-ctx.Done():
				return sessionSendOutput{}, ctx.Err()
			}
		}

		raw, running := sess.drain()
		maxBytes := deps.Policy.Config().MaxOutputBytes
		trimmed, truncated, _ := truncateOutput(raw, maxBytes, "session")
		return sessionSendOutput{
			SessionID: in.SessionID,
			Output:    trimmed,
			Running:   running,
			Truncated: truncated,
		}, nil
	})
}

type sessionCloseInput struct {
	SessionID string `json:"session_id" jsonschema:"Interactive session ID to close"`
}

type sessionCloseOutput struct {
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
}

func registerSessionClose(srv *mcp.Server, deps tools.Dependencies, mgr *sessionManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "shell_session_close",
		Title:       "Close Shell Session",
		Description: "Terminate and clean up an interactive shell session.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Close Shell Session",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(_ context.Context, in sessionCloseInput) (sessionCloseOutput, error) {
		mgr.mu.Lock()
		sess, ok := mgr.sessions[in.SessionID]
		if ok {
			delete(mgr.sessions, in.SessionID)
		}
		mgr.mu.Unlock()
		if !ok {
			return sessionCloseOutput{}, fmt.Errorf("unknown session_id %q", in.SessionID)
		}
		_ = sess.close()
		return sessionCloseOutput{SessionID: in.SessionID, Status: "closed"}, nil
	})
}

func resolveInteractiveShell(requested string) (string, []string) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if runtime.GOOS == "windows" {
		switch req {
		case "cmd", "cmd.exe":
			return "cmd.exe", []string{"/Q"}
		case "pwsh":
			if p := lookPwsh(); p != "" {
				return p, []string{"-NoLogo", "-NoProfile", "-Command", "-"}
			}
			return "powershell.exe", []string{"-NoLogo", "-NoProfile", "-Command", "-"}
		default:
			if p := lookPwsh(); p != "" && req == "" {
				return p, []string{"-NoLogo", "-NoProfile", "-Command", "-"}
			}
			return "powershell.exe", []string{"-NoLogo", "-NoProfile", "-Command", "-"}
		}
	}
	switch req {
	case "bash":
		return "bash", nil
	case "zsh":
		return "zsh", nil
	default:
		return "sh", nil
	}
}
