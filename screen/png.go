package screen

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"io"
)

const (
	capturePNGSignature = "\x89PNG\r\n\x1a\n"
	maxCapturePNGAxis   = 65535
	maxCapturePNGPixels = 64 << 20
	maxCapturePNGBytes  = 512 << 20
)

// decodeCapturePNG checks the first chunk before image/png allocates the
// framebuffer. Replaying the prefix also supports nonseekable transports.
func decodeCapturePNG(source io.Reader) (image.Image, error) {
	input := io.LimitReader(source, maxCapturePNGBytes)
	var prefix [24]byte
	if _, err := io.ReadFull(input, prefix[:]); err != nil {
		return nil, err
	}
	if string(prefix[:8]) != capturePNGSignature || binary.BigEndian.Uint32(prefix[8:12]) != 13 || string(prefix[12:16]) != "IHDR" {
		return nil, fmt.Errorf("invalid PNG header")
	}
	width, height := binary.BigEndian.Uint32(prefix[16:20]), binary.BigEndian.Uint32(prefix[20:24])
	if width == 0 || height == 0 || width > maxCapturePNGAxis || height > maxCapturePNGAxis || uint64(width)*uint64(height) > maxCapturePNGPixels {
		return nil, fmt.Errorf("PNG dimensions %dx%d exceed screenshot limits", width, height)
	}
	return png.Decode(io.MultiReader(bytes.NewReader(prefix[:]), input))
}
