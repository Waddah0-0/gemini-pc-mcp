package system

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

const defaultMaxClipboardBytes = 32768

// Register adds system information, clipboard, notification, media, power tools, and read-only MCP resources.
func Register(srv *mcp.Server, deps tools.Dependencies) {
	registerSystemInfo(srv, deps)
	registerClipboardGet(srv, deps)
	registerClipboardSet(srv, deps)
	registerNotify(srv, deps)
	registerMediaControl(srv, deps)
	registerSystemPower(srv, deps)
	registerResources(srv, deps)
}

func capClipboardText(deps tools.Dependencies, text string) string {
	maxBytes := defaultMaxClipboardBytes
	if deps.Policy != nil {
		if cfgMax := deps.Policy.Config().MaxOutputBytes; cfgMax > 0 {
			maxBytes = cfgMax
		}
	}
	if len(text) <= maxBytes {
		return text
	}
	return policy.TruncateUTF8(text, maxBytes) + fmt.Sprintf("\n... [truncated %d bytes]", len(text)-maxBytes)
}

type emptyInput struct{}

type systemInfoOutput struct {
	Info          *platform.SystemInfo `json:"system"`
	PolicyProfile string               `json:"policy_profile"`
}

func registerSystemInfo(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "system_info",
		Title:       "Get System Info",
		Description: "Return host machine details including OS, CPU, memory, fixed disks, uptime, local IP addresses, and active policy profile.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, _ emptyInput) (systemInfoOutput, error) {
		info, err := deps.Platform.SystemInfo(ctx)
		if err != nil {
			return systemInfoOutput{}, err
		}
		return systemInfoOutput{
			Info:          info,
			PolicyProfile: deps.Policy.Profile(),
		}, nil
	})
}

type clipboardGetOutput struct {
	Text string `json:"text"`
}

func registerClipboardGet(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "clipboard_get",
		Title:       "Read Clipboard",
		Description: "Read the current text contents of the host computer's clipboard.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, _ emptyInput) (clipboardGetOutput, error) {
		text, err := deps.Platform.ClipboardGet(ctx)
		if err != nil {
			return clipboardGetOutput{}, err
		}
		return clipboardGetOutput{Text: capClipboardText(deps, text)}, nil
	})
}

type clipboardSetInput struct {
	Text string `json:"text" jsonschema:"Text content to copy into the host clipboard"`
}

type clipboardSetOutput struct {
	Length int    `json:"length"`
	Status string `json:"status"`
}

func registerClipboardSet(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "clipboard_set",
		Title:       "Write Clipboard",
		Description: "Write text into the host computer's clipboard.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in clipboardSetInput) (clipboardSetOutput, error) {
		if err := deps.Platform.ClipboardSet(ctx, in.Text); err != nil {
			return clipboardSetOutput{}, err
		}
		return clipboardSetOutput{Length: len(in.Text), Status: "copied"}, nil
	})
}

type notifyInput struct {
	Title   string `json:"title,omitempty" jsonschema:"Notification title (default: PC Control)"`
	Message string `json:"message" jsonschema:"Notification body text to display on the host desktop"`
}

type notifyOutput struct {
	Status string `json:"status"`
}

func registerNotify(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "notify",
		Title:       "Send Desktop Notification",
		Description: "Display a native desktop notification on the host computer where supported.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(false),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in notifyInput) (notifyOutput, error) {
		if err := deps.Platform.Notify(ctx, in.Title, in.Message); err != nil {
			return notifyOutput{}, err
		}
		return notifyOutput{Status: "sent"}, nil
	})
}

type mediaControlInput struct {
	Action string `json:"action" jsonschema:"Action: play_pause, next, prev, stop, mute, volume_up, or volume_down"`
	Steps  int    `json:"steps,omitempty" jsonschema:"Number of volume steps for volume_up/volume_down (default 1, max 50)"`
}

type mediaControlOutput struct {
	Action string `json:"action"`
	Status string `json:"status"`
}

func registerMediaControl(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "media_control",
		Title:       "Control Volume & Media",
		Description: "Control host audio volume (mute, volume_up, volume_down) and media playback (play_pause, next, prev, stop).",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(false),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in mediaControlInput) (mediaControlOutput, error) {
		if err := deps.Platform.MediaControl(ctx, in.Action, in.Steps); err != nil {
			return mediaControlOutput{}, err
		}
		return mediaControlOutput{Action: in.Action, Status: "ok"}, nil
	})
}

type systemPowerInput struct {
	Action     string `json:"action" jsonschema:"Action: lock the session, sleep the computer, or set display brightness where supported"`
	Brightness int    `json:"brightness,omitempty" jsonschema:"Display brightness percentage 0-100 (required when action=brightness)"`
}

type systemPowerOutput struct {
	Action string `json:"action"`
	Status string `json:"status"`
}

func registerSystemPower(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "system_power",
		Title:       "Control PC Power & Brightness",
		Description: "Lock the desktop session, put the computer to sleep, or set display brightness where supported (0-100%).",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in systemPowerInput) (systemPowerOutput, error) {
		if err := deps.Platform.PowerAction(ctx, in.Action, in.Brightness); err != nil {
			return systemPowerOutput{}, err
		}
		return systemPowerOutput{Action: in.Action, Status: "ok"}, nil
	})
}

func registerResources(srv *mcp.Server, deps tools.Dependencies) {
	tools.RegisterResource(srv, deps, &mcp.Resource{
		URI:         "host://system/summary",
		Name:        "system-summary",
		Title:       "Host System Summary",
		Description: "Live JSON snapshot of host OS, memory, disks, and network.",
		MIMEType:    "application/json",
	}, "resource:system_summary", "system_info", func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		info, err := deps.Platform.SystemInfo(ctx)
		if err != nil {
			return nil, err
		}
		b, err := json.MarshalIndent(info, "", "  ")
		if err != nil {
			return nil, err
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "application/json", Text: string(b)},
			},
		}, nil
	})

	tools.RegisterResource(srv, deps, &mcp.Resource{
		URI:         "host://clipboard/text",
		Name:        "clipboard-text",
		Title:       "Host Clipboard Text",
		Description: "Current text stored in the host computer's clipboard.",
		MIMEType:    "text/plain",
	}, "resource:clipboard", "clipboard_get", func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		text, err := deps.Platform.ClipboardGet(ctx)
		if err != nil {
			return nil, err
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/plain", Text: capClipboardText(deps, text)},
			},
		}, nil
	})
}
