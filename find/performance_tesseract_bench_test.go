package find

import (
	"fmt"
	"image"
	"strings"
	"testing"
)

func BenchmarkPerformanceTesseractTSV(b *testing.B) {
	const header = "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n"
	for _, count := range []int{24, 512} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			var tsv strings.Builder
			tsv.WriteString(header)
			tsv.WriteString("1\t1\t0\t0\t0\t0\t0\t0\t1920\t1080\t-1\t\r\n")
			for i := range count {
				fmt.Fprintf(&tsv, "5\t1\t1\t1\t%d\t%d\t%d\t%d\t12\t14\t93.5\tWord%d\r\n", i/16+1, i%16+1, i%16*20, i/16*20, i)
			}
			data := []byte(tsv.String())
			wantLastText := fmt.Sprintf("Word%d", count-1)
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				words, err := parseTesseractTSV(b.Context(), data, 1920, 1080)
				if err != nil || len(words) != count {
					b.Fatalf("parse returned %d words, %v", len(words), err)
				}
				last := words[count-1]
				x, y := (count-1)%16*20, (count-1)/16*20
				if last.Text != wantLastText || last.PixelRect != image.Rect(x, y, x+12, y+14) ||
					last.Confidence == nil || *last.Confidence != 93.5 || last.Line != (count-1)/16+1 || last.Word != (count-1)%16+1 {
					b.Fatalf("unexpected last word: %+v", last)
				}
			}
			b.ReportMetric(float64(count), "words/op")
			b.ReportMetric(float64(len(data)), "input-bytes/op")
		})
	}
}
