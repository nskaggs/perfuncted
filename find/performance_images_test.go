package find

import (
	"bytes"
	"context"
	"errors"
	"hash"
	"hash/adler32"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	"maps"
	"math/rand"
	"reflect"
	"slices"
	"sort"
	"testing"
)

// Keep the full-image standard-library conversion as the independent oracle.
func performanceOriginalNRGBAHash(img image.Image) uint32 {
	rgba := image.NewRGBA(img.Bounds())
	draw.Draw(rgba, rgba.Bounds(), img, img.Bounds().Min, draw.Src)
	return crc32.ChecksumIEEE(rgba.Pix)
}

func TestPerformanceNRGBAHashExhaustiveAlphaAndLayouts(t *testing.T) {
	frame := image.NewNRGBA(image.Rect(-7, 11, 249, 267))
	for alpha := 0; alpha < 256; alpha++ {
		for value := 0; value < 256; value++ {
			frame.SetNRGBA(value-7, alpha+11, color.NRGBA{
				R: byte(value), G: byte(255 - value), B: byte(value * 71), A: byte(alpha),
			})
		}
	}
	wide := image.NewNRGBA(image.Rect(-50, 3, 20003, 6))
	for i := range wide.Pix {
		wide.Pix[i] = byte(i*19 + i/7)
	}
	crop, ok := frame.SubImage(image.Rect(10, 20, 240, 260)).(*image.NRGBA)
	if !ok {
		t.Fatal("NRGBA subimage changed type")
	}
	for _, tc := range []struct {
		name string
		img  *image.NRGBA
	}{
		{"all-channel-alpha-pairs", frame},
		{"nonzero-padded-subimage", crop},
		{"multiple-chunks-and-short-tail", wide},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := bytes.Clone(tc.img.Pix)
			want := performanceOriginalNRGBAHash(tc.img)
			if got := PixelHash(tc.img, nil); got != want {
				t.Fatalf("hash=%08x independent=%08x", got, want)
			}
			if !bytes.Equal(tc.img.Pix, before) {
				t.Fatal("hashing modified the source pixels")
			}
		})
	}
}

func TestPerformanceNRGBAHashOpaqueChunksAndMixedTail(t *testing.T) {
	const chunkPixels = 8192
	parent := image.NewNRGBA(image.Rect(-6, 9, chunkPixels+8, 13))
	for i := 0; i < len(parent.Pix); i += 4 {
		parent.Pix[i], parent.Pix[i+1], parent.Pix[i+2], parent.Pix[i+3] = byte(i), byte(i>>8), 91, 255
	}
	for _, width := range []int{1, 3, chunkPixels + 1} {
		bounds := image.Rect(-2, 10, -2+width, 12)
		crop := parent.SubImage(bounds)
		check := func() {
			t.Helper()
			if got, want := PixelHash(crop, nil), performanceOriginalNRGBAHash(crop); got != want {
				t.Fatalf("width %d: hash=%08x independent=%08x", width, got, want)
			}
		}
		check()
		last := parent.PixOffset(bounds.Max.X-1, bounds.Max.Y-1)
		parent.Pix[last+3] = 127
		check()
		parent.Pix[last+3] = 255
	}
}

type performanceCountingHash struct {
	hash.Hash32
	writes int
}

func (h *performanceCountingHash) Write(p []byte) (int, error) {
	h.writes++
	return h.Hash32.Write(p)
}

func TestPerformanceNRGBAHashPreservesCustomWritesAndDefaultOverride(t *testing.T) {
	img := image.NewNRGBA(image.Rect(5, 7, 25, 17))
	for i := range img.Pix {
		img.Pix[i] = byte(i*31 + i/11)
	}
	counter := &performanceCountingHash{Hash32: crc32.NewIEEE()}
	factories := 0
	got := PixelHash(img, func() hash.Hash32 {
		factories++
		return counter
	})
	if got != performanceOriginalNRGBAHash(img) || factories != 1 || counter.writes != 1 {
		t.Fatalf("custom hash=%08x factories=%d writes=%d", got, factories, counter.writes)
	}
	original := DefaultHasher
	DefaultHasher = adler32.New
	t.Cleanup(func() { DefaultHasher = original })
	rgba := image.NewRGBA(img.Bounds())
	draw.Draw(rgba, rgba.Bounds(), img, img.Bounds().Min, draw.Src)
	if got, want := PixelHash(img, nil), adler32.Checksum(rgba.Pix); got != want {
		t.Fatalf("default override=%08x independent=%08x", got, want)
	}
}

func TestPerformanceNRGBAHashRejectsMalformedStorage(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	for _, img := range []*image.NRGBA{
		nil,
		image.NewNRGBA(image.Rectangle{}),
		{Rect: image.Rect(0, 0, 2, 2), Stride: 8, Pix: make([]byte, 15)},
		{Rect: image.Rect(0, 0, 2, 2), Stride: 7, Pix: make([]byte, 16)},
		{Rect: image.Rect(0, 0, 2, 2), Stride: -1, Pix: make([]byte, 16)},
		{Rect: image.Rect(0, 0, 2, 2), Stride: maxInt, Pix: make([]byte, 16)},
		{Rect: image.Rectangle{Min: image.Pt(-maxInt, 0), Max: image.Pt(maxInt, 1)}, Stride: 8, Pix: make([]byte, 16)},
	} {
		if got := PixelHash(img, nil); got != 0 {
			t.Fatalf("malformed or empty NRGBA returned %08x", got)
		}
	}
}

// Independent exhaustive scorer: no pruning, sample offsets, collector heap,
// scanTemplate call, or production coordinate helper.
func performanceTemplateOneOracle(source, reference *image.NRGBA, area image.Rectangle, threshold float64) []TemplateMatch {
	sb, rb := source.Bounds(), reference.Bounds()
	var weights uint64
	for y := rb.Min.Y; y < rb.Max.Y; y++ {
		for x := rb.Min.X; x < rb.Max.X; x++ {
			weights += uint64(reference.NRGBAAt(x, y).A)
		}
	}
	best := TemplateMatch{}
	found := false
	scale := sb.Dx() / area.Dx()
	for y := 0; y <= sb.Dy()-rb.Dy(); y++ {
		for x := 0; x <= sb.Dx()-rb.Dx(); x++ {
			var difference uint64
			for ry := 0; ry < rb.Dy(); ry++ {
				for rx := 0; rx < rb.Dx(); rx++ {
					a := source.NRGBAAt(sb.Min.X+x+rx, sb.Min.Y+y+ry)
					b := reference.NRGBAAt(rb.Min.X+rx, rb.Min.Y+ry)
					for _, pair := range [][2]uint8{{a.R, b.R}, {a.G, b.G}, {a.B, b.B}} {
						d := int(pair[0]) - int(pair[1])
						if d < 0 {
							d = -d
						}
						difference += uint64(b.A) * uint64(d)
					}
				}
			}
			score := 1 - float64(difference)/(float64(weights)*3*255)
			if score < threshold || found && score <= best.Confidence {
				continue
			}
			found = true
			best = TemplateMatch{
				Confidence: score,
				Rect: image.Rect(
					area.Min.X+x/scale, area.Min.Y+y/scale,
					area.Min.X+(x+rb.Dx()+scale-1)/scale,
					area.Min.Y+(y+rb.Dy()+scale-1)/scale,
				),
			}
		}
	}
	if !found {
		return []TemplateMatch{}
	}
	return []TemplateMatch{best}
}

func TestPerformanceTemplateOneMatchesIndependentScorer(t *testing.T) {
	random := rand.New(rand.NewSource(3011))
	for iteration := 0; iteration < 30; iteration++ {
		source := image.NewNRGBA(image.Rect(-3, 7, 9, 17))
		reference := image.NewNRGBA(image.Rect(5, -8, 8, -6))
		for _, img := range []*image.NRGBA{source, reference} {
			for i := 0; i < len(img.Pix); i += 4 {
				img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] =
					byte(random.Intn(256)), byte(random.Intn(256)), byte(random.Intn(256)), byte(random.Intn(256))
			}
		}
		reference.Pix[3] = 255
		if iteration%3 != 0 {
			at := source.Bounds().Min
			if iteration%3 == 2 {
				at = source.Bounds().Max.Sub(reference.Bounds().Size())
			}
			draw.Draw(source, image.Rectangle{Min: at, Max: at.Add(reference.Bounds().Size())}, reference, reference.Bounds().Min, draw.Src)
		}
		for _, scale := range []int{1, 2} {
			area := image.Rect(-41, 17, -41+source.Bounds().Dx()/scale, 17+source.Bounds().Dy()/scale)
			for _, threshold := range []float64{0, .7, .99, 1} {
				want := performanceTemplateOneOracle(source, reference, area, threshold)
				got, err := MatchTemplatesInImage(context.Background(), source, area, reference, threshold, 1)
				if err != nil || got == nil || !slices.Equal(got, want) {
					t.Fatalf("iteration=%d scale=%d threshold=%v got=%v err=%v want=%v", iteration, scale, threshold, got, err, want)
				}
			}
		}
	}
}

func TestPerformanceTemplateOneDropsCanceledResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	reference := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	reference.SetNRGBA(0, 0, color.NRGBA{A: 255})
	got, err := MatchTemplatesInImage(ctx, source, source.Bounds(), reference, 0, 1)
	if !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("canceled result=%v err=%v", got, err)
	}
}

// Frozen pre-change comparator, including coordinate and line-identity ties.
func performanceOriginalOCRLineOrder(lines map[ocrLineKey][]OCRWord) []ocrLineKey {
	topLeft := func(words []OCRWord) (int, int) {
		if len(words) == 0 {
			return 0, 0
		}
		x, y := words[0].PixelRect.Min.X, words[0].PixelRect.Min.Y
		for _, word := range words[1:] {
			if word.PixelRect.Min.Y < y || word.PixelRect.Min.Y == y && word.PixelRect.Min.X < x {
				x, y = word.PixelRect.Min.X, word.PixelRect.Min.Y
			}
		}
		return x, y
	}
	keys := make([]ocrLineKey, 0, len(lines))
	for key := range lines {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		xi, yi := topLeft(lines[keys[i]])
		xj, yj := topLeft(lines[keys[j]])
		if yi != yj {
			return yi < yj
		}
		if xi != xj {
			return xi < xj
		}
		if keys[i].page != keys[j].page {
			return keys[i].page < keys[j].page
		}
		if keys[i].block != keys[j].block {
			return keys[i].block < keys[j].block
		}
		if keys[i].paragraph != keys[j].paragraph {
			return keys[i].paragraph < keys[j].paragraph
		}
		return keys[i].line < keys[j].line
	})
	return keys
}

func TestPerformanceOCRLineOrderMatchesFrozenComparator(t *testing.T) {
	random := rand.New(rand.NewSource(3012))
	lines := make(map[ocrLineKey][]OCRWord)
	before := make(map[ocrLineKey][]OCRWord)
	for i := 0; i < 128; i++ {
		key := ocrLineKey{page: i % 3, block: i % 5, paragraph: i % 7, line: i}
		words := make([]OCRWord, i%25)
		for j := range words {
			x, y := random.Intn(12)-6, random.Intn(10)-5
			words[j] = OCRWord{Text: "word", PixelRect: image.Rect(x, y, x+3, y+4), Word: j}
		}
		lines[key] = words
		before[key] = slices.Clone(words)
	}
	want := performanceOriginalOCRLineOrder(lines)
	for attempt := 0; attempt < 5; attempt++ {
		if got := sortedOCRLines(maps.All(lines), len(lines)); !slices.EqualFunc(got, want, func(line orderedOCRLine, key ocrLineKey) bool { return line.key == key }) {
			t.Fatalf("order changed: got=%v want=%v", got, want)
		}
	}
	if !reflect.DeepEqual(lines, before) {
		t.Fatal("ordering changed provider word slices")
	}
}
