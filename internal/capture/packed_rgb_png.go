package capture

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"io"
)

func opaquePackedRows(ctx context.Context, pix []byte, stride, rowBytes, height int) (bool, error) {
	const alphaMask = uint64(0xff000000ff000000)
	for y := range height {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		data := pix[y*stride : y*stride+rowBytes]
		for len(data) >= 8 {
			if binary.LittleEndian.Uint64(data)&alphaMask != alphaMask {
				return false, nil
			}
			data = data[8:]
		}
		if len(data) > 0 && data[3] != 255 {
			return false, nil
		}
	}
	return true, nil
}

type pngIDATWriter struct{ dst io.Writer }

func (w pngIDATWriter) Write(p []byte) (int, error) {
	if err := writePNGChunk(w.dst, "IDAT", p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func encodePackedRGBPNG(ctx context.Context, dst io.Writer, width, height, stride int, pix []byte) error {
	const depth, trueColor = 8, 2
	if err := writePNGHeader(dst, width, height, depth, trueColor); err != nil {
		return err
	}
	data := bufio.NewWriterSize(pngIDATWriter{dst}, 32<<10)
	z, err := zlib.NewWriterLevel(data, zlib.BestSpeed)
	if err != nil {
		return err
	}
	row := make([]byte, 1+width*3)
	var previous []byte
	for y := range height {
		if err := ctx.Err(); err != nil {
			return err
		}
		source := pix[y*stride : y*stride+width*4]
		switch {
		case y == 0:
			row[0] = 1 // Sub.
			copy(row[1:4], source[:3])
			for column := 1; column < width; column++ {
				in, out := column*4, 1+column*3
				_ = row[out+2]
				_ = source[in+2]
				row[out] = source[in] - source[in-4]
				row[out+1] = source[in+1] - source[in-3]
				row[out+2] = source[in+2] - source[in-2]
			}
		case bytes.Equal(source, previous):
			row[0] = 2 // Up.
			clear(row[1:])
		default:
			row[0] = 4 // Paeth.
			for i := range 3 {
				row[1+i] = source[i] - previous[i]
			}
			for column := 1; column < width; column++ {
				in, out := column*4, 1+column*3
				_ = row[out+2]
				_ = source[in+2]
				_ = previous[in+2]
				left := binary.LittleEndian.Uint32(source[in-4 : in])
				corner := binary.LittleEndian.Uint32(previous[in-4 : in])
				switch {
				case left == corner:
					// Paeth predicts the upper pixel when left equals upper left.
					row[out] = source[in] - previous[in]
					row[out+1] = source[in+1] - previous[in+1]
					row[out+2] = source[in+2] - previous[in+2]
				case binary.LittleEndian.Uint32(previous[in:in+4]) == corner:
					row[out] = source[in] - source[in-4]
					row[out+1] = source[in+1] - source[in-3]
					row[out+2] = source[in+2] - source[in-2]
				default:
					row[out] = source[in] - predictPaeth(source[in-4], previous[in], previous[in-4])
					row[out+1] = source[in+1] - predictPaeth(source[in-3], previous[in+1], previous[in-3])
					row[out+2] = source[in+2] - predictPaeth(source[in-2], previous[in+2], previous[in-2])
				}
			}
		}
		if _, err := z.Write(row); err != nil {
			return err
		}
		previous = source
	}
	if err := z.Close(); err != nil {
		return err
	}
	if err := data.Flush(); err != nil {
		return err
	}
	return writePNGChunk(dst, "IEND", nil)
}

func predictPaeth(left, up, upperLeft byte) byte {
	lo, hi := min(left, up), max(left, up)
	// Fold the midpoints between the three predictors into one threshold.
	// The inclusive bounds preserve Paeth's preference for left and up
	// over upper left when their distances tie.
	threshold := 3*int32(upperLeft) - int32(left) - int32(up)
	// A negative difference supplies all bits of the selected predictor.
	below := byte((int32(hi) - threshold - 1) >> 31)
	above := byte((threshold - int32(lo) - 1) >> 31)
	return lo&below | hi&above | upperLeft&^(below|above)
}
