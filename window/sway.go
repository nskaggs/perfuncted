package window

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
)

// swayMagic is the fixed 6-byte header prefix for all sway IPC messages.
var swayMagic = [6]byte{'i', '3', '-', 'i', 'p', 'c'}

const (
	swayMsgRunCommand = 0
	swayMsgSubscribe  = 2
	swayMsgGetTree    = 4
	swayMsgGetVersion = 7
)

// swayNode is the recursive JSON tree node returned by GET_TREE.
type swayNode struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	AppID            string `json:"app_id"`
	PID              int64  `json:"pid"`
	Window           uint32 `json:"window"`
	WindowProperties struct {
		Class string `json:"class"`
	} `json:"window_properties"`
	Type          string     `json:"type"`
	Rect          swayRect   `json:"rect"`
	Focused       bool       `json:"focused"`
	Fullscreen    int        `json:"fullscreen_mode"`
	Nodes         []swayNode `json:"nodes"`
	FloatingNodes []swayNode `json:"floating_nodes"`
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
	sock string
	// gate admits one IPC round-trip at a time and protects conn. Admission is a
	// channel rather than a mutex because a query holds the gate across a socket
	// round-trip: with a mutex a caller whose deadline passed while another query
	// was in flight would block on admission until that query finished, even
	// though it has no reason to wait for work it no longer wants.
	gateOnce sync.Once
	gate     chan struct{}
	conn     net.Conn
	activeMu sync.Mutex
	// Keep the exported manager comparable, as in v2.0.0.
	activeCancel *context.CancelFunc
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

// admit takes the IPC gate, reporting the context error if ctx ends before the
// gate is free. The returned release func must be called once admission is done.
func (m *SwayManager) admit(ctx context.Context) (func(), error) {
	m.gateOnce.Do(func() {
		m.gate = make(chan struct{}, 1)
		m.gate <- struct{}{}
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.gate:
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
	sock := rt.Get("SWAYSOCK")
	if sock != "" {
		if err := swayQueryOnceContext(ctx, sock, swayMsgGetTree, ""); err == nil {
			return &SwayManager{sock: sock}, nil
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}
	rdir := rt.Get("XDG_RUNTIME_DIR")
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
		if err := swayQueryOnceContext(ctx, m, swayMsgGetTree, ""); err == nil {
			return &SwayManager{sock: m}, nil
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}
	return nil, fmt.Errorf("window/sway: no reachable sway IPC socket found (set SWAYSOCK or start sway)")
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

	if err := writeSwayMessage(conn, msgType, payload); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	body, err := readSwayResponse(conn, msgType)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, err
	}
	return body, nil
}

func writeSwayMessage(conn net.Conn, msgType uint32, payload string) error {
	if conn == nil {
		return fmt.Errorf("window/sway: connection is nil")
	}
	pb := []byte(payload)
	if uint64(len(pb)) > uint64(^uint32(0))-14 {
		return fmt.Errorf("window/sway: payload is too large: %d bytes", len(pb))
	}
	msg := make([]byte, 14+len(pb))
	copy(msg[0:6], swayMagic[:])
	binary.LittleEndian.PutUint32(msg[6:10], uint32(len(pb)))
	binary.LittleEndian.PutUint32(msg[10:14], msgType)
	copy(msg[14:], pb)
	n, err := conn.Write(msg)
	if err != nil {
		return err
	}
	if n != len(msg) {
		return io.ErrShortWrite
	}
	return nil
}

func readSwayHeader(conn net.Conn) (uint32, uint32, error) {
	var hdr [14]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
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
	body := make([]byte, bodyLen)
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, err
	}
	return body, nil
}

func readSwayMessage(conn net.Conn) (uint32, []byte, error) {
	messageType, bodyLen, err := readSwayHeader(conn)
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
	messageType, bodyLen, err := readSwayHeader(conn)
	if err != nil {
		return nil, err
	}
	if messageType != expectedType {
		return nil, fmt.Errorf("unexpected response type %d (want %d)", messageType, expectedType)
	}
	return readSwayBody(conn, bodyLen)
}

func (m *SwayManager) query(ctx context.Context, msgType uint32, payload string) ([]byte, error) {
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
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if !m.beginQuery(cancel) {
		return nil, fmt.Errorf("window/sway: manager is closed: %w", net.ErrClosed)
	}
	defer m.endQuery()

	if m.conn == nil {
		conn, dialErr := swayDialContext(ctx, "unix", m.sock)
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

	conn := m.conn
	body, err := swayQueryConnContext(ctx, conn, msgType, payload)
	if m.closed.Load() {
		err = net.ErrClosed
	}
	if err != nil {
		if !m.closed.Load() && m.conn == conn {
			_ = conn.Close()
			m.conn = nil
		}
		return nil, err
	}
	return body, nil
}

// List returns all visible windows (leaf containers) in the sway tree.
func (m *SwayManager) List(ctx context.Context) ([]Info, error) {
	var out []Info
	for win, err := range m.IterateWindows(ctx) {
		if err != nil {
			return nil, err
		}
		out = append(out, win)
	}
	return out, nil
}

// IterateWindows returns an iterator over all visible windows in the sway tree.
func (m *SwayManager) IterateWindows(ctx context.Context) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		ctx = contextutil.Default(ctx)
		raw, err := m.query(ctx, swayMsgGetTree, "")
		if err != nil {
			yield(Info{}, fmt.Errorf("window/sway: get_tree: %w", err))
			return
		}
		if err := ctx.Err(); err != nil {
			yield(Info{}, fmt.Errorf("window/sway: iterate canceled: %w", err))
			return
		}
		var root swayNode
		if err := json.Unmarshal(raw, &root); err != nil {
			yield(Info{}, fmt.Errorf("window/sway: parse tree: %w", err))
			return
		}
		if err := validateSwayTreeRoot(root); err != nil {
			yield(Info{}, err)
			return
		}

		if duplicateID := duplicateSwayWindowID(&root); duplicateID != 0 {
			yield(Info{}, fmt.Errorf("window/sway: duplicate window identity %d", duplicateID))
			return
		}
		if err := ctx.Err(); err != nil {
			yield(Info{}, fmt.Errorf("window/sway: iterate canceled: %w", err))
			return
		}
		_ = walkTree(&root, func(n *swayNode) bool {
			if err := ctx.Err(); err != nil {
				yield(Info{}, fmt.Errorf("window/sway: iterate canceled: %w", err))
				return false
			}
			if n.isWindow() {
				var pid int32
				if n.PID > 0 && n.PID <= math.MaxInt32 {
					pid = int32(n.PID)
				}
				info := Info{
					ID:       uint64(n.ID),
					NativeID: strconv.FormatInt(n.ID, 10),
					Title:    n.Name,
					AppID:    n.AppID,
					PID:      pid,
					Class:    n.WindowProperties.Class,
					X:        n.Rect.X,
					Y:        n.Rect.Y,
					// A malformed Sway tree can report negative dimensions.
					// Zero means geometry is unknown to public callers.
					W:          max(0, n.Rect.W),
					H:          max(0, n.Rect.H),
					Active:     n.Focused,
					Fullscreen: n.Fullscreen != 0,
				}
				if !yield(info, nil) {
					return false
				}
			}
			return true
		})
	}
}

// validateSwayTreeRoot distinguishes a valid empty compositor desktop from
// a malformed yet JSON-decodable reply. Never publish false disappearance.
func validateSwayTreeRoot(root swayNode) error {
	if root.ID <= 0 || root.Type != "root" {
		return fmt.Errorf("window/sway: invalid tree root (type=%q id=%d)", root.Type, root.ID)
	}
	return nil
}

// duplicateSwayWindowID validates all actionable handles before the iterator
// emits anything. Compositor tree corruption must not create ambiguous IDs.
func duplicateSwayWindowID(root *swayNode) int64 {
	seen := make(map[int64]struct{})
	var duplicateID int64
	walkTree(root, func(n *swayNode) bool {
		if !n.isWindow() {
			return true
		}
		if _, exists := seen[n.ID]; exists {
			duplicateID = n.ID
			return false
		}
		seen[n.ID] = struct{}{}
		return true
	})
	return duplicateID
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
	raw, err := m.query(ctx, swayMsgGetTree, "")
	if err != nil {
		return "", fmt.Errorf("window/sway: get_tree: %w", err)
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return "", err
	}
	var root swayNode
	if err := json.Unmarshal(raw, &root); err != nil {
		return "", fmt.Errorf("window/sway: parse tree: %w", err)
	}
	if err := validateSwayTreeRoot(root); err != nil {
		return "", err
	}
	var title string
	focused := 0
	walkTree(&root, func(n *swayNode) bool {
		if n.Focused && n.isWindow() {
			focused++
			title = n.Name
			return focused < 2
		}
		return true
	})
	if err := ctx.Err(); err != nil {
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

// swayCmd runs a sway IPC command and returns an error if sway reports failure.
func (m *SwayManager) swayCmd(ctx context.Context, cmd string) error {
	resp, err := m.query(ctx, swayMsgRunCommand, cmd)
	if err != nil {
		return err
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
	m.signalClosed()
	m.interruptActiveQuery()
	// Shutdown has no caller deadline to honor, so admission cannot be abandoned
	// and does not report an error: the in-flight query was already interrupted
	// above and is what releases the gate.
	release, _ := m.admit(context.Background())
	var queryErr error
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

func (m *SwayManager) signalClosed() {
	m.closeOnce.Do(func() { m.closed.Store(true) })
}

func (m *SwayManager) beginQuery(cancel context.CancelFunc) bool {
	m.activeMu.Lock()
	defer m.activeMu.Unlock()
	if m.closed.Load() {
		return false
	}
	m.activeCancel = &cancel
	return true
}

func (m *SwayManager) endQuery() {
	m.activeMu.Lock()
	m.activeCancel = nil
	m.activeMu.Unlock()
}

func (m *SwayManager) interruptActiveQuery() {
	m.activeMu.Lock()
	cancel := m.activeCancel
	m.activeMu.Unlock()
	if cancel != nil {
		(*cancel)()
	}
}

// Sync verifies that the Sway IPC connection is usable.
func (m *SwayManager) Sync(ctx context.Context) error {
	ctx = contextutil.Default(ctx)
	body, err := m.query(ctx, swayMsgGetVersion, "")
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

// SupportedOperations returns operations supported by Sway IPC.
func (m *SwayManager) SupportedOperations() []string {
	return []string{
		"discover",
		"info",
		"active-title",
		"activate",
		"move",
		"resize",
		"close",
		"minimize",
		"fullscreen",
	}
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

	conn, err := swayDialContext(subscriptionCtx, "unix", m.sock)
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
		if messageType != (1<<31 | 3) {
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

// MoveByID positions the window identified by id.
func (m *SwayManager) MoveByID(ctx context.Context, id string, x, y int) error {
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
	ctx = contextutil.Default(ctx)
	numeric, err := m.findByID(ctx, id)
	if err != nil {
		return err
	}
	if err := m.swayCmd(ctx, fmt.Sprintf("[con_id=%d] floating enable", int64(numeric))); err != nil {
		return err
	}
	return m.swayCmd(ctx, "[con_id="+strconv.FormatInt(int64(numeric), 10)+"] move position "+strconv.Itoa(x)+" "+strconv.Itoa(y))
}

// ResizeByID resizes the window identified by id.
func (m *SwayManager) ResizeByID(ctx context.Context, id string, width, height int) error {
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
	numeric, err := m.findByID(ctx, id)
	if err != nil {
		return err
	}
	if err := m.swayCmd(ctx, fmt.Sprintf("[con_id=%d] floating enable", int64(numeric))); err != nil {
		return err
	}
	return m.swayCmd(ctx, "[con_id="+strconv.FormatInt(int64(numeric), 10)+"] resize set "+strconv.Itoa(width)+" "+strconv.Itoa(height))
}

// CloseWindowByID closes the window identified by id.
func (m *SwayManager) CloseWindowByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	numeric, err := m.findByID(ctx, id)
	if err != nil {
		return err
	}
	return m.swayCmd(ctx, fmt.Sprintf("[con_id=%d] kill", int64(numeric)))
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
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	numeric, err := m.findByID(ctx, id)
	if err != nil {
		return err
	}
	return m.swayCmd(ctx, fmt.Sprintf("[con_id=%d] fullscreen enable", int64(numeric)))
}

// UnfullscreenByID disables fullscreen mode for the window identified by id.
func (m *SwayManager) UnfullscreenByID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	numeric, err := m.findByID(ctx, id)
	if err != nil {
		return err
	}
	return m.swayCmd(ctx, fmt.Sprintf("[con_id=%d] fullscreen disable", int64(numeric)))
}

// RestoreByID reports that Sway does not expose a separate restore operation.
func (m *SwayManager) RestoreByID(_ context.Context, _ string) error {
	return ErrNotSupported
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
	return dialer.DialContext(ctx, network, address)
}

func swayDialTimeout(ctx context.Context) time.Duration {
	if _, ok := contextutil.Default(ctx).Deadline(); ok {
		return 0
	}
	return 5 * time.Second
}

func swayQueryOnceContext(ctx context.Context, sock string, msgType uint32, payload string) error {
	ctx = contextutil.Default(ctx)
	conn, err := swayDialContext(ctx, "unix", sock)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer conn.Close()
	body, err := swayQueryConnContext(ctx, conn, msgType, payload)
	if err != nil {
		return err
	}
	if msgType == swayMsgGetTree {
		// An IPC peer that echoes the expected message type is not proof
		// of a running Sway compositor. Require a recognizable root tree
		// before accepting a runtime socket for later window operations.
		var tree swayNode
		if err := json.Unmarshal(body, &tree); err != nil {
			return fmt.Errorf("window/sway: invalid compositor tree: %w", err)
		}
		if tree.ID <= 0 || tree.Type != "root" {
			return fmt.Errorf("window/sway: compositor tree has no valid root")
		}
	}
	return ctx.Err()
}

func swayQueryConnContext(ctx context.Context, conn net.Conn, msgType uint32, payload string) ([]byte, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, fmt.Errorf("window/sway: connection is nil")
	}
	callbackDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
		close(callbackDone)
	})
	data, err := swayQueryConn(ctx, conn, msgType, payload)
	if !stop() {
		<-callbackDone
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return data, err
}
