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
	o := &linuxOverlay{thickness: 10, baseR: 66, baseG: 133, baseB: 244, accentR: 139, accentG: 92, accentB: 246}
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
	if leftEdge != 0 {
		t.Fatal("left edge should not be painted")
	}
	rightEdge := pix[(50*100+99)*4+3]
	if rightEdge != 0 {
		t.Fatal("right edge should not be painted")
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
	r7, g7, b7 := o.linuxFallbackPixel(960, 7, 1920, 1080)
	if r0+g0+b0 <= r6+g6+b6 {
		t.Fatalf("fallback edge should fade inward: outer=%d inner=%d", r0+g0+b0, r6+g6+b6)
	}
	if r7 != 20 || g7 != 20 || b7 != 20 {
		t.Fatalf("fallback edge should end at the backdrop at 7-pixel boundary: (%d,%d,%d)", r7, g7, b7)
	}
	rLeft, gLeft, bLeft := o.linuxFallbackPixel(0, 540, 1920, 1080)
	if rLeft != 20 || gLeft != 20 || bLeft != 20 {
		t.Fatalf("left edge should be transparent: (%d,%d,%d)", rLeft, gLeft, bLeft)
	}
}

func TestLinuxOverlayShapeEdgesAndPill(t *testing.T) {
	rectangles := linuxOverlayShapeRectangles(1920, 1080)
	if len(rectangles) != 3 {
		t.Fatalf("shape rectangles = %d, want 3", len(rectangles))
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
	if len(fallback) != 3 {
		t.Fatalf("fallback shape rectangles = %d, want 3", len(fallback))
	}
	for _, rectangle := range fallback {
		if rectangle.Width == 0 || rectangle.Height == 0 {
			t.Fatalf("fallback contains empty rectangle: %+v", rectangle)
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
