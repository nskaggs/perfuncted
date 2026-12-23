package capturebench

import (
	"errors"
	"image"
)

// Marker reads the terminal background at three separated positions.
func Marker(img image.Image) (int, error) {
	var marker int
	for i, p := range []image.Point{{200, 200}, {800, 200}, {300, 600}} {
		r, g, b, a := img.At(p.X, p.Y).RGBA()
		v := (int(r>>8)-40)*256 + int(g>>8)
		if b>>8 != 99 || a != 65535 || v < 0 || v > 301 || i > 0 && v != marker {
			return 0, errors.New("wrong scene pixels")
		}
		marker = v
	}
	return marker, nil
}
