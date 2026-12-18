//go:build linux

package platform

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

func (b *linuxBackend) MouseAction(ctx context.Context, req MouseActionRequest) error {
	conn, screen, err := openX11()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := xtest.Init(conn); err != nil {
		return fmt.Errorf("initialize X11 XTEST extension: %w", err)
	}

	move := func(x, y int) error {
		return b.moveMouse(ctx, conn, screen.Root, x, y)
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "move":
		return move(req.X, req.Y)
	case "click", "double_click", "right_click", "middle_click":
		if err := move(req.X, req.Y); err != nil {
			return err
		}
		button := byte(1)
		switch action {
		case "right_click":
			button = 3
		case "middle_click":
			button = 2
		}
		clicks := 1
		if action == "double_click" {
			clicks = 2
		}
		for i := 0; i < clicks; i++ {
			if err := fakeX11Input(conn, xproto.ButtonPress, button, screen.Root, 0, 0); err != nil {
				return err
			}
			if err := fakeX11Input(conn, xproto.ButtonRelease, button, screen.Root, 0, 0); err != nil {
				return err
			}
			if clicks > 1 {
				time.Sleep(45 * time.Millisecond)
			}
		}
		return nil
	case "down", "up":
		if err := move(req.X, req.Y); err != nil {
			return err
		}
		button, err := linuxMouseButton(req.Button)
		if err != nil {
			return err
		}
		eventType := byte(xproto.ButtonPress)
		if action == "up" {
			eventType = xproto.ButtonRelease
		}
		return fakeX11Input(conn, eventType, button, screen.Root, 0, 0)
	case "drag":
		button, err := linuxMouseButton(req.Button)
		if err != nil {
			return err
		}
		if err := move(req.X, req.Y); err != nil {
			return err
		}
		if err := fakeX11Input(conn, xproto.ButtonPress, button, screen.Root, 0, 0); err != nil {
			return err
		}
		if err := b.moveMouse(ctx, conn, screen.Root, req.EndX, req.EndY); err != nil {
			_ = fakeX11Input(conn, xproto.ButtonRelease, button, screen.Root, 0, 0)
			return err
		}
		return fakeX11Input(conn, xproto.ButtonRelease, button, screen.Root, 0, 0)
	case "scroll":
		if req.X != 0 || req.Y != 0 {
			if err := move(req.X, req.Y); err != nil {
				return err
			}
		}
		delta := req.Delta
		if delta == 0 {
			delta = -3
		}
		if delta > 1000 || delta < -1000 {
			return errors.New("scroll delta exceeds the 1000-notch X11 limit")
		}
		button := byte(4)
		if delta < 0 {
			button = 5
			delta = -delta
		}
		for i := 0; i < delta; i++ {
			if err := fakeX11Input(conn, xproto.ButtonPress, button, screen.Root, 0, 0); err != nil {
				return err
			}
			if err := fakeX11Input(conn, xproto.ButtonRelease, button, screen.Root, 0, 0); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported mouse action %q", req.Action)
	}
}

func (b *linuxBackend) moveMouse(ctx context.Context, conn *xgb.Conn, root xproto.Window, targetX, targetY int) error {
	if targetX < -32768 || targetX > 32767 || targetY < -32768 || targetY > 32767 {
		return fmt.Errorf("mouse coordinates (%d,%d) are outside the X11 coordinate range", targetX, targetY)
	}
	send := func(x, y int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fakeX11Input(conn, xproto.MotionNotify, 0, root, int16(x), int16(y))
	}
	if !b.smoothMouse {
		return send(targetX, targetY)
	}

	query, err := xproto.QueryPointer(conn, root).Reply()
	if err != nil {
		return send(targetX, targetY)
	}
	startX, startY := int(query.RootX), int(query.RootY)
	distance := math.Hypot(float64(targetX-startX), float64(targetY-startY))
	if distance < 8 {
		return send(targetX, targetY)
	}
	steps := min(14, max(8, int(math.Round(distance/90))))
	for i := 1; i <= steps; i++ {
		progress := float64(i) / float64(steps)
		if progress < 0.5 {
			progress = 4 * progress * progress * progress
		} else {
			progress = 1 - math.Pow(-2*progress+2, 3)/2
		}
		x := int(math.Round(float64(startX) + float64(targetX-startX)*progress))
		y := int(math.Round(float64(startY) + float64(targetY-startY)*progress))
		if err := send(x, y); err != nil {
			return err
		}
		time.Sleep(8 * time.Millisecond)
	}
	return nil
}

func fakeX11Input(conn *xgb.Conn, eventType, detail byte, root xproto.Window, x, y int16) error {
	if err := xtest.FakeInputChecked(conn, eventType, detail, xproto.TimeCurrentTime, root, x, y, 0).Check(); err != nil {
		return fmt.Errorf("send X11 input event: %w", err)
	}
	return nil
}

func linuxMouseButton(name string) (byte, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "left":
		return 1, nil
	case "middle":
		return 2, nil
	case "right":
		return 3, nil
	default:
		return 0, fmt.Errorf("unsupported mouse button %q", name)
	}
}

func (b *linuxBackend) KeyboardAction(ctx context.Context, req KeyboardActionRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "type_text" {
		if req.Text == "" {
			return nil
		}
		if err := b.ClipboardSet(ctx, req.Text); err != nil {
			return fmt.Errorf("type text using the X11 clipboard: %w", err)
		}
		req.Action = "key_combo"
		req.Keys = []string{"ctrl", "v"}
		action = "key_combo"
	}

	conn, screen, err := openX11()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := xtest.Init(conn); err != nil {
		return fmt.Errorf("initialize X11 XTEST extension: %w", err)
	}

	switch action {
	case "key_press", "key_down", "key_up":
		keysym, err := linuxKeySym(req.Key)
		if err != nil {
			return err
		}
		key, needsShift, err := x11Keycode(conn, keysym)
		if err != nil {
			return err
		}
		eventType := byte(xproto.KeyPress)
		if action == "key_up" {
			eventType = xproto.KeyRelease
		}
		if needsShift {
			shift, _, err := x11Keycode(conn, 0xffe1)
			if err != nil {
				return err
			}
			if action == "key_up" {
				if err := fakeX11Input(conn, xproto.KeyRelease, key, screen.Root, 0, 0); err != nil {
					return err
				}
				return fakeX11Input(conn, xproto.KeyRelease, shift, screen.Root, 0, 0)
			}
			if eventType == xproto.KeyPress {
				if err := fakeX11Input(conn, xproto.KeyPress, shift, screen.Root, 0, 0); err != nil {
					return err
				}
			}
			if err := fakeX11Input(conn, eventType, key, screen.Root, 0, 0); err != nil {
				return err
			}
			if action == "key_press" {
				if err := fakeX11Input(conn, xproto.KeyRelease, key, screen.Root, 0, 0); err != nil {
					return err
				}
				return fakeX11Input(conn, xproto.KeyRelease, shift, screen.Root, 0, 0)
			}
			return nil
		}
		if action == "key_press" {
			if err := fakeX11Input(conn, xproto.KeyPress, key, screen.Root, 0, 0); err != nil {
				return err
			}
			return fakeX11Input(conn, xproto.KeyRelease, key, screen.Root, 0, 0)
		}
		return fakeX11Input(conn, eventType, key, screen.Root, 0, 0)
	case "key_combo":
		if len(req.Keys) == 0 {
			return errors.New("keys list is required for key_combo")
		}
		type keyStroke struct {
			keycode    byte
			needsShift bool
		}
		keys := make([]keyStroke, 0, len(req.Keys))
		for _, name := range req.Keys {
			keysym, err := linuxKeySym(name)
			if err != nil {
				return err
			}
			keycode, needsShift, err := x11Keycode(conn, keysym)
			if err != nil {
				return err
			}
			keys = append(keys, keyStroke{keycode: keycode, needsShift: needsShift})
		}
		shift, _, err := x11Keycode(conn, 0xffe1)
		if err != nil {
			return err
		}
		pressed := make([]byte, 0, len(keys)*2)
		for _, key := range keys {
			if key.needsShift {
				if err := fakeX11Input(conn, xproto.KeyPress, shift, screen.Root, 0, 0); err != nil {
					releaseX11Keys(conn, screen.Root, pressed)
					return err
				}
				pressed = append(pressed, shift)
			}
			if err := fakeX11Input(conn, xproto.KeyPress, key.keycode, screen.Root, 0, 0); err != nil {
				releaseX11Keys(conn, screen.Root, pressed)
				return err
			}
			pressed = append(pressed, key.keycode)
		}
		return releaseX11Keys(conn, screen.Root, pressed)
	default:
		return fmt.Errorf("unsupported keyboard action %q", req.Action)
	}
}

func releaseX11Keys(conn *xgb.Conn, root xproto.Window, keys []byte) error {
	for i := len(keys) - 1; i >= 0; i-- {
		if err := fakeX11Input(conn, xproto.KeyRelease, keys[i], root, 0, 0); err != nil {
			return err
		}
	}
	return nil
}

func x11Keycode(conn *xgb.Conn, keysym xproto.Keysym) (byte, bool, error) {
	setup := xproto.Setup(conn)
	count := byte(setup.MaxKeycode - setup.MinKeycode + 1)
	mapping, err := xproto.GetKeyboardMapping(conn, setup.MinKeycode, count).Reply()
	if err != nil {
		return 0, false, fmt.Errorf("read X11 keyboard map: %w", err)
	}
	perKeycode := int(mapping.KeysymsPerKeycode)
	if perKeycode == 0 {
		return 0, false, errors.New("X11 server returned an empty keyboard map")
	}
	for offset := 0; offset < int(count); offset++ {
		for level := 0; level < perKeycode; level++ {
			index := offset*perKeycode + level
			if index < len(mapping.Keysyms) && mapping.Keysyms[index] == keysym {
				return byte(int(setup.MinKeycode) + offset), level%2 == 1, nil
			}
		}
	}
	return 0, false, fmt.Errorf("keysym %#x is not present in the X11 keyboard map", keysym)
}

func linuxKeySym(raw string) (xproto.Keysym, error) {
	raw = strings.TrimSpace(raw)
	if len([]rune(raw)) == 1 {
		r := []rune(raw)[0]
		if r >= 0x20 && r <= 0x7e {
			return xproto.Keysym(r), nil
		}
	}
	key := strings.ToLower(raw)
	symbols := map[string]xproto.Keysym{
		"ctrl": 0xffe3, "control": 0xffe3, "lctrl": 0xffe3, "rctrl": 0xffe4,
		"shift": 0xffe1, "lshift": 0xffe1, "rshift": 0xffe2,
		"alt": 0xffe9, "lalt": 0xffe9, "option": 0xffe9, "ralt": 0xffea,
		"win": 0xffeb, "lwin": 0xffeb, "meta": 0xffeb, "super": 0xffeb,
		"cmd": 0xffeb, "command": 0xffeb, "rwin": 0xffec,
		"enter": 0xff0d, "return": 0xff0d, "tab": 0xff09,
		"esc": 0xff1b, "escape": 0xff1b, "space": 0x20,
		"backspace": 0xff08, "bksp": 0xff08, "delete": 0xffff, "del": 0xffff,
		"insert": 0xff63, "ins": 0xff63, "home": 0xff50, "end": 0xff57,
		"pageup": 0xff55, "pgup": 0xff55, "pagedown": 0xff56, "pgdn": 0xff56,
		"up": 0xff52, "down": 0xff54, "left": 0xff51, "right": 0xff53,
		"capslock": 0xffe5, "printscreen": 0xff61, "prtsc": 0xff61,
		"volume_mute": 0x1008ff12, "mute": 0x1008ff12,
		"volume_down": 0x1008ff11, "volume_up": 0x1008ff13,
		"media_next": 0x1008ff17, "next": 0x1008ff17,
		"media_prev": 0x1008ff16, "prev": 0x1008ff16,
		"media_stop": 0x1008ff15, "stop": 0x1008ff15,
		"media_play_pause": 0x1008ff14, "play_pause": 0x1008ff14,
	}
	if symbol, ok := symbols[key]; ok {
		return symbol, nil
	}
	if len(key) >= 2 && key[0] == 'f' {
		number, err := strconv.Atoi(key[1:])
		if err == nil && number >= 1 && number <= 12 {
			return xproto.Keysym(0xffbd + number), nil
		}
	}
	if len(key) == 1 {
		switch key {
		case "-":
			return 0x2d, nil
		case "=":
			return 0x3d, nil
		case "[":
			return 0x5b, nil
		case "]":
			return 0x5d, nil
		case "\\":
			return 0x5c, nil
		case ";":
			return 0x3b, nil
		case "'":
			return 0x27, nil
		case ",":
			return 0x2c, nil
		case ".":
			return 0x2e, nil
		case "/":
			return 0x2f, nil
		case "`":
			return 0x60, nil
		}
	}
	return 0, fmt.Errorf("unknown key %q", raw)
}
