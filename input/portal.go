package input

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
)

const (
	remoteDesktopBus       = "org.freedesktop.portal.Desktop"
	remoteDesktopPath      = "/org/freedesktop/portal/desktop"
	remoteDesktopInterface = "org.freedesktop.portal.RemoteDesktop"
	portalRequestInterface = "org.freedesktop.portal.Request"
	portalSessionInterface = "org.freedesktop.portal.Session"
	portalRequestTimeout   = 45 * time.Second
	remoteOperationTimeout = 5 * time.Second

	portalDeviceKeyboard = uint32(1)
	portalDevicePointer  = uint32(2)
	portalPersistNever   = uint32(0)
	portalPersistForever = uint32(2)
)

type portalSession struct {
	owner         string // unique D-Bus owner of authorization service at subscription
	conn          *dbus.Conn
	path          dbus.ObjectPath
	signals       chan *dbus.Signal
	match         []dbus.MatchOption
	resources     atomic.Bool
	resourcesDone chan struct{}
	resourcesErr  error
}

// OpenRemoteDesktopContext opens the opt-in XDG RemoteDesktop portal and
// establishes an EIS sender connection after user authorization. It never
// selects another input backend if the portal path fails.
func OpenRemoteDesktopContext(ctx context.Context, rt env.Runtime, options RemoteDesktopOptions) (Inputter, error) { //nolint:gocyclo // portal startup is a single consent, token, FD, and session-ownership transaction.
	if ctx == nil {
		return nil, fmt.Errorf("input/remote-desktop: %w: nil context", ErrRemoteDesktopUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rt.SocketPath() == "" {
		return nil, fmt.Errorf("input/remote-desktop: Wayland display is unavailable: %w", ErrRemoteDesktopUnavailable)
	}
	requestCtx, cancel := context.WithTimeout(ctx, portalRequestTimeout)
	defer cancel()
	conn, err := dbusutil.SessionBusAddressContext(requestCtx, rt.Get("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		return nil, fmt.Errorf("input/remote-desktop: session bus: %w: %w", ErrRemoteDesktopUnavailable, err)
	}
	portal := &portalSession{conn: conn, resourcesDone: make(chan struct{})}
	open := true
	defer func() { //nolint:contextcheck // failed startup closes acquired portal resources with bounded teardown context.
		if open {
			_ = portal.close()
		}
	}()
	if !conn.SupportsUnixFDs() {
		return nil, fmt.Errorf("input/remote-desktop: session bus does not support descriptor passing: %w", ErrRemoteDesktopUnavailable)
	}
	err = requireRemoteDesktopV2(requestCtx, conn)
	if err != nil {
		return nil, err
	}
	var tokenLock *portalTokenLock
	var restoreToken string
	if options.PersistPermission {
		tokenLock, err = lockPortalTokenStore(rt)
		if err != nil {
			return nil, fmt.Errorf("input/remote-desktop: secure restore-token store: %w", err)
		}
		defer tokenLock.Close()
		restoreToken, err = tokenLock.consume()
		if err != nil {
			return nil, fmt.Errorf("input/remote-desktop: consume restore token: %w", err)
		}
	}
	uniqueName, err := portalUniqueName(conn.Names())
	if err != nil {
		return nil, fmt.Errorf("input/remote-desktop: %w: %w", ErrRemoteDesktopUnavailable, err)
	}
	sessionHandle, err := portalCreateSession(requestCtx, conn, uniqueName)
	if err != nil {
		return nil, err
	}
	portal.path = dbus.ObjectPath(sessionHandle)
	if !portal.path.IsValid() {
		return nil, fmt.Errorf("input/remote-desktop: portal returned an invalid session handle: %w", ErrRemoteDesktopUnavailable)
	}
	err = portal.subscribeClosed(requestCtx)
	if err != nil {
		return nil, fmt.Errorf("input/remote-desktop: subscribe session lifecycle: %w: %w", ErrRemoteDesktopUnavailable, err)
	}
	selectOptions := map[string]dbus.Variant{
		"types":        dbus.MakeVariant(portalDeviceKeyboard | portalDevicePointer),
		"persist_mode": dbus.MakeVariant(portalPersistNever),
	}
	if options.PersistPermission {
		selectOptions["persist_mode"] = dbus.MakeVariant(portalPersistForever)
		if restoreToken != "" {
			selectOptions["restore_token"] = dbus.MakeVariant(restoreToken)
		}
	}
	if _, err = portalRequest(requestCtx, conn, uniqueName, "SelectDevices", []any{portal.path, selectOptions}); err != nil {
		return nil, err
	}
	startResults, err := portalRequest(requestCtx, conn, uniqueName, "Start", []any{portal.path, options.ParentWindow, map[string]dbus.Variant{}})
	if err != nil {
		return nil, err
	}
	devices, ok := startResults["devices"]
	if !ok {
		return nil, fmt.Errorf("input/remote-desktop: portal response omitted authorized devices: %w", ErrRemoteDesktopDenied)
	}
	deviceMask, ok := devices.Value().(uint32)
	if !ok || deviceMask&(portalDeviceKeyboard|portalDevicePointer) != (portalDeviceKeyboard|portalDevicePointer) {
		return nil, fmt.Errorf("input/remote-desktop: portal did not authorize keyboard and pointer input: %w", ErrRemoteDesktopDenied)
	}
	newRestoreToken := ""
	if options.PersistPermission {
		variant, exists := startResults["restore_token"]
		if !exists {
			return nil, fmt.Errorf("input/remote-desktop: portal did not grant persistent permission: %w", ErrRemoteDesktopDenied)
		}
		newRestoreToken, ok = variant.Value().(string)
		if !ok || newRestoreToken == "" {
			return nil, fmt.Errorf("input/remote-desktop: portal returned a malformed persistent permission token: %w", ErrRemoteDesktopDenied)
		}
		err = tokenLock.store(newRestoreToken)
		if err != nil {
			return nil, fmt.Errorf("input/remote-desktop: persist restore token securely: %w", err)
		}
	}
	object := conn.Object(remoteDesktopBus, remoteDesktopPath)
	var eisFD dbus.UnixFD
	err = object.CallWithContext(requestCtx, remoteDesktopInterface+".ConnectToEIS", 0, portal.path, map[string]dbus.Variant{}).Store(&eisFD)
	if err != nil {
		return nil, fmt.Errorf("input/remote-desktop: ConnectToEIS: %w: %w", ErrRemoteDesktopUnavailable, err)
	}
	if int(eisFD) < 0 {
		return nil, fmt.Errorf("input/remote-desktop: portal returned an invalid EIS descriptor: %w", ErrRemoteDesktopUnavailable)
	}
	file := os.NewFile(uintptr(eisFD), "perfuncted-eis")
	if file == nil {
		return nil, fmt.Errorf("input/remote-desktop: wrap EIS descriptor: %w", ErrRemoteDesktopUnavailable)
	}
	transport, connErr := net.FileConn(file)
	fileCloseErr := file.Close()
	if connErr != nil {
		return nil, fmt.Errorf("input/remote-desktop: connect EIS descriptor: %w: %w", ErrRemoteDesktopUnavailable, connErr)
	}
	if fileCloseErr != nil {
		_ = transport.Close()
		return nil, fmt.Errorf("input/remote-desktop: close received EIS descriptor: %w", fileCloseErr)
	}
	eisConn, ok := transport.(*net.UnixConn)
	if !ok {
		_ = transport.Close()
		return nil, fmt.Errorf("input/remote-desktop: EIS descriptor is not a Unix socket: %w", ErrRemoteDesktopUnavailable)
	}
	if deadline, ok := requestCtx.Deadline(); ok {
		if err = eisConn.SetDeadline(deadline); err != nil {
			_ = eisConn.Close()
			return nil, fmt.Errorf("input/remote-desktop: bound EIS setup to startup deadline: %w", err)
		}
	}
	// The connection belongs to startup until the EIS handshake completes.
	// A caller cancellation must interrupt a blocked socket write even when
	// the startup deadline is still in the future.
	stopEISSetup := context.AfterFunc(requestCtx, func() { _ = eisConn.Close() })
	sender, err := setupEISender(requestCtx, eisConn)
	stopEISSetup()
	if canceled := contextutil.ErrorWithCause(requestCtx); canceled != nil {
		if sender != nil {
			_ = sender.client.close()
		}
		err = errors.Join(err, canceled)
	}
	if err != nil {
		return nil, fmt.Errorf("input/remote-desktop: establish EIS sender: %w", err)
	}
	if err = eisConn.SetDeadline(time.Time{}); err != nil {
		_ = sender.client.close()
		return nil, fmt.Errorf("input/remote-desktop: clear EIS setup deadline: %w", err)
	}
	backend := newRemoteDesktopBackend(sender, portal) //nolint:contextcheck // lifecycle teardown uses its own bounded context.
	open = false
	return backend, nil
}

func requireRemoteDesktopV2(ctx context.Context, conn *dbus.Conn) error {
	object := conn.Object(remoteDesktopBus, remoteDesktopPath)
	var version dbus.Variant
	err := object.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, remoteDesktopInterface, "version").Store(&version)
	if err != nil {
		return fmt.Errorf("input/remote-desktop: query portal version: %w: %w", ErrRemoteDesktopUnavailable, err)
	}
	value, ok := version.Value().(uint32)
	if !ok || value < 2 {
		return fmt.Errorf("input/remote-desktop: portal version 2 with EIS support is required: %w", ErrRemoteDesktopUnavailable)
	}
	return nil
}

func portalCreateSession(ctx context.Context, conn *dbus.Conn, uniqueName string) (string, error) {
	token, err := portalHandleToken()
	if err != nil {
		return "", err
	}
	options := map[string]dbus.Variant{"session_handle_token": dbus.MakeVariant(token + "s")}
	results, err := portalRequest(ctx, conn, uniqueName, "CreateSession", []any{options})
	if err != nil {
		return "", err
	}
	variant, ok := results["session_handle"]
	if !ok {
		return "", fmt.Errorf("input/remote-desktop: portal omitted session handle: %w", ErrRemoteDesktopUnavailable)
	}
	switch value := variant.Value().(type) {
	case string:
		return value, nil
	case dbus.ObjectPath:
		return string(value), nil
	default:
		return "", fmt.Errorf("input/remote-desktop: portal returned malformed session handle: %w", ErrRemoteDesktopUnavailable)
	}
}

func portalHandleToken() (string, error) {
	var random [16]byte
	if _, err := io.ReadFull(rand.Reader, random[:]); err != nil {
		return "", fmt.Errorf("input/remote-desktop: create request token: %w", err)
	}
	return "pf" + hex.EncodeToString(random[:]), nil
}

func portalRequest(ctx context.Context, conn *dbus.Conn, uniqueName, method string, args []any) (map[string]dbus.Variant, error) { //nolint:gocyclo // response matching covers method return, cancellation, denial, and typed result validation.
	token, err := portalHandleToken()
	if err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("input/remote-desktop: %s requires portal options", method)
	}
	last, ok := args[len(args)-1].(map[string]dbus.Variant)
	if !ok {
		return nil, fmt.Errorf("input/remote-desktop: %s options have wrong type", method)
	}
	options := make(map[string]dbus.Variant, len(last)+1)
	for key, value := range last {
		options[key] = value
	}
	options["handle_token"] = dbus.MakeVariant(token)
	args = append([]any(nil), args...)
	args[len(args)-1] = options
	expectedPath := portalRequestPath(uniqueName, token)
	requestCtx, cancel := context.WithTimeout(ctx, portalRequestTimeout)
	defer cancel()
	// Match rules on a godbus connection are additive, not isolated by
	// channel. Authenticate the actual unique owner of the portal name so
	// another bus peer cannot forge a matching Response via another rule.
	var portalOwner string
	if err := conn.BusObject().CallWithContext(requestCtx, "org.freedesktop.DBus.GetNameOwner", 0, remoteDesktopBus).Store(&portalOwner); err != nil {
		return nil, fmt.Errorf("input/remote-desktop: resolve portal signal owner: %w: %w", ErrRemoteDesktopUnavailable, err)
	}
	if portalOwner == "" {
		return nil, fmt.Errorf("input/remote-desktop: portal has no signal owner: %w", ErrRemoteDesktopUnavailable)
	}
	signals := make(chan *dbus.Signal, 8)
	conn.Signal(signals)
	defer conn.RemoveSignal(signals)
	match := []dbus.MatchOption{
		dbus.WithMatchSender(remoteDesktopBus),
		dbus.WithMatchInterface(portalRequestInterface),
		dbus.WithMatchMember("Response"),
	}
	if err := conn.AddMatchSignalContext(requestCtx, match...); err != nil {
		return nil, fmt.Errorf("input/remote-desktop: add portal response match: %w: %w", ErrRemoteDesktopUnavailable, err)
	}
	defer func() {
		cleanupCtx, cleanup := context.WithTimeout(context.WithoutCancel(requestCtx), time.Second)
		defer cleanup()
		_ = conn.RemoveMatchSignalContext(cleanupCtx, match...)
	}()
	var returnedPath dbus.ObjectPath
	object := conn.Object(remoteDesktopBus, remoteDesktopPath)
	if err := object.CallWithContext(requestCtx, remoteDesktopInterface+"."+method, 0, args...).Store(&returnedPath); err != nil {
		if requestCtx.Err() != nil {
			return nil, requestCtx.Err()
		}
		return nil, fmt.Errorf("input/remote-desktop: %s request: %w: %w", method, ErrRemoteDesktopUnavailable, err)
	}
	if returnedPath == "" {
		returnedPath = expectedPath
	}
	for {
		select {
		case <-requestCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("input/remote-desktop: %s response timed out: %w", method, ErrRemoteDesktopUnavailable)
		case signal, ok := <-signals:
			if !ok {
				return nil, fmt.Errorf("input/remote-desktop: portal response stream closed: %w", ErrRemoteDesktopUnavailable)
			}
			// D-Bus sends a union of signal matches to each subscribed channel.
			// Even on the correct request path, unrelated portal messages
			// cannot grant or deny permission for this transaction.
			if signal == nil || signal.Name != portalRequestInterface+".Response" || signal.Sender != portalOwner || (signal.Path != returnedPath && signal.Path != expectedPath) || len(signal.Body) < 2 {
				continue
			}
			response, ok := signal.Body[0].(uint32)
			if !ok {
				return nil, fmt.Errorf("input/remote-desktop: malformed %s response: %w", method, ErrRemoteDesktopUnavailable)
			}
			if response != 0 {
				return nil, fmt.Errorf("input/remote-desktop: %s authorization response %d: %w", method, response, ErrRemoteDesktopDenied)
			}
			results, ok := signal.Body[1].(map[string]dbus.Variant)
			if !ok {
				return nil, fmt.Errorf("input/remote-desktop: malformed %s result map: %w", method, ErrRemoteDesktopUnavailable)
			}
			return results, nil
		}
	}
}

func portalRequestPath(uniqueName, token string) dbus.ObjectPath {
	sender := strings.ReplaceAll(strings.TrimPrefix(uniqueName, ":"), ".", "_")
	return dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + sender + "/" + token)
}

func portalUniqueName(names []string) (string, error) {
	for _, name := range names {
		if strings.HasPrefix(name, ":") {
			return name, nil
		}
	}
	return "", errors.New("session bus did not assign a unique name")
}

func (p *portalSession) subscribeClosed(ctx context.Context) error {
	// The caller can also subscribe to unrelated signals on this godbus
	// connection; every channel receives a union of matching rules. The
	// claimed sender of a lifecycle notification must match the live portal
	// bus owner's unique name, not merely its object path and signal member.
	if err := p.conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, remoteDesktopBus).Store(&p.owner); err != nil {
		return fmt.Errorf("input/remote-desktop: resolve session signal owner: %w: %w", ErrRemoteDesktopUnavailable, err)
	}
	if p.owner == "" {
		return fmt.Errorf("input/remote-desktop: session signal owner is empty: %w", ErrRemoteDesktopUnavailable)
	}
	p.signals = make(chan *dbus.Signal, 8)
	p.conn.Signal(p.signals)
	p.match = []dbus.MatchOption{
		dbus.WithMatchSender(remoteDesktopBus),
		dbus.WithMatchInterface(portalSessionInterface),
		dbus.WithMatchMember("Closed"),
		dbus.WithMatchObjectPath(p.path),
	}
	if err := p.conn.AddMatchSignalContext(ctx, p.match...); err != nil {
		p.conn.RemoveSignal(p.signals)
		p.signals = nil
		return err
	}
	return nil
}

func (p *portalSession) close() error {
	if p == nil || p.conn == nil {
		return nil
	}
	if !p.resources.CompareAndSwap(false, true) {
		<-p.resourcesDone
		return p.resourcesErr
	}
	var closeErr error
	if p.path != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		closeErr = p.conn.Object(remoteDesktopBus, p.path).CallWithContext(ctx, portalSessionInterface+".Close", 0).Err
		cancel()
	}
	if p.signals != nil {
		p.conn.RemoveSignal(p.signals)
	}
	if len(p.match) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		closeErr = errors.Join(closeErr, p.conn.RemoveMatchSignalContext(ctx, p.match...))
		cancel()
	}
	closeErr = errors.Join(closeErr, p.conn.Close())
	p.resourcesErr = closeErr
	close(p.resourcesDone)
	return closeErr
}

type remoteDesktopCommand struct {
	ctx           context.Context //nolint:containedctx // the serialized writer retains caller cancellation until dispatch finishes.
	run           func() error
	done          chan error
	buttonReceipt bool
}

type remoteStateError struct{ err error }

type remoteDesktopSync struct {
	id   uint64
	done chan struct{}
}

// RemoteDesktopBackend forwards operations only through the EIS connection
// authorized for this session. A single command owner serializes complete
// operation frames without holding locks across socket I/O.
type RemoteDesktopBackend struct {
	sender       *eiSender
	portal       *portalSession
	commands     chan remoteDesktopCommand
	stop         chan struct{}
	revoked      chan struct{}
	writerDone   chan struct{}
	closeDone    chan struct{}
	closeStarted atomic.Bool
	revokedState atomic.Pointer[remoteStateError]
	pendingSync  atomic.Pointer[remoteDesktopSync]
	literalTrace atomic.Pointer[eiModifierTrace]
	closeErr     error
	stopping     bool // writer-owned, set before releasing input and stopping devices
	heldKeys     map[uint32]bool
	heldNames    map[uint32]uint32
	buttons      map[uint32]bool
	pointerX     int
	pointerY     int
	hasPointer   bool
}

func newRemoteDesktopBackend(sender *eiSender, portal *portalSession) *RemoteDesktopBackend {
	b := &RemoteDesktopBackend{
		sender: sender, portal: portal, commands: make(chan remoteDesktopCommand),
		stop: make(chan struct{}), revoked: make(chan struct{}), writerDone: make(chan struct{}), closeDone: make(chan struct{}),
		heldKeys: make(map[uint32]bool), heldNames: make(map[uint32]uint32), buttons: make(map[uint32]bool),
	}
	go b.writeLoop()
	go b.watchLifecycle()
	return b
}

// SupportedOperations reports operations executable by the authorized EIS backend.
func (b *RemoteDesktopBackend) SupportedOperations() []string {
	if err := b.stateError(); err != nil {
		return nil
	}
	sender := b.sender
	pointer := sender.hasAuthorizedPointer()
	button := sender.button != 0 && sender.buttonDev != 0
	keyboard := sender.keyboard != 0 && sender.keyboardDev != 0
	scroll := sender.scroll != 0 && sender.scrollDev != 0
	excluded := []string{"sync"}
	if !keyboard {
		excluded = append(excluded, "keyboard")
	}
	if !sender.hasTextInput() && !sender.hasLayoutKeyboard() {
		excluded = append(excluded, "type-literal")
	}
	if !pointer {
		excluded = append(excluded, "pointer")
	}
	if !pointer || !button {
		excluded = append(excluded, "click", "drag")
	}
	if !scroll {
		excluded = append(excluded, "scroll")
	}
	ops := supportedOperations(false, pointer, excluded...)
	if keyboard || button {
		ops = append(ops, "release held input")
	}
	return ops
}

// Diagnostics reports bounded authorization and pointer-region details.
func (b *RemoteDesktopBackend) Diagnostics() []string {
	if err := b.stateError(); err != nil {
		return []string{"portal EIS input unavailable"}
	}
	sender := b.sender
	availability := func(enabled bool) string {
		if enabled {
			return "available"
		}
		return "unavailable"
	}
	regions := 0
	for _, pointer := range sender.pointers {
		if pointer.device == 0 || pointer.pointer == 0 {
			continue
		}
		for _, region := range pointer.regions {
			if region.width > 0 && region.height > 0 {
				regions++
			}
		}
	}
	return []string{
		"backend: XDG RemoteDesktop portal with EIS sender",
		"authorization: portal session established; individual EIS devices may be unavailable",
		fmt.Sprintf("keyboard: %s", availability(sender.keyboard != 0 && sender.keyboardDev != 0)),
		fmt.Sprintf("pointer: %s", availability(sender.hasAuthorizedPointer())),
		fmt.Sprintf("button: %s", availability(sender.button != 0 && sender.buttonDev != 0)),
		fmt.Sprintf("scroll: %s", availability(sender.scroll != 0 && sender.scrollDev != 0)),
		fmt.Sprintf("text: %s", availability(sender.text != 0 && sender.textDev != 0)),
		fmt.Sprintf("absolute pointer regions: %d", regions),
		"coordinate mapping: EIS logical screen coordinates, validated against advertised device regions",
	}
}

// PointerCoordinateSpace reports the logical coordinate space advertised by EIS.
func (b *RemoteDesktopBackend) PointerCoordinateSpace(ctx context.Context) (CoordinateSpaceInfo, error) {
	if ctx == nil {
		return CoordinateSpaceInfo{}, fmt.Errorf("input/remote-desktop: nil context")
	}
	if err := ctx.Err(); err != nil {
		return CoordinateSpaceInfo{}, err
	}
	if err := b.stateError(); err != nil {
		return CoordinateSpaceInfo{}, err
	}
	if !b.sender.hasAuthorizedPointer() {
		return CoordinateSpaceInfo{}, unsupportedError("remote-desktop", "absolute pointer input")
	}
	if err := ctx.Err(); err != nil {
		return CoordinateSpaceInfo{}, err
	}
	return CoordinateSpaceInfo{Kind: CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1}, nil
}

func (b *RemoteDesktopBackend) stateError() error {
	if b == nil {
		return ErrRemoteDesktopUnavailable
	}
	if state := b.revokedState.Load(); state != nil {
		return state.err
	}
	// A partially initialized portal backend must never enqueue work to a
	// nil commands channel, nor dereference a sender before session setup.
	if b.sender == nil || b.portal == nil || b.commands == nil || b.stop == nil || b.revoked == nil {
		return ErrRemoteDesktopUnavailable
	}
	select {
	case <-b.stop:
		return ErrRemoteDesktopUnavailable
	default:
		return nil
	}
}

func (b *RemoteDesktopBackend) submit(ctx context.Context, run func() error) error {
	return b.submitCommand(ctx, run, false)
}

func (b *RemoteDesktopBackend) submitCommand(ctx context.Context, run func() error, buttonReceipt bool) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	// A canceled operation must never be dispatched just because the
	// unbuffered writer also happens to be ready in a select.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.stateError(); err != nil {
		return err
	}
	command := remoteDesktopCommand{ctx: ctx, run: run, done: make(chan error, 1), buttonReceipt: buttonReceipt}
	select {
	case b.commands <- command:
	case <-ctx.Done():
		return ctx.Err()
	case <-b.revoked:
		return b.stateError()
	case <-b.stop:
		return ErrRemoteDesktopUnavailable
	}
	return b.awaitCommandReceipt(ctx, command)
}

func (b *RemoteDesktopBackend) awaitCommandReceipt(ctx context.Context, command remoteDesktopCommand) error {
	canceled := ctx.Done()
	if command.buttonReceipt {
		// The writer still interrupts a canceled write. Once dispatched,
		// the caller needs its receipt to know whether ownership changed.
		canceled = nil
	}
	select {
	case err := <-command.done:
		if ctxErr := ctx.Err(); ctxErr != nil && !command.buttonReceipt {
			return ctxErr
		}
		// Authorization may be revoked between the writer's receipt and
		// the caller observing it. Never acknowledge a command from a
		// session whose authorization has already been retired.
		if stateErr := b.stateError(); stateErr != nil {
			return errors.Join(err, stateErr)
		}
		return err
	case <-canceled:
		return ctx.Err()
	case <-b.revoked:
		return b.stateError()
	case <-b.stop:
		return ErrRemoteDesktopUnavailable
	}
}

func (b *RemoteDesktopBackend) writeLoop() {
	defer close(b.writerDone)
	for {
		select {
		case command := <-b.commands:
			if b.stopping {
				command.done <- ErrRemoteDesktopUnavailable
				return
			}
			if err := command.ctx.Err(); err != nil {
				command.done <- err
				continue
			}
			if err := b.stateError(); err != nil {
				command.done <- err
				return
			}
			deadline, ok := command.ctx.Deadline()
			if !ok {
				deadline = time.Now().Add(remoteOperationTimeout)
			}
			conn := b.sender.client.conn
			_ = conn.SetWriteDeadline(deadline)
			cancelDone := make(chan struct{})
			stopCancellation := context.AfterFunc(command.ctx, func() {
				_ = conn.SetWriteDeadline(time.Now())
				close(cancelDone)
			})
			err := command.run()
			if !stopCancellation() {
				<-cancelDone
			}
			// Preserve a transport failure and a concurrent cancellation;
			// neither event should mask the other in the writer receipt.
			if err != nil || !command.buttonReceipt {
				err = errors.Join(err, command.ctx.Err())
			}
			_ = conn.SetWriteDeadline(time.Time{})
			command.done <- err
			if errors.Is(err, ErrRemoteDesktopRevoked) {
				return
			}
		case <-b.revoked:
			return
		case <-b.stop:
			return
		}
	}
}

func (b *RemoteDesktopBackend) write(frames ...[]byte) error {
	if err := b.sender.client.writeMessages(frames...); err != nil {
		return b.revoke(fmt.Errorf("EIS transport failed: %w", err))
	}
	return nil
}

func (b *RemoteDesktopBackend) revoke(cause error) error {
	if cause == nil {
		cause = ErrRemoteDesktopRevoked
	}
	state := &remoteStateError{err: fmt.Errorf("%w: %w", ErrRemoteDesktopRevoked, cause)}
	if b.revokedState.CompareAndSwap(nil, state) {
		close(b.revoked)
		_ = b.sender.client.close()
		_ = b.portal.close()
	}
	if current := b.revokedState.Load(); current != nil {
		return current.err
	}
	return ErrRemoteDesktopRevoked
}

// isAuthorizedPortalSessionClose rejects unrelated paths, signal members,
// and forged senders without revoking the user-authorized input session.
func (b *RemoteDesktopBackend) isAuthorizedPortalSessionClose(signal *dbus.Signal) bool {
	return b != nil && b.portal != nil && b.portal.owner != "" && signal != nil && signal.Name == portalSessionInterface+".Closed" && signal.Path == b.portal.path && signal.Sender == b.portal.owner
}

//nolint:gocyclo // Each lifecycle signal has a distinct terminal outcome.
func (b *RemoteDesktopBackend) watchLifecycle() {
	for {
		select {
		case signal, ok := <-b.portal.signals:
			if !ok {
				_ = b.revoke(errors.New("portal session signal stream ended"))
				return
			}
			if b.isAuthorizedPortalSessionClose(signal) {
				_ = b.revoke(errors.New("portal session closed"))
				return
			}
		case message, ok := <-b.sender.client.messages:
			if !ok {
				_ = b.revoke(errors.New("EIS event stream closed"))
				return
			}
			if b.isEISLifecycleFailure(message) {
				_ = b.revoke(errors.New("EIS session ended"))
				return
			}
			if message.object == b.sender.keyboard && message.opcode == 1 {
				_ = b.revoke(errors.New("EIS keyboard keymap changed after device setup"))
				return
			}
			if message.object == b.sender.keyboard && message.opcode == 3 {
				previous := b.sender.modifiers.Load()
				state, err := decodeEIKeyboardModifiers(message, previous)
				if err != nil {
					_ = b.revoke(err)
					return
				}
				b.sender.client.serial.Store(binary.NativeEndian.Uint32(message.body))
				b.sender.modifiers.Store(state)
				if trace := b.literalTrace.Load(); trace != nil && previous != nil && previous.depressed != state.depressed {
					trace.observe(state.depressed)
				}
			}
			b.completeSync(message)
		case <-b.sender.client.done:
			if b.closeStarted.Load() {
				return
			}
			cause := b.sender.client.readError()
			if cause == nil {
				cause = errors.New("EIS stream closed")
			}
			_ = b.revoke(cause)
			return
		case <-b.stop:
			return
		case <-b.revoked:
			return
		}
	}
}

func (b *RemoteDesktopBackend) completeSync(message eiMessage) {
	pending := b.pendingSync.Load()
	if pending == nil || message.object != pending.id || !b.pendingSync.CompareAndSwap(pending, nil) {
		return
	}
	if !validEISSyncDone(message) {
		_ = b.revoke(errors.New("invalid EIS synchronization callback"))
		return
	}
	close(pending.done)
}

// FlushMotionRequests waits for EIS to handle prior requests before a drag
// advances or its session closes.
func (b *RemoteDesktopBackend) FlushMotionRequests(ctx context.Context) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	ctx, cancel := context.WithTimeout(ctx, remoteOperationTimeout)
	defer cancel()
	return b.submit(ctx, func() error { return b.waitSync(ctx) })
}

func (b *RemoteDesktopBackend) waitSync(ctx context.Context) error {
	id := b.sender.client.nextClientObjectID()
	if id == 0 {
		return errors.New("input/eis: client callback object namespace exhausted")
	}
	pending := &remoteDesktopSync{id: id, done: make(chan struct{})}
	b.pendingSync.Store(pending)
	defer b.pendingSync.CompareAndSwap(pending, nil)
	if err := b.write(eiRequest(b.sender.connection, 0, append(eiU64(id), eiU32(1)...))); err != nil { //nolint:contextcheck // A failed send revokes the portal session with independent teardown.
		return err
	}
	select {
	case <-pending.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-b.revoked:
		return b.stateError()
	case <-b.stop:
		return ErrRemoteDesktopUnavailable
	}
}

func (b *RemoteDesktopBackend) isSelectedDevicePaused(message eiMessage) bool {
	// Zero is the EIS global protocol object, not an optional device ID.
	if message.object == 0 {
		return false
	}
	if message.opcode == 0 || message.opcode == 8 {
		if message.object == b.sender.keyboardDev || message.object == b.sender.buttonDev || message.object == b.sender.scrollDev || message.object == b.sender.textDev {
			return true
		}
		for _, pointer := range b.sender.pointers {
			if message.object == pointer.device {
				return true
			}
		}
	}
	return false
}

func (b *RemoteDesktopBackend) isEISLifecycleFailure(message eiMessage) bool {
	// Absent optional interfaces have object ID zero. A global EIS message
	// must not be mistaken for their destruction or suspension.
	if message.object == 0 {
		return false
	}
	if isEISDisconnected(message, b.sender.connection) || (message.object == b.sender.seat && message.opcode == 0) || b.isSelectedDevicePaused(message) {
		return true
	}
	if message.opcode != 0 {
		return false
	}
	if message.object == b.sender.keyboard || message.object == b.sender.button || message.object == b.sender.scroll || message.object == b.sender.text {
		return true
	}
	for _, pointer := range b.sender.pointers {
		if message.object == pointer.pointer {
			return true
		}
	}
	return false
}

// KeyDown presses and holds a key through the authorized EIS device.
func (b *RemoteDesktopBackend) KeyDown(ctx context.Context, key string) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	return b.sendKeyActions(ctx, []keySend{{key: key, down: true}})
}

// KeyUp releases the code originally pressed for key, even after a layout change.
func (b *RemoteDesktopBackend) KeyUp(ctx context.Context, key string) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	return b.sendKeyActions(ctx, []keySend{{key: key, up: true}})
}

// Type sends key syntax and literal text through the authorized EIS devices.
func (b *RemoteDesktopBackend) Type(ctx context.Context, value string) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.stateError(); err != nil {
		return err
	}
	actions, err := parseKeySendContext(ctx, value)
	if err != nil {
		return err
	}
	return b.sendKeyActions(ctx, actions)
}

func (b *RemoteDesktopBackend) sendKeyActions(ctx context.Context, actions []keySend) error {
	neutral, allowUnobserved := contextutil.PortalNeutralKeyboard(ctx)
	return b.submit(ctx, func() error { //nolint:contextcheck // Revocation owns independent teardown.
		if neutral {
			if err := b.waitSync(ctx); err != nil {
				return contextutil.InputNotDispatched(ctx, err)
			}
		}
		group := b.currentKeyboardGroup(ctx, actions)
		plans, err := b.planKeyActions(actions, group)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		if err := contextutil.CheckKeyboardDispatch(ctx); err != nil {
			return err
		}
		if neutral && !b.keyboardNeutral(allowUnobserved) {
			return contextutil.InputNotDispatched(ctx, errEISModifiersActive)
		}
		for i, action := range actions {
			if err := ctx.Err(); err != nil {
				return err
			}
			if action.text != "" {
				frames, err := eiTextFrames(b.sender, action.text)
				if err != nil {
					return err
				}
				if err := b.write(frames...); err != nil { //nolint:contextcheck // Transport failure revokes independently.
					return err
				}
				continue
			}
			plan := plans[i]
			if observed := b.sender.keyboardGroup(); (!action.up && plan.id&physicalKeyIdentityBit == 0 || len(plan.mods) != 0) && observed != eiUnknownGroup && observed != group {
				return errors.New("input/remote-desktop: active keyboard layout changed during key sequence")
			}
			if err := b.typeAction(action, plan); err != nil { //nolint:contextcheck // Transport failure revokes independently.
				return err
			}
		}
		return nil
	})
}

var errEISModifiersActive = unsupportedError("remote-desktop", "layout typing requires known keyboard state with no held or locked modifiers")

func (b *RemoteDesktopBackend) keyboardNeutral(allowUnobserved bool) bool {
	state := b.sender.modifiers.Load()
	return len(b.heldKeys) == 0 && (state.neutral() || state == nil && allowUnobserved)
}

type eiKeyAction struct {
	id uint32
	eiKeyStroke
}

// Fully preflight the batch on the writer against its current layout and
// caller-owned presses. A late unsupported action must never dispatch a prefix.
func (b *RemoteDesktopBackend) planKeyActions(actions []keySend, group uint32) ([]eiKeyAction, error) {
	plans := make([]eiKeyAction, len(actions))
	held := maps.Clone(b.heldKeys)
	names := maps.Clone(b.heldNames)
	if held == nil {
		held = make(map[uint32]bool)
	}
	if names == nil {
		names = make(map[uint32]uint32)
	}
	for i, action := range actions {
		if action.text != "" {
			if err := b.checkTextAction(action.text); err != nil {
				return nil, err
			}
			continue
		}
		if b.sender.keyboard == 0 || b.sender.keyboardDev == 0 {
			return nil, unsupportedError("remote-desktop", "keyboard input")
		}
		plan, err := b.planKeyAction(action, group, held, names)
		if err != nil {
			return nil, err
		}
		plans[i] = plan
	}
	return plans, nil
}

func (b *RemoteDesktopBackend) checkTextAction(value string) error {
	if !utf8.ValidString(value) {
		return errors.New("input: text must be valid UTF-8")
	}
	if strings.IndexByte(value, 0) >= 0 {
		return errors.New("input/eis: text contains embedded NUL byte")
	}
	if b.sender.text == 0 || b.sender.textDev == 0 {
		return unsupportedError("remote-desktop", "text input")
	}
	return nil
}

func (b *RemoteDesktopBackend) planKeyAction(action keySend, group uint32, held map[uint32]bool, names map[uint32]uint32) (eiKeyAction, error) {
	id, err := namedKeyIdentity(action.key)
	if err != nil {
		return eiKeyAction{}, err
	}
	if action.up {
		code, ok := names[id]
		if !ok {
			return eiKeyAction{}, fmt.Errorf("input/remote-desktop: key %q is not held", action.key)
		}
		stroke := eiKeyStroke{code: code}
		stroke.mods, err = b.keyActionModifiers(action, group, stroke, held)
		if err != nil {
			return eiKeyAction{}, err
		}
		delete(names, id)
		delete(held, code)
		return eiKeyAction{id: id, eiKeyStroke: stroke}, nil
	}
	stroke, err := b.sender.resolveKey(action.key, id, group)
	if err != nil {
		return eiKeyAction{}, err
	}
	if held[stroke.code] || names[id] != 0 {
		return eiKeyAction{}, fmt.Errorf("input/remote-desktop: key %q is already held", action.key)
	}
	mods, err := b.keyActionModifiers(action, group, stroke, held)
	if err != nil {
		return eiKeyAction{}, err
	}
	if action.down {
		if len(stroke.mods) > 0 {
			return eiKeyAction{}, unsupportedError("remote-desktop", "holding a named key that needs automatic layout modifiers")
		}
		held[stroke.code] = true
		names[id] = stroke.code
	}
	return eiKeyAction{id: id, eiKeyStroke: eiKeyStroke{code: stroke.code, mods: mods}}, nil
}

func (b *RemoteDesktopBackend) keyActionModifiers(action keySend, group uint32, stroke eiKeyStroke, held map[uint32]bool) ([]uint32, error) {
	var codes []uint32
	for _, name := range modifierNames(action.modifiers) {
		id, err := namedKeyIdentity(name)
		if err != nil {
			return nil, err
		}
		mod, err := b.sender.resolveKey(name, id, group)
		if err != nil {
			return nil, err
		}
		codes = append(codes, mod.code)
	}
	for _, code := range stroke.mods {
		if !slices.Contains(codes, code) {
			codes = append(codes, code)
		}
	}
	temporary := codes[:0]
	for _, code := range codes {
		if code == stroke.code {
			return nil, fmt.Errorf("input/remote-desktop: key %q is also its own modifier", action.key)
		}
		if !held[code] {
			temporary = append(temporary, code)
		}
	}
	return temporary, nil
}

func modifierNames(mod modifiers) []string {
	return appendModifierNames(nil, mod)
}

func appendModifierNames(names []string, mod modifiers) []string {
	if mod.shift {
		names = append(names, "shift")
	}
	if mod.ctrl {
		names = append(names, "ctrl")
	}
	if mod.alt {
		names = append(names, "alt")
	}
	if mod.super {
		names = append(names, "super")
	}
	return names
}

func (b *RemoteDesktopBackend) typeAction(action keySend, plan eiKeyAction) error { //nolint:gocyclo // Modifier and key transitions are emitted and tracked as ordered frames.
	keycode, temporary := plan.code, plan.mods
	var modifierDown, modifierUp [][]byte
	for _, modifier := range temporary {
		frame, err := eiKeyFrame(b.sender, modifier, true)
		if err != nil {
			return err
		}
		modifierDown = append(modifierDown, frame)
	}
	for index := len(temporary) - 1; index >= 0; index-- {
		frame, err := eiKeyFrame(b.sender, temporary[index], false)
		if err != nil {
			return err
		}
		modifierUp = append(modifierUp, frame)
	}
	var actionFrames [][]byte
	switch {
	case action.down:
		frame, err := eiKeyFrame(b.sender, keycode, true)
		if err != nil {
			return err
		}
		actionFrames = append(actionFrames, frame)
	case action.up:
		frame, err := eiKeyFrame(b.sender, keycode, false)
		if err != nil {
			return err
		}
		actionFrames = append(actionFrames, frame)
	default:
		down, err := eiKeyFrame(b.sender, keycode, true)
		if err != nil {
			return err
		}
		up, err := eiKeyFrame(b.sender, keycode, false)
		if err != nil {
			return err
		}
		actionFrames = append(actionFrames, down, up)
	}
	frames := make([][]byte, 0, len(modifierDown)+len(actionFrames)+len(modifierUp))
	frames = append(frames, modifierDown...)
	frames = append(frames, actionFrames...)
	frames = append(frames, modifierUp...)
	for i, frame := range frames {
		if err := b.write(frame); err != nil {
			return err
		}
		if i < len(modifierDown) {
			b.heldKeys[temporary[i]] = true
			continue
		}
		actionIndex := i - len(modifierDown)
		if actionIndex < len(actionFrames) {
			switch {
			case action.down && actionIndex == 0:
				b.heldKeys[keycode] = true
				b.heldNames[plan.id] = keycode
			case action.up && actionIndex == 0:
				delete(b.heldKeys, keycode)
				delete(b.heldNames, plan.id)
			case !action.down && !action.up && actionIndex == 0:
				b.heldKeys[keycode] = true
			case !action.down && !action.up && actionIndex == 1:
				delete(b.heldKeys, keycode)
			}
			continue
		}
		modifierIndex := i - len(modifierDown) - len(actionFrames)
		delete(b.heldKeys, temporary[len(temporary)-1-modifierIndex])
	}
	return nil
}

// PreflightLiteral checks text input on the authorized EIS connection.
func (b *RemoteDesktopBackend) PreflightLiteral(ctx context.Context, value string) error {
	if err := contextutil.Default(ctx).Err(); err != nil {
		return err
	}
	if err := b.stateError(); err != nil {
		return err
	}
	if value != "" && !b.sender.hasTextInput() && b.sender.hasLayoutKeyboard() {
		return b.layoutLiteral(contextutil.Default(ctx), value, false)
	}
	_, err := eiTextFrames(b.sender, value)
	return err
}

// TypeLiteral sends unparsed UTF-8 using the authorized EIS text or keyboard device.
func (b *RemoteDesktopBackend) TypeLiteral(ctx context.Context, value string) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.stateError(); err != nil {
		return err
	}
	if value != "" && !b.sender.hasTextInput() && b.sender.hasLayoutKeyboard() {
		return b.layoutLiteral(ctx, value, true)
	}
	frames, err := eiTextFrames(b.sender, value)
	if err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return b.submit(ctx, func() error { //nolint:contextcheck // command cancellation interrupts EIS writes; revocation owns independent teardown.
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := contextutil.CheckKeyboardDispatch(ctx); err != nil {
			return err
		}
		return b.write(frames...) //nolint:contextcheck // a failed send revokes the portal session outside the operation context.
	})
}

func (s *eiSender) hasTextInput() bool {
	return s.text != 0 && s.textDev != 0
}

func (s *eiSender) hasLayoutKeyboard() bool {
	return s.keyboard != 0 && s.keyboardDev != 0 && s.layout != nil
}

// Older KWin sends the first modifiers event after a shortcut changes the
// keyboard state. Only type when the connection has observed a neutral state.
func (b *RemoteDesktopBackend) layoutLiteral(ctx context.Context, value string, dispatch bool) error {
	if len(value) > 4096 || !utf8.ValidString(value) {
		return contextutil.InputNotDispatched(ctx, unsupportedError("remote-desktop", "layout typing requires valid UTF-8 of at most 4096 bytes"))
	}
	return b.submit(ctx, func() error {
		if err := b.waitSync(ctx); err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		state := b.sender.modifiers.Load()
		if !state.neutral() || len(b.heldKeys) != 0 {
			return contextutil.InputNotDispatched(ctx, errEISModifiersActive)
		}
		strokes, err := b.layoutLiteralStrokes(ctx, value, state.group)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		if !dispatch {
			return nil
		}
		return b.sendLayoutLiteral(ctx, state, strokes)
	})
}

func (b *RemoteDesktopBackend) sendLayoutLiteral(ctx context.Context, state *eiKeyboardModifiers, strokes []eiKeyStroke) error {
	if err := contextutil.CheckKeyboardDispatch(ctx); err != nil {
		return err
	}
	trace := &eiModifierTrace{}
	for _, stroke := range strokes {
		trace.expected = stroke.appendModifierTransitions(trace.expected)
	}
	b.literalTrace.Store(trace)
	defer b.literalTrace.Store(nil)
	if state != b.sender.modifiers.Load() {
		return contextutil.InputNotDispatched(ctx, errors.New("input/remote-desktop: keyboard state changed before typing"))
	}
	for i, stroke := range strokes {
		if err := ctx.Err(); err != nil {
			if i == 0 {
				return contextutil.InputNotDispatched(ctx, err)
			}
			return errors.Join(contextutil.ErrInputEffectsPossible, err)
		}
		if err := b.typeAction(keySend{}, eiKeyAction{eiKeyStroke: stroke}); err != nil { //nolint:contextcheck // Transport failure revokes the session and tears it down independently.
			return errors.Join(contextutil.ErrInputEffectsPossible, err)
		}
	}
	if err := b.waitSync(ctx); err != nil {
		return errors.Join(contextutil.ErrInputEffectsPossible, err)
	}
	latest := b.sender.modifiers.Load()
	if !latest.neutral() || latest.layoutEpoch != state.layoutEpoch || !trace.complete() {
		return errors.Join(contextutil.ErrInputEffectsPossible, errors.New("input/remote-desktop: keyboard state changed during typing"))
	}
	return nil
}

// EIS reports depressed modifier transitions for both injected and local keys.
// Compare the ordered transitions to the ones required by the compiled layout.
type eiModifierTrace struct {
	expected []uint32
	seen     atomic.Uint32
	mismatch atomic.Bool
}

func (trace *eiModifierTrace) observe(mask uint32) {
	index := trace.seen.Add(1) - 1
	if int(index) >= len(trace.expected) || mask != trace.expected[index] {
		trace.mismatch.Store(true)
	}
}

func (trace *eiModifierTrace) complete() bool {
	return int(trace.seen.Load()) == len(trace.expected) && !trace.mismatch.Load()
}

func (b *RemoteDesktopBackend) layoutLiteralStrokes(ctx context.Context, value string, group uint32) ([]eiKeyStroke, error) {
	strokes := make([]eiKeyStroke, 0, len(value))
	for _, r := range value {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !unicode.IsPrint(r) {
			return nil, unsupportedError("remote-desktop", "layout typing requires printable characters")
		}
		stroke, err := b.sender.resolveKey(string(r), uint32(literalKeysym(r)), group)
		if err != nil {
			return nil, err
		}
		strokes = append(strokes, stroke)
	}
	return strokes, nil
}

// ValidatePointerTarget checks whether the session authorizes a pointer
// destination without queuing any EIS commands.
func (b *RemoteDesktopBackend) ValidatePointerTarget(ctx context.Context, x, y int) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.stateError(); err != nil {
		return err
	}
	if err := b.validatePointerRegion(x, y); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return ctx.Err()
}

func (b *RemoteDesktopBackend) validatePointerRegion(x, y int) error {
	if !b.sender.hasAuthorizedPointer() {
		return unsupportedError("remote-desktop", "absolute pointer input")
	}
	if !b.sender.validatePoint(x, y) {
		return fmt.Errorf("input/remote-desktop: (%d,%d) is outside the authorized EIS regions", x, y)
	}
	_, _, err := eiPointerCoordinates(x, y)
	return err
}

// MouseMove moves the pointer to an absolute position.
func (b *RemoteDesktopBackend) MouseMove(ctx context.Context, x, y int) error {
	return b.move(ctx, x, y, false)
}

// MouseMoveAndFlush dispatches a move and waits for its EIS acknowledgment
// under one serialized command.
func (b *RemoteDesktopBackend) MouseMoveAndFlush(ctx context.Context, x, y int) error {
	return b.move(ctx, x, y, true)
}

func (b *RemoteDesktopBackend) move(ctx context.Context, x, y int, flush bool) error {
	if err := b.ValidatePointerTarget(ctx, x, y); err != nil {
		return err
	}
	if flush {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, remoteOperationTimeout)
		defer cancel()
	}
	return b.submit(ctx, func() error { //nolint:contextcheck // command cancellation interrupts EIS writes; revocation owns independent teardown.
		frame, err := eiPointerFrame(b.sender, x, y)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		if err := b.write(frame); err != nil { //nolint:contextcheck // a failed send revokes the portal session outside the operation context.
			return err
		}
		b.pointerX, b.pointerY, b.hasPointer = x, y, true
		if flush {
			return b.waitSync(ctx)
		}
		return nil
	})
}

func remoteButtonCode(button int) (uint32, error) {
	if err := validateMouseButton("remote-desktop", button); err != nil {
		return 0, err
	}
	switch button {
	case 1:
		return 0x110, nil
	case 2:
		return 0x112, nil
	default:
		return 0x111, nil
	}
}

// MouseClick moves to the target point and sends one button press and release.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (b *RemoteDesktopBackend) MouseClick(ctx context.Context, x, y, button int) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.stateError(); err != nil {
		return err
	}
	buttonCode, err := remoteButtonCode(button)
	if err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	// A click is a compound operation: refuse it before emitting pointer
	// motion if the session cannot send the required button frame.
	if b.sender.button == 0 || b.sender.buttonDev == 0 {
		return contextutil.InputNotDispatched(ctx, unsupportedError("remote-desktop", "button input"))
	}
	if err := b.validatePointerRegion(x, y); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return b.submit(ctx, func() error { //nolint:contextcheck // click cancellation or EIS failure retires the session with independent teardown.
		// A click ends with button-up. Do not release a button that the
		// caller previously held for a drag; validation precedes movement.
		if b.buttons[buttonCode] {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/remote-desktop: button %d: %w", button, ErrButtonAlreadyHeld))
		}
		move, err := eiPointerFrame(b.sender, x, y)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		if writeErr := b.write(move); writeErr != nil { //nolint:contextcheck // a failed send revokes the portal session outside the operation context.
			return writeErr
		}
		b.pointerX, b.pointerY, b.hasPointer = x, y, true
		down, err := eiButtonFrame(b.sender, buttonCode, true)
		if err != nil {
			return err
		}
		if writeErr := b.write(down); writeErr != nil { //nolint:contextcheck // a failed send revokes the portal session outside the operation context.
			return writeErr
		}
		b.buttons[buttonCode] = true
		if sleepErr := sleepContext(ctx, mouseClickHoldDuration); sleepErr != nil { //nolint:contextcheck // cancellation closes the portal session to clear the held button.
			return b.revoke(fmt.Errorf("mouse click canceled while button is held: %w", sleepErr)) //nolint:contextcheck // teardown uses an independent bounded context.
		}
		up, err := eiButtonFrame(b.sender, buttonCode, false)
		if err != nil {
			return err
		}
		writeErr := b.write(up) //nolint:contextcheck // a failed send revokes the portal session outside the operation context.
		if writeErr == nil {
			delete(b.buttons, buttonCode)
		}
		return writeErr
	})
}

// MouseDown presses and holds a supported pointer button.
func (b *RemoteDesktopBackend) MouseDown(ctx context.Context, button int) error {
	return b.mouseDown(ctx, button, false, 0, 0)
}

// MouseDownAt moves and presses within one operation. An existing hold
// prevents both the motion and the press.
func (b *RemoteDesktopBackend) MouseDownAt(ctx context.Context, x, y, button int) error {
	return b.mouseDown(ctx, button, true, x, y)
}

func (b *RemoteDesktopBackend) mouseDown(ctx context.Context, button int, move bool, x, y int) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	buttonCode, err := remoteButtonCode(button)
	if err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return b.submitCommand(ctx, func() error { //nolint:contextcheck // command cancellation interrupts EIS writes; revocation owns independent teardown.
		if b.sender.button == 0 || b.sender.buttonDev == 0 {
			return contextutil.InputNotDispatched(ctx, unsupportedError("remote-desktop", "button input"))
		}
		// A caller-held drag owns this button until its matching MouseUp.
		// Reject a second down before publishing duplicate EIS input.
		if b.buttons[buttonCode] {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/remote-desktop: button %d: %w", button, ErrButtonAlreadyHeld))
		}
		frame, err := eiButtonFrame(b.sender, buttonCode, true)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		if move {
			if err := b.validatePointerRegion(x, y); err != nil {
				return contextutil.InputNotDispatched(ctx, err)
			}
			motion, err := eiPointerFrame(b.sender, x, y)
			if err != nil {
				return contextutil.InputNotDispatched(ctx, err)
			}
			if err := b.write(motion); err != nil { //nolint:contextcheck // write failure revokes the EIS session.
				return err
			}
			b.pointerX, b.pointerY, b.hasPointer = x, y, true
		}
		writeErr := b.write(frame) //nolint:contextcheck // a failed send revokes the portal session outside the operation context.
		if writeErr == nil {
			b.buttons[buttonCode] = true
		}
		return writeErr
	}, true)
}

// MouseUp releases a supported pointer button.
func (b *RemoteDesktopBackend) MouseUp(ctx context.Context, button int) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	buttonCode, err := remoteButtonCode(button)
	if err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return b.submitCommand(ctx, func() error { //nolint:contextcheck // command cancellation interrupts EIS writes; revocation owns independent teardown.
		// Missing EIS authority is a capability failure regardless of the
		// caller's held state, and must never emit an object-zero frame.
		if b.sender.button == 0 || b.sender.buttonDev == 0 {
			return contextutil.InputNotDispatched(ctx, unsupportedError("remote-desktop", "button input"))
		}
		// Like modifier releases, a button release belongs to this caller only
		// when a prior successful down is recorded on the serialized writer.
		if !b.buttons[buttonCode] {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/remote-desktop: button %d is not held", button))
		}
		frame, err := eiButtonFrame(b.sender, buttonCode, false)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		writeErr := b.write(frame) //nolint:contextcheck // a failed send revokes the portal session outside the operation context.
		if writeErr == nil {
			delete(b.buttons, buttonCode)
		}
		return writeErr
	}, true)
}

// ScrollUp scrolls vertically toward the top of the content.
func (b *RemoteDesktopBackend) ScrollUp(ctx context.Context, clicks int) error {
	return b.scroll(ctx, 0, -clicks, clicks)
}

// ScrollDown scrolls vertically toward the bottom of the content.
func (b *RemoteDesktopBackend) ScrollDown(ctx context.Context, clicks int) error {
	return b.scroll(ctx, 0, clicks, clicks)
}

// ScrollLeft scrolls horizontally toward the left.
func (b *RemoteDesktopBackend) ScrollLeft(ctx context.Context, clicks int) error {
	return b.scroll(ctx, -clicks, 0, clicks)
}

// ScrollRight scrolls horizontally toward the right.
func (b *RemoteDesktopBackend) ScrollRight(ctx context.Context, clicks int) error {
	return b.scroll(ctx, clicks, 0, clicks)
}

func (b *RemoteDesktopBackend) scroll(ctx context.Context, x, y, clicks int) error {
	if ctx == nil {
		return errors.New("input/remote-desktop: nil operation context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.stateError(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	if clicks == 0 {
		return ctx.Err()
	}
	if b.sender.scroll == 0 || b.sender.scrollDev == 0 {
		return contextutil.InputNotDispatched(ctx, unsupportedError("remote-desktop", "scroll"))
	}
	if x > math.MaxInt32/120 || x < math.MinInt32/120 || y > math.MaxInt32/120 || y < math.MinInt32/120 {
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("input: scroll distance overflows the EIS protocol"))
	}
	return b.submit(ctx, func() error { //nolint:contextcheck // command cancellation interrupts EIS writes; revocation owns independent teardown.
		frame, err := eiScrollFrame(b.sender, int32(x*120), int32(y*120))
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		return b.write(frame) //nolint:contextcheck // a failed send revokes the portal session outside the operation context.
	})
}

// PointerLocation is unsupported because EIS does not expose the current pointer.
func (b *RemoteDesktopBackend) PointerLocation(ctx context.Context) (int, int, error) {
	if ctx == nil {
		return 0, 0, errors.New("input/remote-desktop: nil operation context")
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if err := b.stateError(); err != nil {
		return 0, 0, err
	}
	return 0, 0, unsupportedError("remote-desktop", "pointer location")
}

// Close releases held input, stops EIS devices, and closes the portal session.
func (b *RemoteDesktopBackend) Close() error {
	if b == nil {
		return nil
	}
	if b.sender == nil || b.portal == nil || b.commands == nil || b.stop == nil || b.writerDone == nil || b.closeDone == nil {
		return nil // no fully acquired session resources to own
	}
	if !b.closeStarted.CompareAndSwap(false, true) {
		<-b.closeDone
		return b.closeErr
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	if err := b.submit(cleanupCtx, func() error {
		b.stopping = true
		if err := b.releaseHeldInput(); err != nil { //nolint:contextcheck // The serialized writer applies cleanupCtx to writes. Transport failure revokes independently.
			return err
		}
		// The portal closes on a separate connection. Wait for the EIS server
		// to process all input and device stops before revoking the session.
		return b.waitSync(cleanupCtx)
	}); err != nil && !errors.Is(err, ErrRemoteDesktopUnavailable) && !errors.Is(err, ErrRemoteDesktopRevoked) {
		b.closeErr = errors.Join(b.closeErr, err)
	}
	cancel()
	close(b.stop)
	_ = b.sender.client.close()
	<-b.writerDone
	b.closeErr = errors.Join(b.closeErr, b.portal.close())
	close(b.closeDone)
	return b.closeErr
}

// ReleaseHeldInput releases EIS holds without stopping emulation or revoking
// the session. The same writer owns the input state and the release frames.
func (b *RemoteDesktopBackend) ReleaseHeldInput(ctx context.Context) error {
	return b.submitCommand(ctx, b.releaseEISHolds, true)
}

func (b *RemoteDesktopBackend) releaseEISHolds() error {
	var frames [][]byte
	for key := range b.heldKeys {
		frame, err := eiKeyFrame(b.sender, key, false)
		if err != nil {
			return err
		}
		frames = append(frames, frame)
	}
	for button := range b.buttons {
		frame, err := eiButtonFrame(b.sender, button, false)
		if err != nil {
			return err
		}
		frames = append(frames, frame)
	}
	if err := b.write(frames...); err != nil {
		return err
	}
	clear(b.heldKeys)
	clear(b.heldNames)
	clear(b.buttons)
	return nil
}

func (b *RemoteDesktopBackend) releaseHeldInput() error {
	if err := b.releaseEISHolds(); err != nil {
		return err
	}
	devices := []uint64{b.sender.keyboardDev, b.sender.buttonDev, b.sender.scrollDev, b.sender.textDev}
	for _, pointer := range b.sender.pointers {
		devices = append(devices, pointer.device)
	}
	seen := make(map[uint64]struct{}, len(devices))
	for _, id := range devices {
		if id == 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if err := b.sender.client.writeMessages(eiRequest(id, 2, eiU32(b.sender.client.serial.Load()))); err != nil {
			return b.revoke(fmt.Errorf("stop EIS device: %w", err))
		}
	}
	return nil
}

var _ Inputter = (*RemoteDesktopBackend)(nil)
var _ PointerCoordinateSpaceReporter = (*RemoteDesktopBackend)(nil)
