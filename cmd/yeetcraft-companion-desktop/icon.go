//go:build windows

package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
	"sync"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/appservice"
)

// Tray icons are drawn at runtime (the app logo plus a status dot) so the
// status colour needs no extra image assets.

var (
	iconMu    sync.Mutex
	iconCache = map[string][]byte{}
)

var (
	logoBG   = color.RGBA{0x1d, 0x21, 0x2b, 0xff}
	logoGold = color.RGBA{0xf5, 0xb3, 0x01, 0xff}
	dotColor = map[string]color.RGBA{
		appservice.LevelOK:    {0x3c, 0xc4, 0x6a, 0xff},
		appservice.LevelWarn:  {0xf0, 0xa0, 0x20, 0xff},
		appservice.LevelError: {0xe5, 0x48, 0x4d, 0xff},
		appservice.LevelIdle:  {0x8a, 0x90, 0x9c, 0xff},
	}
)

func trayIcon(level string) []byte {
	iconMu.Lock()
	defer iconMu.Unlock()
	if b, ok := iconCache[level]; ok {
		return b
	}
	img := drawLogo(32, dotColor[level])
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	b := pngToICO(pngBuf.Bytes(), 32)
	iconCache[level] = b
	return b
}

// drawLogo renders the companion mark: a rounded dark square with a gold
// "Y", and (when dot.A > 0) a status dot in the lower right corner.
func drawLogo(size int, dot color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	s := float64(size)
	radius := s * 0.22
	stroke := s * 0.085
	segs := [][4]float64{
		{0.30, 0.26, 0.50, 0.52},
		{0.70, 0.26, 0.50, 0.52},
		{0.50, 0.52, 0.50, 0.78},
	}
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			// Rounded square.
			a := coverage(roundRectDist(px, py, s, radius))
			c := blend(color.RGBA{}, logoBG, a)
			// "Y".
			d := math.Inf(1)
			for _, sg := range segs {
				d = math.Min(d, segDist(px, py, sg[0]*s, sg[1]*s, sg[2]*s, sg[3]*s))
			}
			c = blend(c, logoGold, coverage(d-stroke)*a)
			if dot.A > 0 {
				cx, cy, r := s*0.76, s*0.76, s*0.2
				dd := math.Hypot(px-cx, py-cy)
				c = blend(c, logoBG, coverage(dd-(r+s*0.06)))
				c = blend(c, dot, coverage(dd-r))
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func coverage(signedDist float64) float64 {
	return math.Max(0, math.Min(1, 0.5-signedDist))
}

func roundRectDist(px, py, s, r float64) float64 {
	qx := math.Abs(px-s/2) - (s/2 - r)
	qy := math.Abs(py-s/2) - (s/2 - r)
	return math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - r
}

func segDist(px, py, ax, ay, bx, by float64) float64 {
	vx, vy := bx-ax, by-ay
	t := ((px-ax)*vx + (py-ay)*vy) / (vx*vx + vy*vy)
	t = math.Max(0, math.Min(1, t))
	return math.Hypot(px-(ax+t*vx), py-(ay+t*vy))
}

func blend(dst, src color.RGBA, a float64) color.RGBA {
	if a <= 0 {
		return dst
	}
	sa := float64(src.A) / 255 * a
	da := float64(dst.A) / 255
	oa := sa + da*(1-sa)
	if oa == 0 {
		return color.RGBA{}
	}
	mix := func(s, d uint8) uint8 {
		return uint8((float64(s)*sa + float64(d)*da*(1-sa)) / oa)
	}
	return color.RGBA{mix(src.R, dst.R), mix(src.G, dst.G), mix(src.B, dst.B), uint8(oa * 255)}
}

// pngToICO wraps one PNG image in an ICO container (Vista+ reads PNG icons).
func pngToICO(pngData []byte, size int) []byte {
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, [3]uint16{0, 1, 1})
	dim := uint8(size)
	if size >= 256 {
		dim = 0
	}
	b.Write([]byte{dim, dim, 0, 0})
	binary.Write(&b, binary.LittleEndian, uint16(1))  // planes
	binary.Write(&b, binary.LittleEndian, uint16(32)) // bit count
	binary.Write(&b, binary.LittleEndian, uint32(len(pngData)))
	binary.Write(&b, binary.LittleEndian, uint32(6+16))
	b.Write(pngData)
	return b.Bytes()
}
