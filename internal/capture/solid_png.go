package capture

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"io"
	"sync"
)

var pngCompressors sync.Pool

func pngCompressor(dst io.Writer) (*zlib.Writer, error) {
	if z, ok := pngCompressors.Get().(*zlib.Writer); ok {
		z.Reset(dst)
		return z, nil
	}
	return zlib.NewWriterLevel(dst, zlib.BestSpeed)
}

func closePNGCompressor(z *zlib.Writer) error {
	if err := z.Close(); err != nil {
		return err
	}
	// Detach the output buffer and its caller before retaining the compressor.
	z.Reset(io.Discard)
	pngCompressors.Put(z)
	return nil
}

// TryEncodeFastPNG encodes large, opaque packed frames. It returns false
// without writing when the caller should use the general encoder.
//
//nolint:gocyclo // Image layout and encoding choices share one validated fast path.
func TryEncodeFastPNG(ctx context.Context, dst io.Writer, img image.Image) (bool, error) {
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	// Bound the scanline and compression workspace. Larger images keep the
	// streaming standard encoder, and smaller ones rarely amortize detection.
	if width <= 0 || height <= 0 || width > 65535 || height > 65535 {
		return false, nil
	}
	if pixels := uint64(width) * uint64(height); pixels < 1<<18 || pixels > 64<<20 {
		return false, nil
	}
	var pix []byte
	var stride int
	switch src := img.(type) {
	case *image.RGBA:
		pix, stride = src.Pix, src.Stride
	case *image.NRGBA:
		pix, stride = src.Pix, src.Stride
	default:
		return false, nil
	}
	rowBytes := width * 4
	if len(pix) < rowBytes || stride < rowBytes || (len(pix)-rowBytes)/stride < height-1 {
		return false, nil
	}
	solid, err := solidColor(ctx, pix, stride, rowBytes, height)
	if err != nil {
		return false, err
	}
	if solid != nil {
		return true, encodeSolidPNG(ctx, dst, bounds, solid)
	}
	if opaque, err := opaquePackedRows(ctx, pix, stride, rowBytes, height); !opaque || err != nil {
		return false, err
	}
	return true, encodePackedRGBPNG(ctx, dst, width, height, stride, pix)
}

// A single-color indexed PNG consists of zero-valued scanlines. Compress the
// same packed row for every scanline instead of building each row pixel by pixel.
func encodeSolidPNG(ctx context.Context, dst io.Writer, bounds image.Rectangle, color *[3]byte) error {
	var compressed bytes.Buffer
	z, err := pngCompressor(&compressed)
	if err != nil {
		return err
	}
	row := make([]byte, 1+(bounds.Dx()+7)/8)
	for range bounds.Dy() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := z.Write(row); err != nil {
			return err
		}
	}
	if err := closePNGCompressor(z); err != nil {
		return err
	}
	const depth, indexedColor = 1, 3
	w := pngWriter{dst: dst}
	if err := w.writeHeader(bounds.Dx(), bounds.Dy(), depth, indexedColor); err != nil {
		return err
	}
	if err := w.writeChunk("PLTE", color[:]); err != nil {
		return err
	}
	if err := w.writeChunk("IDAT", compressed.Bytes()); err != nil {
		return err
	}
	return w.writeChunk("IEND", nil)
}

type pngWriter struct {
	dst    io.Writer
	header [8]byte
}

func (w *pngWriter) writeHeader(width, height int, depth, colorType byte) error {
	if _, err := io.WriteString(w.dst, "\x89PNG\r\n\x1a\n"); err != nil {
		return err
	}
	var header [13]byte
	binary.BigEndian.PutUint32(header[:4], uint32(width))
	binary.BigEndian.PutUint32(header[4:8], uint32(height))
	header[8], header[9] = depth, colorType
	return w.writeChunk("IHDR", header[:])
}

func (w *pngWriter) writeChunk(kind string, payload []byte) error {
	header := &w.header
	binary.BigEndian.PutUint32(header[:4], uint32(len(payload)))
	copy(header[4:], kind)
	if _, err := w.dst.Write(header[:]); err != nil {
		return err
	}
	if _, err := w.dst.Write(payload); err != nil {
		return err
	}
	checksum := crc32.Update(crc32.ChecksumIEEE(header[4:]), crc32.IEEETable, payload)
	footer := header[:4]
	binary.BigEndian.PutUint32(footer, checksum)
	_, err := w.dst.Write(footer)
	return err
}

// Solid opaque crops can skip RGB conversion and PNG filtering. Reject
// other crops as soon as a pixel differs.
func solidColor(ctx context.Context, pix []byte, stride, rowBytes, height int) (*[3]byte, error) {
	if pix[3] != 255 {
		return nil, nil
	}
	want := binary.LittleEndian.Uint32(pix)
	// Reject a differing tail before scanning almost the entire crop.
	last := (height-1)*stride + rowBytes - 4
	if binary.LittleEndian.Uint32(pix[last:]) != want {
		return nil, nil
	}
	for y := range height {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		offset := y * stride
		row := pix[offset : offset+rowBytes]
		// Comparing neighbors makes a uniform row one equality check.
		if binary.LittleEndian.Uint32(row) != want || !bytes.Equal(row[4:], row[:rowBytes-4]) {
			return nil, nil
		}
	}
	return &[3]byte{pix[0], pix[1], pix[2]}, nil
}
