//go:build linux && nativedesktop

package native_test

import (
	"errors"
	"github.com/nskaggs/perfuncted/v2/screen"
	"image"
	"image/draw"
)

// Reconstruction applies ordered watch crops before measuring delivery.
type Reconstruction struct {
	base *screen.ChangeFrame
	img  *image.RGBA
}

// Apply requires the previous frame and an unchanged unit-scale mapping.
func (r *Reconstruction) Apply(f screen.ChangeFrame, rect image.Rectangle) (image.Image, error) {
	m, err := f.MappingAfter(r.base)
	if err != nil || m.DesktopRect != rect || m.PixelBounds != rect || len(f.Pixels) != len(f.DirtyRects) || len(f.Pixels) == 0 {
		return nil, errors.New("invalid watch base or mapping")
	}
	if f.FullFrame {
		r.img = image.NewRGBA(rect)
	}
	for i, p := range f.Pixels {
		if p.Bounds() != f.DirtyRects[i] || !p.Bounds().In(rect) {
			return nil, errors.New("invalid watch crop")
		}
		draw.Draw(r.img, p.Bounds(), p, p.Bounds().Min, draw.Src)
	}
	f.Pixels = nil
	r.base = &f
	return r.img, nil
}
