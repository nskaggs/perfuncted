//go:build linux

package window

import (
	"encoding/binary"
	"image"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

func TestX11GridSize(t *testing.T) {
	const (
		minSize = 1 << 4
		maxSize = 1 << 5
		inc     = 1 << 6
		base    = 1 << 8
	)
	for _, tc := range []struct {
		name         string
		flags, words int
		change       func(*xproto.GetPropertyReply)
		want         image.Point
	}{
		{"terminal", inc | base, 18, nil, image.Pt(898, 600)},
		{"explicit base wins over min", inc | base | minSize, 18, nil, image.Pt(898, 600)},
		{"legacy min as base", inc | minSize, 15, nil, image.Pt(896, 599)},
		{"zero base", inc, 18, nil, image.Pt(900, 598)},
		{"no increments", base, 18, nil, image.Point{}},
		{"past max", inc | maxSize, 18, nil, image.Point{}},
		{"legacy missing base", inc | base, 15, nil, image.Point{}},
		{"too short", inc, 10, nil, image.Point{}},
		{"missing data", inc, 18, func(h *xproto.GetPropertyReply) { h.Value = nil }, image.Point{}},
		{"extra bytes", inc, 18, func(h *xproto.GetPropertyReply) { h.BytesAfter = 4 }, image.Point{}},
		{"wrong type", inc, 18, func(h *xproto.GetPropertyReply) { h.Type = xproto.AtomCardinal }, image.Point{}},
		{"wrong format", inc, 18, func(h *xproto.GetPropertyReply) { h.Format = 16 }, image.Point{}},
		{"zero width step", inc, 18, func(h *xproto.GetPropertyReply) { h.Value[9*4] = 0 }, image.Point{}},
		{"negative step", inc, 18, func(h *xproto.GetPropertyReply) { h.Value[10*4+3] = 255 }, image.Point{}},
		{"negative base", inc | base, 18, func(h *xproto.GetPropertyReply) { h.Value[15*4+3] = 255 }, image.Point{}},
		{"below minimum", inc | minSize | base, 18, func(h *xproto.GetPropertyReply) { binary.LittleEndian.PutUint32(h.Value[5*4:], 899) }, image.Point{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &xproto.GetPropertyReply{Type: xproto.AtomWmSizeHints, Format: 32, ValueLen: uint32(tc.words), Value: make([]byte, 18*4)}
			for index, value := range map[int]int{0: tc.flags, 5: 8, 6: 14, 7: 800, 8: 600, 9: 6, 10: 13, 15: 4, 16: 2} {
				binary.LittleEndian.PutUint32(h.Value[index*4:], uint32(value))
			}
			h.Value = h.Value[:tc.words*4]
			if tc.change != nil {
				tc.change(h)
			}
			got, ok := x11GridSize(h, 900, 600)
			if ok != (tc.want.X > 0) || (ok && got != tc.want) {
				t.Fatalf("got %v, %t, want %v", got, ok, tc.want)
			}
		})
	}
}
