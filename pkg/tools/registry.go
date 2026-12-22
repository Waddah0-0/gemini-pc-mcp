package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
)

// Dependencies bundles shared runtime services injected into every tool pack.
type Dependencies struct {
	Policy     *policy.Engine
	Platform   platform.Platform
	Transport  string // "http" or "stdio"
	PublicURL  string // optional external HTTPS base URL (used for icon URLs)
	OnActivity func(toolName, label string)
	Cancel     *CancelController // optional user-interrupt controller (Esc key on Windows)
	Registry   *Registry         // populated by Register, used by the batch tool
}

// ToolInvoker executes a registered tool with decoded JSON-style arguments.
type ToolInvoker func(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error)

type registeredTool struct {
	invoker  ToolInvoker
	readOnly bool
}

// Registry maps tool names to their policy-wrapped invokers so meta-tools can dispatch calls.
type Registry struct {
	mu       sync.RWMutex
	invokers map[string]registeredTool
}

// NewRegistry creates an empty tool registry.
func NewRegistry() *Registry {
	return &Registry{invokers: make(map[string]registeredTool)}
}

func (r *Registry) add(name string, readOnly bool, inv ToolInvoker) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.invokers[name] = registeredTool{invoker: inv, readOnly: readOnly}
	r.mu.Unlock()
}

// invoke runs a registered tool by name. found is false when the tool is not registered
// (unknown name or hidden by the active policy profile). When readOnlyOnly is true,
// non-read-only tools are rejected before execution.
func (r *Registry) invoke(ctx context.Context, name string, args map[string]any, readOnlyOnly bool) (res *mcp.CallToolResult, found bool, err error) {
	if r == nil {
		return nil, false, nil
	}
	r.mu.RLock()
	entry, ok := r.invokers[name]
	r.mu.RUnlock()
	if !ok {
		return nil, false, nil
	}
	if readOnlyOnly && !entry.readOnly {
		return nil, true, fmt.Errorf("tool %q is not read-only; use batch for write or exec tools", name)
	}
	res, err = entry.invoker(ctx, args)
	return res, true, err
}

// IsGUITool reports whether a tool performs active screen/GUI computer use.
func IsGUITool(name string) bool {
	switch name {
	case "screen_capture", "mouse_action", "keyboard_action", "gui_batch",
		"ui_inspect", "ui_click", "window_manage", "app_launch":
		return true
	default:
		return false
	}
}

func activityLabel(ctx context.Context, tool *mcp.Tool) string {
	client := ClientLabelFromContext(ctx)
	var action string
	switch tool.Name {
	case "screen_capture":
		action = "Viewing screen"
	case "screen_info":
		action = "Checking displays"
	case "mouse_action":
		action = "Moving mouse"
	case "keyboard_action":
		action = "Typing / key input"
	case "gui_batch":
		action = "Running GUI sequence"
	case "batch":
		action = "Running tool batch"
	case "batch_read":
		action = "Reading data in batch"
	case "ui_inspect":
		action = "Inspecting UI"
	case "ui_click":
		action = "Clicking UI element"
	case "window_list":
		action = "Checking windows"
	case "window_manage":
		action = "Managing window"
	case "app_launch":
		action = "Opening app"
	case "shell_exec":
		action = "Running command"
	case "shell_session_start", "shell_session_send", "shell_session_close":
		action = "Interactive terminal"
	case "fs_read", "fs_write", "fs_edit", "fs_list", "fs_search", "fs_manage":
		action = "Working with files"
	case "clipboard_get", "clipboard_set":
		action = "Using clipboard"
	case "notify":
		action = "Sending notification"
	case "media_control":
		action = "Adjusting media"
	default:
		if tool.Title != "" {
			action = tool.Title
		} else {
			action = tool.Name
		}
	}
	return client + " · " + action
}

// BoolPtr returns a pointer to b (convenience for ToolAnnotations.DestructiveHint / OpenWorldHint).
func BoolPtr(b bool) *bool { return &b }

// stripDuplicateTitle removes the duplicated annotations.title (top-level Tool.Title wins per MCP spec)
// so tools/list carries every label once.
func stripDuplicateTitle(tool *mcp.Tool) *mcp.Tool {
	t := *tool
	if t.Annotations != nil {
		a := *t.Annotations
		a.Title = ""
		t.Annotations = &a
	}
	return &t
}

func clientIDFromContext(ctx context.Context) string {
	if ti := mcpauth.TokenInfoFromContext(ctx); ti != nil && ti.UserID != "" {
		return ti.UserID
	}
	return "local-stdio"
}

// decodeInvoker adapts a typed handler to raw map arguments for Registry dispatch.
// It mirrors the MCP SDK's typed input path (including JSON Schema validation of required
// fields) so subcalls dispatched by batch reject invalid arguments the same way direct calls do.
func decodeInvoker[In any](name string, run func(context.Context, In) (*mcp.CallToolResult, error)) ToolInvoker {
	rt := reflect.TypeFor[In]()
	for rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	var resolved *jsonschema.Resolved
	var schemaErr error
	if rt != reflect.TypeFor[any]() {
		var schema *jsonschema.Schema
		schema, schemaErr = jsonschema.ForType(rt, &jsonschema.ForOptions{})
		if schemaErr == nil && schema != nil {
			resolved, schemaErr = schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
		}
	}

	return func(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error) {
		if schemaErr != nil {
			return nil, fmt.Errorf("invalid schema for %s: %w", name, schemaErr)
		}
		if args == nil {
			args = map[string]any{}
		}
		b, err := json.Marshal(args)
		if err != nil {
			return nil, fmt.Errorf("encode arguments for %s: %w", name, err)
		}
		if resolved != nil {
			var normalized any
			if err := json.Unmarshal(b, &normalized); err != nil {
				return nil, fmt.Errorf("invalid arguments for %s: %w", name, err)
			}
			if err := resolved.Validate(normalized); err != nil {
				return nil, fmt.Errorf("validating arguments for %s: %w", name, err)
			}
		}
		var input In
		if len(args) > 0 {
			if err := json.Unmarshal(b, &input); err != nil {
				return nil, fmt.Errorf("invalid arguments for %s: %w", name, err)
			}
		}
		return run(ctx, input)
	}
}

// Register adds a typed MCP tool wrapped with policy enforcement and structured audit logging.
// It omits outputSchema from tools/list (Gemini never uses it) and still returns both text JSON
// content and structured content.
func Register[In, Out any](
	srv *mcp.Server,
	deps Dependencies,
	tool *mcp.Tool,
	handler func(ctx context.Context, input In) (Out, error),
) {
	readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	if deps.Policy != nil && !deps.Policy.ToolAllowed(tool.Name, readOnly) {
		return
	}

	invoke := func(ctx context.Context, input In) (*mcp.CallToolResult, error) {
		start := time.Now()
		clientID := clientIDFromContext(ctx)

		argsSummary := ""
		if b, err := json.Marshal(input); err == nil {
			argsSummary = string(b)
		}

		if err := deps.Policy.CheckTool(tool.Name, readOnly); err != nil {
			deps.Policy.RecordAudit(policy.AuditEvent{
				ClientID:   clientID,
				Transport:  deps.Transport,
				Tool:       tool.Name,
				Args:       argsSummary,
				DurationMs: time.Since(start).Milliseconds(),
				OK:         false,
				Error:      err.Error(),
			})
			return nil, err
		}

		callCtx, done, cancelErr := deps.Cancel.Begin(ctx)
		if cancelErr != nil {
			deps.Policy.RecordAudit(policy.AuditEvent{
				ClientID:   clientID,
				Transport:  deps.Transport,
				Tool:       tool.Name,
				Args:       argsSummary,
				DurationMs: time.Since(start).Milliseconds(),
				OK:         false,
				Error:      cancelErr.Error(),
			})
			return nil, cancelErr
		}
		defer done()

		if deps.OnActivity != nil {
			deps.OnActivity(tool.Name, activityLabel(ctx, tool))
		}

		out, err := handler(callCtx, input)
		if err != nil && callCtx.Err() != nil && ctx.Err() == nil {
			err = ErrUserCancelled
		}
		ev := policy.AuditEvent{
			ClientID:   clientID,
			Transport:  deps.Transport,
			Tool:       tool.Name,
			Args:       argsSummary,
			DurationMs: time.Since(start).Milliseconds(),
			OK:         err == nil,
		}
		if err != nil {
			ev.Error = err.Error()
		}
		deps.Policy.RecordAudit(ev)
		if err != nil {
			return nil, err
		}

		b, err := json.Marshal(out)
		if err != nil {
			return nil, fmt.Errorf("marshaling output: %w", err)
		}
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: string(b)}},
			StructuredContent: json.RawMessage(b),
		}, nil
	}

	deps.Registry.add(tool.Name, readOnly, decodeInvoker(tool.Name, invoke))

	mcp.AddTool(srv, stripDuplicateTitle(tool), func(ctx context.Context, req *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		ctx = attachSessionClient(ctx, req)
		res, err := invoke(ctx, input)
		return res, nil, err
	})
}

// RegisterRaw adds a typed MCP tool that returns a full *mcp.CallToolResult (e.g. ImageContent + TextContent),
// still wrapped with policy enforcement, kill-switch, rate limiting, and audit logging.
func RegisterRaw[In any](
	srv *mcp.Server,
	deps Dependencies,
	tool *mcp.Tool,
	handler func(ctx context.Context, input In) (*mcp.CallToolResult, error),
) {
	readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	if deps.Policy != nil && !deps.Policy.ToolAllowed(tool.Name, readOnly) {
		return
	}

	invoke := func(ctx context.Context, input In) (*mcp.CallToolResult, error) {
		start := time.Now()
		clientID := clientIDFromContext(ctx)

		argsSummary := ""
		if b, err := json.Marshal(input); err == nil {
			argsSummary = string(b)
		}

		if err := deps.Policy.CheckTool(tool.Name, readOnly); err != nil {
			deps.Policy.RecordAudit(policy.AuditEvent{
				ClientID:   clientID,
				Transport:  deps.Transport,
				Tool:       tool.Name,
				Args:       argsSummary,
				DurationMs: time.Since(start).Milliseconds(),
				OK:         false,
				Error:      err.Error(),
			})
			return nil, err
		}

		callCtx, done, cancelErr := deps.Cancel.Begin(ctx)
		if cancelErr != nil {
			deps.Policy.RecordAudit(policy.AuditEvent{
				ClientID:   clientID,
				Transport:  deps.Transport,
				Tool:       tool.Name,
				Args:       argsSummary,
				DurationMs: time.Since(start).Milliseconds(),
				OK:         false,
				Error:      cancelErr.Error(),
			})
			return nil, cancelErr
		}
		defer done()

		if deps.OnActivity != nil {
			deps.OnActivity(tool.Name, activityLabel(ctx, tool))
		}

		res, err := handler(callCtx, input)
		if err != nil && callCtx.Err() != nil && ctx.Err() == nil {
			err = ErrUserCancelled
		}
		ev := policy.AuditEvent{
			ClientID:   clientID,
			Transport:  deps.Transport,
			Tool:       tool.Name,
			Args:       argsSummary,
			DurationMs: time.Since(start).Milliseconds(),
			OK:         err == nil,
		}
		if err != nil {
			ev.Error = err.Error()
		}
		deps.Policy.RecordAudit(ev)
		return res, err
	}

	deps.Registry.add(tool.Name, readOnly, decodeInvoker(tool.Name, invoke))

	mcp.AddTool(srv, stripDuplicateTitle(tool), func(ctx context.Context, req *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		ctx = attachSessionClient(ctx, req)
		res, err := invoke(ctx, input)
		return res, nil, err
	})
}

func attachSessionClient(ctx context.Context, req *mcp.CallToolRequest) context.Context {
	if req == nil || req.Session == nil {
		return ctx
	}
	if init := req.Session.InitializeParams(); init != nil && init.ClientInfo != nil && init.ClientInfo.Name != "" {
		return WithSessionClientName(ctx, init.ClientInfo.Name)
	}
	return ctx
}
