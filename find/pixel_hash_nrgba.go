package find

import (
	"hash/crc32"
	"image"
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
	var scratch [32 * 1024]byte
	chunk := scratch[:min(rowBytes, len(scratch))]
	var sum uint32
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		start := img.PixOffset(bounds.Min.X, y)
		row := img.Pix[start : start+rowBytes]
		for offset := 0; offset < len(row); offset += len(chunk) {
			dst := chunk[:min(len(chunk), len(row)-offset)]
			src := row[offset : offset+len(dst)]
			copy(dst, src)
			for i := 0; i < len(dst); i += 4 {
				if src[i+3] == 255 {
					continue
				}
				// Match image/draw's NRGBA -> RGBA Src conversion, including
				// its 16-bit expansion and truncation for partial alpha.
				alpha := uint32(src[i+3]) * 0x101
				dst[i] = uint8(uint32(src[i]) * alpha / 0xff >> 8)
				dst[i+1] = uint8(uint32(src[i+1]) * alpha / 0xff >> 8)
				dst[i+2] = uint8(uint32(src[i+2]) * alpha / 0xff >> 8)
			}
			sum = crc32.Update(sum, crc32.IEEETable, dst)
		}
	}
	return sum
}
