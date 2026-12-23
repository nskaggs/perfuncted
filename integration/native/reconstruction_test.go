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

// Apply requires the previous frame and an unchanged logical mapping.
func (r *Reconstruction) Apply(f screen.ChangeFrame, rect image.Rectangle) (image.Image, error) {
	m, err := f.MappingAfter(r.base)
	if err != nil || m.DesktopRect != rect || m.PixelBounds.Size() != raster.Size() || len(f.Pixels) != len(f.DirtyRects) || len(f.Pixels) == 0 {
		return nil, errors.New("invalid watch base or mapping")
	}
	if f.FullFrame {
		r.img = image.NewRGBA(raster)
	}
	for i, p := range f.Pixels {
		one := image.Pt(1, 1)
		first, minErr := m.DesktopPoint(p.Bounds().Min)
		last, maxErr := m.DesktopPoint(p.Bounds().Max.Sub(one))
		if minErr != nil || maxErr != nil || (image.Rectangle{Min: first, Max: last.Add(one)}) != f.DirtyRects[i] {
			return nil, errors.New("watch crop does not match dirty rectangle")
		}
		local := p.Bounds().Sub(m.PixelBounds.Min)
		if !local.In(raster) || f.FullFrame && local != raster {
			return nil, errors.New("invalid watch crop")
		}
		draw.Draw(r.img, local, p, p.Bounds().Min, draw.Src)
	}
	f.Pixels = nil
	r.base = &f
	return r.img, nil
}
