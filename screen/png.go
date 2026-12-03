package screen

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"io"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

const (
	capturePNGSignature = "\x89PNG\r\n\x1a\n"
	maxCaptureAxis      = 65535
	maxCapturePixels    = 64 << 20
	maxCapturePNGBytes  = 512 << 20
)

func validCaptureDimensions(width, height uint64) bool {
	return width > 0 && height > 0 && width <= maxCaptureAxis && height <= maxCaptureAxis && width*height <= maxCapturePixels
}

// decodeCapturePNG checks the first chunk before image/png allocates the
// framebuffer. Replaying the prefix also supports nonseekable transports.
func decodeCapturePNG(ctx context.Context, source io.Reader) (image.Image, error) {
	return decodeCapturePNGWithSize(ctx, source, image.Point{})
}

func decodeCapturePNGWithSize(ctx context.Context, source io.Reader, expected image.Point) (image.Image, error) {
	input := io.LimitReader(contextutil.Reader(ctx, source), maxCapturePNGBytes)
	var prefix [24]byte
	if _, err := io.ReadFull(input, prefix[:]); err != nil {
		return nil, err
	}
	if string(prefix[:8]) != capturePNGSignature || binary.BigEndian.Uint32(prefix[8:12]) != 13 || string(prefix[12:16]) != "IHDR" {
		return nil, fmt.Errorf("invalid PNG header")
	}
	width, height := binary.BigEndian.Uint32(prefix[16:20]), binary.BigEndian.Uint32(prefix[20:24])
	if !validCaptureDimensions(uint64(width), uint64(height)) {
		return nil, fmt.Errorf("PNG dimensions %dx%d exceed screenshot limits", width, height)
	}
	if actual := image.Pt(int(width), int(height)); expected != (image.Point{}) && actual != expected {
		return nil, fmt.Errorf("%w: PNG dimensions %dx%d do not match reported %dx%d", find.ErrUnverifiedCaptureGeometry, width, height, expected.X, expected.Y)
	}
	frame, err := png.Decode(io.MultiReader(bytes.NewReader(prefix[:]), input))
	if cancelErr := contextutil.ErrorWithCause(ctx); cancelErr != nil {
		return nil, cancelErr
	}
	return frame, err
}
