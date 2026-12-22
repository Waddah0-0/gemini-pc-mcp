package platform

import (
	"image"
	"math"
)

func resizeBilinear(src *image.RGBA, dstW, dstH int) *image.RGBA {
	srcB := src.Bounds()
	srcW, srcH := srcB.Dx(), srcB.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}

	// Precompute X source indices and 8-bit fractional weights for fast fixed-point bilinear resampling.
	x0s := make([]int, dstW)
	x1s := make([]int, dstW)
	wxs := make([]uint32, dstW)
	xRatio := float64(srcW-1) / float64(max(dstW-1, 1))
	for x := 0; x < dstW; x++ {
		sx := float64(x) * xRatio
		x0 := int(sx)
		x1 := min(x0+1, srcW-1)
		x0s[x] = x0 * 4
		x1s[x] = x1 * 4
		wxs[x] = uint32((sx - float64(x0)) * 256.0)
	}

	srcPix := src.Pix
	dstPix := dst.Pix
	srcStride := src.Stride
	dstStride := dst.Stride
	yRatio := float64(srcH-1) / float64(max(dstH-1, 1))

	for y := 0; y < dstH; y++ {
		sy := float64(y) * yRatio
		y0 := int(sy)
		y1 := min(y0+1, srcH-1)
		wy := uint32((sy - float64(y0)) * 256.0)
		iwy := 256 - wy

		row0 := y0 * srcStride
		row1 := y1 * srcStride
		dstRow := y * dstStride

		for x := 0; x < dstW; x++ {
			wx := wxs[x]
			iwx := 256 - wx
			i00 := row0 + x0s[x]
			i10 := row0 + x1s[x]
			i01 := row1 + x0s[x]
			i11 := row1 + x1s[x]
			di := dstRow + x*4

			r0 := uint32(srcPix[i00])*iwx + uint32(srcPix[i10])*wx
			r1 := uint32(srcPix[i01])*iwx + uint32(srcPix[i11])*wx
			dstPix[di] = uint8((r0*iwy + r1*wy + 32768) >> 16)

			g0 := uint32(srcPix[i00+1])*iwx + uint32(srcPix[i10+1])*wx
			g1 := uint32(srcPix[i01+1])*iwx + uint32(srcPix[i11+1])*wx
			dstPix[di+1] = uint8((g0*iwy + g1*wy + 32768) >> 16)

			b0 := uint32(srcPix[i00+2])*iwx + uint32(srcPix[i10+2])*wx
			b1 := uint32(srcPix[i01+2])*iwx + uint32(srcPix[i11+2])*wx
			dstPix[di+2] = uint8((b0*iwy + b1*wy + 32768) >> 16)

			dstPix[di+3] = 255
		}
	}
	return dst
}

func round1(value float64) float64 {
	return math.Round(value*10) / 10
}
