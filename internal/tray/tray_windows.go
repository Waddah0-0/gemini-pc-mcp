//go:build windows

package tray

import (
	"math"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procRegisterClassExW       = user32.NewProc("RegisterClassExW")
	procRegisterWindowMessageW = user32.NewProc("RegisterWindowMessageW")
	procCreateWindowExW        = user32.NewProc("CreateWindowExW")
	procDestroyWindow          = user32.NewProc("DestroyWindow")
	procDefWindowProcW         = user32.NewProc("DefWindowProcW")
	procGetMessageW            = user32.NewProc("GetMessageW")
	procTranslateMessage       = user32.NewProc("TranslateMessage")
	procDispatchMessageW       = user32.NewProc("DispatchMessageW")
	procPostMessageW           = user32.NewProc("PostMessageW")
	procPostQuitMessage        = user32.NewProc("PostQuitMessage")
	procCreatePopupMenu        = user32.NewProc("CreatePopupMenu")
	procAppendMenuW            = user32.NewProc("AppendMenuW")
	procTrackPopupMenu         = user32.NewProc("TrackPopupMenu")
	procDestroyMenu            = user32.NewProc("DestroyMenu")
	procGetCursorPos           = user32.NewProc("GetCursorPos")
	procSetForegroundWindow    = user32.NewProc("SetForegroundWindow")
	procCreateIconIndirect     = user32.NewProc("CreateIconIndirect")
	procDestroyIcon            = user32.NewProc("DestroyIcon")
	procGetDC                  = user32.NewProc("GetDC")
	procReleaseDC              = user32.NewProc("ReleaseDC")
	procSetTimer               = user32.NewProc("SetTimer")
	procKillTimer              = user32.NewProc("KillTimer")
	procCreateDIBSection       = gdi32.NewProc("CreateDIBSection")
	procCreateBitmap           = gdi32.NewProc("CreateBitmap")
	procDeleteObject           = gdi32.NewProc("DeleteObject")
	procShellNotifyIconW       = shell32.NewProc("Shell_NotifyIconW")
	procGetModuleHandleW       = kernel32.NewProc("GetModuleHandleW")
)

const (
	wmNull          = 0x0000
	wmDestroy       = 0x0002
	wmTimer         = 0x0113
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	wmTrayCallback  = 0x8010
	wmAppRefresh    = 0x8011
	wmAppQuit       = 0x8012

	nimAdd    = 0x00000000
	nimModify = 0x00000001
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString    = 0x00000000
	mfGrayed    = 0x00000001
	mfSeparator = 0x00000800

	tpmRightButton = 0x0002
	tpmBottomAlign = 0x0020
	tpmReturnCmd   = 0x0100

	cmdPauseToggle = 1001
	cmdDashboard   = 1002
	cmdCopyURL     = 1003
	cmdCopyPIN     = 1004
	cmdQuit        = 1005

	syncTimerID  = 1
	biRGB        = 0
	dibRGBColors = 0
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

type winMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
}

type iconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  uintptr
	HbmColor uintptr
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

// notifyIconDataW matches Win32 NOTIFYICONDATAW (Vista+ layout, 976 bytes on 64-bit).
type notifyIconDataW struct {
	Size             uint32
	Hwnd             uintptr
	ID               uint32
	Flags            uint32
	CallbackMessage  uint32
	Icon             uintptr
	Tip              [128]uint16
	State            uint32
	StateMask        uint32
	Info             [256]uint16
	TimeoutOrVersion uint32
	InfoTitle        [64]uint16
	InfoFlags        uint32
	GuidItem         windows.GUID
	BalloonIcon      uintptr
}

var (
	activeTrayMu sync.RWMutex
	activeTray   *winTray

	trayCBOnce    sync.Once
	trayWndProcCB uintptr
)

func getTrayWndProcCB() uintptr {
	trayCBOnce.Do(func() {
		trayWndProcCB = syscall.NewCallback(trayWndProc)
	})
	return trayWndProcCB
}

type winTray struct {
	cb                Callbacks
	hwnd              uintptr
	iconActive        uintptr
	iconPaused        uintptr
	taskbarCreatedMsg uint32
	iconRemoved       bool
	lastPaused        bool
	readyCh           chan struct{}
	doneCh            chan struct{}
	once              sync.Once
}

// New starts the native Windows notification-area tray icon on a dedicated UI thread.
func New(cb Callbacks) Tray {
	t := &winTray{
		cb:      cb,
		readyCh: make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
	activeTrayMu.Lock()
	activeTray = t
	activeTrayMu.Unlock()

	go t.runLoop()
	<-t.readyCh
	if t.hwnd == 0 {
		<-t.doneCh
		return noopTray{}
	}
	return t
}

func (t *winTray) Refresh() {
	if t.hwnd != 0 {
		procPostMessageW.Call(t.hwnd, wmAppRefresh, 0, 0)
	}
}

func (t *winTray) Close() error {
	t.once.Do(func() {
		if t.hwnd != 0 {
			procPostMessageW.Call(t.hwnd, wmAppQuit, 0, 0)
		}
		<-t.doneCh
	})
	return nil
}

func (t *winTray) deleteNotifyIcon() {
	if t.iconRemoved || t.hwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.Size = uint32(unsafe.Sizeof(nid))
	nid.Hwnd = t.hwnd
	nid.ID = 1
	procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	t.iconRemoved = true
}

func (t *winTray) runLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() {
		activeTrayMu.Lock()
		if activeTray == t {
			activeTray = nil
		}
		activeTrayMu.Unlock()
		close(t.doneCh)
	}()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := windows.UTF16PtrFromString("GeminiPCMCPTrayWindow")

	wc := wndClassExW{
		Size:      uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:   getTrayWndProcCB(),
		Instance:  hInst,
		ClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	if tbPtr, err := windows.UTF16PtrFromString("TaskbarCreated"); err == nil {
		msgID, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(tbPtr)))
		t.taskbarCreatedMsg = uint32(msgID)
	}

	title, _ := windows.UTF16PtrFromString("gemini-pc-mcp tray")
	t.hwnd, _, _ = procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(title)),
		0, 0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if t.hwnd == 0 {
		close(t.readyCh)
		return
	}

	// Build green (active) and red (paused) 32x32 icons in memory.
	t.iconActive = createDotIcon(63, 185, 80, 66, 133, 244) // emerald ring + Gemini blue core
	t.iconPaused = createDotIcon(248, 81, 73, 218, 54, 51) // red ring + red core

	paused := false
	if t.cb.IsPaused != nil {
		paused = t.cb.IsPaused()
	}
	t.lastPaused = paused
	t.updateNotifyIcon(nimAdd, paused)

	// Periodically sync icon in case pause state is toggled from the web dashboard.
	procSetTimer.Call(t.hwnd, syncTimerID, 2000, 0)
	close(t.readyCh)

	var msg winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	// Clean up tray icon (if not already removed before DestroyWindow) and GDI icon handles.
	t.deleteNotifyIcon()
	if t.iconActive != 0 {
		procDestroyIcon.Call(t.iconActive)
		t.iconActive = 0
	}
	if t.iconPaused != 0 {
		procDestroyIcon.Call(t.iconPaused)
		t.iconPaused = 0
	}
}

func trayWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	activeTrayMu.RLock()
	t := activeTray
	activeTrayMu.RUnlock()

	if t != nil && t.taskbarCreatedMsg != 0 && msg == t.taskbarCreatedMsg {
		paused := t.lastPaused
		if t.cb.IsPaused != nil {
			paused = t.cb.IsPaused()
			t.lastPaused = paused
		}
		t.iconRemoved = false
		t.updateNotifyIcon(nimAdd, paused)
		return 0
	}

	switch msg {
	case wmTrayCallback:
		if t != nil {
			switch uint32(lParam) {
			case wmRButtonUp:
				t.showContextMenu()
			case wmLButtonDblClk:
				if t.cb.OpenDashboard != nil {
					go t.cb.OpenDashboard()
				}
			}
		}
		return 0

	case wmAppRefresh:
		if t != nil && t.cb.IsPaused != nil {
			p := t.cb.IsPaused()
			t.lastPaused = p
			t.updateNotifyIcon(nimModify, p)
		}
		return 0

	case wmTimer:
		if t != nil && wParam == syncTimerID && t.cb.IsPaused != nil {
			p := t.cb.IsPaused()
			if p != t.lastPaused {
				t.lastPaused = p
				t.updateNotifyIcon(nimModify, p)
			}
		}
		return 0

	case wmAppQuit:
		procKillTimer.Call(hwnd, syncTimerID)
		// Remove tray icon BEFORE destroying hwnd so Explorer does not leave a ghost icon.
		if t != nil {
			t.deleteNotifyIcon()
		}
		procDestroyWindow.Call(hwnd)
		return 0

	case wmDestroy:
		if t != nil {
			t.deleteNotifyIcon()
		}
		procPostQuitMessage.Call(0)
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func (t *winTray) updateNotifyIcon(action uintptr, paused bool) {
	var nid notifyIconDataW
	nid.Size = uint32(unsafe.Sizeof(nid))
	nid.Hwnd = t.hwnd
	nid.ID = 1
	nid.Flags = nifMessage | nifIcon | nifTip
	nid.CallbackMessage = wmTrayCallback

	tip := "gemini-pc-mcp - Active (right-click for controls)"
	nid.Icon = t.iconActive
	if paused {
		tip = "gemini-pc-mcp - PAUSED (kill-switch engaged)"
		nid.Icon = t.iconPaused
	}
	u16, _ := windows.UTF16FromString(tip)
	copy(nid.Tip[:len(nid.Tip)-1], u16)
	procShellNotifyIconW.Call(action, uintptr(unsafe.Pointer(&nid)))
}

func (t *winTray) showContextMenu() {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)

	paused := false
	if t.cb.IsPaused != nil {
		paused = t.cb.IsPaused()
	}

	header := "gemini-pc-mcp  (Active)"
	pauseLabel := "Pause Remote Access"
	if paused {
		header = "gemini-pc-mcp  (PAUSED)"
		pauseLabel = "Resume Remote Access"
	}

	appendMenuItem(menu, mfGrayed|mfString, 0, header)
	appendMenuItem(menu, mfSeparator, 0, "")
	appendMenuItem(menu, mfString, cmdPauseToggle, pauseLabel)
	appendMenuItem(menu, mfString, cmdDashboard, "Open Control Dashboard")
	appendMenuItem(menu, mfString, cmdCopyURL, "Copy MCP URL")
	appendMenuItem(menu, mfString, cmdCopyPIN, "Copy Pairing PIN")
	appendMenuItem(menu, mfSeparator, 0, "")
	appendMenuItem(menu, mfString, cmdQuit, "Quit")

	var pt winPoint
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	// Required by Win32 (KB135788) so clicking outside the popup menu dismisses it reliably.
	procSetForegroundWindow.Call(t.hwnd)

	cmd, _, _ := procTrackPopupMenu.Call(
		menu,
		tpmRightButton|tpmBottomAlign|tpmReturnCmd,
		uintptr(pt.X),
		uintptr(pt.Y),
		0,
		t.hwnd,
		0,
	)
	procPostMessageW.Call(t.hwnd, wmNull, 0, 0)

	switch cmd {
	case cmdPauseToggle:
		if t.cb.TogglePause != nil {
			nowPaused := t.cb.TogglePause()
			t.lastPaused = nowPaused
			t.updateNotifyIcon(nimModify, nowPaused)
		}
	case cmdDashboard:
		if t.cb.OpenDashboard != nil {
			go t.cb.OpenDashboard()
		}
	case cmdCopyURL:
		if t.cb.CopyMCPURL != nil {
			go t.cb.CopyMCPURL()
		}
	case cmdCopyPIN:
		if t.cb.CopyPIN != nil {
			go t.cb.CopyPIN()
		}
	case cmdQuit:
		if t.cb.Quit != nil {
			go t.cb.Quit()
		}
	}
}

func appendMenuItem(menu, flags, id uintptr, label string) {
	if label == "" {
		procAppendMenuW.Call(menu, flags, id, 0)
		return
	}
	ptr, _ := windows.UTF16PtrFromString(label)
	procAppendMenuW.Call(menu, flags, id, uintptr(unsafe.Pointer(ptr)))
}

// createDotIcon synthesizes a crisp 32x32 RGBA tray icon in memory with zero external files.
func createDotIcon(ringR, ringG, ringB, coreR, coreG, coreB uint8) uintptr {
	const sz = 32
	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return 0
	}
	defer procReleaseDC.Call(0, screenDC)

	var bi bitmapInfo
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	bi.Header.Width = sz
	bi.Header.Height = -sz
	bi.Header.Planes = 1
	bi.Header.BitCount = 32
	bi.Header.Compression = biRGB

	var bitsPtr unsafe.Pointer
	hColor, _, _ := procCreateDIBSection.Call(screenDC, uintptr(unsafe.Pointer(&bi)), dibRGBColors, uintptr(unsafe.Pointer(&bitsPtr)), 0, 0)
	if hColor == 0 || bitsPtr == nil {
		if hColor != 0 {
			procDeleteObject.Call(hColor)
		}
		return 0
	}
	defer procDeleteObject.Call(hColor)

	pix := unsafe.Slice((*byte)(bitsPtr), sz*sz*4)
	cx, cy := float64(sz-1)/2.0, float64(sz-1)/2.0
	for y := 0; y < sz; y++ {
		for x := 0; x < sz; x++ {
			d := math.Hypot(float64(x)-cx, float64(y)-cy)
			var r, g, b, a float64
			switch {
			case d <= 6.5:
				r, g, b, a = float64(coreR), float64(coreG), float64(coreB), 1.0
			case d <= 10.5:
				r, g, b, a = 17, 22, 31, 1.0 // dark inner ring
			case d <= 14.2:
				r, g, b, a = float64(ringR), float64(ringG), float64(ringB), 1.0
			case d <= 15.2:
				r, g, b, a = float64(ringR), float64(ringG), float64(ringB), 15.2-d
			}
			if a > 0 {
				idx := (y*sz + x) * 4
				pix[idx+0] = uint8(b)
				pix[idx+1] = uint8(g)
				pix[idx+2] = uint8(r)
				pix[idx+3] = uint8(a * 255)
			}
		}
	}

	hMask, _, _ := procCreateBitmap.Call(sz, sz, 1, 1, 0)
	if hMask == 0 {
		return 0
	}
	defer procDeleteObject.Call(hMask)

	ii := iconInfo{
		FIcon:    1,
		HbmMask:  hMask,
		HbmColor: hColor,
	}
	hIcon, _, _ := procCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	return hIcon
}
