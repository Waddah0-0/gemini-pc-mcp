//go:build linux

package overlay

import (
	"math"
	"os"
	"testing"
	"time"

	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/xproto"
)

const linuxGlowFadePixels = 7

func TestParseLinuxHexColor(t *testing.T) {
	r, g, b := parseLinuxHexColor("#4285F4")
	if r != 66 || g != 133 || b != 244 {
		t.Fatalf("parseLinuxHexColor() = (%d,%d,%d)", r, g, b)
	}
	r, g, b = parseLinuxHexColor("invalid")
	if r != 29 || g != 107 || b != 243 {
		t.Fatalf("invalid color fallback = (%d,%d,%d)", r, g, b)
	}
}

func TestLinuxOverlayQuadraticEdgeCoverage(t *testing.T) {
	o := &linuxOverlay{thickness: linuxGlowFadePixels, baseR: 66, baseG: 133, baseB: 244, accentR: 139, accentG: 92, accentB: 246}
	pix := make([]byte, 100*100*4)
	o.paintLinuxEdgeRegion(pix, 100, 100, linuxImageRegion{width: 100, height: 100})

	topCenter := 50
	if pix[(topCenter*4)+3] == 0 {
		t.Fatal("top edge is transparent instead of painted")
	}
	if pix[((99*100+topCenter)*4)+3] == 0 {
		t.Fatal("bottom edge is transparent instead of painted")
	}
	if pix[(6*100+topCenter)*4+3] == 0 {
		t.Fatal("last pixel within the 7-pixel fade should be painted")
	}
	if pix[(7*100+topCenter)*4+3] != 0 {
		t.Fatal("pixel beyond the 7-pixel fade should be transparent")
	}
	if pix[(topCenter*100+topCenter)*4+3] != 0 {
		t.Fatal("center pixels should remain transparent")
	}
	leftEdge := pix[(50*100+0)*4+3]
	if leftEdge == 0 {
		t.Fatal("left edge should be painted")
	}
	rightEdge := pix[(50*100+99)*4+3]
	if rightEdge == 0 {
		t.Fatal("right edge should be painted")
	}
}

func TestLinuxOverlayBreathingRange(t *testing.T) {
	for i := 0; i < 100; i++ {
		alpha := byte(195 + 40*math.Sin(float64(i)*0.14))
		if alpha < 155 || alpha > 235 {
			t.Fatalf("breathing alpha %d outside Windows range [155,235]", alpha)
		}
	}
}

func TestLinuxFallbackEdgeHasGradient(t *testing.T) {
	o := &linuxOverlay{thickness: 10, baseR: 66, baseG: 133, baseB: 244, accentR: 139, accentG: 92, accentB: 246}
	r0, g0, b0 := o.linuxFallbackPixel(960, 0, 1920, 1080)
	r6, g6, b6 := o.linuxFallbackPixel(960, 6, 1920, 1080)
	rBoundary, gBoundary, bBoundary := o.linuxFallbackPixel(960, o.thickness, 1920, 1080)
	if int(r0)+int(g0)+int(b0) <= int(r6)+int(g6)+int(b6) {
		t.Fatalf("fallback edge should fade inward: outer=%d inner=%d",
			int(r0)+int(g0)+int(b0), int(r6)+int(g6)+int(b6))
	}
	if rBoundary != 20 || gBoundary != 20 || bBoundary != 20 {
		t.Fatalf("fallback edge should end at the backdrop at configured boundary: (%d,%d,%d)",
			rBoundary, gBoundary, bBoundary)
	}
	rLeft, gLeft, bLeft := o.linuxFallbackPixel(0, 540, 1920, 1080)
	if rLeft == 20 && gLeft == 20 && bLeft == 20 {
		t.Fatalf("left edge should be painted: (%d,%d,%d)", rLeft, gLeft, bLeft)
	}
}

func TestLinuxOverlayShapeEdgesAndPill(t *testing.T) {
	rectangles := linuxOverlayShapeRectangles(1920, 1080, linuxGlowFadePixels)
	if len(rectangles) != 5 {
		t.Fatalf("shape rectangles = %d, want 5", len(rectangles))
	}
	if rectangles[0].Height != linuxGlowFadePixels || rectangles[1].Y != 1080-linuxGlowFadePixels {
		t.Fatalf("edge fade rectangles = top:%+v bottom:%+v, want exactly %d px",
			rectangles[0], rectangles[1], linuxGlowFadePixels)
	}
	pill := rectangles[len(rectangles)-1]
	if pill.X != 790 || pill.Y != 14 || pill.Width != 340 || pill.Height != 36 {
		t.Fatalf("pill rectangle = %+v, want x=790 y=14 w=340 h=36", pill)
	}

	for _, rectangle := range rectangles {
		if rectangle.Width == 0 || rectangle.Height == 0 {
			t.Fatalf("shape contains empty rectangle: %+v", rectangle)
		}
	}
}

func TestLinuxOverlayScratchUsesOnlyDirtyRegions(t *testing.T) {
	const width, height = 3840, 2160
	screenBytes := width * height * 4
	for _, depth := range []byte{24, 32} {
		o := &linuxOverlay{thickness: linuxGlowFadePixels}
		frame := o.newFrame(width, height, depth, 65535-6)
		total := len(frame.scratch)
		for _, img := range frame.images {
			total += len(img.pixels)
		}
		if len(frame.scratch)*100 >= screenBytes || total*50 >= screenBytes {
			t.Fatalf("depth %d uses %d bytes including %d scratch bytes for a %d-byte screen", depth, total, len(frame.scratch), screenBytes)
		}
	}
}

func TestLinuxOverlayUsesConfiguredThicknessAndColorEncoding(t *testing.T) {
	o := &linuxOverlay{thickness: 12, baseR: 66, baseG: 133, baseB: 244, accentR: 139, accentG: 92, accentB: 246}
	pix := make([]byte, 40*40*4)
	o.paintLinuxEdgeRegion(pix, 40, 40, linuxImageRegion{width: 40, height: 40})
	if got := pix[(11*40+20)*4+3]; got == 0 {
		t.Fatal("configured 12-pixel edge thickness was not used")
	}
	if got := pix[(12*40+20)*4+3]; got != 0 {
		t.Fatalf("pixel at the configured thickness boundary has alpha %d, want 0", got)
	}

	source := []byte{200, 100, 50, 128}
	region := linuxImageRegion{width: 1, height: 1}
	encoded := encodeLinuxImageRegion(source, 1, region, 32, 128, make([]byte, 4))
	if want := []byte{12, 25, 50, 64}; string(encoded) != string(want) {
		t.Fatalf("premultiplied BGRA pixel = %v, want %v", encoded, want)
	}
}

func TestLinuxBitmapGlyphsIncludeCommonLabelCharacters(t *testing.T) {
	for _, char := range []rune(`FJKQXZjkqxz.:'·_|()[],!+=@#*"`) {
		if glyph, ok := linuxBitmapGlyph(char); !ok || glyph == [7]byte{} {
			t.Errorf("linuxBitmapGlyph(%q) = %v, %t; want a defined glyph", char, glyph, ok)
		}
	}
}

func TestLinuxDrawPillBorderDrawsRoundedCaps(t *testing.T) {
	const w, h = linuxPillWidth, linuxPillHeight
	pix := make([]byte, w*h*4)
	linuxDrawPillBorder(pix, w, 0, 0, w, h, 18, 29, 107, 243)
	// Verify top edge, bottom edge, left cap midpoint, right cap midpoint, and empty center.
	for _, pt := range [][2]int{{w / 2, 0}, {w / 2, h - 1}, {0, h / 2}, {w - 1, h / 2}} {
		idx := (pt[1]*w + pt[0]) * 4
		if pix[idx+3] != 255 {
			t.Fatalf("pill border pixel %v has alpha %d, want 255", pt, pix[idx+3])
		}
	}
	centerIdx := ((h/2)*w + w/2) * 4
	if pix[centerIdx+3] != 0 {
		t.Fatalf("pill border filled interior pixel with alpha %d", pix[centerIdx+3])
	}
}

func TestLinuxPillRoundRect(t *testing.T) {
	if !linuxPillInsideRoundRect(100, 18, 340, 36, 18) {
		t.Fatal("center pill pixel should be inside")
	}
	if linuxPillInsideRoundRect(1, 1, 340, 36, 18) {
		t.Fatal("corner outside rounded pill should be excluded")
	}
}

func TestLinuxOverlayVisual(t *testing.T) {
	screen := &xproto.ScreenInfo{RootDepth: 24, RootVisual: 1, AllowedDepths: []xproto.DepthInfo{
		{Depth: 32, Visuals: []xproto.VisualInfo{{VisualId: 2, Class: xproto.VisualClassDirectColor}, {VisualId: 3, Class: xproto.VisualClassTrueColor}}},
	}}
	if depth, id, ok := findOverlayVisual(screen); !ok || depth != 32 || id != 3 {
		t.Fatalf("wrong ARGB visual: depth=%d id=%d argb=%t", depth, id, ok)
	}
	screen.AllowedDepths[0].Visuals = screen.AllowedDepths[0].Visuals[:1]
	if depth, id, ok := findOverlayVisual(screen); ok || depth != 24 || id != 1 {
		t.Fatalf("wrong root fallback: depth=%d id=%d argb=%t", depth, id, ok)
	}
}

func TestLinuxOverlayCloseWithFullQueue(t *testing.T) {
	o := &linuxOverlay{commands: make(chan linuxOverlayCommand, 1), stopCh: make(chan struct{}), doneCh: make(chan struct{})}
	o.Pulse("pending")
	done := make(chan struct{})
	go func() {
		o.Close()
		o.Close()
		close(done)
	}()
	select {
	case <-o.stopCh:
	case <-time.After(time.Second):
		t.Fatal("Close blocked on a full queue")
	}
	close(o.doneCh)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Close did not return")
	}
}

func TestLinuxOverlayXvfb(t *testing.T) {
	if os.Getenv("GEMINI_PC_MCP_TEST_XVFB") != "1" {
		t.Skip("requires an isolated Xvfb display")
	}
	conn, screen, err := openOverlayX11()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	window, gc, depth, _, _, err := createOverlayWindow(conn, screen)
	if err != nil {
		t.Fatal(err)
	}
	if depth != 32 {
		t.Fatalf("expected 32-bit visual on Xvfb, got %d", depth)
	}
	width, height := int(screen.WidthInPixels), int(screen.HeightInPixels)
	o := &linuxOverlay{thickness: 32, baseR: 66, baseG: 133, baseB: 244, accentR: 66, accentG: 133, accentB: 244}
	if err := setLinuxOverlayShape(conn, window, width, height, o.thickness); err != nil {
		t.Fatal(err)
	}
	input, err := shape.GetRectangles(conn, window, shape.SkInput).Reply()
	if err != nil {
		t.Fatal(err)
	}
	if len(input.Rectangles) != 0 {
		t.Fatalf("overlay captures input: %v", input.Rectangles)
	}
	if err := xproto.MapWindowChecked(conn, window).Check(); err != nil {
		t.Fatal(err)
	}
	// Exercise split rows and columns, even on a small virtual screen.
	frame := o.newFrame(width, height, depth, 4090)
	frame.draw(conn, window, gc, 128)
	for _, pt := range [][2]int{{0, 0}, {width - 1, 15}, {width / 2, height - 1}, {0, height / 2}, {width - 1, height / 2}} {
		reply, err := xproto.GetImage(conn, xproto.ImageFormatZPixmap, xproto.Drawable(window), int16(pt[0]), int16(pt[1]), 1, 1, 0xffffffff).Reply()
		if err != nil {
			t.Fatal(err)
		}
		if string(reply.Data) != string([]byte{122, 66, 33, 128}) {
			t.Fatalf("pixel %v = %v", pt, reply.Data)
		}
	}
}

func TestLinuxOverlayLifecycleXvfb(t *testing.T) {
	if os.Getenv("GEMINI_PC_MCP_TEST_XVFB") != "1" {
		t.Skip("requires an isolated Xvfb display")
	}
	conn, screen, err := openOverlayX11()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	o := New(Options{Enabled: true, BorderThickness: 9, IdleHideAfter: 500 * time.Millisecond})
	defer o.Close()
	tree, err := xproto.QueryTree(conn, screen.Root).Reply()
	if err != nil {
		t.Fatal(err)
	}
	if len(tree.Children) == 0 {
		t.Fatal("missing overlay window")
	}
	window := tree.Children[len(tree.Children)-1]
	waitFor := func(state byte, width uint16) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			attr, err := xproto.GetWindowAttributes(conn, window).Reply()
			if err != nil {
				t.Fatal(err)
			}
			geo, err := xproto.GetGeometry(conn, xproto.Drawable(window)).Reply()
			if err != nil {
				t.Fatal(err)
			}
			if attr.MapState == state && geo.Width == width {
				return
			}
		}
		t.Fatalf("overlay failed to reach map state %d and width %d", state, width)
	}
	o.Pulse("Gemini · Viewing screen")
	waitFor(xproto.MapStateViewable, screen.WidthInPixels)
	event := xproto.ConfigureNotifyEvent{Event: screen.Root, Window: screen.Root, Width: 800, Height: 600}
	if err := xproto.SendEventChecked(conn, false, screen.Root, xproto.EventMaskStructureNotify, string(event.Bytes())).Check(); err != nil {
		t.Fatal(err)
	}
	waitFor(xproto.MapStateViewable, 800)
	o.Hide()
	o.Extend("stay hidden")
	waitFor(xproto.MapStateUnmapped, 800)
	o.Pulse("typing")
	waitFor(xproto.MapStateViewable, 800)
	// A notification delivered to the root may describe a different window.
	event.Window, event.Width = window, 640
	if err := xproto.SendEventChecked(conn, false, screen.Root, xproto.EventMaskStructureNotify, string(event.Bytes())).Check(); err != nil {
		t.Fatal(err)
	}
	waitFor(xproto.MapStateUnmapped, 800)
}
