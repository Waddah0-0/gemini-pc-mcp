package server

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Crisp minimal monitor + cursor pointer icon (sharp at 24px to 128px on dark and light UIs).
const serverIconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128" width="128" height="128">
  <rect x="4" y="4" width="120" height="120" rx="28" fill="#141416" stroke="#2c2c32" stroke-width="3"/>
  <rect x="24" y="28" width="80" height="54" rx="8" fill="none" stroke="#fafafa" stroke-width="6.5"/>
  <line x1="48" y1="98" x2="80" y2="98" stroke="#fafafa" stroke-width="6.5" stroke-linecap="round"/>
  <line x1="64" y1="82" x2="64" y2="98" stroke="#fafafa" stroke-width="6.5" stroke-linecap="round"/>
  <path d="M52 44 L52 70 L59.5 63.5 L65 74 L70 71.5 L64.5 61 L74 60 Z" fill="#60a5fa"/>
  <circle cx="94" cy="38" r="4.5" fill="#22c55e"/>
</svg>`

var (
	iconPNGOnce        sync.Once
	iconPNGData        []byte
	serverIconSVGBytes = []byte(serverIconSVG)
)

// serverIconPNG generates a crisp 128x128 PNG matching serverIconSVG with zero external assets.
func serverIconPNG() []byte {
	iconPNGOnce.Do(func() {
		const size = 128
		img := image.NewNRGBA(image.Rect(0, 0, size, size))

		bg := color.NRGBA{R: 20, G: 20, B: 22, A: 255}
		border := color.NRGBA{R: 48, G: 48, B: 56, A: 255}
		white := color.NRGBA{R: 250, G: 250, B: 250, A: 255}
		blue := color.NRGBA{R: 96, G: 165, B: 250, A: 255}
		green := color.NRGBA{R: 34, G: 197, B: 94, A: 255}

		// Rounded square background (4..124, rx=28).
		for y := 4; y < 124; y++ {
			for x := 4; x < 124; x++ {
				d := roundedRectSDF(float64(x)-64, float64(y)-64, 60, 60, 28)
				if d <= 0 {
					if d > -3 {
						img.SetNRGBA(x, y, border)
					} else {
						img.SetNRGBA(x, y, bg)
					}
				}
			}
		}

		// Monitor frame (24..104, 28..82, stroke 6).
		for y := 26; y <= 84; y++ {
			for x := 22; x <= 106; x++ {
				d := roundedRectSDF(float64(x)-64, float64(y)-55, 40, 27, 8)
				if math.Abs(d) <= 3.2 {
					img.SetNRGBA(x, y, white)
				}
			}
		}
		// Stand stem (x=61..67, y=82..98) and base (x=48..80, y=95..101).
		fillRect(img, 61, 82, 67, 98, white)
		fillRect(img, 48, 95, 80, 101, white)

		// Blue cursor arrow inside monitor.
		for y := 44; y <= 70; y++ {
			span := (y - 44) * 3 / 4
			if y > 62 {
				span = (70 - y)
			}
			for x := 52; x <= 52+span; x++ {
				img.SetNRGBA(x, y, blue)
			}
		}

		// Green active status dot (94, 38, r=5).
		for y := 33; y <= 43; y++ {
			for x := 89; x <= 99; x++ {
				if math.Hypot(float64(x-94), float64(y-38)) <= 4.8 {
					img.SetNRGBA(x, y, green)
				}
			}
		}

		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		iconPNGData = buf.Bytes()
	})
	return iconPNGData
}

func roundedRectSDF(px, py, bx, by, r float64) float64 {
	qx := math.Abs(px) - (bx - r)
	qy := math.Abs(py) - (by - r)
	out := math.Hypot(math.Max(qx, 0), math.Max(qy, 0))
	in := math.Min(math.Max(qx, qy), 0)
	return out + in - r
}

func fillRect(img *image.NRGBA, x0, y0, x1, y1 int, c color.NRGBA) {
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
}

func serverIcons(publicURL string) []mcp.Icon {
	var icons []mcp.Icon
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	if strings.HasPrefix(base, "https://") || strings.HasPrefix(base, "http://") {
		icons = append(icons,
			mcp.Icon{
				Source:   base + "/icon.png",
				MIMEType: "image/png",
				Sizes:    []string{"128x128"},
			},
			mcp.Icon{
				Source:   base + "/icon.svg",
				MIMEType: "image/svg+xml",
				Sizes:    []string{"any"},
			},
		)
	}
	pngURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(serverIconPNG())
	svgURI := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(serverIconSVG))
	icons = append(icons,
		mcp.Icon{
			Source:   pngURI,
			MIMEType: "image/png",
			Sizes:    []string{"128x128"},
		},
		mcp.Icon{
			Source:   svgURI,
			MIMEType: "image/svg+xml",
			Sizes:    []string{"any"},
		},
	)
	return icons
}

func registerIconRoutes(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	if wrap == nil {
		wrap = func(h http.Handler) http.Handler { return h }
	}
	mux.Handle("/icon.svg", wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(serverIconSVGBytes)
	})))
	servePNG := wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(serverIconPNG())
	}))
	mux.Handle("/icon.png", servePNG)
	mux.Handle("/favicon.ico", servePNG)
	mux.Handle("/apple-touch-icon.png", servePNG)
}
