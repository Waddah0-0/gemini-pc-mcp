package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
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

// summarizeAuditArgs formats tool input arguments for audit logs with sensitive fields redacted.
func summarizeAuditArgs(raw []byte) string {
	if len(raw) == 0 || string(raw) == "{}" || string(raw) == "null" {
		return "{}"
	}
	var obj any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return string(raw)
	}
	redacted, changed := redactAuditValue(obj)
	if !changed {
		return string(raw)
	}
	b, err := json.Marshal(redacted)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

func redactAuditValue(v any) (any, bool) {
	switch val := v.(type) {
	case map[string]any:
		changed := false
		for k, fv := range val {
			low := strings.ToLower(k)
			switch low {
			case "text", "content", "old_text", "new_text", "password", "passphrase", "secret", "token":
				if s, ok := fv.(string); ok && s != "" {
					val[k] = fmt.Sprintf("[redacted %d bytes]", len(s))
					changed = true
				}
			case "env":
				if m, ok := fv.(map[string]any); ok && len(m) > 0 {
					keys := make([]string, 0, len(m))
					for ek := range m {
						keys = append(keys, ek)
					}
					sort.Strings(keys)
					val[k] = "[redacted keys: " + strings.Join(keys, ",") + "]"
					changed = true
				}
			default:
				nv, subChanged := redactAuditValue(fv)
				if subChanged {
					val[k] = nv
					changed = true
				}
			}
		}
		return val, changed
	case []any:
		changed := false
		for i, elem := range val {
			nv, subChanged := redactAuditValue(elem)
			if subChanged {
				val[i] = nv
				changed = true
			}
		}
		return val, changed
	default:
		return v, false
	}
}

// decodeInvoker adapts a typed handler to raw map arguments for Registry dispatch.
// It mirrors the MCP SDK's typed input path (including JSON Schema validation of required
// fields) so subcalls dispatched by batch reject invalid arguments the same way direct calls do.
func decodeInvoker[In any](name string, run func(context.Context, In, []byte) (*mcp.CallToolResult, error)) ToolInvoker {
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
		if len(args) == 0 {
			if resolved != nil {
				if err := resolved.Validate(map[string]any{}); err != nil {
					return nil, fmt.Errorf("validating arguments for %s: %w", name, err)
				}
			}
			var zero In
			return run(ctx, zero, []byte("{}"))
		}
		if resolved != nil {
			if err := resolved.Validate(args); err != nil {
				return nil, fmt.Errorf("validating arguments for %s: %w", name, err)
			}
		}
		b, err := json.Marshal(args)
		if err != nil {
			return nil, fmt.Errorf("encode arguments for %s: %w", name, err)
		}
		var input In
		if err := json.Unmarshal(b, &input); err != nil {
			return nil, fmt.Errorf("invalid arguments for %s: %w", name, err)
		}
		return run(ctx, input, b)
	}
}

func registerTool[In any](
	srv *mcp.Server,
	deps Dependencies,
	tool *mcp.Tool,
	handler func(ctx context.Context, input In) (*mcp.CallToolResult, error),
) {
	readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	if deps.Policy != nil && !deps.Policy.ToolAllowed(tool.Name, readOnly) {
		return
	}

	recordAudit := func(ev policy.AuditEvent) {
		if deps.Policy != nil {
			deps.Policy.RecordAudit(ev)
		}
	}

	invokeWithRaw := func(ctx context.Context, input In, rawArgs []byte) (*mcp.CallToolResult, error) {
		start := time.Now()
		clientID := clientIDFromContext(ctx)

		if rawArgs == nil {
			if b, err := json.Marshal(input); err == nil {
				rawArgs = b
			}
		}
		argsSummary := summarizeAuditArgs(rawArgs)

		if deps.Policy != nil {
			if err := deps.Policy.CheckTool(tool.Name, readOnly); err != nil {
				recordAudit(policy.AuditEvent{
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
		}

		callCtx, done, cancelErr := deps.Cancel.Begin(ctx)
		if cancelErr != nil {
			recordAudit(policy.AuditEvent{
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
		recordAudit(ev)
		return res, err
	}

	if tool.Name != "batch" && tool.Name != "batch_read" {
		deps.Registry.add(tool.Name, readOnly, decodeInvoker(tool.Name, invokeWithRaw))
	}

	mcp.AddTool(srv, stripDuplicateTitle(tool), func(ctx context.Context, req *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		ctx = attachSessionClient(ctx, req)
		res, err := invokeWithRaw(ctx, input, nil)
		return res, nil, err
	})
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
	registerTool(srv, deps, tool, func(ctx context.Context, input In) (*mcp.CallToolResult, error) {
		out, err := handler(ctx, input)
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
	registerTool(srv, deps, tool, handler)
}

// RegisterResource adds a read-only MCP resource wrapped with policy enforcement
// (checking both policyName and pairedTool), user cancellation, and audit logging.
// If either policyName or pairedTool is statically disabled, the resource is not advertised.
func RegisterResource(
	srv *mcp.Server,
	deps Dependencies,
	res *mcp.Resource,
	policyName string,
	pairedTool string,
	handler func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error),
) {
	if deps.Policy != nil {
		if !deps.Policy.ToolAllowed(policyName, true) {
			return
		}
		if pairedTool != "" && !deps.Policy.ToolAllowed(pairedTool, true) {
			return
		}
	}

	srv.AddResource(res, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		start := time.Now()
		clientID := clientIDFromContext(ctx)
		uri := res.URI
		if req != nil && req.Params != nil && req.Params.URI != "" {
			uri = req.Params.URI
		}

		recordAudit := func(err error) {
			if deps.Policy == nil {
				return
			}
			ev := policy.AuditEvent{
				ClientID:   clientID,
				Transport:  deps.Transport,
				Tool:       policyName,
				Args:       uri,
				DurationMs: time.Since(start).Milliseconds(),
				OK:         err == nil,
			}
			if err != nil {
				ev.Error = err.Error()
			}
			deps.Policy.RecordAudit(ev)
		}

		if deps.Policy != nil {
			if err := deps.Policy.CheckTool(policyName, true); err != nil {
				recordAudit(err)
				return nil, err
			}
		}

		callCtx, done, cancelErr := deps.Cancel.Begin(ctx)
		if cancelErr != nil {
			recordAudit(cancelErr)
			return nil, cancelErr
		}
		defer done()

		out, err := handler(callCtx, req)
		if err != nil && callCtx.Err() != nil && ctx.Err() == nil {
			err = ErrUserCancelled
		}
		recordAudit(err)
		return out, err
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
