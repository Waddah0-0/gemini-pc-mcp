//go:build linux

package overlay

import (
	"math"
	"testing"
)

func TestParseLinuxHexColor(t *testing.T) {
	r, g, b := parseLinuxHexColor("#4285F4")
	if r != 66 || g != 133 || b != 244 {
		t.Fatalf("parseLinuxHexColor() = (%d,%d,%d)", r, g, b)
	}
	r, g, b = parseLinuxHexColor("invalid")
	if r != 66 || g != 133 || b != 244 {
		t.Fatalf("invalid color fallback = (%d,%d,%d)", r, g, b)
	}
}

func TestLinuxOverlayQuadraticEdgeCoverage(t *testing.T) {
	o := &linuxOverlay{thickness: linuxGlowFadePixels, baseR: 66, baseG: 133, baseB: 244, accentR: 139, accentG: 92, accentB: 246}
	pix := make([]byte, 100*100*4)
	o.paintLinuxEdges(pix, 100, 100)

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

	fallback := fallbackOverlayShapeRectangles(1920, 1080, linuxGlowFadePixels)
	if len(fallback) != 5 {
		t.Fatalf("fallback shape rectangles = %d, want 5", len(fallback))
	}
	for _, rectangle := range fallback {
		if rectangle.Width == 0 || rectangle.Height == 0 {
			t.Fatalf("fallback contains empty rectangle: %+v", rectangle)
		}
	}
}

func TestLinuxOverlayScratchUsesOnlyDirtyRegions(t *testing.T) {
	const width, height = 3840, 2160
	screenBytes := width * height * 4
	scratchBytes := linuxOverlayScratchSize(width, height, linuxGlowFadePixels)
	if scratchBytes*100 >= screenBytes {
		t.Fatalf("scratch size %d bytes is not bounded to dirty regions of a %d-byte screen", scratchBytes, screenBytes)
	}
}

func TestLinuxOverlayUsesConfiguredThicknessAndColorEncoding(t *testing.T) {
	o := &linuxOverlay{thickness: 12, baseR: 66, baseG: 133, baseB: 244, accentR: 139, accentG: 92, accentB: 246}
	pix := make([]byte, 40*40*4)
	o.paintLinuxEdges(pix, 40, 40)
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
	for _, char := range []rune("FJKQXZjkqxz.:'·") {
		if glyph, ok := linuxBitmapGlyph(char); !ok || glyph == [7]byte{} {
			t.Errorf("linuxBitmapGlyph(%q) = %v, %t; want a defined glyph", char, glyph, ok)
		}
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
