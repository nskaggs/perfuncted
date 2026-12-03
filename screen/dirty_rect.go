package screen

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"

	"github.com/nskaggs/perfuncted/v2/internal/util"
)

// DirtyRects compares packed 8-bit RGBA or NRGBA captures without hashing.
// Runs of changed pixels are merged vertically when their horizontal spans
// match exactly. Output is in image coordinates, ordered by first occurrence.
// Unchanged frames return nil, false, nil. A resync returns nil, true, nil
// when valid bounds or representation differ or the positive maxRects limit
// would be exceeded. Invalid limits, nil images, unsupported layouts and
// malformed storage return nil, false, and an error. Comparison is byte-exact
// (including alpha and hidden color bytes), ignores row padding, and uses
// auxiliary storage bounded by maxRects. Callers must not mutate either image
// during comparison.
func DirtyRects(before, after image.Image, maxRects int) (rects []image.Rectangle, resync bool, err error) {
	if maxRects <= 0 {
		return nil, false, fmt.Errorf("screen: invalid dirty rectangle limit")
	}
	a, err := dirtyFrame(before)
	if err != nil {
		return nil, false, err
	}
	b, err := dirtyFrame(after)
	if err != nil {
		return nil, false, err
	}
	if a.bounds != b.bounds || a.straight != b.straight {
		return nil, true, nil
	}
	// Only rectangles ending at the preceding row can be extended. A map
	// indexed by horizontal span avoids quadratic searches and is bounded by
	// the same limit as the result.
	type span struct{ lo, hi int }
	prev := make(map[span]int)
	next := make(map[span]int)
	w, h := a.bounds.Dx(), a.bounds.Dy()
	for y := 0; y < h; y++ {
		ar := a.pix[y*a.stride : y*a.stride+w*4]
		br := b.pix[y*b.stride : y*b.stride+w*4]
		clear(next)
		if bytes.Equal(ar, br) {
			prev, next = next, prev
			continue
		}
		startScan, endScan := dirtyRowScanBounds(ar, br)
		for x := startScan; x < endScan; {
			if equalDirtyPixel(ar, br, x) {
				x++
				continue
			}
			start := x
			for x < endScan && !equalDirtyPixel(ar, br, x) {
				x++
			}
			s := span{start, x}
			if i, ok := prev[s]; ok {
				rects[i].Max.Y++
				next[s] = i
				continue
			}
			if len(rects) == maxRects {
				return nil, true, nil
			}
			next[s] = len(rects)
			rects = append(rects, image.Rect(a.bounds.Min.X+start, a.bounds.Min.Y+y, a.bounds.Min.X+x, a.bounds.Min.Y+y+1))
		}
		prev, next = next, prev
	}
	return rects, false, nil
}

// dirtyRowScanBounds skips equal blocks at both ends of an already changed
// row. Start and end are measured in pixels, so the remaining scan stays exact.
func dirtyRowScanBounds(a, b []byte) (int, int) {
	const blockBytes = 32 * 4
	start, end := 0, len(a)
	for end-start >= blockBytes && bytes.Equal(a[start:start+blockBytes], b[start:start+blockBytes]) {
		start += blockBytes
	}
	for end-start >= blockBytes && bytes.Equal(a[end-blockBytes:end], b[end-blockBytes:end]) {
		end -= blockBytes
	}
	return start / 4, end / 4
}

func equalDirtyPixel(a, b []byte, x int) bool {
	i := x * 4
	return binary.LittleEndian.Uint32(a[i:]) == binary.LittleEndian.Uint32(b[i:])
}

type dirtyFrameView struct {
	bounds   image.Rectangle
	pix      []byte
	stride   int
	straight bool
}

// Restrict this core to known packed capture layouts: arbitrary image.Image
// implementations cannot attest their backing storage before pixel access.
func dirtyFrame(img image.Image) (dirtyFrameView, error) {
	var f dirtyFrameView
	if util.IsNil(img) {
		return f, fmt.Errorf("screen: nil dirty frame")
	}
	switch p := img.(type) {
	case *image.RGBA:
		f = dirtyFrameView{p.Rect, p.Pix, p.Stride, false}
	case *image.NRGBA:
		f = dirtyFrameView{p.Rect, p.Pix, p.Stride, true}
	default:
		return f, fmt.Errorf("screen: unsupported dirty frame layout")
	}
	w, h, ok := safePixelRectDimensions(f.bounds)
	row, rowOK := safePixelRowBytes(w)
	// Division avoids overflow even for a malicious stride or height.
	if !ok || !rowOK || h <= 0 || f.stride < row || len(f.pix) < row ||
		h-1 > (len(f.pix)-row)/f.stride {
		return dirtyFrameView{}, fmt.Errorf("screen: invalid dirty frame geometry or storage")
	}
	return f, nil
}
