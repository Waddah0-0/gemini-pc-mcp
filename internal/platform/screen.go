package platform

import (
	"image"
	"math"
	"runtime"
	"sync"
)

type xTap struct {
	i0 int
	i1 int
	wx uint32
}

var xTapPool = sync.Pool{
	New: func() any {
		s := make([]xTap, 0, 1920)
		return &s
	},
}

func acquireXTaps(n int) (*[]xTap, []xTap) {
	p := xTapPool.Get().(*[]xTap)
	s := *p
	if cap(s) < n {
		s = make([]xTap, n)
	} else {
		s = s[:n]
	}
	*p = s
	return p, s
}

func releaseXTaps(p *[]xTap) {
	if cap(*p) <= 8192 {
		xTapPool.Put(p)
	}
}

func computeXTaps(taps []xTap, srcW, dstW int) {
	xRatio := float64(srcW-1) / float64(max(dstW-1, 1))
	for x := 0; x < dstW; x++ {
		sx := float64(x) * xRatio
		x0 := int(sx)
		x1 := min(x0+1, srcW-1)
		taps[x] = xTap{
			i0: x0 * 4,
			i1: x1 * 4,
			wx: uint32((sx - float64(x0)) * 256.0),
		}
	}
}

func parallelRows(totalRows, totalPixels int, fn func(yStart, yEnd int)) {
	workers := 1
	if totalPixels >= 64*1024 && totalRows >= 16 {
		workers = min(runtime.NumCPU(), 4)
		if workers > totalRows {
			workers = totalRows
		}
	}
	if workers <= 1 {
		fn(0, totalRows)
		return
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		y0 := w * totalRows / workers
		y1 := (w + 1) * totalRows / workers
		go func(start, end int) {
			defer wg.Done()
			fn(start, end)
		}(y0, y1)
	}
	wg.Wait()
}

func resizeBilinear(src *image.RGBA, dstW, dstH int) *image.RGBA {
	if src == nil || dstW <= 0 || dstH <= 0 {
		return image.NewRGBA(image.Rectangle{})
	}
	srcB := src.Bounds()
	srcW, srcH := srcB.Dx(), srcB.Dy()
	if srcW <= 0 || srcH <= 0 {
		return image.NewRGBA(image.Rectangle{})
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	srcPix := src.Pix[src.PixOffset(srcB.Min.X, srcB.Min.Y):]
	resizeBilinearCore(srcPix, src.Stride, srcW, srcH, dst, dstW, dstH, false)
	return dst
}

// resizeBilinearBGRX downscales a tightly-packed 32-bit BGRX buffer directly into
// an opaque RGBA destination image, avoiding an intermediate full-frame RGBA copy.
// If dst is nil or has different dimensions, a new *image.RGBA is allocated.
func resizeBilinearBGRX(src []byte, srcW, srcH, dstW, dstH int, dst *image.RGBA) *image.RGBA {
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 || len(src) < srcW*srcH*4 {
		return image.NewRGBA(image.Rectangle{})
	}
	if dst == nil || dst.Bounds().Dx() != dstW || dst.Bounds().Dy() != dstH {
		dst = image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	}
	resizeBilinearCore(src, srcW*4, srcW, srcH, dst, dstW, dstH, true)
	return dst
}

func resizeBilinearCore(srcPix []byte, srcStride, srcW, srcH int, dst *image.RGBA, dstW, dstH int, swapBR bool) {
	tapPtr, taps := acquireXTaps(dstW)
	defer releaseXTaps(tapPtr)
	computeXTaps(taps, srcW, dstW)

	dstPix := dst.Pix
	dstStride := dst.Stride
	yRatio := float64(srcH-1) / float64(max(dstH-1, 1))
	srcRowLen := srcW * 4
	dstRowLen := dstW * 4

	parallelRows(dstH, dstW*dstH, func(yStart, yEnd int) {
		for y := yStart; y < yEnd; y++ {
			sy := float64(y) * yRatio
			y0 := int(sy)
			y1 := min(y0+1, srcH-1)
			wy := uint32((sy - float64(y0)) * 256.0)
			iwy := 256 - wy

			row0 := srcPix[y0*srcStride : y0*srcStride+srcRowLen]
			row1 := srcPix[y1*srcStride : y1*srcStride+srcRowLen]
			dRow := dstPix[y*dstStride : y*dstStride+dstRowLen]

			if swapBR {
				for x, t := range taps {
					wx := t.wx
					iwx := 256 - wx
					i0, i1 := t.i0, t.i1
					di := x * 4

					b0 := uint32(row0[i0])*iwx + uint32(row0[i1])*wx
					b1 := uint32(row1[i0])*iwx + uint32(row1[i1])*wx
					g0 := uint32(row0[i0+1])*iwx + uint32(row0[i1+1])*wx
					g1 := uint32(row1[i0+1])*iwx + uint32(row1[i1+1])*wx
					r0 := uint32(row0[i0+2])*iwx + uint32(row0[i1+2])*wx
					r1 := uint32(row1[i0+2])*iwx + uint32(row1[i1+2])*wx

					dRow[di] = uint8((r0*iwy + r1*wy + 32768) >> 16)
					dRow[di+1] = uint8((g0*iwy + g1*wy + 32768) >> 16)
					dRow[di+2] = uint8((b0*iwy + b1*wy + 32768) >> 16)
					dRow[di+3] = 255
				}
			} else {
				for x, t := range taps {
					wx := t.wx
					iwx := 256 - wx
					i0, i1 := t.i0, t.i1
					di := x * 4

					r0 := uint32(row0[i0])*iwx + uint32(row0[i1])*wx
					r1 := uint32(row1[i0])*iwx + uint32(row1[i1])*wx
					g0 := uint32(row0[i0+1])*iwx + uint32(row0[i1+1])*wx
					g1 := uint32(row1[i0+1])*iwx + uint32(row1[i1+1])*wx
					b0 := uint32(row0[i0+2])*iwx + uint32(row0[i1+2])*wx
					b1 := uint32(row1[i0+2])*iwx + uint32(row1[i1+2])*wx

					dRow[di] = uint8((r0*iwy + r1*wy + 32768) >> 16)
					dRow[di+1] = uint8((g0*iwy + g1*wy + 32768) >> 16)
					dRow[di+2] = uint8((b0*iwy + b1*wy + 32768) >> 16)
					dRow[di+3] = 255
				}
			}
		}
	})
}

// copyBGRXToRGBA converts a tightly-packed 32-bit BGRX buffer into an opaque RGBA image in parallel.
func copyBGRXToRGBA(src []byte, w, h int, dst *image.RGBA) *image.RGBA {
	if w <= 0 || h <= 0 || len(src) < w*h*4 {
		return image.NewRGBA(image.Rectangle{})
	}
	if dst == nil || dst.Bounds().Dx() != w || dst.Bounds().Dy() != h {
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	rowBytes := w * 4
	dstPix := dst.Pix
	dstStride := dst.Stride

	parallelRows(h, w*h, func(yStart, yEnd int) {
		for y := yStart; y < yEnd; y++ {
			sRow := src[y*rowBytes : (y+1)*rowBytes]
			dRow := dstPix[y*dstStride : y*dstStride+rowBytes]
			i := 0
			for ; i+15 < rowBytes; i += 16 {
				dRow[i+0], dRow[i+1], dRow[i+2], dRow[i+3] = sRow[i+2], sRow[i+1], sRow[i+0], 255
				dRow[i+4], dRow[i+5], dRow[i+6], dRow[i+7] = sRow[i+6], sRow[i+5], sRow[i+4], 255
				dRow[i+8], dRow[i+9], dRow[i+10], dRow[i+11] = sRow[i+10], sRow[i+9], sRow[i+8], 255
				dRow[i+12], dRow[i+13], dRow[i+14], dRow[i+15] = sRow[i+14], sRow[i+13], sRow[i+12], 255
			}
			for ; i+3 < rowBytes; i += 4 {
				dRow[i+0] = sRow[i+2]
				dRow[i+1] = sRow[i+1]
				dRow[i+2] = sRow[i+0]
				dRow[i+3] = 255
			}
		}
	})
	return dst
}

func round1(value float64) float64 {
	return math.Round(value*10) / 10
}
