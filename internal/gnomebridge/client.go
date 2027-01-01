//go:build linux
// +build linux

package gnomebridge

import (
	"context"
	"errors"
	"fmt"
	"image"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
)

type objectCaller interface {
	CallWithContext(context.Context, string, dbus.Flags, ...any) *dbus.Call
}

// signalSubscription is the connection surface a signal subscription needs:
// registering and releasing a match rule, attaching and detaching a delivery
// channel, capability queries, and shutdown. Isolating it from *dbus.Conn lets
// the subscription lifecycle be exercised without a session bus.
type signalSubscription interface {
	AddMatchSignalContext(context.Context, ...dbus.MatchOption) error
	RemoveMatchSignalContext(context.Context, ...dbus.MatchOption) error
	Signal(chan<- *dbus.Signal)
	RemoveSignal(chan<- *dbus.Signal)
	SupportsUnixFDs() bool
	Close() error
}

// Client is a typed client for the explicit GNOME bridge interfaces. It does
// not expose an arbitrary method/property dispatcher.
type Client struct {
	conn       signalSubscription
	obj        objectCaller
	shell      objectCaller
	bus        objectCaller // Set for persistent input sessions.
	peer       string       // Negotiated unique name, immutable after setup.
	ownership  *atomic.Uint64
	ownerEpoch uint64
	// supportsFDs is set for test transports; real connections use the
	// capability advertised by the underlying D-Bus transport.
	supportsFDs bool

	mu           sync.Mutex
	closed       bool
	peerLost     bool
	closeErr     error
	closeDone    chan struct{}
	protocol     uint32
	extensionVer string
	shellVer     string
	caps         []string
}

// NewClientForBus connects to addr and negotiates protocol version. The
// address is required so an explicit target cannot accidentally use the
// caller's unrelated process session bus.
func NewClientForBus(ctx context.Context, addr string) (*Client, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if addr == "" {
		return nil, fmt.Errorf("%w: D-Bus session address is unset", ErrUnavailable)
	}
	// Negotiation must not hang indefinitely when callers pass a
	// background context from OpenRuntime probes or session setup.
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		// This direct-client safety ceiling is used only when a caller does
		// not supply a deadline. Session capability operations always pass
		// their effective TimeoutPolicy deadline before reaching the bridge.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	var ownership *atomic.Uint64
	var options []dbus.ConnOption
	if contextutil.PersistentInput(ctx) {
		ownership = new(atomic.Uint64)
		options = append(options, dbus.WithIncomingInterceptor(func(msg *dbus.Message) {
			if msg.Type == dbus.TypeSignal &&
				msg.Headers[dbus.FieldSender].Value() == "org.freedesktop.DBus" &&
				msg.Headers[dbus.FieldInterface].Value() == "org.freedesktop.DBus" &&
				msg.Headers[dbus.FieldMember].Value() == "NameOwnerChanged" &&
				len(msg.Body) == 3 && msg.Body[0] == BusName {
				ownership.Add(1)
			}
		}))
	}
	conn, err := dbusutil.ConnectContext(ctx, addr, options...)
	if err != nil {
		return nil, fmt.Errorf("gnome bridge: session bus: %w", err)
	}
	hasService, err := dbusutil.HasServiceContext(ctx, conn, BusName)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("gnome bridge: inspect session bus: %w", err), conn.Close())
	}
	if !hasService {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: %s is not on the session bus", ErrUnavailable, BusName)
	}
	client, err := newClient(ctx, conn, ownership)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return client, nil
}

func newClient(ctx context.Context, conn *dbus.Conn, ownership *atomic.Uint64) (*Client, error) {
	c := &Client{conn: conn, supportsFDs: conn.SupportsUnixFDs(), closeDone: make(chan struct{})}
	dest := BusName
	if ownership != nil {
		err := conn.AddMatchSignalContext(ctx,
			dbus.WithMatchSender("org.freedesktop.DBus"),
			dbus.WithMatchInterface("org.freedesktop.DBus"),
			dbus.WithMatchMember("NameOwnerChanged"),
			dbus.WithMatchArg(0, BusName))
		if err != nil {
			return nil, fmt.Errorf("gnome bridge: watch persistent peer: %w", err)
		}
		c.ownership, c.ownerEpoch = ownership, ownership.Load()
		c.bus = conn.BusObject()
		peer, err := bridgeNameOwner(ctx, c.bus)
		if err != nil {
			return nil, fmt.Errorf("gnome bridge: resolve persistent peer: %w", err)
		}
		c.peer = peer
		// Even a change after an ownership check cannot route a call to
		// the replacement. Cleanup uses the same pinned destination.
		dest = peer
	}
	c.obj = conn.Object(dest, dbus.ObjectPath(ObjectPath))
	c.shell = conn.Object(dest, "/org/gnome/Shell/Introspect")
	if err := negotiate(ctx, c); err != nil {
		return nil, err
	}
	return c, nil
}

func bridgeNameOwner(ctx context.Context, bus objectCaller) (string, error) {
	var owner string
	err := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, BusName).Store(&owner)
	if err == nil && !strings.HasPrefix(owner, ":") {
		err = errors.New("session bus returned an invalid unique owner")
	}
	return owner, err
}

func (c *Client) checkPersistentPeer(ctx context.Context) error {
	if c.bus == nil {
		return nil
	}
	c.mu.Lock()
	lost := c.peerLost
	c.mu.Unlock()
	if !lost {
		owner, err := bridgeNameOwner(ctx, c.bus)
		var busErr dbus.Error
		switch {
		case err == nil && owner == c.peer && c.ownership.Load() == c.ownerEpoch:
			return nil
		case err != nil && (!errors.As(err, &busErr) || busErr.Name != "org.freedesktop.DBus.Error.NameHasNoOwner"):
			return fmt.Errorf("gnome bridge: check persistent peer: %w", err)
		}
		c.mu.Lock()
		c.peerLost = true
		c.mu.Unlock()
	}
	return fmt.Errorf("%w: GNOME bridge owner changed during the input session", ErrUnavailable)
}

func negotiate(ctx context.Context, c *Client) error {
	// Decode into untyped D-Bus values first. godbus Store converts some
	// mismatched wire types (including numeric values to strings), which
	// would otherwise allow a malformed service reply to publish authority.
	read := func(method string) (any, error) {
		var value any
		if err := c.call(ctx, CoreInterface, method, &value); err != nil {
			return nil, err
		}
		return value, nil
	}
	protocolReply, err := read("GetProtocolVersion")
	if err != nil {
		return fmt.Errorf("gnome bridge: negotiate protocol: %w", err)
	}
	protocol, ok := protocolReply.(uint32)
	if !ok {
		return fmt.Errorf("gnome bridge: protocol version has wire type %T, want uint32", protocolReply)
	}
	if protocol != ProtocolVersion {
		return &ProtocolError{Expected: ProtocolVersion, Actual: protocol}
	}
	extensionReply, err := read("GetExtensionVersion")
	if err != nil {
		return fmt.Errorf("gnome bridge: get extension version: %w", err)
	}
	extensionVersion, ok := extensionReply.(string)
	if !ok {
		return fmt.Errorf("gnome bridge: extension version has wire type %T, want string", extensionReply)
	}
	shellReply, err := read("GetShellVersion")
	if err != nil {
		return fmt.Errorf("gnome bridge: get Shell version: %w", err)
	}
	shellVersion, ok := shellReply.(string)
	if !ok {
		return fmt.Errorf("gnome bridge: Shell version has wire type %T, want string", shellReply)
	}
	capabilitiesReply, err := read("GetCapabilities")
	if err != nil {
		return fmt.Errorf("gnome bridge: get capabilities: %w", err)
	}
	caps, ok := capabilitiesReply.([]string)
	if !ok {
		return fmt.Errorf("gnome bridge: capabilities have wire type %T, want []string", capabilitiesReply)
	}
	c.protocol = protocol
	c.extensionVer = extensionVersion
	c.shellVer = shellVersion
	c.caps = slices.Clone(caps)
	return nil
}

func newClientWithObject(ctx context.Context, object objectCaller) (*Client, error) {
	c := &Client{obj: object, supportsFDs: true, closeDone: make(chan struct{})}
	if err := negotiate(ctx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// ProtocolVersion returns the negotiated protocol version.
func (c *Client) ProtocolVersion() uint32 {
	if c == nil {
		return 0
	}
	return c.protocol
}

// ExtensionVersion returns the running extension version.
func (c *Client) ExtensionVersion() string {
	if c == nil {
		return ""
	}
	return c.extensionVer
}

// ShellVersion returns the running GNOME Shell version.
func (c *Client) ShellVersion() string {
	if c == nil {
		return ""
	}
	return c.shellVer
}

// Capabilities returns a defensive copy of capabilities advertised by the
// extension.
func (c *Client) Capabilities() []string {
	if c == nil {
		return nil
	}
	return slices.Clone(c.caps)
}

func (c *Client) HasCapability(capability string) bool {
	return c != nil && slices.Contains(c.caps, capability)
}

func (c *Client) call(ctx context.Context, iface, method string, out ...any) error {
	return c.callWithArgsOut(ctx, iface, method, nil, out...)
}

func translateDBusError(err error) error {
	var dbusErr *dbus.Error
	if !errors.As(err, &dbusErr) {
		// godbus returns wire-level replies as dbus.Error values, whereas
		// exported local methods commonly return *dbus.Error. Both must be
		// normalized or genuine missing-interface errors lose their typed
		// unavailable status at the production D-Bus boundary.
		var value dbus.Error
		if !errors.As(err, &value) {
			return err
		}
		dbusErr = &value
	}
	switch dbusErr.Name {
	case "org.freedesktop.DBus.Error.Disconnected",
		"org.freedesktop.DBus.Error.NameHasNoOwner",
		"org.freedesktop.DBus.Error.NoReply",
		"org.freedesktop.DBus.Error.ServiceUnknown",
		"org.freedesktop.DBus.Error.UnknownMethod",
		"org.freedesktop.DBus.Error.UnknownInterface",
		"org.freedesktop.DBus.Error.UnknownObject",
		"org.freedesktop.DBus.Error.NoSuchObject":
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	case "io.github.nskaggs.perfuncted.Gnome1.Error.NotFound":
		return fmt.Errorf("%w: %w", ErrObjectNotFound, err)
	case "io.github.nskaggs.perfuncted.Gnome1.Error.DesktopNotFound":
		return fmt.Errorf("%w: %w", ErrDesktopNotFound, err)
	case "io.github.nskaggs.perfuncted.Gnome1.Error.DesktopAssignmentUnsupported":
		return fmt.Errorf("%w: %w", ErrDesktopAssignmentUnsupported, err)
	case "io.github.nskaggs.perfuncted.Gnome1.Error.Unsupported":
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	default:
		if strings.Contains(strings.ToLower(dbusErr.Error()), "window not found") {
			return fmt.Errorf("%w: %w", ErrObjectNotFound, err)
		}
		return err
	}
}

// Ping verifies that the service is still responsive.
func (c *Client) Ping(ctx context.Context) error { return c.call(ctx, CoreInterface, "Ping") }

func (c *Client) ListWindows(ctx context.Context) ([]WindowInfo, error) {
	var windows []WindowInfo
	if err := c.call(ctx, WindowsInterface, "ListWindows", &windows); err != nil {
		return nil, fmt.Errorf("gnome bridge: list windows: %w", err)
	}
	return windows, nil
}

func (c *Client) ListDesktops(ctx context.Context) ([]DesktopInfo, error) {
	var desktops []DesktopInfo
	err := c.call(ctx, WindowsInterface, "ListDesktops", &desktops)
	return desktops, err
}

func (c *Client) SwitchDesktop(ctx context.Context, id string) (bool, error) {
	var current bool
	err := c.callWithArgsOut(ctx, WindowsInterface, "SwitchDesktop", []any{id}, &current)
	return current, err
}

func (c *Client) SetWindowDesktop(ctx context.Context, windowID, desktopID string) error {
	return c.callWithArgsOut(ctx, WindowsInterface, "SetWindowDesktop", []any{windowID, desktopID})
}

func (c *Client) GetWindowDesktop(ctx context.Context, id string) (WindowInfo, string, bool, error) {
	var window WindowInfo
	var desktopID string
	var sticky bool
	err := c.callWithArgsOut(ctx, WindowsInterface, "GetWindowDesktop", []any{id}, &window, &desktopID, &sticky)
	if err == nil && (id == "" || window.ID != id) {
		err = fmt.Errorf("gnome bridge: get window %q: %w: mismatched response identity", id, ErrObjectNotFound)
	}
	return window, desktopID, sticky, err
}

func (c *Client) GetWindow(ctx context.Context, id string) (WindowInfo, error) {
	if strings.TrimSpace(id) == "" {
		return WindowInfo{}, fmt.Errorf("gnome bridge: get window: %w: missing window ID", ErrObjectNotFound)
	}
	var window WindowInfo
	if err := c.callWithArgsOut(ctx, WindowsInterface, "GetWindow", []any{id}, &window); err != nil {
		return WindowInfo{}, fmt.Errorf("gnome bridge: get window %q: %w", id, err)
	}
	// A stale or misrouted response must never disclose a different
	// window's title, process or geometry to the caller.
	if window.ID != id {
		return WindowInfo{}, fmt.Errorf("gnome bridge: get window %q: %w: mismatched response identity", id, ErrObjectNotFound)
	}
	return window, nil
}

func (c *Client) GetActiveWindow(ctx context.Context) (WindowInfo, error) {
	var window WindowInfo
	if err := c.call(ctx, WindowsInterface, "GetActiveWindow", &window); err != nil {
		return WindowInfo{}, fmt.Errorf("gnome bridge: get active window: %w", err)
	}
	return window, nil
}

// WindowSnapshots returns paired frame and client observations. An empty ID
// selects all visible windows. Callers must negotiate CapabilityWindowGeometry.
func (c *Client) WindowSnapshots(ctx context.Context, id string) ([]WindowSnapshot, error) {
	var snapshots []WindowSnapshot
	if err := c.callWithArgsOut(ctx, WindowsInterface, "GetWindowSnapshots", []any{id}, &snapshots); err != nil {
		return nil, fmt.Errorf("gnome bridge: window snapshots: %w", err)
	}
	if id != "" && (len(snapshots) != 1 || snapshots[0].Window.ID != id) {
		return nil, fmt.Errorf("gnome bridge: get window %q: %w: mismatched response identity", id, ErrObjectNotFound)
	}
	return snapshots, nil
}

// SubscribeWindowEvents subscribes to lifecycle and focus signals from the
// Windows interface. The returned cancel function is idempotent and must be
// called when the subscriber is no longer needed.
//
// setupCtx bounds the match-rule registration handshake only. The returned
// stream deliberately outlives setup: session capability setup cancels its
// startup context as soon as the backend is constructed, so a context that
// governed the stream would end it before the first event. The subscription's
// lifetime is owned by the subscriber through cancel, and by the client through
// Close.
func (c *Client) SubscribeWindowEvents(setupCtx context.Context) (<-chan WindowEvent, func(), error) {
	setupCtx = contextutil.Default(setupCtx)
	c.mu.Lock()
	if c.closed || c.conn == nil {
		c.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: client is closed", ErrUnavailable)
	}
	conn := c.conn
	closed := c.closeDone
	c.mu.Unlock()

	matchOptions := []dbus.MatchOption{
		dbus.WithMatchInterface(WindowsInterface),
		dbus.WithMatchObjectPath(dbus.ObjectPath(ObjectPath)),
	}
	addCtx := setupCtx
	if _, hasDeadline := setupCtx.Deadline(); !hasDeadline {
		// Registration is a short protocol handshake and needs a finite
		// ceiling even when the caller supplies none.
		var cancel context.CancelFunc
		addCtx, cancel = context.WithTimeout(setupCtx, 5*time.Second)
		defer cancel()
	}
	if err := conn.AddMatchSignalContext(addCtx, matchOptions...); err != nil {
		return nil, nil, fmt.Errorf("gnome bridge: subscribe window events: %w", err)
	}
	raw := make(chan *dbus.Signal, 32)
	conn.Signal(raw)
	events := make(chan WindowEvent, 32)
	stop := make(chan struct{})
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			close(stop)
			conn.RemoveSignal(raw)
			cleanupCtx, cleanup := context.WithTimeout(context.WithoutCancel(setupCtx), time.Second)
			defer cleanup()
			_ = conn.RemoveMatchSignalContext(cleanupCtx, matchOptions...)
		})
	}
	go func() {
		defer close(events)
		defer cancel()
		pending := make([]WindowEvent, 0, maxWindowEventQueue)
		for {
			var eventOut chan<- WindowEvent
			var next WindowEvent
			if len(pending) != 0 {
				eventOut = events
				next = pending[0]
			}
			select {
			case <-closed:
				return
			case <-stop:
				return
			case signal, ok := <-raw:
				if !ok {
					return
				}
				event, ok := decodeWindowEvent(signal)
				if ok {
					pending = enqueueWindowEvent(pending, event)
				}
			case eventOut <- next:
				pending = pending[1:]
			}
		}
	}()
	return events, cancel, nil
}

const maxWindowEventQueue = 64

func enqueueWindowEvent(queue []WindowEvent, event WindowEvent) []WindowEvent {
	if key, coalesce := windowEventQueueKey(event); coalesce {
		for i := len(queue) - 1; i >= 0; i-- {
			if existingKey, _ := windowEventQueueKey(queue[i]); existingKey == key {
				queue[i] = event
				return queue
			}
		}
	}
	if len(queue) >= maxWindowEventQueue {
		for i, existing := range queue {
			if existing.Kind == WindowChangedEvent {
				copy(queue[i:], queue[i+1:])
				queue = queue[:len(queue)-1]
				return append(queue, event)
			}
		}
		return queue
	}
	return append(queue, event)
}

func windowEventQueueKey(event WindowEvent) (string, bool) {
	switch event.Kind {
	case WindowChangedEvent:
		return "window-changed:" + event.ID, true
	case FocusChangedEvent:
		return "focus-changed", true
	default:
		return "", false
	}
}

func decodeWindowEvent(signal *dbus.Signal) (WindowEvent, bool) {
	if signal == nil || signal.Path != dbus.ObjectPath(ObjectPath) {
		return WindowEvent{}, false
	}
	switch signal.Name {
	case WindowsInterface + ".WindowAdded":
		return decodeWindowInfoEvent(signal, WindowAddedEvent)
	case WindowsInterface + ".WindowChanged":
		return decodeWindowInfoEvent(signal, WindowChangedEvent)
	case WindowsInterface + ".WindowRemoved":
		if len(signal.Body) != 1 {
			return WindowEvent{}, false
		}
		id, ok := signal.Body[0].(string)
		if !ok || strings.TrimSpace(id) == "" {
			return WindowEvent{}, false
		}
		return WindowEvent{Kind: WindowRemovedEvent, ID: id}, true
	case WindowsInterface + ".FocusChanged":
		if len(signal.Body) != 1 {
			return WindowEvent{}, false
		}
		id, ok := signal.Body[0].(string)
		if !ok || strings.TrimSpace(id) == "" {
			return WindowEvent{}, false
		}
		return WindowEvent{Kind: FocusChangedEvent, ID: id}, true
	default:
		return WindowEvent{}, false
	}
}

func decodeWindowInfoEvent(signal *dbus.Signal, kind WindowEventKind) (WindowEvent, bool) {
	if len(signal.Body) != 1 {
		return WindowEvent{}, false
	}
	var window WindowInfo
	if err := dbus.Store(signal.Body, &window); err != nil {
		return WindowEvent{}, false
	}
	if strings.TrimSpace(window.ID) == "" {
		return WindowEvent{}, false
	}
	return WindowEvent{Kind: kind, Window: window, ID: window.ID}, true
}

func (c *Client) windowAction(ctx context.Context, method, id string, args ...any) error {
	params := append([]any{id}, args...)
	if err := c.callWithArgs(ctx, WindowsInterface, method, params...); err != nil {
		return fmt.Errorf("gnome bridge: %s %q: %w", method, id, err)
	}
	return nil
}

func (c *Client) callWithArgs(ctx context.Context, iface, method string, args ...any) error {
	return c.callWithArgsOut(ctx, iface, method, args)
}

func (c *Client) callWithArgsOut(ctx context.Context, iface, method string, args []any, out ...any) error {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	// A session deadline remains authoritative. Direct bridge calls have
	// a finite protocol ceiling even without a caller deadline.
	ctx, cancel := contextutil.WithTimeoutFallback(ctx, 5*time.Second)
	defer cancel()
	c.mu.Lock()
	if c.closed || c.obj == nil {
		c.mu.Unlock()
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("%w: client is closed", ErrUnavailable))
	}
	object := c.obj
	c.mu.Unlock()
	if err := c.checkPersistentPeer(ctx); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	call := object.CallWithContext(ctx, iface+"."+method, 0, args...)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if call.Err != nil {
		return translateDBusError(call.Err)
	}
	if len(out) != 0 {
		if err := call.Store(out...); err != nil {
			return fmt.Errorf("decode %s.%s reply: %w", iface, method, err)
		}
	}
	return contextutil.ErrorWithCause(ctx)
}

func (c *Client) Activate(ctx context.Context, id string) error {
	return c.windowAction(ctx, "Activate", id)
}
func (c *Client) Move(ctx context.Context, id string, x, y int32) error {
	return c.windowAction(ctx, "Move", id, x, y)
}
func (c *Client) Resize(ctx context.Context, id string, width, height int32) error {
	return c.windowAction(ctx, "Resize", id, width, height)
}
func (c *Client) Minimize(ctx context.Context, id string) error {
	return c.windowAction(ctx, "Minimize", id)
}
func (c *Client) Maximize(ctx context.Context, id string) error {
	return c.windowAction(ctx, "Maximize", id)
}
func (c *Client) Restore(ctx context.Context, id string) error {
	return c.windowAction(ctx, "Restore", id)
}
func (c *Client) Fullscreen(ctx context.Context, id string) error {
	return c.windowAction(ctx, "Fullscreen", id)
}
func (c *Client) Unfullscreen(ctx context.Context, id string) error {
	return c.windowAction(ctx, "Unfullscreen", id)
}
func (c *Client) CloseWindow(ctx context.Context, id string) error {
	return c.windowAction(ctx, "Close", id)
}

// CaptureFull writes a PNG into fd through the bridge's Unix-FD argument and
// returns the logical and physical capture geometry.
func (c *Client) CaptureFull(ctx context.Context, fd int) (ScreenCapture, error) {
	var capture ScreenCapture
	err := c.capture(
		ctx,
		"CaptureFull",
		fd,
		nil,
		&capture.X,
		&capture.Y,
		&capture.Width,
		&capture.Height,
		&capture.PixelWidth,
		&capture.PixelHeight,
		&capture.Scale,
	)
	return capture, err
}

// ScreenBounds reads the logical desktop size from the Shell hosting the bridge.
func (c *Client) ScreenBounds(ctx context.Context) (image.Rectangle, error) {
	c.mu.Lock()
	shell := c.shell
	c.mu.Unlock()
	if shell == nil {
		return image.Rectangle{}, ErrUnavailable
	}
	ctx, cancel := contextutil.WithTimeoutFallback(ctx, 5*time.Second)
	defer cancel()
	var v dbus.Variant
	if err := shell.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.gnome.Shell.Introspect", "ScreenSize").Store(&v); err != nil {
		return image.Rectangle{}, err
	}
	var size struct{ Width, Height int32 }
	if v.Signature().String() != "(ii)" || v.Store(&size) != nil || size.Width <= 0 || size.Height <= 0 {
		return image.Rectangle{}, fmt.Errorf("gnome bridge: invalid Shell screen size")
	}
	return image.Rect(0, 0, int(size.Width), int(size.Height)), nil
}

// CaptureRegion writes a PNG of rect into fd. Coordinates use GNOME's global
// logical screen coordinate space, the same space used by window geometry and
// public screen operations. It returns the logical and physical capture
// geometry.
func (c *Client) CaptureRegion(ctx context.Context, fd int, rect image.Rectangle) (ScreenCapture, error) {
	if rect.Empty() {
		return ScreenCapture{}, fmt.Errorf("gnome bridge: empty capture region")
	}
	// The D-Bus screenshot protocol carries signed 32-bit coordinates and
	// dimensions. Do not allow native int conversion to wrap into a different
	// compositor region, including rectangles that span the signed boundary.
	const min32, max32 = -1 << 31, 1<<31 - 1
	if rect.Min.X < min32 || rect.Min.Y < min32 || rect.Max.X > max32 || rect.Max.Y > max32 ||
		int64(rect.Max.X)-int64(rect.Min.X) > max32 || int64(rect.Max.Y)-int64(rect.Min.Y) > max32 {
		return ScreenCapture{}, fmt.Errorf("gnome bridge: capture region out of signed 32-bit range")
	}
	var capture ScreenCapture
	err := c.capture(
		ctx,
		"CaptureRegion",
		fd,
		[]any{int32(rect.Min.X), int32(rect.Min.Y), int32(rect.Dx()), int32(rect.Dy())},
		&capture.X,
		&capture.Y,
		&capture.Width,
		&capture.Height,
		&capture.PixelWidth,
		&capture.PixelHeight,
		&capture.Scale,
	)
	return capture, err
}

func (c *Client) capture(ctx context.Context, method string, fd int, args []any, out ...any) error {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	// Screenshot transfer has a longer ceiling for direct callers.
	ctx, cancel := contextutil.WithTimeoutFallback(ctx, 10*time.Second)
	defer cancel()
	c.mu.Lock()
	if c.closed || c.obj == nil {
		c.mu.Unlock()
		return fmt.Errorf("%w: client is closed", ErrUnavailable)
	}
	conn := c.conn
	object := c.obj
	c.mu.Unlock()
	if !c.supportsFDs && (conn == nil || !conn.SupportsUnixFDs()) {
		return ErrUnixFDUnsupported
	}
	params := append([]any{dbus.UnixFD(fd)}, args...)
	call := object.CallWithContext(ctx, ScreenInterface+"."+method, 0, params...)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		if call.Err != nil {
			return fmt.Errorf("gnome bridge: %s: %w", method, err)
		}
		return err
	}
	if call.Err != nil {
		return fmt.Errorf("gnome bridge: %s: %w", method, translateDBusError(call.Err))
	}
	if len(out) > 0 {
		if err := call.Store(out...); err != nil {
			return fmt.Errorf("decode %s reply: %w", method, err)
		}
	}
	return contextutil.ErrorWithCause(ctx)
}

func (c *Client) Key(ctx context.Context, keyval uint32, pressed bool) error {
	return c.callWithArgs(ctx, InputInterface, "Key", keyval, pressed)
}
func (c *Client) Text(ctx context.Context, text string) error {
	return c.callWithArgs(ctx, InputInterface, "Text", text)
}
func (c *Client) Paste(ctx context.Context, text string) error {
	return c.callWithArgs(ctx, InputInterface, "Paste", text)
}
func (c *Client) PointerMove(ctx context.Context, x, y int32) error {
	return c.callWithArgs(ctx, InputInterface, "PointerMove", x, y)
}
func (c *Client) PointerButton(ctx context.Context, button uint32, pressed bool) error {
	return c.callWithArgs(ctx, InputInterface, "PointerButton", button, pressed)
}
func (c *Client) Scroll(ctx context.Context, axis string, amount float64) error {
	return c.callWithArgs(ctx, InputInterface, "Scroll", axis, amount)
}
func (c *Client) PointerLocation(ctx context.Context) (int, int, error) {
	var x, y int32
	if err := c.call(ctx, InputInterface, "PointerLocation", &x, &y); err != nil {
		return 0, 0, fmt.Errorf("gnome bridge: pointer location: %w", err)
	}
	return int(x), int(y), nil
}

func (c *Client) GetText(ctx context.Context) (string, error) {
	var text string
	if err := c.call(ctx, ClipboardInterface, "GetText", &text); err != nil {
		return "", fmt.Errorf("gnome bridge: clipboard get: %w", err)
	}
	return text, nil
}
func (c *Client) GetPrimaryText(ctx context.Context) (string, error) {
	var text string
	if err := c.call(ctx, ClipboardInterface, "GetPrimaryText", &text); err != nil {
		return "", fmt.Errorf("gnome bridge: primary selection get: %w", err)
	}
	return text, nil
}
func (c *Client) SetText(ctx context.Context, text string) error {
	if err := c.callWithArgs(ctx, ClipboardInterface, "SetText", text); err != nil {
		return fmt.Errorf("gnome bridge: clipboard set: %w", err)
	}
	return nil
}

// SetTextIfPlain replaces the clipboard only when all advertised formats are plain text.
func (c *Client) SetTextIfPlain(ctx context.Context, text string) error {
	return c.callWithArgs(ctx, ClipboardInterface, "SetTextIfPlain", text)
}

// Close releases the D-Bus connection and is safe to call more than once.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		done := c.closeDone
		c.mu.Unlock()
		<-done
		c.mu.Lock()
		err := c.closeErr
		c.mu.Unlock()
		return err
	}
	c.closed = true
	if c.closeDone == nil {
		c.closeDone = make(chan struct{})
	}
	conn := c.conn
	c.conn = nil
	c.obj = nil
	c.shell = nil
	done := c.closeDone
	c.mu.Unlock()
	var err error
	if conn != nil {
		err = conn.Close()
	}
	c.mu.Lock()
	c.closeErr = err
	close(done)
	c.mu.Unlock()
	return err
}
