//go:build windows

package platform

import (
	"errors"
	"image"
	"image/color"
	"math"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// Exercise real GDI drawing without reading the user's desktop or relying on
// a particular GPU, DPI, window position or screen resolution.
func TestCaptureGDITopDownRGBA(t *testing.T) {
	setPixel := gdi32.NewProc("SetPixelV")
	want := []color.RGBA{
		{R: 255, A: 255}, {G: 255, A: 255}, {B: 255, A: 255},
		{A: 255}, {R: 17, G: 83, B: 219, A: 255}, {R: 255, G: 255, B: 255, A: 255},
	}
	const width, height = 3, 2
	img, err := captureGDI(width, height, func(_, dc uintptr) error {
		for i, c := range want {
			// COLORREF encodes red in the low byte.
			rgb := uintptr(c.R) | uintptr(c.G)<<8 | uintptr(c.B)<<16
			if ok, _, _ := setPixel.Call(dc, uintptr(i%width), uintptr(i/width), rgb); ok == 0 {
				return errors.New("SetPixelV failed")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds() != image.Rect(0, 0, width, height) || img.Stride != 4*width {
		t.Fatalf("unexpected image bounds %v or stride %d", img.Bounds(), img.Stride)
	}
	for i, c := range want {
		if got := img.RGBAAt(i%width, i/width); got != c {
			t.Errorf("pixel %d: got %v, want %v", i, got, c)
		}
	}
}

func TestCaptureGDIInvalidSizes(t *testing.T) {
	for _, size := range [][2]int{
		{0, 1}, {1, 0}, {-1, 1}, {1, -1}, {math.MaxInt, math.MaxInt},
		{maxCapturePixels + 1, 1}, {8192, 8193},
	} {
		// A nil draw callback would panic if validation allowed drawing.
		if img, err := captureGDI(size[0], size[1], nil); err == nil || img != nil {
			t.Errorf("expected invalid size %v to fail", size)
		}
	}
}

func TestCaptureGDIReleasesHandles(t *testing.T) {
	getResources := user32.NewProc("GetGuiResources")
	handles := func() uintptr {
		n, _, _ := getResources.Call(uintptr(windows.CurrentProcess()), 0) // GR_GDIOBJECTS
		return n
	}
	failed := errors.New("draw failed")
	for _, drawErr := range []error{nil, failed} {
		draw := func(_, _ uintptr) error { return drawErr }
		// Warm up any per-process GDI resources before measuring.
		if _, err := captureGDI(2, 2, draw); err != drawErr {
			t.Fatal(err)
		}
		before := handles()
		for i := 0; i < 64; i++ {
			img, err := captureGDI(2, 2, draw)
			if err != drawErr || (img == nil) != (drawErr != nil) {
				t.Fatalf("capture %d: got image=%t, err=%v, want err=%v", i, img != nil, err, drawErr)
			}
		}
		if after := handles(); after > before {
			t.Errorf("GDI handles grew from %d to %d (draw error: %v)", before, after, drawErr)
		}
	}
}

func TestCaptureError(t *testing.T) {
	if got := captureError("capture", syscall.Errno(0)).Error(); got != "capture failed" {
		t.Errorf("unexpected error for zero last-error: %s", got)
	}
	if !errors.Is(captureError("capture", syscall.EINVAL), syscall.EINVAL) {
		t.Error("lost Windows error code")
	}
}
