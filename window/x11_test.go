package window

import (
	"context"
	"encoding/binary"
	"errors"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
	"strings"
	"testing"
)

func TestX11MoveRejectsUnrepresentableSignedWireCoordinatesBeforeMutation(t *testing.T) {
	for _, tc := range []struct {
		name string
		x, y int
	}{
		{"x greater than int16", 32768, 42}, {"y greater than int16", 42, 32768},
		{"x less than int16", -32769, 42}, {"y less than int16", 42, -32769},
		{"x wraps uint32", 1 << 33, 42}, {"negative x wraps uint32", -(1 << 33), 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, conn := newStubX11Backend(t, true, "A")
			mutated := 0
			conn.ConfigureWindowCheckedFunc = func(xproto.Window, uint16, []uint32) x11.ConfigureWindowCookie {
				mutated++
				return &x11.MockCheckCookie{}
			}
			err := b.MoveByID(context.Background(), "50", tc.x, tc.y)
			if err == nil || mutated != 0 {
				t.Fatalf("invalid X11 coordinate %d,%d dispatched %d times: %v", tc.x, tc.y, mutated, err)
			}
		})
	}
}

func TestX11MoveAllowsSignedWireBoundaryCoordinates(t *testing.T) {
	b, conn := newStubX11Backend(t, true, "A")
	var moves [][2]int
	conn.ConfigureWindowCheckedFunc = func(_ xproto.Window, _ uint16, values []uint32) x11.ConfigureWindowCookie {
		moves = append(moves, [2]int{int(int32(values[0])), int(int32(values[1]))})
		return &x11.MockCheckCookie{}
	}
	for _, tc := range [][2]int{{-32768, 32767}, {32767, -32768}, {0, 0}} {
		if err := b.MoveByID(context.Background(), "50", tc[0], tc[1]); err != nil {
			t.Fatalf("valid signed x11 coordinate %v rejected: %v", tc, err)
		}
	}
	if len(moves) != 3 || moves[0] != ([2]int{-32768, 32767}) || moves[1] != ([2]int{32767, -32768}) || moves[2] != ([2]int{0, 0}) {
		t.Fatalf("valid signed positions were not preserved: %v", moves)
	}
}

// An unavailable X11 backend must not panic or try to access connection
// state when an application attempts operations during startup/shutdown.
func TestX11NilBackendRejectsAdmittedOperationsWithoutPanic(t *testing.T) {
	var backend *X11Backend
	if err := backend.Close(); err != nil {
		t.Fatalf("nil backend Close: %v", err)
	}
	if err := backend.Close(); err != nil {
		t.Fatalf("repeated nil backend Close: %v", err)
	}
	if title, err := backend.ActiveTitle(context.Background()); title != "" || err == nil || !strings.Contains(err.Error(), "backend is nil") {
		t.Fatalf("nil backend leaked title or did not fail: title=%q err=%v", title, err)
	}
	if err := backend.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "backend is nil") {
		t.Fatalf("nil backend Sync succeeded: %v", err)
	}
}

// A canceled request must not attempt X11 transport operations, including
// when the connection was never opened. Cancellation wins over geometry and
// window ID parsing and is enforced by each public operation entry point.
func TestX11WindowOperationsRejectPreCanceledRequestsBeforeTransport(t *testing.T) {
	var backend X11Backend
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	operations := []struct {
		name string
		run  func() error
	}{
		{"list", func() error { _, err := backend.List(ctx); return err }},
		{"active title", func() error { _, err := backend.ActiveTitle(ctx); return err }},
		{"sync", func() error { return backend.Sync(ctx) }},
		{"activate", func() error { return backend.ActivateByID(ctx, "17") }},
		{"move", func() error { return backend.MoveByID(ctx, "17", 20, 30) }},
		{"resize", func() error { return backend.ResizeByID(ctx, "17", 600, 400) }},
		{"close", func() error { return backend.CloseWindowByID(ctx, "17") }},
		{"minimize", func() error { return backend.MinimizeByID(ctx, "17") }},
		{"maximize", func() error { return backend.MaximizeByID(ctx, "17") }},
		{"fullscreen", func() error { return backend.FullscreenByID(ctx, "17") }},
		{"unfullscreen", func() error { return backend.UnfullscreenByID(ctx, "17") }},
		{"restore", func() error { return backend.RestoreByID(ctx, "17") }},
		{"info", func() error { _, err := backend.InfoByID(ctx, "17"); return err }},
	}
	for _, tc := range operations {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(); !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-canceled operation proceeded: %v", err)
			}
		})
	}
}

func TestX11ResizeRejectsInvalidDimensionsBeforeSendingProtocol(t *testing.T) {
	for _, tc := range []struct {
		name string
		w, h int
	}{
		{"zero width", 0, 20}, {"negative width", -1, 20}, {"zero height", 30, 0}, {"negative height", 30, -1}, {"width exceeds wire size", 65536, 40}, {"height exceeds wire size", 50, 65536},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, conn := newStubX11Backend(t, true, "A")
			invoked := 0
			conn.ConfigureWindowCheckedFunc = func(xproto.Window, uint16, []uint32) x11.ConfigureWindowCookie {
				invoked++
				return &x11.MockCheckCookie{}
			}
			err := b.ResizeByID(context.Background(), "50", tc.w, tc.h)
			if err == nil || invoked != 0 {
				t.Fatalf("X11 accepted invalid %dx%d resize: %v, %d mutations", tc.w, tc.h, err, invoked)
			}
		})
	}
}

func TestX11GeometryIncludesFrameOnlyForDecoratedWindows(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		flags, decorations         uint32
		frameErr                   error
		wantX, wantY, wantW, wantH int
	}{
		{"decorated window", 2, 1, nil, 86, 170, 323, 249},
		{"CSD no decoration", 2, 0, nil, 100, 200, 300, 200},
		{"no motif hint defaults decorated", 0, 0, nil, 86, 170, 323, 249},
		{"missing extent leaves client geometry", 2, 1, errors.New("no extents"), 100, 200, 300, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, conn := newStubX11Backend(t, false, "")
			conn.GetGeometryFunc = func(xproto.Drawable) x11.GetGeometryCookie {
				return x11.NewMockGetGeometryCookie(&xproto.GetGeometryReply{X: 5, Y: 7, Width: 300, Height: 200})
			}
			conn.TranslateCoordinatesFunc = func(xproto.Window, xproto.Window, int16, int16) x11.TranslateCoordinatesCookie {
				return x11.NewMockTranslateCoordinatesCookie(&xproto.TranslateCoordinatesReply{DstX: 100, DstY: 200})
			}
			conn.GetPropertyFunc = func(_ bool, _ xproto.Window, p, _ xproto.Atom, _, _ uint32) x11.GetPropertyCookie {
				if p == b.atomMotifWMHints {
					data := make([]byte, 20)
					binary.LittleEndian.PutUint32(data, tc.flags)
					binary.LittleEndian.PutUint32(data[8:], tc.decorations)
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Format: 32, Value: data})
				}
				if p == b.atomNetFrameExtent {
					if tc.frameErr != nil {
						return x11.NewMockGetPropertyCookieError(tc.frameErr)
					}
					data := make([]byte, 16)
					for i, v := range []uint32{14, 9, 30, 19} {
						binary.LittleEndian.PutUint32(data[i*4:], v)
					}
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Format: 32, Value: data})
				}
				return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{})
			}
			x, y, w, h := b.windowGeometry(50)
			if x != tc.wantX || y != tc.wantY || w != tc.wantW || h != tc.wantH {
				t.Fatalf("frame geometry (%d,%d,%d,%d) want (%d,%d,%d,%d)", x, y, w, h, tc.wantX, tc.wantY, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestX11InfoDoesNotMatchFrameWithoutRootTranslation(t *testing.T) {
	b, conn := newStubX11Backend(t, true, "Reparented window")
	conn.GetGeometryFunc = func(xproto.Drawable) x11.GetGeometryCookie {
		return x11.NewMockGetGeometryCookie(&xproto.GetGeometryReply{Width: 300, Height: 200})
	}
	conn.TranslateCoordinatesFunc = func(xproto.Window, xproto.Window, int16, int16) x11.TranslateCoordinatesCookie {
		return x11.NewMockTranslateCoordinatesCookie(nil)
	}
	for range 2 {
		info, err := b.InfoByID(t.Context(), "50")
		if err != nil || info.X != 0 || info.Y != 0 || info.W != 300 || info.H != 200 {
			t.Fatalf("expected parent-relative inventory geometry, got %+v, %v", info, err)
		}
		_, _, exactX, exactY := info.ExactFramePosition()
		if exactX || exactY || info.MatchesFrameSize(300, 200) {
			t.Fatalf("accepted unestablished root frame: %+v", info)
		}
		if info.FrameGeometry.Available() || info.ClientGeometry.Available() {
			t.Fatalf("reported desktop bounds without root translation: %+v", info)
		}
	}
}

func TestX11InfoRequiresValidDecoratedFrameExtentsForExactGeometry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply *xproto.GetPropertyReply
		exact bool
	}{
		{"missing", &xproto.GetPropertyReply{}, false},
		{"malformed", &xproto.GetPropertyReply{Type: xproto.AtomCardinal, Format: 32, Value: make([]byte, 12)}, false},
		{"valid zero extents", &xproto.GetPropertyReply{Type: xproto.AtomCardinal, Format: 32, Value: make([]byte, 16)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, conn := newStubX11Backend(t, true, "Decorated window")
			read := conn.GetPropertyFunc
			conn.GetPropertyFunc = func(del bool, win xproto.Window, prop, kind xproto.Atom, offset, length uint32) x11.GetPropertyCookie {
				if prop == b.atomNetFrameExtent {
					return x11.NewMockGetPropertyCookie(tc.reply)
				}
				return read(del, win, prop, kind, offset, length)
			}
			info, err := b.InfoByID(t.Context(), "50")
			x, y, exactX, exactY := info.ExactFramePosition()
			if err != nil || x != 10 || y != 20 || info.W != 800 || info.H != 600 {
				t.Fatalf("unexpected inventory geometry: %+v, %v", info, err)
			}
			if exactX != tc.exact || exactY != tc.exact || info.MatchesFrameSize(800, 600) != tc.exact {
				t.Fatalf("unexpected frame evidence: %+v", info)
			}
			if info.FrameGeometry.Available() != tc.exact ||
				info.ClientGeometry != (Geometry{X: 10, Y: 20, W: 800, H: 600}) {
				t.Fatalf("unexpected frame or client bounds: %+v", info)
			}
		})
	}
}

func TestX11TitleFallsBackToLegacyWMNameWithoutLeakingInvalidUTF8Property(t *testing.T) {
	b, conn := newStubX11Backend(t, false, "")
	names := []string{}
	conn.GetPropertyFunc = func(_ bool, _ xproto.Window, p, _ xproto.Atom, _, _ uint32) x11.GetPropertyCookie {
		switch p {
		case b.atomNetWMName:
			names = append(names, "UTF8")
			return x11.NewMockGetPropertyCookieError(errors.New("UTF8 unsupported"))
		case xproto.AtomWmName:
			names = append(names, "WM_NAME")
			return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Format: 8, Value: []byte("Fallback")})
		default:
			return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{})
		}
	}
	if name := b.windowTitle(50); name != "Fallback" {
		t.Fatalf("fallback title %q", name)
	}
	if len(names) != 2 || names[0] != "UTF8" || names[1] != "WM_NAME" {
		t.Fatalf("unexpected title resolution order: %v", names)
	}
}

func TestX11ResizeUsesReportedFrameDimensions(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		decorated             bool
		width, height         int
		extents               [4]uint32
		wantWidth, wantHeight uint32
		wantErr               bool
	}{
		{"decorated", true, 1600, 900, [4]uint32{1, 1, 26, 1}, 1598, 873, false},
		{"client-side-decoration", false, 1600, 900, [4]uint32{1, 1, 26, 1}, 1600, 900, false},
		{"too-small", true, 2, 25, [4]uint32{1, 1, 26, 1}, 0, 0, true},
		{"invalid-extents", true, 1600, 900, [4]uint32{0xffffffff, 1, 26, 1}, 1600, 900, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, conn := newStubX11Backend(t, true, "A")
			conn.GetPropertyFunc = func(_ bool, _ xproto.Window, p, _ xproto.Atom, _, _ uint32) x11.GetPropertyCookie {
				switch p {
				case b.atomMotifWMHints:
					data := make([]byte, 20)
					binary.LittleEndian.PutUint32(data, 2)
					if tc.decorated {
						binary.LittleEndian.PutUint32(data[8:], 1)
					}
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Format: 32, Value: data})
				case b.atomNetFrameExtent:
					data := make([]byte, 16)
					for i, v := range tc.extents {
						binary.LittleEndian.PutUint32(data[i*4:], v)
					}
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Format: 32, Value: data})
				}
				return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{})
			}
			calls := 0
			conn.ConfigureWindowCheckedFunc = func(_ xproto.Window, mask uint16, values []uint32) x11.ConfigureWindowCookie {
				calls++
				if mask != xproto.ConfigWindowWidth|xproto.ConfigWindowHeight || len(values) != 2 || values[0] != tc.wantWidth || values[1] != tc.wantHeight {
					t.Fatalf("wrong client size: %v", values)
				}
				return &x11.MockCheckCookie{}
			}
			err := b.ResizeByID(context.Background(), "50", tc.width, tc.height)
			if tc.wantErr {
				if err == nil || calls != 0 {
					t.Fatalf("impossible resize dispatched: %v %d", err, calls)
				}
				return
			}
			if err != nil || calls != 1 {
				t.Fatalf("resize failed: %v %d", err, calls)
			}
		})
	}
}

func TestX11MoveUsesReportedFramePosition(t *testing.T) {
	for _, tc := range []struct {
		name               string
		decorated          bool
		x, y, wantX, wantY int
		wantErr            bool
	}{
		{"decorated", true, 100, 50, 101, 76, false},
		{"undecorated", false, 100, 50, 100, 50, false},
		{"negative", true, -100, -50, -99, -24, false},
		{"overflow", true, 32767, 0, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, conn := newStubX11Backend(t, true, "A")
			conn.GetPropertyFunc = func(_ bool, _ xproto.Window, p, _ xproto.Atom, _, _ uint32) x11.GetPropertyCookie {
				switch p {
				case b.atomMotifWMHints:
					data := make([]byte, 20)
					binary.LittleEndian.PutUint32(data, 2)
					if tc.decorated {
						binary.LittleEndian.PutUint32(data[8:], 1)
					}
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Format: 32, Value: data})
				case b.atomNetFrameExtent:
					data := make([]byte, 16)
					for i, v := range []uint32{1, 1, 26, 1} {
						binary.LittleEndian.PutUint32(data[i*4:], v)
					}
					return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{Format: 32, Value: data})
				}
				return x11.NewMockGetPropertyCookie(&xproto.GetPropertyReply{})
			}
			calls := 0
			conn.ConfigureWindowCheckedFunc = func(_ xproto.Window, mask uint16, values []uint32) x11.ConfigureWindowCookie {
				calls++
				if mask != xproto.ConfigWindowX|xproto.ConfigWindowY || len(values) != 2 || int(int32(values[0])) != tc.wantX || int(int32(values[1])) != tc.wantY {
					t.Fatalf("wrong client position: %v", values)
				}
				return &x11.MockCheckCookie{}
			}
			err := b.MoveByID(context.Background(), "50", tc.x, tc.y)
			if tc.wantErr {
				if err == nil || calls != 0 {
					t.Fatalf("invalid move dispatched: %v %d", err, calls)
				}
				return
			}
			if err != nil || calls != 1 {
				t.Fatalf("move failed: %v %d", err, calls)
			}
		})
	}
}

func (b *X11Backend) windowState(win xproto.Window) (minimized, maximized, fullscreen bool) {
	return b.readWindowState(b.conn.GetProperty(false, win, b.atomNetWMState, xproto.AtomAtom, 0, 64))
}

// windowPID returns the PID stored in _NET_WM_PID, or 0 if unavailable.
func (b *X11Backend) windowPID(win xproto.Window) int32 {
	return readWindowPID(b.conn.GetProperty(false, win, b.atomNetWMPID, xproto.AtomCardinal, 0, 1))
}

// windowGeometry returns the geometry of a window, including its decoration
func (b *X11Backend) windowGeometry(win xproto.Window) (int, int, int, int) {
	x, y, w, h, _ := b.windowGeometryWithSource(win)
	return x, y, w, h
}
