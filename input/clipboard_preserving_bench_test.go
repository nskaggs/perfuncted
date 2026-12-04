package input

import (
	"strings"
	"testing"
)

var clipboardDirectResult bool

func BenchmarkClipboardDirectText(b *testing.B) {
	for _, size := range []int{128, 4096, 65536} {
		text := strings.Repeat("a", size)
		b.Run(fmtSize(size), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(text)))
			for b.Loop() {
				clipboardDirectResult = gnomeDirectText(text)
			}
		})
	}
}
func fmtSize(n int) string {
	switch n {
	case 128:
		return "128B"
	case 4096:
		return "4KiB"
	default:
		return "64KiB"
	}
}
