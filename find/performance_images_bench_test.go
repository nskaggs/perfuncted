package find

import (
	"context"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	"maps"
	"testing"
)

// These benchmarks use already-owned synthetic pixels. No desktop or OCR
// provider is opened, and fixture creation is outside the measured operation.
func BenchmarkPerformanceNRGBAHash(b *testing.B) {
	for _, tc := range []struct {
		name  string
		alpha bool
		crop  bool
	}{
		{"4K-opaque", false, false},
		{"4K-translucent", true, false},
		{"padded-crop-translucent", true, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			frame := image.NewNRGBA(image.Rect(-11, 17, 3829, 2177))
			for i := 0; i < len(frame.Pix); i += 4 {
				p := uint32(i / 4)
				frame.Pix[i], frame.Pix[i+1], frame.Pix[i+2] = byte(p*17), byte(p*31>>8), byte(p*43>>16)
				frame.Pix[i+3] = 255
				if tc.alpha {
					frame.Pix[i+3] = byte(p)
				}
			}
			var input image.Image = frame
			if tc.crop {
				input = frame.SubImage(image.Rect(101, 203, 741, 563))
			}
			reference := image.NewRGBA(input.Bounds())
			draw.Draw(reference, reference.Bounds(), input, input.Bounds().Min, draw.Src)
			want := crc32.ChecksumIEEE(reference.Pix)
			b.SetBytes(int64(input.Bounds().Dx() * input.Bounds().Dy() * 4))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if got := PixelHash(input, nil); got != want {
					b.Fatalf("hash=%08x want=%08x", got, want)
				}
			}
		})
	}
}

func BenchmarkPerformanceTemplateOne(b *testing.B) {
	for _, name := range []string{"early-perfect", "late-perfect", "no-match"} {
		b.Run(name, func(b *testing.B) {
			source := image.NewNRGBA(image.Rect(0, 0, 1920, 1080))
			reference := image.NewNRGBA(image.Rect(0, 0, 8, 8))
			for i := 0; i < len(source.Pix); i += 4 {
				p := uint32(i / 4)
				source.Pix[i], source.Pix[i+1], source.Pix[i+2], source.Pix[i+3] = byte(p*29), byte(p*71>>8), byte(p*113>>16), 255
			}
			for y := 0; y < 8; y++ {
				for x := 0; x < 8; x++ {
					reference.SetNRGBA(x, y, color.NRGBA{R: byte(240 - x*7), G: byte(11 + y*23), B: byte(199 - x*11 - y*5), A: 255})
				}
			}
			wantCount := 1
			at := image.Pt(0, 0)
			if name == "late-perfect" {
				at = source.Bounds().Max.Sub(reference.Bounds().Size())
			}
			if name == "no-match" {
				wantCount = 0
			} else {
				draw.Draw(source, image.Rectangle{Min: at, Max: at.Add(reference.Bounds().Size())}, reference, image.Point{}, draw.Src)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := MatchTemplatesInImage(context.Background(), source, source.Bounds(), reference, .999, 1)
				if err != nil || len(got) != wantCount {
					b.Fatalf("matches=%v err=%v wantCount=%d", got, err, wantCount)
				}
				if wantCount == 1 && (got[0].Rect.Min != at || got[0].Confidence != 1) {
					b.Fatalf("match=%v want origin=%v confidence=1", got[0], at)
				}
			}
		})
	}
}

func BenchmarkPerformanceOCRLineOrder(b *testing.B) {
	const lineCount, wordsPerLine = 512, 24
	lines := make(map[ocrLineKey][]OCRWord, lineCount)
	for line := 0; line < lineCount; line++ {
		words := make([]OCRWord, wordsPerLine)
		y := (line * 337 % lineCount) * 20
		for word := range words {
			x := 5 + word*9
			words[word] = OCRWord{Text: "word", PixelRect: image.Rect(x, y, x+8, y+12), Line: line, Word: word}
		}
		lines[ocrLineKey{line: line}] = words
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ordered := sortedOCRLines(maps.All(lines), len(lines))
		if len(ordered) != lineCount || ordered[0].key.line != 0 {
			b.Fatalf("unexpected line order: %v", ordered)
		}
	}
}
