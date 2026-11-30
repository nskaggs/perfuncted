//go:build linux

package input

import (
	"context"
	"strings"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// BenchmarkPerformanceXTestType isolates command preparation and emission
// from protocol pacing. The accepted XTEST event count is a fixed work oracle.
func BenchmarkPerformanceXTestType(b *testing.B) {
	for _, tc := range []struct {
		name   string
		text   string
		events int64
	}{
		{"plain1024", strings.Repeat("a", 1024), 2048},
		{"shifted1024", strings.Repeat("A", 1024), 4096},
		{"mixed64", strings.Repeat("aA{ctrl+a}", 64), 640},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var events int64
			cookie := x11.NewMockXTestFakeInputCookie(nil)
			conn := &x11.MockConnection{
				FakeInputCheckedFunc: func(_, _ byte, _ uint32, _ xproto.Window, _, _ int16, _ byte) x11.XTestFakeInputCookie {
					events++
					return cookie
				},
			}
			backend := &XTestBackend{
				conn: conn, root: 1,
				keymap: map[xproto.Keysym]keycodeLevel{
					'a': {keycode: 38}, 'A': {keycode: 38, level: 1},
					0xffe1: {keycode: 50}, 0xffe3: {keycode: 37},
					0xffe9: {keycode: 64}, 0xffeb: {keycode: 133},
					modeSwitchKeysym: {keycode: 108},
				},
				modCodes: map[xproto.Keycode]bool{50: true, 37: true, 64: true, 133: true, 108: true},
			}
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := backend.Type(ctx, tc.text); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if want := int64(b.N) * tc.events; events != want {
				b.Fatalf("emitted %d events, want %d", events, want)
			}
			b.ReportMetric(float64(events)/float64(b.N), "events/op")
		})
	}
}
