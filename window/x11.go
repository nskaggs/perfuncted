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
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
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
	atomNetSupported            xproto.Atom
	atomNetMoveResize           xproto.Atom
	atomMotifWMHints            xproto.Atom
	atomUTF8String              xproto.Atom
	activeTitleOnly             bool
	geometryOnly                bool
	titleReader                 *xgb.SerialReader
	titleGate                   chan struct{}
	rootChangesOnce             sync.Once
	windowChanges               <-chan struct{}
	focusChanges                <-chan struct{}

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
	b := &X11Backend{
		activeTitleOnly: contextutil.ActiveTitleStartup(ctx),
		geometryOnly:    contextutil.X11GeometryLookup(ctx),
	}
	if b.activeTitleOnly && displayName != "" {
		reader, err := openX11ActiveTitle(ctx, displayName)
		if err == nil {
			return reader, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	conn, err := x11.OpenWithSetup(ctx, displayName, b.initialize)
	if err != nil {
		return nil, fmt.Errorf("window/x11: %w", err)
	}
	b.conn = conn
	return b, nil
}

func openX11ActiveTitle(ctx context.Context, display string) (*X11Backend, error) {
	setup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	reader, err := xgb.OpenSerialReader(setup, display)
	if err != nil {
		return nil, fmt.Errorf("window/x11: connect to display %q: %w", display, err)
	}
	screen, ok := x11.ReadRootGeometry(reader.SetupBytes(), reader.DefaultScreen())
	if !ok {
		_ = reader.Close()
		return nil, fmt.Errorf("window/x11: missing default screen")
	}
	atoms, err := xproto.InternAtomsSerial(setup, reader, []string{"_NET_ACTIVE_WINDOW", "_NET_WM_NAME", "UTF8_STRING"})
	if err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("window/x11: initialize title atoms: %w", err)
	}
	return &X11Backend{
		root: screen.Root, atomNetActiveWindow: atoms[0],
		atomNetWMName: atoms[1], atomUTF8String: atoms[2],
		activeTitleOnly: true, titleReader: reader, titleGate: make(chan struct{}, 1),
	}, nil
}

func (b *X11Backend) initialize(conn *x11.XgbConnection) error {
	screen := conn.DefaultScreen()
	if screen == nil {
		return errors.New("missing default screen")
	}
	b.root = screen.Root

	atoms := [...]struct {
		name string
		dest *xproto.Atom
	}{
		{"_NET_ACTIVE_WINDOW", &b.atomNetActiveWindow},
		{"_NET_WM_NAME", &b.atomNetWMName},
		{"UTF8_STRING", &b.atomUTF8String},
		{"_NET_CLIENT_LIST", &b.atomNetClientList},
		{"_NET_FRAME_EXTENTS", &b.atomNetFrameExtent},
		{"_NET_WM_PID", &b.atomNetWMPID},
		{"_MOTIF_WM_HINTS", &b.atomMotifWMHints},
		{"_NET_WM_STATE", &b.atomNetWMState},
		{"_NET_WM_STATE_HIDDEN", &b.atomNetWMStateHidden},
		{"_NET_WM_STATE_MAXIMIZED_VERT", &b.atomNetWMStateMaximizedVert},
		{"_NET_WM_STATE_MAXIMIZED_HORZ", &b.atomNetWMStateMaximizedHorz},
		{"_NET_WM_STATE_FULLSCREEN", &b.atomNetWMStateFullscreen},
		{"_NET_SUPPORTED", &b.atomNetSupported},
		{"_NET_MOVERESIZE_WINDOW", &b.atomNetMoveResize},
	}
	requested := atoms[:]
	if b.activeTitleOnly {
		requested = atoms[:3]
	} else if b.geometryOnly {
		// Frame and identity reads use only the six atoms after the
		// active-window atom. They do not read focus or state.
		requested = atoms[1:7]
	}
	var names [len(atoms)]string
	var replies [len(atoms)]xproto.InternAtomCookie
	for i, atom := range requested {
		names[i] = atom.name
	}
	conn.InternAtoms(names[:len(requested)], replies[:len(requested)])
	for i, atom := range requested {
		rep, err := replies[i].Reply()
		if err != nil {
			return fmt.Errorf("intern atom %q: %w", atom.name, err)
		}
		if rep == nil {
			return fmt.Errorf("intern atom %q returned no reply", atom.name)
		}
		*atom.dest = rep.Atom
	}
	return nil
}

func (b *X11Backend) activeWindow() (xproto.Window, error) {
	return readActiveWindow(b.requestActiveWindow())
}

func (b *X11Backend) requestActiveWindow() x11.GetPropertyCookie {
	return b.conn.GetProperty(false, b.root, b.atomNetActiveWindow, xproto.AtomWindow, 0, 1)
}

func readActiveWindow(cookie x11.GetPropertyCookie) (xproto.Window, error) {
	rep, err := cookie.Reply()
	if err != nil {
		return 0, err
	}
	return decodeActiveWindow(rep), nil
}

func decodeActiveWindow(rep *xproto.GetPropertyReply) xproto.Window {
	// _NET_ACTIVE_WINDOW is one WINDOW-typed 32-bit ID. Do not infer
	// focus from malformed, truncated or incorrectly typed replies.
	if rep == nil || rep.Format != 32 || rep.BytesAfter != 0 || len(rep.Value) != 4 {
		return 0
	}
	id := xproto.Window(
		uint32(rep.Value[0]) | uint32(rep.Value[1])<<8 |
			uint32(rep.Value[2])<<16 | uint32(rep.Value[3])<<24)
	return id
}

func (b *X11Backend) readWindowState(cookie x11.GetPropertyCookie) (minimized, maximized, fullscreen bool) {
	rep, err := cookie.Reply()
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
	return b.readWindowTitle(win, b.requestWindowTitle(win))
}

func (b *X11Backend) requestWindowTitle(win xproto.Window) x11.GetPropertyCookie {
	return b.conn.GetProperty(false, win, b.atomNetWMName, b.atomUTF8String, 0, 1024)
}

func (b *X11Backend) readWindowTitle(win xproto.Window, cookie x11.GetPropertyCookie) string {
	rep, err := cookie.Reply()
	if title := decodeTitle(rep, err, true); title != "" {
		return title
	}
	// Fallback: WM_NAME is an X11 STRING (ISO-8859-1), not UTF-8.
	rep, err = b.conn.GetProperty(false, win, xproto.AtomWmName,
		xproto.AtomString, 0, 1024).Reply()
	return decodeTitle(rep, err, false)
}

func decodeTitle(rep *xproto.GetPropertyReply, err error, unicode bool) string {
	if err != nil || rep == nil || rep.Format != 8 || rep.BytesAfter != 0 || bytes.IndexByte(rep.Value, 0) != -1 {
		return ""
	}
	if unicode {
		if utf8.Valid(rep.Value) {
			return string(rep.Value)
		}
		return ""
	}
	runes := make([]rune, len(rep.Value))
	for i, value := range rep.Value {
		runes[i] = rune(value)
	}
	return string(runes)
}

func readWindowPID(cookie x11.GetPropertyCookie) int32 {
	rep, err := cookie.Reply()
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
	return readWindowClass(b.conn.GetProperty(false, win, xproto.AtomWmClass, xproto.AtomString, 0, 1024))
}

func readWindowClass(cookie x11.GetPropertyCookie) (string, string) {
	rep, err := cookie.Reply()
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
	return readWindowHasDecoration(b.requestDecoration(win))
}

func (b *X11Backend) requestDecoration(win xproto.Window) x11.GetPropertyCookie {
	return b.conn.GetProperty(false, win, b.atomMotifWMHints, b.atomMotifWMHints, 0, 5)
}

func readWindowHasDecoration(cookie x11.GetPropertyCookie) bool {
	rep, err := cookie.Reply()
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

func (b *X11Backend) windowGeometryWithSource(win xproto.Window) (int, int, int, int, bool) {
	return b.readWindowGeometry(win, b.conn.GetGeometry(xproto.Drawable(win)))
}

func (b *X11Backend) readWindowGeometry(win xproto.Window, cookie x11.GetGeometryCookie) (int, int, int, int, bool) {
	translation := b.conn.TranslateCoordinates(win, b.root, 0, 0)
	decoration := b.requestDecoration(win)
	return b.readWindowGeometryReplies(win, cookie, translation, decoration, nil)
}

func (b *X11Backend) readWindowGeometryReplies(win xproto.Window, cookie x11.GetGeometryCookie, translation x11.TranslateCoordinatesCookie, decoration, extents x11.GetPropertyCookie) (int, int, int, int, bool) {
	geo, err := cookie.Reply()
	if err != nil || geo == nil {
		return 0, 0, 0, 0, false
	}

	trans, err := translation.Reply()
	if err != nil || trans == nil {
		return int(geo.X), int(geo.Y), int(geo.Width), int(geo.Height), false
	}

	var left, right, top, bottom int
	if readWindowHasDecoration(decoration) {
		if extents == nil {
			extents = b.requestWindowFrameExtents(win)
		}
		left, right, top, bottom = readWindowFrameExtents(extents, int(geo.Width), int(geo.Height))
	}
	return int(trans.DstX) - left, int(trans.DstY) - top,
		int(geo.Width) + left + right, int(geo.Height) + top + bottom, trans.SameScreen
}

// windowFrameExtents uses the same validated decoration evidence for geometry
// observation and resize. The size contract is the outer window frame.
func (b *X11Backend) windowFrameExtents(win xproto.Window, width, height int) (left, right, top, bottom int) {
	if !b.windowHasDecoration(win) {
		return 0, 0, 0, 0
	}
	return b.readWindowFrameExtents(win, width, height)
}

func (b *X11Backend) readWindowFrameExtents(win xproto.Window, width, height int) (left, right, top, bottom int) {
	return readWindowFrameExtents(b.requestWindowFrameExtents(win), width, height)
}

func (b *X11Backend) requestWindowFrameExtents(win xproto.Window) x11.GetPropertyCookie {
	return b.conn.GetProperty(false, win, b.atomNetFrameExtent, xproto.AtomCardinal, 0, 4)
}

func readWindowFrameExtents(cookie x11.GetPropertyCookie, width, height int) (left, right, top, bottom int) {
	reply, err := cookie.Reply()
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
	return b.list(ctx, x11WindowFull, nil)
}

// ListMetadata returns client metadata without reading window geometry.
func (b *X11Backend) ListMetadata(ctx context.Context) ([]Info, error) {
	return b.list(ctx, x11WindowMetadata, nil)
}

// ListIdentities returns client IDs, application names, classes and PIDs in
// discovery order for callers that will verify them against a second snapshot.
func (b *X11Backend) ListIdentities(ctx context.Context) ([]Info, error) {
	return b.list(ctx, x11WindowIdentity, nil)
}

// ListByTitle returns full snapshots for every client whose title contains
// substr, keeping discovery order and leaving ambiguity checks to the caller.
func (b *X11Backend) ListByTitle(ctx context.Context, substr string) ([]Info, error) {
	if substr == "" {
		return b.List(ctx)
	}
	match := CompileMatch(Match{TitleContains: substr})
	return b.list(ctx, x11WindowFull, &match)
}

func (b *X11Backend) list(ctx context.Context, detail x11WindowDetail, titleMatch *Matcher) ([]Info, error) {
	var out []Info
	for win, err := range b.iterateWindows(ctx, detail, titleMatch, true) {
		if err != nil {
			return nil, err
		}
		out = append(out, win)
	}
	return out, nil
}

// IterateWindows returns an iterator over all top-level windows.
func (b *X11Backend) IterateWindows(ctx context.Context) iter.Seq2[Info, error] {
	return b.iterateWindows(ctx, x11WindowFull, nil, false)
}

//nolint:gocyclo // Paged client enumeration and batched metadata replies preserve one cancellation-aware iterator.
func (b *X11Backend) iterateWindows(ctx context.Context, detail x11WindowDetail, titleMatch *Matcher, eager bool) iter.Seq2[Info, error] {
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
		ids, activeWindow, present, err := b.clientWindowIDs(ctx, detail == x11WindowMetadata)
		if err != nil {
			yield(Info{}, err)
			return
		}
		if !present {
			return
		}
		if detail == x11WindowIdentity {
			b.iterateWindowIdentities(ctx, ids, yield)
			return
		}

		if detail != x11WindowMetadata {
			// A failed active-window read leaves the ID unset.
			activeWindow, _ = b.activeWindow()
		}
		if detail == x11WindowMetadata && len(ids) > 1 {
			b.iterateWindowMetadata(ctx, ids, activeWindow, yield)
			return
		}
		if eager && detail == x11WindowFull && titleMatch == nil && len(ids) > 1 {
			if conn, ok := b.conn.(*x11.XgbConnection); ok {
				b.iterateFullWindowList(ctx, conn, ids, activeWindow, yield)
				return
			}
		}

		var titles map[xproto.Window]string
		if titleMatch != nil {
			titles, err = b.matchingClientTitles(ctx, ids, *titleMatch)
			if err != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
				return
			}
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
				return
			}
			var knownTitle *string
			if titles != nil {
				title, matches := titles[id]
				if !matches {
					continue
				}
				knownTitle = &title
			}
			info := b.windowInfo(id, activeWindow, detail == x11WindowFull, true, knownTitle)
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

func (b *X11Backend) iterateFullWindowList(ctx context.Context, conn *x11.XgbConnection, ids []xproto.Window, active xproto.Window, yield func(Info, error) bool) {
	properties := [6]xproto.PropertyRead{
		{Property: b.atomNetWMState, Type: xproto.AtomAtom, Length: 64},
		{Property: xproto.AtomWmClass, Type: xproto.AtomString, Length: 1024},
		{Property: b.atomNetWMName, Type: b.atomUTF8String, Length: 1024},
		{Property: b.atomNetWMPID, Type: xproto.AtomCardinal, Length: 1},
		{Property: b.atomMotifWMHints, Type: b.atomMotifWMHints, Length: 5},
		{Property: b.atomNetFrameExtent, Type: xproto.AtomCardinal, Length: 4},
	}
	var reads [xproto.WindowReadBatchLimit]xproto.WindowRead
	var replies [xproto.WindowReadBatchLimit]xproto.WindowReadCookies
	for group := range slices.Chunk(ids, len(reads)) {
		if err := ctx.Err(); err != nil {
			yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
			return
		}
		for i, id := range group {
			reads[i] = xproto.WindowRead{Window: id, Properties: properties}
		}
		conn.ReadWindowBatch(b.root, reads[:len(group)], replies[:len(group)])
		titles, err := readX11BatchTitles(ctx, conn, group, replies[:len(group)])
		if err != nil {
			yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
			return
		}
		for i, id := range group {
			if err := ctx.Err(); err != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
				return
			}
			reply := &replies[i]
			request := x11WindowInfoRequest{
				geometry: reply.Geometry, translation: reply.Translation, state: reply.Properties[0],
				class: reply.Properties[1], pid: reply.Properties[3],
				decoration: reply.Properties[4], extents: reply.Properties[5],
			}
			info := b.readWindowInfo(id, active, request, &titles[i])
			if err := ctx.Err(); err != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
				return
			}
			if !yield(info, nil) {
				return
			}
		}
	}
}

func readX11BatchTitles(ctx context.Context, conn *x11.XgbConnection, ids []xproto.Window, replies []xproto.WindowReadCookies) ([xproto.WindowReadBatchLimit]string, error) {
	var titles [xproto.WindowReadBatchLimit]string
	var missing [xproto.WindowReadBatchLimit]int
	var reads [xproto.WindowReadBatchLimit]xproto.PropertyRead
	var fallback [xproto.WindowReadBatchLimit]x11.GetPropertyCookie
	count := 0
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return titles, err
		}
		reply, err := replies[i].Properties[2].Reply()
		titles[i] = decodeTitle(reply, err, true)
		if titles[i] == "" {
			missing[count] = i
			reads[count] = xproto.PropertyRead{Window: id, Property: xproto.AtomWmName, Type: xproto.AtomString, Length: 1024}
			count++
		}
	}
	if count != 0 && ctx.Err() == nil {
		conn.GetProperties(reads[:count], fallback[:count])
		for i, cookie := range fallback[:count] {
			if err := ctx.Err(); err != nil {
				return titles, err
			}
			reply, err := cookie.Reply()
			titles[missing[i]] = decodeTitle(reply, err, false)
		}
	}
	return titles, ctx.Err()
}

func (b *X11Backend) iterateWindowMetadata(ctx context.Context, ids []xproto.Window, active xproto.Window, yield func(Info, error) bool) {
	var requests [xproto.PropertyReadBatchLimit / 4]x11WindowInfoRequest
	conn, batch := b.conn.(*x11.XgbConnection)
	var reads [xproto.PropertyReadBatchLimit]xproto.PropertyRead
	var cookies [xproto.PropertyReadBatchLimit]x11.GetPropertyCookie
	for group := range slices.Chunk(ids, len(requests)) {
		for i, id := range group {
			if err := ctx.Err(); err != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
				return
			}
			if !batch {
				requests[i] = b.requestWindowInfo(id, false, true, true)
				continue
			}
			base := i * 4
			reads[base] = xproto.PropertyRead{Window: id, Property: b.atomNetWMState, Type: xproto.AtomAtom, Length: 64}
			reads[base+1] = xproto.PropertyRead{Window: id, Property: xproto.AtomWmClass, Type: xproto.AtomString, Length: 1024}
			reads[base+2] = xproto.PropertyRead{Window: id, Property: b.atomNetWMName, Type: b.atomUTF8String, Length: 1024}
			reads[base+3] = xproto.PropertyRead{Window: id, Property: b.atomNetWMPID, Type: xproto.AtomCardinal, Length: 1}
		}
		if batch {
			n := len(group) * 4
			conn.GetProperties(reads[:n], cookies[:n])
			for i := range group {
				base := i * 4
				requests[i] = x11WindowInfoRequest{state: cookies[base], class: cookies[base+1], title: cookies[base+2], pid: cookies[base+3]}
			}
		}
		if err := ctx.Err(); err != nil {
			yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
			return
		}
		for i, id := range group {
			info := b.readWindowInfo(id, active, requests[i], nil)
			if err := ctx.Err(); err != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
				return
			}
			if !yield(info, nil) {
				return
			}
		}
	}
}

func (b *X11Backend) iterateWindowIdentities(ctx context.Context, ids []xproto.Window, yield func(Info, error) bool) {
	// Bound outstanding replies while overlapping independent property reads.
	var requests [xproto.PropertyReadBatchLimit / 2]x11IdentityRequest
	conn, batch := b.conn.(*x11.XgbConnection)
	var reads [xproto.PropertyReadBatchLimit]xproto.PropertyRead
	var cookies [xproto.PropertyReadBatchLimit]x11.GetPropertyCookie
	for group := range slices.Chunk(ids, len(requests)) {
		for i, id := range group {
			if err := ctx.Err(); err != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
				return
			}
			if !batch {
				requests[i] = b.requestWindowIdentity(id)
				continue
			}
			reads[i*2] = xproto.PropertyRead{Window: id, Property: b.atomNetWMPID, Type: xproto.AtomCardinal, Length: 1}
			reads[i*2+1] = xproto.PropertyRead{Window: id, Property: xproto.AtomWmClass, Type: xproto.AtomString, Length: 1024}
		}
		if batch {
			n := len(group) * 2
			conn.GetProperties(reads[:n], cookies[:n])
			for i := range group {
				requests[i] = x11IdentityRequest{pid: cookies[i*2], class: cookies[i*2+1]}
			}
		}
		if err := ctx.Err(); err != nil {
			yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
			return
		}
		for i, id := range group {
			info := requests[i].read(id)
			if err := ctx.Err(); err != nil {
				yield(Info{}, fmt.Errorf("window/x11: iterate canceled: %w", err))
				return
			}
			if !yield(info, nil) {
				return
			}
		}
	}
}

func (b *X11Backend) matchingClientTitles(ctx context.Context, ids []xproto.Window, match Matcher) (map[xproto.Window]string, error) {
	matches := make(map[xproto.Window]string)
	// Bound outstanding requests while allowing title replies to overlap.
	var requests [32]x11.GetPropertyCookie
	for group := range slices.Chunk(ids, len(requests)) {
		for i, id := range group {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			requests[i] = b.requestWindowTitle(id)
		}
		for i, id := range group {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			title := b.readWindowTitle(id, requests[i])
			if match.Matches(Info{Title: title}) {
				matches[id] = title
			}
		}
	}
	return matches, ctx.Err()
}

const maxClientWindows = 1 << 20

// clientWindowIDs returns the ordered and deduplicated enumeration snapshot.
// When requested, read focus immediately after the initial membership request.
func (b *X11Backend) clientWindowIDs(ctx context.Context, readFocus bool) ([]xproto.Window, xproto.Window, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, false, fmt.Errorf("window/x11: iterate canceled: %w", err)
	}
	var first, focus x11.GetPropertyCookie
	if readFocus {
		first = b.requestClientList(0)
		focus = b.requestActiveWindow()
	}
	pages := 0
	var ids []xproto.Window
	seen := make(map[xproto.Window]struct{})
	present, err := b.visitClientList(ctx, first, func(page []byte) {
		pages++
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
		return nil, 0, false, err
	}
	if !present {
		ids, present, err = b.rootClientWindows(ctx)
	}
	var active xproto.Window
	if readFocus && present && err == nil {
		if pages != 1 {
			// For paged or fallback membership, sample focus after all IDs.
			focus = b.requestActiveWindow()
		}
		active, _ = readActiveWindow(focus)
	}
	return ids, active, present, err
}

// containsClientWindow checks membership without storing unrelated EWMH IDs.
// Single-page membership allows the caller to use a prefetched identity.
func (b *X11Backend) containsClientWindow(ctx context.Context, target xproto.Window, first x11.GetPropertyCookie) (found, present, singlePage bool, err error) {
	pages := 0
	present, err = b.visitClientList(ctx, first, func(page []byte) {
		pages++
		for !found && len(page) != 0 {
			found = xproto.Window(binary.LittleEndian.Uint32(page)) == target
			page = page[4:]
		}
	})
	if err != nil {
		return false, false, false, err
	}
	if !present {
		ids, fallbackPresent, err := b.rootClientWindows(ctx)
		return slices.Contains(ids, target), fallbackPresent, false, err
	}
	return found, true, pages == 1, nil
}

// visitClientList validates every page of a present EWMH client list. An unset
// property is reported separately so callers can use the same root fallback.
// Callers must hold an operation admission while reading the snapshot.
//
//nolint:gocyclo // Protocol pagination retains every malformed-input and cancellation check.
func (b *X11Backend) visitClientList(ctx context.Context, first x11.GetPropertyCookie, visit func([]byte)) (bool, error) {
	// GetProperty length and offset are 4-byte units. A window manager
	// may expose more than the initial chunk; BytesAfter must be consumed
	// before returning a complete snapshot to callers.
	var offset uint32
	var priorBytesAfter uint32
	for {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("window/x11: iterate canceled: %w", err)
		}
		cookie := first
		if offset != 0 || cookie == nil {
			cookie = b.requestClientList(offset)
		}
		rep, err := cookie.Reply()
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

func (b *X11Backend) requestClientList(offset uint32) x11.GetPropertyCookie {
	return b.conn.GetProperty(false, b.root, b.atomNetClientList, xproto.AtomWindow, offset, 1024)
}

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

func (b *X11Backend) windowInfo(id, activeWindow xproto.Window, includeGeometry, includeState bool, knownTitle *string) Info {
	request := b.requestWindowInfo(id, includeGeometry, includeState, knownTitle == nil)
	return b.readWindowInfo(id, activeWindow, request, knownTitle)
}

type x11WindowInfoRequest struct {
	geometry                 x11.GetGeometryCookie
	translation              x11.TranslateCoordinatesCookie
	decoration, extents      x11.GetPropertyCookie
	state, class, title, pid x11.GetPropertyCookie
}

func (b *X11Backend) requestWindowInfo(id xproto.Window, includeGeometry, includeState, readTitle bool) x11WindowInfoRequest {
	// These queries are independent. Submit them together so the server can
	// process them while we read geometry and resolve its frame extents.
	var request x11WindowInfoRequest
	if includeGeometry {
		request.geometry = b.conn.GetGeometry(xproto.Drawable(id))
	}
	if includeState {
		request.state = b.conn.GetProperty(false, id, b.atomNetWMState, xproto.AtomAtom, 0, 64)
	}
	request.class = b.conn.GetProperty(false, id, xproto.AtomWmClass, xproto.AtomString, 0, 1024)
	if readTitle {
		request.title = b.requestWindowTitle(id)
	}
	request.pid = b.conn.GetProperty(false, id, b.atomNetWMPID, xproto.AtomCardinal, 0, 1)
	return request
}

func (b *X11Backend) readWindowInfo(id, activeWindow xproto.Window, request x11WindowInfoRequest, knownTitle *string) Info {
	var x, y, w, h int
	if request.translation != nil {
		x, y, w, h, _ = b.readWindowGeometryReplies(id, request.geometry, request.translation, request.decoration, request.extents)
	} else if request.geometry != nil {
		x, y, w, h, _ = b.readWindowGeometry(id, request.geometry)
	}
	var minimized, maximized, fullscreen bool
	if request.state != nil {
		minimized, maximized, fullscreen = b.readWindowState(request.state)
	}
	appID, class := readWindowClass(request.class)
	var title string
	if knownTitle == nil {
		title = b.readWindowTitle(id, request.title)
	} else {
		title = *knownTitle
	}
	return Info{
		ID:         uint64(id),
		NativeID:   strconv.FormatUint(uint64(id), 10),
		Title:      title,
		AppID:      appID,
		Class:      class,
		PID:        readWindowPID(request.pid),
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
	if b.titleReader != nil {
		return b.serialActiveTitle(ctx)
	}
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

func (b *X11Backend) serialActiveTitle(ctx context.Context) (string, error) {
	select {
	case b.titleGate <- struct{}{}:
		defer func() { <-b.titleGate }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	rep, err := xproto.GetPropertySerial(ctx, b.titleReader, b.root, b.atomNetActiveWindow, xproto.AtomWindow, 1)
	if err != nil {
		return "", fmt.Errorf("window/x11: get _NET_ACTIVE_WINDOW: %w", err)
	}
	id := decodeActiveWindow(rep)
	if id == 0 {
		return "", ctx.Err()
	}
	rep, err = xproto.GetPropertySerial(ctx, b.titleReader, id, b.atomNetWMName, b.atomUTF8String, 1024)
	title := decodeTitle(rep, err, true)
	if title == "" && ctx.Err() == nil {
		rep, err = xproto.GetPropertySerial(ctx, b.titleReader, id, xproto.AtomWmName, xproto.AtomString, 1024)
		title = decodeTitle(rep, err, false)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return title, nil
}

// WindowChanges supplies invalidation hints when the EWMH client list changes.
// The caller still verifies the condition and polls for changes to properties
// that do not update the client list.
func (b *X11Backend) WindowChanges() <-chan struct{} {
	if b == nil || b.atomNetClientList == 0 {
		return nil
	}
	b.watchRootChanges()
	return b.windowChanges
}

// FocusChanges supplies invalidation hints when the active window changes.
// Read the current focus and client identity before reporting success.
func (b *X11Backend) FocusChanges() <-chan struct{} {
	if b == nil || b.atomNetActiveWindow == 0 {
		return nil
	}
	b.watchRootChanges()
	return b.focusChanges
}

func (b *X11Backend) watchRootChanges() {
	conn, ok := b.conn.(*x11.XgbConnection)
	if !ok {
		return
	}
	b.rootChangesOnce.Do(func() {
		windows := make(chan struct{}, 1)
		focus := make(chan struct{}, 1)
		b.windowChanges, b.focusChanges = windows, focus
		notify := func(ch chan<- struct{}) {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
		go func() {
			defer close(windows)
			defer close(focus)
			conn.WatchRootProperties(b.root, func() {
				// Recheck after admission in case the first observation ran
				// before the server subscribed us to property changes.
				notify(windows)
				notify(focus)
			}, func(property xproto.Atom) {
				switch property {
				case b.atomNetClientList:
					notify(windows)
				case b.atomNetActiveWindow:
					notify(focus)
				}
			})
		}()
	})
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
		if b.titleReader != nil {
			_ = b.titleReader.Close()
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
	if b.activeTitleOnly {
		return []string{"active-title"}
	}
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
//
//nolint:gocyclo // Coordinate validation, geometry observation and mutation retain the ordered X11 window request boundary.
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
	geometry := b.conn.GetGeometry(xproto.Drawable(win))
	var supported x11.GetPropertyCookie
	if b.atomNetSupported != 0 && b.atomNetMoveResize != 0 {
		supported = b.conn.GetProperty(false, b.root, b.atomNetSupported, xproto.AtomAtom, 0, 1024)
	}
	if geo, readErr := geometry.Reply(); readErr == nil && geo != nil {
		if supported != nil && hasWindowManagerHint(supported, b.atomNetMoveResize) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return b.moveManagedWindow(ctx, win, x, y)
		}
		// The ConfigureWindow fallback uses the client position.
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

func hasWindowManagerHint(cookie x11.GetPropertyCookie, hint xproto.Atom) bool {
	rep, err := cookie.Reply()
	if err != nil || rep == nil || rep.Type != xproto.AtomAtom || rep.Format != 32 ||
		rep.BytesAfter != 0 || len(rep.Value)%4 != 0 {
		return false
	}
	for offset := 0; offset < len(rep.Value); offset += 4 {
		if xproto.Atom(binary.LittleEndian.Uint32(rep.Value[offset:])) == hint {
			return true
		}
	}
	return false
}

func (b *X11Backend) moveManagedWindow(ctx context.Context, win xproto.Window, x, y int) error {
	// Select NorthWest gravity, supply x and y, and identify the sender as a pager.
	const flags = uint32(xproto.GravityNorthWest) | 1<<8 | 1<<9 | 2<<12
	message := xproto.ClientMessageEvent{
		Format: 32,
		Window: win,
		Type:   b.atomNetMoveResize,
		Data:   xproto.ClientMessageDataUnionData32New([]uint32{flags, uint32(x), uint32(y), 0, 0}),
	}
	return x11MutationResult(ctx, "move", b.conn.SendEventChecked(false, b.root,
		xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify, string(message.Bytes())).Check())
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
	deleteCookie := b.conn.InternAtom(false, uint16(len(wmDeleteWindow)), wmDeleteWindow)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: close canceled: %w", ctxErr)
	}
	protocolsCookie := b.conn.InternAtom(false, uint16(len(wmProtocols)), wmProtocols)
	delAtom, err := deleteCookie.Reply()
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
	protoAtom, err := protocolsCookie.Reply()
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

type x11WindowDetail uint8

const (
	x11WindowFull x11WindowDetail = iota
	x11WindowIdentity
	x11WindowFocusIdentity
	x11WindowGeometry
	x11WindowMetadata
)

// GeometryInfoByID reads client identity, caption and frame geometry.
func (b *X11Backend) GeometryInfoByID(ctx context.Context, id string) (Info, error) {
	return b.infoByID(ctx, id, x11WindowGeometry)
}

// InfoByID returns fresh information for the window identified by id.
func (b *X11Backend) InfoByID(ctx context.Context, id string) (Info, error) {
	return b.infoByID(ctx, id, x11WindowFull)
}

// IdentityByID reads current client membership and identity for stable handles.
// The returned Info contains only native ID, PID, application ID and class.
func (b *X11Backend) IdentityByID(ctx context.Context, id string) (Info, error) {
	return b.infoByID(ctx, id, x11WindowIdentity)
}

// FocusIdentityByID reads client membership, stable identity, and root focus.
func (b *X11Backend) FocusIdentityByID(ctx context.Context, id string) (Info, error) {
	return b.infoByID(ctx, id, x11WindowFocusIdentity)
}

func (b *X11Backend) windowIdentity(id xproto.Window) Info {
	return b.requestWindowIdentity(id).read(id)
}

type x11IdentityRequest struct {
	pid, class x11.GetPropertyCookie
}

func (b *X11Backend) requestWindowIdentity(id xproto.Window) x11IdentityRequest {
	return x11IdentityRequest{
		pid:   b.conn.GetProperty(false, id, b.atomNetWMPID, xproto.AtomCardinal, 0, 1),
		class: b.conn.GetProperty(false, id, xproto.AtomWmClass, xproto.AtomString, 0, 1024),
	}
}

func (r x11IdentityRequest) read(id xproto.Window) Info {
	appID, class := readWindowClass(r.class)
	return Info{
		ID:       uint64(id),
		NativeID: strconv.FormatUint(uint64(id), 10),
		AppID:    appID,
		Class:    class,
		PID:      readWindowPID(r.pid),
	}
}

// CheckClientID checks the same EWMH membership as InfoByID without reading
// window metadata. It returns ErrWindowNotFound for an absent client.
func (b *X11Backend) CheckClientID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: info canceled: %w", err)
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
	found, _, _, err := b.containsClientWindow(ctx, win, nil)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: info canceled: %w", ctxErr)
	}
	if err == nil && !found {
		return ErrWindowNotFound
	}
	return err
}

//nolint:gocyclo // Client-list pagination, native identity, active state and geometry snapshots are resolved in one query.
func (b *X11Backend) infoByID(ctx context.Context, id string, detail x11WindowDetail) (Info, error) {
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
	var first x11.GetPropertyCookie
	var focus x11.GetPropertyCookie
	var identity x11IdentityRequest
	var snapshot x11WindowInfoRequest
	if conn, ok := b.conn.(*x11.XgbConnection); ok &&
		(detail == x11WindowIdentity || detail == x11WindowFocusIdentity || detail == x11WindowFull) {
		if ctxErr1500 := ctx.Err(); ctxErr1500 != nil {
			return Info{}, fmt.Errorf("window/x11: info canceled: %w", ctxErr1500)
		}
		reads := [...]xproto.PropertyRead{
			{Window: b.root, Property: b.atomNetClientList, Type: xproto.AtomWindow, Length: 1024},
			{Window: win, Property: b.atomNetWMPID, Type: xproto.AtomCardinal, Length: 1},
			{Window: win, Property: xproto.AtomWmClass, Type: xproto.AtomString, Length: 1024},
			{Window: b.root, Property: b.atomNetActiveWindow, Type: xproto.AtomWindow, Length: 1},
			{Window: win, Property: b.atomNetWMState, Type: xproto.AtomAtom, Length: 64},
			{Window: win, Property: b.atomNetWMName, Type: b.atomUTF8String, Length: 1024},
		}
		var replies [len(reads)]x11.GetPropertyCookie
		count := len(reads)
		switch detail {
		case x11WindowIdentity:
			count = 3
		case x11WindowFocusIdentity:
			count = 4
		}
		conn.GetProperties(reads[:count], replies[:count])
		first = replies[0]
		identity = x11IdentityRequest{pid: replies[1], class: replies[2]}
		if detail != x11WindowIdentity {
			focus = replies[3]
		}
		if detail == x11WindowFull {
			snapshot = x11WindowInfoRequest{
				geometry: b.conn.GetGeometry(xproto.Drawable(win)),
				pid:      replies[1], class: replies[2], state: replies[4], title: replies[5],
			}
		}
	}
	found, present, singlePage, err := b.containsClientWindow(ctx, win, first)
	if err != nil {
		return Info{}, err
	}
	if present {
		var activeWindow xproto.Window
		if detail == x11WindowFull || detail == x11WindowFocusIdentity {
			// Preserve the active-window read even for an empty present list.
			if singlePage && focus != nil {
				activeWindow, _ = readActiveWindow(focus)
			} else {
				activeWindow, _ = b.activeWindow()
			}
		}
		if found {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Info{}, fmt.Errorf("window/x11: iterate canceled: %w", ctxErr)
			}
			var info Info
			switch {
			case detail == x11WindowIdentity || detail == x11WindowFocusIdentity:
				if singlePage && first != nil {
					info = identity.read(win)
				} else {
					info = b.windowIdentity(win)
				}
				info.Active = win == activeWindow
			case singlePage && snapshot.geometry != nil:
				info = b.readWindowInfo(win, activeWindow, snapshot, nil)
			default:
				info = b.windowInfo(win, activeWindow, true, detail == x11WindowFull, nil)
			}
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
