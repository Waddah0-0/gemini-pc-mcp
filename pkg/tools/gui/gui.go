package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

const (
	maxTempScreenshots = 20
	tempScreenshotTTL  = 30 * time.Minute
	maxOCROutputBytes  = 1 * 1024 * 1024
)

type captureState struct {
	mu   sync.RWMutex
	last *platform.ScreenCaptureResult
}

func (c *captureState) set(r *platform.ScreenCaptureResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := *r
	cp.JPEG = nil
	c.last = &cp
}

func (c *captureState) hasLast() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.last != nil
}

func (c *captureState) mapScreenshotCoord(x, y int) (int, int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.last == nil {
		return 0, 0, errors.New("no previous screen_capture available for coord_space=screenshot; call screen_capture first or use coord_space=physical")
	}
	px := c.last.OriginX + int(math.Round(float64(x)*c.last.ScaleX))
	py := c.last.OriginY + int(math.Round(float64(y)*c.last.ScaleY))
	return px, py, nil
}

type tempScreenshotEntry struct {
	path  string
	timer *time.Timer
}

var tempScreenshotTracker = struct {
	mu      sync.Mutex
	entries []tempScreenshotEntry
}{}

func trackTempScreenshot(path string) {
	var timer *time.Timer
	timer = time.AfterFunc(tempScreenshotTTL, func() {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("remove expired screenshot temporary file %q: %v", path, err)
		}
		tempScreenshotTracker.mu.Lock()
		for i, e := range tempScreenshotTracker.entries {
			if e.path == path {
				tempScreenshotTracker.entries = append(tempScreenshotTracker.entries[:i], tempScreenshotTracker.entries[i+1:]...)
				break
			}
		}
		tempScreenshotTracker.mu.Unlock()
	})

	tempScreenshotTracker.mu.Lock()
	tempScreenshotTracker.entries = append(tempScreenshotTracker.entries, tempScreenshotEntry{path: path, timer: timer})
	for len(tempScreenshotTracker.entries) > maxTempScreenshots {
		oldest := tempScreenshotTracker.entries[0]
		tempScreenshotTracker.entries = tempScreenshotTracker.entries[1:]
		oldest.timer.Stop()
		if err := os.Remove(oldest.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("evict oldest screenshot temporary file %q: %v", oldest.path, err)
		}
	}
	tempScreenshotTracker.mu.Unlock()
}

// Register adds all screen vision, mouse, keyboard, batch automation, and UI automation tools.
func Register(srv *mcp.Server, deps tools.Dependencies) {
	state := &captureState{}
	registerScreenInfo(srv, deps)
	registerScreenCapture(srv, deps, state)
	registerMouseAction(srv, deps, state)
	registerKeyboardAction(srv, deps)
	registerGUIBatch(srv, deps, state)
	registerUIInspect(srv, deps)
	registerUIClick(srv, deps)
}

type emptyInput struct{}

type screenInfoOutput struct {
	Displays []platform.DisplayInfo `json:"displays"`
}

func registerScreenInfo(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "screen_info",
		Title:       "Get Screen & Monitor Info",
		Description: "List connected monitors with their desktop-coordinate bounds, scale factor where available, and primary flag.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, _ emptyInput) (screenInfoOutput, error) {
		displays, err := deps.Platform.ListDisplays(ctx)
		if err != nil {
			return screenInfoOutput{}, err
		}
		return screenInfoOutput{Displays: displays}, nil
	})
}

type screenCaptureInput struct {
	DisplayIndex *int   `json:"display_index,omitempty" jsonschema:"Monitor index (0 = primary monitor default; -1 = full virtual desktop across all monitors)"`
	WindowHandle uint64 `json:"window_handle,omitempty" jsonschema:"Optional specific window handle (from window_list) to capture"`
	RegionX      int    `json:"region_x,omitempty" jsonschema:"Optional crop region X in physical pixels"`
	RegionY      int    `json:"region_y,omitempty" jsonschema:"Optional crop region Y in physical pixels"`
	RegionW      int    `json:"region_w,omitempty" jsonschema:"Optional crop region width in physical pixels"`
	RegionH      int    `json:"region_h,omitempty" jsonschema:"Optional crop region height in physical pixels"`
	MaxWidth     int    `json:"max_width,omitempty" jsonschema:"Max image width in pixels (default 1280, max 3840)"`
	Quality      int    `json:"quality,omitempty" jsonschema:"JPEG quality 1-95 (default 75)"`
	OCR          bool   `json:"ocr,omitempty" jsonschema:"Run local Tesseract OCR and include recognized text in the response"`
	SaveTemp     bool   `json:"save_temp,omitempty" jsonschema:"Save a temporary JPEG and include its path in the response (disabled by default)"`
}

func registerScreenCapture(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.RegisterRaw(srv, deps, &mcp.Tool{
		Name:        "screen_capture",
		Title:       "Capture Screen Screenshot",
		Description: "Capture a JPEG screenshot of a monitor, the full virtual desktop, a specific window, or a crop region. Returns the image and coordinate-mapping metadata. Set ocr=true to run local Tesseract OCR, or save_temp=true to also save a temporary JPEG and return its path. Both options are off by default.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in screenCaptureInput) (*mcp.CallToolResult, error) {
		if in.SaveTemp && tools.IsReadOnlyBatch(ctx) {
			return nil, errors.New("save_temp=true is not allowed inside batch_read; call screen_capture directly or via batch")
		}
		displayIdx := 0
		if in.DisplayIndex != nil {
			displayIdx = *in.DisplayIndex
		}
		res, err := deps.Platform.CaptureScreen(ctx, platform.ScreenCaptureOptions{
			DisplayIndex: displayIdx,
			WindowHandle: in.WindowHandle,
			RegionX:      in.RegionX,
			RegionY:      in.RegionY,
			RegionW:      in.RegionW,
			RegionH:      in.RegionH,
			MaxWidth:     in.MaxWidth,
			Quality:      in.Quality,
		})
		if err != nil {
			return nil, err
		}
		var imagePath string
		if in.SaveTemp {
			imagePath, err = saveScreenCaptureTempFile(deps, res.JPEG)
			if err != nil {
				return nil, err
			}
		}
		var ocrText string
		var ocrErr error
		if in.OCR {
			ocrText, ocrErr = recognizeScreenText(ctx, res.JPEG)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		state.set(res)

		content, err := screenCaptureContent(res, imagePath, ocrText, ocrErr)
		if err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{Content: content}, nil
	})
}

func screenCaptureContent(res *platform.ScreenCaptureResult, imagePath, ocrText string, ocrErr error) ([]mcp.Content, error) {
	metadata := struct {
		*platform.ScreenCaptureResult
		ScreenshotPath string `json:"screenshot_path,omitempty"`
		OCRText        string `json:"ocr_text,omitempty"`
		OCRError       string `json:"ocr_error,omitempty"`
	}{
		ScreenCaptureResult: res,
		ScreenshotPath:      imagePath,
		OCRText:             strings.TrimSpace(ocrText),
	}
	if ocrErr != nil {
		metadata.OCRError = ocrErr.Error()
	}
	encodedMetadata, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encode screen capture metadata: %w", err)
	}
	return []mcp.Content{
		&mcp.ImageContent{
			Data:     res.JPEG,
			MIMEType: res.MIMEType,
		},
		&mcp.TextContent{Text: string(encodedMetadata)},
	}, nil
}

func saveScreenCaptureTempFile(deps tools.Dependencies, jpeg []byte) (string, error) {
	if len(jpeg) == 0 {
		return "", errors.New("screen capture returned empty JPEG data")
	}
	if err := deps.Policy.CheckPath(os.TempDir(), true); err != nil {
		return "", fmt.Errorf("save screenshot temporary file: %w", err)
	}
	file, err := os.CreateTemp("", "gemini-pc-screen-*.jpg")
	if err != nil {
		return "", fmt.Errorf("create screenshot temporary file: %w", err)
	}
	path := file.Name()
	if _, err := file.Write(jpeg); err != nil {
		closeErr := file.Close()
		removeErr := os.Remove(path)
		return "", errors.Join(fmt.Errorf("write screenshot temporary file: %w", err), closeErr, removeErr)
	}
	if err := file.Close(); err != nil {
		removeErr := os.Remove(path)
		return "", errors.Join(fmt.Errorf("close screenshot temporary file: %w", err), removeErr)
	}
	trackTempScreenshot(path)
	return path, nil
}

type limitedBytesBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBytesBuffer) Write(p []byte) (int, error) {
	orig := len(p)
	if l.limit > 0 {
		rem := l.limit - l.buf.Len()
		if rem <= 0 {
			return orig, nil
		}
		if len(p) > rem {
			p = p[:rem]
		}
	}
	_, _ = l.buf.Write(p)
	return orig, nil
}

func recognizeScreenText(ctx context.Context, jpeg []byte) (string, error) {
	bin, err := exec.LookPath("tesseract")
	if err != nil {
		return "", fmt.Errorf("Tesseract OCR unavailable; install Tesseract and English language data: %w", err)
	}
	ocrCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ocrCtx, bin, "stdin", "stdout", "-l", "eng", "--psm", "11")
	hideWindow(cmd)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = bytes.NewReader(jpeg)
	stdout := &limitedBytesBuffer{limit: maxOCROutputBytes}
	stderr := &limitedBytesBuffer{limit: 64 * 1024}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ocrCtx.Err(); ctxErr != nil {
			return "", fmt.Errorf("Tesseract OCR interrupted: %w", ctxErr)
		}
		detail := strings.TrimSpace(stderr.buf.String())
		if detail != "" {
			return "", fmt.Errorf("Tesseract OCR failed: %s", detail)
		}
		return "", fmt.Errorf("run Tesseract OCR: %w", err)
	}
	return strings.TrimSpace(stdout.buf.String()), nil
}

func parseCoordSpace(raw string) (useScreenshot bool, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "desktop", "physical":
		return false, nil
	case "screenshot":
		return true, nil
	default:
		return false, fmt.Errorf("unsupported coord_space %q (use desktop, physical, or screenshot)", raw)
	}
}

type mouseActionInput struct {
	Action     string `json:"action" jsonschema:"Mouse action: move, click, double_click, right_click, middle_click, down, up, drag, or scroll"`
	X          int    `json:"x,omitempty" jsonschema:"Target X coordinate"`
	Y          int    `json:"y,omitempty" jsonschema:"Target Y coordinate"`
	EndX       int    `json:"end_x,omitempty" jsonschema:"End X coordinate (for drag)"`
	EndY       int    `json:"end_y,omitempty" jsonschema:"End Y coordinate (for drag)"`
	Button     string `json:"button,omitempty" jsonschema:"Mouse button for down/up/drag: left (default), right, or middle"`
	Delta      int    `json:"delta,omitempty" jsonschema:"Wheel scroll notches (positive = scroll up, negative = scroll down, default -3)"`
	CoordSpace string `json:"coord_space,omitempty" jsonschema:"Coordinate space: desktop (default) or screenshot (auto-mapped from last screen_capture)"`
}

type mouseActionOutput struct {
	Action    string `json:"action"`
	PhysicalX int    `json:"physical_x"`
	PhysicalY int    `json:"physical_y"`
	Status    string `json:"status"`
}

func registerMouseAction(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "mouse_action",
		Title:       "Perform Mouse Action",
		Description: "Move the mouse, click, double-click, right-click, drag, or scroll on the host desktop. Use coord_space=physical for ui_inspect coordinates or coord_space=screenshot for coordinates read from the last screen_capture.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in mouseActionInput) (mouseActionOutput, error) {
		useScreenshot, err := parseCoordSpace(in.CoordSpace)
		if err != nil {
			return mouseActionOutput{}, err
		}
		px, py := in.X, in.Y
		endX, endY := in.EndX, in.EndY
		if useScreenshot {
			px, py, err = state.mapScreenshotCoord(in.X, in.Y)
			if err != nil {
				return mouseActionOutput{}, err
			}
			if strings.EqualFold(in.Action, "drag") {
				endX, endY, err = state.mapScreenshotCoord(in.EndX, in.EndY)
				if err != nil {
					return mouseActionOutput{}, err
				}
			}
		}

		err = deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
			Action: in.Action,
			X:      px,
			Y:      py,
			EndX:   endX,
			EndY:   endY,
			Button: in.Button,
			Delta:  in.Delta,
		})
		if err != nil {
			return mouseActionOutput{}, err
		}
		return mouseActionOutput{
			Action:    in.Action,
			PhysicalX: px,
			PhysicalY: py,
			Status:    "ok",
		}, nil
	})
}

type keyboardActionInput struct {
	Action string   `json:"action" jsonschema:"Keyboard action: type_text, key_press, key_combo, key_down, or key_up"`
	Text   string   `json:"text,omitempty" jsonschema:"Unicode text to type (for type_text)"`
	Key    string   `json:"key,omitempty" jsonschema:"Single key name (for key_press/key_down/key_up, e.g. enter, tab, esc, f5, a)"`
	Keys   []string `json:"keys,omitempty" jsonschema:"Simultaneous key combo (for key_combo, e.g. [\"ctrl\", \"c\"] or [\"win\", \"r\"])"`
}

type keyboardActionOutput struct {
	Action string `json:"action"`
	Status string `json:"status"`
}

func registerKeyboardAction(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "keyboard_action",
		Title:       "Perform Keyboard Action",
		Description: "Type Unicode text (supports English, Arabic, symbols, emoji) or send key presses and keyboard shortcuts (e.g. Ctrl+C, Alt+Tab, Win+R).",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in keyboardActionInput) (keyboardActionOutput, error) {
		err := deps.Platform.KeyboardAction(ctx, platform.KeyboardActionRequest{
			Action: in.Action,
			Text:   in.Text,
			Key:    in.Key,
			Keys:   in.Keys,
		})
		if err != nil {
			return keyboardActionOutput{}, err
		}
		return keyboardActionOutput{Action: in.Action, Status: "ok"}, nil
	})
}

type batchStep struct {
	Type         string   `json:"type" jsonschema:"Step type: move, click, double_click, right_click, drag, scroll, ui_click, ui_wait, type_text, key_press, key_combo, or sleep"`
	X            int      `json:"x,omitempty" jsonschema:"X coordinate (for mouse steps)"`
	Y            int      `json:"y,omitempty" jsonschema:"Y coordinate (for mouse steps)"`
	EndX         int      `json:"end_x,omitempty" jsonschema:"End X coordinate (for drag)"`
	EndY         int      `json:"end_y,omitempty" jsonschema:"End Y coordinate (for drag)"`
	Delta        int      `json:"delta,omitempty" jsonschema:"Scroll wheel delta (for scroll)"`
	CoordSpace   string   `json:"coord_space,omitempty" jsonschema:"desktop coordinates (default) or screenshot coordinates"`
	Name         string   `json:"name,omitempty" jsonschema:"Element name or automation_id to find (for ui_click and ui_wait)"`
	ControlType  string   `json:"control_type,omitempty" jsonschema:"Optional control type filter for ui_click/ui_wait (e.g. Button, Edit, MenuItem, TabItem)"`
	WindowHandle uint64   `json:"window_handle,omitempty" jsonschema:"Optional target window handle for ui_click/ui_wait"`
	Text         string   `json:"text,omitempty" jsonschema:"Text to type (for type_text)"`
	Key          string   `json:"key,omitempty" jsonschema:"Key name (for key_press)"`
	Keys         []string `json:"keys,omitempty" jsonschema:"Key combination (for key_combo)"`
	Ms           int      `json:"ms,omitempty" jsonschema:"Milliseconds to wait (for sleep max 10000; for ui_wait timeout default 5000 max 15000)"`
}

type guiBatchInput struct {
	Actions      []batchStep `json:"actions" jsonschema:"Ordered list of GUI actions to execute in one roundtrip (max 50 steps)"`
	StepDelayMs  int         `json:"step_delay_ms,omitempty" jsonschema:"Optional pause in milliseconds between steps (default 80, max 2000)"`
	CaptureAfter bool        `json:"capture_after,omitempty" jsonschema:"If true, capture and return a screenshot after the batch finishes (defaults to the active window's monitor)"`
	WindowHandle uint64      `json:"window_handle,omitempty" jsonschema:"Optional window handle to capture when capture_after=true"`
	DisplayIndex *int        `json:"display_index,omitempty" jsonschema:"Optional monitor index when capture_after=true (0=primary, -1=all monitors; omit to capture the active window's monitor)"`
	MaxWidth     int         `json:"max_width,omitempty" jsonschema:"Optional screenshot width cap when capture_after=true (default 1280)"`
	OCR          bool        `json:"ocr,omitempty" jsonschema:"Run local Tesseract OCR on the capture_after screenshot"`
	SaveTemp     bool        `json:"save_temp,omitempty" jsonschema:"Save the capture_after JPEG to a temporary file and return its path (disabled by default)"`
}

func validateGUIBatchSteps(actions []batchStep, state *captureState) error {
	for idx, step := range actions {
		kind := strings.ToLower(strings.TrimSpace(step.Type))
		switch kind {
		case "sleep", "wait":
		case "move", "click", "double_click", "right_click", "middle_click", "drag", "scroll":
			useScreenshot, err := parseCoordSpace(step.CoordSpace)
			if err != nil {
				return fmt.Errorf("step %d: %w", idx+1, err)
			}
			if useScreenshot && !state.hasLast() {
				return fmt.Errorf("step %d: no previous screen_capture available for coord_space=screenshot; call screen_capture first or use coord_space=physical", idx+1)
			}
		case "ui_click", "ui_wait":
			if strings.TrimSpace(step.Name) == "" {
				return fmt.Errorf("step %d (%s): element name is required", idx+1, kind)
			}
		case "type_text", "key_press", "key_combo", "key_down", "key_up":
		default:
			return fmt.Errorf("step %d: unsupported action type %q", idx+1, step.Type)
		}
	}
	return nil
}

func waitForUIElement(ctx context.Context, plat platform.Platform, step batchStep, timeoutMs int) error {
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := findUIElement(waitCtx, plat, step.WindowHandle, step.Name, step.ControlType); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if waitCtx.Err() != nil {
			return fmt.Errorf("timed out after %dms waiting for element", timeoutMs)
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-timer.C:
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("timed out after %dms waiting for element", timeoutMs)
		}
	}
}

func registerGUIBatch(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.RegisterRaw(srv, deps, &mcp.Tool{
		Name:        "gui_batch",
		Title:       "Execute Multi-Step GUI Batch",
		Description: "Execute a sequence of mouse clicks, ui_click (live semantic lookup by element name), typing, key combos, and short sleeps in one fast tool call. With capture_after=true, returns the batch summary, screenshot, and coordinate metadata. Set ocr=true or save_temp=true to enable those optional behaviors. Only batch fixed-coordinate clicks when layout won't shift; use ui_click or capture_after=true whenever an action opens a new dialog, menu, or page.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in guiBatchInput) (*mcp.CallToolResult, error) {
		if len(in.Actions) == 0 {
			return nil, errors.New("actions list must not be empty")
		}
		if len(in.Actions) > 50 {
			return nil, errors.New("actions list exceeds maximum of 50 steps")
		}
		// Pre-validate every step before mutating desktop state so a malformed trailing step
		// never leaves earlier clicks or keystrokes partially applied.
		if err := validateGUIBatchSteps(in.Actions, state); err != nil {
			return nil, err
		}

		stepDelay := in.StepDelayMs
		if stepDelay <= 0 {
			stepDelay = 80
		}
		if stepDelay > 2000 {
			stepDelay = 2000
		}

		clientLabel := tools.ClientLabelFromContext(ctx)

		for idx, step := range in.Actions {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if deps.Policy != nil && deps.Policy.Paused() {
				return nil, policy.ErrPaused
			}

			kind := strings.ToLower(strings.TrimSpace(step.Type))
			switch kind {
			case "sleep", "wait":
				ms := step.Ms
				if ms <= 0 {
					ms = 250
				}
				if ms > 10000 {
					ms = 10000
				}
				timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			case "move", "click", "double_click", "right_click", "middle_click", "drag", "scroll":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (%s)", clientLabel, idx+1, len(in.Actions), kind))
				}
				useScreenshot, _ := parseCoordSpace(step.CoordSpace)
				px, py := step.X, step.Y
				endX, endY := step.EndX, step.EndY
				if useScreenshot {
					var err error
					px, py, err = state.mapScreenshotCoord(step.X, step.Y)
					if err != nil {
						return nil, fmt.Errorf("step %d: %w", idx+1, err)
					}
					if kind == "drag" {
						endX, endY, err = state.mapScreenshotCoord(step.EndX, step.EndY)
						if err != nil {
							return nil, fmt.Errorf("step %d: %w", idx+1, err)
						}
					}
				}
				if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
					Action: kind,
					X:      px,
					Y:      py,
					EndX:   endX,
					EndY:   endY,
					Delta:  step.Delta,
				}); err != nil {
					return nil, fmt.Errorf("step %d (%s): %w", idx+1, kind, err)
				}
			case "ui_click":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (click %s)", clientLabel, idx+1, len(in.Actions), step.Name))
				}
				el, err := findUIElement(ctx, deps.Platform, step.WindowHandle, step.Name, step.ControlType)
				if err != nil {
					return nil, fmt.Errorf("step %d (ui_click %q): %w", idx+1, step.Name, err)
				}
				if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
					Action: "click",
					X:      el.CenterX,
					Y:      el.CenterY,
				}); err != nil {
					return nil, fmt.Errorf("step %d (ui_click %q): %w", idx+1, step.Name, err)
				}
			case "ui_wait":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (waiting %s)", clientLabel, idx+1, len(in.Actions), step.Name))
				}
				timeoutMs := step.Ms
				if timeoutMs <= 0 {
					timeoutMs = 5000
				}
				if timeoutMs > 15000 {
					timeoutMs = 15000
				}
				if err := waitForUIElement(ctx, deps.Platform, step, timeoutMs); err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					return nil, fmt.Errorf("step %d (ui_wait %q): %w", idx+1, step.Name, err)
				}
			case "type_text", "key_press", "key_combo", "key_down", "key_up":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (%s)", clientLabel, idx+1, len(in.Actions), kind))
				}
				if err := deps.Platform.KeyboardAction(ctx, platform.KeyboardActionRequest{
					Action: kind,
					Text:   step.Text,
					Key:    step.Key,
					Keys:   step.Keys,
				}); err != nil {
					return nil, fmt.Errorf("step %d (%s): %w", idx+1, kind, err)
				}
			default:
				return nil, fmt.Errorf("step %d: unsupported action type %q", idx+1, step.Type)
			}

			if idx < len(in.Actions)-1 && kind != "sleep" && kind != "wait" {
				timer := time.NewTimer(time.Duration(stepDelay) * time.Millisecond)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			}
		}

		summary := map[string]any{
			"steps_executed": len(in.Actions),
			"status":         "ok",
		}
		var content []mcp.Content

		if in.CaptureAfter {
			timer := time.NewTimer(70 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
			displayIdx := -2 // Active foreground window's monitor by default.
			if in.DisplayIndex != nil {
				displayIdx = *in.DisplayIndex
			}
			res, err := deps.Platform.CaptureScreen(ctx, platform.ScreenCaptureOptions{
				DisplayIndex: displayIdx,
				WindowHandle: in.WindowHandle,
				MaxWidth:     in.MaxWidth,
				Quality:      75,
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				summary["capture_error"] = err.Error()
			} else {
				summary["capture"] = res
				if in.SaveTemp {
					imagePath, saveErr := saveScreenCaptureTempFile(deps, res.JPEG)
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if saveErr != nil {
						summary["save_temp_error"] = saveErr.Error()
					} else {
						summary["screenshot_path"] = imagePath
					}
				}
				if in.OCR {
					ocrText, ocrErr := recognizeScreenText(ctx, res.JPEG)
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if ocrErr != nil {
						summary["ocr_error"] = ocrErr.Error()
					} else {
						summary["ocr_text"] = ocrText
					}
				}
				state.set(res)
				content = append(content, &mcp.ImageContent{Data: res.JPEG, MIMEType: res.MIMEType})
			}
		}
		b, err := json.Marshal(summary)
		if err != nil {
			return nil, fmt.Errorf("encode GUI batch summary: %w", err)
		}
		content = append([]mcp.Content{&mcp.TextContent{Text: string(b)}}, content...)
		return &mcp.CallToolResult{Content: content}, nil
	})
}

type uiInspectInput struct {
	WindowHandle    uint64 `json:"window_handle,omitempty" jsonschema:"Optional window handle to inspect (default: currently active foreground window)"`
	InteractiveOnly *bool  `json:"interactive_only,omitempty" jsonschema:"Filter to interactive clickable/editable controls exposed by the platform accessibility service (default true)"`
	Query           string `json:"query,omitempty" jsonschema:"Optional case-insensitive substring filter on element name or automation_id"`
	MaxElements     int    `json:"max_elements,omitempty" jsonschema:"Maximum elements to return (default 150, max 400)"`
}

type uiInspectOutput struct {
	WindowTitle string               `json:"window_title"`
	Count       int                  `json:"count"`
	Elements    []platform.UIElement `json:"elements"`
}

func registerUIInspect(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "ui_inspect",
		Title:       "Inspect UI Accessibility Tree",
		Description: "Inspect the active or target window's accessibility tree using Windows UI Automation or Linux/X11 AT-SPI, when available. Returns controls with names, roles, enabled state, and screen coordinates; use query to filter labels.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in uiInspectInput) (uiInspectOutput, error) {
		interOnly := true
		if in.InteractiveOnly != nil {
			interOnly = *in.InteractiveOnly
		}
		elems, title, err := deps.Platform.InspectUI(ctx, platform.UIInspectOptions{
			WindowHandle:    in.WindowHandle,
			MaxElements:     in.MaxElements,
			InteractiveOnly: interOnly,
			Query:           in.Query,
		})
		if err != nil {
			return uiInspectOutput{}, err
		}
		return uiInspectOutput{
			WindowTitle: title,
			Count:       len(elems),
			Elements:    elems,
		}, nil
	})
}

type uiClickInput struct {
	Name         string `json:"name" jsonschema:"Visible label, name, or automation_id of the UI element to click (case-insensitive)"`
	ControlType  string `json:"control_type,omitempty" jsonschema:"Optional control type filter (e.g. Button, Edit, MenuItem, TabItem, Hyperlink)"`
	Action       string `json:"action,omitempty" jsonschema:"Click type: click (default), double_click, or right_click"`
	WindowHandle uint64 `json:"window_handle,omitempty" jsonschema:"Optional target window handle (default: active foreground window)"`
}

type uiClickOutput struct {
	Element platform.UIElement `json:"element"`
	Action  string             `json:"action"`
	Status  string             `json:"status"`
}

func registerUIClick(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "ui_click",
		Title:       "Click UI Element by Name",
		Description: "Find a UI element by name in Windows UI Automation or Linux/X11 AT-SPI, move the mouse to its center, and click it. Use screen_capture and mouse_action where accessibility support is unavailable.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in uiClickInput) (uiClickOutput, error) {
		if strings.TrimSpace(in.Name) == "" {
			return uiClickOutput{}, errors.New("name is required")
		}
		el, err := findUIElement(ctx, deps.Platform, in.WindowHandle, in.Name, in.ControlType)
		if err != nil {
			return uiClickOutput{}, err
		}
		act := strings.ToLower(strings.TrimSpace(in.Action))
		if act == "" {
			act = "click"
		}
		switch act {
		case "click", "double_click", "right_click":
		default:
			return uiClickOutput{}, fmt.Errorf("unsupported ui_click action %q (use click, double_click, or right_click)", in.Action)
		}
		if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
			Action: act,
			X:      el.CenterX,
			Y:      el.CenterY,
		}); err != nil {
			return uiClickOutput{}, err
		}
		return uiClickOutput{Element: el, Action: act, Status: "ok"}, nil
	})
}

func findUIElement(ctx context.Context, plat platform.Platform, hwnd uint64, name, controlType string) (platform.UIElement, error) {
	target := strings.ToLower(strings.TrimSpace(name))
	if target == "" {
		return platform.UIElement{}, errors.New("element name is required")
	}
	ctype := strings.ToLower(strings.TrimSpace(controlType))

	// First search interactive controls (fast and high signal), then fall back to all controls.
	for _, interOnly := range []bool{true, false} {
		elems, _, err := plat.InspectUI(ctx, platform.UIInspectOptions{
			WindowHandle:    hwnd,
			MaxElements:     80,
			InteractiveOnly: interOnly,
			Query:           name,
		})
		if err != nil {
			return platform.UIElement{}, err
		}
		bestScore := -1
		var best platform.UIElement
		for _, el := range elems {
			if ctype != "" && !strings.EqualFold(el.ControlType, ctype) {
				continue
			}
			score := 0
			nLow := strings.ToLower(strings.TrimSpace(el.Name))
			aLow := strings.ToLower(strings.TrimSpace(el.AutomationID))
			if nLow == target || aLow == target {
				score += 100
			} else if strings.HasPrefix(nLow, target) || strings.HasPrefix(aLow, target) {
				score += 50
			} else {
				score += 10
			}
			if el.Enabled {
				score += 20
			}
			if score > bestScore {
				bestScore = score
				best = el
			}
		}
		if bestScore >= 0 {
			return best, nil
		}
	}
	return platform.UIElement{}, fmt.Errorf("no UI element found matching %q", name)
}
