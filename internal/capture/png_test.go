package capture

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestEncodePNGPreservesPixels(t *testing.T) {
	// Include partial alpha and a non-zero image origin to catch accidental
	// pixel or crop changes, rather than comparing encoder-specific bytes.
	src := image.NewNRGBA(image.Rect(3, 7, 19, 22))
	for y := src.Rect.Min.Y; y < src.Rect.Max.Y; y++ {
		for x := src.Rect.Min.X; x < src.Rect.Max.X; x++ {
			src.SetNRGBA(x, y, color.NRGBA{uint8(x * 7), uint8(y * 9), uint8(x + y), uint8((x + y) * 5)})
		}
	}
	var b bytes.Buffer
	if err := EncodePNG(t.Context(), &b, src); err != nil {
		t.Fatal(err)
	}
	got, err := png.Decode(&b)
	if err != nil {
		t.Fatal(err)
	}
	if got.Bounds().Size() != src.Bounds().Size() {
		t.Fatal(got.Bounds())
	}
	for y := 0; y < got.Bounds().Dy(); y++ {
		for x := 0; x < got.Bounds().Dx(); x++ {
			if color.NRGBAModel.Convert(got.At(x, y)) != src.NRGBAAt(x+3, y+7) {
				t.Fatalf("pixel mismatch at %d,%d", x, y)
			}
		}
	}
}
