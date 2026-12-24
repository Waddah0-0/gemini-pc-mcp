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

const (
	linuxPillWidth  = 340
	linuxPillHeight = 36
)

type linuxOverlayCommand struct {
	kind  uint8
	label string
}

type linuxImageRegion struct {
	x, y, width, height int
	pill                bool
}

type linuxOverlay struct {
	thickness int
	idleAfter time.Duration
	baseR     uint8
	baseG     uint8
	baseB     uint8
	accentR   uint8
	accentG   uint8
	accentB   uint8

	// Only the event loop accesses the label.
	label string

	commands  chan linuxOverlayCommand
	stopCh    chan struct{}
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
		thickness: thickness,
		idleAfter: idle,
		baseR:     r,
		baseG:     g,
		baseB:     b,
		accentR:   139,
		accentG:   92,
		accentB:   246,
		label:     "AI is controlling your PC",
		commands:  make(chan linuxOverlayCommand, 32),
		stopCh:    make(chan struct{}),
		readyCh:   make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	go ov.run()
	<-ov.readyCh
	return ov
}

func (o *linuxOverlay) Pulse(label string) {
	if strings.TrimSpace(label) == "" {
		label = "AI is controlling your PC"
	}
	o.send(linuxOverlayCommand{kind: 1, label: label})
}

func (o *linuxOverlay) Extend(label string) {
	if strings.TrimSpace(label) == "" {
		label = "AI is controlling your PC"
	}
	o.send(linuxOverlayCommand{kind: 2, label: label})
}

func (o *linuxOverlay) Hide() {
	o.send(linuxOverlayCommand{kind: 3})
}

func (o *linuxOverlay) Close() error {
	o.closeOnce.Do(func() {
		close(o.stopCh)
	})
	<-o.doneCh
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
	eventsDone := make(chan struct{})
	eventsStarted := false
	defer func() {
		if eventsStarted {
			<-eventsDone
		}
	}()
	defer conn.Close()

	width, height := int(screen.WidthInPixels), int(screen.HeightInPixels)
	window, gc, depth, _, colormap, err := createOverlayWindow(conn, screen)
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

	configureOverlayWindow(conn, window)
	if err := xproto.ChangeWindowAttributesChecked(conn, screen.Root, xproto.CwEventMask,
		[]uint32{xproto.EventMaskStructureNotify}).Check(); err != nil {
		log.Printf("gemini overlay: watch root geometry: %v", err)
	}
	// X11 measures the maximum request size in four-byte units. PutImage
	// needs six units for its header and one per 32-bit pixel.
	maxPixels := int(xproto.Setup(conn).MaximumRequestLength) - 6
	if maxPixels <= 0 {
		log.Printf("gemini overlay: X11 request limit too small for a single PutImage pixel")
		close(o.readyCh)
		return
	}

	resizes := make(chan xproto.ConfigureNotifyEvent, 1)
	eventsStarted = true
	go func() {
		defer close(eventsDone)
		watchOverlayEvents(conn, screen.Root, resizes)
	}()
	frame := o.newFrame(width, height, depth, maxPixels)
	if err := setLinuxOverlayShape(conn, window, width, height, o.thickness); err != nil {
		log.Printf("gemini overlay: shape: %v", err)
		close(o.readyCh)
		return
	}
	close(o.readyCh)

	var idle *time.Timer
	var idleCh, pulseCh <-chan time.Time
	var pulse *time.Ticker
	var phase float64
	hide := func() {
		if pulse == nil {
			return
		}
		pulse.Stop()
		idle.Stop()
		pulse, pulseCh, idleCh = nil, nil, nil
		xproto.UnmapWindow(conn, window)
	}
	defer hide()
	for {
		select {
		case <-o.stopCh:
			return
		case size, ok := <-resizes:
			if !ok {
				return
			}
			if size.Width == 0 || size.Height == 0 {
				continue
			}
			if width == int(size.Width) && height == int(size.Height) {
				continue
			}
			width, height = int(size.Width), int(size.Height)
			if err := xproto.ConfigureWindowChecked(conn, window,
				xproto.ConfigWindowWidth|xproto.ConfigWindowHeight, []uint32{uint32(width), uint32(height)}).Check(); err != nil {
				log.Printf("gemini overlay: resize: %v", err)
				return
			}
			if err := setLinuxOverlayShape(conn, window, width, height, o.thickness); err != nil {
				log.Printf("gemini overlay: resize shape: %v", err)
				return
			}
			frame = o.newFrame(width, height, depth, maxPixels)
			if pulse != nil {
				frame.draw(conn, window, gc, 220)
			}
		case cmd := <-o.commands:
			switch cmd.kind {
			case 1, 2:
				if cmd.kind == 2 && pulse == nil {
					continue
				}
				redraw := pulse == nil || cmd.label != o.label
				if cmd.label != o.label {
					o.label = cmd.label
					o.updatePill(frame)
				}
				if pulse == nil {
					xproto.MapWindow(conn, window)
					pulse = time.NewTicker(60 * time.Millisecond)
					pulseCh = pulse.C
				}
				if redraw {
					frame.draw(conn, window, gc, 220)
				}
				if idle == nil {
					idle = time.NewTimer(o.idleAfter)
				} else {
					idle.Reset(o.idleAfter)
				}
				idleCh = idle.C
			case 3:
				hide()
			}
		case <-pulseCh:
			phase += 0.14
			frame.drawRegions(conn, window, gc, byte(195+40*math.Sin(phase)), false)
		case <-idleCh:
			hide()
		}
	}
}

// Drain asynchronous X errors as well as root resize events. WaitForEvent
// blocks without polling and returns when the connection closes.
func watchOverlayEvents(conn *xgb.Conn, root xproto.Window, resizes chan xproto.ConfigureNotifyEvent) {
	defer close(resizes)
	for {
		event, err := conn.WaitForEvent()
		if err != nil {
			log.Printf("gemini overlay: X11: %v", err)
			continue
		}
		if event == nil {
			return
		}
		if size, ok := event.(xproto.ConfigureNotifyEvent); ok && size.Window == root {
			select {
			case resizes <- size:
			default:
				// Coalesce resize bursts without blocking X11 error delivery.
				select {
				case <-resizes:
				default:
				}
				resizes <- size
			}
		}
	}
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
		valueMask |= xproto.CwBackPixel | xproto.CwBorderPixel | xproto.CwColormap
		values = []uint32{0, 0, 1, 0, uint32(colormap)}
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
			if visual.Class == xproto.VisualClassTrueColor {
				return 32, visual.VisualId, true
			}
		}
	}
	return screen.RootDepth, screen.RootVisual, false
}

func configureOverlayWindow(conn *xgb.Conn, window xproto.Window) {
	names := []string{
		"_NET_WM_WINDOW_TYPE",
		"_NET_WM_WINDOW_TYPE_DOCK",
		"_NET_WM_STATE",
		"_NET_WM_STATE_ABOVE",
		"_NET_WM_STATE_SKIP_TASKBAR",
		"_NET_WM_STATE_SKIP_PAGER",
	}
	cookies := make([]xproto.InternAtomCookie, len(names))
	for i, name := range names {
		cookies[i] = xproto.InternAtom(conn, false, uint16(len(name)), name)
	}
	atoms := make([]xproto.Atom, len(names))
	ok := make([]bool, len(names))
	for i, cookie := range cookies {
		if reply, err := cookie.Reply(); err == nil {
			atoms[i] = reply.Atom
			ok[i] = true
		}
	}
	if ok[0] && ok[1] {
		_ = xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, window, atoms[0],
			xproto.AtomAtom, 32, 1, uint32Bytes([]uint32{uint32(atoms[1])})).Check()
	}
	if ok[2] {
		states := make([]uint32, 0, 3)
		for i := 3; i < len(atoms); i++ {
			if ok[i] {
				states = append(states, uint32(atoms[i]))
			}
		}
		if len(states) > 0 {
			_ = xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, window, atoms[2],
				xproto.AtomAtom, 32, uint32(len(states)), uint32Bytes(states)).Check()
		}
	}
}

func uint32Bytes(values []uint32) []byte {
	data := make([]byte, len(values)*4)
	for i, value := range values {
		binary.LittleEndian.PutUint32(data[i*4:], value)
	}
	return data
}

type linuxOverlayImage struct {
	linuxImageRegion
	pixels []byte
}

type linuxOverlayFrame struct {
	images    []linuxOverlayImage
	depth     byte
	maxPixels int
	scratch   []byte
}

// Gradients change only on resize. Keep the source pixels for the strips and
// pill, and reuse a single request-sized buffer for the breathing animation.
func (o *linuxOverlay) newFrame(width, height int, depth byte, maxPixels int) *linuxOverlayFrame {
	frame := &linuxOverlayFrame{depth: depth, maxPixels: maxPixels}
	largest := 0
	for _, region := range linuxOverlayImageRegions(width, height, o.thickness) {
		n := region.width * region.height
		largest = max(largest, n)
		pixels := make([]byte, n*4)
		if region.pill {
			o.paintLinuxStatusPill(pixels, region.width, region.height, 0, 0)
		} else if depth == 32 {
			o.paintLinuxEdgeRegion(pixels, width, height, region)
		} else {
			o.paintLinuxFallbackEdgeRegion(pixels, width, height, region)
		}
		frame.images = append(frame.images, linuxOverlayImage{region, pixels})
	}
	frame.scratch = make([]byte, 4*min(largest, maxPixels))
	return frame
}

func (o *linuxOverlay) updatePill(frame *linuxOverlayFrame) {
	for _, img := range frame.images {
		if img.pill {
			clear(img.pixels)
			o.paintLinuxStatusPill(img.pixels, img.width, img.height, 0, 0)
		}
	}
}

func (frame *linuxOverlayFrame) draw(conn *xgb.Conn, window xproto.Window, gc xproto.Gcontext, alpha byte) {
	frame.drawRegions(conn, window, gc, alpha, true)
}

func (frame *linuxOverlayFrame) drawRegions(conn *xgb.Conn, window xproto.Window, gc xproto.Gcontext, alpha byte, includePill bool) {
	for _, img := range frame.images {
		if img.pill && !includePill {
			continue
		}
		tileWidth := min(img.width, frame.maxPixels)
		tileHeight := frame.maxPixels / tileWidth
		for y := 0; y < img.height; y += tileHeight {
			for x := 0; x < img.width; x += tileWidth {
				tile := linuxImageRegion{x: x, y: y, width: min(tileWidth, img.width-x), height: min(tileHeight, img.height-y)}
				data := encodeLinuxImageRegion(img.pixels, img.width, tile, frame.depth, alpha, frame.scratch)
				// XGB copies data into the request before returning.
				xproto.PutImage(conn, xproto.ImageFormatZPixmap, xproto.Drawable(window), gc,
					uint16(tile.width), uint16(tile.height), int16(img.x+x), int16(img.y+y), 0, frame.depth, data)
			}
		}
	}
}

func linuxOverlayImageRegions(width, height, thickness int) []linuxImageRegion {
	glowX, glowY := min(thickness, width), min(thickness, height)
	if glowX <= 0 || glowY <= 0 {
		return nil
	}
	regions := []linuxImageRegion{
		{x: 0, y: 0, width: width, height: glowY},
	}
	if height > glowY {
		regions = append(regions,
			linuxImageRegion{x: 0, y: height - glowY, width: width, height: glowY})
	}
	if height > 2*glowY {
		regions = append(regions,
			linuxImageRegion{x: 0, y: glowY, width: glowX, height: height - 2*glowY},
			linuxImageRegion{x: width - glowX, y: glowY, width: glowX, height: height - 2*glowY})
	}
	pillX, pillY := (width-linuxPillWidth)/2, max(14, glowY)
	if width >= linuxPillWidth && pillY+linuxPillHeight <= height {
		regions = append(regions, linuxImageRegion{x: pillX, y: pillY, width: linuxPillWidth, height: linuxPillHeight, pill: true})
	}
	return regions
}

func setLinuxPixel(pix []byte, width, x, y int, r, g, b, alpha uint8) {
	if width <= 0 || x < 0 || y < 0 {
		return
	}
	height := len(pix) / (4 * width)
	if x >= width || y >= height {
		return
	}
	idx := (y*width + x) * 4
	pix[idx], pix[idx+1], pix[idx+2], pix[idx+3] = r, g, b, alpha
}

func (o *linuxOverlay) paintLinuxEdgePixel(pix []byte, targetWidth, screenWidth, screenHeight, x, y, localX, localY, dist int) {
	glow := o.thickness
	if dist >= glow {
		return
	}
	t := 1.0 - float64(dist)/float64(glow)
	pixelAlpha := t * t * (3.0 - 2.0*t)
	mix := (float64(x)/float64(max(screenWidth, 1)) + float64(y)/float64(max(screenHeight, 1))) * 0.5
	r := float64(o.baseR)*(1-mix) + float64(o.accentR)*mix
	g := float64(o.baseG)*(1-mix) + float64(o.accentG)*mix
	b := float64(o.baseB)*(1-mix) + float64(o.accentB)*mix
	setLinuxPixel(pix, targetWidth, localX, localY, uint8(r), uint8(g), uint8(b), uint8(math.Min(255, pixelAlpha*255)))
}

func (o *linuxOverlay) paintLinuxEdgeRegion(pix []byte, screenWidth, screenHeight int, region linuxImageRegion) {
	for y := 0; y < region.height; y++ {
		for x := 0; x < region.width; x++ {
			globalX, globalY := region.x+x, region.y+y
			dist := min(min(globalX, screenWidth-1-globalX), min(globalY, screenHeight-1-globalY))
			o.paintLinuxEdgePixel(pix, region.width, screenWidth, screenHeight, globalX, globalY, x, y, dist)
		}
	}
}

func (o *linuxOverlay) paintLinuxFallbackEdgeRegion(pix []byte, screenWidth, screenHeight int, region linuxImageRegion) {
	for y := 0; y < region.height; y++ {
		for x := 0; x < region.width; x++ {
			globalX, globalY := region.x+x, region.y+y
			r, g, b := o.linuxFallbackPixel(globalX, globalY, screenWidth, screenHeight)
			setLinuxPixel(pix, region.width, x, y, r, g, b, 255)
		}
	}
}

func (o *linuxOverlay) paintLinuxStatusPill(pix []byte, width, height, x0, y0 int) {
	const pillW, pillH = linuxPillWidth, linuxPillHeight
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
			setLinuxPixel(pix, width, x, y, 17, 22, 31, 232)
		}
	}
	linuxDrawPillBorder(pix, width, x0, y0, pillW, pillH, 18, o.baseR, o.baseG, o.baseB)

	dotX, dotY := x0+14, y0+13
	linuxDrawFilledCircle(pix, width, dotX+5, dotY+5, 5, o.baseR, o.baseG, o.baseB, 255)

	label := o.label
	if strings.TrimSpace(label) == "" {
		label = "AI is controlling your PC"
	}
	const maxTextX = pillW - 14
	linuxDrawText(pix, width, x0+32, y0+11, maxTextX, 235, 241, 250, label)
}

func linuxPillInsideRoundRect(x, y, w, h, radius int) bool {
	if x < 0 || y < 0 || x >= w || y >= h {
		return false
	}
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
	const border = 2
	innerW, innerH, innerR := w-2*border, h-2*border, max(0, radius-border)
	for py := 0; py < h; py++ {
		for px := 0; px < w; px++ {
			if !linuxPillInsideRoundRect(px, py, w, h, radius) {
				continue
			}
			if linuxPillInsideRoundRect(px-border, py-border, innerW, innerH, innerR) {
				continue
			}
			setLinuxPixel(pix, width, x0+px, y0+py, r, g, b, 255)
		}
	}
}

func linuxDrawFilledCircle(pix []byte, width, cx, cy, radius int, r, g, b uint8, alpha byte) {
	for dy := -radius; dy <= radius; dy++ {
		for dx := -radius; dx <= radius; dx++ {
			if dx*dx+dy*dy <= radius*radius {
				setLinuxPixel(pix, width, cx+dx, cy+dy, r, g, b, alpha)
			}
		}
	}
}

func linuxDrawText(pix []byte, width, x, y, maxTextX int, r, g, b uint8, text string) {
	const glyphW, glyphH = 5, 7
	cursor := x
	for _, char := range text {
		if char == '\n' {
			break
		}
		glyph, ok := linuxBitmapGlyph(char)
		if !ok {
			glyph, _ = linuxBitmapGlyph('?')
		}
		if cursor+glyphW > x+maxTextX-32 {
			linuxDrawTextEllipsis(pix, width, cursor, y, r, g, b)
			break
		}
		for gy := 0; gy < glyphH; gy++ {
			for gx := 0; gx < glyphW; gx++ {
				if glyph[gy]&(1<<uint(glyphW-1-gx)) != 0 {
					setLinuxPixel(pix, width, cursor+gx, y+gy, r, g, b, 255)
				}
			}
		}
		cursor += glyphW + 2
	}
}

func linuxDrawTextEllipsis(pix []byte, width, x, y int, r, g, b uint8) {
	for gx := 0; gx < 9; gx += 3 {
		setLinuxPixel(pix, width, x+gx, y+6, r, g, b, 255)
	}
}

var linuxBitmapFont = map[rune][7]byte{
	'A':  {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'B':  {0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
	'C':  {0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E},
	'D':  {0x1E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x1E},
	'E':  {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
	'F':  {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
	'G':  {0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0E},
	'H':  {0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'I':  {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x1F},
	'J':  {0x01, 0x01, 0x01, 0x01, 0x11, 0x11, 0x0E},
	'K':  {0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11},
	'L':  {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
	'M':  {0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11},
	'N':  {0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
	'O':  {0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'P':  {0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
	'Q':  {0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D},
	'R':  {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
	'S':  {0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E},
	'T':  {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'U':  {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'V':  {0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04},
	'W':  {0x11, 0x11, 0x11, 0x15, 0x15, 0x15, 0x0A},
	'X':  {0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11},
	'Y':  {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
	'Z':  {0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F},
	'a':  {0x00, 0x00, 0x0E, 0x01, 0x0F, 0x11, 0x0F},
	'b':  {0x10, 0x10, 0x16, 0x19, 0x10, 0x10, 0x10},
	'c':  {0x00, 0x00, 0x0E, 0x10, 0x10, 0x11, 0x0E},
	'd':  {0x01, 0x01, 0x0D, 0x13, 0x11, 0x11, 0x0F},
	'e':  {0x00, 0x00, 0x0E, 0x11, 0x1F, 0x10, 0x0F},
	'f':  {0x06, 0x09, 0x08, 0x1C, 0x08, 0x08, 0x08},
	'g':  {0x00, 0x0F, 0x11, 0x11, 0x0F, 0x01, 0x0E},
	'h':  {0x10, 0x10, 0x16, 0x19, 0x11, 0x11, 0x11},
	'i':  {0x04, 0x00, 0x0C, 0x04, 0x04, 0x04, 0x0E},
	'j':  {0x02, 0x00, 0x06, 0x02, 0x02, 0x12, 0x0C},
	'k':  {0x10, 0x10, 0x12, 0x14, 0x18, 0x14, 0x12},
	'l':  {0x0C, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'm':  {0x00, 0x00, 0x1A, 0x15, 0x15, 0x15, 0x15},
	'n':  {0x00, 0x00, 0x16, 0x19, 0x11, 0x11, 0x11},
	'o':  {0x00, 0x00, 0x0E, 0x11, 0x11, 0x11, 0x0E},
	'p':  {0x00, 0x16, 0x19, 0x11, 0x1E, 0x10, 0x10},
	'q':  {0x00, 0x0D, 0x13, 0x11, 0x0F, 0x01, 0x01},
	'r':  {0x00, 0x00, 0x16, 0x19, 0x10, 0x10, 0x10},
	's':  {0x00, 0x00, 0x0E, 0x10, 0x0E, 0x01, 0x1E},
	't':  {0x08, 0x08, 0x1C, 0x08, 0x08, 0x09, 0x06},
	'u':  {0x00, 0x00, 0x11, 0x11, 0x11, 0x13, 0x0D},
	'v':  {0x00, 0x00, 0x11, 0x11, 0x11, 0x0A, 0x04},
	'w':  {0x00, 0x00, 0x11, 0x11, 0x15, 0x15, 0x0A},
	'x':  {0x00, 0x00, 0x11, 0x0A, 0x04, 0x0A, 0x11},
	'y':  {0x00, 0x11, 0x11, 0x11, 0x0F, 0x01, 0x0E},
	'z':  {0x00, 0x00, 0x1F, 0x02, 0x04, 0x08, 0x1F},
	' ':  {0, 0, 0, 0, 0, 0, 0},
	'?':  {0x0E, 0x11, 0x01, 0x06, 0x04, 0x00, 0x04},
	'/':  {0x01, 0x02, 0x02, 0x04, 0x08, 0x08, 0x10},
	'-':  {0, 0, 0, 0x1F, 0, 0, 0},
	'.':  {0, 0, 0, 0, 0x0C, 0x0C, 0},
	':':  {0, 0x0C, 0x0C, 0, 0x0C, 0x0C, 0},
	'\'': {0x0C, 0x0C, 0x04, 0, 0, 0, 0},
	'·':  {0, 0, 0, 0x04, 0, 0, 0},
	'_':  {0, 0, 0, 0, 0, 0, 0x1F},
	'|':  {0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'(':  {0x02, 0x04, 0x08, 0x08, 0x08, 0x04, 0x02},
	')':  {0x08, 0x04, 0x02, 0x02, 0x02, 0x04, 0x08},
	'[':  {0x0E, 0x08, 0x08, 0x08, 0x08, 0x08, 0x0E},
	']':  {0x0E, 0x02, 0x02, 0x02, 0x02, 0x02, 0x0E},
	',':  {0, 0, 0, 0, 0x04, 0x04, 0x08},
	'!':  {0x04, 0x04, 0x04, 0x04, 0x04, 0, 0x04},
	'+':  {0, 0x04, 0x04, 0x1F, 0x04, 0x04, 0},
	'=':  {0, 0, 0x1F, 0, 0x1F, 0, 0},
	'@':  {0x0E, 0x11, 0x17, 0x15, 0x17, 0x10, 0x0E},
	'#':  {0x0A, 0x0A, 0x1F, 0x0A, 0x1F, 0x0A, 0x0A},
	'*':  {0, 0x0A, 0x04, 0x1F, 0x04, 0x0A, 0},
	'"':  {0x0A, 0x0A, 0x0A, 0, 0, 0, 0},
}

var linuxBitmapDigits = [10][7]byte{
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

func linuxBitmapGlyph(char rune) ([7]byte, bool) {
	glyph, ok := linuxBitmapFont[char]
	if !ok && char >= '0' && char <= '9' {
		glyph, ok = linuxBitmapDigits[char-'0'], true
	}
	return glyph, ok
}

func linuxOverlayShapeRectangles(width, height, thickness int) []xproto.Rectangle {
	rectangles := make([]xproto.Rectangle, 0, 5)
	for _, region := range linuxOverlayImageRegions(width, height, thickness) {
		rectangles = append(rectangles, xproto.Rectangle{
			X: int16(region.x), Y: int16(region.y), Width: uint16(region.width), Height: uint16(region.height),
		})
	}
	return rectangles
}

func setLinuxOverlayShape(conn *xgb.Conn, window xproto.Window, width, height, thickness int) error {
	rectangles := linuxOverlayShapeRectangles(width, height, thickness)
	if err := shape.RectanglesChecked(conn, shape.SoSet, shape.SkBounding, 0, window, 0, 0, rectangles).Check(); err != nil {
		return err
	}
	return shape.RectanglesChecked(conn, shape.SoSet, shape.SkInput, 0, window, 0, 0, nil).Check()
}

func encodeLinuxImageRegion(source []byte, width int, region linuxImageRegion, depth byte, outerAlpha byte, scratch []byte) []byte {
	rowBytes := region.width * 4
	data := scratch[:rowBytes*region.height]
	for y := 0; y < region.height; y++ {
		srcOffset := ((region.y+y)*width + region.x) * 4
		dstOffset := y * rowBytes
		for x := 0; x < region.width; x++ {
			src := srcOffset + x*4
			dst := dstOffset + x*4
			r, g, b, a := source[src], source[src+1], source[src+2], source[src+3]
			// A 24-bit window has no alpha channel. Pulse its brightness instead.
			gain := outerAlpha
			if depth == 32 {
				a = uint8(uint16(a) * uint16(outerAlpha) / 255)
				gain = a
			}
			r = uint8(uint16(r) * uint16(gain) / 255)
			g = uint8(uint16(g) * uint16(gain) / 255)
			b = uint8(uint16(b) * uint16(gain) / 255)
			data[dst], data[dst+1], data[dst+2], data[dst+3] = b, g, r, a
		}
	}
	return data
}

func (o *linuxOverlay) linuxFallbackPixel(x, y, width, height int) (uint8, uint8, uint8) {
	glow := o.thickness
	dist := min(min(x, width-1-x), min(y, height-1-y))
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

func parseLinuxHexColor(hexStr string) (uint8, uint8, uint8) {
	s := strings.TrimPrefix(strings.TrimSpace(hexStr), "#")
	if len(s) != 6 {
		return 29, 107, 243
	}
	value, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 29, 107, 243
	}
	return uint8((value >> 16) & 0xff), uint8((value >> 8) & 0xff), uint8(value & 0xff)
}
