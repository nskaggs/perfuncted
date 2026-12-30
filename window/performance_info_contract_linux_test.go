//go:build linux

package window

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

func TestPerformanceX11InfoByIDReadsOnlyTargetMetadata(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target xproto.Window
		found  bool
	}{
		{"first", 50, true},
		{"middle", 51, true},
		{"last", 52, true},
		{"absent", 99, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, conn := newStubX11Backend(t, true, "target")
			property := conn.GetPropertyFunc
			geometry := conn.GetGeometryFunc
			translate := conn.TranslateCoordinatesFunc
			reads := make(map[xproto.Window]int)
			listCalls := 0
			ids := make([]byte, 12)
			for i := 0; i < 3; i++ {
				binary.LittleEndian.PutUint32(ids[4*i:], uint32(50+i))
			}
			conn.GetPropertyFunc = func(del bool, win xproto.Window, prop, typ xproto.Atom, offset, count uint32) x11.GetPropertyCookie {
				if prop == b.atomNetClientList {
					listCalls++
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Type: xproto.AtomWindow, Format: 32, Value: ids})
				}
				if win != b.root {
					reads[win]++
				}
				return property(del, win, prop, typ, offset, count)
			}
			conn.GetGeometryFunc = func(drawable xproto.Drawable) x11.GetGeometryCookie {
				reads[xproto.Window(drawable)]++
				return geometry(drawable)
			}
			conn.TranslateCoordinatesFunc = func(src, dst xproto.Window, x, y int16) x11.TranslateCoordinatesCookie {
				reads[src]++
				return translate(src, dst, x, y)
			}
			id := strconv.FormatUint(uint64(tc.target), 10)
			got, err := b.InfoByID(context.Background(), id)
			if tc.found {
				bounds := Geometry{X: 10, Y: 20, W: 800, H: 600}
				want := Info{ID: uint64(tc.target), NativeID: id, Title: "target", PID: 1, X: 10, Y: 20, W: 800, H: 600,
					Visibility: "visible", CoordinateUnits: "pixels", FrameGeometry: bounds, ClientGeometry: bounds}
				if err != nil || got != want {
					t.Fatalf("InfoByID(%s) = %+v, %v; want %+v", id, got, err, want)
				}
				if reads[tc.target] == 0 {
					t.Fatal("target metadata was not read")
				}
			} else if !errors.Is(err, ErrWindowNotFound) || got != (Info{}) {
				t.Fatalf("absent target = %+v, %v", got, err)
			}
			for win, count := range reads {
				if !tc.found || win != tc.target {
					t.Errorf("unrequested window %d had %d metadata requests", win, count)
				}
			}
			if listCalls != 1 {
				t.Fatalf("client-list requests = %d, want 1", listCalls)
			}
		})
	}
}

func TestPerformanceX11InfoByIDValidatesLaterPagesBeforeMetadata(t *testing.T) {
	transportErr := errors.New("later client-list failure")
	for _, tc := range []struct {
		name    string
		reply   *xproto.GetPropertyReply
		err     error
		cancel  bool
		message string
	}{
		{name: "transport", err: transportErr},
		{name: "nil reply", message: "nil _NET_CLIENT_LIST"},
		{name: "wrong format", reply: &xproto.GetPropertyReply{Format: 8, Value: []byte{51, 0, 0, 0}}, message: "unexpected _NET_CLIENT_LIST format"},
		{name: "changed remainder", reply: &xproto.GetPropertyReply{Type: xproto.AtomWindow, Format: 32, Value: []byte{51, 0, 0, 0}, BytesAfter: 4}, message: "inconsistent _NET_CLIENT_LIST remaining"},
		{name: "canceled failure", err: transportErr, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, conn := newStubX11Backend(t, true, "target")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			pages, metadata := 0, 0
			conn.GetPropertyFunc = func(_ bool, _ xproto.Window, prop, _ xproto.Atom, offset, _ uint32) x11.GetPropertyCookie {
				if prop != b.atomNetClientList {
					metadata++
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Type: xproto.AtomWindow, Format: 32})
				}
				pages++
				if offset == 0 {
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Type: xproto.AtomWindow, Format: 32, Value: []byte{50, 0, 0, 0}, BytesAfter: 4})
				}
				if tc.cancel {
					cancel()
				}
				if tc.err != nil {
					return x11.NewMockGetPropertyCookieError(tc.err)
				}
				return x11.NewMockGetPropertyCookie(tc.reply)
			}
			conn.GetGeometryFunc = func(xproto.Drawable) x11.GetGeometryCookie {
				metadata++
				return x11.NewMockGetGeometryCookie(&xproto.GetGeometryReply{})
			}
			got, err := b.InfoByID(ctx, "50")
			if got != (Info{}) || err == nil {
				t.Fatalf("partial client list published %+v, %v", got, err)
			}
			if tc.cancel {
				if !errors.Is(err, context.Canceled) || errors.Is(err, transportErr) {
					t.Fatalf("cancellation did not take precedence: %v", err)
				}
			} else if tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("lost transport failure: %v", err)
			} else if tc.message != "" && !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("wrong failure %v; want %q", err, tc.message)
			}
			if pages != 2 || metadata != 0 {
				t.Fatalf("pages=%d metadata=%d, want 2 and 0", pages, metadata)
			}
		})
	}
}

func TestPerformanceX11InfoByIDPreservesUnsetClientList(t *testing.T) {
	b, conn := newStubX11Backend(t, false, "")
	calls := 0
	conn.GetPropertyFunc = func(_ bool, _ xproto.Window, prop, _ xproto.Atom, _, _ uint32) x11.GetPropertyCookie {
		calls++
		if prop != b.atomNetClientList {
			t.Fatalf("unset property triggered an unrelated query: atom=%d", prop)
		}
		return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{})
	}
	got, err := b.InfoByID(context.Background(), "50")
	if got != (Info{}) || !errors.Is(err, ErrWindowNotFound) || calls != 1 {
		t.Fatalf("unset property = %+v, %v with %d calls", got, err, calls)
	}
}

func TestPerformanceX11InfoByIDRevokesTargetMetadata(t *testing.T) {
	b, conn := newStubX11Backend(t, true, "private")
	property := conn.GetPropertyFunc
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn.GetPropertyFunc = func(del bool, win xproto.Window, prop, typ xproto.Atom, offset, count uint32) x11.GetPropertyCookie {
		if prop == b.atomNetWMName {
			cancel()
		}
		return property(del, win, prop, typ, offset, count)
	}
	got, err := b.InfoByID(ctx, "50")
	if got != (Info{}) || !errors.Is(err, context.Canceled) {
		t.Fatalf("revoked metadata = %+v, %v", got, err)
	}
}

type lookupRootTree []xproto.Window

func (c lookupRootTree) Reply() (*xproto.QueryTreeReply, error) {
	return &xproto.QueryTreeReply{Children: c}, nil
}

type lookupRootAttributes struct {
	reply xproto.GetWindowAttributesReply
	err   error
}

func (c lookupRootAttributes) Reply() (*xproto.GetWindowAttributesReply, error) {
	return &c.reply, c.err
}

func TestPerformanceX11InfoByIDValidatesRootFallbackBeforeMetadata(t *testing.T) {
	lateFailure := errors.New("late root child failure")
	for _, fail := range []bool{false, true} {
		b, conn := newStubX11Backend(t, true, "target")
		property := conn.GetPropertyFunc
		var checked []xproto.Window
		reads := 0
		conn.QueryTreeFunc = func(xproto.Window) x11.QueryTreeCookie { return lookupRootTree{50, 51, 52} }
		conn.GetWindowAttributesFunc = func(id xproto.Window) x11.GetWindowAttributesCookie {
			checked = append(checked, id)
			if id == 52 && fail {
				return lookupRootAttributes{err: lateFailure}
			}
			return lookupRootAttributes{reply: xproto.GetWindowAttributesReply{
				Class: xproto.WindowClassInputOutput, MapState: xproto.MapStateViewable, OverrideRedirect: id == 51,
			}}
		}
		conn.GetPropertyFunc = func(del bool, win xproto.Window, prop, typ xproto.Atom, offset, limit uint32) x11.GetPropertyCookie {
			if prop == b.atomNetClientList {
				return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{})
			}
			if len(checked) < 3 || !slices.Equal(checked[:3], []xproto.Window{50, 51, 52}) {
				t.Fatalf("metadata accessed before all fallback children were checked: %v", checked)
			}
			reads++
			return property(del, win, prop, typ, offset, limit)
		}
		got, err := b.InfoByID(context.Background(), "50")
		wantChecks := []xproto.Window{50, 51, 52}
		if !fail {
			wantChecks = append(wantChecks, 50) // Fresh visibility for the confirmed client only.
		}
		if !slices.Equal(checked, wantChecks) {
			t.Fatalf("fallback child order or completeness changed: %v", checked)
		}
		if fail {
			if !errors.Is(err, lateFailure) || got != (Info{}) || reads != 0 {
				t.Fatalf("late fallback failure = %+v, %v with %d metadata reads", got, err, reads)
			}
		} else if err != nil || got.ID != 50 || got.Title != "target" || reads == 0 {
			t.Fatalf("root lookup = %+v, %v with %d metadata reads", got, err, reads)
		}
	}
}
