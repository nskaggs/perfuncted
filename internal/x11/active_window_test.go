package x11

import (
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

func TestActiveWindow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value []byte
		want  xproto.Window
		known bool
	}{
		{"standard", []byte{1, 2, 0, 0}, 513, true},
		{"xfwm4", []byte{1, 2, 0, 0, 0, 0, 0, 0}, 513, true},
		{"none", make([]byte, 4), 0, true},
		{"two windows", []byte{1, 0, 0, 0, 2, 0, 0, 0}, 0, false},
		{"short", []byte{1, 0, 0}, 0, false},
		{"partial padding", make([]byte, 7), 0, false},
		{"extra", make([]byte, 12), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := &xproto.GetPropertyReply{Type: xproto.AtomWindow, Format: 32, Value: tc.value}
			if id, ok := ActiveWindow(rep); id != tc.want || ok != tc.known {
				t.Fatalf("got %d,%t", id, ok)
			}
		})
	}
	for _, rep := range []*xproto.GetPropertyReply{
		nil, {Type: xproto.AtomWindow, Format: 32, BytesAfter: 4, Value: make([]byte, 4)},
		{Type: xproto.AtomCardinal, Format: 32, Value: make([]byte, 4)},
		{Type: xproto.AtomWindow, Format: 8, Value: make([]byte, 4)},
	} {
		if _, ok := ActiveWindow(rep); ok {
			t.Fatalf("accepted %+v", rep)
		}
	}
}
