//go:build linux

package window

import (
	"encoding/binary"
	"image"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// ICCCM WM_NORMAL_HINTS describes client sizes, excluding the frame.
// A terminal can fit only whole cells. Accept only the exact grid point
// immediately below the request, never a general pixel tolerance.
func x11GridSize(hints *xproto.GetPropertyReply, width, height int) (image.Point, bool) {
	const (
		resizeInc = 1 << 6
		baseSize  = 1 << 8
	)
	if hints == nil || hints.Type != xproto.AtomWmSizeHints || hints.Format != 32 ||
		hints.BytesAfter != 0 || uint64(hints.ValueLen)*4 != uint64(len(hints.Value)) || (len(hints.Value) != 18*4 && len(hints.Value) != 15*4) {
		return image.Point{}, false
	}
	field := func(index int) int { return int(int32(binary.LittleEndian.Uint32(hints.Value[index*4:]))) }
	flags := field(0)
	if flags&resizeInc == 0 || (flags&baseSize != 0 && len(hints.Value) < 17*4) {
		return image.Point{}, false
	}

	size := image.Pt(x11GridAxis(field, flags, width, 0), x11GridAxis(field, flags, height, 1))
	return size, size.X > 0 && size.Y > 0
}

func x11GridAxis(field func(int) int, flags, request, offset int) int {
	const (
		minSize  = 1 << 4
		maxSize  = 1 << 5
		baseSize = 1 << 8
	)
	step := field(9 + offset)
	var base, minimum int
	if flags&minSize != 0 {
		minimum = field(5 + offset)
		base = minimum
	}
	if flags&baseSize != 0 {
		base = field(15 + offset)
	}
	if step <= 0 || step > 65535 || minimum < 0 || base < 0 || request < base ||
		(flags&maxSize != 0 && request > field(7+offset)) {
		return 0
	}
	aligned := request - (request-base)%step
	if aligned < minimum {
		return 0
	}
	return aligned
}
