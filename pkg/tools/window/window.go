package window

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

// Register adds window management, application launching tools, and the host://windows/open resource.
func Register(srv *mcp.Server, deps tools.Dependencies) {
	registerWindowList(srv, deps)
	registerWindowManage(srv, deps)
	registerAppLaunch(srv, deps)
	registerResources(srv, deps)
}

type windowListInput struct {
	Filter string `json:"filter,omitempty" jsonschema:"Optional case-insensitive substring filter on window title or process name"`
}

type windowListOutput struct {
	Count   int                   `json:"count"`
	Windows []platform.WindowInfo `json:"windows"`
}

func registerWindowList(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "window_list",
		Title:       "List Open Windows",
		Description: "List all visible top-level desktop windows with their handle, title, process name, PID, bounds, and active/minimized/maximized state.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Open Windows",
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in windowListInput) (windowListOutput, error) {
		wins, err := deps.Platform.ListWindows(ctx, in.Filter)
		if err != nil {
			return windowListOutput{}, err
		}
		return windowListOutput{Count: len(wins), Windows: wins}, nil
	})
}

type windowManageInput struct {
	Handle        uint64 `json:"handle,omitempty" jsonschema:"Window handle (from window_list)"`
	TitleContains string `json:"title_contains,omitempty" jsonschema:"Case-insensitive substring matching window title or process name (used if handle is omitted)"`
	Action        string `json:"action" jsonschema:"Action: focus, minimize, maximize, restore, close, or move_resize"`
	X             int    `json:"x,omitempty" jsonschema:"Target X position (for move_resize)"`
	Y             int    `json:"y,omitempty" jsonschema:"Target Y position (for move_resize)"`
	Width         int    `json:"width,omitempty" jsonschema:"Target width in pixels (for move_resize)"`
	Height        int    `json:"height,omitempty" jsonschema:"Target height in pixels (for move_resize)"`
}

type windowManageOutput struct {
	Action string               `json:"action"`
	Window *platform.WindowInfo `json:"window"`
}

func registerWindowManage(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "window_manage",
		Title:       "Manage Window",
		Description: "Focus, minimize, maximize, restore, move/resize, or close an open window by handle or title substring.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Manage Window",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in windowManageInput) (windowManageOutput, error) {
		win, err := deps.Platform.ManageWindow(ctx, platform.WindowManageRequest{
			Handle:        in.Handle,
			TitleContains: in.TitleContains,
			Action:        in.Action,
			X:             in.X,
			Y:             in.Y,
			Width:         in.Width,
			Height:        in.Height,
		})
		if err != nil {
			return windowManageOutput{}, err
		}
		return windowManageOutput{Action: in.Action, Window: win}, nil
	})
}

type appLaunchInput struct {
	Target     string `json:"target" jsonschema:"Application name, executable path, file path, folder path, or URL to open (e.g. notepad, calc, chrome, https://google.com)"`
	Args       string `json:"args,omitempty" jsonschema:"Optional command-line arguments"`
	WorkingDir string `json:"working_dir,omitempty" jsonschema:"Optional working directory"`
}

type appLaunchOutput struct {
	Target string `json:"target"`
	Status string `json:"status"`
}

func registerAppLaunch(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "app_launch",
		Title:       "Launch Application or URL",
		Description: "Launch an installed desktop application, executable, document, folder, or web URL on the host computer.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Launch Application or URL",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(true),
		},
	}, func(ctx context.Context, in appLaunchInput) (appLaunchOutput, error) {
		target := strings.TrimSpace(in.Target)
		if target == "" {
			return appLaunchOutput{}, errors.New("target is required")
		}
		cmdLine := strings.TrimSpace(target + " " + in.Args)
		if err := deps.Policy.CheckCommand(cmdLine); err != nil {
			return appLaunchOutput{}, err
		}
		if strings.TrimSpace(in.WorkingDir) != "" {
			if err := deps.Policy.CheckPath(in.WorkingDir, false); err != nil {
				return appLaunchOutput{}, err
			}
		}
		if looksLikeLocalPath(target) {
			if err := deps.Policy.CheckPath(target, false); err != nil {
				return appLaunchOutput{}, err
			}
		}
		if err := deps.Platform.LaunchApp(ctx, target, in.Args, in.WorkingDir); err != nil {
			return appLaunchOutput{}, err
		}
		return appLaunchOutput{Target: target, Status: "launched"}, nil
	})
}

func looksLikeLocalPath(target string) bool {
	lower := strings.ToLower(target)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:") {
		return false
	}
	if strings.ContainsAny(target, `/\`) || strings.HasPrefix(target, ".") {
		return true
	}
	// Windows drive-letter path (e.g. C:foo)
	return len(target) >= 2 && target[1] == ':' && ((target[0] >= 'a' && target[0] <= 'z') || (target[0] >= 'A' && target[0] <= 'Z'))
}

func registerResources(srv *mcp.Server, deps tools.Dependencies) {
	srv.AddResource(&mcp.Resource{
		URI:         "host://windows/open",
		Name:        "open-windows",
		Title:       "Open Desktop Windows",
		Description: "Live JSON list of visible top-level windows on the host desktop.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		if err := deps.Policy.CheckTool("resource:open_windows", true); err != nil {
			return nil, err
		}
		wins, err := deps.Platform.ListWindows(ctx, "")
		if err != nil {
			return nil, err
		}
		b, err := json.MarshalIndent(wins, "", "  ")
		if err != nil {
			return nil, err
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "application/json", Text: string(b)},
			},
		}, nil
	})
}
