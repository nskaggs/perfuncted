package find

import (
	"hash/crc32"
	"image"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
)

// pixelHashNRGBA preserves draw.Draw's premultiplied RGBA byte stream without
// materializing a second full image. It is used only for the default CRC32;
// custom hashers retain their existing Write boundaries and override behavior.
func pixelHashNRGBA(img *image.NRGBA, bounds image.Rectangle) uint32 {
	if img == nil || !validPackedImageLayout(img) || bounds.Empty() {
		return 0
	}
	rowBytes, ok := packedRowBytes(bounds.Dx())
	if !ok {
		return 0
	}
	// Limit copying and premultiplication when only part of a row has transparency.
	const chunkBytes = 4 * 1024
	var scratch []byte
	var sum uint32
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		start := img.PixOffset(bounds.Min.X, y)
		row := img.Pix[start : start+rowBytes]
		for offset := 0; offset < len(row); offset += chunkBytes {
			src := row[offset : offset+min(chunkBytes, len(row)-offset)]
			if capture.OpaqueRGBA(src) {
				sum = crc32.Update(sum, crc32.IEEETable, src)
				continue
			}
			if scratch == nil {
				scratch = make([]byte, min(rowBytes, chunkBytes))
			}
			dst := scratch[:len(src)]
			copy(dst, src)
			for i := 3; i < len(dst); i += 4 {
				if src[i] == 255 {
					continue
				}
				// Match image/draw's NRGBA -> RGBA Src conversion, including
				// its 16-bit expansion and truncation for partial alpha.
				a := uint32(src[i])
				alpha := a<<8 | a
				dst[i-3] = uint8(uint32(src[i-3]) * alpha / (0xff * 256))
				dst[i-2] = uint8(uint32(src[i-2]) * alpha / (0xff * 256))
				dst[i-1] = uint8(uint32(src[i-1]) * alpha / (0xff * 256))
			}
			sum = crc32.Update(sum, crc32.IEEETable, dst)
		}
	}
	return sum
}
