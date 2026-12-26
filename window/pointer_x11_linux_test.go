package window

import (
	"errors"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

type pointerReply xproto.QueryPointerReply

func (p pointerReply) Reply() (*xproto.QueryPointerReply, error) {
	return (*xproto.QueryPointerReply)(&p), nil
}

func TestX11UnderPointer(t *testing.T) {
	for _, tc := range []struct {
		name string
		path []xproto.Window
		want bool
	}{
		{"frame and child", []xproto.Window{3, 50, 51, 0}, true},
		{"desktop", []xproto.Window{0}, false},
		{"unset client list", []xproto.Window{50, 0}, false},
		{"frame alone", []xproto.Window{3, 0}, false},
		{"overlay", []xproto.Window{9, 0}, false},
		{"pointer moved", []xproto.Window{3, 50, 0}, false},
		{"wrong screen", []xproto.Window{50, 0}, false},
		{"dock", []xproto.Window{50, 0}, false},
		{"ambiguous", []xproto.Window{50, 51, 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c := newStubX11Backend(t, true, "browser")
			next := b.root
			i := 0
			c.QueryPointerFunc = func(w xproto.Window) x11.QueryPointerCookie {
				if w != next || i >= len(tc.path) {
					t.Fatalf("unexpected query for %d", w)
				}
				next = tc.path[i]
				i++
				p := pointerReply{Root: b.root, SameScreen: tc.name != "wrong screen", Child: next, RootX: -10}
				if tc.name == "pointer moved" && i > 1 {
					p.RootX++
				}
				return p
			}
			c.GetWindowAttributesFunc = func(w xproto.Window) x11.GetWindowAttributesCookie {
				return lookupRootAttributes{reply: xproto.GetWindowAttributesReply{MapState: xproto.MapStateViewable, Class: xproto.WindowClassInputOutput}}
			}
			c.QueryTreeFunc = func(xproto.Window) x11.QueryTreeCookie { return lookupRootTree{50} }
			get := c.GetPropertyFunc
			c.GetPropertyFunc = func(del bool, w xproto.Window, atom, typ xproto.Atom, off, n uint32) x11.GetPropertyCookie {
				if atom == b.atomNetClientList && tc.name == "unset client list" {
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{})
				}
				if atom == b.atomNetClientList && tc.name == "ambiguous" {
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Type: xproto.AtomWindow, Format: 32, Value: []byte{50, 0, 0, 0, 51, 0, 0, 0}})
				}
				if atom == 42 && typ == xproto.AtomAtom {
					kind := byte(42)
					if tc.name == "dock" {
						kind++
					}
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Type: typ, Format: 32, Value: []byte{kind, 0, 0, 0}})
				}
				return get(del, w, atom, typ, off, n)
			}
			info, err := b.UnderPointer(t.Context())
			if tc.name == "unset client list" && !errors.Is(err, ErrNotSupported) {
				t.Fatalf("unset list: %v", err)
			}
			if (err == nil) != tc.want || tc.want && info.NativeID != "50" || !tc.want && info.NativeID != "" {
				t.Fatalf("hit = %+v, %v", info, err)
			}
		})
	}
}
