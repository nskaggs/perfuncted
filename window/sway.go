package window

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"golang.org/x/sys/unix"
)

// swayMagic is the fixed 6-byte header prefix for all sway IPC messages.
var swayMagic = [6]byte{'i', '3', '-', 'i', 'p', 'c'}

const (
	swayMsgRunCommand = 0
	swayMsgWorkspaces = 1
	swayMsgSubscribe  = 2
	swayMsgGetTree    = 4
	swayMsgGetVersion = 7
	swayMsgGetSeats   = 101
	swayEventWindow   = 1<<31 | 3
)

// swayNode is the recursive JSON tree node returned by GET_TREE.
type swayNode struct {
	Toplevel         string `json:"foreign_toplevel_identifier"`
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	AppID            string `json:"app_id"`
	PID              int64  `json:"pid"`
	Window           uint32 `json:"window"`
	WindowProperties struct {
		Class string `json:"class"`
	} `json:"window_properties"`
	Type          string   `json:"type"`
	Rect          swayRect `json:"rect"`
	Decoration    swayRect `json:"deco_rect"`
	WindowRect    swayRect `json:"window_rect"`
	Focused       bool     `json:"focused"`
	minimized     bool
	desktopID     string
	Visible       swayVisibility `json:"visible"`
	Fullscreen    int            `json:"fullscreen_mode"`
	Nodes         []swayNode     `json:"nodes"`
	FloatingNodes []swayNode     `json:"floating_nodes"`
}

type swayVisibility string

const (
	swayVisible swayVisibility = "visible"
	swayHidden  swayVisibility = "hidden"
)

func (v *swayVisibility) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		*v = swayVisible
	case "false":
		*v = swayHidden
	case "null":
		*v = ""
	default:
		return fmt.Errorf("window/sway: invalid visibility")
	}
	return nil
}

func (n *swayNode) isWindow() bool {
	// A window can have an empty title. Sway also reports native application,
	// owning process, or XWayland window identity on actual window nodes.
	return n.ID > 0 && len(n.Nodes) == 0 && len(n.FloatingNodes) == 0 &&
		(n.Type == "con" || n.Type == "floating_con") &&
		(n.Name != "" || n.AppID != "" || n.PID > 0 || n.Window != 0)
}

type swayRect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"width"`
	H int `json:"height"`
}

var _ Manager = (*SwayManager)(nil)

// SwayManager implements Manager via sway's IPC socket (i3-ipc protocol).
// It does not require any Wayland protocol machinery — it uses a simple
// Unix socket with length-prefixed JSON messages.
type SwayManager struct {
	sock                string
	peer                unix.Ucred // Verified display peer, or zero for standalone IPC.
	displaySocket       string
	workspaceActivation bool
	initialTree         atomic.Pointer[swayTreeScratch]
	treeScratch         atomic.Pointer[swayTreeScratch]
	// gate admits one IPC round-trip at a time and protects conn. Admission is a
	// channel rather than a mutex because a query holds the gate across a socket
	// round-trip: with a mutex a caller whose deadline passed while another query
	// was in flight would block on admission until that query finished, even
	// though it has no reason to wait for work it no longer wants.
	gateOnce  sync.Once
	gate      chan struct{}
	conn      net.Conn
	sessionID string
	activeMu  sync.Mutex
	// Keep the exported manager comparable, as in v2.0.0.
	activeCancel *context.CancelFunc
	activeConn   net.Conn // A connected query lends its socket to Close under activeMu.
	closeOnce    sync.Once

	eventOnce      sync.Once
	eventMu        sync.Mutex
	eventConn      net.Conn
	eventCh        chan struct{}
	eventStop      chan struct{}
	eventDone      chan struct{}
	closed         atomic.Bool
	eventCloseOnce sync.Once
}

type swayTreeScratch struct {
	body       []byte
	decoded    []byte
	root       swayNode
	lastWindow *swayNode
	sessionID  string
}

const swayTreeScratchLimit = 256 << 10

// admit takes the IPC gate, reporting the context error if ctx ends before the
// gate is free. The returned release func must be called once admission is done.
func (m *SwayManager) admit(ctx context.Context) (func(), error) {
	m.gateOnce.Do(func() {
		m.gate = make(chan struct{}, 1)
		m.gate <- struct{}{}
	})
	if err := contextutil.TakeGate(ctx, m.gate); err != nil {
		return nil, err
	}
	// Admission and expiry can become ready together; taking the gate in that
	// case and then dropping the caller's work would still block the caller
	// behind a query it no longer wants, so hand the gate straight back.
	if err := ctx.Err(); err != nil {
		m.gate <- struct{}{}
		return nil, err
	}
	return func() { m.gate <- struct{}{} }, nil
}

// NewSwayManagerRuntime returns a SwayManager for the sway IPC environment in rt.
func NewSwayManagerRuntime(rt env.Runtime) (*SwayManager, error) {
	return NewSwayManagerRuntimeContext(context.Background(), rt)
}

// NewSwayManagerRuntimeContext probes candidate sway IPC sockets while
// honoring ctx during connection and tree discovery.
func NewSwayManagerRuntimeContext(ctx context.Context, rt env.Runtime) (*SwayManager, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A parent Sway session can leave a live SWAYSOCK behind when the
	// caller switches Wayland displays. Check directory candidates too.
	display := rt.SocketPath()
	if rt.Get("WAYLAND_SOCKET") != "" {
		display = ""
	}
	// Avoid a display connection when there are no reachable IPC candidates.
	fd := -1
	defer func() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}()
	peer := sync.OnceValue(func() unix.Ucred {
		if display == "" {
			return unix.Ucred{}
		}
		var cred unix.Ucred
		fd, cred, _ = openDisplayPeer(ctx, display)
		return cred
	})
	sock := rt.Get("SWAYSOCK")
	if sock != "" {
		if manager, err := probeSwayManager(ctx, sock, peer, contextutil.WindowDiscoveryStartup(ctx)); err == nil {
			manager.displaySocket = display
			return manager, nil
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}
	manager, err := discoverSwayManager(ctx, rt.Get("XDG_RUNTIME_DIR"), peer)
	if err == nil {
		manager.displaySocket = display
	}
	return manager, err
}

func discoverSwayManager(ctx context.Context, rdir string, peer func() unix.Ucred) (*SwayManager, error) {
	if rdir == "" {
		return nil, fmt.Errorf("window/sway: SWAYSOCK not set and XDG_RUNTIME_DIR empty")
	}
	// The runtime directory is a literal path, not part of a glob pattern.
	// Only inspect direct socket entries; never probe a different runtime
	// reached through metacharacters or a same-name symlink.
	entries, err := os.ReadDir(rdir)
	if err != nil {
		return nil, fmt.Errorf("window/sway: inspect runtime sockets: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "sway-ipc.") || !strings.HasSuffix(name, ".sock") ||
			len(name) <= len("sway-ipc..sock") || entry.Type()&os.ModeSocket == 0 {
			continue
		}
		m := filepath.Join(rdir, name)
		if manager, err := probeSwayManager(ctx, m, peer, contextutil.WindowDiscoveryStartup(ctx)); err == nil {
			return manager, nil
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}
	return nil, fmt.Errorf("window/sway: no reachable sway IPC socket found (set SWAYSOCK or start sway)")
}

func probeSwayManager(ctx context.Context, socket string, displayPeer func() unix.Ucred, keepConnection bool) (*SwayManager, error) {
	conn, err := swayDialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	manager := &SwayManager{sock: socket, peer: displayPeer()}
	if !manager.matchesPeer(conn) {
		_ = conn.Close()
		return nil, fmt.Errorf("window/sway: compositor session changed")
	}
	defer func() {
		if manager.conn == nil {
			_ = conn.Close()
		}
	}()
	body, err := swayQueryConnContext(ctx, conn, swayMsgGetTree, "")
	if err != nil {
		return nil, err
	}
	retainTree := keepConnection || contextutil.ActiveTitleStartup(ctx)
	var sessionID string
	if retainTree {
		sessionID = manager.connectionSessionID(conn)
	}
	tree, err := initialSwayTree(body, sessionID)
	if err != nil || ctx.Err() != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	if retainTree {
		manager.initialTree.Store(tree)
		if keepConnection {
			manager.conn = conn
		} else {
			manager.sessionID = ""
		}
	}
	return manager, nil
}

func swayQueryDeadline(ctx context.Context) time.Time {
	// Sway IPC has no per-message deadline. Use a safety ceiling only when a
	// direct caller provides no caller or session deadline.
	ctx = contextutil.Default(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now().Add(5 * time.Second)
}

func swayQueryConn(ctx context.Context, conn net.Conn, msgType uint32, payload string) ([]byte, error) {
	return swayQueryInto(ctx, conn, msgType, payload, nil)
}

func swayQueryInto(ctx context.Context, conn net.Conn, msgType uint32, payload string, buffer []byte) ([]byte, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, fmt.Errorf("window/sway: connection is nil")
	}
	if err := conn.SetDeadline(swayQueryDeadline(ctx)); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// A completed Write releases the request storage. Reuse it first for
	// the reply header and then for the body, growing only when needed.
	buffer, err := sendSwayMessage(conn, msgType, payload, buffer)
	var body []byte
	if err == nil {
		body, err = readSwayResponseInto(conn, msgType, buffer)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	// The socket can observe the caller's deadline before ctx.Err does.
	// Keep independent transport timeouts distinct from caller timeouts.
	if errors.Is(err, os.ErrDeadlineExceeded) {
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return nil, context.DeadlineExceeded
		}
	}
	return body, err
}

func writeSwayMessage(conn net.Conn, msgType uint32, payload string) error {
	_, err := sendSwayMessage(conn, msgType, payload, nil)
	return err
}

func sendSwayMessage(conn net.Conn, msgType uint32, payload string, buffer []byte) ([]byte, error) {
	if conn == nil {
		return nil, fmt.Errorf("window/sway: connection is nil")
	}
	if uint64(len(payload)) > uint64(^uint32(0))-14 {
		return nil, fmt.Errorf("window/sway: payload is too large: %d bytes", len(payload))
	}
	if cap(buffer) < 14+len(payload) {
		buffer = make([]byte, 0, 14+len(payload))
	}
	msg := appendSwayMessage(buffer[:0], msgType, payload)
	return msg, writeSwayBytes(conn, msg)
}

func appendSwayMessage(dst []byte, msgType uint32, payload string) []byte {
	dst = append(dst, make([]byte, 14)...)
	msg := dst[len(dst)-14:]
	copy(msg[0:6], swayMagic[:])
	binary.LittleEndian.PutUint32(msg[6:10], uint32(len(payload)))
	binary.LittleEndian.PutUint32(msg[10:14], msgType)
	return append(dst, payload...)
}

func writeSwayBytes(conn net.Conn, msg []byte) error {
	n, err := conn.Write(msg)
	if err != nil {
		return err
	}
	if n != len(msg) {
		return io.ErrShortWrite
	}
	return nil
}

func readSwayHeader(conn net.Conn, hdr []byte) (uint32, uint32, error) {
	if cap(hdr) < 14 {
		hdr = make([]byte, 14)
	} else {
		hdr = hdr[:14]
	}
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return 0, 0, err
	}
	if string(hdr[0:6]) != string(swayMagic[:]) {
		return 0, 0, fmt.Errorf("bad magic")
	}
	bodyLen := binary.LittleEndian.Uint32(hdr[6:10])
	if bodyLen > 64<<20 {
		return 0, 0, fmt.Errorf("message body too large: %d", bodyLen)
	}
	return binary.LittleEndian.Uint32(hdr[10:14]), bodyLen, nil
}

func readSwayBody(conn net.Conn, bodyLen uint32) ([]byte, error) {
	return readSwayBodyInto(conn, bodyLen, nil)
}

func readSwayBodyInto(conn net.Conn, bodyLen uint32, body []byte) ([]byte, error) {
	if body == nil || cap(body) < int(bodyLen) {
		body = make([]byte, bodyLen)
	} else {
		body = body[:bodyLen]
	}
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, err
	}
	return body, nil
}

func readSwayMessage(conn net.Conn) (uint32, []byte, error) {
	messageType, bodyLen, err := readSwayHeader(conn, nil)
	if err != nil {
		return 0, nil, err
	}
	body, err := readSwayBody(conn, bodyLen)
	if err != nil {
		return 0, nil, err
	}
	return messageType, body, nil
}

func readSwayResponse(conn net.Conn, expectedType uint32) ([]byte, error) {
	return readSwayResponseInto(conn, expectedType, nil)
}

func readSwayResponseInto(conn net.Conn, expectedType uint32, buffer []byte) ([]byte, error) {
	messageType, bodyLen, err := readSwayHeader(conn, buffer)
	if err != nil {
		return nil, err
	}
	if messageType != expectedType {
		return nil, fmt.Errorf("unexpected response type %d (want %d)", messageType, expectedType)
	}
	return readSwayBodyInto(conn, bodyLen, buffer)
}

func (m *SwayManager) query(ctx context.Context, msgType uint32) ([]byte, error) {
	return m.exchange(ctx, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		return swayQueryConnContext(ctx, conn, msgType, "")
	})
}

func (m *SwayManager) exchange(ctx context.Context, request func(context.Context, net.Conn) ([]byte, error)) ([]byte, error) {
	return m.exchangeConnection(ctx, false, request)
}

// A subscribed connection cannot be reused for ordinary requests, because
// events can arrive between replies for the rest of the connection's life.
func (m *SwayManager) exchangeConnection(ctx context.Context, retire bool, request func(context.Context, net.Conn) ([]byte, error)) ([]byte, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("window/sway: manager is nil")
	}
	if m.closed.Load() {
		return nil, fmt.Errorf("window/sway: manager is closed: %w", net.ErrClosed)
	}
	release, err := m.admit(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	body, err := m.executeQuery(ctx, request)
	if m.closed.Load() {
		return nil, net.ErrClosed
	}
	if (err != nil || retire) && m.conn != nil {
		_ = m.conn.Close()
		m.conn = nil
		m.sessionID = ""
	}
	if err != nil {
		return nil, err
	}
	return body, nil
}

// The admission gate protects the connection for this entire exchange.
// A pending dial needs a separately cancelable context. For a reused socket,
// Close can interrupt I/O directly. Caller cancellation still uses
// the normal per-request deadline and interrupt handler.
func (m *SwayManager) executeQuery(ctx context.Context, request func(context.Context, net.Conn) ([]byte, error)) ([]byte, error) {
	var cancel context.CancelFunc
	if m.conn == nil {
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
	}
	if !m.beginQuery(cancel) {
		return nil, fmt.Errorf("window/sway: manager is closed: %w", net.ErrClosed)
	}
	defer m.endQuery()

	if m.conn == nil {
		conn, dialErr := m.dial(ctx)
		if dialErr != nil {
			if m.closed.Load() {
				return nil, net.ErrClosed
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, dialErr
		}
		m.conn = conn
	}

	return request(ctx, m.conn)
}

// List returns visible and hidden windows (leaf containers) in the Sway tree.
func (m *SwayManager) List(ctx context.Context) ([]Info, error) {
	ctx = contextutil.Default(ctx)
	tree, err := m.readWindowTree(ctx)
	if err != nil {
		return nil, err
	}
	defer m.releaseWindowTree(tree)
	return collectSwayWindows(ctx, tree)
}

// InitialWindowList returns the scoped CLI's startup discovery once. Callers
// refresh its window identities against a new tree before publishing results.
func (m *SwayManager) InitialWindowList(ctx context.Context) ([]Info, error) {
	ctx = contextutil.Default(ctx)
	if tree := m.initialTree.Swap(nil); tree != nil {
		defer m.releaseWindowTree(tree)
		return collectSwayWindows(ctx, tree)
	}
	return m.List(ctx)
}

// InitialWindowByID consumes the CLI's authenticated discovery snapshot once.
// To revalidate an existing handle, use InfoByID to obtain a new snapshot.
func (m *SwayManager) InitialWindowByID(ctx context.Context, id uint64) (Info, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	if m != nil && !m.closed.Load() {
		if tree := m.initialTree.Swap(nil); tree != nil {
			defer m.releaseWindowTree(tree)
			info, err := swayWindowInTree(ctx, &tree.root, id)
			if err == nil {
				info.SessionID = tree.sessionID
			}
			return info, err
		}
	}
	return FindByID(ctx, m, id)
}

func collectSwayWindows(ctx context.Context, tree *swayTreeScratch) ([]Info, error) {
	count, err := validateSwayWindows(ctx, &tree.root)
	if err != nil || count == 0 {
		return nil, err
	}
	out := make([]Info, 0, count)
	err = walkSwayWindows(ctx, &tree.root, func(info Info) bool {
		info.SessionID = tree.sessionID
		out = append(out, info)
		return true
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// IterateWindows returns an iterator over all visible windows in the sway tree.
func (m *SwayManager) IterateWindows(ctx context.Context) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		ctx = contextutil.Default(ctx)
		tree, err := m.readWindowTree(ctx)
		if err != nil {
			yield(Info{}, err)
			return
		}
		defer m.releaseWindowTree(tree)
		if _, err = validateSwayWindows(ctx, &tree.root); err == nil {
			err = walkSwayWindows(ctx, &tree.root, func(info Info) bool {
				info.SessionID = tree.sessionID
				return yield(info, nil)
			})
		}
		if err != nil {
			yield(Info{}, err)
		}
	}
}

func (m *SwayManager) findWindowInCurrentTree(ctx context.Context, id uint64) (Info, error) {
	ctx = contextutil.Default(ctx)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return Info{}, err
	}
	tree, err := m.readWindowTree(ctx)
	if err != nil {
		if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
			return Info{}, ctxErr
		}
		return Info{}, err
	}
	defer m.releaseWindowTree(tree)

	// A remembered match was checked for duplicates across the entire tree.
	// A fresh reply with any different byte clears it before decoding.
	node := tree.lastWindow
	var duplicateID int64
	if node == nil || uint64(node.ID) != id {
		node, duplicateID, _ = inspectSwayWindowIDs(&tree.root, id)
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return Info{}, err
	}
	if duplicateID != 0 {
		return Info{}, fmt.Errorf("window/sway: duplicate window identity %d", duplicateID)
	}
	if node != nil {
		if len(tree.decoded) != 0 {
			tree.lastWindow = node
		}
		info := node.windowInfo()
		info.SessionID = tree.sessionID
		return info, nil
	}
	return Info{}, fmt.Errorf("window matching %q not found: %w", fmt.Sprintf("id=%d", id), ErrWindowNotFound)
}

func (m *SwayManager) readWindowTree(ctx context.Context) (*swayTreeScratch, error) {
	var scratch *swayTreeScratch
	if m != nil {
		scratch = m.treeScratch.Swap(nil)
	}
	if scratch == nil {
		scratch = new(swayTreeScratch)
	}
	previousSession := scratch.sessionID
	raw, err := m.exchange(ctx, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		scratch.sessionID = m.connectionSessionID(conn)
		return swayInterruptibleExchange(ctx, conn, func() ([]byte, error) {
			return swayQueryInto(ctx, conn, swayMsgGetTree, "", scratch.body)
		})
	})
	if err != nil {
		return nil, fmt.Errorf("window/sway: get_tree: %w", err)
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return nil, err
	}
	scratch.body = raw
	// Always obtain a fresh, complete IPC response. Reuse the exclusive
	// decoded tree only when its session and every response byte match.
	if len(scratch.decoded) != 0 {
		if previousSession == scratch.sessionID && bytes.Equal(raw, scratch.decoded) {
			return scratch, nil
		}
		scratch.lastWindow = nil
		resetSwayTree(&scratch.root)
	}
	if err := decodeSwayTree(raw, &scratch.root, scratch.sessionID); err != nil {
		return nil, err
	}
	if cap(raw) <= swayTreeScratchLimit/2 {
		// Keep receiving into the same buffer when the tree changes.
		if cap(scratch.decoded) < len(raw) {
			scratch.decoded = make([]byte, len(raw))
		} else {
			scratch.decoded = scratch.decoded[:len(raw)]
		}
		copy(scratch.decoded, raw)
	} else {
		scratch.decoded = nil
	}
	return scratch, nil
}

func (m *SwayManager) releaseWindowTree(scratch *swayTreeScratch) {
	if scratch.body == nil && scratch.decoded == nil {
		// An oversized discovery tree has no retained frame. Discard its nodes too.
		return
	}
	if cap(scratch.body) > swayTreeScratchLimit || m.closed.Load() {
		return
	}
	if len(scratch.decoded) == 0 {
		resetSwayTree(&scratch.root)
	}
	if m.treeScratch.CompareAndSwap(nil, scratch) && m.closed.Load() {
		m.treeScratch.CompareAndSwap(scratch, nil)
	}
}

// Validate every identity before publishing the first window. The count lets
// list callers reserve exactly the space needed for this frame.
func validateSwayWindows(ctx context.Context, root *swayNode) (int, error) {
	_, duplicateID, count := inspectSwayWindowIDs(root, 0)
	if duplicateID != 0 {
		return 0, fmt.Errorf("window/sway: duplicate window identity %d", duplicateID)
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("window/sway: iterate canceled: %w", err)
	}
	return count, nil
}

func walkSwayWindows(ctx context.Context, root *swayNode, yield func(Info) bool) error {
	var err error
	walkTree(root, func(n *swayNode) bool {
		if cause := ctx.Err(); cause != nil {
			err = fmt.Errorf("window/sway: iterate canceled: %w", cause)
			return false
		}
		return !n.isWindow() || yield(n.windowInfo())
	})
	return err
}

// Sway positions and sizes the outer frame, but reports a normal title
// bar separately. A tab in a shared strip need not span the window.
func (n *swayNode) frame() swayRect {
	r, d := n.Rect, n.Decoration
	if r.W <= 0 || r.H <= 0 || d.H <= 0 || d.W != r.W ||
		r.Y < math.MinInt+d.H || r.H > math.MaxInt-d.H {
		return r
	}
	// Floating windows have one title bar. Its IPC position is relative to
	// the workspace, while rect is in desktop coordinates below the bar.
	if n.Type == "floating_con" || (d.X == r.X && d.Y == r.Y-d.H) {
		r.Y -= d.H
		r.H += d.H
	}
	return r
}

func (n *swayNode) windowInfo() Info {
	frame := n.frame()
	var frameGeometry, clientGeometry Geometry
	// The IPC rect starts below the title bar. Use the independently
	// reported decoration height for a floating container's own bar.
	if n.Rect.W > 0 && n.Rect.H > 0 && (n.Decoration.H == 0 || (n.Type == "floating_con" && frame.Y < n.Rect.Y)) {
		frameGeometry = observedGeometry(float64(frame.X), float64(frame.Y), float64(frame.W), float64(frame.H))
	}
	client := n.WindowRect
	// With a title bar, recent Sway reports a zero client Y offset relative
	// to the shifted rect. Older versions can report a positive offset from
	// the unshifted container for pixel borders in shared layouts.
	if n.Rect.W > 0 && n.Rect.H > 0 && (n.Decoration.H == 0 || client.Y == 0) {
		clientGeometry = observedGeometry(float64(n.Rect.X)+float64(client.X),
			float64(n.Rect.Y)+float64(client.Y), float64(client.W), float64(client.H))
	}
	var pid int32
	if n.PID > 0 && n.PID <= math.MaxInt32 {
		pid = int32(n.PID)
	}
	return Info{
		ID:              uint64(n.ID),
		NativeID:        strconv.FormatInt(n.ID, 10),
		SwayToplevel:    n.Toplevel,
		Backend:         "sway",
		DesktopIDs:      n.desktopID,
		CoordinateUnits: "logical",
		FrameGeometry:   frameGeometry,
		ClientGeometry:  clientGeometry,
		Visibility:      string(n.Visible),
		Title:           n.Name,
		AppID:           n.AppID,
		PID:             pid,
		Class:           n.WindowProperties.Class,
		X:               frame.X,
		Y:               frame.Y,
		// Zero means geometry is unknown to public callers.
		W:          max(0, frame.W),
		H:          max(0, frame.H),
		Active:     n.Focused,
		Minimized:  n.minimized,
		Fullscreen: n.Fullscreen != 0,
	}
}

// Decode discovery into exclusive storage that can be handed to the next
// read once the initial snapshot has been consumed. Keep the original frame
// only within the normal byte-for-byte comparison budget.
func initialSwayTree(raw []byte, sessionID string) (*swayTreeScratch, error) {
	tree := &swayTreeScratch{sessionID: sessionID}
	if err := decodeSwayTree(raw, &tree.root, sessionID); err != nil {
		return nil, err
	}
	if cap(raw) <= swayTreeScratchLimit/2 {
		tree.decoded = raw
	} else if cap(raw) <= swayTreeScratchLimit {
		// Reuse the receive buffer alone when two such frames would be too large.
		tree.body = raw
	}
	return tree, nil
}

func parseSwayTree(raw []byte) (*swayNode, error) {
	var root swayNode
	if err := decodeSwayTree(raw, &root, ""); err != nil {
		return nil, err
	}
	return &root, nil
}

func decodeSwayTree(raw []byte, root *swayNode, sessionID string) error {
	if !readSwaySnapshot(raw, root) {
		// Discard partial output before applying the full legacy merge rules.
		*root = swayNode{}
		if err := json.Unmarshal(raw, root); err != nil {
			return fmt.Errorf("window/sway: parse tree: %w", err)
		}
	}
	if err := validateSwayTreeRoot(*root); err != nil {
		return err
	}
	annotateSwayWorkspaces(root, sessionID)
	return nil
}

func annotateSwayWorkspaces(root *swayNode, sessionID string) {
	var desktopPrefix string
	if sessionID != "" {
		desktopPrefix = swayDesktopPrefix(sessionID)
	}
	for i := range root.Nodes {
		output := &root.Nodes[i]
		if output.Type != "output" {
			continue
		}
		for j := range output.Nodes {
			workspace := &output.Nodes[j]
			if workspace.Type != "workspace" {
				continue
			}
			scratchpad := output.Name == "__i3" && workspace.Name == "__i3_scratch"
			var desktopID string
			if output.Name != "__i3" && desktopPrefix != "" && workspace.Name != "" && workspace.ID > 0 {
				desktopID = desktopPrefix + strconv.FormatInt(workspace.ID, 10)
			}
			if !scratchpad && desktopID == "" {
				continue
			}
			walkTree(workspace, func(n *swayNode) bool {
				n.minimized = scratchpad
				n.desktopID = desktopID
				return true
			})
		}
	}
}

// resetSwayTree clears every old field before decoding another snapshot. The
// tree's exclusively owned node arrays can be reused by the JSON decoder.
func resetSwayTree(root *swayNode) {
	nodes := root.Nodes[:cap(root.Nodes)]
	floating := root.FloatingNodes[:cap(root.FloatingNodes)]
	for i := range nodes {
		resetSwayTree(&nodes[i])
	}
	for i := range floating {
		resetSwayTree(&floating[i])
	}
	*root = swayNode{Nodes: nodes[:0], FloatingNodes: floating[:0]}
}

func swayWindowInTree(ctx context.Context, tree *swayNode, id uint64) (Info, error) {
	match, duplicateID, _ := inspectSwayWindowIDs(tree, id)
	if duplicateID != 0 {
		return Info{}, fmt.Errorf("window/sway: duplicate window identity %d", duplicateID)
	}
	if err := ctx.Err(); err != nil {
		return Info{}, fmt.Errorf("window/sway: iterate canceled: %w", err)
	}
	if match != nil {
		return match.windowInfo(), nil
	}
	return Info{}, ErrWindowNotFound
}

// validateSwayTreeRoot distinguishes a valid empty compositor desktop from
// a malformed yet JSON-decodable reply. Never publish false disappearance.
func validateSwayTreeRoot(root swayNode) error {
	if root.ID <= 0 || root.Type != "root" {
		return fmt.Errorf("window/sway: invalid tree root (type=%q id=%d)", root.Type, root.ID)
	}
	return nil
}

// inspectSwayWindowIDs finds the requested node while validating every window
// identity, including those following the match.
func inspectSwayWindowIDs(root *swayNode, id uint64) (*swayNode, int64, int) {
	var inline [32]int64
	seen := inline[:0]
	var overflow map[int64]struct{}
	var match *swayNode
	var duplicateID int64
	walkTree(root, func(n *swayNode) bool {
		if !n.isWindow() {
			return true
		}
		if overflow == nil {
			if slices.Contains(seen, n.ID) {
				duplicateID = n.ID
				return false
			}
			if len(seen) < cap(seen) {
				seen = append(seen, n.ID)
			} else {
				overflow = make(map[int64]struct{}, 2*len(seen))
				for _, existing := range seen {
					overflow[existing] = struct{}{}
				}
				overflow[n.ID] = struct{}{}
			}
		} else {
			if _, exists := overflow[n.ID]; exists {
				duplicateID = n.ID
				return false
			}
			overflow[n.ID] = struct{}{}
		}
		if uint64(n.ID) == id {
			match = n
		}
		return true
	})
	return match, duplicateID, max(len(seen), len(overflow))
}

// walkTree performs a pre-order traversal of the sway tree and calls fn for each node.
// If fn returns false, traversal stops.
func walkTree(n *swayNode, fn func(*swayNode) bool) bool {
	if !fn(n) {
		return false
	}
	for i := range n.Nodes {
		if !walkTree(&n.Nodes[i], fn) {
			return false
		}
	}
	for i := range n.FloatingNodes {
		if !walkTree(&n.FloatingNodes[i], fn) {
			return false
		}
	}
	return true
}

// ActiveTitle returns the title of the currently focused window.
func (m *SwayManager) ActiveTitle(ctx context.Context) (string, error) {
	ctx = contextutil.Default(ctx)
	if m != nil && contextutil.WindowDiscoveryStartup(ctx) && !m.closed.Load() {
		if initial := m.initialTree.Swap(nil); initial != nil {
			defer m.releaseWindowTree(initial)
			return activeSwayTitle(ctx, &initial.root)
		}
	}
	tree, err := m.readWindowTree(ctx)
	if err != nil {
		return "", err
	}
	defer m.releaseWindowTree(tree)
	return activeSwayTitle(ctx, &tree.root)
}

func activeSwayTitle(ctx context.Context, root *swayNode) (string, error) {
	var title string
	focused := 0
	walkTree(root, func(n *swayNode) bool {
		if n.Focused && n.isWindow() {
			focused++
			title = n.Name
			return focused < 2
		}
		return true
	})
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return "", err
	}
	if focused > 1 {
		return "", fmt.Errorf("window/sway: multiple focused windows in compositor tree")
	}
	if focused == 0 {
		return "", fmt.Errorf("window/sway: no focused window")
	}
	return title, nil
}

// swayCmd runs checked Sway IPC commands in order.
// Hold one admission and cancellation binding across dependent commands.
// Each command still has its own deadline and must succeed before the next
// is sent. A complete rejection leaves the IPC connection synchronized.
func (m *SwayManager) swayCmd(ctx context.Context, commands ...string) error {
	var rejected error
	_, err := m.exchange(ctx, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		return swayInterruptibleExchange(ctx, conn, func() ([]byte, error) {
			var response []byte
			for _, command := range commands {
				var err error
				response, err = swayQueryInto(ctx, conn, swayMsgRunCommand, command, response)
				if err != nil {
					return nil, err
				}
				if rejected = checkSwayCommandResponse(response); rejected != nil {
					break
				}
			}
			return nil, nil
		})
	})
	if err != nil {
		return err
	}
	return rejected
}

func checkSwayCommandResponse(resp []byte) error {
	// Only the complete single-command acknowledgment can skip JSON decoding.
	// Additional results and extended replies still require all checks.
	if string(resp) == `[ { "success": true } ]` {
		return nil
	}
	var results []struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(resp, &results); err != nil {
		return fmt.Errorf("window/sway: decode response: %w", err)
	}
	if len(results) == 0 {
		return fmt.Errorf("window/sway: command returned no command result")
	}
	for _, result := range results {
		if !result.Success {
			return fmt.Errorf("window/sway: command failed: %s", result.Error)
		}
	}
	return nil
}

// Close releases the persistent IPC connection.
func (m *SwayManager) Close() error {
	if m == nil {
		return nil
	}
	// Concurrent closers must also wait for the active socket to close.
	var queryErr error
	m.closeOnce.Do(func() {
		m.closed.Store(true)
		m.initialTree.Store(nil)
		m.treeScratch.Store(nil)
		queryErr = m.interruptActiveQuery()
	})
	// Shutdown has no caller deadline to honor, so admission cannot be abandoned
	// and does not report an error: the in-flight query was already interrupted
	// above and is what releases the gate.
	release, _ := m.admit(context.Background())
	if m.conn != nil {
		queryErr = m.conn.Close()
		m.conn = nil
	}
	release()

	m.eventMu.Lock()
	m.eventCloseOnce.Do(func() {
		if m.eventStop != nil {
			close(m.eventStop)
		}
	})
	if m.eventConn != nil {
		_ = m.eventConn.Close()
		m.eventConn = nil
	}
	eventDone := m.eventDone
	m.eventMu.Unlock()
	if eventDone != nil {
		<-eventDone
	}
	return queryErr
}

func (m *SwayManager) beginQuery(cancel context.CancelFunc) bool {
	m.activeMu.Lock()
	defer m.activeMu.Unlock()
	if m.closed.Load() {
		return false
	}
	if cancel != nil {
		m.activeCancel = &cancel
	} else {
		m.activeConn = m.conn
	}
	return true
}

func (m *SwayManager) endQuery() {
	m.activeMu.Lock()
	if m.activeCancel != nil {
		m.activeCancel = nil
	} else {
		// A concurrent Close may have taken ownership of the socket.
		m.conn, m.activeConn = m.activeConn, nil
	}
	m.activeMu.Unlock()
}

func (m *SwayManager) interruptActiveQuery() error {
	m.activeMu.Lock()
	cancel, conn := m.activeCancel, m.activeConn
	m.activeConn = nil
	m.activeMu.Unlock()
	if cancel != nil {
		(*cancel)()
	}
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// Sync verifies that the Sway IPC connection is usable.
func (m *SwayManager) Sync(ctx context.Context) error {
	ctx = contextutil.Default(ctx)
	body, err := m.query(ctx, swayMsgGetVersion)
	if err != nil {
		return fmt.Errorf("window/sway: sync: %w", err)
	}
	var version struct {
		HumanReadable string `json:"human_readable"`
	}
	if err := json.Unmarshal(body, &version); err != nil || strings.TrimSpace(version.HumanReadable) == "" {
		return fmt.Errorf("window/sway: sync returned invalid compositor version")
	}
	return contextutil.ErrorWithCause(ctx)
}

// SupportedOperations returns operations supported by the selected Sway session.
func (m *SwayManager) SupportedOperations() []string {
	operations := []string{
		"discover",
		"info",
		"active-title",
		"activate",
		"move",
		"resize",
		"close",
		"minimize",
		"restore",
		"fullscreen",
		"unfullscreen",
		"list-desktops",
		"sync",
	}
	if m.workspaceActivation {
		operations = append(operations, "switch-desktop")
	}
	return operations
}

// WindowChanges returns coalesced hints from a dedicated sway IPC
// subscription. Callers must still re-read authoritative state after a hint.
func (m *SwayManager) WindowChanges() <-chan struct{} {
	if m == nil {
		return nil
	}
	m.eventOnce.Do(func() {
		m.eventMu.Lock()
		defer m.eventMu.Unlock()
		m.eventCh = make(chan struct{}, 1)
		m.eventStop = make(chan struct{})
		m.eventDone = make(chan struct{})

		if m.closed.Load() {
			close(m.eventCh)
			close(m.eventDone)
			return
		}
		go m.runWindowSubscription(m.eventStop)
	})
	return m.eventCh
}

//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (m *SwayManager) runWindowSubscription(stop <-chan struct{}) {
	defer close(m.eventDone)
	defer close(m.eventCh)

	subscriptionCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-subscriptionCtx.Done():
		}
	}()

	conn, err := m.dial(subscriptionCtx)
	if err != nil {
		return
	}
	m.eventMu.Lock()
	if m.closed.Load() {
		m.eventMu.Unlock()
		_ = conn.Close()
		return
	}
	m.eventConn = conn
	m.eventMu.Unlock()
	defer func() {
		_ = conn.Close()
		m.eventMu.Lock()
		if m.eventConn == conn {
			m.eventConn = nil
		}
		m.eventMu.Unlock()
	}()

	// Subscription setup is a protocol handshake for a caller-owned long-lived
	// stream. Bound only this handshake; the stream itself has no expiry.
	if deadlineErr := conn.SetDeadline(time.Now().Add(5 * time.Second)); deadlineErr != nil {
		return
	}
	if writeErr := writeSwayMessage(conn, swayMsgSubscribe, `["window"]`); writeErr != nil {
		return
	}
	ack, err := readSwayResponse(conn, swayMsgSubscribe)
	if err != nil {
		return
	}
	var subscribed struct {
		Success bool `json:"success"`
	}
	// The response type alone does not grant a subscription: a denied or
	// malformed acknowledgment must retire this unusable event stream.
	if err := json.Unmarshal(ack, &subscribed); err != nil || !subscribed.Success {
		return
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return
	}

	for {
		messageType, _, err := readSwayMessage(conn)
		if err != nil {
			return
		}
		// Sway IPC events share the subscription socket. Workspace, output,
		// and other notification types are not window-state changes.
		if messageType != swayEventWindow {
			continue
		}
		select {
		case m.eventCh <- struct{}{}:
		default:
		}
		select {
		case <-stop:
			return
		default:
		}
	}
}

// --- Handle-based operations ---

func (m *SwayManager) findByID(
	ctx context.Context,
	id string,
) (uint64, error) {
	numeric, err := signedNumericID(id)
	if err != nil {
		return 0, err
	}
	// Verify the window exists by iterating the tree.
	_, err = FindByID(ctx, m, numeric)
	return numeric, err
}

// ActivateByID focuses the window identified by id.
func (m *SwayManager) ActivateByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	numeric, err := signedNumericID(id)
	if err != nil {
		return err
	}
	return m.swayCmd(ctx, fmt.Sprintf("[con_id=%d] focus", int64(numeric)))
}

// RequestActivateByID selects a native ID and requests focus. The snapshot
// identifies the target for subsequent verification of the focus change.
func (m *SwayManager) RequestActivateByID(ctx context.Context, id string) (Info, error) {
	initial, _, err := m.requestActivateByID(ctx, id, false)
	return initial, err
}

// RequestActivateByIDInSession accepts an ID only from the matching Sway
// compositor. The peer check, tree read, and focus request use one IPC socket.
func (m *SwayManager) RequestActivateByIDInSession(ctx context.Context, id, expectedSession string) (Info, error) {
	numeric, idErr := signedNumericID(id)
	if idErr != nil {
		return Info{}, idErr
	}
	if expectedSession == "" {
		return Info{}, fmt.Errorf("window/sway: expected session is empty: %w", ErrInvalidArgument)
	}
	var info Info
	_, exchangeErr := m.exchange(ctx, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		actual := m.connectionSessionID(conn)
		if actual == "" {
			return nil, fmt.Errorf("window/sway: cannot establish compositor session: %w", ErrNotSupported)
		}
		if actual != expectedSession {
			return nil, fmt.Errorf("window/sway: compositor session changed")
		}
		return swayInterruptibleExchange(ctx, conn, func() ([]byte, error) {
			body, err := swayQueryInto(ctx, conn, swayMsgGetTree, "", nil)
			if err != nil {
				return nil, err
			}
			tree, err := parseSwayTree(body)
			if err != nil {
				return nil, err
			}
			info, err = swayWindowInTree(ctx, tree, numeric)
			if err != nil {
				return nil, err
			}
			info.SessionID = actual
			reply, err := swayQueryInto(ctx, conn, swayMsgRunCommand, fmt.Sprintf("[con_id=%d] focus", numeric), body)
			if err != nil {
				return nil, err
			}
			return nil, checkSwayCommandResponse(reply)
		})
	})
	if exchangeErr != nil {
		return Info{}, exchangeErr
	}
	return info, nil
}

// RequestAndObserveActivateByID submits a focus request and observes its
// result. The caller verifies that the observed window matches the original.
func (m *SwayManager) RequestAndObserveActivateByID(ctx context.Context, id string) (Info, Info, error) {
	return m.requestActivateByID(ctx, id, true)
}

//nolint:gocyclo // Fresh tree, seat and focus-event evidence must remain ordered around the activation request.
func (m *SwayManager) requestActivateByID(ctx context.Context, id string, observe bool) (Info, Info, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return Info{}, Info{}, err
	}
	numeric, err := signedNumericID(id)
	if err != nil {
		return Info{}, Info{}, err
	}
	var info Info
	var tree *swayNode
	var sessionID string
	if m != nil && contextutil.WindowDiscoveryStartup(ctx) {
		if !m.closed.Load() {
			if initial := m.initialTree.Swap(nil); initial != nil {
				tree = &initial.root
				sessionID = initial.sessionID
			}
		}
	}
	if tree != nil {
		info, err = swayWindowInTree(ctx, tree, numeric)
		info.SessionID = sessionID
	} else {
		info, err = FindByID(ctx, m, numeric)
	}
	if err != nil {
		return Info{}, Info{}, err
	}
	if !observe {
		if _, _, activateErr := m.requestSwayFocusSnapshot(ctx, numeric, info.SessionID, 0); activateErr != nil {
			return Info{}, Info{}, activateErr
		}
		return info, Info{}, nil
	}
	var latest []byte
	switch {
	case tree != nil && !info.Active:
		// The scoped CLI can use a window event for identity and a post-command
		// seat snapshot for current focus. Fall back to a tree if either lacks
		// the evidence needed to verify the result.
		current, focusErr := m.requestSwayFocusEvent(ctx, numeric, info.SessionID)
		if focusErr != nil {
			return Info{}, Info{}, focusErr
		}
		if current.ID != 0 {
			return info, current, nil
		}
		latest, sessionID, focusErr = m.swayActivationTree(ctx, info.SessionID)
		if focusErr != nil {
			return Info{}, Info{}, focusErr
		}
	case tree != nil && contextutil.SwayActivationObservation(ctx):
		// This one-shot command already identified the focused window on the
		// retained IPC connection. Sway assigns a new ID to each node, so a
		// fresh matching seat focus confirms the same window still has focus.
		seats, actual, seatsErr := m.requestSwayFocusSnapshot(ctx, numeric, info.SessionID, swayMsgGetSeats)
		if seatsErr != nil {
			return Info{}, Info{}, seatsErr
		}
		if swaySingleSeatFocused(seats, numeric) {
			current := info
			current.SessionID = actual
			return info, current, nil
		}
		latest, sessionID, seatsErr = m.swayActivationTree(ctx, info.SessionID)
		if seatsErr != nil {
			return Info{}, Info{}, seatsErr
		}
	default:
		latest, sessionID, err = m.requestSwayFocusSnapshot(ctx, numeric, info.SessionID, swayMsgGetTree)
		if err != nil {
			return Info{}, Info{}, err
		}
	}
	if tree == nil {
		tree = new(swayNode)
	} else {
		resetSwayTree(tree)
	}
	if decodeErr := decodeSwayTree(latest, tree, sessionID); decodeErr != nil {
		return Info{}, Info{}, decodeErr
	}
	current, err := swayWindowInTree(ctx, tree, numeric)
	if err != nil {
		return Info{}, Info{}, err
	}
	current.SessionID = sessionID
	return info, current, nil
}

func (m *SwayManager) swayActivationTree(ctx context.Context, expected string) ([]byte, string, error) {
	var actual string
	body, err := m.exchange(ctx, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		actual = m.connectionSessionID(conn)
		if expected != "" && actual != expected {
			return nil, fmt.Errorf("window/sway: compositor session changed during activation")
		}
		return swayInterruptibleExchange(ctx, conn, func() ([]byte, error) {
			return swayQueryInto(ctx, conn, swayMsgGetTree, "", nil)
		})
	})
	return body, actual, err
}

func (m *SwayManager) requestSwayFocusSnapshot(ctx context.Context, numeric uint64, expected string, snapshotKind uint32) ([]byte, string, error) {
	var actual string
	body, err := m.exchange(ctx, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		actual = m.connectionSessionID(conn)
		if expected != "" && actual != expected {
			return nil, fmt.Errorf("window/sway: compositor session changed during activation")
		}
		return swayInterruptibleExchange(ctx, conn, func() ([]byte, error) {
			if err := conn.SetDeadline(swayQueryDeadline(ctx)); err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var buf [80]byte
			msg := appendSwayMessage(buf[:0], swayMsgRunCommand, "[con_id="+strconv.FormatUint(numeric, 10)+"] focus")
			if snapshotKind != 0 {
				msg = appendSwayMessage(msg, snapshotKind, "")
			}
			if err := writeSwayBytes(conn, msg); err != nil {
				return nil, err
			}
			ack, err := readSwayResponse(conn, swayMsgRunCommand)
			if err != nil {
				return nil, err
			}
			if err := checkSwayCommandResponse(ack); err != nil {
				return nil, err
			}
			if snapshotKind == 0 {
				return nil, nil
			}
			return readSwayResponse(conn, snapshotKind)
		})
	})
	return body, actual, err
}

func (m *SwayManager) requestSwayFocusEvent(ctx context.Context, id uint64, expected string) (Info, error) {
	ctx = contextutil.Default(ctx)
	var current Info
	_, err := m.exchangeConnection(ctx, true, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		actual := m.connectionSessionID(conn)
		if expected != "" && actual != expected {
			return nil, fmt.Errorf("window/sway: compositor session changed during activation")
		}
		// Subscription makes this connection single-use, so cancel by
		// closing it. No subsequent query can race to reuse its deadline.
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		if err := conn.SetDeadline(swayQueryDeadline(ctx)); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var buffer [96]byte
		var command [40]byte
		focus := append(command[:0], "[con_id="...)
		focus = strconv.AppendUint(focus, id, 10)
		focus = append(focus, "] focus"...)
		request := appendSwayMessage(buffer[:0], swayMsgSubscribe, `["window"]`)
		request = appendSwayMessage(request, swayMsgRunCommand, string(focus))
		request = appendSwayMessage(request, swayMsgGetSeats, "")
		if err := writeSwayBytes(conn, request); err != nil {
			return nil, err
		}
		var err error
		current, err = readSwayFocusReplies(conn, id)
		current.SessionID = actual
		return nil, err
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Info{}, ctxErr
	}
	return current, err
}

//nolint:gocyclo // Focus events and IPC replies arrive in multiple valid orders; the receive loop distinguishes each case.
func readSwayFocusReplies(conn net.Conn, id uint64) (Info, error) {
	reply, err := readSwayResponse(conn, swayMsgSubscribe)
	if err != nil {
		return Info{}, err
	}
	var subscription struct{ Success bool }
	subscribed := json.Unmarshal(reply, &subscription) == nil && subscription.Success
	var observed swayNode
	acknowledged := false
	for {
		kind, body, err := readSwayMessage(conn)
		if err != nil {
			return Info{}, err
		}
		switch kind {
		case swayMsgRunCommand:
			if acknowledged {
				return Info{}, fmt.Errorf("window/sway: duplicate focus acknowledgment")
			}
			if err := checkSwayCommandResponse(body); err != nil {
				return Info{}, err
			}
			acknowledged = true
		case swayEventWindow:
			if !subscribed {
				continue
			}
			var event struct {
				Change    string
				Container swayNode
			}
			if err := json.Unmarshal(body, &event); err != nil {
				observed = swayNode{}
			} else if event.Change == "focus" && uint64(event.Container.ID) == id && event.Container.isWindow() {
				observed = event.Container
			} else if uint64(event.Container.ID) == id || event.Change == "focus" {
				observed = swayNode{}
			}
		case swayMsgGetSeats:
			if !acknowledged {
				return Info{}, fmt.Errorf("window/sway: seat snapshot preceded focus acknowledgment")
			}
			if observed.ID == 0 || !swaySingleSeatFocused(body, id) {
				return Info{}, nil
			}
			observed.Focused = true
			return observed.windowInfo(), nil
		default:
			return Info{}, fmt.Errorf("window/sway: unexpected focus response type %d", kind)
		}
	}
}

func swaySingleSeatFocused(body []byte, id uint64) bool {
	var seats []struct{ Focus uint64 }
	// With multiple seats, use the tree's default-seat focus indicator.
	return json.Unmarshal(body, &seats) == nil && len(seats) == 1 && seats[0].Focus == id
}

// MoveByID positions the window identified by id.
func (m *SwayManager) MoveByID(ctx context.Context, id string, x, y int) error {
	return m.MoveWindowIf(ctx, id, x, y, nil)
}

// MoveWindowIf verifies a current target before changing its geometry.
func (m *SwayManager) MoveWindowIf(ctx context.Context, id string, x, y int, validate func(Info) error) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Sway's geometry protocol uses signed 32-bit coordinates. Validate before
	// discovery or the preceding floating-enable operation so an impossible
	// move cannot leave the target in an unexpectedly floating state.
	if x < -2147483648 || x > 2147483647 || y < -2147483648 || y > 2147483647 {
		return fmt.Errorf("window/sway: invalid move coordinates (%d,%d): %w", x, y, ErrInvalidArgument)
	}
	return m.changeFloatingGeometry(ctx, id, "move absolute position "+strconv.Itoa(x)+" "+strconv.Itoa(y), validate)
}

// ResizeByID resizes the window identified by id.
func (m *SwayManager) ResizeByID(ctx context.Context, id string, width, height int) error {
	return m.ResizeWindowIf(ctx, id, width, height, nil)
}

// ResizeWindowIf verifies a current target before changing its geometry.
func (m *SwayManager) ResizeWindowIf(ctx context.Context, id string, width, height int, validate func(Info) error) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Sway resize commands require positive, representable dimensions. Reject
	// them before the tree lookup or floating-mode mutation so an invalid
	// request can never partially change the target window.
	if width <= 0 || height <= 0 || width > 2147483647 || height > 2147483647 {
		return fmt.Errorf("window/sway: invalid resize dimensions %dx%d", width, height)
	}
	return m.changeFloatingGeometry(ctx, id, "resize set "+strconv.Itoa(width)+" "+strconv.Itoa(height), validate)
}

func (m *SwayManager) changeFloatingGeometry(ctx context.Context, id string, command string, validate func(Info) error) error {
	info, err := m.InfoByID(ctx, id)
	if err != nil {
		return err
	}
	if validate != nil {
		if err := validate(info); err != nil {
			return err
		}
	}
	selector := "[con_id=" + strconv.FormatUint(info.ID, 10) + "] "
	return m.swayCmd(ctx, selector+"floating enable", selector+command)
}

// CloseWindowByID closes the window identified by id.
func (m *SwayManager) CloseWindowByID(ctx context.Context, id string) error {
	return m.CloseWindowIf(ctx, id, nil)
}

// CloseWindowIf checks the compositor's current window before requesting close.
// The caller may reject the snapshot, for example when a handle's identity has changed.
func (m *SwayManager) CloseWindowIf(ctx context.Context, id string, validate func(Info) error) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	numeric, err := signedNumericID(id)
	if err != nil {
		return err
	}
	info, err := FindByID(ctx, m, numeric)
	if err != nil {
		return err
	}
	if validate != nil {
		if err := validate(info); err != nil {
			return err
		}
	}
	return m.requestClose(ctx, numeric)
}

// RequestCloseByID selects a window directly by its numeric ID and requests
// close. It has no previously selected handle whose identity needs refreshing.
func (m *SwayManager) RequestCloseByID(ctx context.Context, id string) (Info, error) {
	info, err := m.swayCloseTarget(ctx, id)
	if err != nil {
		return Info{}, err
	}
	if err := m.requestClose(ctx, info.ID); err != nil {
		return Info{}, err
	}
	return info, nil
}

func (m *SwayManager) swayCloseTarget(ctx context.Context, id string) (Info, error) {
	ctx = contextutil.Default(ctx)
	numeric, err := signedNumericID(id)
	if err != nil {
		return Info{}, err
	}
	if contextutil.WindowDiscoveryStartup(ctx) {
		return m.InitialWindowByID(ctx, numeric)
	}
	return FindByID(ctx, m, numeric)
}

// RequestAndObserveCloseByID listens for the target's close event on the
// command socket. A fresh tree still establishes disappearance.
func (m *SwayManager) RequestAndObserveCloseByID(ctx context.Context, id string) (Info, bool, error) {
	info, err := m.swayCloseTarget(ctx, id)
	if err != nil {
		return Info{}, false, err
	}
	raw, err := m.exchangeConnection(ctx, true, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		// The close observer resets its read deadline after the event. Closing
		// this one-shot socket keeps cancellation from racing with that reset.
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		reply, observationErr := requestSwayCloseObservation(ctx, conn, info.ID)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return reply, observationErr
	})
	if err != nil || raw == nil {
		return info, false, err
	}
	tree, err := parseSwayTree(raw)
	if err != nil {
		return info, false, err
	}
	_, err = swayWindowInTree(ctx, tree, info.ID)
	if errors.Is(err, ErrWindowNotFound) {
		return info, true, nil
	}
	return info, false, err
}

//nolint:gocyclo // Subscription, command response and disappearance evidence are correlated in one IPC transaction.
func requestSwayCloseObservation(ctx context.Context, conn net.Conn, id uint64) ([]byte, error) {
	deadline := swayQueryDeadline(ctx)
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var buffer [80]byte
	request := appendSwayMessage(buffer[:0], swayMsgSubscribe, `["window"]`)
	request = appendSwayMessage(request, swayMsgRunCommand, "[con_id="+strconv.FormatUint(id, 10)+"] kill")
	if err := writeSwayBytes(conn, request); err != nil {
		return nil, err
	}
	reply, err := readSwayResponse(conn, swayMsgSubscribe)
	if err != nil {
		return nil, err
	}
	var subscription struct{ Success bool }
	subscribed := json.Unmarshal(reply, &subscription) == nil && subscription.Success
	var acknowledged, observed bool
	for !acknowledged || subscribed && !observed {
		kind, body, err := readSwayMessage(conn)
		if err != nil {
			var timeout net.Error
			if acknowledged && errors.As(err, &timeout) && timeout.Timeout() && ctx.Err() == nil {
				return nil, nil // The caller can continue verification through the ordinary wait.
			}
			return nil, err
		}
		switch kind {
		case swayMsgRunCommand:
			if acknowledged {
				return nil, fmt.Errorf("window/sway: duplicate close acknowledgment")
			}
			if err := checkSwayCommandResponse(body); err != nil {
				return nil, err
			}
			acknowledged = true
			if subscribed && !observed {
				now := time.Now()
				eventDeadline := now.Add(5 * time.Millisecond)
				if verifyBy, ok := contextutil.SwayCloseVerificationDeadline(ctx); ok {
					// Reuse the subscription for clients that complete their close asynchronously.
					eventDeadline = earliestSwayDeadline(verifyBy, now.Add(50*time.Millisecond))
				}
				if err := conn.SetReadDeadline(earliestSwayDeadline(deadline, eventDeadline)); err != nil {
					return nil, err
				}
			}
		case swayEventWindow:
			var event struct {
				Change    string
				Container struct{ ID uint64 }
			}
			if subscribed && json.Unmarshal(body, &event) == nil && event.Change == "close" && event.Container.ID == id {
				observed = true
			}
		default:
			return nil, fmt.Errorf("window/sway: unexpected close response type %d", kind)
		}
	}
	if !observed {
		return nil, nil
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	if err := writeSwayMessage(conn, swayMsgGetTree, ""); err != nil {
		return nil, err
	}
	for {
		kind, body, err := readSwayMessage(conn)
		if err != nil || kind == swayMsgGetTree {
			return body, err
		}
		if kind != swayEventWindow {
			return nil, fmt.Errorf("window/sway: unexpected close response type %d", kind)
		}
	}
}

func earliestSwayDeadline(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (m *SwayManager) requestClose(ctx context.Context, id uint64) error {
	return m.swayCmd(ctx, fmt.Sprintf("[con_id=%d] kill", int64(id)))
}

// MinimizeByID moves the window identified by id to the scratchpad.
func (m *SwayManager) MinimizeByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	numeric, err := m.findByID(ctx, id)
	if err != nil {
		return err
	}
	return m.swayCmd(ctx, fmt.Sprintf("[con_id=%d] move scratchpad", int64(numeric)))
}

// MaximizeByID reports that Sway does not expose a distinct maximize
// operation; its fullscreen mode is exposed separately via FullscreenByID.
func (m *SwayManager) MaximizeByID(_ context.Context, _ string) error {
	return ErrNotSupported
}

// FullscreenByID enables fullscreen mode for the window identified by id.
func (m *SwayManager) FullscreenByID(ctx context.Context, id string) error {
	return m.SetFullscreenIf(ctx, id, true, nil)
}

// UnfullscreenByID disables fullscreen mode for the window identified by id.
func (m *SwayManager) UnfullscreenByID(ctx context.Context, id string) error {
	return m.SetFullscreenIf(ctx, id, false, nil)
}

// SetFullscreenIf verifies a current target before changing its fullscreen state.
func (m *SwayManager) SetFullscreenIf(ctx context.Context, id string, enabled bool, validate func(Info) error) error {
	ctx = contextutil.Default(ctx)
	info, err := m.InfoByID(ctx, id)
	if err != nil {
		return err
	}
	if validate != nil {
		if err := validate(info); err != nil {
			return err
		}
	}
	mode := "disable"
	if enabled {
		mode = "enable"
	}
	return m.swayCmd(ctx, "[con_id="+strconv.FormatUint(info.ID, 10)+"] fullscreen "+mode)
}

// RestoreByID returns a minimized window to the current workspace.
func (m *SwayManager) RestoreByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	numeric, idErr := signedNumericID(id)
	if idErr != nil {
		return idErr
	}
	_, err := m.exchange(ctx, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		return swayInterruptibleExchange(ctx, conn, func() ([]byte, error) {
			body, err := swayQueryInto(ctx, conn, swayMsgGetTree, "", nil)
			if err != nil {
				return nil, err
			}
			tree, err := parseSwayTree(body)
			if err != nil {
				return nil, err
			}
			info, err := swayWindowInTree(ctx, tree, numeric)
			if err != nil || !info.Minimized {
				return nil, err
			}
			if swayRestoreWouldExitFullscreen(tree) {
				return nil, fmt.Errorf("window/sway: fullscreen prevents restoring the window safely")
			}
			containerID, err := swayScratchpadContainerID(tree, numeric)
			if err != nil {
				return nil, err
			}
			reply, err := swayQueryInto(ctx, conn, swayMsgRunCommand, fmt.Sprintf("[con_id=%d] move container to workspace current", containerID), body)
			if err != nil {
				return nil, err
			}
			return nil, checkSwayCommandResponse(reply)
		})
	})
	return err
}

func swayScratchpadContainerID(tree *swayNode, windowID uint64) (int64, error) {
	var id int64
	walkTree(tree, func(n *swayNode) bool {
		if n.Type != "workspace" || !n.minimized {
			return true
		}
		// Sway minimizes a floating split together. Restore the same
		// container so moving one member does not split up the group.
		for _, children := range [][]swayNode{n.Nodes, n.FloatingNodes} {
			for i := range children {
				if !walkTree(&children[i], func(child *swayNode) bool {
					return !child.isWindow() || uint64(child.ID) != windowID
				}) {
					id = children[i].ID
					return false
				}
			}
		}
		return true
	})
	if id <= 0 {
		return 0, fmt.Errorf("window/sway: invalid scratchpad container for window %d", windowID)
	}
	return id, nil
}

func swayRestoreWouldExitFullscreen(tree *swayNode) bool {
	// Only the focused workspace's local fullscreen can be affected, but
	// global fullscreen can span the whole tree.
	hasFocus, hasFullscreen := false, false
	completed := walkTree(tree, func(n *swayNode) bool {
		if n.Fullscreen == 2 {
			return false
		}
		if n.Type != "workspace" || n.minimized {
			return true
		}
		focused, fullscreen := n.Focused, false
		walkTree(n, func(child *swayNode) bool {
			focused = focused || child.Focused
			fullscreen = fullscreen || child != n && child.Fullscreen == 1
			return !focused || !fullscreen
		})
		hasFocus = hasFocus || focused
		hasFullscreen = hasFullscreen || fullscreen
		return !focused || !fullscreen
	})
	// A layer surface can hold keyboard focus without a focused tree node.
	return !completed || !hasFocus && hasFullscreen
}

// InfoByID returns fresh information for the window identified by id.
func (m *SwayManager) InfoByID(ctx context.Context, id string) (Info, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	numeric, err := signedNumericID(id)
	if err != nil {
		return Info{}, err
	}
	return FindByID(ctx, m, numeric)
}

var swayDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
	ctx = contextutil.Default(ctx)
	dialer := net.Dialer{Timeout: swayDialTimeout(ctx)}
	conn, err := dialer.DialUnix(ctx, network, nil, &net.UnixAddr{Net: network, Name: address})
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func swayDialTimeout(ctx context.Context) time.Duration {
	if _, ok := contextutil.Default(ctx).Deadline(); ok {
		return 0
	}
	return 5 * time.Second
}

func swayQueryConnContext(ctx context.Context, conn net.Conn, msgType uint32, payload string) ([]byte, error) {
	return swayInterruptibleExchange(ctx, conn, func() ([]byte, error) {
		return swayQueryConn(ctx, conn, msgType, payload)
	})
}

func swayInterruptibleExchange(ctx context.Context, conn net.Conn, exchange func() ([]byte, error)) ([]byte, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, fmt.Errorf("window/sway: connection is nil")
	}
	// Join an interrupt already in flight before the next query can reuse
	// the connection and set its own deadline.
	var callback sync.WaitGroup
	callback.Add(1)
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
		callback.Done()
	})
	data, err := exchange()
	if !stop() {
		callback.Wait()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return data, err
}
