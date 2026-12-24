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
			if i < clicks-1 {
				if err := sleepContext(ctx, 45*time.Millisecond); err != nil {
					return err
				}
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
			if err := ctx.Err(); err != nil {
				return err
			}
			xtest.FakeInput(conn, xproto.ButtonPress, button, xproto.TimeCurrentTime, screen.Root, 0, 0, 0)
			if i == delta-1 {
				return fakeX11Input(conn, xproto.ButtonRelease, button, screen.Root, 0, 0)
			}
			xtest.FakeInput(conn, xproto.ButtonRelease, button, xproto.TimeCurrentTime, screen.Root, 0, 0, 0)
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
	if !b.smoothMouse.Load() {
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
		if i < steps {
			if err := sleepContext(ctx, 8*time.Millisecond); err != nil {
				return err
			}
		}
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
		if isASCIIText(req.Text) {
			return b.typeASCIIText(ctx, req.Text)
		}
		return b.typeUnicodeText(ctx, req.Text)
	}

	return b.sendKeyboardAction(ctx, req)
}

func (b *linuxBackend) sendKeyboardAction(ctx context.Context, req KeyboardActionRequest) error {
	action := strings.ToLower(strings.TrimSpace(req.Action))
	conn, screen, err := openX11()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := xtest.Init(conn); err != nil {
		return fmt.Errorf("initialize X11 XTEST extension: %w", err)
	}
	mapping, err := readX11KeyboardMapping(conn)
	if err != nil {
		return err
	}

	switch action {
	case "key_press", "key_down", "key_up":
		keysym, err := linuxKeySym(req.Key)
		if err != nil {
			return err
		}
		key, needsShift, err := mapping.keycode(keysym)
		if err != nil {
			return err
		}
		eventType := byte(xproto.KeyPress)
		if action == "key_up" {
			eventType = xproto.KeyRelease
		}
		if needsShift {
			shift, _, err := mapping.keycode(0xffe1)
			if err != nil {
				return err
			}
			switch action {
			case "key_press":
				return sendX11KeyStroke(conn, screen.Root, key, shift, true)
			case "key_down":
				if err := fakeX11Input(conn, xproto.KeyPress, shift, screen.Root, 0, 0); err != nil {
					return err
				}
				if err := fakeX11Input(conn, xproto.KeyPress, key, screen.Root, 0, 0); err != nil {
					return errors.Join(err, fakeX11Input(conn, xproto.KeyRelease, shift, screen.Root, 0, 0))
				}
				return nil
			case "key_up":
				errKey := fakeX11Input(conn, xproto.KeyRelease, key, screen.Root, 0, 0)
				errShift := fakeX11Input(conn, xproto.KeyRelease, shift, screen.Root, 0, 0)
				return errors.Join(errKey, errShift)
			}
		}
		if action == "key_press" {
			return sendX11KeyStroke(conn, screen.Root, key, 0, false)
		}
		return fakeX11Input(conn, eventType, key, screen.Root, 0, 0)
	case "key_combo":
		if len(req.Keys) == 0 {
			return errors.New("keys list is required for key_combo")
		}
		type keyStroke struct {
			keycode byte
		}
		keys := make([]keyStroke, 0, len(req.Keys))
		explicitShift := false
		needsShift := false
		for _, name := range req.Keys {
			keysym, err := linuxKeySym(name)
			if err != nil {
				return err
			}
			if keysym == 0xffe1 || keysym == 0xffe2 {
				explicitShift = true
			}
			keycode, keyNeedsShift, err := mapping.keycode(keysym)
			if err != nil {
				return err
			}
			needsShift = needsShift || keyNeedsShift
			keys = append(keys, keyStroke{keycode: keycode})
		}
		pressShift := needsShift && !explicitShift
		var shift byte
		if pressShift {
			shift, _, err = mapping.keycode(0xffe1)
			if err != nil {
				return err
			}
		}
		pressed := make([]byte, 0, len(keys)*2)
		if pressShift {
			if err := fakeX11Input(conn, xproto.KeyPress, shift, screen.Root, 0, 0); err != nil {
				return err
			}
			pressed = append(pressed, shift)
		}
		for _, key := range keys {
			if err := fakeX11Input(conn, xproto.KeyPress, key.keycode, screen.Root, 0, 0); err != nil {
				return errors.Join(err, releaseX11Keys(conn, screen.Root, pressed))
			}
			pressed = append(pressed, key.keycode)
		}
		return releaseX11Keys(conn, screen.Root, pressed)
	default:
		return fmt.Errorf("unsupported keyboard action %q", req.Action)
	}
}

func isASCIIText(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] > 0x7f {
			return false
		}
	}
	return true
}

func (b *linuxBackend) typeASCIIText(ctx context.Context, text string) error {
	conn, screen, err := openX11()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := xtest.Init(conn); err != nil {
		return fmt.Errorf("initialize X11 XTEST extension: %w", err)
	}
	mapping, err := readX11KeyboardMapping(conn)
	if err != nil {
		return err
	}
	var shift, altGr byte
	shiftLoaded, altGrLoaded := false, false
	for i, char := range text {
		if err := ctx.Err(); err != nil {
			return err
		}
		if char == '\r' && i+1 < len(text) && text[i+1] == '\n' {
			continue
		}
		keysym, err := asciiKeySym(char)
		if err != nil {
			return err
		}
		keycode, needsShift, needsAltGr, ok := mapping.lookupASCIIKeycode(keysym)
		if !ok {
			if err := b.typeUnicodeText(ctx, string(char)); err != nil {
				return err
			}
			continue
		}
		var modifiers []byte
		if needsAltGr {
			if !altGrLoaded {
				altGr, _, err = mapping.keycode(0xfe03) // ISO_Level3_Shift (AltGr)
				if err != nil {
					if err := b.typeUnicodeText(ctx, string(char)); err != nil {
						return err
					}
					continue
				}
				altGrLoaded = true
			}
			modifiers = append(modifiers, altGr)
		}
		if needsShift {
			if !shiftLoaded {
				shift, _, err = mapping.keycode(0xffe1)
				if err != nil {
					return err
				}
				shiftLoaded = true
			}
			modifiers = append(modifiers, shift)
		}
		if err := sendX11ModifiedKeyStroke(conn, screen.Root, keycode, modifiers); err != nil {
			return err
		}
	}
	return nil
}

func asciiKeySym(char rune) (xproto.Keysym, error) {
	switch char {
	case '\n', '\r':
		return 0xff0d, nil
	case '\t':
		return 0xff09, nil
	case '\b':
		return 0xff08, nil
	case 0x1b:
		return 0xff1b, nil
	default:
		if char >= 0x20 && char <= 0x7e {
			return xproto.Keysym(char), nil
		}
		return 0, fmt.Errorf("ASCII control character %#x cannot be typed via XTEST", char)
	}
}

func sendX11KeyStroke(conn *xgb.Conn, root xproto.Window, keycode, shift byte, needsShift bool) error {
	if needsShift {
		return sendX11ModifiedKeyStroke(conn, root, keycode, []byte{shift})
	}
	return sendX11ModifiedKeyStroke(conn, root, keycode, nil)
}

func sendX11ModifiedKeyStroke(conn *xgb.Conn, root xproto.Window, keycode byte, modifiers []byte) error {
	pressed := make([]byte, 0, len(modifiers)+1)
	for _, mod := range modifiers {
		if err := fakeX11Input(conn, xproto.KeyPress, mod, root, 0, 0); err != nil {
			return errors.Join(err, releaseX11Keys(conn, root, pressed))
		}
		pressed = append(pressed, mod)
	}
	if err := fakeX11Input(conn, xproto.KeyPress, keycode, root, 0, 0); err != nil {
		return errors.Join(err, releaseX11Keys(conn, root, pressed))
	}
	pressed = append(pressed, keycode)
	return releaseX11Keys(conn, root, pressed)
}

func (b *linuxBackend) typeUnicodeText(ctx context.Context, text string) (err error) {
	// Empty and non-text selections have no text we can restore.
	if previous, readErr := b.ClipboardGet(ctx); readErr == nil {
		defer func() {
			err = errors.Join(err, b.restoreClipboardText(ctx, text, previous))
		}()
	}
	if err := b.ClipboardSet(ctx, text); err != nil {
		return fmt.Errorf("set clipboard text for Unicode typing: %w", err)
	}
	pasteErr := b.sendKeyboardAction(ctx, KeyboardActionRequest{Action: "key_combo", Keys: []string{"ctrl", "v"}})
	if pasteErr == nil {
		// Give asynchronous X11 selection consumers (e.g. browsers/Electron)
		// time to read the pasted selection before restoring the prior clipboard.
		pasteErr = sleepContext(ctx, 350*time.Millisecond)
	}
	return pasteErr
}

func (b *linuxBackend) restoreClipboardText(ctx context.Context, typed, previous string) error {
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Avoid clobbering the clipboard if another app replaced it during the paste window.
	if current, err := b.ClipboardGet(restoreCtx); err == nil && current != typed {
		return nil
	}
	if err := b.ClipboardSet(restoreCtx, previous); err != nil {
		return fmt.Errorf("restore previous text clipboard: %w", err)
	}
	return nil
}

func releaseX11Keys(conn *xgb.Conn, root xproto.Window, keys []byte) error {
	var errs []error
	for i := len(keys) - 1; i >= 0; i-- {
		if err := fakeX11Input(conn, xproto.KeyRelease, keys[i], root, 0, 0); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type x11KeyboardMapping struct {
	minKeycode int
	perKeycode int
	keysyms    []xproto.Keysym
}

func readX11KeyboardMapping(conn *xgb.Conn) (x11KeyboardMapping, error) {
	setup := xproto.Setup(conn)
	ranges, err := x11MappingRanges(byte(setup.MinKeycode), byte(setup.MaxKeycode))
	if err != nil {
		return x11KeyboardMapping{}, err
	}
	result := x11KeyboardMapping{minKeycode: int(setup.MinKeycode)}
	for _, keyRange := range ranges {
		reply, err := xproto.GetKeyboardMapping(conn, xproto.Keycode(keyRange[0]), keyRange[1]).Reply()
		if err != nil {
			return x11KeyboardMapping{}, fmt.Errorf("read X11 keyboard map: %w", err)
		}
		perKeycode := int(reply.KeysymsPerKeycode)
		if perKeycode == 0 {
			return x11KeyboardMapping{}, errors.New("X11 server returned an empty keyboard map")
		}
		if result.perKeycode != 0 && result.perKeycode != perKeycode {
			return x11KeyboardMapping{}, errors.New("X11 keyboard map changed while reading it")
		}
		result.perKeycode = perKeycode
		result.keysyms = append(result.keysyms, reply.Keysyms...)
	}
	return result, nil
}

func x11MappingRanges(minKeycode, maxKeycode byte) ([][2]byte, error) {
	if maxKeycode < minKeycode {
		return nil, errors.New("X11 server returned an invalid keyboard keycode range")
	}
	var ranges [][2]byte
	for first, last := int(minKeycode), int(maxKeycode); first <= last; {
		count := min(255, last-first+1)
		ranges = append(ranges, [2]byte{byte(first), byte(count)})
		first += count
	}
	return ranges, nil
}

func (m x11KeyboardMapping) keycode(keysym xproto.Keysym) (byte, bool, error) {
	if m.perKeycode <= 0 {
		return 0, false, errors.New("X11 server returned an empty keyboard map")
	}
	for offset := 0; offset*m.perKeycode < len(m.keysyms); offset++ {
		base := offset * m.perKeycode
		if m.keysyms[base] == keysym {
			return byte(m.minKeycode + offset), false, nil
		}
		if m.perKeycode > 1 && base+1 < len(m.keysyms) && m.keysyms[base+1] == keysym {
			return byte(m.minKeycode + offset), true, nil
		}
	}
	return 0, false, fmt.Errorf("keysym %#x is not present on X11 keyboard levels 0 or 1", keysym)
}

func (m x11KeyboardMapping) lookupASCIIKeycode(keysym xproto.Keysym) (keycode byte, needsShift, needsAltGr, ok bool) {
	if kc, shift, err := m.keycode(keysym); err == nil {
		return kc, shift, false, true
	}
	if m.perKeycode <= 2 {
		return 0, false, false, false
	}
	for offset := 0; offset*m.perKeycode < len(m.keysyms); offset++ {
		base := offset * m.perKeycode
		if base+2 < len(m.keysyms) && m.keysyms[base+2] == keysym {
			return byte(m.minKeycode + offset), false, true, true
		}
		if m.perKeycode > 3 && base+3 < len(m.keysyms) && m.keysyms[base+3] == keysym {
			return byte(m.minKeycode + offset), true, true, true
		}
	}
	return 0, false, false, false
}

var linuxKeySymbols = map[string]xproto.Keysym{
	"ctrl": 0xffe3, "control": 0xffe3, "lctrl": 0xffe3, "rctrl": 0xffe4,
	"shift": 0xffe1, "lshift": 0xffe1, "rshift": 0xffe2,
	"alt": 0xffe9, "lalt": 0xffe9, "option": 0xffe9, "ralt": 0xffea,
	"win": 0xffeb, "lwin": 0xffeb, "meta": 0xffeb, "super": 0xffeb,
	"cmd": 0xffeb, "command": 0xffeb, "rwin": 0xffec,
	"enter": 0xff0d, "return": 0xff0d, "tab": 0xff09,
	"esc": 0xff1b, "escape": 0xff1b, "space": 0x20, "spacebar": 0x20,
	"backspace": 0xff08, "bksp": 0xff08, "bs": 0xff08, "delete": 0xffff, "del": 0xffff,
	"insert": 0xff63, "ins": 0xff63, "home": 0xff50, "end": 0xff57,
	"pageup": 0xff55, "pgup": 0xff55, "pagedown": 0xff56, "pgdn": 0xff56,
	"up": 0xff52, "down": 0xff54, "left": 0xff51, "right": 0xff53,
	"apps": 0xff67,
	"add":  0xffab, "subtract": 0xffad, "multiply": 0xffaa, "divide": 0xffaf,
	"capslock": 0xffe5, "printscreen": 0xff61, "prtsc": 0xff61,
	"volume_mute": 0x1008ff12, "mute": 0x1008ff12,
	"volume_down": 0x1008ff11, "volume_up": 0x1008ff13,
	"media_next": 0x1008ff17, "next": 0x1008ff17,
	"media_prev": 0x1008ff16, "prev": 0x1008ff16,
	"media_stop": 0x1008ff15, "stop": 0x1008ff15,
	"media_play_pause": 0x1008ff14, "play_pause": 0x1008ff14,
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
	if symbol, ok := linuxKeySymbols[key]; ok {
		return symbol, nil
	}
	if strings.HasPrefix(key, "numpad") && len(key) == len("numpad")+1 && key[len("numpad")] >= '0' && key[len("numpad")] <= '9' {
		return xproto.Keysym(uint32(0xffb0) + uint32(key[len("numpad")]-'0')), nil
	}
	if len(key) >= 2 && key[0] == 'f' {
		number, err := strconv.Atoi(key[1:])
		if err == nil && number >= 1 && number <= 24 {
			return xproto.Keysym(0xffbd + number), nil
		}
	}
	return 0, fmt.Errorf("unknown key %q", raw)
}
