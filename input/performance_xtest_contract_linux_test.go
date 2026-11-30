//go:build linux

package input

import (
	"context"
	"reflect"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

func TestPerformanceXTestPreflightPreservesLiteralAndChordEvents(t *testing.T) {
	type event struct{ kind, code byte }
	key := func(kind byte, code byte) event { return event{kind, code} }
	for _, tc := range []struct {
		name     string
		text     string
		literal  bool
		want     []event
		rejected bool
	}{
		{
			name: "text levels", text: "aAáÁ",
			want: []event{
				key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38),
				key(xproto.KeyPress, 50), key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38), key(xproto.KeyRelease, 50),
				key(xproto.KeyPress, 108), key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38), key(xproto.KeyRelease, 108),
				key(xproto.KeyPress, 50), key(xproto.KeyPress, 108), key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38), key(xproto.KeyRelease, 108), key(xproto.KeyRelease, 50),
			},
		},
		{
			name: "literal levels", text: "aAáÁ", literal: true,
			want: []event{
				key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38),
				key(xproto.KeyPress, 50), key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38), key(xproto.KeyRelease, 50),
				key(xproto.KeyPress, 108), key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38), key(xproto.KeyRelease, 108),
				key(xproto.KeyPress, 50), key(xproto.KeyPress, 108), key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38), key(xproto.KeyRelease, 108), key(xproto.KeyRelease, 50),
			},
		},
		{
			name: "mixed chord", text: "a{ctrl+a}A",
			want: []event{
				key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38),
				key(xproto.KeyPress, 37), key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38), key(xproto.KeyRelease, 37),
				key(xproto.KeyPress, 50), key(xproto.KeyPress, 38), key(xproto.KeyRelease, 38), key(xproto.KeyRelease, 50),
			},
		},
		{name: "invalid text tail", text: "aAΩ", rejected: true},
		{name: "invalid literal tail", text: "aAΩ", literal: true, rejected: true},
		{name: "invalid chord tail", text: "aA{f12}", rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []event
			conn := &x11.MockConnection{
				FakeInputCheckedFunc: func(kind, code byte, _ uint32, _ xproto.Window, _, _ int16, _ byte) x11.XTestFakeInputCookie {
					events = append(events, event{kind, code})
					return x11.NewMockXTestFakeInputCookie(nil)
				},
			}
			b := &XTestBackend{
				conn: conn, root: 1,
				keymap: map[xproto.Keysym]keycodeLevel{
					'a': {keycode: 38}, 'A': {keycode: 38, level: 1},
					'á': {keycode: 38, level: 2}, 'Á': {keycode: 38, level: 3},
					0xffe1: {keycode: 50}, 0xffe3: {keycode: 37},
					0xffe9: {keycode: 64}, 0xffeb: {keycode: 133},
					modeSwitchKeysym: {keycode: 108},
				},
				modCodes: map[xproto.Keycode]bool{50: true, 37: true, 64: true, 133: true, 108: true},
			}
			var err error
			if tc.literal {
				err = b.TypeLiteral(context.Background(), tc.text)
			} else {
				err = b.Type(context.Background(), tc.text)
			}
			if (err != nil) != tc.rejected {
				t.Fatalf("rejected=%v, error=%v", tc.rejected, err)
			}
			if !reflect.DeepEqual(events, tc.want) {
				t.Fatalf("events=%v, want %v", events, tc.want)
			}
		})
	}
}
