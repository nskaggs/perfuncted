package screen

import (
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math/bits"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/util"
)

// requireCapturedImage rejects a decode that produced no pixels.
//
// The decoders return a zero-sized image rather than an error when the buffer
// is unusable or the requested region does not intersect the output, because
// they are called from inside a frame callback that has no way to report a
// failure of its own. Handing that to a caller as a successful capture would
// read as a transparent black frame, so the emptiness is turned into an error
// here, at the seam that returns an image.
func requireCapturedImage(backend string, img image.Image) (image.Image, error) {
	if util.IsNil(img) {
		return nil, fmt.Errorf("screen/%s: capture produced no image", backend)
	}
	if img.Bounds().Empty() {
		return nil, fmt.Errorf(
			"screen/%s: capture produced an empty image, the requested region is not on the output",
			backend,
		)
	}
	return img, nil
}

func capturedPixelHash(ctx context.Context, img image.Image) (uint32, error) {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return 0, err
	}
	hash := find.PixelHash(img, nil)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return 0, err
	}
	return hash, nil
}

// decodeBGRA decodes raw BGRA pixel data (little-endian byte order) into an
// RGBA image. The stride parameter specifies bytes per row—this may be w*4 for
// tightly-packed data, or a larger compositor-supplied value with padding.
//
// This function is used by multiple backends (wlrscreencopy, extcapture, x11)
// that all receive BGRA frames from the compositor or X server.
func decodeBGRA(data []byte, w, h, stride int) *image.RGBA {
	return decodeBGRAInto(data, w, h, stride, nil)
}

func decodeBGRAInto(data []byte, w, h, stride int, buffer *[]byte) *image.RGBA {
	if len(data) == 0 || w <= 0 || h <= 0 || stride <= 0 {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	rowBytes, ok := safePixelRowBytes(w)
	if !ok || stride < rowBytes || h > int(^uint(0)>>1)/rowBytes {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	img := checkoutRGBA(image.Rect(0, 0, w, h), rowBytes, buffer)
	if stride == rowBytes && len(data) >= len(img.Pix) {
		convertPackedBGRA(img.Pix, data[:len(img.Pix)])
		return img
	}
	if buffer != nil {
		clear(img.Pix)
	}
	for row := 0; row < h; row++ {
		if row > int(^uint(0)>>1)/stride {
			break
		}
		srcStart := row * stride
		if srcStart >= len(data) {
			break
		}
		dstOff := row * img.Stride
		decodeBGRARow(img.Pix[dstOff:dstOff+rowBytes], data[srcStart:])
	}
	return img
}

// decodeBGRARect decodes a sub-rectangle of raw BGRA pixel data into an RGBA
// image. This avoids allocating and decoding the entire screen when only a
// small region is needed.
func decodeBGRARect(data []byte, w, h, stride int, rect image.Rectangle) *image.RGBA {
	return decodeBGRARectInto(data, w, h, stride, rect, nil)
}

//nolint:gocyclo // Keep packed decoding, bounds and scratch-buffer reuse together on the measured hot path.
func decodeBGRARectInto(data []byte, w, h, stride int, rect image.Rectangle, buffer *[]byte) *image.RGBA {
	if len(data) == 0 || w <= 0 || h <= 0 || stride <= 0 {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	fullRowBytes, ok := safePixelRowBytes(w)
	if !ok || stride < fullRowBytes {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	r := rect.Intersect(image.Rect(0, 0, w, h))
	if r.Empty() {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	rowBytes, ok := safePixelRowBytes(r.Dx())
	if !ok || r.Dy() > int(^uint(0)>>1)/rowBytes {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	out := checkoutRGBA(r, rowBytes, buffer)
	if buffer != nil && r.Max.Y > len(data)/stride {
		clear(out.Pix)
	}
	xOffset := r.Min.X * 4
	for y := 0; y < r.Dy(); y++ {
		row := r.Min.Y + y
		if row > (int(^uint(0)>>1)-xOffset)/stride {
			break
		}
		srcStart := row*stride + xOffset
		if srcStart >= len(data) {
			break
		}
		dstOff := y * out.Stride
		decodeBGRARow(out.Pix[dstOff:dstOff+rowBytes], data[srcStart:])
	}
	return out
}

func checkoutRGBA(rect image.Rectangle, rowBytes int, buffer *[]byte) *image.RGBA {
	if buffer == nil {
		return image.NewRGBA(rect)
	}
	size := rowBytes * rect.Dy()
	if cap(*buffer) < size {
		*buffer = make([]byte, size)
	}
	return &image.RGBA{Pix: (*buffer)[:size:size], Stride: rowBytes, Rect: rect}
}

func safePixelRowBytes(width int) (int, bool) {
	if width <= 0 || width > int(^uint(0)>>1)/4 {
		return 0, false
	}
	return width * 4, true
}

// Capture buffers are separate from the transport. Convert complete rows
// directly and leave any missing pixels in a truncated row untouched.
func decodeBGRARow(dst, src []byte) {
	if len(src) >= len(dst) {
		convertPackedBGRA(dst, src[:len(dst)])
		return
	}
	copyBGRA(dst, src)
}

func copyBGRA(dst, src []byte) {
	n := len(src)
	if len(dst) < n {
		n = len(dst)
	}
	n -= n % 4
	// Use the optimized bulk copy for the unchanged green byte before
	// swapping B/R and canonicalizing the alpha byte in place.
	copy(dst[:n], src[:n])
	for i := 0; i < n; i += 4 {
		dst[i], dst[i+2] = dst[i+2], dst[i]
		dst[i+3] = 0xff
	}
}

func convertPackedBGRA(dst, src []byte) {
	n := len(dst)
	i := 0
	for ; i <= n-16; i += 16 {
		from, to := src[i:i+16], dst[i:i+16]
		binary.LittleEndian.PutUint32(to[0:4], opaqueRGBA(binary.LittleEndian.Uint32(from[0:4])))
		binary.LittleEndian.PutUint32(to[4:8], opaqueRGBA(binary.LittleEndian.Uint32(from[4:8])))
		binary.LittleEndian.PutUint32(to[8:12], opaqueRGBA(binary.LittleEndian.Uint32(from[8:12])))
		binary.LittleEndian.PutUint32(to[12:16], opaqueRGBA(binary.LittleEndian.Uint32(from[12:16])))
	}
	for ; i <= n-4; i += 4 {
		binary.LittleEndian.PutUint32(dst[i:i+4], opaqueRGBA(binary.LittleEndian.Uint32(src[i:i+4])))
	}
}

// Reverse BGRA, shift away its old alpha, and make the pixel opaque.
func opaqueRGBA(bgra uint32) uint32 {
	return bits.ReverseBytes32(bgra)>>8 | 0xff000000
}

type bgraColorRange struct {
	low, width color.RGBA
}

func newBGRAColorRange(target color.RGBA, tolerance int) (bgraColorRange, error) {
	if tolerance < 0 || tolerance > 255 {
		return bgraColorRange{}, fmt.Errorf("screen: color tolerance %d is outside 0..255", tolerance)
	}
	limits := func(channel uint8) (uint8, uint8) {
		low := max(0, int(channel)-tolerance)
		high := min(255, int(channel)+tolerance)
		return uint8(low), uint8(high - low)
	}
	var search bgraColorRange
	search.low.R, search.width.R = limits(target.R)
	search.low.G, search.width.G = limits(target.G)
	search.low.B, search.width.B = limits(target.B)
	return search, nil
}

// firstMatch returns the byte offset of the first matching pixel in a validated BGRA span.
func (s bgraColorRange) firstMatch(ctx context.Context, pixels []byte) int {
	const bytesPerCheck = 128 * 4
	for start := 0; start < len(pixels); start += bytesPerCheck {
		if ctx.Err() != nil {
			return -1
		}
		chunk := pixels[start:min(start+bytesPerCheck, len(pixels))]
		for off := 0; off+3 < len(chunk); off += 4 {
			pixel := chunk[off : off+4]
			// Byte subtraction wraps values below the lower bound above its width.
			if pixel[0]-s.low.B <= s.width.B && pixel[1]-s.low.G <= s.width.G && pixel[2]-s.low.R <= s.width.R {
				return start + off
			}
		}
	}
	return -1
}

// cropRGBA extracts the sub-rectangle rect from a full-screen RGBA image,
// returning a new image with bounds starting at (0, 0). Pixels outside the
// source image are left as zero (transparent black).
func cropRGBA(src *image.RGBA, rect image.Rectangle) *image.RGBA {
	if src == nil {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	if src.Bounds() == rect && rect.Min == (image.Point{0, 0}) {
		// The identity fast path must not hand callers malformed pixel storage:
		// RGBAAt would otherwise panic rather than fail closed on an incomplete
		// compositor frame. Other crop paths validate backing storage per row.
		if rect.Empty() || capture.ValidateImageLayout(src) != nil {
			return image.NewRGBA(image.Rectangle{})
		}
		return src
	}
	width, height, ok := captureCropDimensions(rect)
	if !ok {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	r := rect.Intersect(src.Bounds())
	if r.Empty() {
		return out
	}
	if _, _, sourceOK := safePixelRectDimensions(src.Rect); !sourceOK || src.Stride <= 0 {
		return out
	}
	// dstX/dstY: top-left offset within out for the intersected region.
	dstX := r.Min.X - rect.Min.X
	dstY := r.Min.Y - rect.Min.Y
	w4, ok := safePixelRowBytes(r.Dx())
	if !ok {
		return out
	}
	for y := 0; y < r.Dy(); y++ {
		copyRGBARow(out, src, r, dstX, dstY, y, w4)
	}
	return out
}

func copyRGBARow(dst, src *image.RGBA, r image.Rectangle, dstX, dstY, y, rowBytes int) {
	srcRow := r.Min.Y + y - src.Rect.Min.Y
	srcCol := r.Min.X - src.Rect.Min.X
	if srcRow < 0 || srcCol < 0 || srcRow > int(^uint(0)>>1)/src.Stride {
		return
	}
	srcOff := srcRow * src.Stride
	if srcCol > int(^uint(0)>>1)/4 || srcOff > int(^uint(0)>>1)-srcCol*4 {
		return
	}
	srcOff += srcCol * 4
	dstOff := (dstY+y)*dst.Stride + dstX*4
	if srcOff < 0 || srcOff > len(src.Pix) || rowBytes > len(src.Pix)-srcOff || dstOff < 0 || dstOff > len(dst.Pix) || rowBytes > len(dst.Pix)-dstOff {
		return
	}
	copy(dst.Pix[dstOff:dstOff+rowBytes], src.Pix[srcOff:srcOff+rowBytes])
}

func safePixelRectDimensions(rect image.Rectangle) (width, height int, ok bool) {
	if rect.Empty() {
		return 0, 0, true
	}
	width, ok = safePixelDimension(rect.Min.X, rect.Max.X)
	if !ok {
		return 0, 0, false
	}
	height, ok = safePixelDimension(rect.Min.Y, rect.Max.Y)
	if !ok {
		return 0, 0, false
	}
	rowBytes, ok := safePixelRowBytes(width)
	if !ok || height > int(^uint(0)>>1)/rowBytes {
		return 0, 0, false
	}
	return width, height, true
}

func safePixelDimension(min, max int) (int, bool) {
	if max < min {
		return 0, false
	}
	distance := uint64(max) - uint64(min)
	if distance > uint64(^uint(0)>>1) {
		return 0, false
	}
	return int(distance), true
}

// An allocated crop must obey the same dimension limits as a decoded capture,
// even when it would mostly contain padding around a small source image.
func captureCropDimensions(rect image.Rectangle) (width, height int, ok bool) {
	width, height, ok = safePixelRectDimensions(rect)
	return width, height, ok && validCaptureDimensions(uint64(width), uint64(height))
}

func cropImage(img image.Image, rect image.Rectangle) image.Image {
	if rect.Empty() {
		return img
	}
	if rgba, ok := img.(*image.RGBA); ok {
		return cropRGBA(rgba, rect)
	}
	if capture.ValidateImageLayout(img) != nil {
		return image.NewRGBA(image.Rectangle{})
	}
	r := rect.Intersect(img.Bounds())
	si, hasSubImage := img.(interface {
		SubImage(image.Rectangle) image.Image
	})
	if hasSubImage && r == rect {
		return si.SubImage(r)
	}
	if r.Empty() && !hasSubImage {
		// A generic image with no accessible pixels cannot establish a
		// trustworthy crop. Preserve the existing empty-result contract.
		return image.NewRGBA(image.Rectangle{})
	}
	if r != rect {
		// Standard images with SubImage support retain requested geometry
		// and transparent padding even for completely disjoint regions.
		// Partially clipped generic images also preserve their geometry.
		width, height, ok := captureCropDimensions(rect)
		if !ok {
			return image.NewRGBA(image.Rectangle{})
		}
		out := image.NewRGBA(image.Rect(0, 0, width, height))
		position := r.Min.Sub(rect.Min)
		draw.Draw(out, image.Rectangle{Min: position, Max: position.Add(r.Size())}, img, r.Min, draw.Src)
		return out
	}
	if _, _, ok := captureCropDimensions(r); !ok {
		return image.NewRGBA(image.Rectangle{})
	}
	out := image.NewRGBA(r)
	draw.Draw(out, out.Bounds(), img, r.Min, draw.Src)
	return out
}
