// Package mapcard draws a route at a glance for a notification image: where
// from, where to, and where the vehicle is, on a map-styled background.
//
// It draws no map data: the streets are a stylised grid aligned to the route's
// projection, so the card is free to render, works offline, and needs no map
// provider's terms. The geometry is real: the route, pins, and vehicle sit
// where they are relative to each other, in Web Mercator, as on any map.
package mapcard

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
)

// Point is a WGS84 position.
type Point struct{ Lat, Lng float64 }

func (p Point) valid() bool {
	return !math.IsNaN(p.Lat) && !math.IsNaN(p.Lng) && math.Abs(p.Lat) <= 85 && math.Abs(p.Lng) <= 180
}

// Theme colours a card. Light suits light notification shades; apps pass
// their brand colours for Route and Vehicle.
type Theme struct {
	Land, Block, Park, Minor, Major, MajorCasing color.RGBA
	Route, RouteCasing, Origin, Destination      color.RGBA
	Vehicle, Halo                                color.RGBA
}

// Light is a calm street-map palette with a blue route.
var Light = Theme{
	Land:        color.RGBA{0xF2, 0xEF, 0xE9, 0xFF},
	Block:       color.RGBA{0xE8, 0xE4, 0xDC, 0xFF},
	Park:        color.RGBA{0xD7, 0xEC, 0xCF, 0xFF},
	Minor:       color.RGBA{0xFF, 0xFF, 0xFF, 0xFF},
	Major:       color.RGBA{0xFF, 0xF4, 0xD6, 0xFF},
	MajorCasing: color.RGBA{0xE3, 0xD9, 0xC4, 0xFF},
	Route:       color.RGBA{0x34, 0x68, 0xEC, 0xFF},
	RouteCasing: color.RGBA{0x1D, 0x3F, 0x9E, 0xFF},
	Origin:      color.RGBA{0x24, 0xA8, 0x65, 0xFF},
	Destination: color.RGBA{0x1F, 0x23, 0x2B, 0xFF},
	Vehicle:     color.RGBA{0x34, 0x68, 0xEC, 0xFF},
	Halo:        color.RGBA{0xFF, 0xFF, 0xFF, 0xFF},
}

// Card is what to draw. Route, when given, is the road path; otherwise a
// straight line joins Origin and Destination. Any of the three may be absent.
type Card struct {
	Route               []Point
	Origin, Destination *Point
	Vehicle             *Point
	Theme               Theme
}

// Sizes notification shades display well: 2:1, at twice a phone's CSS width.
const (
	DefaultWidth  = 720
	DefaultHeight = 360
	maxSide       = 1440
	maxRoute      = 2000
)

// ErrEmpty reports a card with nothing to place.
var ErrEmpty = errors.New("mapcard: no points to draw")

// Render draws c as a PNG of the given size.
func Render(c Card, width, height int) ([]byte, error) {
	if width < 64 || height < 64 || width > maxSide || height > maxSide {
		return nil, errors.New("mapcard: size out of range")
	}
	if c.Theme == (Theme{}) {
		c.Theme = Light
	}
	route := make([]Point, 0, min(len(c.Route), maxRoute))
	for i, p := range c.Route {
		if i >= maxRoute {
			break
		}
		if p.valid() {
			route = append(route, p)
		}
	}
	if len(route) < 2 && c.Origin != nil && c.Destination != nil && c.Origin.valid() && c.Destination.valid() {
		route = []Point{*c.Origin, *c.Destination}
	}
	all := append([]Point(nil), route...)
	for _, p := range []*Point{c.Origin, c.Destination, c.Vehicle} {
		if p != nil && p.valid() {
			all = append(all, *p)
		}
	}
	if len(all) == 0 {
		return nil, ErrEmpty
	}
	view := fit(all, width, height)
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	paintStreets(canvas, view, c.Theme)

	path := make([]vec, len(route))
	for i, p := range route {
		path[i] = view.project(p)
	}
	scale := float64(width) / DefaultWidth
	strokePath(canvas, path, 7.5*scale, c.Theme.RouteCasing)
	strokePath(canvas, path, 5*scale, c.Theme.Route)

	// The vehicle is often beside the pickup, so its halo goes under the pins
	// and its body is smaller than either pin: both stay readable.
	if c.Vehicle != nil && c.Vehicle.valid() {
		soft := c.Theme.Vehicle
		soft.A = 0x38
		disc(canvas, view.project(*c.Vehicle), 26*scale, soft)
	}
	if c.Destination != nil && c.Destination.valid() {
		at := view.project(*c.Destination)
		disc(canvas, at, 12*scale, c.Theme.Halo)
		disc(canvas, at, 8.5*scale, c.Theme.Destination)
		disc(canvas, at, 3.5*scale, c.Theme.Halo)
	}
	if c.Origin != nil && c.Origin.valid() {
		at := view.project(*c.Origin)
		disc(canvas, at, 12*scale, c.Theme.Halo)
		disc(canvas, at, 8.5*scale, c.Theme.Origin)
		disc(canvas, at, 3.5*scale, c.Theme.Halo)
	}
	if c.Vehicle != nil && c.Vehicle.valid() {
		at := view.project(*c.Vehicle)
		disc(canvas, at, 8.5*scale, c.Theme.Halo)
		disc(canvas, at, 6*scale, c.Theme.Vehicle)
	}
	var out bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&out, canvas); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

type vec struct{ x, y float64 }

// viewport maps Web Mercator to pixels with one scale on both axes.
type viewport struct {
	minX, maxY, scale float64
	offX, offY        float64
}

func mercator(p Point) vec {
	lat := p.Lat * math.Pi / 180
	return vec{p.Lng * math.Pi / 180, math.Log(math.Tan(math.Pi/4 + lat/2))}
}

func (v viewport) project(p Point) vec {
	m := mercator(p)
	return vec{v.offX + (m.x-v.minX)*v.scale, v.offY + (v.maxY-m.y)*v.scale}
}

// fit frames every point with a margin, and frames a single point (or a very
// short trip) at street scale instead of zooming in without limit.
func fit(points []Point, width, height int) viewport {
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, p := range points {
		m := mercator(p)
		minX, maxX = math.Min(minX, m.x), math.Max(maxX, m.x)
		minY, maxY = math.Min(minY, m.y), math.Max(maxY, m.y)
	}
	// About 600 m across at the equator is the closest the card zooms.
	const minSpan = 600.0 / 6378137.0
	spanX, spanY := math.Max(maxX-minX, minSpan), math.Max(maxY-minY, minSpan/2)
	cx, cy := (minX+maxX)/2, (minY+maxY)/2
	usableW, usableH := float64(width)*0.78, float64(height)*0.70
	scale := math.Min(usableW/spanX, usableH/spanY)
	return viewport{
		minX: cx, maxY: cy, scale: scale,
		offX: float64(width) / 2, offY: float64(height) / 2,
	}
}

// paintStreets lays a street grid aligned to the projection, so a card for
// the same area always shows the same streets, with every third one major.
func paintStreets(canvas *image.RGBA, view viewport, theme Theme) {
	fill(canvas, theme.Land)
	b := canvas.Bounds()
	w, h := float64(b.Dx()), float64(b.Dy())
	scale := w / DefaultWidth
	// Street spacing in pixels stays readable at any zoom: snap the ground
	// spacing to a power of two of a base block.
	block := 70 * scale / view.scale
	step := math.Pow(2, math.Round(math.Log2(block)))
	pixels := step * view.scale
	toGround := func(px, py float64) (float64, float64) {
		return view.minX + (px-view.offX)/view.scale, view.maxY - (py-view.offY)/view.scale
	}
	gx0, gy0 := toGround(0, 0)
	paintBlocks(canvas, view, step, gx0, gy0, theme)
	for pass := range 2 {
		startX := math.Floor(gx0/step) * step
		for i := 0; ; i++ {
			gx := startX + float64(i)*step
			px := view.offX + (gx-view.minX)*view.scale
			if px > w+pixels {
				break
			}
			major := int(math.Round(gx/step))%3 == 0
			line(canvas, vec{px, -10}, vec{px, h + 10}, major, pass, scale, theme)
		}
		startY := math.Ceil(gy0/step) * step
		for i := 0; ; i++ {
			gy := startY - float64(i)*step
			py := view.offY + (view.maxY-gy)*view.scale
			if py > h+pixels {
				break
			}
			major := int(math.Round(gy/step))%3 == 0
			line(canvas, vec{-10, py}, vec{w + 10, py}, major, pass, scale, theme)
		}
	}
}

// paintBlocks fills some city blocks as parks and some as built-up land. The
// choice hashes the block's ground position, so it never changes between
// cards of the same area.
func paintBlocks(canvas *image.RGBA, view viewport, step, gx0, gy0 float64, theme Theme) {
	b := canvas.Bounds()
	inset := 4 * float64(b.Dx()) / DefaultWidth
	startX, startY := math.Floor(gx0/step)*step, math.Ceil(gy0/step)*step
	for i := 0; ; i++ {
		gx := startX + float64(i)*step
		px := view.offX + (gx-view.minX)*view.scale
		if px > float64(b.Dx()) {
			break
		}
		for j := 0; ; j++ {
			gy := startY - float64(j)*step
			py := view.offY + (view.maxY-gy)*view.scale
			if py > float64(b.Dy()) {
				break
			}
			var fillWith color.RGBA
			switch h := cellHash(int64(math.Round(gx/step)), int64(math.Round(gy/step))); {
			case h%9 == 0:
				fillWith = theme.Park
			case h%3 == 0:
				fillWith = theme.Block
			default:
				continue
			}
			rect(canvas, px+inset, py+inset, px+step*view.scale-inset, py+step*view.scale-inset, fillWith)
		}
	}
}

func cellHash(x, y int64) uint64 {
	// #nosec G115 -- two's-complement bit pattern is intentional for coordinate hashing.
	h := uint64(x)*0x9E3779B97F4A7C15 ^ uint64(y)*0xC2B2AE3D27D4EB4F
	h ^= h >> 31
	h *= 0xBF58476D1CE4E5B9
	return h ^ (h >> 29)
}

func rect(canvas *image.RGBA, x0, y0, x1, y1 float64, c color.RGBA) {
	b := canvas.Bounds()
	for y := max(b.Min.Y, int(y0)); y < min(b.Max.Y, int(y1)); y++ {
		for x := max(b.Min.X, int(x0)); x < min(b.Max.X, int(x1)); x++ {
			blend(canvas, x, y, c, 1)
		}
	}
}

// line draws casings on the first pass and road surfaces on the second, so
// crossings read as junctions rather than overlaps.
func line(canvas *image.RGBA, a, b vec, major bool, pass int, scale float64, theme Theme) {
	switch {
	case major && pass == 0:
		capsule(canvas, a, b, 5*scale, theme.MajorCasing)
	case major:
		capsule(canvas, a, b, 3.8*scale, theme.Major)
	case pass == 1:
		capsule(canvas, a, b, 1.6*scale, theme.Minor)
	}
}

func strokePath(canvas *image.RGBA, path []vec, radius float64, c color.RGBA) {
	for i := 1; i < len(path); i++ {
		capsule(canvas, path[i-1], path[i], radius, c)
	}
}

func fill(canvas *image.RGBA, c color.RGBA) {
	for i := 0; i < len(canvas.Pix); i += 4 {
		canvas.Pix[i], canvas.Pix[i+1], canvas.Pix[i+2], canvas.Pix[i+3] = c.R, c.G, c.B, 0xFF
	}
}

func disc(canvas *image.RGBA, at vec, radius float64, c color.RGBA) {
	capsule(canvas, at, at, radius, c)
}

// capsule fills every pixel within radius of segment ab, with a one-pixel
// anti-aliased edge. Only the segment's bounding box is visited.
func capsule(canvas *image.RGBA, a, b vec, radius float64, c color.RGBA) {
	bounds := canvas.Bounds()
	x0 := max(bounds.Min.X, int(math.Floor(math.Min(a.x, b.x)-radius-1)))
	x1 := min(bounds.Max.X-1, int(math.Ceil(math.Max(a.x, b.x)+radius+1)))
	y0 := max(bounds.Min.Y, int(math.Floor(math.Min(a.y, b.y)-radius-1)))
	y1 := min(bounds.Max.Y-1, int(math.Ceil(math.Max(a.y, b.y)+radius+1)))
	dx, dy := b.x-a.x, b.y-a.y
	length2 := dx*dx + dy*dy
	alpha := float64(c.A) / 255
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			t := 0.0
			if length2 > 0 {
				t = math.Max(0, math.Min(1, ((px-a.x)*dx+(py-a.y)*dy)/length2))
			}
			ex, ey := px-(a.x+t*dx), py-(a.y+t*dy)
			coverage := radius + 0.5 - math.Sqrt(ex*ex+ey*ey)
			if coverage <= 0 {
				continue
			}
			blend(canvas, x, y, c, math.Min(1, coverage)*alpha)
		}
	}
}

func blend(canvas *image.RGBA, x, y int, c color.RGBA, a float64) {
	i := canvas.PixOffset(x, y)
	p := canvas.Pix[i : i+4 : i+4]
	p[0] = uint8(float64(c.R)*a + float64(p[0])*(1-a) + 0.5)
	p[1] = uint8(float64(c.G)*a + float64(p[1])*(1-a) + 0.5)
	p[2] = uint8(float64(c.B)*a + float64(p[2])*(1-a) + 0.5)
	p[3] = 0xFF
}

// DecodePolyline reads a Google encoded polyline (precision 5), as the Routes
// and Directions APIs return. It stops at the first malformed point.
func DecodePolyline(encoded string) []Point {
	var points []Point
	lat, lng := 0, 0
	for i := 0; i < len(encoded) && len(points) < maxRoute; {
		var deltas [2]int
		for k := range 2 {
			shift, result := 0, 0
			for {
				if i >= len(encoded) || shift > 30 {
					return points
				}
				b := int(encoded[i]) - 63
				i++
				result |= (b & 0x1f) << shift
				shift += 5
				if b < 0x20 {
					break
				}
			}
			if result&1 != 0 {
				deltas[k] = ^(result >> 1)
			} else {
				deltas[k] = result >> 1
			}
		}
		lat += deltas[0]
		lng += deltas[1]
		points = append(points, Point{float64(lat) / 1e5, float64(lng) / 1e5})
	}
	return points
}
