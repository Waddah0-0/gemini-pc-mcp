package tools

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
)

// ErrUserCancelled is returned when the local user presses Esc to abort an AI action.
var ErrUserCancelled = errors.New("action cancelled by user (Esc); stop and ask the user before continuing")

// CancelController tracks in-flight tool calls and lets a local user interrupt
// them immediately (e.g. via physical Esc key on Windows) with a brief cooldown
// that prevents runaway retry loops without permanently pausing the server.
type CancelController struct {
	mu            sync.Mutex
	nextID        uint64
	active        map[uint64]context.CancelFunc
	cooldownUntil time.Time
	cooldown      time.Duration
}

// NewCancelController creates a CancelController with the given post-cancel cooldown.
// If cooldown <= 0, defaults to 3.5 seconds.
func NewCancelController(cooldown time.Duration) *CancelController {
	if cooldown <= 0 {
		cooldown = 3500 * time.Millisecond
	}
	return &CancelController{
		active:   make(map[uint64]context.CancelFunc),
		cooldown: cooldown,
	}
}

// Begin registers a tool invocation and returns a cancellable child context.
// If the user just cancelled within the cooldown window, Begin immediately returns ErrUserCancelled.
func (c *CancelController) Begin(parent context.Context) (context.Context, func(), error) {
	if c == nil {
		return parent, func() {}, nil
	}
	c.mu.Lock()
	if time.Now().Before(c.cooldownUntil) {
		c.mu.Unlock()
		return nil, func() {}, ErrUserCancelled
	}
	ctx, cancel := context.WithCancel(parent)
	c.nextID++
	id := c.nextID
	c.active[id] = cancel
	c.mu.Unlock()

	done := func() {
		cancel()
		c.mu.Lock()
		delete(c.active, id)
		c.mu.Unlock()
	}
	return ctx, done, nil
}

// Trigger cancels every in-flight tool call and activates the brief cooldown.
// Returns the number of active tool calls that were cancelled.
func (c *CancelController) Trigger() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(c.active))
	for _, fn := range c.active {
		cancels = append(cancels, fn)
	}
	c.cooldownUntil = time.Now().Add(c.cooldown)
	c.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	return len(cancels)
}

// HasActive reports whether at least one tool call is currently executing.
func (c *CancelController) HasActive() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	n := len(c.active)
	c.mu.Unlock()
	return n > 0
}

type sessionClientNameKey struct{}
type readOnlyBatchKey struct{}

// WithReadOnlyBatch marks ctx as executing inside a batch_read meta-tool call.
func WithReadOnlyBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyBatchKey{}, true)
}

// IsReadOnlyBatch reports whether ctx is executing inside a batch_read meta-tool call.
func IsReadOnlyBatch(ctx context.Context) bool {
	v, _ := ctx.Value(readOnlyBatchKey{}).(bool)
	return v
}

// WithSessionClientName attaches an MCP session ClientInfo.Name to ctx (used by stdio/stateful sessions).
func WithSessionClientName(ctx context.Context, name string) context.Context {
	name = strings.TrimSpace(name)
	if name == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionClientNameKey{}, name)
}

// ClientLabelFromContext returns a short human-friendly display name for the active MCP client
// (e.g. "Gemini", "ChatGPT", "Claude", "Cursor", "Antigravity", or "AI" if unknown).
func ClientLabelFromContext(ctx context.Context) string {
	var clientName, userAgent string
	var redirectURIs []string

	if info := mcpauth.TokenInfoFromContext(ctx); info != nil && info.Extra != nil {
		if v, ok := info.Extra["client_name"].(string); ok {
			clientName = v
		}
		if v, ok := info.Extra["user_agent"].(string); ok {
			userAgent = v
		}
		if v, ok := info.Extra["redirect_uris"].([]string); ok {
			redirectURIs = v
		}
	}
	if clientName == "" || isGenericClientName(clientName) {
		if v, ok := ctx.Value(sessionClientNameKey{}).(string); ok && v != "" {
			clientName = v
		}
	}
	return NormalizeClientLabel(clientName, redirectURIs, userAgent)
}

func isGenericClientName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "static oauth client", "mcp client", "unknown":
		return true
	default:
		return false
	}
}

// NormalizeClientLabel maps raw OAuth/MCP client metadata into a clean, concise overlay label.
func NormalizeClientLabel(clientName string, redirectURIs []string, userAgent string) string {
	haystack := strings.ToLower(strings.TrimSpace(clientName) + " " + strings.Join(redirectURIs, " ") + " " + userAgent)
	switch {
	case strings.Contains(haystack, "antigravity"):
		return "Antigravity"
	case strings.Contains(haystack, "chatgpt"),
		strings.Contains(haystack, "openai"):
		return "ChatGPT"
	case strings.Contains(haystack, "claude"),
		strings.Contains(haystack, "anthropic"):
		return "Claude"
	case strings.Contains(haystack, "cursor"):
		return "Cursor"
	case strings.Contains(haystack, "windsurf"),
		strings.Contains(haystack, "codeium"):
		return "Windsurf"
	case strings.Contains(haystack, "vscode"),
		strings.Contains(haystack, "visual studio code"),
		strings.Contains(haystack, "copilot"):
		return "VS Code"
	case strings.Contains(haystack, "gemini"),
		strings.Contains(haystack, "googleusercontent.com"),
		strings.Contains(haystack, "google"):
		return "Gemini"
	}

	cleaned := strings.TrimSpace(clientName)
	if !isGenericClientName(cleaned) {
		if runes := []rune(cleaned); len(runes) > 16 {
			cleaned = strings.TrimSpace(string(runes[:16]))
		}
		return cleaned
	}
	return "AI"
}
