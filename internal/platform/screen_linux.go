//go:build linux

package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/bits"
	"sort"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"
)

func (b *linuxBackend) ListDisplays(ctx context.Context) ([]DisplayInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, screen, err := openX11()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	displays, err := x11Displays(conn, screen)
	if err != nil {
		return nil, err
	}
	return displays, nil
}

func x11Displays(conn *xgb.Conn, screen *xproto.ScreenInfo) ([]DisplayInfo, error) {
	fallback := []DisplayInfo{{
		Index: 0, Name: "X11 screen", Primary: true,
		Width: int(screen.WidthInPixels), Height: int(screen.HeightInPixels), ScaleFactor: 1,
	}}
	if err := randr.Init(conn); err != nil {
		return fallback, nil
	}
	reply, err := randr.GetMonitors(conn, screen.Root, true).Reply()
	if err != nil || len(reply.Monitors) == 0 {
		return fallback, nil
	}
	nameCookies := make([]xproto.GetAtomNameCookie, len(reply.Monitors))
	for i, monitor := range reply.Monitors {
		nameCookies[i] = xproto.GetAtomName(conn, monitor.Name)
	}
	displays := make([]DisplayInfo, 0, len(reply.Monitors))
	for i, monitor := range reply.Monitors {
		name := "X11 monitor"
		if atomName, err := nameCookies[i].Reply(); err == nil && atomName.Name != "" {
			name = atomName.Name
		}
		displays = append(displays, DisplayInfo{
			Index:       len(displays),
			Name:        name,
			Primary:     monitor.Primary,
			X:           int(monitor.X),
			Y:           int(monitor.Y),
			Width:       int(monitor.Width),
			Height:      int(monitor.Height),
			ScaleFactor: 1,
		})
	}
	return primaryDisplayFirst(displays), nil
}

func primaryDisplayFirst(displays []DisplayInfo) []DisplayInfo {
	sort.SliceStable(displays, func(i, j int) bool {
		return displays[i].Primary && !displays[j].Primary
	})
	for i := range displays {
		displays[i].Index = i
	}
	return displays
}

func (b *linuxBackend) CaptureScreen(ctx context.Context, opts ScreenCaptureOptions) (*ScreenCaptureResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.WindowHandle > uint64(^uint32(0)) {
		return nil, fmt.Errorf("window handle %#x is outside the X11 window ID range", opts.WindowHandle)
	}
	conn, screen, err := openX11()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	var drawable xproto.Drawable = xproto.Drawable(screen.Root)
	var srcX, srcY, srcW, srcH int
	var captureX, captureY int
	switch {
	case opts.WindowHandle != 0:
		drawable = xproto.Drawable(opts.WindowHandle)
		geometry, err := xproto.GetGeometry(conn, drawable).Reply()
		if err != nil {
			return nil, fmt.Errorf("get window geometry: %w", err)
		}
		origin, err := xproto.TranslateCoordinates(conn, xproto.Window(drawable), screen.Root, 0, 0).Reply()
		if err != nil {
			return nil, fmt.Errorf("translate window coordinates: %w", err)
		}
		windowX, windowY := int(origin.DstX), int(origin.DstY)
		windowW, windowH := int(geometry.Width), int(geometry.Height)
		if windowW == 0 || windowH == 0 {
			return nil, errors.New("window has zero dimensions (it may be minimized)")
		}
		var ok bool
		captureX, captureY, srcX, srcY, srcW, srcH, ok = clipWindowCapture(
			windowX, windowY, windowW, windowH,
			int(screen.WidthInPixels), int(screen.HeightInPixels),
		)
		if !ok {
			return nil, errors.New("window has no visible area inside the X11 root window")
		}
	case opts.RegionW > 0 && opts.RegionH > 0:
		srcX, srcY, srcW, srcH = opts.RegionX, opts.RegionY, opts.RegionW, opts.RegionH
		captureX, captureY = srcX, srcY
	case opts.DisplayIndex < 0:
		srcW, srcH = int(screen.WidthInPixels), int(screen.HeightInPixels)
		captureX, captureY = 0, 0
	default:
		displays, err := x11Displays(conn, screen)
		if err != nil {
			return nil, err
		}
		if opts.DisplayIndex >= len(displays) {
			return nil, fmt.Errorf("display_index %d out of range (found %d displays)", opts.DisplayIndex, len(displays))
		}
		display := displays[opts.DisplayIndex]
		srcX, srcY, srcW, srcH = display.X, display.Y, display.Width, display.Height
		captureX, captureY = srcX, srcY
	}

	if srcW <= 0 || srcH <= 0 || srcW > 65535 || srcH > 65535 {
		return nil, fmt.Errorf("invalid capture dimensions %dx%d", srcW, srcH)
	}
	if int64(srcW)*int64(srcH) > 16*1024*1024 {
		return nil, errors.New("capture exceeds the 16-megapixel X11 safety limit")
	}
	if captureX < -32768 || captureX > 32767 || captureY < -32768 || captureY > 32767 {
		return nil, fmt.Errorf("capture origin (%d,%d) is outside the X11 coordinate range", captureX, captureY)
	}
	if drawable == xproto.Drawable(screen.Root) {
		if captureX < 0 || captureY < 0 || captureX+srcW > int(screen.WidthInPixels) || captureY+srcH > int(screen.HeightInPixels) {
			return nil, errors.New("capture region extends outside the X11 root window")
		}
	}

	reply, err := xproto.GetImage(conn, xproto.ImageFormatZPixmap, drawable, int16(captureX), int16(captureY), uint16(srcW), uint16(srcH), ^uint32(0)).Reply()
	if err != nil {
		return nil, fmt.Errorf("capture X11 image: %w", err)
	}
	img, err := decodeX11Image(conn, screen, reply.Visual, reply.Depth, reply.Data, srcW, srcH)
	if err != nil {
		return nil, err
	}

	maxWidth := opts.MaxWidth
	if maxWidth <= 0 {
		maxWidth = 1280
	}
	if maxWidth > 3840 {
		maxWidth = 3840
	}
	if srcW > maxWidth {
		newHeight := int(math.Round(float64(srcH) * float64(maxWidth) / float64(srcW)))
		img = resizeBilinear(img, maxWidth, max(1, newHeight))
	}

	quality := opts.Quality
	if quality <= 0 {
		quality = 75
	}
	if quality > 95 {
		quality = 95
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("encode X11 screenshot: %w", err)
	}
	imageWidth, imageHeight := img.Bounds().Dx(), img.Bounds().Dy()
	return &ScreenCaptureResult{
		JPEG:         encoded.Bytes(),
		MIMEType:     "image/jpeg",
		ImageWidth:   imageWidth,
		ImageHeight:  imageHeight,
		OriginX:      srcX,
		OriginY:      srcY,
		SourceWidth:  srcW,
		SourceHeight: srcH,
		ScaleX:       math.Round(float64(srcW)/float64(imageWidth)*10000) / 10000,
		ScaleY:       math.Round(float64(srcH)/float64(imageHeight)*10000) / 10000,
	}, nil
}

func clipWindowCapture(windowX, windowY, windowW, windowH, rootW, rootH int) (captureX, captureY, originX, originY, width, height int, ok bool) {
	left := max(windowX, 0)
	top := max(windowY, 0)
	right := min(windowX+windowW, rootW)
	bottom := min(windowY+windowH, rootH)
	if right <= left || bottom <= top {
		return 0, 0, 0, 0, 0, 0, false
	}
	return left - windowX, top - windowY, left, top, right - left, bottom - top, true
}

func decodeX11Image(conn *xgb.Conn, screen *xproto.ScreenInfo, visualID xproto.Visualid, depth byte, data []byte, width, height int) (*image.RGBA, error) {
	setup := xproto.Setup(conn)
	var format *xproto.Format
	for i := range setup.PixmapFormats {
		if setup.PixmapFormats[i].Depth == depth {
			format = &setup.PixmapFormats[i]
			break
		}
	}
	if format == nil || format.BitsPerPixel == 0 || format.ScanlinePad == 0 {
		return nil, fmt.Errorf("unsupported X11 pixmap format (depth %d)", depth)
	}
	var visual *xproto.VisualInfo
	if visualID == 0 {
		visualID = screen.RootVisual
	}
	for _, allowed := range screen.AllowedDepths {
		for i := range allowed.Visuals {
			if allowed.Visuals[i].VisualId == visualID {
				visual = &allowed.Visuals[i]
				break
			}
		}
		if visual != nil {
			break
		}
	}
	if visual == nil {
		return nil, errors.New("could not find the X11 drawable visual")
	}
	bytesPerPixel := int(format.BitsPerPixel+7) / 8
	stride := ((width*int(format.BitsPerPixel) + int(format.ScanlinePad) - 1) / int(format.ScanlinePad)) * (int(format.ScanlinePad) / 8)
	if bytesPerPixel < 2 || bytesPerPixel > 4 || stride*height > len(data) {
		return nil, fmt.Errorf("unexpected X11 image data size: got %d bytes for %dx%d", len(data), width, height)
	}

	img := image.NewRGBA(image.Rect(0, 0, width, height))
	decodeX11Pixels(
		img.Pix, data, width, height, stride, bytesPerPixel,
		setup.ImageByteOrder == xproto.ImageOrderLSBFirst,
		visual.RedMask, visual.GreenMask, visual.BlueMask,
	)
	return img, nil
}

func decodeX11Pixels(dst, data []byte, width, height, stride, bytesPerPixel int, lsbFirst bool, redMask, greenMask, blueMask uint32) {
	dstStride := width * 4
	if lsbFirst && bytesPerPixel == 4 && redMask == 0x00ff0000 && greenMask == 0x0000ff00 && blueMask == 0x000000ff {
		for y := 0; y < height; y++ {
			srcRow := data[y*stride : y*stride+width*4]
			dstRow := dst[y*dstStride : y*dstStride+dstStride]
			for x := 0; x < dstStride; x += 4 {
				dstRow[x] = srcRow[x+2]
				dstRow[x+1] = srcRow[x+1]
				dstRow[x+2] = srcRow[x]
				dstRow[x+3] = 255
			}
		}
		return
	}
	if lsbFirst && bytesPerPixel == 4 && redMask == 0x000000ff && greenMask == 0x0000ff00 && blueMask == 0x00ff0000 {
		for y := 0; y < height; y++ {
			srcRow := data[y*stride : y*stride+width*4]
			dstRow := dst[y*dstStride : y*dstStride+dstStride]
			for x := 0; x < dstStride; x += 4 {
				dstRow[x] = srcRow[x]
				dstRow[x+1] = srcRow[x+1]
				dstRow[x+2] = srcRow[x+2]
				dstRow[x+3] = 255
			}
		}
		return
	}

	rShift, rMax := maskShiftMax(redMask)
	gShift, gMax := maskShiftMax(greenMask)
	bShift, bMax := maskShiftMax(blueMask)
	for y := 0; y < height; y++ {
		srcBase := y * stride
		dstBase := y * dstStride
		for x := 0; x < width; x++ {
			offset := srcBase + x*bytesPerPixel
			var pixel uint32
			if lsbFirst {
				for i := 0; i < bytesPerPixel; i++ {
					pixel |= uint32(data[offset+i]) << (8 * i)
				}
			} else {
				for i := 0; i < bytesPerPixel; i++ {
					pixel = pixel<<8 | uint32(data[offset+i])
				}
			}
			di := dstBase + x*4
			dst[di] = scaleX11Component(pixel, redMask, rShift, rMax)
			dst[di+1] = scaleX11Component(pixel, greenMask, gShift, gMax)
			dst[di+2] = scaleX11Component(pixel, blueMask, bShift, bMax)
			dst[di+3] = 255
		}
	}
}

func maskShiftMax(mask uint32) (uint, uint64) {
	if mask == 0 {
		return 0, 0
	}
	shift := uint(bits.TrailingZeros32(mask))
	return shift, uint64(mask >> shift)
}

func scaleX11Component(pixel, mask uint32, shift uint, maxValue uint64) uint8 {
	if maxValue == 0 {
		return 0
	}
	value := uint64((pixel & mask) >> shift)
	if maxValue == 255 {
		return uint8(value)
	}
	return uint8((value*255 + maxValue/2) / maxValue)
}

func colorFromX11Pixel(pixel, redMask, greenMask, blueMask uint32) color.RGBA {
	return color.RGBA{
		R: x11ColorComponent(pixel, redMask),
		G: x11ColorComponent(pixel, greenMask),
		B: x11ColorComponent(pixel, blueMask),
		A: 255,
	}
}

func x11ColorComponent(pixel, mask uint32) uint8 {
	if mask == 0 {
		return 0
	}
	shift := bits.TrailingZeros32(mask)
	value := (pixel & mask) >> shift
	maxValue := mask >> shift
	return uint8((uint64(value)*255 + uint64(maxValue)/2) / uint64(maxValue))
}
