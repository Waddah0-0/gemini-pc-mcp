//go:build linux

package overlay

import (
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/xproto"
)

const linuxGlowFadePixels = 7

type linuxOverlayCommand struct {
	kind  uint8
	label string
}

type linuxOverlay struct {
	opts      Options
	thickness int
	idleAfter time.Duration
	baseR     uint8
	baseG     uint8
	baseB     uint8
	accentR   uint8
	accentG   uint8
	accentB   uint8

	mu      sync.RWMutex
	label   string
	visible bool
	phase   float64

	commands  chan linuxOverlayCommand
	readyCh   chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
}

// New starts a native X11 overlay on Linux and remains a no-op on Wayland.
func New(opts Options) Overlay {
	if !opts.Enabled {
		return noopOverlay{}
	}
	if strings.TrimSpace(os.Getenv("DISPLAY")) == "" {
		return noopOverlay{}
	}

	thickness := opts.BorderThickness
	if thickness < 4 {
		thickness = 4
	}
	if thickness > 32 {
		thickness = 32
	}
	idle := opts.IdleHideAfter
	if idle <= 0 {
		idle = 7 * time.Second
	}
	r, g, b := parseLinuxHexColor(opts.BorderColorHex)
	ov := &linuxOverlay{
		opts:      opts,
		thickness: thickness,
		idleAfter: idle,
		baseR:     r,
		baseG:     g,
		baseB:     b,
		accentR:   139,
		accentG:   92,
		accentB:   246,
		label:     "Gemini is controlling your PC",
		commands:  make(chan linuxOverlayCommand, 32),
		readyCh:   make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	go ov.run()
	<-ov.readyCh
	return ov
}

func (o *linuxOverlay) Pulse(label string) {
	if strings.TrimSpace(label) == "" {
		label = "Gemini is controlling your PC"
	}
	o.send(linuxOverlayCommand{kind: 1, label: label})
}

func (o *linuxOverlay) Extend(label string) {
	o.mu.RLock()
	visible := o.visible
	o.mu.RUnlock()
	if !visible {
		return
	}
	if strings.TrimSpace(label) == "" {
		label = "Gemini is controlling your PC"
	}
	o.send(linuxOverlayCommand{kind: 2, label: label})
}

func (o *linuxOverlay) Hide() {
	o.send(linuxOverlayCommand{kind: 3})
}

func (o *linuxOverlay) Close() error {
	o.closeOnce.Do(func() {
		o.send(linuxOverlayCommand{kind: 4})
		<-o.doneCh
	})
	return nil
}

func (o *linuxOverlay) send(cmd linuxOverlayCommand) {
	select {
	case o.commands <- cmd:
	default:
	}
}

func (o *linuxOverlay) run() {
	defer close(o.doneCh)

	conn, screen, err := openOverlayX11()
	if err != nil {
		log.Printf("gemini overlay: %v", err)
		close(o.readyCh)
		return
	}
	defer conn.Close()

	width, height := int(screen.WidthInPixels), int(screen.HeightInPixels)
	window, gc, depth, visual, colormap, err := createOverlayWindow(conn, screen)
	if err != nil {
		log.Printf("gemini overlay: %v", err)
		close(o.readyCh)
		return
	}
	defer func() {
		_ = xproto.DestroyWindowChecked(conn, window).Check()
		if gc != 0 {
			_ = xproto.FreeGCChecked(conn, gc).Check()
		}
		if colormap != 0 {
			_ = xproto.FreeColormapChecked(conn, colormap).Check()
		}
	}()

	_ = configureOverlayWindow(conn, window)
	close(o.readyCh)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	pulseTicker := time.NewTicker(60 * time.Millisecond)
	defer pulseTicker.Stop()

	var idleTimer *time.Timer
	var idleCh <-chan time.Time
	pix := make([]byte, width*height*4)

	for {
		select {
		case cmd := <-o.commands:
			switch cmd.kind {
			case 1, 2:
				o.mu.Lock()
				o.label = cmd.label
				wasVisible := o.visible
				o.visible = true
				o.mu.Unlock()
				if !wasVisible {
					o.renderOverlay(conn, window, gc, depth, visual, width, height, pix, 220)
					if err := xproto.MapWindowChecked(conn, window).Check(); err != nil {
						log.Printf("gemini overlay: map window=%#x gc=%#x: %v", window, gc, err)
					}
					conn.Sync()
				} else {
					o.renderOverlay(conn, window, gc, depth, visual, width, height, pix, 220)
				}
				if idleTimer == nil {
					idleTimer = time.NewTimer(o.idleAfter)
				} else {
					stopAndDrainTimer(idleTimer)
					idleTimer.Reset(o.idleAfter)
				}
				idleCh = idleTimer.C
			case 3:
				o.hideOverlay(conn, window)
				o.mu.Lock()
				o.visible = false
				o.mu.Unlock()
				if idleTimer != nil {
					stopAndDrainTimer(idleTimer)
				}
				idleCh = nil
			case 4:
				o.hideOverlay(conn, window)
				if idleTimer != nil {
					stopAndDrainTimer(idleTimer)
					idleTimer.Stop()
				}
				return
			}
		case <-pulseTicker.C:
			o.mu.Lock()
			visible := o.visible
			if visible {
				o.phase += 0.14
			}
			o.mu.Unlock()
			if visible {
				alpha := byte(195 + 40*math.Sin(o.currentPhase()))
				o.renderOverlay(conn, window, gc, depth, visual, width, height, pix, alpha)
			}
		case <-idleCh:
			o.hideOverlay(conn, window)
			o.mu.Lock()
			o.visible = false
			o.mu.Unlock()
			idleCh = nil
		case <-ticker.C:
		}
	}
}

func (o *linuxOverlay) currentPhase() float64 {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.phase
}

func (o *linuxOverlay) hideOverlay(conn *xgb.Conn, window xproto.Window) {
	_ = xproto.UnmapWindowChecked(conn, window).Check()
}

func openOverlayX11() (*xgb.Conn, *xproto.ScreenInfo, error) {
	display := strings.TrimSpace(os.Getenv("DISPLAY"))
	if display == "" {
		return nil, nil, fmt.Errorf("X11 DISPLAY is not set")
	}
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to X11 display %q: %w", display, err)
	}
	setup := xproto.Setup(conn)
	if int(conn.DefaultScreen) >= len(setup.Roots) {
		conn.Close()
		return nil, nil, fmt.Errorf("X11 display %q has no default screen", display)
	}
	return conn, setup.DefaultScreen(conn), nil
}

func createOverlayWindow(conn *xgb.Conn, screen *xproto.ScreenInfo) (xproto.Window, xproto.Gcontext, byte, xproto.Visualid, xproto.Colormap, error) {
	if err := shape.Init(conn); err != nil {
		return 0, 0, 0, 0, 0, fmt.Errorf("initialize X11 SHAPE: %w", err)
	}

	depth, visual, argb := findOverlayVisual(screen)
	colormap := xproto.Colormap(0)
	if argb {
		colormapId, err := conn.NewId()
		if err != nil {
			return 0, 0, 0, 0, 0, fmt.Errorf("allocate overlay colormap ID: %w", err)
		}
		colormap = xproto.Colormap(colormapId)
		if err := xproto.CreateColormapChecked(conn, xproto.ColormapAllocNone, colormap, screen.Root, visual).Check(); err != nil {
			return 0, 0, 0, 0, 0, fmt.Errorf("create overlay colormap: %w", err)
		}
	}

	windowId, err := conn.NewId()
	if err != nil {
		if colormap != 0 {
			_ = xproto.FreeColormapChecked(conn, colormap).Check()
		}
		return 0, 0, 0, 0, 0, fmt.Errorf("allocate overlay window ID: %w", err)
	}
	window := xproto.Window(windowId)
	valueMask := uint32(xproto.CwOverrideRedirect | xproto.CwEventMask)
	values := []uint32{1, 0}
	if argb {
		valueMask |= xproto.CwColormap
		values = append(values, uint32(colormap))
	}
	if err := xproto.CreateWindowChecked(conn, depth, window, screen.Root,
		0, 0, screen.WidthInPixels, screen.HeightInPixels, 0,
		xproto.WindowClassInputOutput, visual, valueMask, values).Check(); err != nil {
		if colormap != 0 {
			_ = xproto.FreeColormapChecked(conn, colormap).Check()
		}
		return 0, 0, 0, 0, 0, fmt.Errorf("create overlay window: %w", err)
	}

	gcId, err := conn.NewId()
	if err != nil {
		_ = xproto.DestroyWindowChecked(conn, window).Check()
		if colormap != 0 {
			_ = xproto.FreeColormapChecked(conn, colormap).Check()
		}
		return 0, 0, 0, 0, 0, fmt.Errorf("allocate overlay GC ID: %w", err)
	}
	gc := xproto.Gcontext(gcId)
	if err := xproto.CreateGCChecked(conn, gc, xproto.Drawable(window), 0, nil).Check(); err != nil {
		_ = xproto.DestroyWindowChecked(conn, window).Check()
		if colormap != 0 {
			_ = xproto.FreeColormapChecked(conn, colormap).Check()
		}
		return 0, 0, 0, 0, 0, fmt.Errorf("create overlay GC: %w", err)
	}
	return window, gc, depth, visual, colormap, nil
}

func findOverlayVisual(screen *xproto.ScreenInfo) (byte, xproto.Visualid, bool) {
	for _, allowed := range screen.AllowedDepths {
		if allowed.Depth != 32 {
			continue
		}
		for _, visual := range allowed.Visuals {
			if visual.Class == 5 { // TrueColor
				return 32, visual.VisualId, true
			}
		}
	}
	return screen.RootDepth, screen.RootVisual, false
}

func configureOverlayWindow(conn *xgb.Conn, window xproto.Window) error {
	netWmWindowType, err := internOverlayAtom(conn, "_NET_WM_WINDOW_TYPE")
	if err == nil {
		dock, atomErr := internOverlayAtom(conn, "_NET_WM_WINDOW_TYPE_DOCK")
		if atomErr == nil {
			_ = xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, window, netWmWindowType,
				xproto.AtomAtom, 32, 1, uint32Bytes([]uint32{uint32(dock)})).Check()
		}
	}
	for _, name := range []string{"_NET_WM_STATE_ABOVE", "_NET_WM_STATE_SKIP_TASKBAR", "_NET_WM_STATE_SKIP_PAGER"} {
		state, atomErr := internOverlayAtom(conn, "_NET_WM_STATE")
		atom, atomErr2 := internOverlayAtom(conn, name)
		if atomErr == nil && atomErr2 == nil {
			_ = xproto.ChangePropertyChecked(conn, xproto.PropModeAppend, window, state,
				xproto.AtomAtom, 32, 1, uint32Bytes([]uint32{uint32(atom)})).Check()
		}
	}

	// Empty input region makes the overlay receive no pointer or keyboard input.
	_ = shape.RectanglesChecked(conn, shape.SoSet, shape.SkInput, 0, window, 0, 0, nil).Check()
	return nil
}

func internOverlayAtom(conn *xgb.Conn, name string) (xproto.Atom, error) {
	reply, err := xproto.InternAtom(conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, err
	}
	return reply.Atom, nil
}

func uint32Bytes(values []uint32) []byte {
	data := make([]byte, len(values)*4)
	for i, value := range values {
		binary.NativeEndian.PutUint32(data[i*4:], value)
	}
	return data
}

func stopAndDrainTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

func (o *linuxOverlay) renderOverlay(conn *xgb.Conn, window xproto.Window, gc xproto.Gcontext, depth byte, visual xproto.Visualid, width, height int, pix []byte, alpha byte) {
	if depth != 32 {
		o.renderFallbackShape(conn, window, gc, depth, width, height)
		return
	}
	clearLinuxPixels(pix)
	o.paintLinuxEdges(pix, width, height)
	o.paintLinuxStatusPill(pix, width, height)
	applyLinuxOverlayAlpha(pix, alpha)
	putLinuxImageTiles(conn, window, gc, depth, pix, width, height)

	rectangles := linuxOverlayShapeRectangles(width, height)
	_ = shape.RectanglesChecked(conn, shape.SoSet, shape.SkBounding, 0, window, 0, 0, rectangles).Check()
	_ = shape.RectanglesChecked(conn, shape.SoSet, shape.SkInput, 0, window, 0, 0, nil).Check()
	conn.Sync()
}

func clearLinuxPixels(pix []byte) {
	clear(pix)
}

func (o *linuxOverlay) paintLinuxEdges(pix []byte, width, height int) {
	glow := linuxGlowFadePixels
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			dist := y
			if height-1-y < dist {
				dist = height - 1 - y
			}
			if dist >= glow {
				continue
			}
			t := 1.0 - float64(dist)/float64(glow)
			pixelAlpha := t * t * (3.0 - 2.0*t)
			mix := (float64(x)/float64(max(width, 1)) + float64(y)/float64(max(height, 1))) * 0.5
			r := float64(o.baseR)*(1-mix) + float64(o.accentR)*mix
			g := float64(o.baseG)*(1-mix) + float64(o.accentG)*mix
			b := float64(o.baseB)*(1-mix) + float64(o.accentB)*mix
			idx := (y*width + x) * 4
			pix[idx] = uint8(r)
			pix[idx+1] = uint8(g)
			pix[idx+2] = uint8(b)
			pix[idx+3] = uint8(math.Min(255, pixelAlpha*255))
		}
	}
}

func (o *linuxOverlay) paintLinuxStatusPill(pix []byte, width, height int) {
	const pillW, pillH = 340, 36
	x0 := (width - pillW) / 2
	y0 := 14
	if x0 < 0 {
		x0 = 0
	}
	if y0+pillH > height {
		return
	}

	for y := y0; y < y0+pillH; y++ {
		for x := x0; x < x0+pillW; x++ {
			if x >= width {
				continue
			}
			if !linuxPillInsideRoundRect(x-x0, y-y0, pillW, pillH, 18) {
				continue
			}
			idx := (y*width + x) * 4
			pix[idx], pix[idx+1], pix[idx+2], pix[idx+3] = 17, 22, 31, 232
		}
	}
	linuxDrawPillBorder(pix, width, x0, y0, pillW, pillH, 18, o.baseR, o.baseG, o.baseB)

	dotX, dotY := x0+14, y0+13
	linuxDrawFilledCircle(pix, width, height, dotX+5, dotY+5, 5, o.baseR, o.baseG, o.baseB, 255)

	o.mu.RLock()
	label := o.label
	o.mu.RUnlock()
	if strings.TrimSpace(label) == "" {
		label = "Gemini is controlling your PC"
	}
	const maxTextX = pillW - 14
	linuxDrawText(pix, width, height, x0+32, y0+11, maxTextX, 235, 241, 250, label)
}

func linuxPillInsideRoundRect(x, y, w, h, radius int) bool {
	if x < radius && y < radius {
		dx, dy := radius-x, radius-y
		return dx*dx+dy*dy <= radius*radius
	}
	if x >= w-radius && y < radius {
		dx, dy := x-(w-radius-1), radius-y
		return dx*dx+dy*dy <= radius*radius
	}
	if x < radius && y >= h-radius {
		dx, dy := radius-x, y-(h-radius-1)
		return dx*dx+dy*dy <= radius*radius
	}
	if x >= w-radius && y >= h-radius {
		dx, dy := x-(w-radius-1), y-(h-radius-1)
		return dx*dx+dy*dy <= radius*radius
	}
	return true
}

func linuxDrawPillBorder(pix []byte, width, x0, y0, w, h, radius int, r, g, b uint8) {
	for t := 0; t < 2; t++ {
		for x := radius; x < w-radius; x++ {
			linuxSetPixel(pix, width, x0+x, y0+t, r, g, b, 255)
			linuxSetPixel(pix, width, x0+x, y0+h-1-t, r, g, b, 255)
		}
		for y := radius; y < h-radius; y++ {
			linuxSetPixel(pix, width, x0+t, y0+y, r, g, b, 255)
			linuxSetPixel(pix, width, x0+w-1-t, y0+y, r, g, b, 255)
		}
	}
}

func linuxDrawFilledCircle(pix []byte, width, height, cx, cy, radius int, r, g, b uint8, alpha byte) {
	for dy := -radius; dy <= radius; dy++ {
		for dx := -radius; dx <= radius; dx++ {
			if dx*dx+dy*dy <= radius*radius {
				linuxSetPixel(pix, width, cx+dx, cy+dy, r, g, b, alpha)
			}
		}
	}
	_ = height
}

func linuxSetPixel(pix []byte, width, x, y int, r, g, b, alpha uint8) {
	if x < 0 || y < 0 {
		return
	}
	heightFromLen := len(pix) / (4 * width)
	if x >= width || y >= heightFromLen {
		return
	}
	idx := (y*width + x) * 4
	pix[idx], pix[idx+1], pix[idx+2], pix[idx+3] = r, g, b, alpha
}

func linuxDrawText(pix []byte, width, height, x, y, maxTextX int, r, g, b uint8, text string) {
	const glyphW, glyphH = 5, 7
	cursor := x
	for _, char := range []rune(text) {
		if char == '\n' {
			break
		}
		glyph, ok := linuxBitmapGlyph(char)
		if !ok {
			glyph, _ = linuxBitmapGlyph('?')
		}
		if cursor+glyphW > x+maxTextX-32 {
			linuxDrawTextEllipsis(pix, width, height, cursor, y, r, g, b)
			break
		}
		for gy := 0; gy < glyphH; gy++ {
			for gx := 0; gx < glyphW; gx++ {
				if glyph[gy]&(1<<uint(glyphW-1-gx)) != 0 {
					linuxSetPixel(pix, width, cursor+gx, y+gy, r, g, b, 255)
				}
			}
		}
		cursor += glyphW + 2
	}
}

func linuxDrawTextEllipsis(pix []byte, width, height, x, y int, r, g, b uint8) {
	for gx := 0; gx < 9; gx += 3 {
		linuxSetPixel(pix, width, x+gx, y+6, r, g, b, 255)
	}
	_ = height
}

func linuxBitmapGlyph(char rune) ([7]byte, bool) {
	font := map[rune][7]byte{
		'A': {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
		'B': {0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
		'C': {0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E},
		'D': {0x1E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x1E},
		'E': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
		'G': {0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0E},
		'H': {0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
		'I': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x1F},
		'L': {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
		'M': {0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11},
		'N': {0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
		'O': {0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
		'P': {0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
		'R': {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
		'S': {0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E},
		'T': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
		'U': {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
		'V': {0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04},
		'W': {0x11, 0x11, 0x11, 0x15, 0x15, 0x15, 0x0A},
		'Y': {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
		'a': {0x00, 0x00, 0x0E, 0x01, 0x0F, 0x11, 0x0F},
		'b': {0x10, 0x10, 0x16, 0x19, 0x10, 0x10, 0x10},
		'c': {0x00, 0x00, 0x0E, 0x10, 0x10, 0x11, 0x0E},
		'd': {0x01, 0x01, 0x0D, 0x13, 0x11, 0x11, 0x0F},
		'e': {0x00, 0x00, 0x0E, 0x11, 0x1F, 0x10, 0x0F},
		'f': {0x06, 0x09, 0x08, 0x1C, 0x08, 0x08, 0x08},
		'g': {0x00, 0x0F, 0x11, 0x11, 0x0F, 0x01, 0x0E},
		'h': {0x10, 0x10, 0x16, 0x19, 0x11, 0x11, 0x11},
		'i': {0x04, 0x00, 0x0C, 0x04, 0x04, 0x04, 0x0E},
		'l': {0x0C, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
		'm': {0x00, 0x00, 0x1A, 0x15, 0x15, 0x15, 0x15},
		'n': {0x00, 0x00, 0x16, 0x19, 0x11, 0x11, 0x11},
		'o': {0x00, 0x00, 0x0E, 0x11, 0x11, 0x11, 0x0E},
		'p': {0x00, 0x16, 0x19, 0x11, 0x1E, 0x10, 0x10},
		'r': {0x00, 0x00, 0x16, 0x19, 0x10, 0x10, 0x10},
		's': {0x00, 0x00, 0x0E, 0x10, 0x0E, 0x01, 0x1E},
		't': {0x08, 0x08, 0x1C, 0x08, 0x08, 0x09, 0x06},
		'u': {0x00, 0x00, 0x11, 0x11, 0x11, 0x13, 0x0D},
		'v': {0x00, 0x00, 0x11, 0x11, 0x11, 0x0A, 0x04},
		'w': {0x00, 0x00, 0x11, 0x11, 0x15, 0x15, 0x0A},
		'y': {0x00, 0x11, 0x11, 0x11, 0x0F, 0x01, 0x0E},
		' ': {0, 0, 0, 0, 0, 0, 0},
		'?': {0x0E, 0x11, 0x01, 0x06, 0x04, 0x00, 0x04},
		'/': {0x01, 0x02, 0x02, 0x04, 0x08, 0x08, 0x10},
		'-': {0, 0, 0, 0x1F, 0, 0, 0},
	}
	glyph, ok := font[char]
	if !ok && char >= '0' && char <= '9' {
		patterns := [10][7]byte{
			{0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E},
			{0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E},
			{0x0E, 0x11, 0x01, 0x02, 0x04, 0x08, 0x1F},
			{0x1F, 0x02, 0x04, 0x02, 0x01, 0x11, 0x0E},
			{0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02},
			{0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
			{0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E},
			{0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
			{0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E},
			{0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C},
		}
		glyph, ok = patterns[char-'0'], true
	}
	return glyph, ok
}

func applyLinuxOverlayAlpha(pix []byte, outerAlpha byte) {
	for i := 3; i < len(pix); i += 4 {
		pix[i] = uint8(uint16(pix[i]) * uint16(outerAlpha) / 255)
	}
}

func linuxOverlayShapeRectangles(width, height int) []xproto.Rectangle {
	glow := linuxGlowFadePixels
	rectangles := []xproto.Rectangle{
		{X: 0, Y: 0, Width: uint16(width), Height: uint16(min(glow, height))},
		{X: 0, Y: int16(max(0, height-glow)), Width: uint16(width), Height: uint16(min(glow, height))},
	}
	const pillW, pillH = 340, 36
	pillX := (width - pillW) / 2
	if pillX < 0 {
		pillX = 0
	}
	if pillX+pillW <= width && pillH+14 <= height {
		rectangles = append(rectangles, xproto.Rectangle{X: int16(pillX), Y: 14, Width: pillW, Height: pillH})
	}
	return rectangles
}

func putLinuxImageTiles(conn *xgb.Conn, window xproto.Window, gc xproto.Gcontext, depth byte, source []byte, width, height int) {
	const tileSize = 240
	bytesPerPixel := 4
	tile := make([]byte, tileSize*tileSize*bytesPerPixel)
	for tileY := 0; tileY < height; tileY += tileSize {
		tileHeight := min(tileSize, height-tileY)
		for tileX := 0; tileX < width; tileX += tileSize {
			tileWidth := min(tileSize, width-tileX)
			clear(tile)
			for y := 0; y < tileHeight; y++ {
				srcStart := ((tileY+y)*width + tileX) * bytesPerPixel
				dstStart := y * tileWidth * bytesPerPixel
				copy(tile[dstStart:dstStart+tileWidth*bytesPerPixel], source[srcStart:srcStart+tileWidth*bytesPerPixel])
			}
			if err := xproto.PutImageChecked(conn, xproto.ImageFormatZPixmap, xproto.Drawable(window),
				gc, uint16(tileWidth), uint16(tileHeight), int16(tileX), int16(tileY), 0, depth,
				tile[:tileHeight*tileWidth*bytesPerPixel]).Check(); err != nil {
				log.Printf("gemini overlay: put image tile (%d,%d): %v", tileX, tileY, err)
				return
			}
		}
	}
}

func (o *linuxOverlay) linuxFallbackPixel(x, y, width, height int) (uint8, uint8, uint8) {
	glow := linuxGlowFadePixels
	dist := y
	if height-1-y < dist {
		dist = height - 1 - y
	}
	if dist >= glow {
		return 20, 20, 20
	}

	t := 1.0 - float64(dist)/float64(glow)
	pixelAlpha := t * t * (3.0 - 2.0*t)
	mix := (float64(x)/float64(max(width, 1)) + float64(y)/float64(max(height, 1))) * 0.5
	r := float64(o.baseR)*(1-mix) + float64(o.accentR)*mix
	g := float64(o.baseG)*(1-mix) + float64(o.accentG)*mix
	b := float64(o.baseB)*(1-mix) + float64(o.accentB)*mix
	const backdrop = 20.0
	return uint8(r*pixelAlpha + backdrop*(1-pixelAlpha)),
		uint8(g*pixelAlpha + backdrop*(1-pixelAlpha)),
		uint8(b*pixelAlpha + backdrop*(1-pixelAlpha))
}

func (o *linuxOverlay) renderFallbackShape(conn *xgb.Conn, window xproto.Window, gc xproto.Gcontext, depth byte, width, height int) {
	glow := linuxGlowFadePixels
	data := make([]byte, width*height*4)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			dist := y
			if height-1-y < dist {
				dist = height - 1 - y
			}
			if dist >= glow {
				continue
			}
			idx := (y*width + x) * 4
			r, g, b := o.linuxFallbackPixel(x, y, width, height)
			data[idx], data[idx+1], data[idx+2], data[idx+3] = b, g, r, 0xff
		}
	}
	o.paintLinuxStatusPill(data, width, height)
	const pillW, pillH = 340, 36
	pillX := (width - pillW) / 2
	if pillX < 0 {
		pillX = 0
	}
	if pillX+pillW <= width && 14+pillH <= height {
		for y := 14; y < 14+pillH; y++ {
			for x := pillX; x < pillX+pillW; x++ {
				idx := (y*width + x) * 4
				r, g, b := data[idx], data[idx+1], data[idx+2]
				data[idx], data[idx+1], data[idx+2] = b, g, r
			}
		}
	}
	putLinuxImageTiles(conn, window, gc, depth, data, width, height)
	rectangles := fallbackOverlayShapeRectangles(width, height, linuxGlowFadePixels)
	_ = shape.RectanglesChecked(conn, shape.SoSet, shape.SkBounding, 0, window, 0, 0, rectangles).Check()
	_ = shape.RectanglesChecked(conn, shape.SoSet, shape.SkInput, 0, window, 0, 0, nil).Check()
	conn.Sync()
}

func fallbackOverlayShapeRectangles(width, height, glow int) []xproto.Rectangle {
	if glow > height {
		glow = height
	}
	rectangles := []xproto.Rectangle{
		{X: 0, Y: 0, Width: uint16(width), Height: uint16(glow)},
		{X: 0, Y: int16(height - glow), Width: uint16(width), Height: uint16(glow)},
	}
	const pillW, pillH = 340, 36
	pillX := (width - pillW) / 2
	if pillX < 0 {
		pillX = 0
	}
	if pillX+pillW <= width && pillH+14 <= height {
		rectangles = append(rectangles, xproto.Rectangle{X: int16(pillX), Y: 14, Width: pillW, Height: pillH})
	}
	return rectangles
}

func parseLinuxHexColor(hexStr string) (uint8, uint8, uint8) {
	s := strings.TrimPrefix(strings.TrimSpace(hexStr), "#")
	if len(s) != 6 {
		return 66, 133, 244
	}
	value, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 66, 133, 244
	}
	return uint8((value >> 16) & 0xff), uint8((value >> 8) & 0xff), uint8(value & 0xff)
}
