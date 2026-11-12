package mapcard

import (
	"bytes"
	"image/color"
	"image/png"
	"os"
	"testing"
)

func TestDecodePolyline(t *testing.T) {
	// Google's documented example.
	got := DecodePolyline("_p~iF~ps|U_ulLnnqC_mqNvxq`@")
	want := []Point{{38.5, -120.2}, {40.7, -120.95}, {43.252, -126.453}}
	if len(got) != len(want) {
		t.Fatalf("decoded %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("point %d = %v, want %v", i, got[i], want[i])
		}
	}
	if len(DecodePolyline("_p~iF~ps|U_")) != 1 {
		t.Error("a truncated polyline must stop at the last whole point")
	}
}

func TestRenderPlacesPinsAndRoute(t *testing.T) {
	pickup, dropoff, car := Point{6.6144, 3.3581}, Point{6.4474, 3.4723}, Point{6.6070, 3.3515}
	data, err := Render(Card{Origin: &pickup, Destination: &dropoff, Vehicle: &car}, DefaultWidth, DefaultHeight)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != DefaultWidth || b.Dy() != DefaultHeight {
		t.Fatalf("size %v", b)
	}
	view := fit([]Point{pickup, dropoff, car}, DefaultWidth, DefaultHeight)
	at := func(p Point) color.RGBA {
		v := view.project(p)
		r, g, b, _ := img.At(int(v.x), int(v.y)).RGBA()
		return color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8), 0xFF}
	}
	if got := at(dropoff); got != Light.Halo {
		t.Errorf("destination centre = %v, want the halo dot", got)
	}
	if got := at(car); got != Light.Vehicle {
		t.Errorf("vehicle = %v, want %v", got, Light.Vehicle)
	}
	mid := Point{(pickup.Lat + dropoff.Lat) / 2, (pickup.Lng + dropoff.Lng) / 2}
	if got := at(mid); got != Light.Route {
		t.Errorf("route midpoint = %v, want %v", got, Light.Route)
	}
	if len(data) > 120_000 {
		t.Errorf("card is %d bytes; notification images should stay small", len(data))
	}
	if dir := os.Getenv("MAPCARD_SAMPLE_DIR"); dir != "" {
		_ = os.WriteFile(dir+"/mapcard.png", data, 0o600)
	}
}

func TestRenderSinglePointAndLimits(t *testing.T) {
	only := Point{6.6, 3.35}
	if _, err := Render(Card{Vehicle: &only}, 360, 180); err != nil {
		t.Errorf("a lone vehicle should frame at street scale: %v", err)
	}
	if _, err := Render(Card{}, 360, 180); err != ErrEmpty {
		t.Errorf("empty card = %v", err)
	}
	if _, err := Render(Card{Vehicle: &only}, 10, 10); err == nil {
		t.Error("a tiny canvas was accepted")
	}
	bad := Point{91, 0}
	if _, err := Render(Card{Vehicle: &bad}, 360, 180); err != ErrEmpty {
		t.Error("an invalid point was drawn")
	}
}

func BenchmarkRender(b *testing.B) {
	pickup, dropoff, car := Point{6.6144, 3.3581}, Point{6.4474, 3.4723}, Point{6.6070, 3.3515}
	for b.Loop() {
		if _, err := Render(Card{Origin: &pickup, Destination: &dropoff, Vehicle: &car}, DefaultWidth, DefaultHeight); err != nil {
			b.Fatal(err)
		}
	}
}
