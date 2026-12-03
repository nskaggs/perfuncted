package screen

import (
	"fmt"
	"github.com/nskaggs/perfuncted/v2/find"
	"image"
	"math"
)

// Allow row padding beyond the largest packed frame.
const maxRawCaptureBytes = 8 * maxCapturePixels

// logicalRectToPhysical scales a logical compositor rect into physical pixels.
//
// A scale of 1 leaves the rect unchanged. Values <= 0 are treated as 1.
func logicalRectToPhysical(rect image.Rectangle, scale int) image.Rectangle {
	if scale <= 1 {
		return rect
	}
	return image.Rect(
		scaleCoord(rect.Min.X, scale),
		scaleCoord(rect.Min.Y, scale),
		scaleCoord(rect.Max.X, scale),
		scaleCoord(rect.Max.Y, scale),
	)
}

// scaleCoord multiplies one coordinate by scale, saturating rather than
// wrapping.
//
// A rect wide enough to mean "the whole screen" overflows on multiplication and
// wraps negative, which then misses the output entirely: a rect of MaxInt scaled
// by two becomes negative two, and the frame it is clipped against no longer
// overlaps it. Every caller clips the result against the frame bounds, so
// holding the saturated bound still means the whole frame, which is what the
// caller asked for.
func scaleCoord(value, scale int) int {
	limit := math.MaxInt / scale
	if value > limit {
		return math.MaxInt
	}
	if value < -limit {
		return -math.MaxInt
	}
	return value * scale
}

// captureBufferSize validates the 4-byte-per-pixel shared-memory geometry used
// by the capture backends and returns the bounded wl_shm allocation size.
func captureBufferSize(width, height, stride uint32) (int, error) {
	if !validCaptureDimensions(uint64(width), uint64(height)) {
		return 0, fmt.Errorf("invalid capture dimensions %dx%d", width, height)
	}
	rowBytes := uint64(width) * 4
	if uint64(stride) < rowBytes {
		return 0, fmt.Errorf("capture stride %d is smaller than row width %d", stride, rowBytes)
	}
	size := uint64(stride) * uint64(height)
	if size > maxRawCaptureBytes {
		return 0, fmt.Errorf("capture buffer size %d is too large", size)
	}
	return int(size), nil
}

// verifiedPhysicalRect converts a logical output-local rectangle into pixels
// only when the complete requested region is inside the captured frame.
func verifiedPhysicalRect(rect image.Rectangle, scale uint32, frameWidth, frameHeight int) (image.Rectangle, error) {
	if rect.Empty() || rect.Min.X < 0 || rect.Min.Y < 0 || scale == 0 || frameWidth <= 0 || frameHeight <= 0 {
		return image.Rectangle{}, fmt.Errorf("%w: invalid output capture geometry rect=%v scale=%d frame=%dx%d", find.ErrUnverifiedCaptureGeometry, rect, scale, frameWidth, frameHeight)
	}
	maxInt := uint64(int(^uint(0) >> 1))
	s := uint64(scale)
	if s > maxInt {
		return image.Rectangle{}, fmt.Errorf("%w: pixel scale overflows int", find.ErrUnverifiedCaptureGeometry)
	}
	coords := [...]int{rect.Min.X, rect.Min.Y, rect.Max.X, rect.Max.Y}
	for _, coord := range coords {
		if uint64(coord) > maxInt/s {
			return image.Rectangle{}, fmt.Errorf("%w: scaled capture rectangle overflows", find.ErrUnverifiedCaptureGeometry)
		}
	}
	physical := image.Rect(rect.Min.X*int(scale), rect.Min.Y*int(scale), rect.Max.X*int(scale), rect.Max.Y*int(scale))
	if !physical.In(image.Rect(0, 0, frameWidth, frameHeight)) {
		return image.Rectangle{}, fmt.Errorf("%w: requested pixels %v are not fully contained in captured frame %dx%d", find.ErrUnverifiedCaptureGeometry, physical, frameWidth, frameHeight)
	}
	return physical, nil
}
