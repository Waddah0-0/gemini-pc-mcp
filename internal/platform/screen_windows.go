//go:build windows

package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")
	shcore = windows.NewLazySystemDLL("shcore.dll")

	procEnumDisplayMonitors = user32.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW     = user32.NewProc("GetMonitorInfoW")
	procMonitorFromWindow   = user32.NewProc("MonitorFromWindow")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procGetDC               = user32.NewProc("GetDC")
	procReleaseDC           = user32.NewProc("ReleaseDC")
	procPrintWindow         = user32.NewProc("PrintWindow")
	procGetWindowRect       = user32.NewProc("GetWindowRect")

	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procBitBlt             = gdi32.NewProc("BitBlt")
	procGdiFlush           = gdi32.NewProc("GdiFlush")

	procGetDpiForMonitor       = shcore.NewProc("GetDpiForMonitor")
	procSetProcessDpiAwareness = shcore.NewProc("SetProcessDpiAwareness")
)

const (
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79

	srcCopy                 = 0x00CC0020
	captureBlt              = 0x40000000
	biRGB                   = 0
	dibRGBColors            = 0
	monitorInfoPrimary      = 1
	monitorDefaultToNearest = 2
	mdtEffectiveDPI         = 0
	pwRenderFull            = 0x00000002
)

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type monitorInfoExW struct {
	Size    uint32
	Monitor winRect
	Work    winRect
	Flags   uint32
	Device  [32]uint16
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

// Package-level callback registration prevents Go's 2000-slot Windows callback table exhaustion.
type enumMonitorsState struct {
	hasDpi   bool
	displays []DisplayInfo
}

var (
	enumMonOnce sync.Once
	enumMonCB   uintptr
	enumMonSeq  atomic.Uintptr
	enumMonMap  sync.Map
)

func getEnumMonitorsCB() uintptr {
	enumMonOnce.Do(func() {
		enumMonCB = syscall.NewCallback(enumMonitorsProc)
	})
	return enumMonCB
}

func enumMonitorsProc(hMon uintptr, _ uintptr, _ uintptr, dwData uintptr) uintptr {
	v, ok := enumMonMap.Load(dwData)
	if !ok {
		return 0
	}
	st := v.(*enumMonitorsState)
	var mi monitorInfoExW
	mi.Size = uint32(unsafe.Sizeof(mi))
	if r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 {
		scale := 1.0
		if st.hasDpi {
			var dpiX, dpiY uint32
			hr, _, _ := procGetDpiForMonitor.Call(hMon, mdtEffectiveDPI, uintptr(unsafe.Pointer(&dpiX)), uintptr(unsafe.Pointer(&dpiY)))
			if hr == 0 && dpiX > 0 {
				scale = math.Round(float64(dpiX)/96.0*100) / 100
			}
		}
		st.displays = append(st.displays, DisplayInfo{
			Index:       len(st.displays),
			Name:        windows.UTF16ToString(mi.Device[:]),
			Primary:     (mi.Flags & monitorInfoPrimary) != 0,
			X:           int(mi.Monitor.Left),
			Y:           int(mi.Monitor.Top),
			Width:       int(mi.Monitor.Right - mi.Monitor.Left),
			Height:      int(mi.Monitor.Bottom - mi.Monitor.Top),
			ScaleFactor: scale,
		})
	}
	return 1
}

// ListDisplays enumerates all connected Windows monitors with physical bounds and DPI scale factors.
// Results are cached briefly so repeated screenshots and gui_batch captures skip monitor enumeration.
func (b *windowsBackend) ListDisplays(_ context.Context) ([]DisplayInfo, error) {
	const displayCacheTTL = 2 * time.Second
	b.displayMu.Lock()
	defer b.displayMu.Unlock()
	if len(b.displays) > 0 && time.Since(b.displaysAt) < displayCacheTTL {
		return append([]DisplayInfo(nil), b.displays...), nil
	}

	displays, err := enumerateDisplays()
	if err != nil {
		return nil, err
	}
	b.displays = append([]DisplayInfo(nil), displays...)
	b.displaysAt = time.Now()
	return displays, nil
}

func enumerateDisplays() ([]DisplayInfo, error) {
	st := &enumMonitorsState{
		hasDpi: procGetDpiForMonitor.Find() == nil,
	}
	id := enumMonSeq.Add(1)
	enumMonMap.Store(id, st)
	defer enumMonMap.Delete(id)

	procEnumDisplayMonitors.Call(0, 0, getEnumMonitorsCB(), id)
	displays := st.displays
	if len(displays) == 0 {
		return nil, errors.New("no displays found")
	}
	// Guarantee primary monitor is always Index 0 regardless of EnumDisplayMonitors order.
	for i := range displays {
		if displays[i].Primary && i != 0 {
			displays[0], displays[i] = displays[i], displays[0]
			break
		}
	}
	for i := range displays {
		displays[i].Index = i
	}
	return displays, nil
}

// Pool of *image.RGBA buffers reused across screenshots to avoid multi-MB GC churn.
const maxPooledRGBABytes = 16 << 20

var rgbaPool = sync.Pool{
	New: func() any {
		return &image.RGBA{}
	},
}

func acquireRGBA(w, h int) *image.RGBA {
	img := rgbaPool.Get().(*image.RGBA)
	need := w * h * 4
	if cap(img.Pix) < need {
		img.Pix = make([]byte, need)
	} else {
		img.Pix = img.Pix[:need]
	}
	img.Stride = w * 4
	img.Rect = image.Rect(0, 0, w, h)
	return img
}

func releaseRGBA(img *image.RGBA) {
	if img == nil || cap(img.Pix) > maxPooledRGBABytes {
		return
	}
	rgbaPool.Put(img)
}

// captureCache reuses a single memory DC and top-down 32-bit DIB section across captures
// of the same dimensions, avoiding repeated multi-MB kernel allocations and page faults.
type captureCache struct {
	mu      sync.Mutex
	memDC   uintptr
	bitmap  uintptr
	prevBmp uintptr
	bits    unsafe.Pointer
	w       int
	h       int
}

func (c *captureCache) resetLocked() {
	if c.memDC != 0 && c.prevBmp != 0 {
		procSelectObject.Call(c.memDC, c.prevBmp)
		c.prevBmp = 0
	}
	if c.bitmap != 0 {
		procDeleteObject.Call(c.bitmap)
		c.bitmap = 0
	}
	if c.memDC != 0 {
		procDeleteDC.Call(c.memDC)
		c.memDC = 0
	}
	c.bits = nil
	c.w = 0
	c.h = 0
}

func (c *captureCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetLocked()
}

func (c *captureCache) ensureDIBLocked(screenDC uintptr, w, h int) error {
	if c.memDC != 0 && c.bitmap != 0 && c.bits != nil && c.w == w && c.h == h {
		return nil
	}
	c.resetLocked()

	var bi bitmapInfo
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	bi.Header.Width = int32(w)
	bi.Header.Height = -int32(h)
	bi.Header.Planes = 1
	bi.Header.BitCount = 32
	bi.Header.Compression = biRGB
	var bits unsafe.Pointer
	bitmap, _, err := procCreateDIBSection.Call(
		screenDC, uintptr(unsafe.Pointer(&bi)), dibRGBColors,
		uintptr(unsafe.Pointer(&bits)), 0, 0,
	)
	if bitmap == 0 {
		return captureError("CreateDIBSection", err)
	}
	if bits == nil {
		procDeleteObject.Call(bitmap)
		return errors.New("CreateDIBSection returned a nil pixel buffer")
	}

	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		procDeleteObject.Call(bitmap)
		return errors.New("CreateCompatibleDC failed")
	}
	previous, _, _ := procSelectObject.Call(memDC, bitmap)
	if previous == 0 || previous == ^uintptr(0) {
		procDeleteDC.Call(memDC)
		procDeleteObject.Call(bitmap)
		return errors.New("SelectObject failed for capture bitmap")
	}

	c.memDC = memDC
	c.bitmap = bitmap
	c.prevBmp = previous
	c.bits = bits
	c.w = w
	c.h = h
	return nil
}

// captureScaled captures into the cached DIB and converts directly from BGRX into a
// pooled RGBA image at target dimensions (dstW x dstH), avoiding any full-res RGBA copy.
func (c *captureCache) captureScaled(w, h, dstW, dstH int, draw func(screenDC, memDC uintptr) error) (*image.RGBA, error) {
	if w <= 0 || h <= 0 || w > maxCapturePixels/h {
		return nil, fmt.Errorf("invalid capture size %dx%d: expected positive dimensions up to %d pixels total", w, h, maxCapturePixels)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return nil, errors.New("GetDC failed")
	}
	defer procReleaseDC.Call(0, screenDC)

	if err := c.ensureDIBLocked(screenDC, w, h); err != nil {
		return nil, err
	}

	if err := draw(screenDC, c.memDC); err != nil {
		return nil, err
	}
	if ok, _, _ := procGdiFlush.Call(); ok == 0 {
		return nil, errors.New("GdiFlush failed during screen capture")
	}

	src := unsafe.Slice((*byte)(c.bits), w*h*4)
	dst := acquireRGBA(dstW, dstH)
	if dstW != w || dstH != h {
		resizeBilinearBGRX(src, w, h, dstW, dstH, dst)
	} else {
		copyBGRXToRGBA(src, w, h, dst)
	}
	return dst, nil
}

// CaptureScreen captures a display, virtual desktop, region, or window and returns a compressed JPEG
// alongside exact coordinate mapping metadata.
func (b *windowsBackend) CaptureScreen(ctx context.Context, opts ScreenCaptureOptions) (*ScreenCaptureResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	maxW := opts.MaxWidth
	if maxW <= 0 {
		maxW = 1280
	}
	if maxW > 3840 {
		maxW = 3840
	}
	quality := opts.Quality
	if quality <= 0 {
		quality = 75
	}
	if quality > 95 {
		quality = 95
	}

	var srcX, srcY, srcW, srcH int
	var draw func(screenDC, memDC uintptr) error

	if opts.WindowHandle != 0 {
		hwnd := uintptr(opts.WindowHandle)
		if r, _, _ := procIsWindow.Call(hwnd); r == 0 {
			return nil, fmt.Errorf("invalid window handle %d", opts.WindowHandle)
		}
		if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
			return nil, errors.New("window is minimized")
		}
		var r winRect
		if ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r))); ok == 0 {
			return nil, fmt.Errorf("invalid window handle %d", opts.WindowHandle)
		}
		srcX, srcY = int(r.Left), int(r.Top)
		srcW, srcH = int(r.Right-r.Left), int(r.Bottom-r.Top)
		if srcW <= 0 || srcH <= 0 {
			return nil, errors.New("window has zero dimensions (it may be minimized)")
		}
		draw = func(screenDC, memDC uintptr) error {
			if ok, _, _ := procPrintWindow.Call(hwnd, memDC, pwRenderFull); ok != 0 {
				return nil
			}
			// Fallback to desktop BitBlt over the window's rectangle.
			if srcX < math.MinInt32 || srcX > math.MaxInt32 || srcY < math.MinInt32 || srcY > math.MaxInt32 {
				return fmt.Errorf("capture origin (%d, %d) outside GDI coordinate range", srcX, srcY)
			}
			if ok, _, err := procBitBlt.Call(
				memDC, 0, 0, uintptr(srcW), uintptr(srcH),
				screenDC, uintptr(int32(srcX)), uintptr(int32(srcY)),
				srcCopy|captureBlt,
			); ok == 0 {
				return captureError("BitBlt", err)
			}
			return nil
		}
	} else if opts.RegionW > 0 && opts.RegionH > 0 {
		srcX, srcY, srcW, srcH = opts.RegionX, opts.RegionY, opts.RegionW, opts.RegionH
	} else if opts.DisplayIndex == -2 {
		// Monitor containing the active foreground window (fallback to primary monitor 0).
		found := false
		if fg, _, _ := procGetForegroundWindow.Call(); fg != 0 {
			if hMon, _, _ := procMonitorFromWindow.Call(fg, monitorDefaultToNearest); hMon != 0 {
				var mi monitorInfoExW
				mi.Size = uint32(unsafe.Sizeof(mi))
				if r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 {
					w := int(mi.Monitor.Right - mi.Monitor.Left)
					h := int(mi.Monitor.Bottom - mi.Monitor.Top)
					if w > 0 && h > 0 {
						srcX, srcY, srcW, srcH = int(mi.Monitor.Left), int(mi.Monitor.Top), w, h
						found = true
					}
				}
			}
		}
		if !found {
			displays, dErr := b.ListDisplays(ctx)
			if dErr != nil {
				return nil, dErr
			}
			d := displays[0]
			srcX, srcY, srcW, srcH = d.X, d.Y, d.Width, d.Height
		}
	} else if opts.DisplayIndex < 0 {
		// Full virtual desktop across all monitors.
		srcX = getSystemMetric(smXVirtualScreen)
		srcY = getSystemMetric(smYVirtualScreen)
		srcW = getSystemMetric(smCXVirtualScreen)
		srcH = getSystemMetric(smCYVirtualScreen)
	} else {
		displays, dErr := b.ListDisplays(ctx)
		if dErr != nil {
			return nil, dErr
		}
		idx := opts.DisplayIndex
		if idx >= len(displays) {
			return nil, fmt.Errorf("display_index %d out of range (found %d displays)", idx, len(displays))
		}
		d := displays[idx]
		srcX, srcY, srcW, srcH = d.X, d.Y, d.Width, d.Height
	}

	if draw == nil {
		if srcX < math.MinInt32 || srcX > math.MaxInt32 || srcY < math.MinInt32 || srcY > math.MaxInt32 {
			return nil, fmt.Errorf("capture origin (%d, %d) outside GDI coordinate range", srcX, srcY)
		}
		draw = func(screenDC, memDC uintptr) error {
			if ok, _, err := procBitBlt.Call(
				memDC, 0, 0, uintptr(srcW), uintptr(srcH),
				screenDC, uintptr(int32(srcX)), uintptr(int32(srcY)),
				srcCopy|captureBlt,
			); ok == 0 {
				return captureError("BitBlt", err)
			}
			return nil
		}
	}

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	dstW, dstH := srcW, srcH
	if srcW > maxW && srcW > 0 {
		dstW = maxW
		dstH = int(math.Round(float64(srcH) * (float64(maxW) / float64(srcW))))
		if dstH < 1 {
			dstH = 1
		}
	}

	finalImg, err := b.capture.captureScaled(srcW, srcH, dstW, dstH, draw)
	if err != nil {
		return nil, err
	}
	defer releaseRGBA(finalImg)

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	imgW := finalImg.Bounds().Dx()
	imgH := finalImg.Bounds().Dy()

	var buf bytes.Buffer
	buf.Grow(max(imgW*imgH/8, 16*1024))
	if err := jpeg.Encode(&buf, finalImg, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("jpeg encode: %w", err)
	}

	return &ScreenCaptureResult{
		JPEG:         buf.Bytes(),
		MIMEType:     "image/jpeg",
		ImageWidth:   imgW,
		ImageHeight:  imgH,
		OriginX:      srcX,
		OriginY:      srcY,
		SourceWidth:  srcW,
		SourceHeight: srcH,
		ScaleX:       math.Round(float64(srcW)/float64(imgW)*10000) / 10000,
		ScaleY:       math.Round(float64(srcH)/float64(imgH)*10000) / 10000,
	}, nil
}

// A zero last-error code is not a diagnostic when the API itself reports failure.
func captureError(op string, err error) error {
	if err == nil || err == syscall.Errno(0) {
		return fmt.Errorf("%s failed", op)
	}
	return fmt.Errorf("%s failed: %w", op, err)
}

// Bound both the DIB and the Go copy to 256 MiB each (enough for two 8K displays).
const maxCapturePixels = 64 << 20

// Draw into a top-down, 32-bit DIB so capture never depends on the display
// driver's native bitmap format or a GetDIBits conversion.
func captureGDI(w, h int, draw func(screenDC, memDC uintptr) error) (*image.RGBA, error) {
	// Divide before multiplying: region dimensions can come directly from a client.
	if w <= 0 || h <= 0 || w > maxCapturePixels/h {
		return nil, fmt.Errorf("invalid capture size %dx%d: expected positive dimensions up to %d pixels total", w, h, maxCapturePixels)
	}

	// ReleaseDC must run on the GetDC thread, and GdiFlush is thread-local.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return nil, errors.New("GetDC failed")
	}
	defer procReleaseDC.Call(0, screenDC)

	var bi bitmapInfo
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	bi.Header.Width = int32(w)
	bi.Header.Height = -int32(h)
	bi.Header.Planes = 1
	bi.Header.BitCount = 32
	bi.Header.Compression = biRGB
	var bits unsafe.Pointer
	bitmap, _, err := procCreateDIBSection.Call(
		screenDC, uintptr(unsafe.Pointer(&bi)), dibRGBColors,
		uintptr(unsafe.Pointer(&bits)), 0, 0,
	)
	if bitmap == 0 {
		return nil, captureError("CreateDIBSection", err)
	}
	defer procDeleteObject.Call(bitmap)
	if bits == nil {
		return nil, errors.New("CreateDIBSection returned a nil pixel buffer")
	}

	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		return nil, errors.New("CreateCompatibleDC failed")
	}
	defer procDeleteDC.Call(memDC)
	previous, _, _ := procSelectObject.Call(memDC, bitmap)
	if previous == 0 || previous == ^uintptr(0) {
		return nil, errors.New("SelectObject failed for capture bitmap")
	}
	defer procSelectObject.Call(memDC, previous)

	if err := draw(screenDC, memDC); err != nil {
		return nil, err
	}
	if ok, _, _ := procGdiFlush.Call(); ok == 0 {
		return nil, errors.New("GdiFlush failed during screen capture")
	}

	// A 32-bit DIB has no row padding. Copy BGRX into owned, opaque RGBA
	// before DeleteObject invalidates the native pixel buffer.
	src := unsafe.Slice((*byte)(bits), w*h*4)
	return copyBGRXToRGBA(src, w, h, nil), nil
}

func getSystemMetric(index int) int {
	r, _, _ := procGetSystemMetrics.Call(uintptr(index))
	return int(int32(r))
}
