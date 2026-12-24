//go:build windows

package overlay

import (
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestSplitOverlayLabel(t *testing.T) {
	cases := []struct {
		in         string
		wantClient string
		wantAction string
	}{
		{"", "AI", "Active"},
		{"   ", "AI", "Active"},
		{"Clicking Save", "AI", "Clicking Save"},
		{"Gemini · Clicking Save", "Gemini", "Clicking Save"},
		{"  Claude  ·  Typing text  ", "Claude", "Typing text"},
	}
	for _, tc := range cases {
		c, a := splitOverlayLabel(tc.in)
		if c != tc.wantClient || a != tc.wantAction {
			t.Errorf("splitOverlayLabel(%q) = (%q, %q), want (%q, %q)", tc.in, c, a, tc.wantClient, tc.wantAction)
		}
	}
}

func TestParseHexColor(t *testing.T) {
	r, g, b := parseHexColor("#1D6BF3")
	if r != 0x1D || g != 0x6B || b != 0xF3 {
		t.Fatalf("parseHexColor(#1D6BF3) = (%d,%d,%d), want (29,107,243)", r, g, b)
	}
	r, g, b = parseHexColor("invalid")
	if r != 66 || g != 133 || b != 244 {
		t.Fatalf("fallback parseHexColor(invalid) = (%d,%d,%d), want (66,133,244)", r, g, b)
	}
}

func TestOverlayLifecycleAndGDIHandles(t *testing.T) {
	// Disabled overlay returns noop.
	disabled := New(Options{Enabled: false})
	if _, ok := disabled.(noopOverlay); !ok {
		t.Fatalf("expected noopOverlay when disabled, got %T", disabled)
	}

	getResources := user32.NewProc("GetGuiResources")
	gdiHandles := func() uintptr {
		n, _, _ := getResources.Call(uintptr(windows.CurrentProcess()), 0) // GR_GDIOBJECTS
		return n
	}

	// Warm up one cycle so any one-time Win32 font/GDI caches settle.
	warm := New(Options{
		Enabled:         true,
		HideInCapture:   true,
		BorderColorHex:  "#1D6BF3",
		BorderThickness: 8,
		IdleHideAfter:   5 * time.Second,
	})
	warm.Pulse("Test · Warmup")
	time.Sleep(40 * time.Millisecond)
	warm.Hide()
	_ = warm.Close()

	before := gdiHandles()

	ov := New(Options{
		Enabled:         true,
		HideInCapture:   true,
		BorderColorHex:  "#1D6BF3",
		BorderThickness: 8,
		IdleHideAfter:   5 * time.Second,
	})
	for i := 0; i < 20; i++ {
		if i%2 == 0 {
			ov.Pulse("Gemini · Click button")
		} else {
			ov.Pulse("Gemini · Very long action label to test truncation cleanly without overflowing")
		}
		ov.Extend("Gemini · Extending")
	}
	time.Sleep(80 * time.Millisecond)
	ov.Hide()
	time.Sleep(30 * time.Millisecond)
	if err := ov.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	activeOverlayMu.RLock()
	stillActive := activeOverlay
	activeOverlayMu.RUnlock()
	if stillActive != nil {
		t.Error("expected activeOverlay global to be cleared after Close()")
	}

	after := gdiHandles()
	if after > before+2 {
		t.Errorf("GDI handle count grew from %d to %d after overlay Close()", before, after)
	}
}
