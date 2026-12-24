//go:build linux

package window

import (
	"context"
	"encoding/binary"
	"errors"
	"strconv"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// BenchmarkPerformanceX11InfoByID measures a fixed 128-window client list.
// The mock transport reports protocol work separately from CPU and allocations.
func BenchmarkPerformanceX11InfoByID(b *testing.B) {
	benchmarkX11InfoByID(b, 128)
}

// Cover small and moderate window sets and a list that spans three replies.
func BenchmarkPerformanceX11InfoByIDCardinality(b *testing.B) {
	for _, count := range []int{8, 32, 128, 2050} {
		b.Run(strconv.Itoa(count), func(b *testing.B) { benchmarkX11InfoByID(b, count) })
	}
}

func benchmarkX11InfoByID(b *testing.B, count int) {
	for _, tc := range []struct {
		name   string
		target int
		found  bool
	}{
		{"first", 100, true},
		{"middle", 100 + count/2, true},
		{"last", 99 + count, true},
		{"absent", 100 + count, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			conn := &x11.MockConnection{}
			backend := &X11Backend{
				conn: conn, root: 1,
				atomNetClientList: 1000, atomNetActiveWindow: 1001,
				atomNetFrameExtent: 1002, atomNetWMName: 1003,
				atomNetWMState: 1004, atomNetWMPID: 1005,
				atomMotifWMHints: 1006, atomUTF8String: 1007,
			}
			ids := make([]byte, 4*count)
			for i := 0; i < count; i++ {
				binary.LittleEndian.PutUint32(ids[4*i:], uint32(100+i))
			}
			active := make([]byte, 4)
			binary.LittleEndian.PutUint32(active, uint32(100+count/2))
			title := []byte("synthetic window")
			var metadataRequests, listRequests, activeRequests int64
			conn.GetPropertyFunc = func(_ bool, win xproto.Window, property, _ xproto.Atom, offset, limit uint32) x11.GetPropertyCookie {
				if win != backend.root {
					metadataRequests++
				}
				switch property {
				case backend.atomNetClientList:
					listRequests++
					start, end := int(offset)*4, min(len(ids), int(offset+limit)*4)
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Type: xproto.AtomWindow, Format: 32, Value: ids[start:end], BytesAfter: uint32(len(ids) - end)})
				case backend.atomNetActiveWindow:
					activeRequests++
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Type: xproto.AtomWindow, Format: 32, Value: active})
				case backend.atomNetWMName:
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Format: 8, Value: title})
				default:
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Format: 32})
				}
			}
			conn.GetGeometryFunc = func(xproto.Drawable) x11.GetGeometryCookie {
				metadataRequests++
				return x11.NewMockGetGeometryCookie(&xproto.GetGeometryReply{Width: 800, Height: 600})
			}
			conn.TranslateCoordinatesFunc = func(_, _ xproto.Window, _, _ int16) x11.TranslateCoordinatesCookie {
				metadataRequests++
				return x11.NewMockTranslateCoordinatesCookie(&xproto.TranslateCoordinatesReply{SameScreen: true, DstX: 10, DstY: 20})
			}
			id := strconv.Itoa(tc.target)
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, err := backend.InfoByID(ctx, id)
				if tc.found {
					if err != nil || got.ID != uint64(tc.target) || got.Title != string(title) || got.Active != (tc.target == 100+count/2) {
						b.Fatalf("InfoByID(%s) = %+v, %v", id, got, err)
					}
				} else if !errors.Is(err, ErrWindowNotFound) {
					b.Fatalf("absent InfoByID(%s) = %+v, %v", id, got, err)
				}
			}
			b.StopTimer()
			wantMetadata := 0
			if tc.found {
				wantMetadata = 8
			}
			if listRequests != int64(b.N)*int64((count+1023)/1024) || metadataRequests != int64(b.N)*int64(wantMetadata) || activeRequests != int64(b.N) {
				b.Fatalf("request counts for %d lookups: list=%d active=%d metadata=%d", b.N, listRequests, activeRequests, metadataRequests)
			}
			b.ReportMetric(float64(activeRequests)/float64(b.N), "active-window-requests/op")
			b.ReportMetric(float64(metadataRequests)/float64(b.N), "metadata-requests/op")
			b.ReportMetric(float64(listRequests)/float64(b.N), "client-list-requests/op")
		})
	}
}
