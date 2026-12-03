package tray

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
	"strconv"
	"strings"
)

// The tray icon (SYR-4X3J3) is the Syre crown as a single-colour silhouette: the two
// paths of web/public/crown.svg (crown-template.svg in internal/setup/assets), drawn
// here so every platform's icon (macOS template PNGs, Windows .ico, Linux pixmaps and
// symbolic SVG) comes from one source.

// crownViewBox is the crown's SVG viewBox (x, y, w, h).
var crownViewBox = [4]float64{120.9, 188.1, 246.2, 200}

// crownPaths are the crown's outline and its band.
var crownPaths = []string{
	"M 244 188.1 L 201.3 248.6 A 23.7 24.8 0 1 1 173.2 255.1 L 120.9 227.9 L 142.5 339.1 A 430.8 430.8 0 0 1 345.5 339.1 L 367.1 227.9 L 314.8 255.1 A 23.7 24.8 0 1 1 286.7 248.6 Z",
	"M 146.5 361.7 A 446.2 446.2 0 0 1 341.5 361.7 L 336.6 388.1 A 448.3 448.3 0 0 0 151.4 388.1 Z",
}

// CrownSVG is the crown as a single-colour SVG with fill, for symbolic icons.
func CrownSVG(fill string) []byte {
	var b strings.Builder
	vb := crownViewBox
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="` +
		ftoa(vb[0]) + " " + ftoa(vb[1]-23.1) + " " + ftoa(vb[2]) + " " + ftoa(vb[2]) + `" width="16" height="16">`)
	for _, p := range crownPaths {
		b.WriteString(`<path fill="` + fill + `" d="` + p + `"/>`)
	}
	b.WriteString(`</svg>`)
	return []byte(b.String())
}

func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

type pt struct{ x, y float64 }

// flatten turns an SVG path (M, L, A, Z, absolute) into closed polygons.
func flatten(d string) [][]pt {
	tok := strings.Fields(strings.NewReplacer(",", " ").Replace(d))
	var polys [][]pt
	var cur []pt
	var p pt
	num := func(i *int) float64 {
		v, _ := strconv.ParseFloat(tok[*i], 64)
		*i++
		return v
	}
	for i := 0; i < len(tok); {
		switch tok[i] {
		case "M":
			i++
			if len(cur) > 0 {
				polys = append(polys, cur)
			}
			p = pt{num(&i), num(&i)}
			cur = []pt{p}
		case "L":
			i++
			p = pt{num(&i), num(&i)}
			cur = append(cur, p)
		case "A":
			i++
			rx, ry, rot := num(&i), num(&i), num(&i)
			large, sweep := num(&i) != 0, num(&i) != 0
			to := pt{num(&i), num(&i)}
			cur = append(cur, arc(p, to, rx, ry, rot, large, sweep)...)
			p = to
		case "Z", "z":
			i++
			if len(cur) > 0 {
				polys = append(polys, cur)
				cur = nil
			}
		default:
			i++
		}
	}
	if len(cur) > 0 {
		polys = append(polys, cur)
	}
	return polys
}

// arc approximates an SVG elliptical arc from p0 to p1 with line segments (SVG 1.1
// implementation notes, F.6.5), endpoint included.
func arc(p0, p1 pt, rx, ry, rotDeg float64, large, sweep bool) []pt {
	if rx == 0 || ry == 0 {
		return []pt{p1}
	}
	phi := rotDeg * math.Pi / 180
	cos, sin := math.Cos(phi), math.Sin(phi)
	dx, dy := (p0.x-p1.x)/2, (p0.y-p1.y)/2
	x1 := cos*dx + sin*dy
	y1 := -sin*dx + cos*dy
	rx, ry = math.Abs(rx), math.Abs(ry)
	if l := x1*x1/(rx*rx) + y1*y1/(ry*ry); l > 1 {
		s := math.Sqrt(l)
		rx, ry = rx*s, ry*s
	}
	num := rx*rx*ry*ry - rx*rx*y1*y1 - ry*ry*x1*x1
	den := rx*rx*y1*y1 + ry*ry*x1*x1
	co := 0.0
	if den != 0 && num > 0 {
		co = math.Sqrt(num / den)
	}
	if large == sweep {
		co = -co
	}
	cx1 := co * rx * y1 / ry
	cy1 := -co * ry * x1 / rx
	cx := cos*cx1 - sin*cy1 + (p0.x+p1.x)/2
	cy := sin*cx1 + cos*cy1 + (p0.y+p1.y)/2
	ang := func(ux, uy, vx, vy float64) float64 {
		a := math.Atan2(ux*vy-uy*vx, ux*vx+uy*vy)
		return a
	}
	t1 := ang(1, 0, (x1-cx1)/rx, (y1-cy1)/ry)
	dt := ang((x1-cx1)/rx, (y1-cy1)/ry, (-x1-cx1)/rx, (-y1-cy1)/ry)
	if !sweep && dt > 0 {
		dt -= 2 * math.Pi
	} else if sweep && dt < 0 {
		dt += 2 * math.Pi
	}
	n := int(math.Ceil(math.Abs(dt) / (math.Pi / 48)))
	n = max(n, 4)
	out := make([]pt, 0, n)
	for k := 1; k <= n; k++ {
		t := t1 + dt*float64(k)/float64(n)
		x := rx * math.Cos(t)
		y := ry * math.Sin(t)
		out = append(out, pt{cos*x - sin*y + cx, sin*x + cos*y + cy})
	}
	out[len(out)-1] = p1
	return out
}

// Crown draws the crown filled with c, centred in a w×h image with pad pixels around
// it, anti-aliased (4×4 supersampling, non-zero winding).
func Crown(w, h int, pad float64, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	vb := crownViewBox
	scale := math.Min((float64(w)-2*pad)/vb[2], (float64(h)-2*pad)/vb[3])
	ox := (float64(w) - vb[2]*scale) / 2
	oy := (float64(h) - vb[3]*scale) / 2
	var polys [][]pt
	for _, d := range crownPaths {
		for _, poly := range flatten(d) {
			tp := make([]pt, len(poly))
			for i, q := range poly {
				tp[i] = pt{(q.x-vb[0])*scale + ox, (q.y-vb[1])*scale + oy}
			}
			polys = append(polys, tp)
		}
	}
	const ss = 4
	for y := 0; y < h; y++ {
		cov := make([]int, w)
		for sy := 0; sy < ss; sy++ {
			fy := float64(y) + (float64(sy)+0.5)/ss
			for _, x0 := range spans(polys, fy) {
				for sx := 0; sx < w*ss; sx++ {
					fx := (float64(sx) + 0.5) / ss
					if fx >= x0[0] && fx < x0[1] {
						cov[sx/ss]++
					}
				}
			}
		}
		for x := 0; x < w; x++ {
			if cov[x] == 0 {
				continue
			}
			a := float64(cov[x]) / float64(ss*ss)
			img.SetNRGBA(x, y, color.NRGBA{c.R, c.G, c.B, uint8(math.Round(float64(c.A) * a))})
		}
	}
	return img
}

// spans returns the inside intervals of a scanline at y (non-zero winding).
func spans(polys [][]pt, y float64) [][2]float64 {
	type cross struct {
		x   float64
		dir int
	}
	var xs []cross
	for _, poly := range polys {
		for i := range poly {
			a, b := poly[i], poly[(i+1)%len(poly)]
			if (a.y <= y && b.y > y) || (b.y <= y && a.y > y) {
				x := a.x + (y-a.y)/(b.y-a.y)*(b.x-a.x)
				d := 1
				if b.y < a.y {
					d = -1
				}
				xs = append(xs, cross{x, d})
			}
		}
	}
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && xs[j].x < xs[j-1].x; j-- {
			xs[j], xs[j-1] = xs[j-1], xs[j]
		}
	}
	var out [][2]float64
	wind := 0
	for i, c := range xs {
		prev := wind
		wind += c.dir
		if prev == 0 && wind != 0 {
			out = append(out, [2]float64{c.x, c.x})
		} else if prev != 0 && wind == 0 && len(out) > 0 {
			out[len(out)-1][1] = c.x
		}
		_ = i
	}
	return out
}

// PNG encodes img.
func PNG(img image.Image) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

// Black and White are the template and light-on-dark colours.
var (
	Black = color.NRGBA{0, 0, 0, 255}
	White = color.NRGBA{255, 255, 255, 255}
)

// TemplatePNG is the macOS menu bar template image: black on transparent, height px
// tall (16 at 1x, 32 at 2x: a little smaller than the 18 pt menu bar items), as wide as
// the crown needs.
func TemplatePNG(height int) []byte {
	w := int(math.Ceil(float64(height) * crownViewBox[2] / crownViewBox[3]))
	return PNG(Crown(w, height, float64(height)/18, Black))
}

// ICO is a Windows .ico of the crown in c with 16, 20, 24, 32 and 48 px images
// (PNG-compressed entries, Vista and later).
func ICO(c color.NRGBA) []byte {
	sizes := []int{16, 20, 24, 32, 48}
	var imgs [][]byte
	for _, s := range sizes {
		imgs = append(imgs, PNG(Crown(s, s, math.Max(1, float64(s)/16), c)))
	}
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, []uint16{0, 1, uint16(len(sizes))})
	off := 6 + 16*len(sizes)
	for i, s := range sizes {
		dim := byte(s)
		if s >= 256 {
			dim = 0
		}
		b.Write([]byte{dim, dim, 0, 0})
		_ = binary.Write(&b, binary.LittleEndian, []uint16{1, 32})
		_ = binary.Write(&b, binary.LittleEndian, []uint32{uint32(len(imgs[i])), uint32(off)})
		off += len(imgs[i])
	}
	for _, im := range imgs {
		b.Write(im)
	}
	return b.Bytes()
}

// ARGB32 is img as big-endian ARGB rows (the StatusNotifierItem IconPixmap format).
func ARGB32(img *image.NRGBA) []byte {
	r := img.Bounds()
	out := make([]byte, 0, r.Dx()*r.Dy()*4)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			c := img.NRGBAAt(x, y)
			out = append(out, c.A, c.R, c.G, c.B)
		}
	}
	return out
}

// HeatDotColor returns the RGBA colour for a HeatDotKind (blue → orange → red, gray when
// offline) for shells that draw the dot as a bitmap instead of an emoji.
func HeatDotColor(kind string) color.NRGBA {
	switch kind {
	case "heavy":
		return color.NRGBA{0xDC, 0x26, 0x26, 0xFF} // red
	case "medium":
		return color.NRGBA{0xEA, 0x58, 0x0C, 0xFF} // orange
	case "offline":
		return color.NRGBA{0x9C, 0xA3, 0xAF, 0xFF} // gray
	default:
		return color.NRGBA{0x25, 0x63, 0xEB, 0xFF} // blue
	}
}

// DotIcon draws a centred, anti-aliased filled orb of colour c in a size×size image.
func DotIcon(size int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	if size <= 0 {
		return img
	}
	cx := float64(size) / 2
	cy := float64(size) / 2
	r2 := (float64(size) * 0.32)
	r2 *= r2
	const ss = 4
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			cov := 0
			for sy := 0; sy < ss; sy++ {
				dy := float64(y) + (float64(sy)+0.5)/ss - cy
				for sx := 0; sx < ss; sx++ {
					dx := float64(x) + (float64(sx)+0.5)/ss - cx
					if dx*dx+dy*dy <= r2 {
						cov++
					}
				}
			}
			if cov == 0 {
				continue
			}
			a := float64(cov) / float64(ss*ss)
			img.SetNRGBA(x, y, color.NRGBA{c.R, c.G, c.B, uint8(math.Round(float64(c.A) * a))})
		}
	}
	return img
}
