//go:build windows

package overlay

import (
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procRegisterClassExW         = user32.NewProc("RegisterClassExW")
	procCreateWindowExW          = user32.NewProc("CreateWindowExW")
	procDestroyWindow            = user32.NewProc("DestroyWindow")
	procDefWindowProcW           = user32.NewProc("DefWindowProcW")
	procShowWindow               = user32.NewProc("ShowWindow")
	procGetMessageW              = user32.NewProc("GetMessageW")
	procTranslateMessage         = user32.NewProc("TranslateMessage")
	procDispatchMessageW         = user32.NewProc("DispatchMessageW")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procPostQuitMessage          = user32.NewProc("PostQuitMessage")
	procGetSystemMetrics         = user32.NewProc("GetSystemMetrics")
	procGetDC                    = user32.NewProc("GetDC")
	procReleaseDC                = user32.NewProc("ReleaseDC")
	procUpdateLayeredWindow      = user32.NewProc("UpdateLayeredWindow")
	procSetWindowDisplayAffinity = user32.NewProc("SetWindowDisplayAffinity")
	procDrawTextW                = user32.NewProc("DrawTextW")
	procSetTimer                 = user32.NewProc("SetTimer")
	procKillTimer                = user32.NewProc("KillTimer")
	procSetWindowPos             = user32.NewProc("SetWindowPos")
	procSetWindowsHookExW        = user32.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx      = user32.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx           = user32.NewProc("CallNextHookEx")

	procCreateCompatibleDC    = gdi32.NewProc("CreateCompatibleDC")
	procDeleteDC              = gdi32.NewProc("DeleteDC")
	procCreateDIBSection      = gdi32.NewProc("CreateDIBSection")
	procSelectObject          = gdi32.NewProc("SelectObject")
	procDeleteObject          = gdi32.NewProc("DeleteObject")
	procCreateFontW           = gdi32.NewProc("CreateFontW")
	procSetBkMode             = gdi32.NewProc("SetBkMode")
	procSetTextColor          = gdi32.NewProc("SetTextColor")
	procGetTextExtentPoint32W = gdi32.NewProc("GetTextExtentPoint32W")
	procGdiFlush              = gdi32.NewProc("GdiFlush")

	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	procRtlMoveMemory    = kernel32.NewProc("RtlMoveMemory")
)

const (
	wsPopup = 0x80000000

	wsExTopmost     = 0x00000008
	wsExTransparent = 0x00000020
	wsExToolWindow  = 0x00000080
	wsExLayered     = 0x00080000
	wsExNoActivate  = 0x08000000

	swHide       = 0
	swShowNoAct  = 4
	ulwAlpha     = 0x00000002
	acSrcOver    = 0x00
	acSrcAlpha   = 0x01
	wdaExclCap   = 0x00000011 // WDA_EXCLUDEFROMCAPTURE (Windows 10 2004+)
	smCXScreen   = 0
	smCYScreen   = 1
	biRGB        = 0
	dibRGBColors = 0

	wmDestroy       = 0x0002
	wmDisplayChange = 0x007E
	wmTimer         = 0x0113
	wmKeyDown       = 0x0100
	wmSysKeyDown    = 0x0104
	wmAppShow       = 0x8001
	wmAppHide       = 0x8002
	wmAppQuit       = 0x8003
	wmAppCancel     = 0x8004

	whKeyboardLL  = 13
	vkEscape      = 0x1B
	llkhfInjected = 0x10

	timerIdleID       = 1
	timerPulseID      = 2
	timerCancelHideID = 3

	transparentMode = 1
	dtCenter        = 0x00000001
	dtVCenter       = 0x00000004
	dtSingleLine    = 0x00000020
	dtEndEllipsis   = 0x00008000
	fwRegular       = 400
	fwMedium        = 500
	fwSemiBold      = 600
	antialiasedQual = 4 // ANTIALIASED_QUALITY (clean grayscale alpha, no ClearType color fringing)

	hwndTopmost   = ^uintptr(0) // (HWND)-1
	swpNoActivate = 0x0010
	swpNoMove     = 0x0002
	swpNoSize     = 0x0001
	swpShowWindow = 0x0040
)

type wndClassExW struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type winPoint struct{ X, Y int32 }
type winSize struct{ CX, CY int32 }
type winRect struct{ Left, Top, Right, Bottom int32 }

type winMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
}

type blendFunction struct {
	BlendOp             byte
	BlendFlags          byte
	SourceConstantAlpha byte
	AlphaFormat         byte
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors [1]uint32
}

type kbdllHookStruct struct {
	VKCode    uint32
	ScanCode  uint32
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
}

var (
	activeOverlayMu sync.RWMutex
	activeOverlay   *winOverlay

	overlayCBOnce    sync.Once
	borderWndProcCB  uintptr
	pillWndProcCB    uintptr
	llKeyboardProcCB uintptr
)

func initOverlayCallbacks() {
	overlayCBOnce.Do(func() {
		borderWndProcCB = syscall.NewCallback(borderWndProc)
		pillWndProcCB = syscall.NewCallback(pillWndProc)
		llKeyboardProcCB = syscall.NewCallback(llKeyboardProc)
	})
}

type winOverlay struct {
	opts      Options
	baseR     uint8
	baseG     uint8
	baseB     uint8
	accentR   uint8
	accentG   uint8
	accentB   uint8
	thickness int
	idleMs    uint32

	borderHwnd uintptr
	pillHwnd   uintptr
	kbHook     uintptr
	fontClient uintptr
	fontAction uintptr
	fontKey    uintptr
	fontStop   uintptr
	screenW    int
	screenH    int

	// UI-thread-only cached rendering state.
	borderRendered        bool
	pillRendered          bool
	lastRenderedLabel     string
	lastRenderedCancelled bool

	// UI-thread-only reusable scratch DC/DIB for anti-aliased text compositing.
	textDC      uintptr
	textBmp     uintptr
	textPrevBmp uintptr
	textBits    unsafe.Pointer
	textW       int
	textH       int

	mu            sync.RWMutex
	label         string
	visible       bool
	visibleAtomic atomic.Bool
	cancelled     bool
	phase         float64

	readyCh chan struct{}
	doneCh  chan struct{}
	once    sync.Once
}

// New starts the native Windows click-through glowing border and floating status pill overlay.
func New(opts Options) Overlay {
	if !opts.Enabled {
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
	if idle > 24*time.Hour {
		idle = 24 * time.Hour
	}

	r, g, b := parseHexColor(opts.BorderColorHex)
	ov := &winOverlay{
		opts:      opts,
		baseR:     r,
		baseG:     g,
		baseB:     b,
		accentR:   96, // Soft sky blue (#60A5FA) for clean inset vignette gradient
		accentG:   165,
		accentB:   250,
		thickness: thickness,
		idleMs:    uint32(idle.Milliseconds()),
		label:     "AI · Active",
		readyCh:   make(chan struct{}),
		doneCh:    make(chan struct{}),
	}

	activeOverlayMu.Lock()
	activeOverlay = ov
	activeOverlayMu.Unlock()

	go ov.runLoop()
	<-ov.readyCh
	if ov.borderHwnd == 0 {
		<-ov.doneCh
		return noopOverlay{}
	}
	return ov
}

func (o *winOverlay) Pulse(label string) {
	if o.borderHwnd == 0 {
		return
	}
	if strings.TrimSpace(label) == "" {
		label = "AI · Active"
	}
	o.mu.Lock()
	o.label = label
	o.cancelled = false
	o.mu.Unlock()
	procPostMessageW.Call(o.borderHwnd, wmAppShow, 0, 0)
}

func (o *winOverlay) Extend(label string) {
	if o.borderHwnd == 0 {
		return
	}
	o.mu.Lock()
	if !o.visible {
		o.mu.Unlock()
		return
	}
	if strings.TrimSpace(label) != "" {
		o.label = label
	}
	o.mu.Unlock()
	procPostMessageW.Call(o.borderHwnd, wmAppShow, 0, 0)
}

func (o *winOverlay) Hide() {
	if o.borderHwnd == 0 {
		return
	}
	procPostMessageW.Call(o.borderHwnd, wmAppHide, 0, 0)
}

func (o *winOverlay) Close() error {
	o.once.Do(func() {
		if o.borderHwnd != 0 {
			procPostMessageW.Call(o.borderHwnd, wmAppQuit, 0, 0)
		}
		<-o.doneCh
	})
	return nil
}

func (o *winOverlay) releaseTextScratch() {
	if o.textDC != 0 && o.textPrevBmp != 0 {
		procSelectObject.Call(o.textDC, o.textPrevBmp)
		o.textPrevBmp = 0
	}
	if o.textBmp != 0 {
		procDeleteObject.Call(o.textBmp)
		o.textBmp = 0
	}
	if o.textDC != 0 {
		procDeleteDC.Call(o.textDC)
		o.textDC = 0
	}
	o.textBits = nil
	o.textW = 0
	o.textH = 0
}

func (o *winOverlay) ensureTextScratch(screenDC uintptr, w, h int) bool {
	if o.textDC != 0 && o.textBmp != 0 && o.textBits != nil && o.textW >= w && o.textH >= h {
		return true
	}
	allocW := max(w, o.textW)
	allocH := max(h, o.textH)
	if allocW < 560 {
		allocW = 560
	}
	if allocH < 32 {
		allocH = 32
	}
	o.releaseTextScratch()

	tDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	if tDC == 0 {
		return false
	}
	var tbi bitmapInfo
	tbi.Header.Size = uint32(unsafe.Sizeof(tbi.Header))
	tbi.Header.Width = int32(allocW)
	tbi.Header.Height = -int32(allocH)
	tbi.Header.Planes = 1
	tbi.Header.BitCount = 32
	tbi.Header.Compression = biRGB

	var tPtr unsafe.Pointer
	tBmp, _, _ := procCreateDIBSection.Call(
		tDC,
		uintptr(unsafe.Pointer(&tbi)),
		dibRGBColors,
		uintptr(unsafe.Pointer(&tPtr)),
		0, 0,
	)
	if tBmp == 0 || tPtr == nil {
		if tBmp != 0 {
			procDeleteObject.Call(tBmp)
		}
		procDeleteDC.Call(tDC)
		return false
	}
	prev, _, _ := procSelectObject.Call(tDC, tBmp)
	if prev == 0 || prev == ^uintptr(0) {
		procDeleteObject.Call(tBmp)
		procDeleteDC.Call(tDC)
		return false
	}

	o.textDC = tDC
	o.textBmp = tBmp
	o.textPrevBmp = prev
	o.textBits = tPtr
	o.textW = allocW
	o.textH = allocH
	return true
}

func (o *winOverlay) runLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() {
		o.releaseTextScratch()
		activeOverlayMu.Lock()
		if activeOverlay == o {
			activeOverlay = nil
		}
		activeOverlayMu.Unlock()
		close(o.doneCh)
	}()

	initOverlayCallbacks()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	sw, _, _ := procGetSystemMetrics.Call(smCXScreen)
	sh, _, _ := procGetSystemMetrics.Call(smCYScreen)
	o.screenW, o.screenH = int(sw), int(sh)
	if o.screenW <= 0 || o.screenH <= 0 {
		close(o.readyCh)
		return
	}

	borderClass, _ := windows.UTF16PtrFromString("GeminiPCMCPBorderOverlay")
	pillClass, _ := windows.UTF16PtrFromString("GeminiPCMCPStatusPill")

	wcBorder := wndClassExW{
		Size:      uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:   borderWndProcCB,
		Instance:  hInst,
		ClassName: borderClass,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wcBorder)))

	wcPill := wndClassExW{
		Size:      uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:   pillWndProcCB,
		Instance:  hInst,
		ClassName: pillClass,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wcPill)))

	exStyle := uintptr(wsExLayered | wsExTransparent | wsExTopmost | wsExToolWindow | wsExNoActivate)
	titleBorder, _ := windows.UTF16PtrFromString("Gemini PC Control Border")
	o.borderHwnd, _, _ = procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(borderClass)),
		uintptr(unsafe.Pointer(titleBorder)),
		wsPopup,
		0, 0, uintptr(o.screenW), uintptr(o.screenH),
		0, 0, hInst, 0,
	)
	if o.borderHwnd == 0 {
		close(o.readyCh)
		return
	}

	const initBarW, initBarH = 300, 30
	barX := (o.screenW - initBarW) / 2
	titlePill, _ := windows.UTF16PtrFromString("PC Control Status")
	o.pillHwnd, _, _ = procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(pillClass)),
		uintptr(unsafe.Pointer(titlePill)),
		wsPopup,
		uintptr(barX), 0, uintptr(initBarW), uintptr(initBarH),
		0, 0, hInst, 0,
	)

	if o.opts.HideInCapture {
		procSetWindowDisplayAffinity.Call(o.borderHwnd, wdaExclCap)
		if o.pillHwnd != 0 {
			procSetWindowDisplayAffinity.Call(o.pillHwnd, wdaExclCap)
		}
	}

	// Install low-level keyboard hook on this message-pump thread for physical Esc cancellation.
	if o.opts.OnCancel != nil {
		o.kbHook, _, _ = procSetWindowsHookExW.Call(whKeyboardLL, llKeyboardProcCB, hInst, 0)
		defer func() {
			if o.kbHook != 0 {
				procUnhookWindowsHookEx.Call(o.kbHook)
				o.kbHook = 0
			}
		}()
	}

	// Cache Segoe UI font handles on the overlay thread so renderStatusBar avoids repeated GDI allocs.
	o.fontClient = createSegoeFont(13, fwSemiBold)
	o.fontAction = createSegoeFont(13, fwRegular)
	o.fontKey = createSegoeFont(11, fwMedium)
	o.fontStop = createSegoeFont(12, fwRegular)
	defer func() {
		for _, f := range []uintptr{o.fontClient, o.fontAction, o.fontKey, o.fontStop} {
			if f != 0 {
				procDeleteObject.Call(f)
			}
		}
		o.fontClient, o.fontAction, o.fontKey, o.fontStop = 0, 0, 0, 0
	}()

	// Pre-render the initial soft inset vignette once.
	o.renderBorder(215)
	close(o.readyCh)

	var msg winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func borderWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	activeOverlayMu.RLock()
	ov := activeOverlay
	activeOverlayMu.RUnlock()

	switch msg {
	case wmDisplayChange:
		if ov != nil {
			sw, _, _ := procGetSystemMetrics.Call(smCXScreen)
			sh, _, _ := procGetSystemMetrics.Call(smCYScreen)
			newW, newH := int(sw), int(sh)
			if newW > 0 && newH > 0 && (newW != ov.screenW || newH != ov.screenH) {
				ov.screenW, ov.screenH = newW, newH
				ov.borderRendered = false
				ov.pillRendered = false
				procSetWindowPos.Call(ov.borderHwnd, hwndTopmost, 0, 0, uintptr(newW), uintptr(newH), swpNoActivate)
				ov.renderBorder(215)
				ov.mu.RLock()
				vis := ov.visible
				ov.mu.RUnlock()
				if vis && ov.pillHwnd != 0 {
					ov.renderStatusBar()
				}
			}
		}
		return 0

	case wmAppShow:
		if ov != nil {
			procKillTimer.Call(hwnd, timerCancelHideID)
			ov.mu.Lock()
			wasVisible := ov.visible
			ov.visible = true
			ov.cancelled = false
			ov.mu.Unlock()
			ov.visibleAtomic.Store(true)
			if !wasVisible {
				if !ov.borderRendered {
					ov.renderBorder(215)
				} else {
					ov.updateBorderAlpha(215)
				}
				procShowWindow.Call(ov.borderHwnd, swShowNoAct)
				procSetWindowPos.Call(ov.borderHwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate|swpShowWindow)
				procSetTimer.Call(hwnd, timerPulseID, 55, 0)
			}
			if ov.pillHwnd != 0 {
				ov.renderStatusBar()
				procShowWindow.Call(ov.pillHwnd, swShowNoAct)
				procSetWindowPos.Call(ov.pillHwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate|swpShowWindow)
			}
			// Reset idle auto-hide timer on every tool call.
			procSetTimer.Call(hwnd, timerIdleID, uintptr(ov.idleMs), 0)
		}
		return 0

	case wmAppCancel:
		if ov != nil {
			ov.mu.Lock()
			wasVis := ov.visible
			ov.visible = false
			ov.cancelled = true
			ov.mu.Unlock()
			ov.visibleAtomic.Store(false)
			if wasVis {
				// Call synchronously before updating UI so CancelController activates the cooldown
				// before any in-flight tool retry can re-show the active overlay.
				if ov.opts.OnCancel != nil {
					ov.opts.OnCancel()
				}
				procKillTimer.Call(hwnd, timerIdleID)
				procKillTimer.Call(hwnd, timerPulseID)
				procShowWindow.Call(ov.borderHwnd, swHide)
				if ov.pillHwnd != 0 {
					ov.renderStatusBar()
					procShowWindow.Call(ov.pillHwnd, swShowNoAct)
					procSetWindowPos.Call(ov.pillHwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate|swpShowWindow)
				}
				procSetTimer.Call(hwnd, timerCancelHideID, 1500, 0)
			}
		}
		return 0

	case wmAppHide:
		if ov != nil {
			ov.hideNow()
		}
		return 0

	case wmTimer:
		if ov != nil {
			switch wParam {
			case timerIdleID, timerCancelHideID:
				ov.hideNow()
			case timerPulseID:
				ov.mu.Lock()
				vis := ov.visible
				ov.phase += 0.11
				ph := ov.phase
				ov.mu.Unlock()
				if vis {
					// Smooth breathing inset vignette opacity between 155 and 235.
					alpha := byte(195 + 40*math.Sin(ph))
					ov.updateBorderAlpha(alpha)
				}
			}
		}
		return 0

	case wmAppQuit:
		if ov != nil {
			procKillTimer.Call(hwnd, timerIdleID)
			procKillTimer.Call(hwnd, timerPulseID)
			procKillTimer.Call(hwnd, timerCancelHideID)
			if ov.kbHook != 0 {
				procUnhookWindowsHookEx.Call(ov.kbHook)
				ov.kbHook = 0
			}
			if ov.pillHwnd != 0 {
				procDestroyWindow.Call(ov.pillHwnd)
				ov.pillHwnd = 0
			}
			procDestroyWindow.Call(hwnd)
		}
		return 0

	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func llKeyboardProc(nCode int32, wParam, lParam uintptr) uintptr {
	activeOverlayMu.RLock()
	ov := activeOverlay
	activeOverlayMu.RUnlock()

	var hook uintptr
	if ov != nil {
		hook = ov.kbHook
	}
	if nCode >= 0 && (wParam == wmKeyDown || wParam == wmSysKeyDown) && lParam != 0 && ov != nil {
		var kb kbdllHookStruct
		procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&kb)), lParam, unsafe.Sizeof(kb))
		// Only trigger on a real physical Esc press (ignore SendInput-injected Esc keys).
		// CompareAndSwap deduplicates key auto-repeat presses before wmAppCancel runs.
		if kb.VKCode == vkEscape && (kb.Flags&llkhfInjected) == 0 && ov.visibleAtomic.CompareAndSwap(true, false) {
			procPostMessageW.Call(ov.borderHwnd, wmAppCancel, 0, 0)
			// Consume this Esc keystroke so stopping the AI does not also close a dialog in the focused app.
			return 1
		}
	}
	r, _, _ := procCallNextHookEx.Call(hook, uintptr(nCode), wParam, lParam)
	return r
}

func pillWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func (o *winOverlay) hideNow() {
	o.mu.Lock()
	o.visible = false
	o.cancelled = false
	o.mu.Unlock()
	o.visibleAtomic.Store(false)
	procKillTimer.Call(o.borderHwnd, timerIdleID)
	procKillTimer.Call(o.borderHwnd, timerPulseID)
	procKillTimer.Call(o.borderHwnd, timerCancelHideID)
	procShowWindow.Call(o.borderHwnd, swHide)
	if o.pillHwnd != 0 {
		procShowWindow.Call(o.pillHwnd, swHide)
	}
}

// renderBorder builds a 32-bit premultiplied BGRA DIB with a soft inset vignette fading inward
// from all 4 screen edges and commits it with UpdateLayeredWindow.
func (o *winOverlay) renderBorder(constAlpha byte) {
	w, h := o.screenW, o.screenH
	if w <= 0 || h <= 0 {
		return
	}
	glow := o.thickness * 4
	if glow < 28 {
		glow = 28
	}
	if glow > 56 {
		glow = 56
	}

	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return
	}
	defer procReleaseDC.Call(0, screenDC)

	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		return
	}
	defer procDeleteDC.Call(memDC)

	var bi bitmapInfo
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	bi.Header.Width = int32(w)
	bi.Header.Height = -int32(h) // top-down
	bi.Header.Planes = 1
	bi.Header.BitCount = 32
	bi.Header.Compression = biRGB

	var bitsPtr unsafe.Pointer
	hBmp, _, _ := procCreateDIBSection.Call(
		memDC,
		uintptr(unsafe.Pointer(&bi)),
		dibRGBColors,
		uintptr(unsafe.Pointer(&bitsPtr)),
		0, 0,
	)
	if hBmp == 0 || bitsPtr == nil {
		if hBmp != 0 {
			procDeleteObject.Call(hBmp)
		}
		return
	}
	defer procDeleteObject.Call(hBmp)

	oldObj, _, _ := procSelectObject.Call(memDC, hBmp)
	defer procSelectObject.Call(memDC, oldObj)

	// Write directly into the zero-initialized DIB buffer (avoids 8-33 MB Go slice + copy).
	pix := unsafe.Slice((*byte)(bitsPtr), w*h*4)

	// Precompute 1D falloff LUT so border rendering does <= 56 math.Pow calls instead of ~400k.
	var falloffLUT [64]float64
	gf := float64(glow)
	for d := 0; d < glow; d++ {
		t := 1.0 - float64(d)/gf
		falloffLUT[d] = math.Pow(t, 2.35)
	}

	invW := 0.5 / float64(w)
	invH := 0.5 / float64(h)
	baseR, baseG, baseB := float64(o.baseR), float64(o.baseG), float64(o.baseB)
	diffR := float64(o.accentR) - baseR
	diffG := float64(o.accentG) - baseG
	diffB := float64(o.accentB) - baseB

	paintPixel := func(x, y int) {
		dx := min(x, w-1-x)
		dy := min(y, h-1-y)
		if dx >= glow && dy >= glow {
			return
		}
		var fx, fy float64
		if dx < glow {
			fx = falloffLUT[dx]
		}
		if dy < glow {
			fy = falloffLUT[dy]
		}
		// Screen-blend the horizontal and vertical vignette falloffs so corners stay silky without creases.
		falloff := 1.0 - (1.0-fx)*(1.0-fy)
		// Cap max inset alpha (~0.62) with a crisp 2px inner hairline rim so it looks refined, not heavy.
		alpha := falloff * 0.62
		if dx <= 1 || dy <= 1 {
			if alpha < 0.85 {
				alpha = 0.85
			}
		}

		// Clean cobalt-to-sky perimeter gradient.
		mix := float64(x)*invW + float64(y)*invH
		r := baseR + diffR*mix
		g := baseG + diffG*mix
		b := baseB + diffB*mix

		aByte := uint8(math.Min(255, alpha*255))
		idx := (y*w + x) * 4
		pix[idx+0] = uint8(b * alpha)
		pix[idx+1] = uint8(g * alpha)
		pix[idx+2] = uint8(r * alpha)
		pix[idx+3] = aByte
	}

	// Only iterate over the 4 inset edge bands (skips transparent interior).
	for y := 0; y < glow && y < h; y++ {
		for x := 0; x < w; x++ {
			paintPixel(x, y)
		}
	}
	for y := max(glow, h-glow); y < h; y++ {
		for x := 0; x < w; x++ {
			paintPixel(x, y)
		}
	}
	for y := glow; y < h-glow; y++ {
		for x := 0; x < glow && x < w; x++ {
			paintPixel(x, y)
		}
		for x := max(glow, w-glow); x < w; x++ {
			paintPixel(x, y)
		}
	}

	ptDst := winPoint{X: 0, Y: 0}
	sz := winSize{CX: int32(w), CY: int32(h)}
	ptSrc := winPoint{X: 0, Y: 0}
	blend := blendFunction{
		BlendOp:             acSrcOver,
		SourceConstantAlpha: constAlpha,
		AlphaFormat:         acSrcAlpha,
	}
	procUpdateLayeredWindow.Call(
		o.borderHwnd,
		screenDC,
		uintptr(unsafe.Pointer(&ptDst)),
		uintptr(unsafe.Pointer(&sz)),
		memDC,
		uintptr(unsafe.Pointer(&ptSrc)),
		0,
		uintptr(unsafe.Pointer(&blend)),
		ulwAlpha,
	)
	o.borderRendered = true
}

func (o *winOverlay) updateBorderAlpha(alpha byte) {
	blend := blendFunction{
		BlendOp:             acSrcOver,
		SourceConstantAlpha: alpha,
		AlphaFormat:         acSrcAlpha,
	}
	procUpdateLayeredWindow.Call(
		o.borderHwnd,
		0, 0, 0, 0, 0, 0,
		uintptr(unsafe.Pointer(&blend)),
		ulwAlpha,
	)
}

// splitOverlayLabel splits "Client · Action" into client name and action text.
func splitOverlayLabel(label string) (client, action string) {
	label = strings.TrimSpace(label)
	if idx := strings.Index(label, " · "); idx > 0 {
		return strings.TrimSpace(label[:idx]), strings.TrimSpace(label[idx+len(" · "):])
	}
	if label == "" {
		return "AI", "Active"
	}
	return "AI", label
}

func measureTextWidth(hdc uintptr, hFont uintptr, text string) int {
	if text == "" {
		return 0
	}
	if hFont != 0 {
		oldFont, _, _ := procSelectObject.Call(hdc, hFont)
		defer procSelectObject.Call(hdc, oldFont)
	}
	u16, err := windows.UTF16FromString(text)
	if err != nil || len(u16) <= 1 {
		return 0
	}
	var sz winSize
	procGetTextExtentPoint32W.Call(hdc, uintptr(unsafe.Pointer(&u16[0])), uintptr(len(u16)-1), uintptr(unsafe.Pointer(&sz)))
	return int(sz.CX)
}

func createSegoeFont(heightPx int, weight uint32) uintptr {
	fontFace, _ := windows.UTF16PtrFromString("Segoe UI")
	hFont, _, _ := procCreateFontW.Call(
		uintptr(^uint32(heightPx)+1), // negative height = exact pixel cell height
		0, 0, 0, uintptr(weight), 0, 0, 0, 0, 0, 0, antialiasedQual, 0,
		uintptr(unsafe.Pointer(fontFace)),
	)
	return hFont
}

// renderStatusBar renders a crisp, anti-aliased top-edge docked hardware tab (flush at y=0,
// flat top edge, 6px bottom-only corners, hairline dividers, dynamic width, Esc keycap)
// using UpdateLayeredWindow with per-pixel premultiplied alpha.
func (o *winOverlay) renderStatusBar() {
	if o.pillHwnd == 0 || o.screenW <= 0 {
		return
	}

	o.mu.RLock()
	rawLabel := o.label
	isCancelled := o.cancelled
	o.mu.RUnlock()

	if o.pillRendered && rawLabel == o.lastRenderedLabel && isCancelled == o.lastRenderedCancelled {
		return
	}

	var client, action string
	var dotR, dotG, dotB uint8
	showEsc := false
	if isCancelled {
		client = "Stopped"
		action = "Cancelled by Esc"
		dotR, dotG, dotB = 239, 68, 68 // crisp red (#EF4444)
	} else {
		client, action = splitOverlayLabel(rawLabel)
		dotR, dotG, dotB = 34, 197, 94 // live green (#22C55E)
		showEsc = o.opts.OnCancel != nil
	}

	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return
	}
	defer procReleaseDC.Call(0, screenDC)

	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		return
	}
	defer procDeleteDC.Call(memDC)

	fontClient := o.fontClient
	fontAction := o.fontAction
	fontKey := o.fontKey
	fontStop := o.fontStop

	const (
		barH       = 30
		padL       = 13
		padR       = 13
		dotSize    = 7
		dotGap     = 8
		divGap     = 11
		escKeyW    = 28
		escKeyH    = 17
		escStopGap = 6
		maxBarW    = 560
		maxClientW = 140
	)

	clientW := measureTextWidth(memDC, fontClient, client)
	if clientW > maxClientW {
		clientW = maxClientW
	}
	actionW := measureTextWidth(memDC, fontAction, action)
	stopW := 0
	escSectionW := 0
	if showEsc {
		stopW = measureTextWidth(memDC, fontStop, "Stop")
		escSectionW = divGap + 1 + 10 + escKeyW + escStopGap + stopW
	}

	// Clamp action width so very long window/element names truncate cleanly.
	fixedW := padL + dotSize + dotGap + clientW + divGap + 1 + divGap + escSectionW + padR
	maxActionW := maxBarW - fixedW
	if maxActionW < 60 {
		maxActionW = 60
	}
	if actionW > maxActionW {
		actionW = maxActionW
	}
	barW := fixedW + actionW
	if barW < 180 {
		actionW += 180 - barW
		barW = 180
	}

	var bi bitmapInfo
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	bi.Header.Width = int32(barW)
	bi.Header.Height = -int32(barH)
	bi.Header.Planes = 1
	bi.Header.BitCount = 32
	bi.Header.Compression = biRGB

	var bitsPtr unsafe.Pointer
	hBmp, _, _ := procCreateDIBSection.Call(
		memDC,
		uintptr(unsafe.Pointer(&bi)),
		dibRGBColors,
		uintptr(unsafe.Pointer(&bitsPtr)),
		0, 0,
	)
	if hBmp == 0 || bitsPtr == nil {
		if hBmp != 0 {
			procDeleteObject.Call(hBmp)
		}
		return
	}
	defer procDeleteObject.Call(hBmp)

	oldObj, _, _ := procSelectObject.Call(memDC, hBmp)
	defer procSelectObject.Call(memDC, oldObj)

	// Write directly into the DIB pixel buffer.
	pix := unsafe.Slice((*byte)(bitsPtr), barW*barH*4)

	// 1. Docked-top tab: flat top edge (y=0), 6px anti-aliased bottom corners only.
	const (
		cornerR       = 6.0
		cornerInt     = 7
		bgR, bgG, bgB = 17.0, 18.0, 22.0 // matte charcoal (#111216)
		bgAlpha       = 0.93
		bdR, bdG, bdB = 45.0, 49.0, 58.0 // crisp 1px hairline (#2D313A)
		bdAlpha       = 0.98
	)
	bgPB := uint8(math.Floor(bgB * bgAlpha))
	bgPG := uint8(math.Floor(bgG * bgAlpha))
	bgPR := uint8(math.Floor(bgR * bgAlpha))
	bgPA := uint8(math.Floor(bgAlpha * 255))
	bdPB := uint8(math.Floor(bdB * bdAlpha))
	bdPG := uint8(math.Floor(bdG * bdAlpha))
	bdPR := uint8(math.Floor(bdR * bdAlpha))
	bdPA := uint8(math.Floor(bdAlpha * 255))

	wf, hf := float64(barW), float64(barH)
	insideDockedTab := func(px, py float64) (inside bool, onBorder bool) {
		if px < 0 || px > wf || py < 0 || py > hf {
			return false, false
		}
		var dist float64
		inCorner := false
		if py > hf-cornerR {
			if px < cornerR {
				dist = math.Hypot(px-cornerR, py-(hf-cornerR))
				inCorner = true
			} else if px > wf-cornerR {
				dist = math.Hypot(px-(wf-cornerR), py-(hf-cornerR))
				inCorner = true
			}
		}
		if inCorner {
			if dist > cornerR {
				return false, false
			}
			return true, dist >= cornerR-1.15
		}
		border := px < 1.0 || px > wf-1.0 || py > hf-1.0
		return true, border
	}

	for y := 0; y < barH; y++ {
		inBottomBand := y >= barH-cornerInt
		for x := 0; x < barW; x++ {
			idx := (y*barW + x) * 4
			if inBottomBand && (x < cornerInt || x >= barW-cornerInt) {
				var inCount, bdCount float64
				for sy := 0; sy < 4; sy++ {
					py := float64(y) + (float64(sy)+0.5)*0.25
					for sx := 0; sx < 4; sx++ {
						px := float64(x) + (float64(sx)+0.5)*0.25
						in, bd := insideDockedTab(px, py)
						if in {
							inCount++
							if bd {
								bdCount++
							}
						}
					}
				}
				if inCount == 0 {
					continue
				}
				cov := inCount / 16.0
				bdFrac := bdCount / inCount
				r := bgR*(1-bdFrac) + bdR*bdFrac
				g := bgG*(1-bdFrac) + bdG*bdFrac
				b := bgB*(1-bdFrac) + bdB*bdFrac
				a := (bgAlpha*(1-bdFrac) + bdAlpha*bdFrac) * cov

				pix[idx+0] = uint8(b * a)
				pix[idx+1] = uint8(g * a)
				pix[idx+2] = uint8(r * a)
				pix[idx+3] = uint8(math.Min(255, a*255))
				continue
			}
			if x == 0 || x == barW-1 || y == barH-1 {
				pix[idx+0] = bdPB
				pix[idx+1] = bdPG
				pix[idx+2] = bdPR
				pix[idx+3] = bdPA
			} else {
				pix[idx+0] = bgPB
				pix[idx+1] = bgPG
				pix[idx+2] = bgPR
				pix[idx+3] = bgPA
			}
		}
	}

	blendPixel := func(x, y int, r, g, b uint8, alpha float64) {
		if x < 0 || x >= barW || y < 0 || y >= barH || alpha <= 0 {
			return
		}
		if alpha > 1 {
			alpha = 1
		}
		idx := (y*barW + x) * 4
		inv := 1.0 - alpha
		outB := float64(b)*alpha + float64(pix[idx+0])*inv
		outG := float64(g)*alpha + float64(pix[idx+1])*inv
		outR := float64(r)*alpha + float64(pix[idx+2])*inv
		outA := alpha*255.0 + float64(pix[idx+3])*inv
		pix[idx+0] = uint8(math.Min(255, outB))
		pix[idx+1] = uint8(math.Min(255, outG))
		pix[idx+2] = uint8(math.Min(255, outR))
		pix[idx+3] = uint8(math.Min(255, outA))
	}

	// 2. Anti-aliased live status dot.
	dotCX := float64(padL) + float64(dotSize)*0.5
	dotCY := float64(barH) * 0.5
	dotRad := float64(dotSize) * 0.5
	for y := int(dotCY - dotRad - 1); y <= int(dotCY+dotRad+1); y++ {
		for x := int(dotCX - dotRad - 1); x <= int(dotCX+dotRad+1); x++ {
			var hits float64
			for sy := 0; sy < 4; sy++ {
				py := float64(y) + (float64(sy)+0.5)*0.25
				for sx := 0; sx < 4; sx++ {
					px := float64(x) + (float64(sx)+0.5)*0.25
					if math.Hypot(px-dotCX, py-dotCY) <= dotRad {
						hits++
					}
				}
			}
			if hits > 0 {
				blendPixel(x, y, dotR, dotG, dotB, hits/16.0)
			}
		}
	}

	// 3. Hairline vertical dividers and optional [Esc] keycap box.
	clientX := padL + dotSize + dotGap
	div1X := clientX + clientW + divGap
	actionX := div1X + 1 + divGap
	for y := 7; y < barH-7; y++ {
		blendPixel(div1X, y, 46, 50, 58, 0.95)
	}

	var escBoxX, escBoxY, stopX int
	if showEsc {
		div2X := actionX + actionW + divGap
		for y := 7; y < barH-7; y++ {
			blendPixel(div2X, y, 46, 50, 58, 0.95)
		}
		escBoxX = div2X + 1 + 10
		escBoxY = (barH - escKeyH) / 2
		stopX = escBoxX + escKeyW + escStopGap
		for y := escBoxY; y < escBoxY+escKeyH; y++ {
			for x := escBoxX; x < escBoxX+escKeyW; x++ {
				onEdge := x == escBoxX || x == escBoxX+escKeyW-1 || y == escBoxY || y == escBoxY+escKeyH-1
				if onEdge {
					blendPixel(x, y, 56, 61, 72, 0.95) // #383D48 crisp keycap border
				} else {
					blendPixel(x, y, 26, 28, 35, 0.92) // #1A1C23 keycap fill
				}
			}
		}
	}

	// 4. Composite crisp grayscale-antialiased text using a single reusable scratch DC/DIB.
	drawText := func(hFont uintptr, text string, x, y, w, h int, flags uint32, tr, tg, tb uint8) {
		if text == "" || w <= 0 || h <= 0 {
			return
		}
		if !o.ensureTextScratch(screenDC, w, h) {
			return
		}

		// Clear only the w x h sub-region of the scratch DIB.
		scratch := unsafe.Slice((*byte)(o.textBits), o.textW*o.textH*4)
		stride := o.textW * 4
		rowBytes := w * 4
		for ty := 0; ty < h; ty++ {
			clear(scratch[ty*stride : ty*stride+rowBytes])
		}

		var oldF uintptr
		if hFont != 0 {
			oldF, _, _ = procSelectObject.Call(o.textDC, hFont)
			defer procSelectObject.Call(o.textDC, oldF)
		}

		procSetBkMode.Call(o.textDC, transparentMode)
		procSetTextColor.Call(o.textDC, rgb(255, 255, 255))
		txtPtr, err := windows.UTF16PtrFromString(text)
		if err != nil {
			return
		}
		rc := winRect{Left: 0, Top: 0, Right: int32(w), Bottom: int32(h)}
		procDrawTextW.Call(o.textDC, uintptr(unsafe.Pointer(txtPtr)), ^uintptr(0), uintptr(unsafe.Pointer(&rc)), uintptr(flags))
		// Flush batched GDI commands before reading directly from the DIB pixel buffer.
		procGdiFlush.Call()

		for ty := 0; ty < h; ty++ {
			rowOff := ty * stride
			for tx := 0; tx < w; tx++ {
				cov := scratch[rowOff+tx*4+1] // green channel luminance (R=G=B for grayscale AA)
				if cov > 0 {
					blendPixel(x+tx, y+ty, tr, tg, tb, float64(cov)/255.0)
				}
			}
		}
	}

	drawText(fontClient, client, clientX, 0, clientW+2, barH, dtVCenter|dtSingleLine|dtEndEllipsis, 244, 244, 246)
	drawText(fontAction, action, actionX, 0, actionW+2, barH, dtVCenter|dtSingleLine|dtEndEllipsis, 163, 168, 180)
	if showEsc {
		drawText(fontKey, "Esc", escBoxX, escBoxY, escKeyW, escKeyH, dtCenter|dtVCenter|dtSingleLine, 212, 216, 224)
		drawText(fontStop, "Stop", stopX, 0, stopW+2, barH, dtVCenter|dtSingleLine, 126, 132, 146)
	}

	barX := (o.screenW - barW) / 2
	ptDst := winPoint{X: int32(barX), Y: 0}
	sz := winSize{CX: int32(barW), CY: int32(barH)}
	ptSrc := winPoint{X: 0, Y: 0}
	blend := blendFunction{
		BlendOp:             acSrcOver,
		SourceConstantAlpha: 255,
		AlphaFormat:         acSrcAlpha,
	}
	procUpdateLayeredWindow.Call(
		o.pillHwnd,
		screenDC,
		uintptr(unsafe.Pointer(&ptDst)),
		uintptr(unsafe.Pointer(&sz)),
		memDC,
		uintptr(unsafe.Pointer(&ptSrc)),
		0,
		uintptr(unsafe.Pointer(&blend)),
		ulwAlpha,
	)

	o.pillRendered = true
	o.lastRenderedLabel = rawLabel
	o.lastRenderedCancelled = isCancelled
}

func rgb(r, g, b uint8) uintptr {
	return uintptr(uint32(r) | uint32(g)<<8 | uint32(b)<<16)
}

func parseHexColor(hexStr string) (uint8, uint8, uint8) {
	s := strings.TrimPrefix(strings.TrimSpace(hexStr), "#")
	if len(s) != 6 {
		return 66, 133, 244 // #4285F4 Gemini blue
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 66, 133, 244
	}
	return uint8((v >> 16) & 0xFF), uint8((v >> 8) & 0xFF), uint8(v & 0xFF)
}
