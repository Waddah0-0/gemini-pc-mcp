package platform

import (
	"image"
	"image/color"
	"testing"
)

func TestResizeBilinearBoundsAndSolidColor(t *testing.T) {
	// Invalid / negative dimensions must not panic or allocate large bogus buffers.
	if got := resizeBilinear(nil, 10, 10); got.Bounds() != (image.Rectangle{}) {
		t.Fatalf("nil src: got bounds %v, want empty", got.Bounds())
	}
	small := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for _, tc := range [][2]int{{0, 10}, {10, 0}, {-5, 10}, {10, -5}, {-4, -4}} {
		if got := resizeBilinear(small, tc[0], tc[1]); got.Bounds() != (image.Rectangle{}) {
			t.Errorf("resizeBilinear(%v): got bounds %v, want empty", tc, got.Bounds())
		}
	}

	// Solid color image must preserve exact RGB and opaque alpha after downscale.
	src := image.NewRGBA(image.Rect(0, 0, 64, 36))
	want := color.RGBA{R: 42, G: 137, B: 211, A: 255}
	for y := 0; y < 36; y++ {
		for x := 0; x < 64; x++ {
			src.SetRGBA(x, y, want)
		}
	}
	dst := resizeBilinear(src, 32, 18)
	if dst.Bounds() != image.Rect(0, 0, 32, 18) {
		t.Fatalf("unexpected dst bounds %v", dst.Bounds())
	}
	for y := 0; y < 18; y++ {
		for x := 0; x < 32; x++ {
			if got := dst.RGBAAt(x, y); got != want {
				t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, got, want)
			}
		}
	}
}

func TestResizeBilinearSubImage(t *testing.T) {
	full := image.NewRGBA(image.Rect(0, 0, 20, 20))
	subColor := color.RGBA{R: 12, G: 200, B: 88, A: 255}
	for y := 5; y < 15; y++ {
		for x := 5; x < 15; x++ {
			full.SetRGBA(x, y, subColor)
		}
	}
	sub := full.SubImage(image.Rect(5, 5, 15, 15)).(*image.RGBA)
	dst := resizeBilinear(sub, 5, 5)
	for y := 0; y < 5; y++ {
		for x := 0; x < 5; x++ {
			if got := dst.RGBAAt(x, y); got != subColor {
				t.Fatalf("sub-image pixel (%d,%d) = %v, want %v", x, y, got, subColor)
			}
		}
	}
}

func TestResizeBilinearBGRXMatchesRGBA(t *testing.T) {
	const srcW, srcH = 320, 180
	const dstW, dstH = 160, 90

	rgba := image.NewRGBA(image.Rect(0, 0, srcW, srcH))
	bgrx := make([]byte, srcW*srcH*4)
	for y := 0; y < srcH; y++ {
		for x := 0; x < srcW; x++ {
			r := uint8((x * 7) & 0xFF)
			g := uint8((y * 11) & 0xFF)
			b := uint8(((x + y) * 5) & 0xFF)
			rgba.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
			idx := (y*srcW + x) * 4
			bgrx[idx+0] = b
			bgrx[idx+1] = g
			bgrx[idx+2] = r
			bgrx[idx+3] = 0 // X byte ignored; output alpha must be 255
		}
	}

	gotRGBA := resizeBilinear(rgba, dstW, dstH)
	gotBGRX := resizeBilinearBGRX(bgrx, srcW, srcH, dstW, dstH, nil)

	if len(gotRGBA.Pix) != len(gotBGRX.Pix) {
		t.Fatalf("pixel buffer len mismatch: %d vs %d", len(gotRGBA.Pix), len(gotBGRX.Pix))
	}
	for i := range gotRGBA.Pix {
		if gotRGBA.Pix[i] != gotBGRX.Pix[i] {
			t.Fatalf("byte %d mismatch: rgba=%d bgrx=%d", i, gotRGBA.Pix[i], gotBGRX.Pix[i])
		}
	}

	// Verify copyBGRXToRGBA exact conversion (including parallel path >= 64k pixels).
	copied := copyBGRXToRGBA(bgrx, srcW, srcH, nil)
	for i := range rgba.Pix {
		if rgba.Pix[i] != copied.Pix[i] {
			t.Fatalf("copyBGRXToRGBA byte %d mismatch: got %d, want %d", i, copied.Pix[i], rgba.Pix[i])
		}
	}
}

func TestRound1(t *testing.T) {
	if got := round1(12.34); got != 12.3 {
		t.Fatalf("round1(12.34) = %v, want 12.3", got)
	}
	if got := round1(12.36); got != 12.4 {
		t.Fatalf("round1(12.36) = %v, want 12.4", got)
	}
}

func BenchmarkResizeBilinear(b *testing.B) {
	src := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
	for i := 0; i < len(src.Pix); i += 4 {
		src.Pix[i] = byte(i)
		src.Pix[i+1] = byte(i >> 2)
		src.Pix[i+2] = byte(i >> 4)
		src.Pix[i+3] = 255
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = resizeBilinear(src, 1280, 720)
	}
}

func BenchmarkResizeBilinearBGRX(b *testing.B) {
	src := make([]byte, 1920*1080*4)
	for i := 0; i < len(src); i += 4 {
		src[i] = byte(i)
		src[i+1] = byte(i >> 2)
		src[i+2] = byte(i >> 4)
	}
	dst := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = resizeBilinearBGRX(src, 1920, 1080, 1280, 720, dst)
	}
}
