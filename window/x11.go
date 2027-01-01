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
	"sync/atomic"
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
	atomNetWMDesktop            xproto.Atom
	atomNetCurrentDesktop       xproto.Atom
	atomNetNumberOfDesktops     xproto.Atom
	atomNetDesktopNames         xproto.Atom
	atomNetSupportingWMCheck    xproto.Atom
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
	closeAtoms                  atomic.Pointer[x11CloseAtoms]
	activeTitleOnly             bool
	geometryOnly                bool
	inlineGeometry              bool
	singleChange                bool
	atomChangeState             atomic.Uint32
	title                       *x11ActiveTitle
	rootChangesOnce             sync.Once
	clientListVersion           atomic.Pointer[xgb.PropertyVersion]
	inlineMovePolicy            atomic.Uint64 // positive policy, encoded as root generation + 1
	cachedClientMembership      atomic.Pointer[x11CachedClientMembership]
	windowChanges               <-chan struct{}
	focusChanges                <-chan struct{}
	clientListWasUnset          atomic.Bool // predicts which requests to send, never supplies membership
	activationOnly              bool

	// lifecycleMu protects closed, active, and activeDone. It is never held
	// while an X11 operation or connection close runs.
	lifecycleMu sync.Mutex
	closed      bool
	active      int
	activeDone  chan struct{}
	closeOnce   sync.Once
}

type x11ActiveTitle struct {
	reader  *xgb.SerialReader
	gate    chan struct{}
	request xproto.SerialPropertyRequest
}

type x11CachedClientMembership struct {
	// Positive results from complete checked lists. Current requests still
	// acquire fresh identity data and fence the property generation.
	windows [8]xproto.Window
	members []xproto.Window
	version uint64
	next    int
}

type x11ClientMembership struct {
	found, present, singlePage, dense bool
}

type x11ReceivedGeometry struct {
	reply *xproto.GetGeometryReply
}

func (g x11ReceivedGeometry) Reply() (*xproto.GetGeometryReply, error) {
	return g.reply, nil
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
		singleChange:    contextutil.X11GeometryChange(ctx),
		activationOnly:  contextutil.X11ActivationStartup(ctx),
	}
	b.inlineGeometry = b.singleChange || contextutil.X11GeometryScript(ctx)
	if b.activeTitleOnly && displayName != "" {
		reader, err := openX11ActiveTitle(ctx, displayName)
		if err == nil {
			return reader, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	open := x11.OpenWithSetup
	if b.activationOnly {
		open = x11.OpenReplyOnlyRootWithSetup
	}
	if b.inlineGeometry {
		open = x11.OpenInlineRootWithSetup
	}
	conn, err := open(ctx, displayName, b.initialize)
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
	var atoms [3]xproto.Atom
	err = xproto.InternAtomsSerial(setup, reader, []string{"_NET_ACTIVE_WINDOW", "_NET_WM_NAME", "UTF8_STRING"}, atoms[:])
	if err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("window/x11: initialize title atoms: %w", err)
	}
	return &X11Backend{
		root: xproto.Window(reader.RootWindow()), atomNetActiveWindow: atoms[0],
		atomNetWMName: atoms[1], atomUTF8String: atoms[2],
		activeTitleOnly: true, title: &x11ActiveTitle{reader: reader, gate: make(chan struct{}, 1)},
	}, nil
}

func (b *X11Backend) initialize(conn *x11.XgbConnection) error {
	screen, ok := conn.DefaultRootGeometry()
	if !ok {
		return errors.New("missing default screen")
	}
	b.root = screen.Root
	if b.activationOnly {
		// Verified ID activation reads membership, PID, WM_CLASS, desktop and focus.
		// WM_CLASS is a predefined atom.
		changes, err := conn.ActivationAtoms(b.root, &b.atomNetClientList, &b.atomNetWMPID, &b.atomNetActiveWindow, &b.atomNetWMDesktop, &b.atomNetCurrentDesktop)
		if err != nil {
			return err
		}
		b.focusChanges = changes
		return nil
	}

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
		{"_NET_SUPPORTED", &b.atomNetSupported},
		{"_NET_MOVERESIZE_WINDOW", &b.atomNetMoveResize},
		{"_NET_WM_STATE", &b.atomNetWMState},
		{"_NET_WM_STATE_HIDDEN", &b.atomNetWMStateHidden},
		{"_NET_WM_STATE_MAXIMIZED_VERT", &b.atomNetWMStateMaximizedVert},
		{"_NET_WM_STATE_MAXIMIZED_HORZ", &b.atomNetWMStateMaximizedHorz},
		{"_NET_WM_STATE_FULLSCREEN", &b.atomNetWMStateFullscreen},
		{"_NET_WM_DESKTOP", &b.atomNetWMDesktop},
		{"_NET_CURRENT_DESKTOP", &b.atomNetCurrentDesktop},
		{"_NET_NUMBER_OF_DESKTOPS", &b.atomNetNumberOfDesktops},
		{"_NET_DESKTOP_NAMES", &b.atomNetDesktopNames},
		{"_NET_SUPPORTING_WM_CHECK", &b.atomNetSupportingWMCheck},
	}
	requested := atoms[:]
	switch {
	case b.activeTitleOnly:
		requested = atoms[:3]
	case b.geometryOnly:
		// Frame and identity reads use only the six atoms after the
		// active-window atom. They do not read focus or state.
		requested = atoms[1:7]
	case b.inlineGeometry:
		// A single change or fully classified absolute geometry script
		// needs only membership, decoration, PID and managed movement policy.
		requested = atoms[3:9]
	}
	var names [len(atoms)]string
	var replies [len(atoms)]xproto.Atom
	for i, atom := range requested {
		names[i] = atom.name
	}
	if err := conn.InternAtoms(names[:len(requested)], replies[:len(requested)]); err != nil {
		return err
	}
	for i, atom := range requested {
		*atom.dest = replies[i]
	}
	return nil
}

func (b *X11Backend) activeWindow() (xproto.Window, error) {
	return readActiveWindow(b.requestActiveWindow())
}

func (b *X11Backend) requestActiveWindow() x11.GetPropertyCookie {
	return b.conn.GetProperty(false, b.root, b.atomNetActiveWindow, xproto.AtomWindow, 0, x11.ActiveWindowWords)
}

func readActiveWindow(cookie x11.GetPropertyCookie) (xproto.Window, error) {
	rep, err := cookie.Reply()
	if err != nil {
		return 0, err
	}
	id, _ := x11.ActiveWindow(rep)
	return id, nil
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
	return decodeX11Latin1(rep.Value, false)
}

func readWindowPID(cookie x11.GetPropertyCookie) int32 {
	rep, err := cookie.Reply()
	if err != nil {
		return 0
	}
	return decodeWindowPID(rep)
}

func decodeWindowPID(rep *xproto.GetPropertyReply) int32 {
	if rep == nil || rep.Format != 32 || rep.BytesAfter != 0 || len(rep.Value) != 4 {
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
	if err != nil {
		return "", ""
	}
	return decodeWindowClass(rep)
}

func decodeWindowClass(rep *xproto.GetPropertyReply) (string, string) {
	if rep == nil || rep.Format != 8 || rep.BytesAfter != 0 || len(rep.Value) < 2 || rep.Value[len(rep.Value)-1] != 0 {
		return "", ""
	}
	value := rep.Value[:len(rep.Value)-1]
	separator := bytes.IndexByte(value, 0)
	if separator < 0 || bytes.IndexByte(value[separator+1:], 0) >= 0 {
		return "", ""
	}
	// ICCCM WM_CLASS is precisely two NUL-terminated Latin-1 strings:
	// res_name and res_class.
	// Keep compact ASCII pairs in one owned string. Larger properties
	// keep independent storage so one field cannot retain the other.
	if len(value) <= 128 && slices.IndexFunc(value, func(b byte) bool { return b >= utf8.RuneSelf }) < 0 {
		text := string(value)
		return strings.TrimSpace(text[:separator]), strings.TrimSpace(text[separator+1:])
	}
	return decodeX11Latin1(value[:separator], true), decodeX11Latin1(value[separator+1:], true)
}

func decodeX11Latin1(data []byte, trimSpace bool) string {
	for i, value := range data {
		if value >= utf8.RuneSelf {
			var text strings.Builder
			size := len(data) + 1
			for _, suffix := range data[i+1:] {
				if suffix >= utf8.RuneSelf {
					size++
				}
			}
			text.Grow(size)
			_, _ = text.Write(data[:i])
			for _, value := range data[i:] {
				_, _ = text.WriteRune(rune(value))
			}
			if trimSpace {
				return strings.TrimSpace(text.String())
			}
			return text.String()
		}
	}
	if trimSpace {
		data = bytes.TrimSpace(data)
	}
	return string(data)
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
	return windowDecorationEnabled(cookie.Reply())
}

func windowDecorationEnabled(rep *xproto.GetPropertyReply, err error) bool {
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

type x11GeometryEvidence struct {
	root, frame               bool
	frameBounds, clientBounds Geometry
}

func (b *X11Backend) windowGeometryWithSource(win xproto.Window) (int, int, int, int, x11GeometryEvidence) {
	return b.readWindowGeometry(win, b.conn.GetGeometry(xproto.Drawable(win)))
}

func (b *X11Backend) readWindowGeometry(win xproto.Window, cookie x11.GetGeometryCookie) (int, int, int, int, x11GeometryEvidence) {
	translation := b.conn.TranslateCoordinates(win, b.root, 0, 0)
	decoration := b.requestDecoration(win)
	return b.readWindowGeometryReplies(win, cookie, translation, decoration, nil)
}

func (b *X11Backend) readWindowGeometryReplies(win xproto.Window, cookie x11.GetGeometryCookie, translation x11.TranslateCoordinatesCookie, decoration, extents x11.GetPropertyCookie) (int, int, int, int, x11GeometryEvidence) {
	geo, err := cookie.Reply()
	if err != nil || geo == nil {
		return 0, 0, 0, 0, x11GeometryEvidence{}
	}

	trans, err := translation.Reply()
	if err != nil || trans == nil {
		return int(geo.X), int(geo.Y), int(geo.Width), int(geo.Height), x11GeometryEvidence{}
	}

	decorated := readWindowHasDecoration(decoration)
	if extents == nil && (decorated || trans.SameScreen) {
		extents = b.requestWindowFrameExtents(win)
	}
	x, y, w, h := int(trans.DstX), int(trans.DstY), int(geo.Width), int(geo.Height)
	evidence := x11GeometryEvidence{root: trans.SameScreen, frame: trans.SameScreen && !decorated}
	if trans.SameScreen {
		evidence.clientBounds = observedGeometry(float64(x), float64(y), float64(w), float64(h))
	}
	if extents != nil {
		left, right, top, bottom, established := readWindowFrameExtents(extents, w, h)
		if trans.SameScreen && established {
			evidence.frameBounds = observedGeometry(float64(x-left), float64(y-top), float64(w+left+right), float64(h+top+bottom))
		}
		if decorated {
			x, y, w, h = x-left, y-top, w+left+right, h+top+bottom
			evidence.frame = trans.SameScreen && established
		}
	}
	return x, y, w, h, evidence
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
	left, right, top, bottom, _ = readWindowFrameExtents(b.requestWindowFrameExtents(win), width, height)
	return
}

func (b *X11Backend) requestWindowFrameExtents(win xproto.Window) x11.GetPropertyCookie {
	return b.conn.GetProperty(false, win, b.atomNetFrameExtent, xproto.AtomCardinal, 0, 4)
}

func readWindowFrameExtents(cookie x11.GetPropertyCookie, width, height int) (left, right, top, bottom int, established bool) {
	reply, err := cookie.Reply()
	return decodeWindowFrameExtents(reply, err, width, height)
}

func decodeWindowFrameExtents(reply *xproto.GetPropertyReply, err error, width, height int) (left, right, top, bottom int, established bool) {
	if err != nil || reply == nil || reply.Format != 32 || reply.BytesAfter != 0 || len(reply.Value) != 16 {
		return 0, 0, 0, 0, false
	}
	l := binary.LittleEndian.Uint32(reply.Value[0:4])
	r := binary.LittleEndian.Uint32(reply.Value[4:8])
	t := binary.LittleEndian.Uint32(reply.Value[8:12])
	d := binary.LittleEndian.Uint32(reply.Value[12:16])
	// Reject extents which cannot be represented in X11 geometry.
	if uint64(width)+uint64(l)+uint64(r) > uint64(MaxDimension) ||
		uint64(height)+uint64(t)+uint64(d) > uint64(MaxDimension) {
		return 0, 0, 0, 0, false
	}
	return int(l), int(r), int(t), int(d), reply.Type == xproto.AtomCardinal
}

// RootGeometryByID returns the window rectangle only when X11 has attested
// the translation into root coordinates. It never returns parent coordinates.
func (b *X11Backend) RootGeometryByID(ctx context.Context, id string) (image.Rectangle, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return image.Rectangle{}, err
	}
	if err := b.beginOperation(); err != nil {
		return image.Rectangle{}, err
	}
	defer b.endOperation()
	win, err := x11WindowID(id)
	if err != nil {
		return image.Rectangle{}, err
	}
	x, y, w, h, evidence := b.windowGeometryWithSource(win)
	if err := ctx.Err(); err != nil {
		return image.Rectangle{}, err
	}
	if !evidence.root || w <= 0 || h <= 0 {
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
		if err := b.beginOperation(); err != nil {
			yield(Info{}, err)
			return
		}
		defer b.endOperation()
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

func (b *X11Backend) fullWindowProperties() [6]xproto.PropertyRead {
	return [6]xproto.PropertyRead{
		{Property: b.atomNetWMState, Type: xproto.AtomAtom, Length: 64},
		{Property: xproto.AtomWmClass, Type: xproto.AtomString, Length: 1024},
		{Property: b.atomNetWMName, Type: b.atomUTF8String, Length: 1024},
		{Property: b.atomNetWMPID, Type: xproto.AtomCardinal, Length: 1},
		{Property: b.atomMotifWMHints, Type: b.atomMotifWMHints, Length: 5},
		{Property: b.atomNetFrameExtent, Type: xproto.AtomCardinal, Length: 4},
	}
}

func (b *X11Backend) iterateFullWindowList(ctx context.Context, conn *x11.XgbConnection, ids []xproto.Window, active xproto.Window, yield func(Info, error) bool) {
	properties := b.fullWindowProperties()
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
				attributes: x11.NewXProtoGetWindowAttributesCookie(reply.Attributes),
				geometry:   reply.Geometry, translation: reply.Translation, state: reply.Properties[0],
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

func (b *X11Backend) requestFullWindowSnapshot(conn *x11.XgbConnection, win xproto.Window) (x11.GetPropertyCookie, x11.GetPropertyCookie, x11WindowInfoRequest) {
	rootReads := [...]xproto.PropertyRead{
		{Property: b.atomNetClientList, Type: xproto.AtomWindow, Length: 1024},
		{Property: b.atomNetActiveWindow, Type: xproto.AtomWindow, Length: x11.ActiveWindowWords},
	}
	rootReplies, reply := conn.ReadWindowSnapshot(b.root, rootReads, xproto.WindowRead{Window: win, Properties: b.fullWindowProperties()})
	return rootReplies[0], rootReplies[1], x11WindowInfoRequest{
		attributes: x11.NewXProtoGetWindowAttributesCookie(reply.Attributes),
		geometry:   reply.Geometry, translation: reply.Translation, state: reply.Properties[0],
		class: reply.Properties[1], title: reply.Properties[2], pid: reply.Properties[3],
		decoration: reply.Properties[4], extents: reply.Properties[5],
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
	var attributes [len(requests)]xproto.GetWindowAttributesCookie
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
			conn.ReadWindowAttributes(group, attributes[:len(group)])
			for i := range group {
				base := i * 4
				requests[i] = x11WindowInfoRequest{state: cookies[base], class: cookies[base+1], title: cookies[base+2], pid: cookies[base+3], attributes: x11.NewXProtoGetWindowAttributesCookie(attributes[i])}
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

// A checked mutation can reuse its prefetched identity when the complete
// membership list fits in the first reply. Request up to 8 KiB there;
// ordinary inventory and subsequent pages retain the standard chunk size.
const checkedClientListFirstPage = 2048
const denseClientListBytes = 4096

// Bound the extra storage retained by a serial script for a validated paginated list.
const maxCachedClientWindows = 4096

// Membership is requested together with the target's identity. A private
// change needs two separate snapshots and cannot amortize a paginated
// read across operations. Allow up to 16 KiB for each of these replies.
func (b *X11Backend) identityPageLength() uint32 {
	if b.singleChange {
		return 4096
	}
	return checkedClientListFirstPage
}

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
	present, err := b.visitClientList(ctx, first, nil, func(page []byte, _ uint32) {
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
		present, err = b.scanRootClients(ctx, nil, func(child xproto.Window) {
			ids = append(ids, child)
		})
		if err != nil {
			return nil, 0, false, err
		}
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

// containsClientWindow checks every page and can retain a complete bounded list.
// Single-page membership allows the caller to use a prefetched identity.
//
//nolint:gocyclo // Membership checking preserves the ordered EWMH, cached and root-tree evidence paths.
func (b *X11Backend) containsClientWindow(ctx context.Context, target xproto.Window, first x11.GetPropertyCookie, inlinePage *xproto.CompletedProperty, members *[]xproto.Window) (x11ClientMembership, error) {
	var tree x11.QueryTreeCookie
	var attributes xproto.GetWindowAttributesCookie
	conn, native := b.conn.(*x11.XgbConnection)
	if native && first == nil && inlinePage == nil && b.clientListWasUnset.Load() {
		if err := ctx.Err(); err != nil {
			return x11ClientMembership{}, fmt.Errorf("window/x11: iterate canceled: %w", err)
		}
		property, fallback, targetAttributes := conn.ReadRootMembership(b.root, target, b.atomNetClientList, checkedClientListFirstPage)
		first, tree, attributes = property, fallback, targetAttributes
	}
	pages := 0
	var membership x11ClientMembership
	present, err := b.visitClientList(ctx, first, inlinePage, func(page []byte, remaining uint32) {
		pages++
		membership.dense = membership.dense || len(page) > denseClientListBytes
		if members != nil {
			small := remaining == 0 && len(page) >= 4*8 && len(page) <= 4*64
			boundedPagination := membership.dense && remaining != 0 && len(page)+int(remaining) <= 4*maxCachedClientWindows
			if pages == 1 && (small || boundedPagination) {
				*members = make([]xproto.Window, 0, (len(page)+int(remaining))/4)
			}
			if *members != nil {
				for offset := 0; offset < len(page); offset += 4 {
					*members = append(*members, xproto.Window(binary.LittleEndian.Uint32(page[offset:])))
				}
			}
		}
		for !membership.found && len(page) != 0 {
			membership.found = xproto.Window(binary.LittleEndian.Uint32(page)) == target
			page = page[4:]
		}
	})
	if err != nil {
		return x11ClientMembership{}, err
	}
	if b.clientListWasUnset.Load() == present {
		b.clientListWasUnset.Store(!present)
	}
	if !present {
		if native {
			found, membershipErr := b.containsRootClient(ctx, conn, target, tree, attributes)
			return x11ClientMembership{found: found, present: found}, membershipErr
		}
		present, err = b.scanRootClients(ctx, nil, func(child xproto.Window) {
			membership.found = membership.found || child == target
		})
		return x11ClientMembership{found: membership.found && err == nil, present: present}, err
	}
	membership.present, membership.singlePage = true, pages == 1
	return membership, nil
}

// Exact lookup needs the selected root child's eligibility. Inventory still
// inspects every child in stacking order.
func (b *X11Backend) containsRootClient(ctx context.Context, conn *x11.XgbConnection, target xproto.Window, tree x11.QueryTreeCookie, attributes xproto.GetWindowAttributesCookie) (bool, error) {
	if tree == nil {
		tree = b.conn.QueryTree(b.root)
	}
	root, err := tree.Reply()
	if err != nil {
		return false, err
	}
	if root == nil || len(root.Children) > maxClientWindows {
		return false, fmt.Errorf("window/x11: invalid root window tree")
	}
	if cancelErr := ctx.Err(); cancelErr != nil {
		return false, cancelErr
	}
	if !slices.Contains(root.Children, target) {
		return false, nil
	}
	if attributes.Cookie == nil {
		var cookies [1]xproto.GetWindowAttributesCookie
		conn.ReadWindowAttributes([]xproto.Window{target}, cookies[:])
		attributes = cookies[0]
	}
	eligible, err := attributes.IsMappedClient()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	var gone xproto.WindowError
	if errors.As(err, &gone) {
		return false, nil
	}
	return eligible, err
}

// visitClientList validates every page of a present EWMH client list. An unset
// property is reported separately so callers can use the same root fallback.
// Callers must hold an operation admission while reading the snapshot.
//
//nolint:gocyclo // Protocol pagination retains every malformed-input and cancellation check.
func (b *X11Backend) visitClientList(ctx context.Context, first x11.GetPropertyCookie, inlinePage *xproto.CompletedProperty, visit func([]byte, uint32)) (bool, error) {
	// GetProperty length and offset are 4-byte units. A window manager
	// may expose more than the initial chunk; BytesAfter must be consumed
	// before returning a complete snapshot to callers.
	var offset uint32
	var priorBytesAfter uint32
	for {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("window/x11: iterate canceled: %w", err)
		}
		var rep *xproto.GetPropertyReply
		var err error
		switch {
		case offset == 0 && inlinePage != nil:
			rep, err = inlinePage.Reply()
		case offset == 0 && first != nil:
			rep, err = first.Reply()
		default:
			rep, err = b.readClientPage(offset)
		}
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
		visit(rep.Value, rep.BytesAfter)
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

// Continue private snapshots with the same bounded page size and reader.
// visitClientList still validates the offset and every remaining byte count.
func (b *X11Backend) readClientPage(offset uint32) (*xproto.GetPropertyReply, error) {
	if conn, ok := b.conn.(*x11.XgbConnection); ok && b.singleChange && offset != 0 {
		read := xproto.PropertyRead{Window: b.root, Property: b.atomNetClientList, Type: xproto.AtomWindow, Length: b.identityPageLength()}
		return conn.ReadPropertyPage(read, offset)
	}
	return b.requestClientList(offset).Reply()
}

// Non-reparenting compositors can publish focus without an EWMH client list.
// Inspect direct, mapped client windows only. Keep inactive clients in the
// snapshot so a focus change cannot be mistaken for a closed dialog.
//
//nolint:gocyclo // Tree traversal preserves bounded request batches, cancellation and completeness.
func (b *X11Backend) scanRootClients(ctx context.Context, request x11.QueryTreeCookie, visit func(xproto.Window)) (bool, error) {
	if request == nil {
		request = b.conn.QueryTree(b.root)
	}
	tree, err := request.Reply()
	if err != nil {
		return false, err
	}
	if tree == nil || len(tree.Children) > maxClientWindows {
		return false, fmt.Errorf("window/x11: invalid root window tree")
	}
	var present bool
	conn, native := b.conn.(*x11.XgbConnection)
	var requests [xproto.WindowAttributesBatchLimit]xproto.GetWindowAttributesCookie
	groupSize := 1
	if native {
		groupSize = len(requests)
	}
	for group := range slices.Chunk(tree.Children, groupSize) {
		batch := len(group) > 1
		if batch {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			conn.ReadWindowAttributes(group, requests[:len(group)])
		}
		for i, child := range group {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			var eligible bool
			var err error
			if batch {
				eligible, err = requests[i].IsMappedClient()
			} else {
				attrs, readErr := b.conn.GetWindowAttributes(child).Reply()
				err = readErr
				if err == nil && attrs == nil {
					return false, fmt.Errorf("window/x11: missing client window attributes")
				}
				if attrs != nil {
					eligible = attrs.Class == xproto.WindowClassInputOutput && !attrs.OverrideRedirect && attrs.MapState == xproto.MapStateViewable
				}
			}
			var gone xproto.WindowError
			if errors.As(err, &gone) {
				continue
			}
			if err != nil {
				return false, err
			}
			if eligible {
				present = true
				visit(child)
			}
		}
	}
	return present, nil
}

func (b *X11Backend) windowInfo(id, activeWindow xproto.Window, includeGeometry, includeState bool, knownTitle *string) Info {
	request := b.requestWindowInfo(id, includeGeometry, includeState, knownTitle == nil)
	return b.readWindowInfo(id, activeWindow, request, knownTitle)
}

type x11WindowInfoRequest struct {
	attributes               x11.GetWindowAttributesCookie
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
		request.attributes = b.conn.GetWindowAttributes(id)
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
	var evidence x11GeometryEvidence
	if request.translation != nil {
		x, y, w, h, evidence = b.readWindowGeometryReplies(id, request.geometry, request.translation, request.decoration, request.extents)
	} else if request.geometry != nil {
		x, y, w, h, evidence = b.readWindowGeometry(id, request.geometry)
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
	var units string
	if evidence.clientBounds.Available() {
		units = "pixels"
	}
	return Info{
		CoordinateUnits: units,
		FrameGeometry:   evidence.frameBounds,
		ClientGeometry:  evidence.clientBounds,
		ID:              uint64(id),
		NativeID:        strconv.FormatUint(uint64(id), 10),
		Title:           title,
		AppID:           appID,
		Class:           class,
		PID:             readWindowPID(request.pid),
		X:               x,
		Y:               y,
		W:               w,
		H:               h,
		Minimized:       minimized,
		Maximized:       maximized,
		Fullscreen:      fullscreen,
		Active:          id == activeWindow,
		Visibility:      readX11WindowVisibility(request.attributes),

		inexactFrameX:    request.geometry != nil && !evidence.frame,
		inexactFrameY:    request.geometry != nil && !evidence.frame,
		inexactFrameSize: request.geometry != nil && !evidence.frame,
	}
}

func readX11WindowVisibility(cookie x11.GetWindowAttributesCookie) string {
	if cookie == nil {
		return ""
	}
	attributes, err := cookie.Reply()
	if err != nil || attributes == nil {
		return ""
	}
	switch attributes.MapState {
	case xproto.MapStateViewable:
		return "visible"
	case xproto.MapStateUnmapped, xproto.MapStateUnviewable:
		return "hidden"
	default:
		return ""
	}
}

const x11ManagerMask = xproto.EventMaskSubstructureRedirect | xproto.EventMaskSubstructureNotify

func (b *X11Backend) setWMState(win xproto.Window, action uint32, atoms ...xproto.Atom) error {
	var data [5]uint32
	data[0] = action
	for i := 0; i < len(atoms) && i < 3; i++ {
		data[i+1] = uint32(atoms[i])
	}
	data[4] = 1
	return b.conn.SendClientMessage32(b.root, win, x11ManagerMask, b.atomNetWMState, data)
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
	if err := b.beginOperation(); err != nil {
		return "", err
	}
	defer b.endOperation()
	if b.title != nil {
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
	case b.title.gate <- struct{}{}:
		defer func() { <-b.title.gate }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	replies := b.title.reader.BeginPayloads(ctx)
	defer replies.Finish()
	rep, err := b.title.request.Read(ctx, replies, b.root, b.atomNetActiveWindow, xproto.AtomWindow, x11.ActiveWindowWords)
	if err != nil {
		return "", fmt.Errorf("window/x11: get _NET_ACTIVE_WINDOW: %w", err)
	}
	id, _ := x11.ActiveWindow(&rep)
	if id == 0 {
		return "", ctx.Err()
	}
	rep, err = b.title.request.Read(ctx, replies, id, b.atomNetWMName, b.atomUTF8String, 1024)
	title := decodeTitle(&rep, err, true)
	if title == "" && ctx.Err() == nil {
		rep, err = b.title.request.Read(ctx, replies, id, xproto.AtomWmName, xproto.AtomString, 1024)
		title = decodeTitle(&rep, err, false)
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
	if b.activationOnly {
		return
	}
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
			version := conn.TrackProperties(b.root, b.atomNetClientList)
			conn.WatchRootProperties(b.root, func() {
				b.clientListVersion.Store(version)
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
		if b.active != 0 {
			b.activeDone = make(chan struct{})
		}
		activeDone := b.activeDone
		conn := b.conn
		b.lifecycleMu.Unlock()

		// Close the connection before waiting so blocked X11 replies can
		// return and release their admission.
		if direct, ok := conn.(*x11.XgbConnection); ok && b.singleChange {
			// A private move or resize waits for its own checked
			// reply. No buffered writes need a second server round trip.
			direct.Abort()
		} else if conn != nil {
			conn.Close()
		}
		if b.title != nil {
			_ = b.title.reader.Close()
		}
		if activeDone != nil {
			<-activeDone
		}
	})
	return nil
}

func (b *X11Backend) beginOperation() error {
	if b == nil {
		return fmt.Errorf("window/x11: backend is nil")
	}

	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	if b.closed {
		return fmt.Errorf("window/x11: backend is closed: %w", net.ErrClosed)
	}
	b.active++
	return nil
}

func (b *X11Backend) endOperation() {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.active--
	if b.active == 0 && b.activeDone != nil {
		close(b.activeDone)
		b.activeDone = nil
	}
}

func (b *X11Backend) interruptInlineOperation(ctx context.Context) func() bool {
	conn, ok := b.conn.(*x11.XgbConnection)
	if !ok {
		return func() bool { return false }
	}
	if contextutil.BindSerialOperationAbort(ctx, conn) {
		return func() bool { return true }
	}
	return context.AfterFunc(ctx, conn.Abort)
}

// Sync waits for the X server to process earlier requests on this connection.
func (b *X11Backend) Sync(ctx context.Context) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: sync canceled: %w", err)
	}
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
	err := b.conn.SyncContext(ctx)
	// A transport round trip can complete after the caller withdrew the
	// request. Do not acknowledge a canceled synchronization as success.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: sync canceled: %w", ctxErr)
	}
	if err != nil {
		return fmt.Errorf("window/x11: sync: %w", err)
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
		"unfullscreen",
		"restore",
		"sync",
		"list-desktops",
		"switch-desktop",
		"set-window-desktop",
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
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	// Openbox can ignore activation on a different desktop. Ask to visit
	// the window's desktop first, leaving sticky windows on the current one.
	if err := b.visitWindowDesktop(ctx, win); err != nil {
		return err
	}
	// Like our managed moves, this is an explicit desktop utility request.
	// KWin may reject a request attributed to an unfocused application.
	data := [5]uint32{2, uint32(xproto.TimeCurrentTime)}
	return x11MutationResult(ctx, "activate", b.conn.SendClientMessage32(b.root, win, x11ManagerMask, b.atomNetActiveWindow, data))
}

func (b *X11Backend) visitWindowDesktop(ctx context.Context, win xproto.Window) error {
	target := b.conn.GetProperty(false, win, b.atomNetWMDesktop, xproto.AtomCardinal, 0, 1)
	current := b.conn.GetProperty(false, b.root, b.atomNetCurrentDesktop, xproto.AtomCardinal, 0, 1)
	read := func(cookie x11.GetPropertyCookie) (uint32, bool) {
		r, err := cookie.Reply()
		if err != nil || r == nil || r.Type != xproto.AtomCardinal || r.Format != 32 || r.BytesAfter != 0 || len(r.Value) != 4 {
			return 0, false
		}
		return binary.LittleEndian.Uint32(r.Value), true
	}
	to, hasTarget := read(target)
	from, hasCurrent := read(current)
	if ctx.Err() != nil || !hasTarget || !hasCurrent || from == to || to == ^uint32(0) {
		return ctx.Err()
	}
	return x11MutationResult(ctx, "switch desktop", b.conn.SendClientMessage32(b.root, b.root, x11ManagerMask, b.atomNetCurrentDesktop, [5]uint32{to}))
}

// MoveByID positions the outer frame of the window identified by id when
// the window manager reports valid decoration extents.
func (b *X11Backend) MoveByID(ctx context.Context, id string, x, y int) error {
	return b.moveByID(ctx, id, x, y, nil)
}

// MoveWindowIf checks the current client identity before moving its frame.
func (b *X11Backend) MoveWindowIf(ctx context.Context, id string, x, y int, validate func(Info) error) error {
	return b.moveByID(ctx, id, x, y, validate)
}

//nolint:gocyclo // Coordinate validation, geometry observation and mutation retain the ordered X11 window request boundary.
func (b *X11Backend) moveByID(ctx context.Context, id string, x, y int, validate func(Info) error) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: move canceled: %w", err)
	}
	// ConfigureWindow serializes coordinates as signed 16-bit X11 positions.
	// Conversion to uint32 without bounds checks silently wraps oversized
	// host integers and can move windows somewhere the caller did not ask.
	if x < -32768 || x > 32767 || y < -32768 || y > 32767 {
		if validate != nil {
			info, err := b.IdentityByID(ctx, id)
			if err != nil {
				return err
			}
			if err := validate(info); err != nil {
				return err
			}
		}
		return fmt.Errorf("window/x11: position %d,%d exceeds signed X11 coordinate range", x, y)
	}
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
	if b.inlineGeometry {
		defer b.interruptInlineOperation(ctx)()
	}
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	var geometry x11.GetGeometryCookie
	var policy x11GeometryProperties
	var frame x11GeometryProperties
	readPolicy := b.atomNetSupported != 0 && b.atomNetMoveResize != 0
	var policyVersion *xgb.PropertyVersion
	var started uint64
	var cachedPolicy bool
	if readPolicy && b.inlineGeometry && validate != nil {
		b.trackInlineRootChanges()
		policyVersion = b.clientListVersion.Load()
		if policyVersion != nil {
			started = policyVersion.Current()
			cachedPolicy = started+1 != 0 && b.inlineMovePolicy.Load() == started+1
			readPolicy = !cachedPolicy
		}
	}
	if validate != nil {
		var reads []xproto.PropertyRead
		if readPolicy {
			reads = []xproto.PropertyRead{{Window: b.root, Property: b.atomNetSupported, Type: xproto.AtomAtom, Length: 1024}}
		}
		geometry, err = b.checkGeometryTarget(ctx, win, validate, reads, &policy)
		if err != nil {
			return err
		}
	}
	if geometry == nil {
		if conn, ok := b.conn.(*x11.XgbConnection); ok && b.clientListWasUnset.Load() {
			reads := [3]xproto.PropertyRead{
				{Window: win, Property: b.atomMotifWMHints, Type: b.atomMotifWMHints, Length: 5},
				{Window: win, Property: b.atomNetFrameExtent, Type: xproto.AtomCardinal, Length: 4},
				{Window: b.root, Property: b.atomNetSupported, Type: xproto.AtomAtom, Length: 1024},
			}
			count := 2
			if readPolicy {
				count++
			}
			var replies [len(reads)]x11.GetPropertyCookie
			geometry = conn.GetGeometryAndProperties(xproto.Drawable(win), reads[:count], replies[:count])
			frame.queued = [2]x11.GetPropertyCookie{replies[0], replies[1]}
			policy.queued[0] = replies[2]
		} else if ok && readPolicy {
			// Direct moves and paginated identity checks both need fresh
			// geometry and managed-move policy. Request them together.
			reads := [1]xproto.PropertyRead{{Window: b.root, Property: b.atomNetSupported, Type: xproto.AtomAtom, Length: 1024}}
			var replies [1]x11.GetPropertyCookie
			geometry = conn.GetGeometryAndProperties(xproto.Drawable(win), reads[:], replies[:])
			policy.queued[0] = replies[0]
		} else {
			geometry = b.conn.GetGeometry(xproto.Drawable(win))
			if readPolicy {
				policy.queued[0] = b.conn.GetProperty(false, b.root, b.atomNetSupported, xproto.AtomAtom, 0, 1024)
			}
		}
	}
	if geo, readErr := geometry.Reply(); readErr == nil && geo != nil {
		// The checked geometry reply drains preceding root changes before
		// a cached positive policy can be used for this move.
		if cachedPolicy && policyVersion.Current() != started {
			cachedPolicy = false
			policy.queued[0] = b.conn.GetProperty(false, b.root, b.atomNetSupported, xproto.AtomAtom, 0, 1024)
		}
		if cachedPolicy || policy.hasWindowManagerHint(b.atomNetMoveResize) {
			if !cachedPolicy && policyVersion != nil && policyVersion.Current() == started {
				b.inlineMovePolicy.Store(started + 1)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return b.moveManagedWindow(ctx, win, x, y)
		}
		// The ConfigureWindow fallback uses the client position.
		left, _, top, _ := b.geometryFrameExtents(win, geo, &frame)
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

//nolint:gocyclo // Geometry mutation admission couples checked replies, identity and membership evidence without extra protocol round trips.
func (b *X11Backend) checkGeometryTarget(ctx context.Context, win xproto.Window, validate func(Info) error, extra []xproto.PropertyRead, dst *x11GeometryProperties) (x11.GetGeometryCookie, error) {
	var first x11.GetPropertyCookie
	var geometry x11.GetGeometryCookie
	var identity x11IdentityRequest
	var completed [5]xproto.CompletedProperty
	var inline bool
	var inlinePage *xproto.CompletedProperty
	version := b.clientListVersion.Load()
	var started uint64
	if version != nil {
		started = version.Current()
	}
	if conn, ok := b.conn.(*x11.XgbConnection); ok && (len(extra) != 0 || b.inlineGeometry) && !b.clientListWasUnset.Load() {
		reads := [5]xproto.PropertyRead{
			{Window: b.root, Property: b.atomNetClientList, Type: xproto.AtomWindow, Length: b.identityPageLength()},
			{Window: win, Property: b.atomNetWMPID, Type: xproto.AtomCardinal, Length: 1},
			{Window: win, Property: xproto.AtomWmClass, Type: xproto.AtomString, Length: 1024},
		}
		var replies [len(reads)]x11.GetPropertyCookie
		count := 3 + copy(reads[3:], extra)
		var inlineGeometry xproto.CompletedGeometry
		if b.hasCachedClient(win, version, started) {
			inlineRead := conn.ReadInlineProperties(xproto.Drawable(win), reads[1:count], completed[:count-1], &inlineGeometry)
			var reply *xproto.GetGeometryReply
			var err error
			if inlineRead {
				reply, err = inlineGeometry.Reply()
			} else {
				geometry = conn.GetGeometryAndProperties(xproto.Drawable(win), reads[1:count], replies[1:count])
				reply, err = geometry.Reply()
			}
			// This checked batch completes after the response reader has
			// consumed any earlier PropertyNotify for the selected root.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if err == nil && reply != nil && version.Current() == started {
				var info Info
				if inlineRead {
					info = x11CompletedIdentity(win, &completed[0], &completed[1])
					dst.complete(completed[2 : count-1])
				} else {
					checkedIdentity := x11IdentityRequest{pid: replies[1], class: replies[2]}
					info = checkedIdentity.read(win)
					copy(dst.queued[:], replies[3:count])
				}
				if err := validate(info); err != nil {
					return nil, err
				}
				return x11ReceivedGeometry{reply: reply}, nil
			}
		}
		inline = conn.ReadInlineProperties(xproto.Drawable(win), reads[:count], completed[:count], &inlineGeometry)
		if inline {
			inlinePage = &completed[0]
			if reply, err := inlineGeometry.Reply(); err == nil {
				geometry = x11ReceivedGeometry{reply: reply}
			} else {
				geometry = inlineGeometry
			}
			dst.complete(completed[3:count])
		} else {
			geometry = conn.GetGeometryAndProperties(xproto.Drawable(win), reads[:count], replies[:count])
			first = replies[0]
			copy(dst.queued[:], replies[3:count])
			identity = x11IdentityRequest{pid: replies[1], class: replies[2]}
		}
	}
	var members []xproto.Window
	var capture *[]xproto.Window
	prefetched := first != nil || inlinePage != nil
	if prefetched && b.inlineGeometry && version != nil && version.Current() == started {
		capture = &members
	}
	membership, err := b.containsClientWindow(ctx, win, first, inlinePage, capture)
	if err != nil {
		return nil, err
	}
	if !membership.found {
		return nil, ErrWindowNotFound
	}
	if !membership.singlePage || !prefetched {
		// Pagination and root fallback need fresh metadata after completing
		// the full membership read.
		identity = b.requestConfirmedWindowIdentity(win)
		geometry = nil
		inline = false
		*dst = x11GeometryProperties{}
	}
	var info Info
	if inline {
		info = x11CompletedIdentity(win, &completed[1], &completed[2])
	} else {
		info = identity.read(win)
	}
	if err := validate(info); err != nil {
		return nil, err
	}
	// Inline pagination also ends with checked identity replies on this
	// connection. They drain property notifications before caching membership.
	if (membership.dense || members != nil) && (membership.singlePage || b.inlineGeometry) && prefetched {
		if version == nil {
			if b.inlineGeometry {
				b.trackInlineRootChanges()
			} else {
				b.watchRootChanges()
			}
		} else if version.Current() == started {
			member := &x11CachedClientMembership{version: started}
			if members != nil {
				slices.Sort(members)
				member.members = members
			} else {
				if current := b.cachedClientMembership.Load(); b.inlineGeometry && current != nil && current.version == started {
					*member = *current
				}
				member.windows[member.next] = win
				member.next = (member.next + 1) % len(member.windows)
			}
			b.cachedClientMembership.Store(member)
		}
	}
	return geometry, nil
}

// A geometry change needs at most two extra properties: move policy or
// the pair of decoration hints. Keep completed values in the caller's
// frame and wait on cookies only when the connection queued the reads.
type x11GeometryProperties struct {
	queued    [2]x11.GetPropertyCookie
	completed [2]xproto.CompletedProperty
	inline    bool
}

func (p *x11GeometryProperties) complete(properties []xproto.CompletedProperty) {
	p.inline = copy(p.completed[:], properties) != 0
}

func (p *x11GeometryProperties) reply(i int) (*xproto.GetPropertyReply, error) {
	if p.inline {
		return p.completed[i].Reply()
	}
	return p.queued[i].Reply()
}

func (b *X11Backend) trackInlineRootChanges() {
	if b.singleChange {
		return
	}
	// Later checked replies drain preceding property changes on this
	// connection. The serial script needs no event consumer.
	b.rootChangesOnce.Do(func() {
		conn, ok := b.conn.(*x11.XgbConnection)
		if !ok {
			return
		}
		version := conn.TrackProperties(b.root, b.atomNetClientList, b.atomNetSupported)
		if conn.SelectRootProperties(b.root) == nil {
			b.clientListVersion.Store(version)
		}
	})
}

func (b *X11Backend) hasCachedClient(win xproto.Window, version *xgb.PropertyVersion, started uint64) bool {
	member := b.cachedClientMembership.Load()
	if version == nil || member == nil || member.version != started {
		return false
	}
	if member.members != nil {
		_, found := slices.BinarySearch(member.members, win)
		return found
	}
	return slices.Contains(member.windows[:], win)
}

func (p *x11GeometryProperties) hasWindowManagerHint(hint xproto.Atom) bool {
	if !p.inline && p.queued[0] == nil {
		return false
	}
	rep, err := p.reply(0)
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

func (b *X11Backend) geometryFrameExtents(win xproto.Window, geo *xproto.GetGeometryReply, frame *x11GeometryProperties) (left, right, top, bottom int) {
	width, height := int(geo.Width), int(geo.Height)
	if !frame.inline && frame.queued[0] == nil {
		return b.windowFrameExtents(win, width, height)
	}
	if windowDecorationEnabled(frame.reply(0)) {
		reply, err := frame.reply(1)
		left, right, top, bottom, _ = decodeWindowFrameExtents(reply, err, width, height)
		return
	}
	return 0, 0, 0, 0
}

type x11MoveLookaheadKey struct{}

// X11MoveLookahead holds one speculative identity in a private serial file
// workflow. Each move or resize rechecks the target identity and geometry.
type X11MoveLookahead struct {
	next       xproto.Window
	prefetched xproto.Window
	backend    *X11Backend
	version    uint64
	info       Info
	used       bool
}

// WithX11MoveLookahead shares lookahead between commands in a private file.
// Only the serial runner may read or modify the supplied state.
func WithX11MoveLookahead(ctx context.Context, lookahead *X11MoveLookahead) context.Context {
	return context.WithValue(ctx, x11MoveLookaheadKey{}, lookahead)
}

// SetNext selects the next geometry target and clears the previous usage result.
func (l *X11MoveLookahead) SetNext(id string) {
	l.next = 0
	if id != "" {
		l.next, _ = x11WindowID(id)
	}
	l.used = false
}

// Used reports whether the current command consumed a prefetched identity.
func (l *X11MoveLookahead) Used() bool { return l.used }

func (l *X11MoveLookahead) take(b *X11Backend, win xproto.Window) (Info, bool) {
	prefetched := l.prefetched
	l.prefetched = 0
	version := b.clientListVersion.Load()
	if l.backend != b || prefetched != win || version == nil || version.Current() != l.version {
		return Info{}, false
	}
	l.used = true
	return l.info, true
}

// Only the current validated change is issued. Its checked replies can
// provide a preliminary identity for the following geometry operation.
type x11GeometryChange struct {
	win           xproto.Window
	move          *[5]uint32
	width, height uint32
}

func (b *X11Backend) fenceGeometryAndReadNext(ctx context.Context, conn *x11.XgbConnection, change x11GeometryChange) (bool, error) {
	l, _ := ctx.Value(x11MoveLookaheadKey{}).(*X11MoveLookahead)
	if l == nil || l.next == 0 {
		return false, nil
	}
	l.prefetched = 0
	version := b.clientListVersion.Load()
	if version == nil {
		return false, nil
	}
	started := version.Current()
	next := l.next
	if b.clientListWasUnset.Load() {
		return false, nil
	}
	reads := [3]xproto.PropertyRead{
		{Window: next, Property: b.atomNetWMPID, Type: xproto.AtomCardinal, Length: 1},
		{Window: next, Property: xproto.AtomWmClass, Type: xproto.AtomString, Length: 1024},
	}
	count := 2
	if !b.hasCachedClient(next, version, started) {
		// Preserve the ordinary order: membership precedes both reads.
		reads[1], reads[2] = reads[0], reads[1]
		reads[0] = xproto.PropertyRead{Window: b.root, Property: b.atomNetClientList, Type: xproto.AtomWindow, Length: checkedClientListFirstPage}
		count = 3
	}
	var completed [3]xproto.CompletedProperty
	var handled bool
	var err error
	if change.move != nil {
		handled, err = conn.SendClientMessage32AndRead(b.root, change.win, x11ManagerMask, b.atomNetMoveResize, *change.move, reads[:count], completed[:count])
	} else {
		handled, err = conn.ResizeAndRead(change.win, change.width, change.height, reads[:count], completed[:count])
	}
	if !handled || err != nil || version.Current() != started || ctx.Err() != nil {
		return handled, err
	}
	if count == 3 && !x11ClientPageContains(&completed[0], next) {
		return true, nil
	}
	class, classErr := completed[count-1].Reply()
	if classErr == nil && class != nil {
		pid, _ := completed[count-2].Reply()
		appID, className := decodeWindowClass(class)
		l.prefetched, l.backend, l.version = next, b, started
		l.info = x11IdentityInfo(next, appID, className, decodeWindowPID(pid))
	}
	return true, nil
}

func x11ClientPageContains(completed *xproto.CompletedProperty, win xproto.Window) bool {
	reply, err := completed.Reply()
	if err != nil || reply == nil || reply.Format != 32 || reply.Type != xproto.AtomWindow || reply.BytesAfter != 0 || len(reply.Value)%4 != 0 {
		return false
	}
	page := reply.Value
	for len(page) != 0 {
		if xproto.Window(binary.LittleEndian.Uint32(page)) == win {
			return true
		}
		page = page[4:]
	}
	return false
}

func (b *X11Backend) moveManagedWindow(ctx context.Context, win xproto.Window, x, y int) error {
	// Select NorthWest gravity, supply x and y, and identify the sender as a pager.
	const flags = uint32(xproto.GravityNorthWest) | 1<<8 | 1<<9 | 2<<12
	data := [5]uint32{flags, uint32(x), uint32(y)}
	if conn, ok := b.conn.(*x11.XgbConnection); b.inlineGeometry && ok {
		change := x11GeometryChange{win: win, move: &data}
		if handled, err := b.fenceGeometryAndReadNext(ctx, conn, change); handled {
			return x11MutationResult(ctx, "move", err)
		}
	}
	return x11MutationResult(ctx, "move", b.conn.SendClientMessage32(b.root, win, x11ManagerMask, b.atomNetMoveResize, data))
}

// ResizeByID resizes the outer frame of the window identified by id when
// the window manager reports valid decoration extents.
func (b *X11Backend) ResizeByID(ctx context.Context, id string, w, h int) error {
	return b.resizeByID(ctx, id, w, h, nil)
}

// ResizeWindowIf validates the current identity before resizing the outer frame.
func (b *X11Backend) ResizeWindowIf(ctx context.Context, id string, w, h int, validate func(Info) error) error {
	return b.resizeByID(ctx, id, w, h, validate)
}

//nolint:gocyclo // Resize preserves size validation, geometry evidence and backend mutation ordering.
func (b *X11Backend) resizeByID(ctx context.Context, id string, w, h int, validate func(Info) error) error {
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
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
	if b.inlineGeometry {
		defer b.interruptInlineOperation(ctx)()
	}
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	var geometry x11.GetGeometryCookie
	var frame x11GeometryProperties
	if validate != nil {
		if b.inlineGeometry && ctx.Value(x11MoveLookaheadKey{}) != nil {
			b.trackInlineRootChanges()
		}
		reads := [...]xproto.PropertyRead{
			{Window: win, Property: b.atomMotifWMHints, Type: b.atomMotifWMHints, Length: 5},
			{Window: win, Property: b.atomNetFrameExtent, Type: xproto.AtomCardinal, Length: 4},
		}
		geometry, err = b.checkGeometryTarget(ctx, win, validate, reads[:], &frame)
		if err != nil {
			return err
		}
	}
	if geometry == nil {
		geometry = b.conn.GetGeometry(xproto.Drawable(win))
	}
	// ConfigureWindow takes client dimensions, while Info reports the frame.
	// Use the same decoration evidence as Info to preserve that contract.
	if geo, readErr := geometry.Reply(); readErr == nil && geo != nil {
		left, right, top, bottom := b.geometryFrameExtents(win, geo, &frame)
		w, h = w-left-right, h-top-bottom
		if w <= 0 || h <= 0 {
			return fmt.Errorf("window/x11: requested frame is smaller than its decorations: %w", ErrInvalidArgument)
		}
		if grid := contextutil.LaunchGrid(ctx); grid != nil {
			hints, err := b.conn.GetProperty(false, win, xproto.AtomWmNormalHints, xproto.AtomWmSizeHints, 0, 18).Reply()
			if err == nil {
				if size, ok := x11GridSize(hints, w, h); ok {
					*grid = size.Add(image.Pt(left+right, top+bottom))
				}
			}
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// Send the checked resize only after identity and frame validation.
	if conn, ok := b.conn.(*x11.XgbConnection); b.inlineGeometry && ok && validate != nil {
		change := x11GeometryChange{win: win, width: uint32(w), height: uint32(h)}
		if handled, err := b.fenceGeometryAndReadNext(ctx, conn, change); handled {
			return x11MutationResult(ctx, "resize", err)
		}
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
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	atoms := b.closeAtoms.Load()
	if atoms == nil {
		atoms, err = b.loadCloseAtoms(ctx)
		if err != nil {
			return err
		}
		// Atoms are stable for this connection. Only publish a complete
		// pair, never a per-window identifier.
		b.closeAtoms.Store(atoms)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: close canceled: %w", err)
	}
	data := [5]uint32{uint32(atoms.deleteWindow), uint32(xproto.TimeCurrentTime)}
	return x11MutationResult(ctx, "close", b.conn.SendClientMessage32(win, win, 0, atoms.protocols, data))
}

type x11CloseAtoms struct{ deleteWindow, protocols xproto.Atom }

func (b *X11Backend) loadCloseAtoms(ctx context.Context) (*x11CloseAtoms, error) {
	const wmDeleteWindow = "WM_DELETE_WINDOW"
	const wmProtocols = "WM_PROTOCOLS"
	var deleteCookie, protocolsCookie x11.InternAtomCookie
	if conn, ok := b.conn.(*x11.XgbConnection); ok {
		deleteCookie, protocolsCookie = conn.InternAtomPair(wmDeleteWindow, wmProtocols)
	} else {
		deleteCookie = b.conn.InternAtom(false, uint16(len(wmDeleteWindow)), wmDeleteWindow)
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("window/x11: close canceled: %w", err)
		}
		protocolsCookie = b.conn.InternAtom(false, uint16(len(wmProtocols)), wmProtocols)
	}
	delAtom, err := deleteCookie.Reply()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("window/x11: close canceled: %w", ctxErr)
	}
	if err != nil {
		return nil, fmt.Errorf("window/x11: intern WM_DELETE_WINDOW: %w", err)
	}
	if delAtom == nil {
		return nil, fmt.Errorf("window/x11: intern WM_DELETE_WINDOW: nil atom reply")
	}
	if delAtom.Atom == xproto.AtomNone {
		return nil, fmt.Errorf("window/x11: intern WM_DELETE_WINDOW: invalid zero atom")
	}
	protoAtom, err := protocolsCookie.Reply()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("window/x11: close canceled: %w", ctxErr)
	}
	if err != nil {
		return nil, fmt.Errorf("window/x11: intern WM_PROTOCOLS: %w", err)
	}
	if protoAtom == nil {
		return nil, fmt.Errorf("window/x11: intern WM_PROTOCOLS: nil atom reply")
	}
	if protoAtom.Atom == xproto.AtomNone {
		return nil, fmt.Errorf("window/x11: intern WM_PROTOCOLS: invalid zero atom")
	}
	return &x11CloseAtoms{deleteWindow: delAtom.Atom, protocols: protoAtom.Atom}, nil
}

// MinimizeByID minimizes the window identified by id.
func (b *X11Backend) MinimizeByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: minimize canceled: %w", err)
	}
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	atom := xproto.Atom(b.atomChangeState.Load())
	if atom == xproto.AtomNone {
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
		atom = csAtom.Atom
		b.atomChangeState.Store(uint32(atom))
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: minimize canceled: %w", err)
	}
	return x11MutationResult(ctx, "minimize", b.conn.SendClientMessage32(b.root, win, x11ManagerMask, atom, [5]uint32{3}))
}

// MaximizeByID maximizes the window identified by id.
func (b *X11Backend) MaximizeByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: maximize canceled: %w", err)
	}
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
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
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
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
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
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
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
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

type x11IdentityRequest struct {
	pid, class x11.GetPropertyCookie
}

func (b *X11Backend) requestWindowIdentity(id xproto.Window) x11IdentityRequest {
	return x11IdentityRequest{
		pid:   b.conn.GetProperty(false, id, b.atomNetWMPID, xproto.AtomCardinal, 0, 1),
		class: b.conn.GetProperty(false, id, xproto.AtomWmClass, xproto.AtomString, 0, 1024),
	}
}

// Read identity only after the complete membership snapshot when it could
// not be reused from a checked single-page EWMH batch.
func (b *X11Backend) requestConfirmedWindowIdentity(id xproto.Window) x11IdentityRequest {
	if conn, ok := b.conn.(*x11.XgbConnection); ok {
		reads := [2]xproto.PropertyRead{
			{Window: id, Property: b.atomNetWMPID, Type: xproto.AtomCardinal, Length: 1},
			{Window: id, Property: xproto.AtomWmClass, Type: xproto.AtomString, Length: 1024},
		}
		var replies [len(reads)]x11.GetPropertyCookie
		conn.GetProperties(reads[:], replies[:])
		return x11IdentityRequest{pid: replies[0], class: replies[1]}
	}
	return b.requestWindowIdentity(id)
}

func (r x11IdentityRequest) read(id xproto.Window) Info {
	appID, class := readWindowClass(r.class)
	return r.info(id, appID, class)
}

func (r x11IdentityRequest) info(id xproto.Window, appID, class string) Info {
	return x11IdentityInfo(id, appID, class, readWindowPID(r.pid))
}

func x11IdentityInfo(id xproto.Window, appID, class string, pid int32) Info {
	return Info{
		ID:       uint64(id),
		NativeID: strconv.FormatUint(uint64(id), 10),
		AppID:    appID,
		Class:    class,
		PID:      pid,
	}
}

func x11CompletedIdentity(id xproto.Window, pid, class *xproto.CompletedProperty) Info {
	pidReply, _ := pid.Reply()
	classReply, _ := class.Reply()
	appID, className := decodeWindowClass(classReply)
	return x11IdentityInfo(id, appID, className, decodeWindowPID(pidReply))
}

// CheckClientID checks the same EWMH membership as InfoByID without reading
// window metadata. It returns ErrWindowNotFound for an absent client.
func (b *X11Backend) CheckClientID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/x11: info canceled: %w", err)
	}
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
	win, err := x11WindowID(id)
	if err != nil {
		return err
	}
	membership, err := b.containsClientWindow(ctx, win, nil, nil, nil)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/x11: info canceled: %w", ctxErr)
	}
	if err == nil && !membership.found {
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
	if err := b.beginOperation(); err != nil {
		return Info{}, err
	}
	defer b.endOperation()
	if b.inlineGeometry {
		defer b.interruptInlineOperation(ctx)()
	}
	win, err := x11WindowID(id)
	if err != nil {
		return Info{}, err
	}
	if b.inlineGeometry && detail == x11WindowIdentity {
		if l, _ := ctx.Value(x11MoveLookaheadKey{}).(*X11MoveLookahead); l != nil {
			if info, ok := l.take(b, win); ok {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return Info{}, ctxErr
				}
				return info, nil
			}
		}
	}
	var first x11.GetPropertyCookie
	var focus x11.GetPropertyCookie
	var identity x11IdentityRequest
	var snapshot x11WindowInfoRequest
	var completed [3]xproto.CompletedProperty
	var inlineIdentity bool
	var inlinePage *xproto.CompletedProperty
	if conn, ok := b.conn.(*x11.XgbConnection); ok && (detail == x11WindowFull ||
		!b.clientListWasUnset.Load() && (detail == x11WindowIdentity || detail == x11WindowFocusIdentity)) {
		if ctxErr1500 := ctx.Err(); ctxErr1500 != nil {
			return Info{}, fmt.Errorf("window/x11: info canceled: %w", ctxErr1500)
		}
		if detail == x11WindowFull {
			first, focus, snapshot = b.requestFullWindowSnapshot(conn, win)
		} else {
			reads := [...]xproto.PropertyRead{
				{Window: b.root, Property: b.atomNetClientList, Type: xproto.AtomWindow, Length: b.identityPageLength()},
				{Window: win, Property: b.atomNetWMPID, Type: xproto.AtomCardinal, Length: 1},
				{Window: win, Property: xproto.AtomWmClass, Type: xproto.AtomString, Length: 1024},
				{Window: b.root, Property: b.atomNetActiveWindow, Type: xproto.AtomWindow, Length: x11.ActiveWindowWords},
			}
			var replies [len(reads)]x11.GetPropertyCookie
			count := 3
			if detail == x11WindowFocusIdentity {
				count = 4
			}
			if detail == x11WindowIdentity {
				version := b.clientListVersion.Load()
				if version != nil {
					started := version.Current()
					if b.hasCachedClient(win, version, started) {
						inline := conn.ReadInlineProperties(0, reads[1:count], completed[:count-1], nil)
						var class *xproto.GetPropertyReply
						var readErr error
						if inline {
							class, readErr = completed[1].Reply()
						} else {
							conn.GetProperties(reads[1:count], replies[1:count])
							class, readErr = replies[2].Reply()
						}
						if ctxErr := ctx.Err(); ctxErr != nil {
							return Info{}, fmt.Errorf("window/x11: info canceled: %w", ctxErr)
						}
						if readErr == nil && class != nil && version.Current() == started {
							appID, className := decodeWindowClass(class)
							var info Info
							if inline {
								pid, _ := completed[0].Reply()
								info = x11IdentityInfo(win, appID, className, decodeWindowPID(pid))
							} else {
								info = (x11IdentityRequest{pid: replies[1]}).info(win, appID, className)
							}
							if ctxErr := ctx.Err(); ctxErr != nil {
								return Info{}, fmt.Errorf("window/x11: info canceled: %w", ctxErr)
							}
							return info, nil
						}
					}
				}
			}
			inlineIdentity = detail == x11WindowIdentity && conn.ReadInlineProperties(0, reads[:count], completed[:], nil)
			if inlineIdentity {
				inlinePage = &completed[0]
			} else {
				conn.GetProperties(reads[:count], replies[:count])
				first = replies[0]
				identity = x11IdentityRequest{pid: replies[1], class: replies[2]}
				focus = replies[3]
			}
		}
	}
	membership, err := b.containsClientWindow(ctx, win, first, inlinePage, nil)
	if err != nil {
		return Info{}, err
	}
	if membership.present {
		var activeWindow xproto.Window
		if detail == x11WindowFull || detail == x11WindowFocusIdentity {
			// Preserve the active-window read even for an empty present list.
			if membership.singlePage && focus != nil {
				activeWindow, _ = readActiveWindow(focus)
			} else {
				activeWindow, _ = b.activeWindow()
			}
		}
		if membership.found {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Info{}, fmt.Errorf("window/x11: iterate canceled: %w", ctxErr)
			}
			var info Info
			switch {
			case detail == x11WindowIdentity || detail == x11WindowFocusIdentity:
				if membership.singlePage && (first != nil || inlinePage != nil) {
					if inlineIdentity {
						info = x11CompletedIdentity(win, &completed[1], &completed[2])
					} else {
						info = identity.read(win)
					}
				} else {
					info = b.requestConfirmedWindowIdentity(win).read(win)
				}
				info.Active = win == activeWindow
			case membership.singlePage && snapshot.geometry != nil:
				info = b.readWindowInfo(win, activeWindow, snapshot, nil)
			default:
				info = b.windowInfo(win, activeWindow, true, detail == x11WindowFull, nil)
			}
			if info.PID == 0 && detail == x11WindowFull {
				if pid, ok := ctx.Value(x11.LaunchPIDKey{}).(*int32); ok {
					if conn, real := b.conn.(*x11.XgbConnection); real {
						*pid = conn.LiveClientPID(win)
					}
				}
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
