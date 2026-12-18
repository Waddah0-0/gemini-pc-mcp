package platform

import (
	"image"
	"math"
)

func resizeBilinear(src *image.RGBA, dstW, dstH int) *image.RGBA {
	srcB := src.Bounds()
	srcW, srcH := srcB.Dx(), srcB.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))

	xRatio := float64(srcW-1) / float64(max(dstW-1, 1))
	yRatio := float64(srcH-1) / float64(max(dstH-1, 1))

	for y := 0; y < dstH; y++ {
		sy := float64(y) * yRatio
		y0 := int(sy)
		y1 := min(y0+1, srcH-1)
		wy := sy - float64(y0)

		for x := 0; x < dstW; x++ {
			sx := float64(x) * xRatio
			x0 := int(sx)
			x1 := min(x0+1, srcW-1)
			wx := sx - float64(x0)

			i00 := y0*src.Stride + x0*4
			i10 := y0*src.Stride + x1*4
			i01 := y1*src.Stride + x0*4
			i11 := y1*src.Stride + x1*4

			di := y*dst.Stride + x*4
			for c := 0; c < 3; c++ {
				top := float64(src.Pix[i00+c])*(1-wx) + float64(src.Pix[i10+c])*wx
				bot := float64(src.Pix[i01+c])*(1-wx) + float64(src.Pix[i11+c])*wx
				dst.Pix[di+c] = uint8(math.Round(top*(1-wy) + bot*wy))
			}
			dst.Pix[di+3] = 255
		}
	}
	return dst
}

func round1(value float64) float64 {
	return math.Round(value*10) / 10
}
