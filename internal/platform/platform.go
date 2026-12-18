package platform

import (
	"context"
	"errors"
	"time"
)

// ErrUnsupported indicates a platform capability is not yet implemented on this OS.
var ErrUnsupported = errors.New("operation not supported on this platform")

// SystemInfo describes the host computer's hardware, OS, and runtime state.
type SystemInfo struct {
	Hostname      string     `json:"hostname"`
	Username      string     `json:"username"`
	OS            string     `json:"os"`
	Arch          string     `json:"arch"`
	NumCPU        int        `json:"num_cpu"`
	TotalMemoryMB uint64     `json:"total_memory_mb,omitempty"`
	AvailMemoryMB uint64     `json:"avail_memory_mb,omitempty"`
	UptimeSeconds uint64     `json:"uptime_seconds,omitempty"`
	LocalIPs      []string   `json:"local_ips,omitempty"`
	Disks         []DiskInfo `json:"disks,omitempty"`
	WorkingDir    string     `json:"working_dir,omitempty"`
	Timestamp     time.Time  `json:"timestamp"`
}

// DiskInfo describes storage capacity for a volume/mount.
type DiskInfo struct {
	Path    string  `json:"path"`
	TotalGB float64 `json:"total_gb"`
	FreeGB  float64 `json:"free_gb"`
}

// ProcessInfo describes a running OS process.
type ProcessInfo struct {
	PID     uint32 `json:"pid"`
	PPID    uint32 `json:"ppid,omitempty"`
	Name    string `json:"name"`
	MemMB   uint64 `json:"mem_mb,omitempty"`
	Threads uint32 `json:"threads,omitempty"`
}

// DisplayInfo describes a connected monitor/display.
type DisplayInfo struct {
	Index       int     `json:"index"`
	Name        string  `json:"name"`
	Primary     bool    `json:"primary"`
	X           int     `json:"x"`
	Y           int     `json:"y"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	ScaleFactor float64 `json:"scale_factor"`
}

// ScreenCaptureOptions configures a screenshot capture.
type ScreenCaptureOptions struct {
	DisplayIndex int    // -1 = full virtual desktop (default 0 = primary monitor)
	WindowHandle uint64 // non-zero captures a specific window
	RegionX      int
	RegionY      int
	RegionW      int
	RegionH      int
	MaxWidth     int // resize width cap (default 1280)
	Quality      int // JPEG quality 1-100 (default 75)
}

// ScreenCaptureResult contains the encoded JPEG image plus exact physical coordinate mapping metadata.
type ScreenCaptureResult struct {
	JPEG         []byte  `json:"-"`
	MIMEType     string  `json:"mime_type"`
	ImageWidth   int     `json:"image_width"`
	ImageHeight  int     `json:"image_height"`
	OriginX      int     `json:"origin_x"`
	OriginY      int     `json:"origin_y"`
	SourceWidth  int     `json:"source_width"`
	SourceHeight int     `json:"source_height"`
	ScaleX       float64 `json:"scale_x"`
	ScaleY       float64 `json:"scale_y"`
}

// MouseActionRequest describes a mouse operation in physical desktop coordinates.
type MouseActionRequest struct {
	Action string // move, click, double_click, right_click, middle_click, down, up, drag, scroll
	X      int
	Y      int
	EndX   int    // for drag
	EndY   int    // for drag
	Button string // left, right, middle (for down/up/drag)
	Delta  int    // wheel notches for scroll (positive = up, negative = down)
}

// KeyboardActionRequest describes a keyboard input operation.
type KeyboardActionRequest struct {
	Action string   // type_text, key_press, key_combo, key_down, key_up
	Text   string   // for type_text
	Key    string   // for key_press, key_down, key_up
	Keys   []string // for key_combo (e.g. ["ctrl", "c"])
}

// WindowInfo describes a visible top-level GUI window.
type WindowInfo struct {
	Handle    uint64 `json:"handle"`
	Title     string `json:"title"`
	Process   string `json:"process,omitempty"`
	PID       uint32 `json:"pid"`
	X         int    `json:"x"`
	Y         int    `json:"y"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Active    bool   `json:"active"`
	Minimized bool   `json:"minimized"`
	Maximized bool   `json:"maximized"`
}

// WindowManageRequest describes a window state or geometry mutation.
type WindowManageRequest struct {
	Handle        uint64
	TitleContains string
	Action        string // focus, minimize, maximize, restore, close, move_resize
	X             int
	Y             int
	Width         int
	Height        int
}

// UIElement represents an element from the OS accessibility tree.
type UIElement struct {
	Name         string `json:"name,omitempty"`
	ControlType  string `json:"control_type"`
	AutomationID string `json:"automation_id,omitempty"`
	X            int    `json:"x"`
	Y            int    `json:"y"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	CenterX      int    `json:"center_x"`
	CenterY      int    `json:"center_y"`
	Enabled      bool   `json:"enabled"`
}

// UIInspectOptions configures accessibility tree inspection.
type UIInspectOptions struct {
	WindowHandle    uint64
	MaxElements     int
	InteractiveOnly bool   // filter to clickable/editable controls natively in UIA
	Query           string // optional case-insensitive substring match on name or automation_id
}

// Platform defines the OS-abstracted capabilities implemented per operating system.
type Platform interface {
	InitDPI() error

	// System & Clipboard
	SystemInfo(ctx context.Context) (*SystemInfo, error)
	ClipboardGet(ctx context.Context) (string, error)
	ClipboardSet(ctx context.Context, text string) error

	// Processes
	ListProcesses(ctx context.Context, filter string) ([]ProcessInfo, error)
	KillProcess(ctx context.Context, pid uint32, force bool) error

	// Screen & Vision
	ListDisplays(ctx context.Context) ([]DisplayInfo, error)
	CaptureScreen(ctx context.Context, opts ScreenCaptureOptions) (*ScreenCaptureResult, error)

	// Input Automation
	SetSmoothMouse(enabled bool)
	MouseAction(ctx context.Context, req MouseActionRequest) error
	KeyboardAction(ctx context.Context, req KeyboardActionRequest) error

	// Windows, Apps & UI Automation
	ListWindows(ctx context.Context, filter string) ([]WindowInfo, error)
	ManageWindow(ctx context.Context, req WindowManageRequest) (*WindowInfo, error)
	LaunchApp(ctx context.Context, target, args, workingDir string) error
	InspectUI(ctx context.Context, opts UIInspectOptions) ([]UIElement, string, error)

	// Notifications, Media, Recycle Bin & Power
	Notify(ctx context.Context, title, message string) error
	MediaControl(ctx context.Context, action string, steps int) error
	RecyclePath(ctx context.Context, path string) error
	PowerAction(ctx context.Context, action string, brightness int) error

	// Close releases any background platform workers (e.g. warm UIA process).
	Close() error
}
