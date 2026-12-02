//go:build linux

package screen

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"reflect"
	"testing"

	"github.com/godbus/dbus/v5"
)

// Frozen full-frame decoder from before ROI decoding. Keep its full allocation
// and row traversal as a correctness oracle, not a benchmark implementation.
func performanceOriginalKWinPixels(data []byte, rect image.Rectangle, results map[string]dbus.Variant) (image.Image, error) {
	if img, err := png.Decode(bytes.NewReader(data)); err == nil {
		return img, nil
	}
	w, h := rect.Dx(), rect.Dy()
	if v, ok := results["width"]; ok {
		if n, ok := v.Value().(uint32); ok && n > 0 {
			w = int(n)
		}
	}
	if v, ok := results["height"]; ok {
		if n, ok := v.Value().(uint32); ok && n > 0 {
			h = int(n)
		}
	}
	stride := w * 4
	if v, ok := results["stride"]; ok {
		if n, ok := v.Value().(uint32); ok && n > 0 {
			stride = int(n)
		}
	}
	isRGBA := false
	if v, ok := results["format"]; ok {
		if n, ok := v.Value().(uint32); ok && n == 17 {
			isRGBA = true
		}
	}
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("screen/kwin: invalid pixel dimensions %dx%d", w, h)
	}
	if stride <= 0 || uint64(stride) < uint64(w)*4 {
		return nil, fmt.Errorf("screen/kwin: invalid pixel stride %d for width %d", stride, w)
	}
	required := uint64(h) * uint64(stride)
	if required > uint64(len(data)) {
		return nil, fmt.Errorf("screen/kwin: short pixel buffer: got %d bytes, want %d (stride=%d)", len(data), required, stride)
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	if isRGBA && stride == img.Stride {
		copy(img.Pix, data[:h*stride])
		return img, nil
	}
	for y := 0; y < h; y++ {
		src := data[y*stride : y*stride+w*4]
		dst := img.Pix[y*img.Stride : y*img.Stride+w*4]
		if isRGBA {
			copy(dst, src)
		} else {
			for x := 0; x < w*4; x += 4 {
				dst[x], dst[x+1], dst[x+2], dst[x+3] = src[x+2], src[x+1], src[x], src[x+3]
			}
		}
	}
	return img, nil
}

func performanceOriginalKWinRegion(data []byte, fallback image.Rectangle, results map[string]dbus.Variant, region image.Rectangle) (image.Image, error) {
	img, err := performanceOriginalKWinPixels(data, fallback, results)
	if err != nil || region.Empty() {
		return img, err
	}
	if region.Intersect(img.Bounds()).Empty() {
		return nil, fmt.Errorf("screen/kwin: region outside captured workspace")
	}
	return requireCapturedImage("screen/kwin", cropImage(img, region))
}

func performanceCheckKWinImages(t *testing.T, got, want image.Image) {
	t.Helper()
	if reflect.TypeOf(got) != reflect.TypeOf(want) || got.Bounds() != want.Bounds() {
		t.Fatalf("image type/bounds=%T %v want=%T %v", got, got.Bounds(), want, want.Bounds())
	}
	bounds := want.Bounds()
	switch reference := want.(type) {
	case *image.NRGBA:
		actual, ok := got.(*image.NRGBA)
		if !ok {
			t.Fatalf("image type = %T; want *image.NRGBA", got)
		}
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			a, b := actual.PixOffset(bounds.Min.X, y), reference.PixOffset(bounds.Min.X, y)
			if !bytes.Equal(actual.Pix[a:a+bounds.Dx()*4], reference.Pix[b:b+bounds.Dx()*4]) {
				t.Fatalf("NRGBA row %d changed, including hidden color bytes", y)
			}
		}
	case *image.RGBA:
		actual, ok := got.(*image.RGBA)
		if !ok {
			t.Fatalf("image type = %T; want *image.RGBA", got)
		}
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			a, b := actual.PixOffset(bounds.Min.X, y), reference.PixOffset(bounds.Min.X, y)
			if !bytes.Equal(actual.Pix[a:a+bounds.Dx()*4], reference.Pix[b:b+bounds.Dx()*4]) {
				t.Fatalf("RGBA row %d changed", y)
			}
		}
	default:
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				ar, ag, ab, aa := got.At(x, y).RGBA()
				br, bg, bb, ba := want.At(x, y).RGBA()
				if ar != br || ag != bg || ab != bb || aa != ba {
					t.Fatalf("pixel (%d,%d) changed", x, y)
				}
			}
		}
	}
}

func TestPerformanceKWinRawROIMatchesFrozenFullDecode(t *testing.T) {
	const width, height = 259, 258
	for _, format := range []uint32{4, 17} {
		for _, padding := range []int{0, 11} {
			stride := width*4 + padding
			data := make([]byte, stride*height)
			for y := 0; y < height; y++ {
				for x := 0; x < width; x++ {
					i := y*stride + x*4
					data[i], data[i+1], data[i+2], data[i+3] = byte(x), byte(255-x), byte(x*71), byte(y)
				}
			}
			metadata := map[string]dbus.Variant{
				"width": dbus.MakeVariant(uint32(width)), "height": dbus.MakeVariant(uint32(height)),
				"stride": dbus.MakeVariant(uint32(stride)), "format": dbus.MakeVariant(format),
			}
			for _, region := range []image.Rectangle{
				{}, image.Rect(0, 0, width, height), image.Rect(1, 1, 257, 257),
				image.Rect(7, 9, 8, 10), image.Rect(-3, -4, 5, 6),
				image.Rect(width-2, height-2, width+3, height+4), image.Rect(width+1, 0, width+3, 2),
			} {
				want, wantErr := performanceOriginalKWinRegion(data, image.Rectangle{}, metadata, region)
				got, err := decodeKWinPixelsRegion(data, image.Rectangle{}, metadata, region)
				if wantErr != nil {
					if err == nil || err.Error() != wantErr.Error() || got != nil {
						t.Fatalf("format=%d padding=%d region=%v image=%v err=%v want=%v", format, padding, region, got, err, wantErr)
					}
					continue
				}
				if err != nil {
					t.Fatalf("format=%d padding=%d region=%v: %v", format, padding, region, err)
				}
				performanceCheckKWinImages(t, got, want)
				if !region.Empty() && region.In(image.Rect(0, 0, width, height)) {
					packed, ok := got.(*image.NRGBA)
					if !ok {
						t.Fatalf("image type = %T; want *image.NRGBA", got)
					}
					if len(packed.Pix) != region.Dx()*region.Dy()*4 || packed.Stride != region.Dx()*4 {
						t.Fatalf("ROI retained a full decoded frame: bytes=%d stride=%d region=%v", len(packed.Pix), packed.Stride, region)
					}
				}
			}
		}
	}
}

func TestPerformanceKWinRawPixelStreamMatchesBufferedDecoder(t *testing.T) {
	const width, height = 31, 23
	for _, format := range []uint32{4, 17} {
		for _, padding := range []int{0, 7} {
			stride := width*4 + padding
			data := make([]byte, stride*height+13)
			for y := 0; y < height; y++ {
				for x := 0; x < width; x++ {
					i := y*stride + x*4
					data[i], data[i+1], data[i+2], data[i+3] = byte(x*3), byte(y*5), byte(x+y), byte(x^y)
				}
			}
			metadata := map[string]dbus.Variant{
				"width": dbus.MakeVariant(uint32(width)), "height": dbus.MakeVariant(uint32(height)),
				"stride": dbus.MakeVariant(uint32(stride)), "format": dbus.MakeVariant(format),
			}
			for _, region := range []image.Rectangle{
				{}, image.Rect(0, 0, width, height), image.Rect(3, 4, 25, 19),
				image.Rect(-2, -1, 7, 8), image.Rect(width-2, height-2, width+3, height+4),
				image.Rect(width+1, 0, width+3, 2),
			} {
				want, wantErr := decodeKWinPixelsRegion(data, image.Rectangle{}, metadata, region)
				got, err := decodeKWinPixelsStream(context.Background(), bytes.NewReader(data), image.Rectangle{}, metadata, region)
				if wantErr != nil {
					if err == nil || err.Error() != wantErr.Error() || got != nil {
						t.Fatalf("format=%d padding=%d region=%v: stream=%v %v want=%v", format, padding, region, got, err, wantErr)
					}
					continue
				}
				if err != nil {
					t.Fatalf("format=%d padding=%d region=%v: %v", format, padding, region, err)
				}
				performanceCheckKWinImages(t, got, want)
			}

			short := data[:len(data)-14]
			want, wantErr := decodeKWinPixelsRegion(short, image.Rectangle{}, metadata, image.Rect(1, 2, 4, 5))
			got, err := decodeKWinPixelsStream(context.Background(), bytes.NewReader(short), image.Rectangle{}, metadata, image.Rect(1, 2, 4, 5))
			if wantErr == nil || err == nil || err.Error() != wantErr.Error() || got != nil || want != nil {
				t.Fatalf("short frame: stream=%v %v want=%v %v", got, err, want, wantErr)
			}
		}
	}
}

func TestPerformanceKWinPNGStreamMatchesBufferedDecoder(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 9, 7))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 17)
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	metadata := map[string]dbus.Variant{
		"width": dbus.MakeVariant(uint32(100000)), "height": dbus.MakeVariant(uint32(100000)),
		"stride": dbus.MakeVariant(uint32(1)), "format": dbus.MakeVariant(uint32(17)),
	}
	for _, region := range []image.Rectangle{{}, image.Rect(2, 1, 8, 6), image.Rect(-1, -2, 4, 5), image.Rect(10, 0, 11, 1)} {
		want, wantErr := decodeKWinPixelsRegion(encoded.Bytes(), image.Rectangle{}, metadata, region)
		got, err := decodeKWinPixelsStream(context.Background(), bytes.NewReader(encoded.Bytes()), image.Rectangle{}, metadata, region)
		if wantErr != nil {
			if err == nil || err.Error() != wantErr.Error() || got != nil {
				t.Fatalf("region=%v: stream=%v %v want=%v", region, got, err, wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("region=%v: %v", region, err)
		}
		performanceCheckKWinImages(t, got, want)
	}
}

func TestPerformanceKWinROIValidatesWholeRawFrameAndOwnsPixels(t *testing.T) {
	const width, height, stride = 10, 10, 48
	metadata := map[string]dbus.Variant{
		"width": dbus.MakeVariant(uint32(width)), "height": dbus.MakeVariant(uint32(height)),
		"stride": dbus.MakeVariant(uint32(stride)), "format": dbus.MakeVariant(uint32(4)),
	}
	data := make([]byte, stride*height)
	for i := range data {
		data[i] = byte(i * 17)
	}
	region := image.Rect(0, 0, 2, 2)
	// The ROI is complete; the last byte outside it is absent. This must still
	// reject the compositor frame rather than accept a plausible small crop.
	if got, err := decodeKWinPixelsRegion(data[:len(data)-1], image.Rectangle{}, metadata, region); err == nil || got != nil {
		t.Fatalf("accepted incomplete full frame: %v %v", got, err)
	}
	badStride := make(map[string]dbus.Variant)
	for k, v := range metadata {
		badStride[k] = v
	}
	badStride["stride"] = dbus.MakeVariant(uint32(width*4 - 1))
	if got, err := decodeKWinPixelsRegion(data, image.Rectangle{}, badStride, region); err == nil || got != nil {
		t.Fatalf("accepted invalid full-frame stride: %v %v", got, err)
	}
	got, err := decodeKWinPixelsRegion(data, image.Rectangle{}, metadata, region)
	if err != nil {
		t.Fatal(err)
	}
	pixels, ok := got.(*image.NRGBA)
	if !ok {
		t.Fatalf("image type = %T; want *image.NRGBA", got)
	}
	before := bytes.Clone(pixels.Pix)
	clear(data)
	if !bytes.Equal(pixels.Pix, before) {
		t.Fatal("ROI aliases the compositor's temporary buffer")
	}
}

func TestPerformanceKWinPNGROIAndMetadataFallbackParity(t *testing.T) {
	pngImage := image.NewNRGBA(image.Rect(0, 0, 8, 6))
	for i := range pngImage.Pix {
		pngImage.Pix[i] = byte(i * 13)
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, pngImage); err != nil {
		t.Fatal(err)
	}
	// A valid PNG must continue to take precedence over untrusted raw metadata.
	metadata := map[string]dbus.Variant{
		"width": dbus.MakeVariant(uint32(100000)), "height": dbus.MakeVariant(uint32(100000)),
		"stride": dbus.MakeVariant(uint32(1)), "format": dbus.MakeVariant(uint32(17)),
	}
	for _, region := range []image.Rectangle{{}, image.Rect(2, 1, 5, 4), image.Rect(-1, -2, 3, 4), image.Rect(9, 0, 10, 1)} {
		want, wantErr := performanceOriginalKWinRegion(encoded.Bytes(), image.Rectangle{}, metadata, region)
		got, err := decodeKWinPixelsRegion(encoded.Bytes(), image.Rectangle{}, metadata, region)
		if wantErr != nil {
			if err == nil || got != nil || err.Error() != wantErr.Error() {
				t.Fatalf("PNG outside region: %v %v want=%v", got, err, wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		performanceCheckKWinImages(t, got, want)
	}
	raw := make([]byte, 8*6*4)
	for i := range raw {
		raw[i] = byte(i * 23)
	}
	fallback := image.Rect(0, 0, 8, 6)
	region := image.Rect(1, 2, 6, 5)
	want, err := performanceOriginalKWinRegion(raw, fallback, nil, region)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeKWinPixelsRegion(raw, fallback, nil, region)
	if err != nil {
		t.Fatal(err)
	}
	performanceCheckKWinImages(t, got, want)
}
