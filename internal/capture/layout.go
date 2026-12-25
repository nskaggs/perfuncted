// Package capture contains backend-independent capture buffer validation.
package capture

import (
	"encoding/binary"
	"fmt"
	"image"
	"math"
	"math/bits"

	"github.com/nskaggs/perfuncted/v2/internal/util"
)

// PointsBounds returns the smallest region containing every requested pixel.
func PointsBounds(points []image.Point) (image.Rectangle, error) {
	if len(points) == 0 {
		return image.Rectangle{}, nil
	}
	minimum, maximum := points[0], points[0]
	for _, point := range points {
		if point.X == math.MaxInt || point.Y == math.MaxInt {
			return image.Rectangle{}, fmt.Errorf("screen: pixel coordinate overflows capture bounds: %v", point)
		}
		minimum = image.Pt(min(minimum.X, point.X), min(minimum.Y, point.Y))
		maximum = image.Pt(max(maximum.X, point.X), max(maximum.Y, point.Y))
	}
	// A rectangle excludes its maximum edge. Include the last requested pixel.
	bounds := image.Rectangle{Min: minimum, Max: maximum.Add(image.Pt(1, 1))}
	if bounds.Dx() <= 0 || bounds.Dy() <= 0 {
		return image.Rectangle{}, fmt.Errorf("screen: pixel span overflows capture bounds: %v", bounds)
	}
	return bounds, nil
}

// ValidateImageLayout rejects malformed built-in packed image buffers
// before passing them to pixel accessors or PNG encoding. A remote capture
// backend must not be able to panic the caller using a truncated Pix slice.
func ValidateImageLayout(img image.Image) error {
	if util.IsNil(img) {
		return fmt.Errorf("screen: invalid capture: nil image")
	}
	switch frame := img.(type) {
	case *image.RGBA:
		return validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 4)
	case *image.NRGBA:
		return validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 4)
	case *image.RGBA64:
		return validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 8)
	case *image.NRGBA64:
		return validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 8)
	case *image.Gray:
		return validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 1)
	case *image.Gray16:
		return validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 2)
	case *image.Alpha:
		return validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 1)
	case *image.Alpha16:
		return validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 2)
	case *image.Paletted:
		return validatePalettedCapture(frame)
	case *image.CMYK:
		return validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 4)
	case *image.YCbCr:
		return validateYCbCrCapturePlanes(frame)
	case *image.NYCbCrA:
		if err := validateYCbCrCapturePlanes(&frame.YCbCr); err != nil {
			return err
		}
		return validatePackedCaptureRows(frame.Rect, frame.AStride, frame.A, 1)
	default:
		return nil
	}
}

func validatePalettedCapture(frame *image.Paletted) error {
	if err := validatePackedCaptureRows(frame.Rect, frame.Stride, frame.Pix, 1); err != nil {
		return err
	}
	if frame.Rect.Empty() {
		return nil
	}
	for i, c := range frame.Palette {
		if util.IsNil(c) {
			return fmt.Errorf("screen: invalid capture palette color at index %d", i)
		}
	}
	if len(frame.Palette) >= 256 {
		return nil
	}
	width := frame.Rect.Dx()
	for y := frame.Rect.Min.Y; y < frame.Rect.Max.Y; y++ {
		offset := frame.PixOffset(frame.Rect.Min.X, y)
		for _, index := range frame.Pix[offset : offset+width] {
			if int(index) >= len(frame.Palette) {
				return fmt.Errorf("screen: invalid capture palette index %d", index)
			}
		}
	}
	return nil
}

func validateYCbCrCapturePlanes(frame *image.YCbCr) error {
	if err := validatePackedCaptureRows(frame.Rect, frame.YStride, frame.Y, 1); err != nil {
		return err
	}
	width, height := frame.Rect.Dx(), frame.Rect.Dy()
	if width == 0 || height == 0 {
		return nil
	}
	xSubsample, ySubsample := 1, 1
	switch frame.SubsampleRatio {
	case image.YCbCrSubsampleRatio422:
		xSubsample = 2
	case image.YCbCrSubsampleRatio420:
		xSubsample, ySubsample = 2, 2
	case image.YCbCrSubsampleRatio440:
		ySubsample = 2
	case image.YCbCrSubsampleRatio411:
		xSubsample = 4
	case image.YCbCrSubsampleRatio410:
		xSubsample, ySubsample = 4, 2
	}
	chromaWidth := (frame.Rect.Max.X-1)/xSubsample - frame.Rect.Min.X/xSubsample + 1
	chromaHeight := (frame.Rect.Max.Y-1)/ySubsample - frame.Rect.Min.Y/ySubsample + 1
	chromaBounds := image.Rect(0, 0, chromaWidth, chromaHeight)
	if err := validatePackedCaptureRows(chromaBounds, frame.CStride, frame.Cb, 1); err != nil {
		return err
	}
	return validatePackedCaptureRows(chromaBounds, frame.CStride, frame.Cr, 1)
}

func validatePackedCaptureRows(rect image.Rectangle, stride int, pix []byte, bytesPerPixel int) error {
	width, height := rect.Dx(), rect.Dy()
	if rect.Max.X < rect.Min.X || rect.Max.Y < rect.Min.Y || width < 0 || height < 0 {
		return fmt.Errorf("screen: invalid capture bounds %v", rect)
	}
	if width == 0 || height == 0 {
		return nil
	}
	maxInt := int(^uint(0) >> 1)
	if width > maxInt/bytesPerPixel {
		return fmt.Errorf("screen: invalid capture width %d overflows pixel row", width)
	}
	bytesPerRow := width * bytesPerPixel
	if stride < bytesPerRow || len(pix) < bytesPerRow || (height-1) > (len(pix)-bytesPerRow)/stride {
		return fmt.Errorf("screen: invalid capture stride=%d bytes=%d bounds=%v", stride, len(pix), rect)
	}
	return nil
}

func AxisSpan(min, max int) (uint64, bool) {
	if max <= min {
		return 0, false
	}
	span := uint64(max) - uint64(min)
	return span, span <= uint64(^uint(0)>>1)
}

func ScaleOffset(offset, sourceSpan, destinationSpan uint64) uint64 {
	high, low := bits.Mul64(offset, destinationSpan)
	quotient, _ := bits.Div64(high, low, sourceSpan)
	return quotient
}

// OpaqueRGBA reports whether every alpha byte in a row of whole RGBA or NRGBA pixels is 255.
func OpaqueRGBA(pixels []byte) bool {
	const alphaMask = 0xff000000ff000000
	for len(pixels) >= 32 {
		a := binary.LittleEndian.Uint64(pixels) & binary.LittleEndian.Uint64(pixels[8:])
		b := binary.LittleEndian.Uint64(pixels[16:]) & binary.LittleEndian.Uint64(pixels[24:])
		if a&b&alphaMask != alphaMask {
			return false
		}
		pixels = pixels[32:]
	}
	for len(pixels) >= 8 {
		if binary.LittleEndian.Uint64(pixels)&alphaMask != alphaMask {
			return false
		}
		pixels = pixels[8:]
	}
	return len(pixels) == 0 || pixels[3] == 255
}

// ConvertPackedBGRA writes opaque RGBA pixels to dst. The slices must have
// equal lengths in whole pixels and may be identical or disjoint.
func ConvertPackedBGRA(dst, src []byte) {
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

// Shift out the old alpha and insert opaque alpha before reversing the bytes.
func opaqueRGBA(bgra uint32) uint32 {
	return bits.ReverseBytes32(bgra<<8 | 0xff)
}
