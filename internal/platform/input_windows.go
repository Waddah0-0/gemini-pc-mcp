//go:build windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

var (
	procSendInput    = user32.NewProc("SendInput")
	procGetCursorPos = user32.NewProc("GetCursorPos")
)

type cursorPoint struct {
	X int32
	Y int32
}

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseEventFMove        = 0x0001
	mouseEventFLeftDown    = 0x0002
	mouseEventFLeftUp      = 0x0004
	mouseEventFRightDown   = 0x0008
	mouseEventFRightUp     = 0x0010
	mouseEventFMiddleDown  = 0x0020
	mouseEventFMiddleUp    = 0x0040
	mouseEventFWheel       = 0x0800
	mouseEventFVirtualDesk = 0x4000
	mouseEventFAbsolute    = 0x8000

	wheelDelta = 120

	keyEventFExtendedKey = 0x0001
	keyEventFKeyUp       = 0x0002
	keyEventFUnicode     = 0x0004
)

// Exact 64-bit Win32 INPUT struct layouts (40 bytes each on amd64/arm64).
type mouseInput struct {
	DX        int32
	DY        int32
	MouseData uint32
	Flags     uint32
	Time      uint32
	_         uint32
	ExtraInfo uintptr
}

type winMouseInput struct {
	Type uint32
	_    uint32
	MI   mouseInput
}

type keybdInput struct {
	VK        uint16
	Scan      uint16
	Flags     uint32
	Time      uint32
	_         uint32
	ExtraInfo uintptr
	_         [8]byte // pad union to 32 bytes (size of MOUSEINPUT)
}

type winKeybdInput struct {
	Type uint32
	_    uint32
	KI   keybdInput
}

// MouseAction executes mouse movement, clicks, drags, or wheel scrolling in physical desktop coordinates.
func (b *windowsBackend) MouseAction(ctx context.Context, req MouseActionRequest) error {
	smooth := b.smoothMouse.Load()
	moveTo := func(x, y int) error {
		if smooth {
			return smoothMouseMove(ctx, x, y)
		}
		return sendMouseMove(x, y)
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "move":
		return moveTo(req.X, req.Y)
	case "click":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if smooth {
			if err := sleepCtx(ctx, 8*time.Millisecond); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return sendMouseClick(mouseEventFLeftDown, mouseEventFLeftUp)
	case "double_click":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if smooth {
			if err := sleepCtx(ctx, 8*time.Millisecond); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sendMouseClick(mouseEventFLeftDown, mouseEventFLeftUp); err != nil {
			return err
		}
		if err := sleepCtx(ctx, 30*time.Millisecond); err != nil {
			return err
		}
		return sendMouseClick(mouseEventFLeftDown, mouseEventFLeftUp)
	case "right_click":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if smooth {
			if err := sleepCtx(ctx, 8*time.Millisecond); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return sendMouseClick(mouseEventFRightDown, mouseEventFRightUp)
	case "middle_click":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if smooth {
			if err := sleepCtx(ctx, 8*time.Millisecond); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return sendMouseClick(mouseEventFMiddleDown, mouseEventFMiddleUp)
	case "down":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		downFlag, _ := mouseButtonFlags(req.Button)
		return sendMouseFlags(downFlag, 0)
	case "up":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		_, upFlag := mouseButtonFlags(req.Button)
		return sendMouseFlags(upFlag, 0)
	case "drag":
		downFlag, upFlag := mouseButtonFlags(req.Button)
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sendMouseFlags(downFlag, 0); err != nil {
			return err
		}
		vx, vy, vw, vh := getVirtualScreenBounds()
		// Smoothly interpolate drag over 12 eased steps so apps recognize drag gestures reliably.
		const steps = 12
		for i := 1; i <= steps; i++ {
			if err := ctx.Err(); err != nil {
				_ = sendMouseFlags(upFlag, 0)
				return err
			}
			t := easeInOutCubic(float64(i) / float64(steps))
			ix := int(math.Round(float64(req.X) + float64(req.EndX-req.X)*t))
			iy := int(math.Round(float64(req.Y) + float64(req.EndY-req.Y)*t))
			if err := sendMouseMoveInBounds(ix, iy, vx, vy, vw, vh); err != nil {
				_ = sendMouseFlags(upFlag, 0)
				return err
			}
			if err := sleepCtx(ctx, 7*time.Millisecond); err != nil {
				_ = sendMouseFlags(upFlag, 0)
				return err
			}
		}
		return sendMouseFlags(upFlag, 0)
	case "scroll":
		if req.X != 0 || req.Y != 0 {
			if err := moveTo(req.X, req.Y); err != nil {
				return err
			}
		}
		delta := req.Delta
		if delta == 0 {
			delta = -3
		}
		return sendMouseFlags(mouseEventFWheel, uint32(int32(delta*wheelDelta)))
	default:
		return fmt.Errorf("unsupported mouse action %q", req.Action)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func smoothMouseMove(ctx context.Context, targetX, targetY int) error {
	var cur cursorPoint
	if r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&cur))); r == 0 {
		return sendMouseMove(targetX, targetY)
	}
	startX, startY := int(cur.X), int(cur.Y)
	dist := math.Hypot(float64(targetX-startX), float64(targetY-startY))
	if dist < 8 {
		return sendMouseMove(targetX, targetY)
	}
	steps := int(math.Round(dist / 95.0))
	if steps < 8 {
		steps = 8
	}
	if steps > 12 {
		steps = 12
	}
	vx, vy, vw, vh := getVirtualScreenBounds()
	for i := 1; i <= steps; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		t := easeInOutCubic(float64(i) / float64(steps))
		ix := int(math.Round(float64(startX) + float64(targetX-startX)*t))
		iy := int(math.Round(float64(startY) + float64(targetY-startY)*t))
		if err := sendMouseMoveInBounds(ix, iy, vx, vy, vw, vh); err != nil {
			return err
		}
		if err := sleepCtx(ctx, 5*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

func easeInOutCubic(t float64) float64 {
	if t < 0.5 {
		return 4 * t * t * t
	}
	return 1 - math.Pow(-2*t+2, 3)/2
}

func mouseButtonFlags(button string) (down, up uint32) {
	switch strings.ToLower(strings.TrimSpace(button)) {
	case "right":
		return mouseEventFRightDown, mouseEventFRightUp
	case "middle":
		return mouseEventFMiddleDown, mouseEventFMiddleUp
	default:
		return mouseEventFLeftDown, mouseEventFLeftUp
	}
}

func getVirtualScreenBounds() (vx, vy, vw, vh int) {
	vx = getSystemMetric(smXVirtualScreen)
	vy = getSystemMetric(smYVirtualScreen)
	vw = getSystemMetric(smCXVirtualScreen)
	vh = getSystemMetric(smCYVirtualScreen)
	if vw <= 1 {
		vw = 1920
	}
	if vh <= 1 {
		vh = 1080
	}
	return vx, vy, vw, vh
}

// normalizeMouseCoord maps a physical desktop pixel coordinate to Win32's [0, 65535]
// MOUSEEVENTF_ABSOLUTE|MOUSEEVENTF_VIRTUALDESK space using pixel-center rounding so
// Windows' floor(dx * span / 65536) lands on the exact target pixel with zero off-by-one.
func normalizeMouseCoord(pos, origin, span int) int32 {
	if span <= 1 {
		return 0
	}
	n := int64(math.Floor((float64(pos-origin) + 0.5) * 65536.0 / float64(span)))
	if n < 0 {
		return 0
	}
	if n > 65535 {
		return 65535
	}
	return int32(n)
}

func sendMouseMove(x, y int) error {
	vx, vy, vw, vh := getVirtualScreenBounds()
	return sendMouseMoveInBounds(x, y, vx, vy, vw, vh)
}

func sendMouseMoveInBounds(x, y, vx, vy, vw, vh int) error {
	var in [1]winMouseInput
	in[0] = winMouseInput{
		Type: inputMouse,
		MI: mouseInput{
			DX:    normalizeMouseCoord(x, vx, vw),
			DY:    normalizeMouseCoord(y, vy, vh),
			Flags: mouseEventFMove | mouseEventFAbsolute | mouseEventFVirtualDesk,
		},
	}
	return sendMouseInputs(in[:])
}

func sendMouseClick(downFlag, upFlag uint32) error {
	var in [2]winMouseInput
	in[0] = winMouseInput{Type: inputMouse, MI: mouseInput{Flags: downFlag}}
	in[1] = winMouseInput{Type: inputMouse, MI: mouseInput{Flags: upFlag}}
	return sendMouseInputs(in[:])
}

func sendMouseFlags(flags, data uint32) error {
	var in [1]winMouseInput
	in[0] = winMouseInput{Type: inputMouse, MI: mouseInput{Flags: flags, MouseData: data}}
	return sendMouseInputs(in[:])
}

func sendMouseInputs(inputs []winMouseInput) error {
	if len(inputs) == 0 {
		return nil
	}
	n, _, err := procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(inputs[0]),
	)
	if int(n) != len(inputs) {
		return formatSendInputError("mouse", int(n), len(inputs), err)
	}
	return nil
}

func formatSendInputError(kind string, sent, want int, err error) error {
	if err == nil || err == syscall.Errno(0) {
		return fmt.Errorf("SendInput(%s) sent %d/%d (blocked by UIPI/elevated target window or secure desktop)", kind, sent, want)
	}
	return fmt.Errorf("SendInput(%s) sent %d/%d: %w", kind, sent, want, err)
}

// KeyboardAction sends Unicode text, single key presses, or multi-key combos via Win32 SendInput.
func (b *windowsBackend) KeyboardAction(ctx context.Context, req KeyboardActionRequest) error {
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "type_text":
		return sendUnicodeText(ctx, req.Text)
	case "key_press":
		vk, ext, err := parseVirtualKey(req.Key)
		if err != nil {
			return err
		}
		return sendKeyTap(vk, ext)
	case "key_down":
		vk, ext, err := parseVirtualKey(req.Key)
		if err != nil {
			return err
		}
		var in [1]winKeybdInput
		in[0] = makeKeyInput(vk, ext, false)
		return sendKeybdInputs(in[:])
	case "key_up":
		vk, ext, err := parseVirtualKey(req.Key)
		if err != nil {
			return err
		}
		var in [1]winKeybdInput
		in[0] = makeKeyInput(vk, ext, true)
		return sendKeybdInputs(in[:])
	case "key_combo":
		if len(req.Keys) == 0 {
			return errors.New("keys list is required for key_combo")
		}
		type kv struct {
			vk  uint16
			ext bool
		}
		parsed := make([]kv, 0, len(req.Keys))
		for _, k := range req.Keys {
			vk, ext, err := parseVirtualKey(k)
			if err != nil {
				return err
			}
			parsed = append(parsed, kv{vk: vk, ext: ext})
		}
		// Press all keys down in order, then release in reverse order.
		inputs := make([]winKeybdInput, 0, len(parsed)*2)
		for _, k := range parsed {
			inputs = append(inputs, makeKeyInput(k.vk, k.ext, false))
		}
		for i := len(parsed) - 1; i >= 0; i-- {
			inputs = append(inputs, makeKeyInput(parsed[i].vk, parsed[i].ext, true))
		}
		return sendKeybdInputs(inputs)
	default:
		return fmt.Errorf("unsupported keyboard action %q", req.Action)
	}
}

func sendUnicodeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	// Send one character (down+up) per SendInput call with brief pacing.
	// Batching many KEYEVENTF_UNICODE events into a single SendInput call overflows
	// Windows 11 WinUI 3 / TSF input queues (e.g., Notepad) and causes dropped or
	// repeated characters.
	var buf [4]winKeybdInput
	for _, r := range text {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch r {
		case '\n':
			if err := sendKeyTap(0x0D, false); err != nil {
				return err
			}
			if err := sleepCtx(ctx, 10*time.Millisecond); err != nil {
				return err
			}
		case '\r':
			continue
		case '\t':
			if err := sendKeyTap(0x09, false); err != nil {
				return err
			}
			if err := sleepCtx(ctx, 6*time.Millisecond); err != nil {
				return err
			}
		default:
			if r <= 0xFFFF {
				u16 := uint16(r)
				buf[0] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u16, Flags: keyEventFUnicode}}
				buf[1] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u16, Flags: keyEventFUnicode | keyEventFKeyUp}}
				if err := sendKeybdInputs(buf[:2]); err != nil {
					return err
				}
			} else {
				// Non-BMP character (e.g., emoji): send both UTF-16 surrogate code units
				// in a single 4-event SendInput so Win32/TSF reconstructs the surrogate pair.
				r1, r2 := utf16.EncodeRune(r)
				u1, u2 := uint16(r1), uint16(r2)
				buf[0] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u1, Flags: keyEventFUnicode}}
				buf[1] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u1, Flags: keyEventFUnicode | keyEventFKeyUp}}
				buf[2] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u2, Flags: keyEventFUnicode}}
				buf[3] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u2, Flags: keyEventFUnicode | keyEventFKeyUp}}
				if err := sendKeybdInputs(buf[:4]); err != nil {
					return err
				}
			}
			if err := sleepCtx(ctx, 3*time.Millisecond); err != nil {
				return err
			}
		}
	}
	return nil
}

func sendKeyTap(vk uint16, ext bool) error {
	var in [2]winKeybdInput
	in[0] = makeKeyInput(vk, ext, false)
	in[1] = makeKeyInput(vk, ext, true)
	return sendKeybdInputs(in[:])
}

func makeKeyInput(vk uint16, ext, up bool) winKeybdInput {
	var flags uint32
	if ext {
		flags |= keyEventFExtendedKey
	}
	if up {
		flags |= keyEventFKeyUp
	}
	return winKeybdInput{
		Type: inputKeyboard,
		KI:   keybdInput{VK: vk, Flags: flags},
	}
}

func sendKeybdInputs(inputs []winKeybdInput) error {
	if len(inputs) == 0 {
		return nil
	}
	n, _, err := procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(inputs[0]),
	)
	if int(n) != len(inputs) {
		return formatSendInputError("keyboard", int(n), len(inputs), err)
	}
	return nil
}

func parseVirtualKey(raw string) (vk uint16, extended bool, err error) {
	k := strings.ToLower(strings.TrimSpace(raw))
	if len(k) == 1 {
		c := k[0]
		if c >= 'a' && c <= 'z' {
			return uint16(c - 'a' + 'A'), false, nil
		}
		if c >= '0' && c <= '9' {
			return uint16(c), false, nil
		}
	}
	switch k {
	case "ctrl", "control", "lctrl":
		return 0x11, false, nil
	case "rctrl":
		return 0xA3, true, nil
	case "shift", "lshift":
		return 0x10, false, nil
	case "rshift":
		return 0xA1, true, nil
	case "alt", "lalt", "option":
		return 0x12, false, nil
	case "ralt":
		return 0xA5, true, nil
	case "win", "lwin", "meta", "super", "cmd", "command":
		return 0x5B, true, nil
	case "rwin":
		return 0x5C, true, nil
	case "enter", "return":
		return 0x0D, false, nil
	case "tab":
		return 0x09, false, nil
	case "esc", "escape":
		return 0x1B, false, nil
	case "space", "spacebar", " ":
		return 0x20, false, nil
	case "backspace", "bksp", "bs":
		return 0x08, false, nil
	case "delete", "del":
		return 0x2E, true, nil
	case "insert", "ins":
		return 0x2D, true, nil
	case "home":
		return 0x24, true, nil
	case "end":
		return 0x23, true, nil
	case "pageup", "pgup":
		return 0x21, true, nil
	case "pagedown", "pgdn":
		return 0x22, true, nil
	case "up":
		return 0x26, true, nil
	case "down":
		return 0x28, true, nil
	case "left":
		return 0x25, true, nil
	case "right":
		return 0x27, true, nil
	case "printscreen", "prtsc", "prtscn", "print":
		return 0x2C, true, nil
	case "menu", "apps":
		return 0x5D, true, nil
	case "capslock":
		return 0x14, false, nil
	case "f1":
		return 0x70, false, nil
	case "f2":
		return 0x71, false, nil
	case "f3":
		return 0x72, false, nil
	case "f4":
		return 0x73, false, nil
	case "f5":
		return 0x74, false, nil
	case "f6":
		return 0x75, false, nil
	case "f7":
		return 0x76, false, nil
	case "f8":
		return 0x77, false, nil
	case "f9":
		return 0x78, false, nil
	case "f10":
		return 0x79, false, nil
	case "f11":
		return 0x7A, false, nil
	case "f12":
		return 0x7B, false, nil
	case "volume_mute", "mute":
		return 0xAD, true, nil
	case "volume_down":
		return 0xAE, true, nil
	case "volume_up":
		return 0xAF, true, nil
	case "media_next", "next":
		return 0xB0, true, nil
	case "media_prev", "prev":
		return 0xB1, true, nil
	case "media_stop", "stop":
		return 0xB2, true, nil
	case "media_play_pause", "play_pause":
		return 0xB3, true, nil
	case "-", "minus", "subtract", "dash", "underscore":
		return 0xBD, false, nil
	case "=", "+", "plus", "add", "equal", "equals":
		return 0xBB, false, nil
	case "*", "multiply", "numpad_multiply":
		return 0x6A, false, nil
	case "divide", "numpad_divide":
		return 0x6F, false, nil
	case "numpad_add":
		return 0x6B, false, nil
	case "numpad_subtract":
		return 0x6D, false, nil
	case "decimal", "numpad_decimal":
		return 0x6E, false, nil
	case "numpad0":
		return 0x60, false, nil
	case "numpad1":
		return 0x61, false, nil
	case "numpad2":
		return 0x62, false, nil
	case "numpad3":
		return 0x63, false, nil
	case "numpad4":
		return 0x64, false, nil
	case "numpad5":
		return 0x65, false, nil
	case "numpad6":
		return 0x66, false, nil
	case "numpad7":
		return 0x67, false, nil
	case "numpad8":
		return 0x68, false, nil
	case "numpad9":
		return 0x69, false, nil
	case "[", "lbracket":
		return 0xDB, false, nil
	case "]", "rbracket":
		return 0xDD, false, nil
	case "\\", "backslash":
		return 0xDC, false, nil
	case ";", "semicolon":
		return 0xBA, false, nil
	case "'", "quote":
		return 0xDE, false, nil
	case ",", "comma":
		return 0xBC, false, nil
	case ".", "period":
		return 0xBE, false, nil
	case "/", "slash":
		return 0xBF, false, nil
	case "`", "backtick":
		return 0xC0, false, nil
	default:
		return 0, false, fmt.Errorf("unknown key %q", raw)
	}
}
