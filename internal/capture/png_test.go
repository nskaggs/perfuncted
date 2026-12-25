package capture

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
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

func TestCancelAtPNGPublication(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "frame.png")
	if err := os.WriteFile(dst, []byte("prior"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("capture withdrawn")
	err := WritePNG(ctx, dst, image.NewRGBA(image.Rect(0, 0, 1, 1)), func() error { cancel(cause); return nil })
	if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Errorf("publication: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "prior" {
		t.Errorf("prior file replaced: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("staging residue", err)
	}
}
