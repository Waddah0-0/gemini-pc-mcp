//go:build windows

package overlay

import (
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procRegisterClassExW           = user32.NewProc("RegisterClassExW")
	procCreateWindowExW            = user32.NewProc("CreateWindowExW")
	procDestroyWindow              = user32.NewProc("DestroyWindow")
	procDefWindowProcW             = user32.NewProc("DefWindowProcW")
	procShowWindow                 = user32.NewProc("ShowWindow")
	procGetMessageW                = user32.NewProc("GetMessageW")
	procTranslateMessage           = user32.NewProc("TranslateMessage")
	procDispatchMessageW           = user32.NewProc("DispatchMessageW")
	procPostMessageW               = user32.NewProc("PostMessageW")
	procPostQuitMessage            = user32.NewProc("PostQuitMessage")
	procGetSystemMetrics           = user32.NewProc("GetSystemMetrics")
	procGetDC                      = user32.NewProc("GetDC")
	procReleaseDC                  = user32.NewProc("ReleaseDC")
	procUpdateLayeredWindow        = user32.NewProc("UpdateLayeredWindow")
	procSetLayeredWindowAttributes = user32.NewProc("SetLayeredWindowAttributes")
	procSetWindowDisplayAffinity   = user32.NewProc("SetWindowDisplayAffinity")
	procSetWindowRgn               = user32.NewProc("SetWindowRgn")
	procInvalidateRect             = user32.NewProc("InvalidateRect")
	procBeginPaint                 = user32.NewProc("BeginPaint")
	procEndPaint                   = user32.NewProc("EndPaint")
	procFillRect                   = user32.NewProc("FillRect")
	procDrawTextW                  = user32.NewProc("DrawTextW")
	procSetTimer                   = user32.NewProc("SetTimer")
	procKillTimer                  = user32.NewProc("KillTimer")
	procSetWindowPos               = user32.NewProc("SetWindowPos")

	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procCreateSolidBrush   = gdi32.NewProc("CreateSolidBrush")
	procCreatePen          = gdi32.NewProc("CreatePen")
	procRoundRect          = gdi32.NewProc("RoundRect")
	procEllipse            = gdi32.NewProc("Ellipse")
	procCreateRoundRectRgn = gdi32.NewProc("CreateRoundRectRgn")
	procCreateFontW        = gdi32.NewProc("CreateFontW")
	procSetBkMode          = gdi32.NewProc("SetBkMode")
	procSetTextColor       = gdi32.NewProc("SetTextColor")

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
	lwaAlpha     = 0x00000002
	wdaExclCap   = 0x00000011 // WDA_EXCLUDEFROMCAPTURE (Windows 10 2004+)
	smCXScreen   = 0
	smCYScreen   = 1
	biRGB        = 0
	dibRGBColors = 0

	wmDestroy = 0x0002
	wmPaint   = 0x000F
	wmTimer   = 0x0113
	wmAppShow = 0x8001
	wmAppHide = 0x8002
	wmAppQuit = 0x8003

	timerIdleID  = 1
	timerPulseID = 2

	transparentMode = 1
	dtCenter        = 0x00000001
	dtVCenter       = 0x00000004
	dtSingleLine    = 0x00000020
	dtEndEllipsis   = 0x00008000
	fwSemiBold      = 600
	psSolid         = 0

	hwndTopmost    = ^uintptr(0) // (HWND)-1
	swpNoActivate  = 0x0010
	swpNoMove      = 0x0002
	swpNoSize      = 0x0001
	swpShowWindow  = 0x0040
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

type paintStruct struct {
	HDC       uintptr
	Erase     int32
	Paint     winRect
	Restore   int32
	IncUpdate int32
	Reserved  [32]byte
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

var (
	activeOverlayMu sync.RWMutex
	activeOverlay   *winOverlay
)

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
	screenW    int
	screenH    int

	mu      sync.RWMutex
	label   string
	visible bool
	phase   float64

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

	r, g, b := parseHexColor(opts.BorderColorHex)
	ov := &winOverlay{
		opts:      opts,
		baseR:     r,
		baseG:     g,
		baseB:     b,
		accentR:   96,  // Soft sky blue (#60A5FA) for clean inset vignette gradient
		accentG:   165,
		accentB:   250,
		thickness: thickness,
		idleMs:    uint32(idle.Milliseconds()),
		label:     "Gemini is controlling your PC",
		readyCh:   make(chan struct{}),
		doneCh:    make(chan struct{}),
	}

	activeOverlayMu.Lock()
	activeOverlay = ov
	activeOverlayMu.Unlock()

	go ov.runLoop()
	<-ov.readyCh
	if ov.borderHwnd == 0 {
		return noopOverlay{}
	}
	return ov
}

func (o *winOverlay) Pulse(label string) {
	if o.borderHwnd == 0 {
		return
	}
	if strings.TrimSpace(label) == "" {
		label = "Gemini is controlling your PC"
	}
	o.mu.Lock()
	o.label = label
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

func (o *winOverlay) runLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(o.doneCh)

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

	borderProc := syscall.NewCallback(borderWndProc)
	pillProc := syscall.NewCallback(pillWndProc)

	wcBorder := wndClassExW{
		Size:      uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:   borderProc,
		Instance:  hInst,
		ClassName: borderClass,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wcBorder)))

	wcPill := wndClassExW{
		Size:      uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:   pillProc,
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

	pillW, pillH := 284, 30
	pillX := (o.screenW - pillW) / 2
	pillY := 12
	titlePill, _ := windows.UTF16PtrFromString("Gemini PC Control Status")
	o.pillHwnd, _, _ = procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(pillClass)),
		uintptr(unsafe.Pointer(titlePill)),
		wsPopup,
		uintptr(pillX), uintptr(pillY), uintptr(pillW), uintptr(pillH),
		0, 0, hInst, 0,
	)

	if o.borderHwnd == 0 {
		close(o.readyCh)
		return
	}

	if o.opts.HideInCapture {
		procSetWindowDisplayAffinity.Call(o.borderHwnd, wdaExclCap)
		if o.pillHwnd != 0 {
			procSetWindowDisplayAffinity.Call(o.pillHwnd, wdaExclCap)
		}
	}
	if o.pillHwnd != 0 {
		procSetLayeredWindowAttributes.Call(o.pillHwnd, 0, 240, lwaAlpha)
		rgn, _, _ := procCreateRoundRectRgn.Call(0, 0, uintptr(pillW+1), uintptr(pillH+1), 15, 15)
		if rgn != 0 {
			procSetWindowRgn.Call(o.pillHwnd, rgn, 1)
		}
	}

	// Pre-render the initial soft inset vignette.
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
	case wmAppShow:
		if ov != nil {
			ov.mu.Lock()
			wasVisible := ov.visible
			ov.visible = true
			ov.mu.Unlock()
			if !wasVisible {
				ov.renderBorder(215)
				procShowWindow.Call(ov.borderHwnd, swShowNoAct)
				procSetWindowPos.Call(ov.borderHwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate|swpShowWindow)
				if ov.pillHwnd != 0 {
					procShowWindow.Call(ov.pillHwnd, swShowNoAct)
					procSetWindowPos.Call(ov.pillHwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate|swpShowWindow)
				}
				procSetTimer.Call(hwnd, timerPulseID, 55, 0)
			}
			if ov.pillHwnd != 0 {
				procInvalidateRect.Call(ov.pillHwnd, 0, 1)
			}
			// Reset idle auto-hide timer on every tool call.
			procSetTimer.Call(hwnd, timerIdleID, uintptr(ov.idleMs), 0)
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
			case timerIdleID:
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
			if ov.pillHwnd != 0 {
				procDestroyWindow.Call(ov.pillHwnd)
			}
			procDestroyWindow.Call(hwnd)
		}
		procPostQuitMessage.Call(0)
		return 0

	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func pillWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	if msg == wmPaint {
		activeOverlayMu.RLock()
		ov := activeOverlay
		activeOverlayMu.RUnlock()

		var ps paintStruct
		hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		if hdc != 0 && ov != nil {
			ov.paintPill(hdc)
		}
		procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func (o *winOverlay) hideNow() {
	o.mu.Lock()
	o.visible = false
	o.mu.Unlock()
	procKillTimer.Call(o.borderHwnd, timerIdleID)
	procKillTimer.Call(o.borderHwnd, timerPulseID)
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

	var bitsPtr uintptr
	hBmp, _, _ := procCreateDIBSection.Call(
		memDC,
		uintptr(unsafe.Pointer(&bi)),
		dibRGBColors,
		uintptr(unsafe.Pointer(&bitsPtr)),
		0, 0,
	)
	if hBmp == 0 || bitsPtr == 0 {
		return
	}
	defer procDeleteObject.Call(hBmp)

	oldObj, _, _ := procSelectObject.Call(memDC, hBmp)
	defer procSelectObject.Call(memDC, oldObj)

	pix := make([]byte, w*h*4)
	gf := float64(glow)

	paintPixel := func(x, y int) {
		dx := min(x, w-1-x)
		dy := min(y, h-1-y)
		if dx >= glow && dy >= glow {
			return
		}
		// Smooth inset vignette falloff from both axes combined cleanly at corners.
		var fx, fy float64
		if dx < glow {
			t := 1.0 - float64(dx)/gf
			fx = math.Pow(t, 2.35)
		}
		if dy < glow {
			t := 1.0 - float64(dy)/gf
			fy = math.Pow(t, 2.35)
		}
		// Screen-blend the horizontal and vertical vignette falloffs so corners stay silky without creases.
		falloff := 1.0 - (1.0-fx)*(1.0-fy)
		// Cap max inset alpha (~0.62) with a crisp 2px inner hairline rim so it looks refined, not heavy.
		alpha := falloff * 0.62
		if dx <= 1 || dy <= 1 {
			alpha = math.Max(alpha, 0.85)
		}

		// Clean cobalt-to-sky perimeter gradient.
		mix := (float64(x)/float64(w) + float64(y)/float64(h)) * 0.5
		r := float64(o.baseR)*(1-mix) + float64(o.accentR)*mix
		g := float64(o.baseG)*(1-mix) + float64(o.accentG)*mix
		b := float64(o.baseB)*(1-mix) + float64(o.accentB)*mix

		aByte := uint8(math.Min(255, alpha*255))
		idx := (y*w + x) * 4
		pix[idx+0] = uint8(b * alpha)
		pix[idx+1] = uint8(g * alpha)
		pix[idx+2] = uint8(r * alpha)
		pix[idx+3] = aByte
	}

	// Only iterate over the 4 inset edge bands (fast: < 2ms, skips transparent interior).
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

	procRtlMoveMemory.Call(bitsPtr, uintptr(unsafe.Pointer(&pix[0])), uintptr(len(pix)))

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

func (o *winOverlay) paintPill(hdc uintptr) {
	const pillW, pillH = 284, 30
	// Minimal matte obsidian pill (#111114) with subtle 1px neutral hairline border (#2A2A32).
	bgBrush, _, _ := procCreateSolidBrush.Call(rgb(17, 17, 20))
	defer procDeleteObject.Call(bgBrush)
	borderPen, _, _ := procCreatePen.Call(psSolid, 1, rgb(42, 42, 50))
	defer procDeleteObject.Call(borderPen)

	oldBrush, _, _ := procSelectObject.Call(hdc, bgBrush)
	oldPen, _, _ := procSelectObject.Call(hdc, borderPen)
	procRoundRect.Call(hdc, 0, 0, pillW, pillH, 15, 15)
	procSelectObject.Call(hdc, oldBrush)
	procSelectObject.Call(hdc, oldPen)

	// Crisp vibrant cobalt-blue status dot (#1D6BF3).
	dotBrush, _, _ := procCreateSolidBrush.Call(rgb(29, 107, 243))
	defer procDeleteObject.Call(dotBrush)
	dotPen, _, _ := procCreatePen.Call(psSolid, 1, rgb(29, 107, 243))
	defer procDeleteObject.Call(dotPen)
	ob2, _, _ := procSelectObject.Call(hdc, dotBrush)
	op2, _, _ := procSelectObject.Call(hdc, dotPen)
	procEllipse.Call(hdc, 12, 11, 20, 19)
	procSelectObject.Call(hdc, ob2)
	procSelectObject.Call(hdc, op2)

	// Crisp Segoe UI Semibold text.
	fontFace, _ := windows.UTF16PtrFromString("Segoe UI")
	hFont, _, _ := procCreateFontW.Call(
		uintptr(^uint32(13)+1), // -14px height
		0, 0, 0, fwSemiBold, 0, 0, 0, 0, 0, 0, 5, 0,
		uintptr(unsafe.Pointer(fontFace)),
	)
	if hFont != 0 {
		defer procDeleteObject.Call(hFont)
		oldFont, _, _ := procSelectObject.Call(hdc, hFont)
		defer procSelectObject.Call(hdc, oldFont)
	}

	procSetBkMode.Call(hdc, transparentMode)
	procSetTextColor.Call(hdc, rgb(244, 244, 246))

	o.mu.RLock()
	txt := o.label
	o.mu.RUnlock()
	txtPtr, _ := windows.UTF16PtrFromString(txt)
	rc := winRect{Left: 28, Top: 0, Right: pillW - 12, Bottom: pillH}
	procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(txtPtr)), ^uintptr(0), uintptr(unsafe.Pointer(&rc)), dtVCenter|dtSingleLine|dtEndEllipsis)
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
