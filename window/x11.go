//go:build linux

package window

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"iter"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

var _ Manager = (*X11Backend)(nil)

// X11Backend manages windows via EWMH atoms on an X11 or XWayland display.
type X11Backend struct {
	conn                        x11.Connection
	root                        xproto.Window
	atomNetClientList           xproto.Atom
	atomNetActiveWindow         xproto.Atom
	atomNetFrameExtent          xproto.Atom
	atomNetWMName               xproto.Atom
	atomNetWMState              xproto.Atom
	atomNetWMStateHidden        xproto.Atom
	atomNetWMStateMaximizedVert xproto.Atom
	atomNetWMStateMaximizedHorz xproto.Atom
	atomNetWMStateFullscreen    xproto.Atom
	atomNetWMPID                xproto.Atom
	atomMotifWMHints            xproto.Atom
	atomUTF8String              xproto.Atom

	// lifecycleMu protects closed, active, and activeDone. It is never held
	// while an X11 operation or connection close runs.
	lifecycleMu sync.Mutex
	closed      bool
	active      int
	activeDone  chan struct{}
	closeOnce   sync.Once
}

// NewX11Backend connects to the X11 display and interns the EWMH atoms needed
// for window management. Pass an empty string to use the DISPLAY environment variable.
func NewX11Backend(displayName string) (*X11Backend, error) {
	return newX11BackendContext(context.Background(), displayName)
}

func newX11BackendContext(ctx context.Context, displayName string) (*X11Backend, error) {
	b := &X11Backend{}
	conn, err := x11.OpenWithSetup(ctx, displayName, b.initialize)
	if err != nil {
		return nil, fmt.Errorf("window/x11: %w", err)
	}
	b.conn = conn
	return b, nil
}

func (b *X11Backend) initialize(conn *x11.XgbConnection) error {
	screen := conn.DefaultScreen()
	if screen == nil {
		return errors.New("missing default screen")
	}
	b.root = screen.Root

	atoms := map[string]*xproto.Atom{
		"_NET_CLIENT_LIST":             &b.atomNetClientList,
		"_NET_ACTIVE_WINDOW":           &b.atomNetActiveWindow,
		"_NET_FRAME_EXTENTS":           &b.atomNetFrameExtent,
		"_NET_WM_NAME":                 &b.atomNetWMName,
		"_NET_WM_STATE":                &b.atomNetWMState,
		"_NET_WM_STATE_HIDDEN":         &b.atomNetWMStateHidden,
		"_NET_WM_STATE_MAXIMIZED_VERT": &b.atomNetWMStateMaximizedVert,
		"_NET_WM_STATE_MAXIMIZED_HORZ": &b.atomNetWMStateMaximizedHorz,
		"_NET_WM_STATE_FULLSCREEN":     &b.atomNetWMStateFullscreen,
		"_NET_WM_PID":                  &b.atomNetWMPID,
		"_MOTIF_WM_HINTS":              &b.atomMotifWMHints,
		"UTF8_STRING":                  &b.atomUTF8String,
	}
	for name, ptr := range atoms {
		rep, err := conn.InternAtom(false, uint16(len(name)), name).Reply()
		if err != nil {
			return fmt.Errorf("intern atom %q: %w", name, err)
		}
		if rep == nil {
			return fmt.Errorf("intern atom %q returned no reply", name)
		}
		*ptr = rep.Atom
	}
	return nil
}

func (b *X11Backend) activeWindow() (xproto.Window, error) {
	rep, err := b.conn.GetProperty(false, b.root, b.atomNetActiveWindow,
		xproto.AtomWindow, 0, 1).Reply()
	if err != nil {
		return 0, err
	}
	// _NET_ACTIVE_WINDOW is one WINDOW-typed 32-bit ID. Do not infer
	// focus from malformed, truncated or incorrectly typed replies.
	if rep == nil || rep.Format != 32 || rep.BytesAfter != 0 || len(rep.Value) != 4 {
		return 0, nil
	}
	id := xproto.Window(
		uint32(rep.Value[0]) | uint32(rep.Value[1])<<8 |
			uint32(rep.Value[2])<<16 | uint32(rep.Value[3])<<24)
	return id, nil
}

func (b *X11Backend) windowState(win xproto.Window) (minimized, maximized, fullscreen bool) {
	rep, err := b.conn.GetProperty(false, win, b.atomNetWMState,
		xproto.AtomAtom, 0, 64).Reply()
	if err != nil || rep == nil || rep.Format != 32 || rep.BytesAfter != 0 || len(rep.Value)%4 != 0 {
		return
	}
	var maximizedVert, maximizedHorz bool
	for i := 0; i+3 < len(rep.Value); i += 4 {
		a := xproto.Atom(uint32(rep.Value[i]) | uint32(rep.Value[i+1])<<8 |
			uint32(rep.Value[i+2])<<16 | uint32(rep.Value[i+3])<<24)
		switch a {
		case b.atomNetWMStateHidden:
			minimized = true
		case b.atomNetWMStateMaximizedVert:
			maximizedVert = true
		case b.atomNetWMStateMaximizedHorz:
			maximizedHorz = true
		case b.atomNetWMStateFullscreen:
			fullscreen = true
		}
	}
	maximized = maximizedVert && maximizedHorz
	return
}

// windowTitle returns the title of a window, trying _NET_WM_NAME then WM_NAME.
func (b *X11Backend) windowTitle(win xproto.Window) string {
	// Try _NET_WM_NAME (UTF-8) first.
	rep, err := b.conn.GetProperty(false, win, b.atomNetWMName,
		b.atomUTF8String, 0, 1024).Reply()
	if err == nil && rep != nil && rep.Format == 8 && rep.BytesAfter == 0 && len(rep.Value) > 0 &&
		utf8.Valid(rep.Value) && !strings.ContainsRune(string(rep.Value), 0) {
		return string(rep.Value)
	}
	// Fallback: WM_NAME is an X11 STRING (ISO-8859-1), not UTF-8.
	rep, err = b.conn.GetProperty(false, win, xproto.AtomWmName,
		xproto.AtomString, 0, 1024).Reply()
	if err == nil && rep != nil && rep.Format == 8 && rep.BytesAfter == 0 && len(rep.Value) > 0 {
		// Reject ambiguous NUL-separated metadata; each byte otherwise
		// represents one Latin-1 Unicode code point.
		if !strings.ContainsRune(string(rep.Value), 0) {
			runes := make([]rune, len(rep.Value))
			for i, value := range rep.Value {
				runes[i] = rune(value)
			}
			return string(runes)
		}
	}
	return ""
}

// windowPID returns the PID stored in _NET_WM_PID, or 0 if unavailable.
func (b *X11Backend) windowPID(win xproto.Window) int32 {
	rep, err := b.conn.GetProperty(false, win, b.atomNetWMPID,
		xproto.AtomCardinal, 0, 1).Reply()
	if err != nil || rep == nil || rep.Format != 32 || rep.BytesAfter != 0 || len(rep.Value) != 4 {
		return 0
	}
	pid := int32(uint32(rep.Value[0]) | uint32(rep.Value[1])<<8 |
		uint32(rep.Value[2])<<16 | uint32(rep.Value[3])<<24)
	if pid <= 0 {
		return 0
	}
	return pid
}

// windowClass returns the WM_CLASS instance and class strings, if available.
func (b *X11Backend) windowClass(win xproto.Window) (string, string) {
	rep, err := b.conn.GetProperty(false, win, xproto.AtomWmClass,
		xproto.AtomString, 0, 1024).Reply()
	if err != nil || rep == nil || rep.Format != 8 || rep.BytesAfter != 0 || len(rep.Value) < 2 ||
		rep.Value[len(rep.Value)-1] != 0 || bytes.Count(rep.Value, []byte{0}) != 2 {
		return "", ""
	}
	// ICCCM WM_CLASS is precisely two NUL-terminated Latin-1 strings:
	// res_name and res_class. Decode each byte before exposing UTF-8 text.
	separator := bytes.IndexByte(rep.Value, 0)
	decodeLatin1 := func(data []byte) string {
		runes := make([]rune, len(data))
		for i, value := range data {
			runes[i] = rune(value)
		}
		return strings.TrimSpace(string(runes))
	}
	return decodeLatin1(rep.Value[:separator]), decodeLatin1(rep.Value[separator+1 : len(rep.Value)-1])
}

// windowHasDecoration checks if the window declared it has decoration at the WM level. Some windows are still
// using the old Motif way of doing things. On modern desktop, in conjunction with using _NET_FRAME_EXTENTS correctly,
// this "trick" allows them to bypass the decoration settings which is done by WM ; the WM allocates the decoration
// space (because of _NET_FRAME_EXTENTS) but does not draw them, leaving this task to the application itself.
func (b *X11Backend) windowHasDecoration(win xproto.Window) bool {
	rep, err := b.conn.GetProperty(false, win, b.atomMotifWMHints,
		b.atomMotifWMHints, 0, 5).Reply()
	if err != nil || rep == nil || rep.Format != 32 || rep.BytesAfter != 0 || len(rep.Value) != 20 {
		return true
	}

	flags := uint32(rep.Value[0]) | uint32(rep.Value[1])<<8 | uint32(rep.Value[2])<<16 | uint32(rep.Value[3])<<24
	decorations := uint32(rep.Value[8]) | uint32(rep.Value[9])<<8 | uint32(rep.Value[10])<<16 | uint32(rep.Value[11])<<24

	const MwmHintsDecorations = 1 << 1

	// If the app didn't set MwmHintsDecorations, default is to have decorations.
	// If it did set the flag, use the decorations value (0 = no decorations).
	if (flags & MwmHintsDecorations) == 0 {
		return true
	}
	return decorations != 0
}

// windowGeometry returns the geometry of a window, including its decoration
func (b *X11Backend) windowGeometry(win xproto.Window) (int, int, int, int) {
	x, y, w, h, _ := b.windowGeometryWithSource(win)
	return x, y, w, h
}

func (b *X11Backend) windowGeometryWithSource(win xproto.Window) (int, int, int, int, bool) {
	geo, err := b.conn.GetGeometry(xproto.Drawable(win)).Reply()
	if err != nil || geo == nil {
		return 0, 0, 0, 0, false
	}

	trans, err := b.conn.TranslateCoordinates(win, b.root, 0, 0).Reply()
	if err != nil || trans == nil {
		return int(geo.X), int(geo.Y), int(geo.Width), int(geo.Height), false
	}

	left, right, top, bottom := b.windowFrameExtents(win, int(geo.Width), int(geo.Height))
	return int(trans.DstX) - left, int(trans.DstY) - top,
		int(geo.Width) + left + right, int(geo.Height) + top + bottom, trans.SameScreen
}

// windowFrameExtents uses the same validated decoration evidence for geometry
// observation and resize. The size contract is the outer window frame.
func (b *X11Backend) windowFrameExtents(win xproto.Window, width, height int) (left, right, top, bottom int) {
	if !b.windowHasDecoration(win) {
		return 0, 0, 0, 0
	}
	reply, err := b.conn.GetProperty(false, win, b.atomNetFrameExtent,
		xproto.AtomCardinal, 0, 4).Reply()
	if err != nil || reply == nil || reply.Format != 32 || reply.BytesAfter != 0 || len(reply.Value) != 16 {
		return 0, 0, 0, 0
	}
	l := binary.LittleEndian.Uint32(reply.Value[0:4])
	r := binary.LittleEndian.Uint32(reply.Value[4:8])
	t := binary.LittleEndian.Uint32(reply.Value[8:12])
	d := binary.LittleEndian.Uint32(reply.Value[12:16])
	// Reject extents which cannot be represented in X11 geometry.
	if uint64(width)+uint64(l)+uint64(r) > uint64(MaxDimension) ||
		uint64(height)+uint64(t)+uint64(d) > uint64(MaxDimension) {
		return 0, 0, 0, 0
	}
	return int(l), int(r), int(t), int(d)
}

// RootGeometryByID returns the window rectangle only when X11 has attested
// the translation into root coordinates. It never returns parent coordinates.
func (b *X11Backend) RootGeometryByID(ctx context.Context, id string) (image.Rectangle, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return image.Rectangle{}, err
	}
	finish, err := b.beginOperation()
	if err != nil {
		return image.Rectangle{}, err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return image.Rectangle{}, err
	}
	x, y, w, h, established := b.windowGeometryWithSource(win)
	if err := ctx.Err(); err != nil {
		return image.Rectangle{}, err
	}
	if !established || w <= 0 || h <= 0 {
		return image.Rectangle{}, fmt.Errorf("window/x11: root coordinates unavailable for %s: %w", id, ErrNotSupported)
	}
	return image.Rect(x, y, x+w, y+h), nil
}

// List returns top-level windows from the X11 client list.
func (b *X11Backend) List(ctx context.Context) ([]Info, error) {
	var out []Info
	for win, err := range b.IterateWindows(ctx) {
		if err != nil {
			return nil, err
		}
		out = append(out, win)
	}
	return out, nil
}

// IterateWindows returns an iterator over all top-level windows.
func (b *X11Backend) IterateWindows(ctx context.Context) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		ctx = contextutil.Default(ctx)
		if err := ctx.Err(); err != nil {
			yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
			return
		}
		finish, err := b.beginOperation()
		if err != nil {
			yield(Info{}, err)
			return
		}
		defer finish()
		ids, present, err := b.clientWindowIDs(ctx)
		if err != nil {
			yield(Info{}, err)
			return
		}
		if !present {
			return
		}

		// in case of error, activeWindow is not likely to match any id value
		activeWindow, _ := b.activeWindow()

		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
				return
			}
			info := b.windowInfo(id, activeWindow)
			// Window metadata involves several X11 round trips, any of which
			// can complete at the same time as caller cancellation.
			if ctxErr := ctx.Err(); ctxErr != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", ctxErr))
				return
			}
			if !yield(info, nil) {
				return
			}
		}
	}
}

const maxClientWindows = 1 << 20

// clientWindowIDs returns the ordered and deduplicated enumeration snapshot.
func (b *X11Backend) clientWindowIDs(ctx context.Context) ([]xproto.Window, bool, error) {
	var ids []xproto.Window
	seen := make(map[xproto.Window]struct{})
	present, err := b.visitClientList(ctx, func(page []byte) {
		for len(page) != 0 {
			id := xproto.Window(binary.LittleEndian.Uint32(page))
			page = page[4:]
			if id == xproto.WindowNone {
				continue
			}
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	})
	if err != nil {
		return nil, false, err
	}
	if !present {
		return b.rootClientWindows(ctx)
	}
	return ids, true, nil
}

// containsClientWindow checks membership without storing unrelated EWMH IDs.
// It still validates all pages before the caller reads any metadata.
func (b *X11Backend) containsClientWindow(ctx context.Context, target xproto.Window) (found, present bool, err error) {
	present, err = b.visitClientList(ctx, func(page []byte) {
		for !found && len(page) != 0 {
			found = xproto.Window(binary.LittleEndian.Uint32(page)) == target
			page = page[4:]
		}
	})
	if err != nil {
		return false, false, err
	}
	if !present {
		ids, fallbackPresent, err := b.rootClientWindows(ctx)
		return slices.Contains(ids, target), fallbackPresent, err
	}
	return found, true, nil
}

// visitClientList validates every page of a present EWMH client list. An unset
// property is reported separately so callers can use the same root fallback.
// Callers must hold an operation admission while reading the snapshot.
//
//nolint:gocyclo // Protocol pagination retains every malformed-input and cancellation check.
func (b *X11Backend) visitClientList(ctx context.Context, visit func([]byte)) (bool, error) {
	// GetProperty length and offset are 4-byte units. A window manager
	// may expose more than the initial chunk; BytesAfter must be consumed
	// before returning a complete snapshot to callers.
	var offset uint32
	var priorBytesAfter uint32
	for {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("window/x11: iterate canceled: %w", err)
		}
		rep, err := b.conn.GetProperty(false, b.root, b.atomNetClientList,
			xproto.AtomWindow, offset, 1024).Reply()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, fmt.Errorf("window/x11: iterate canceled: %w", ctxErr)
		}
		if err != nil {
			return false, fmt.Errorf("window/x11: get _NET_CLIENT_LIST: %w", err)
		}
		if rep == nil {
			return false, fmt.Errorf("window/x11: nil _NET_CLIENT_LIST reply")
		}
		// Format 0 means the property is unset. A subsequent missing
		// chunk is an error, not an empty complete snapshot.
		if rep.Format == 0 && rep.Type == xproto.AtomNone && offset == 0 && rep.BytesAfter == 0 && len(rep.Value) == 0 {
			return false, nil
		}
		if rep.BytesAfter%4 != 0 {
			return false, fmt.Errorf("window/x11: malformed _NET_CLIENT_LIST trailing byte count %d", rep.BytesAfter)
		}
		if rep.Format != 32 {
			return false, fmt.Errorf("window/x11: unexpected _NET_CLIENT_LIST format %d", rep.Format)
		}
		if rep.Type != xproto.AtomWindow {
			return false, fmt.Errorf("window/x11: unexpected _NET_CLIENT_LIST type %d", rep.Type)
		}
		if len(rep.Value)%4 != 0 {
			return false, fmt.Errorf("window/x11: malformed _NET_CLIENT_LIST payload length %d", len(rep.Value))
		}
		// Count raw property words, not unique IDs: duplicate identifiers
		// cannot bypass the budget on X11 round trips and input size.
		if uint64(offset)+uint64(len(rep.Value)/4)+uint64(rep.BytesAfter/4) > maxClientWindows {
			return false, fmt.Errorf("window/x11: _NET_CLIENT_LIST exceeds supported size")
		}
		if rep.BytesAfter != 0 && len(rep.Value) == 0 {
			return false, fmt.Errorf("window/x11: non-progressing _NET_CLIENT_LIST reply")
		}
		// Each successive chunk consumes bytes that the previous reply
		// counted as remaining. If the count does not decrease by the
		// consumed length, the property changed or the server is broken.
		if offset != 0 && (uint64(len(rep.Value))+uint64(rep.BytesAfter) != uint64(priorBytesAfter)) {
			return false, fmt.Errorf("window/x11: inconsistent _NET_CLIENT_LIST remaining bytes")
		}
		priorBytesAfter = rep.BytesAfter
		visit(rep.Value)
		if rep.BytesAfter == 0 {
			break
		}
		// Reject unreasonable sizes and offset wraparound rather than
		// allocating indefinitely for a broken or adversarial server.
		if uint64(offset)+uint64(len(rep.Value)/4) > uint64(^uint32(0)) {
			return false, fmt.Errorf("window/x11: _NET_CLIENT_LIST exceeds supported size")
		}
		offset += uint32(len(rep.Value) / 4)
	}
	return true, nil
}

// windowInfo reads one current client's metadata in the established order.
// Non-reparenting compositors can publish focus without an EWMH client list.
// Inspect direct, mapped client windows only. Keep inactive clients in the
// snapshot so a focus change cannot be mistaken for a closed dialog.
func (b *X11Backend) rootClientWindows(ctx context.Context) ([]xproto.Window, bool, error) {
	tree, err := b.conn.QueryTree(b.root).Reply()
	if err != nil {
		return nil, false, err
	}
	if tree == nil || len(tree.Children) > maxClientWindows {
		return nil, false, fmt.Errorf("window/x11: invalid root window tree")
	}
	var ids []xproto.Window
	for _, child := range tree.Children {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		attrs, err := b.conn.GetWindowAttributes(child).Reply()
		var gone xproto.WindowError
		if errors.As(err, &gone) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		if attrs == nil {
			return nil, false, fmt.Errorf("window/x11: missing client window attributes")
		}
		if attrs.Class == xproto.WindowClassInputOutput && !attrs.OverrideRedirect && attrs.MapState == xproto.MapStateViewable {
			ids = append(ids, child)
		}
	}
	return ids, len(ids) > 0, nil
}

func (b *X11Backend) windowInfo(id, activeWindow xproto.Window) Info {
	x, y, w, h := b.windowGeometry(id)
	minimized, maximized, fullscreen := b.windowState(id)
	appID, class := b.windowClass(id)
	return Info{
		ID:         uint64(id),
		NativeID:   strconv.FormatUint(uint64(id), 10),
		Title:      b.windowTitle(id),
		AppID:      appID,
		Class:      class,
		PID:        b.windowPID(id),
		X:          x,
		Y:          y,
		W:          w,
		H:          h,
		Minimized:  minimized,
		Maximized:  maximized,
		Fullscreen: fullscreen,
		Active:     id == activeWindow,
	}
}

func (b *X11Backend) setWMState(win xproto.Window, action uint32, atoms ...xproto.Atom) error {
	var data [5]uint32
	data[0] = action
	for i := 0; i < len(atoms) && i < 3; i++ {
		data[i+1] = uint32(atoms[i])
	}
	data[4] = 1
	return b.conn.SendEventChecked(false, b.root,
		xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify,
		string(xproto.ClientMessageEvent{
			Format: 32,
			Window: win,
			Type:   b.atomNetWMState,
			Data:   xproto.ClientMessageDataUnionData32New(data[:]),
		}.Bytes())).Check()
}

// x11MutationResult reports late cancellation even when a checked X11
// request succeeded on the transport after its caller withdrew authority.
func x11MutationResult(ctx context.Context, operation string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: %s canceled: %w", operation, ctxErr)
	}
	return err
}

// ActiveTitle returns the title of the currently focused window.
func (b *X11Backend) ActiveTitle(ctx context.Context) (string, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("window/x11: active title canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return "", err
	}
	defer finish()
	id, err := b.activeWindow()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", fmt.Errorf("window/x11: active title canceled: %w", ctxErr)
	}
	if err != nil {
		return "", fmt.Errorf("window/x11: get _NET_ACTIVE_WINDOW: %w", err)
	}
	if id == 0 {
		return "", nil
	}
	title := b.windowTitle(id)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", fmt.Errorf("window/x11: active title canceled: %w", ctxErr)
	}
	return title, nil
}

// Close closes the X11 connection.
func (b *X11Backend) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		b.lifecycleMu.Lock()
		b.closed = true
		activeDone := b.activeDone
		conn := b.conn
		b.lifecycleMu.Unlock()

		// Close the connection before waiting so blocked X11 replies can
		// return and release their admission.
		if conn != nil {
			conn.Close()
		}
		if activeDone != nil {
			<-activeDone
		}
	})
	return nil
}

func (b *X11Backend) beginOperation() (func(), error) {
	if b == nil {
		return nil, fmt.Errorf("window/x11: backend is nil")
	}

	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	if b.closed {
		return nil, fmt.Errorf("window/x11: backend is closed: %w", net.ErrClosed)
	}
	if b.active == 0 {
		b.activeDone = make(chan struct{})
	}
	b.active++

	return sync.OnceFunc(func() {
		b.lifecycleMu.Lock()
		b.active--
		if b.active == 0 {
			close(b.activeDone)
			b.activeDone = nil
		}
		b.lifecycleMu.Unlock()
	}), nil
}

// Sync flushes pending X11 requests.
func (b *X11Backend) Sync(ctx context.Context) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: sync canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	b.conn.Sync()
	// A transport round trip can complete after the caller withdrew the
	// request. Do not acknowledge a canceled synchronization as success.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: sync canceled: %w", ctxErr)
	}
	return nil
}

// SupportedOperations returns operations supported by EWMH.
func (b *X11Backend) SupportedOperations() []string {
	return []string{
		"discover",
		"info",
		"active-title",
		"activate",
		"move",
		"resize",
		"close",
		"minimize",
		"maximize",
		"fullscreen",
		"restore",
	}
}

// --- Handle-based operations ---

func x11WindowID(id string) (xproto.Window, error) {
	numeric, err := numericID(id)
	if err != nil {
		return 0, err
	}
	if numeric == 0 {
		return 0, fmt.Errorf("window/x11: window id %q is X11 None", id)
	}
	if numeric > uint64(^uint32(0)) {
		return 0, fmt.Errorf("window/x11: numeric id %q exceeds X11 window id range", id)
	}
	return xproto.Window(numeric), nil
}

// ActivateByID focuses the window identified by id.
func (b *X11Backend) ActivateByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: activate canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	data := []uint32{1, uint32(xproto.TimeCurrentTime), 0, 0, 0}
	return x11MutationResult(ctx, "activate", b.conn.SendEventChecked(false, b.root,
		xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify,
		string(xproto.ClientMessageEvent{
			Format: 32,
			Window: win,
			Type:   b.atomNetActiveWindow,
			Data:   xproto.ClientMessageDataUnionData32New(data),
		}.Bytes())).Check())
}

// MoveByID positions the outer frame of the window identified by id when
// the window manager reports valid decoration extents.
func (b *X11Backend) MoveByID(ctx context.Context, id string, x, y int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: move canceled: %w", err)
	}
	// ConfigureWindow serializes coordinates as signed 16-bit X11 positions.
	// Conversion to uint32 without bounds checks silently wraps oversized
	// host integers and can move windows somewhere the caller did not ask.
	if x < -32768 || x > 32767 || y < -32768 || y > 32767 {
		return fmt.Errorf("window/x11: position %d,%d exceeds signed X11 coordinate range", x, y)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	// ConfigureWindow positions the client area; Info reports the outer
	// frame when valid window-manager decoration extents are available.
	if geo, readErr := b.conn.GetGeometry(xproto.Drawable(win)).Reply(); readErr == nil && geo != nil {
		left, _, top, _ := b.windowFrameExtents(win, int(geo.Width), int(geo.Height))
		x, y = x+left, y+top
		if x < -32768 || x > 32767 || y < -32768 || y > 32767 {
			return fmt.Errorf("window/x11: decorated client position %d,%d exceeds signed X11 coordinate range", x, y)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return x11MutationResult(ctx, "move", b.conn.ConfigureWindowChecked(win,
		xproto.ConfigWindowX|xproto.ConfigWindowY,
		[]uint32{uint32(x), uint32(y)}).Check())
}

// ResizeByID resizes the outer frame of the window identified by id when
// the window manager reports valid decoration extents.
func (b *X11Backend) ResizeByID(ctx context.Context, id string, w, h int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: resize canceled: %w", err)
	}
	// X11 window sizes are positive CARD16 geometry values. Validate before
	// issuing ConfigureWindow: converting a negative int to uint32 can turn
	// an invalid request into a very large on-wire mutation.
	if w <= 0 || h <= 0 || w > 65535 || h > 65535 {
		return fmt.Errorf("window/x11: invalid resize dimensions %dx%d", w, h)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	// ConfigureWindow takes client dimensions, while Info reports the frame.
	// Use the same decoration evidence as Info to preserve that contract.
	if geo, readErr := b.conn.GetGeometry(xproto.Drawable(win)).Reply(); readErr == nil && geo != nil {
		left, right, top, bottom := b.windowFrameExtents(win, int(geo.Width), int(geo.Height))
		w, h = w-left-right, h-top-bottom
		if w <= 0 || h <= 0 {
			return fmt.Errorf("window/x11: requested frame is smaller than its decorations: %w", ErrInvalidArgument)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return x11MutationResult(ctx, "resize", b.conn.ConfigureWindowChecked(win,
		xproto.ConfigWindowWidth|xproto.ConfigWindowHeight,
		[]uint32{uint32(w), uint32(h)}).Check())
}

// CloseWindowByID closes the window identified by id.
func (b *X11Backend) CloseWindowByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: close canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	const wmDeleteWindow = "WM_DELETE_WINDOW"
	const wmProtocols = "WM_PROTOCOLS"
	delAtom, err := b.conn.InternAtom(false, uint16(len(wmDeleteWindow)), wmDeleteWindow).Reply()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: close canceled: %w", ctxErr)
	}
	if err != nil {
		return fmt.Errorf("window/x11: intern WM_DELETE_WINDOW: %w", err)
	}
	if delAtom == nil {
		return fmt.Errorf("window/x11: intern WM_DELETE_WINDOW: nil atom reply")
	}
	if delAtom.Atom == xproto.AtomNone {
		return fmt.Errorf("window/x11: intern WM_DELETE_WINDOW: invalid zero atom")
	}
	protoAtom, err := b.conn.InternAtom(false, uint16(len(wmProtocols)), wmProtocols).Reply()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: close canceled: %w", ctxErr)
	}
	if err != nil {
		return fmt.Errorf("window/x11: intern WM_PROTOCOLS: %w", err)
	}
	if protoAtom == nil {
		return fmt.Errorf("window/x11: intern WM_PROTOCOLS: nil atom reply")
	}
	if protoAtom.Atom == xproto.AtomNone {
		return fmt.Errorf("window/x11: intern WM_PROTOCOLS: invalid zero atom")
	}
	data := [5]uint32{uint32(delAtom.Atom), uint32(xproto.TimeCurrentTime), 0, 0, 0}
	return x11MutationResult(ctx, "close", b.conn.SendEventChecked(false, win, 0,
		string(xproto.ClientMessageEvent{
			Format: 32,
			Window: win,
			Type:   protoAtom.Atom,
			Data:   xproto.ClientMessageDataUnionData32New(data[:]),
		}.Bytes())).Check())
}

// MinimizeByID minimizes the window identified by id.
func (b *X11Backend) MinimizeByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: minimize canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	const wmChangeState = "WM_CHANGE_STATE"
	csAtom, err := b.conn.InternAtom(false, uint16(len(wmChangeState)), wmChangeState).Reply()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: minimize canceled: %w", ctxErr)
	}
	if err != nil {
		return fmt.Errorf("window/x11: intern WM_CHANGE_STATE: %w", err)
	}
	if csAtom == nil {
		return fmt.Errorf("window/x11: intern WM_CHANGE_STATE: nil atom reply")
	}
	if csAtom.Atom == xproto.AtomNone {
		return fmt.Errorf("window/x11: intern WM_CHANGE_STATE: invalid zero atom")
	}
	data := [5]uint32{3, 0, 0, 0, 0}
	return x11MutationResult(ctx, "minimize", b.conn.SendEventChecked(false, b.root,
		xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify,
		string(xproto.ClientMessageEvent{
			Format: 32,
			Window: win,
			Type:   csAtom.Atom,
			Data:   xproto.ClientMessageDataUnionData32New(data[:]),
		}.Bytes())).Check())
}

// MaximizeByID maximizes the window identified by id.
func (b *X11Backend) MaximizeByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: maximize canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	return x11MutationResult(ctx, "maximize", b.setWMState(win, 1, b.atomNetWMStateMaximizedVert, b.atomNetWMStateMaximizedHorz))
}

// FullscreenByID enables fullscreen mode for the window identified by id.
func (b *X11Backend) FullscreenByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: fullscreen canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	return x11MutationResult(ctx, "fullscreen", b.setWMState(win, 1, b.atomNetWMStateFullscreen))
}

// UnfullscreenByID disables fullscreen mode for the window identified by id.
func (b *X11Backend) UnfullscreenByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: unfullscreen canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	return x11MutationResult(ctx, "unfullscreen", b.setWMState(win, 0, b.atomNetWMStateFullscreen))
}

// RestoreByID restores the window identified by id.
func (b *X11Backend) RestoreByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: restore canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	if err := b.setWMState(win, 0, b.atomNetWMStateMaximizedVert, b.atomNetWMStateMaximizedHorz); err != nil {
		return err
	}
	// Restore involves two mutations. Do not send the second one when the
	// request was canceled while the first state-change event completed.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: restore canceled: %w", ctxErr)
	}
	return x11MutationResult(ctx, "restore", b.conn.MapWindowChecked(win).Check())
}

// InfoByID returns fresh information for the window identified by id.
func (b *X11Backend) InfoByID(ctx context.Context, id string) (Info, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return Info{}, fmt.Errorf("window/x11: info canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return Info{}, err
	}
	defer finish()
	win, err := x11WindowID(id)
	if err != nil {
		return Info{}, err
	}
	found, present, err := b.containsClientWindow(ctx, win)
	if err != nil {
		return Info{}, err
	}
	if present {
		// Preserve the active-window read even for an empty present list.
		activeWindow, _ := b.activeWindow()
		if found {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Info{}, fmt.Errorf("window/x11: iterate canceled: %w", ctxErr)
			}
			info := b.windowInfo(win, activeWindow)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Info{}, fmt.Errorf("window/x11: iterate canceled: %w", ctxErr)
			}
			return info, nil
		}
	}
	// An empty snapshot may finish as the caller cancels its final X11
	// metadata round trip. Cancellation takes precedence over not-found.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Info{}, fmt.Errorf("window/x11: info canceled: %w", ctxErr)
	}
	return Info{}, ErrWindowNotFound
}
