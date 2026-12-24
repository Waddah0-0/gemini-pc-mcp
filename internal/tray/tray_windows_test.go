//go:build windows

package tray

import (
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestNotifyIconDataABISize(t *testing.T) {
	if got := unsafe.Sizeof(notifyIconDataW{}); got != 976 {
		t.Fatalf("sizeof(notifyIconDataW) = %d, want 976", got)
	}
}

func TestCreateDotIconReleasesGDIHandles(t *testing.T) {
	getResources := user32.NewProc("GetGuiResources")
	gdiHandles := func() uintptr {
		n, _, _ := getResources.Call(uintptr(windows.CurrentProcess()), 0) // GR_GDIOBJECTS
		return n
	}

	// Warm up once.
	h := createDotIcon(63, 185, 80, 66, 133, 244)
	if h == 0 {
		t.Fatal("createDotIcon returned 0")
	}
	procDestroyIcon.Call(h)

	before := gdiHandles()
	for i := 0; i < 32; i++ {
		icon := createDotIcon(63, 185, 80, 66, 133, 244)
		if icon == 0 {
			t.Fatalf("iteration %d: createDotIcon returned 0", i)
		}
		procDestroyIcon.Call(icon)
	}
	after := gdiHandles()
	if after > before {
		t.Errorf("GDI handles grew from %d to %d across 32 icon creations", before, after)
	}
}

func TestTrayLifecycle(t *testing.T) {
	paused := false
	tr := New(Callbacks{
		IsPaused: func() bool { return paused },
		TogglePause: func() bool {
			paused = !paused
			return paused
		},
	})
	tr.Refresh()
	paused = true
	tr.Refresh()
	time.Sleep(40 * time.Millisecond)
	if err := tr.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	activeTrayMu.RLock()
	stillActive := activeTray
	activeTrayMu.RUnlock()
	if stillActive != nil {
		t.Error("expected activeTray global to be cleared after Close()")
	}
}
