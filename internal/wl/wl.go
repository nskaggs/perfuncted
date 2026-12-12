// Package wl is a minimal pure-Go Wayland client.
package wl

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

var le = binary.LittleEndian

// ── Proxy interface and BaseProxy ─────────────────────────────────────────────

// Ctx represents a Wayland connection context used by proxies. It is an interface
// so tests can provide mocks implementing the required methods.
type Ctx interface {
	Register(p Proxy)
	SetProxy(id uint32, p Proxy)
	Unregister(p Proxy)
	WriteMsgContext(context.Context, []byte, []byte) error
	DispatchContext(context.Context) error
	WithOperationContext(context.Context, func() error) error
	Close() error
}

// WithOperation serializes a multi-message protocol operation on a context.
// The non-context form is retained for setup and other operations whose
// lifetime is owned by the caller.
func WithOperation(ctx Ctx, fn func() error) error {
	return ctx.WithOperationContext(context.Background(), fn)
}

// WithOperationContext serializes a complete logical operation and honors
// cancellation while waiting for the shared transport.
func WithOperationContext(cancel context.Context, ctx Ctx, fn func() error) error {
	return ctx.WithOperationContext(cancel, fn)
}

// WriteMsg sends a message using a background context. Context-bearing
// operations should call WriteMsgContext directly.
func WriteMsg(ctx Ctx, data, oob []byte) error {
	return ctx.WriteMsgContext(context.Background(), data, oob)
}

// DispatchContext reads one message and honors cancellation.
func DispatchContext(cancel context.Context, ctx Ctx) error {
	return ctx.DispatchContext(cancel)
}

// Proxy is implemented by all Wayland protocol objects.
type Proxy interface {
	ID() uint32
	SetID(uint32)
	SetCtx(Ctx)
	Dispatch(opcode uint32, fd int, data []byte)
}

// BaseProxy provides ID/context bookkeeping. Embed it in protocol object structs.
type BaseProxy struct {
	id  uint32
	ctx Ctx
}

func (b *BaseProxy) ID() uint32      { return b.id }
func (b *BaseProxy) SetID(id uint32) { b.id = id }
func (b *BaseProxy) SetCtx(c Ctx)    { b.ctx = c }
func (b *BaseProxy) Ctx() Ctx        { return b.ctx }

// RawProxy is a Proxy backed by a user-supplied dispatch function.
// Use it to implement custom Wayland protocols without code generation.
type RawProxy struct {
	BaseProxy
	OnEvent func(opcode uint32, fd int, data []byte)
}

func (p *RawProxy) Dispatch(opcode uint32, fd int, data []byte) {
	if p.OnEvent != nil {
		p.OnEvent(opcode, fd, data)
	}
}

// ── Context ───────────────────────────────────────────────────────────────────

// Context is a Wayland client connection and object registry.
type Context struct {
	conn           *net.UnixConn
	objects        map[uint32]Proxy
	denseObjects   []Proxy
	initialObjects [2]Proxy // Client IDs 2 and 3 normally hold the registry and its first fence.
	nextID         uint32
	unpublished    roundTripCallback // Used only by the exclusive protocol reader.

	// The dispatch gate owns frame progress across interrupted reads.
	reader      *bufio.Reader
	incomingFDs *fdReader
	buf         []byte
	header      [8]byte
	headerRead  int
	bodyRead    int

	objectsMu         sync.RWMutex
	closed            atomic.Bool
	closeOnce         sync.Once
	closeErr          error
	writeGateOnce     sync.Once
	writeGate         chan struct{}
	dispatchGateOnce  sync.Once
	dispatchGate      chan struct{}
	roundTripGateOnce sync.Once
	roundTripGate     chan struct{}
	operationGateOnce sync.Once
	operationGate     chan struct{}
}

func (ctx *Context) ensureOpen() error {
	if ctx == nil || ctx.conn == nil || !ctx.closed.Load() {
		return nil
	}
	return net.ErrClosed
}

// PeerPID reports the process that opened this Unix Wayland socket.
func (ctx *Context) PeerPID() (uint32, error) {
	raw, err := ctx.conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	if cred == nil || cred.Pid <= 0 {
		return 0, errors.New("wl: no compositor peer PID")
	}
	return uint32(cred.Pid), nil
}

func (ctx *Context) checkOpen(cancel context.Context) error {
	if err := ctx.ensureOpen(); err != nil {
		return err
	}
	return cancel.Err()
}

// Connect opens a Wayland connection to addr (must be an absolute socket path).
func Connect(addr string) (*Context, error) {
	return ConnectContext(context.Background(), addr)
}

// ConnectContext opens a Wayland connection to addr and honors cancellation
// while establishing the Unix socket connection.
func ConnectContext(cancel context.Context, addr string) (*Context, error) {
	cancel = contextutil.Default(cancel)
	if err := cancel.Err(); err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(cancel, "unix", addr)
	if err != nil {
		return nil, err
	}
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("wl: Unix dial returned %T", conn)
	}
	ctx := &Context{
		conn:   unixConn,
		nextID: 1,
	}
	return ctx, nil
}

// Register assigns the next client-side object ID to p and tracks it.
func (ctx *Context) Register(p Proxy) {
	ctx.objectsMu.Lock()
	defer ctx.objectsMu.Unlock()
	// A malformed compositor new_id may occupy an ID in the client-side
	// allocation sequence. Never overwrite an existing live protocol proxy.
	for {
		ctx.nextID++
		if ctx.nextID == 0 {
			continue
		}
		if ctx.object(ctx.nextID) == nil {
			break
		}
	}
	p.SetID(ctx.nextID)
	p.SetCtx(ctx)
	ctx.storeObject(ctx.nextID, p)
}

// SetProxy registers p with a specific compositor-assigned ID.
// Use this for server-created objects (new_id events from compositor side).
func (ctx *Context) SetProxy(id uint32, p Proxy) {
	ctx.objectsMu.Lock()
	defer ctx.objectsMu.Unlock()
	if id == 0 {
		return
	}
	if ctx.object(id) != nil {
		// Server-created objects cannot revoke existing connection objects.
		return
	}
	p.SetID(id)
	p.SetCtx(ctx)
	ctx.storeObject(id, p)
}

// ReserveClientObjects reserves a bounded prefix for a batch of sequential
// client-created objects. Sparse compositor IDs still use the map.
func (ctx *Context) ReserveClientObjects(count int) {
	const limit = 64
	ctx.objectsMu.Lock()
	defer ctx.objectsMu.Unlock()
	if count <= 0 || ctx.nextID >= limit || len(ctx.denseObjects) != 0 {
		return
	}
	size := min(int(ctx.nextID)+1+min(count, limit), limit)
	ctx.denseObjects = make([]Proxy, size)
	for id, proxy := range ctx.objects {
		if id < uint32(size) {
			ctx.denseObjects[id] = proxy
			delete(ctx.objects, id)
		}
	}
	if len(ctx.objects) == 0 {
		ctx.objects = nil
	}
}

// Both helpers require objectsMu. Sparse IDs and IDs beyond a reserved prefix
// use the map.
func (ctx *Context) object(id uint32) Proxy {
	if id == 2 || id == 3 {
		return ctx.initialObjects[id-2]
	}
	if id < uint32(len(ctx.denseObjects)) {
		return ctx.denseObjects[id]
	}
	return ctx.objects[id]
}

func (ctx *Context) storeObject(id uint32, proxy Proxy) {
	if id == 2 || id == 3 {
		ctx.initialObjects[id-2] = proxy
	} else if id < uint32(len(ctx.denseObjects)) {
		ctx.denseObjects[id] = proxy
	} else if proxy == nil {
		delete(ctx.objects, id)
	} else {
		if ctx.objects == nil {
			ctx.objects = make(map[uint32]Proxy)
		}
		ctx.objects[id] = proxy
	}
}

func (ctx *Context) unregister(id uint32, expected Proxy) {
	ctx.objectsMu.Lock()
	defer ctx.objectsMu.Unlock()
	if ctx.object(id) == expected {
		ctx.storeObject(id, nil)
	}
}

// Unregister removes p from the client-side object registry when it is still
// registered under the same ID. It is safe to call after a protocol destroy.
func (ctx *Context) Unregister(p Proxy) {
	if ctx == nil || p == nil {
		return
	}
	ctx.unregister(p.ID(), p)
}

// Unregister removes p from the context's client-side object registry.
func Unregister(ctx Ctx, p Proxy) {
	if ctx == nil || p == nil {
		return
	}
	ctx.Unregister(p)
}

// WriteMsg sends a raw Wayland message using a background context.
func (ctx *Context) WriteMsg(data, oob []byte) error {
	return ctx.WriteMsgContext(context.Background(), data, oob)
}

// WriteMsgContext sends a raw Wayland message and interrupts a blocked Unix
// socket write when cancel is done. The write lock covers both the write and
// deadline restoration, so cancellation cannot leak a deadline into a later
// operation.
func (ctx *Context) WriteMsgContext(cancel context.Context, data, oob []byte) error { //nolint:contextcheck // This method uses the caller's context to interrupt I/O; it does not derive one.
	if cancel == nil {
		cancel = context.Background() //nolint:contextcheck // nil is intentionally normalized for this low-level API.
	}
	if err := cancel.Err(); err != nil {
		return err
	}
	if ctx == nil || ctx.conn == nil {
		return nil
	}
	if err := ctx.ensureOpen(); err != nil {
		return err
	}

	select {
	case <-cancel.Done():
		return cancel.Err()
	case <-ctx.writeGateChannel():
	}
	defer func() { ctx.writeGateChannel() <- struct{}{} }()
	if err := ctx.checkOpen(cancel); err != nil {
		return err
	}

	n, oobn, err, resetErr := ctx.writeMsgUnixContext(cancel, data, oob)
	result := finishWriteResult(cancel.Err(), n, oobn, err, resetErr, len(data), len(oob))
	// A partial request or descriptor transfer cannot be rolled back on this
	// stream. Later callers must never append another frame to that prefix.
	wrotePrefix := (n > 0 || oobn > 0) && (n != len(data) || oobn != len(oob))
	if wrotePrefix || resetErr != nil {
		return errors.Join(result, ctx.Close())
	}
	return result
}

func finishWriteResult(cancelErr error, n, oobn int, writeErr, resetErr error, dataLen, oobLen int) error {
	resetCause := func() error {
		if resetErr == nil {
			return nil
		}
		return fmt.Errorf("wl: reset write deadline: %w", resetErr)
	}
	if writeErr != nil {
		if cancelErr != nil {
			if resetErr != nil {
				return errors.Join(cancelErr, writeErr, resetCause())
			}
			return errors.Join(cancelErr, writeErr)
		}
		if resetErr != nil {
			return errors.Join(writeErr, resetCause())
		}
		return writeErr
	}
	if resetErr != nil {
		if cancelErr != nil {
			return errors.Join(cancelErr, resetCause())
		}
		return resetCause()
	}
	if n != dataLen || oobn != oobLen {
		shortErr := fmt.Errorf("wl: short write (%d/%d data, %d/%d oob)", n, dataLen, oobn, oobLen)
		if cancelErr != nil {
			return errors.Join(cancelErr, shortErr)
		}
		return shortErr
	}
	// A complete successful write owns the request: cancellation observed
	// concurrently after the socket write completed must not report a false failure.
	return nil
}

// writeMsgUnixContext performs one write while a cancellation watcher can
// interrupt a blocked Unix socket write without closing the shared connection.
func (ctx *Context) writeMsgUnixContext(cancel context.Context, data, oob []byte) (n, oobn int, err, resetErr error) {
	finish := interruptSocketIO(cancel, ctx.conn.SetWriteDeadline)
	if len(oob) == 0 {
		n, err = ctx.conn.Write(data)
	} else {
		n, oobn, err = ctx.conn.WriteMsgUnix(data, oob, nil)
	}
	resetErr = finish()
	return n, oobn, err, resetErr
}

// interruptSocketIO sets a socket deadline only when the caller cancels.
// Finish clears that deadline while the read or write gate still owns that
// direction of the connection and prevents a late callback from setting it.
func interruptSocketIO(ctx context.Context, setDeadline func(time.Time) error) func() error {
	if ctx.Done() == nil {
		return func() error { return nil }
	}
	var state struct {
		sync.Mutex
		finished bool
	}
	stop := context.AfterFunc(ctx, func() {
		state.Lock()
		defer state.Unlock()
		if !state.finished {
			_ = setDeadline(time.Now())
		}
	})
	return func() error {
		if stop() {
			return nil
		}
		state.Lock()
		defer state.Unlock()
		state.finished = true
		return setDeadline(time.Time{})
	}
}

// Dispatch reads and dispatches exactly one Wayland message.
// Messages from unknown sender IDs are silently discarded (not an error).
func (ctx *Context) Dispatch() error {
	return ctx.DispatchContext(context.Background())
}

// dispatch reads and dispatches exactly one Wayland message.
//
//nolint:gocyclo // Wayland frame validation, buffered reads, descriptor handling and synchronous dispatch form one wire state machine.
func (ctx *Context) dispatch() error {
	// If the underlying connection is nil (tests may construct zero-value Contexts),
	// treat dispatch as a no-op rather than panicking.
	if ctx == nil || ctx.conn == nil {
		return nil
	}
	if ctx.reader == nil {
		// A registry reply usually contains several events in one burst.
		// Keep that burst buffered across per-message Dispatch calls.
		var wire io.Reader = ctx.conn
		if ctx.incomingFDs != nil {
			wire = ctx.incomingFDs
		}
		ctx.reader = bufio.NewReader(wire)
	}
	n, err := io.ReadFull(ctx.reader, ctx.header[ctx.headerRead:])
	ctx.headerRead += n
	if err != nil {
		return fmt.Errorf("wl: %w", err)
	}
	senderID := Uint32(ctx.header[0:4])
	sizeOpcode := Uint32(ctx.header[4:8])
	wireSize := sizeOpcode >> 16
	opcode := sizeOpcode & 0xffff
	if wireSize < 8 || wireSize%4 != 0 {
		ctx.headerRead = 0
		return fmt.Errorf("wl: invalid message size %d: must be at least 8 and 4-byte aligned", wireSize)
	}
	size := int(wireSize) - 8
	var data []byte
	if size > 0 && size <= ctx.reader.Size() {
		// Keep even a fragmented small frame in the socket buffer.
		// Borrow this frame through dispatch, which consumes data synchronously.
		data, err = ctx.reader.Peek(size)
		if err != nil {
			if err == io.EOF && len(data) > ctx.bodyRead {
				err = io.ErrUnexpectedEOF
			}
			// Peek leaves partial bytes buffered. Remember how many this
			// attempt read so EOF after a retry keeps its previous meaning.
			ctx.bodyRead = len(data)
			return fmt.Errorf("wl: %w", err)
		}
		data = data[:size:size]
		defer func() {
			// Peek proved this frame is already buffered; dispatch consumes it synchronously.
			_, _ = ctx.reader.Discard(size)
		}()
	} else if size > 0 {
		if size > len(ctx.buf) {
			ctx.buf = make([]byte, size)
		}
		data = ctx.buf[:size]
		n, err := io.ReadFull(ctx.reader, data[ctx.bodyRead:])
		ctx.bodyRead += n
		if err != nil {
			return fmt.Errorf("wl: %w", err)
		}
	}
	ctx.headerRead, ctx.bodyRead = 0, 0
	ctx.objectsMu.RLock()
	p := ctx.object(senderID)
	ctx.objectsMu.RUnlock()
	if p != nil {
		fd := -1
		if proxy, ok := p.(interface{ EventHasFD(uint32) bool }); ok && proxy.EventHasFD(opcode) {
			if ctx.incomingFDs == nil {
				return fmt.Errorf("wl: descriptor reception is disabled")
			}
			fd = ctx.incomingFDs.pop()
			if fd < 0 {
				return fmt.Errorf("wl: missing descriptor for object %d event %d", senderID, opcode)
			}
		}
		p.Dispatch(opcode, fd, data)
	}
	return nil
}

// DispatchContext reads and dispatches one Wayland message, interrupting the
// socket read when cancel is done. A read deadline preserves the connection for
// other users of a reference-counted session; callers decide whether a failed
// operation should discard it.
func (ctx *Context) DispatchContext(cancel context.Context) error { //nolint:contextcheck // cancel is the caller-owned context used to interrupt socket I/O.
	return ctx.dispatchContext(cancel, nil, nil)
}

// DispatchUntilContext dispatches through the first event satisfying done.
// A single read gate and cancellation watcher cover the entire sequence.
func (ctx *Context) DispatchUntilContext(cancel context.Context, done func() bool) error {
	return ctx.dispatchContext(cancel, nil, done)
}

//nolint:contextcheck // The low-level dispatch API intentionally normalizes a nil caller context.
func (ctx *Context) dispatchContext(cancel context.Context, callback *roundTripCallback, done func() bool) error {
	if cancel == nil {
		cancel = context.Background() //nolint:contextcheck // nil is intentionally normalized for this low-level API.
	}
	if err := cancel.Err(); err != nil {
		return err
	}
	if ctx == nil || ctx.conn == nil {
		return nil
	}
	if err := ctx.ensureOpen(); err != nil {
		return err
	}
	gate := ctx.dispatchGateChannel()
	select {
	case <-cancel.Done():
		return cancel.Err()
	case <-gate:
	}
	defer func() { gate <- struct{}{} }()
	if err := ctx.checkOpen(cancel); err != nil {
		return err
	}
	return ctx.dispatchThrough(cancel, callback, done)
}

// dispatchThrough owns the socket read deadline until one message or a
// requested completion has been dispatched.
func (ctx *Context) dispatchThrough(cancel context.Context, callback *roundTripCallback, done func() bool) error {
	finish := interruptSocketIO(cancel, ctx.conn.SetReadDeadline)
	var err error
	for {
		if (callback != nil && callback.done) || (done != nil && done()) {
			break
		}
		err = ctx.dispatch()
		if err != nil || (callback == nil && done == nil) || cancel.Err() != nil {
			break
		}
	}
	resetErr := finish()
	if cancelErr := cancel.Err(); cancelErr != nil {
		if resetErr != nil {
			return errors.Join(cancelErr, fmt.Errorf("wl: reset read deadline: %w", resetErr))
		}
		return cancelErr
	}
	if err != nil && resetErr != nil {
		return errors.Join(err, fmt.Errorf("wl: reset read deadline: %w", resetErr))
	}
	if resetErr != nil {
		return fmt.Errorf("wl: reset read deadline: %w", resetErr)
	}
	if err != nil {
		return err
	}
	return ctx.ensureOpen()
}

// Close marks the context closed and closes the Wayland socket connection.
// It is safe to call concurrently and interrupts active socket I/O.
// If the receiver or its underlying connection is nil (tests may construct
// partial contexts), treat it as a no-op rather than panicking.
func (ctx *Context) Close() error {
	if ctx == nil || ctx.conn == nil {
		return nil
	}
	ctx.closeOnce.Do(func() {
		// Mark the context before closing the socket so operations queued after
		// shutdown cannot start using the connection. Closing the socket itself
		// is deliberately not serialized behind an I/O gate: net.Conn.Close is
		// what interrupts an already-blocked read or write.
		ctx.closed.Store(true)
		ctx.closeErr = ctx.conn.Close()
		if ctx.incomingFDs != nil {
			ctx.incomingFDs.close()
		}
	})
	return ctx.closeErr
}

// WithOperation serializes a multi-message protocol operation using a
// background context.
func (ctx *Context) WithOperation(fn func() error) error {
	return ctx.WithOperationContext(context.Background(), fn)
}

func (ctx *Context) dispatchGateChannel() chan struct{} {
	ctx.dispatchGateOnce.Do(func() {
		ctx.dispatchGate = make(chan struct{}, 1)
		ctx.dispatchGate <- struct{}{}
	})
	return ctx.dispatchGate
}

func (ctx *Context) roundTripGateChannel() chan struct{} {
	ctx.roundTripGateOnce.Do(func() {
		ctx.roundTripGate = make(chan struct{}, 1)
		ctx.roundTripGate <- struct{}{}
	})
	return ctx.roundTripGate
}

func (ctx *Context) operationGateChannel() chan struct{} {
	ctx.operationGateOnce.Do(func() {
		ctx.operationGate = make(chan struct{}, 1)
		ctx.operationGate <- struct{}{}
	})
	return ctx.operationGate
}

func (ctx *Context) writeGateChannel() chan struct{} {
	ctx.writeGateOnce.Do(func() {
		ctx.writeGate = make(chan struct{}, 1)
		ctx.writeGate <- struct{}{}
	})
	return ctx.writeGate
}

// WithOperationContext serializes a complete logical operation and allows a
// caller to abandon admission while another owner is using the shared
// connection.
func (ctx *Context) WithOperationContext(cancel context.Context, fn func() error) error { //nolint:contextcheck // This method serializes an existing context; it does not derive one.
	if cancel == nil {
		cancel = context.Background() //nolint:contextcheck // nil is intentionally normalized for this low-level API.
	}
	if err := cancel.Err(); err != nil {
		return err
	}
	if err := ctx.ensureOpen(); err != nil {
		return err
	}
	gate := ctx.operationGateChannel()
	select {
	case <-cancel.Done():
		return cancel.Err()
	case <-gate:
	}
	defer func() { gate <- struct{}{} }()
	if err := ctx.checkOpen(cancel); err != nil {
		return err
	}
	return fn()
}

// ── Wire encoding helpers ─────────────────────────────────────────────────────

// PutUint32 encodes v into b[0:4] in little-endian byte order.
func PutUint32(b []byte, v uint32) { le.PutUint32(b, v) }

// Uint32 decodes a little-endian uint32 from b[0:4].
func Uint32(b []byte) uint32 { return le.Uint32(b) }

func put32(buf []byte, v uint32) []byte { return le.AppendUint32(buf, v) }

// putStr appends a Wayland wire-encoded string to buf.
// Format: length uint32 (strlen+1, includes null), string bytes, null+padding to 4B.
// The length field is strlen+1 per spec — NOT PaddedLen(strlen+1).
func putStr(buf []byte, s string) []byte {
	n := uint32(len(s) + 1) // includes null terminator
	buf = put32(buf, n)
	buf = append(buf, s...)
	padded := (n + 3) &^ 3        // round up to 4-byte boundary
	zeros := int(padded) - len(s) // null terminator + any extra padding bytes
	for i := 0; i < zeros; i++ {
		buf = append(buf, 0)
	}
	return buf
}

// ResolveSocketPath resolves a Wayland socket path from WAYLAND_DISPLAY and
// XDG_RUNTIME_DIR. Relative socket names require XDG_RUNTIME_DIR; otherwise
// the socket cannot be resolved and the empty string is returned.
func ResolveSocketPath(waylandDisplay, xdgRuntimeDir string) string {
	if waylandDisplay == "" {
		return ""
	}
	if filepath.IsAbs(waylandDisplay) {
		return waylandDisplay
	}
	if xdgRuntimeDir == "" {
		return ""
	}
	return filepath.Join(xdgRuntimeDir, waylandDisplay)
}

// ── Display ───────────────────────────────────────────────────────────────────

// Display represents wl_display, which is always object ID 1.
type Display struct{ ctx *Context }

// NewDisplay wraps an existing Context as a Display (wl_display = ID 1).
func NewDisplay(ctx *Context) *Display { return &Display{ctx: ctx} }

// Context returns the underlying connection context.
func (d *Display) Context() Ctx { return d.ctx }

// GetRegistry sends wl_display.get_registry and returns the Registry object.
func (d *Display) GetRegistry() (*Registry, error) {
	return d.GetRegistryContext(context.Background())
}

// GetRegistryContext sends wl_display.get_registry with cancellation-aware I/O.
func (d *Display) GetRegistryContext(cancel context.Context) (*Registry, error) {
	reg := &Registry{}
	d.ctx.Register(reg)
	var buf [12]byte
	putRegistryRequest(buf[:], reg.ID())
	if err := d.ctx.WriteMsgContext(cancel, buf[:], nil); err != nil {
		Unregister(d.ctx, reg)
		return nil, err
	}
	return reg, nil
}

func putRegistryRequest(buf []byte, id uint32) {
	PutUint32(buf[0:], 1)        // wl_display is always ID 1
	PutUint32(buf[4:], 12<<16|1) // size=12, opcode=1 (get_registry)
	PutUint32(buf[8:], id)
}

// Sync sends wl_display.sync and returns a Callback object.
func (d *Display) Sync() (*Callback, error) {
	return d.SyncContext(context.Background())
}

// SyncContext sends wl_display.sync with cancellation-aware I/O.
func (d *Display) SyncContext(cancel context.Context) (*Callback, error) {
	cb := &Callback{}
	d.ctx.Register(cb)
	var buf [12]byte
	PutUint32(buf[0:], 1)      // wl_display is always ID 1
	PutUint32(buf[4:], 12<<16) // size=12, opcode=0 (sync)
	PutUint32(buf[8:], cb.ID())
	if err := d.ctx.WriteMsgContext(cancel, buf[:], nil); err != nil {
		Unregister(d.ctx, cb)
		return nil, err
	}
	return cb, nil
}

// RoundTrip performs a synchronous wl_display.sync, pumping events until done.
func (d *Display) RoundTrip() error {
	if d == nil || d.ctx == nil {
		return nil
	}
	return d.ctx.RoundTrip()
}

// RoundTripContext performs a synchronous wl_display.sync, pumping events
// until done or cancel is canceled.
func (d *Display) RoundTripContext(cancel context.Context) error {
	return d.RoundTripAfter(cancel, nil, nil)
}

// RoundTripAfter sends complete requests and their descriptors in the same
// write as the display sync, then dispatches events through its callback.
// It may use spare capacity at the end of requests to append the sync.
func (d *Display) RoundTripAfter(cancel context.Context, requests, rights []byte) error {
	if d == nil || d.ctx == nil {
		return nil
	}
	return d.ctx.roundTripAfter(cancel, requests, rights)
}

// defaultRoundTripTimeout bounds the non-cancelable convenience round-trip
// used only by direct bootstrap callers. Session-bound backend setup uses a
// policy-bearing context and RoundTripContext; this ceiling prevents a direct
// convenience call from hanging forever. Tests may shrink it.
var defaultRoundTripTimeout = 10 * time.Second

// RoundTrip performs a synchronous wl_display.sync using this context. The
// round-trip lock prevents concurrent callers from consuming each other's sync
// callbacks on a shared connection.
func (ctx *Context) RoundTrip() error {
	rtCtx, cancel := context.WithTimeout(context.Background(), defaultRoundTripTimeout)
	defer cancel()
	return ctx.RoundTripContext(rtCtx)
}

// RoundTripContext performs a synchronous wl_display.sync, pumping events
// until done or cancel is canceled. The round-trip gate prevents concurrent
// callers from consuming each other's sync callbacks on a shared connection.
func (ctx *Context) RoundTripContext(cancel context.Context) error {
	return ctx.roundTripAfter(cancel, nil, nil)
}

func (ctx *Context) roundTripAfter(cancel context.Context, prefix, rights []byte) error { //nolint:contextcheck // cancel is the first method argument after the receiver.
	if cancel == nil {
		cancel = context.Background() //nolint:contextcheck // nil is intentionally normalized for this low-level API.
	}
	if err := cancel.Err(); err != nil {
		return err
	}
	if ctx == nil || ctx.conn == nil {
		return nil
	}
	if err := ctx.ensureOpen(); err != nil {
		return err
	}
	gate := ctx.roundTripGateChannel()
	select {
	case <-cancel.Done():
		return cancel.Err()
	case <-gate:
	}
	defer func() { gate <- struct{}{} }()
	if err := ctx.checkOpen(cancel); err != nil {
		return err
	}

	cb := &roundTripCallback{}
	ctx.Register(cb)
	defer ctx.unregister(cb.ID(), cb)
	var buf [12]byte
	PutUint32(buf[0:], 1)
	PutUint32(buf[4:], 12<<16)
	PutUint32(buf[8:], cb.ID())
	request := buf[:]
	if len(prefix) != 0 {
		request = append(prefix, request...)
	}
	if err := ctx.WriteMsgContext(cancel, request, rights); err != nil {
		return err
	}
	return ctx.dispatchContext(cancel, cb, nil)
}

// A round trip observes done under the dispatch gate, the same gate held by
// the reader that dispatches this callback.
type roundTripCallback struct {
	id   uint32
	done bool
}

func (c *roundTripCallback) ID() uint32      { return c.id }
func (c *roundTripCallback) SetID(id uint32) { c.id = id }
func (*roundTripCallback) SetCtx(Ctx)        {}

func (c *roundTripCallback) Dispatch(opcode uint32, _ int, _ []byte) {
	if opcode == 0 {
		c.done = true
	}
}

// ── Registry ──────────────────────────────────────────────────────────────────

// GlobalEvent carries the data of a wl_registry.global event.
type GlobalEvent struct {
	Name      uint32
	Interface string
	Version   uint32
}

// Registry wraps wl_registry.
type Registry struct {
	BaseProxy
	globalHandler       func(GlobalEvent)
	globalRemoveHandler func(uint32)
	trackedInterfaces   []string
}

// SetGlobalHandler registers f to receive wl_registry.global events.
func (r *Registry) SetGlobalHandler(f func(GlobalEvent)) { r.globalHandler = f }

// SetGlobalRemoveHandler registers f to receive wl_registry.global_remove events.
func (r *Registry) SetGlobalRemoveHandler(f func(uint32)) { r.globalRemoveHandler = f }

// Dispatch implements Proxy for incoming wl_registry events.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (r *Registry) Dispatch(opcode uint32, _ int, data []byte) {
	switch opcode {
	case 0:
		if r.globalHandler == nil || len(data) < 8 {
			return
		}
		ev := GlobalEvent{Name: Uint32(data[0:4])}
		slen := int(Uint32(data[4:8]))
		remaining := len(data) - 8
		if slen <= 0 || slen > remaining {
			return
		}
		stringStart := 8
		if data[stringStart+slen-1] != 0 {
			return
		}
		// The trailing NUL is the only terminator. An empty, embedded-NUL,
		// or invalid UTF-8 name is not a bindable interface identity.
		name := data[stringStart : stringStart+slen-1]
		if len(name) == 0 || strings.IndexByte(string(name), 0) >= 0 || !utf8.Valid(name) {
			return
		}
		extra := (4 - slen%4) % 4
		if extra > remaining-slen {
			return
		}
		padded := slen + extra
		off := stringStart + padded
		if off+4 > len(data) {
			return
		}
		ev.Version = Uint32(data[off : off+4])
		if ev.Version == 0 {
			return
		}
		if r.trackedInterfaces != nil {
			for _, iface := range r.trackedInterfaces {
				if string(name) == iface {
					ev.Interface = iface
					r.globalHandler(ev)
					return
				}
			}
			// A global ID can be announced again for an untracked interface.
			if r.globalRemoveHandler != nil {
				r.globalRemoveHandler(ev.Name)
			}
			return
		}
		ev.Interface = string(name)
		r.globalHandler(ev)
	case 1:
		if r.globalRemoveHandler != nil && len(data) >= 4 {
			r.globalRemoveHandler(Uint32(data[0:4]))
		}
	}
}

// Bind sends wl_registry.bind with correct Wayland string encoding.
// newID must be the ID of a Proxy already registered with the Context.
func (r *Registry) Bind(name uint32, iface string, ver, newID uint32) error {
	return r.BindContext(context.Background(), name, iface, ver, newID)
}

// BindContext sends wl_registry.bind with cancellation-aware I/O.
func (r *Registry) BindContext(cancel context.Context, name uint32, iface string, ver, newID uint32) error {
	var inline [96]byte
	buf, err := r.AppendBindRequest(inline[:0], name, iface, ver, newID)
	if err != nil {
		return err
	}
	return r.ctx.WriteMsgContext(cancel, buf, nil)
}

// AppendBindRequest appends a validated bind for a registered proxy to dst.
func (r *Registry) AppendBindRequest(dst []byte, name uint32, iface string, ver, newID uint32) ([]byte, error) {
	// Interface names are nonempty NUL-terminated Wayland strings. Binding
	// version zero or object ID zero is invalid on the wire; reject these
	// before sending a request that can disconnect the compositor client.
	if iface == "" || strings.IndexByte(iface, 0) >= 0 || !utf8.ValidString(iface) || ver == 0 || newID == 0 {
		return dst, fmt.Errorf("wl: invalid registry bind interface=%q version=%d new_id=%d", iface, ver, newID)
	}
	// Reserve the complete request so appending a protocol name and its
	// trailing fields does not grow the buffer several times.
	size := 24 + ((len(iface) + 4) &^ 3)
	if size > 65535 {
		return dst, fmt.Errorf("wl: registry bind interface too long: %d bytes", len(iface))
	}
	buf := slices.Grow(dst, size)
	buf = put32(buf, r.ID())
	buf = put32(buf, uint32(size)<<16) // opcode 0 = bind
	buf = put32(buf, name)
	buf = putStr(buf, iface)
	buf = put32(buf, ver)
	buf = put32(buf, newID)
	return buf, nil
}

// ── Callback ──────────────────────────────────────────────────────────────────

// Callback wraps wl_callback.
type Callback struct {
	BaseProxy
	doneHandler func()
}

// SetDoneHandler registers f to be called on wl_callback.done.
func (c *Callback) SetDoneHandler(f func()) { c.doneHandler = f }

// Dispatch implements Proxy.
func (c *Callback) Dispatch(opcode uint32, _ int, _ []byte) {
	if opcode == 0 && c.doneHandler != nil {
		c.doneHandler()
	}
}

// ── Shm ───────────────────────────────────────────────────────────────────────

// Shm wraps wl_shm.
type Shm struct{ BaseProxy }

// Dispatch implements Proxy (wl_shm.format events are ignored).
func (s *Shm) Dispatch(_ uint32, _ int, _ []byte) {}

// CreatePool sends wl_shm.create_pool(new_id, fd, size) and returns the pool.
// fd is passed as ancillary data (OOB), not in the message body.
func (s *Shm) CreatePool(fd int, size int32) (*ShmPool, error) {
	return s.CreatePoolContext(context.Background(), fd, size)
}

// CreatePoolContext sends wl_shm.create_pool with cancellation-aware I/O.
func (s *Shm) CreatePoolContext(cancel context.Context, fd int, size int32) (*ShmPool, error) {
	// wl_shm.create_pool requires a real descriptor and positive byte count.
	// Reject malformed requests before allocating a client object ID.
	if fd < 0 || size <= 0 {
		return nil, fmt.Errorf("wl: invalid shared-memory pool fd=%d size=%d", fd, size)
	}
	pool := &ShmPool{}
	s.ctx.Register(pool)
	var buf [16]byte
	PutUint32(buf[0:], s.ID())
	PutUint32(buf[4:], 16<<16) // size=16, opcode=0 (create_pool)
	PutUint32(buf[8:], pool.ID())
	PutUint32(buf[12:], uint32(size))
	if err := s.ctx.WriteMsgContext(cancel, buf[:], syscall.UnixRights(fd)); err != nil {
		Unregister(s.ctx, pool)
		return nil, err
	}
	return pool, nil
}

// ShmPool wraps wl_shm_pool.
type ShmPool struct{ BaseProxy }

// Dispatch implements Proxy.
func (p *ShmPool) Dispatch(_ uint32, _ int, _ []byte) {}

// CreateBuffer sends wl_shm_pool.create_buffer and returns the buffer.
func (p *ShmPool) CreateBuffer(offset, width, height, stride int32, format uint32) (*Buffer, error) {
	return p.CreateBufferContext(context.Background(), offset, width, height, stride, format)
}

// CreateBufferContext sends wl_shm_pool.create_buffer with cancellation-aware I/O.
func (p *ShmPool) CreateBufferContext(cancel context.Context, offset, width, height, stride int32, format uint32) (*Buffer, error) {
	// A compositor cannot map a buffer with negative offset or nonpositive
	// dimensions/stride. Keep invalid requests out of the object registry.
	if offset < 0 || width <= 0 || height <= 0 || stride <= 0 {
		return nil, fmt.Errorf("wl: invalid shared-memory buffer offset=%d dimensions=%dx%d stride=%d", offset, width, height, stride)
	}
	b := &Buffer{}
	p.ctx.Register(b)
	var buf [32]byte
	PutUint32(buf[0:], p.ID())
	PutUint32(buf[4:], 32<<16) // size=32, opcode=0 (create_buffer)
	PutUint32(buf[8:], b.ID())
	PutUint32(buf[12:], uint32(offset))
	PutUint32(buf[16:], uint32(width))
	PutUint32(buf[20:], uint32(height))
	PutUint32(buf[24:], uint32(stride))
	PutUint32(buf[28:], format)
	if err := p.ctx.WriteMsgContext(cancel, buf[:], nil); err != nil {
		Unregister(p.ctx, b)
		return nil, err
	}
	return b, nil
}

// Destroy sends wl_shm_pool.destroy.
func (p *ShmPool) Destroy() error {
	return p.DestroyContext(context.Background())
}

// DestroyContext sends wl_shm_pool.destroy with cancellation-aware I/O.
func (p *ShmPool) DestroyContext(cancel context.Context) error {
	var buf [8]byte
	PutUint32(buf[0:], p.ID())
	PutUint32(buf[4:], 8<<16|1) // size=8, opcode=1 (destroy)
	if err := p.ctx.WriteMsgContext(cancel, buf[:], nil); err != nil {
		return err
	}
	Unregister(p.ctx, p)
	return nil
}

// Buffer wraps wl_buffer.
type Buffer struct{ BaseProxy }

// Dispatch implements Proxy.
func (b *Buffer) Dispatch(_ uint32, _ int, _ []byte) {}

// Destroy sends wl_buffer.destroy.
func (b *Buffer) Destroy() error {
	return b.DestroyContext(context.Background())
}

// DestroyContext sends wl_buffer.destroy with cancellation-aware I/O.
func (b *Buffer) DestroyContext(cancel context.Context) error {
	var buf [8]byte
	PutUint32(buf[0:], b.ID())
	PutUint32(buf[4:], 8<<16) // size=8, opcode=0 (destroy)
	if err := b.ctx.WriteMsgContext(cancel, buf[:], nil); err != nil {
		return err
	}
	Unregister(b.ctx, b)
	return nil
}

// SocketReachable checks whether sock is an existing Wayland socket.
func SocketReachable(sock string) bool {
	info, err := os.Stat(sock)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// ListGlobals connects to sock, enumerates all advertised globals, and returns
// a set of interface names. Returns nil if the socket is unreachable.
func ListGlobals(sock string) map[string]bool {
	return ListGlobalsContext(context.Background(), sock)
}

// ListGlobalsContext enumerates advertised globals while ctx is active.
func ListGlobalsContext(ctx context.Context, sock string) map[string]bool {
	if sock == "" {
		return nil
	}
	s, err := NewSessionContext(ctx, sock)
	if err != nil {
		return nil
	}
	defer s.Close()
	canonical := s.canonical()
	canonical.globalsMu.RLock()
	defer canonical.globalsMu.RUnlock()
	globals := make(map[string]bool, len(canonical.globals))
	for _, ev := range canonical.globals {
		globals[ev.Interface] = true
	}
	return globals
}

// OutputModeCurrent is the wl_output.mode flag bit that marks a mode as the
// output's current one.
const OutputModeCurrent = 1

// OutputMode holds the arguments of a wl_output.mode event.
type OutputMode struct {
	Flags   uint32
	Width   uint32
	Height  uint32
	Refresh uint32
}

// DecodeOutputMode decodes a dispatched wl_output.mode payload.
//
// The event carries four arguments in order: flags, width, height, and
// refresh. A dispatched payload omits the object id and the size/opcode header,
// so the arguments start at offset zero. Decoding is defined here so every
// consumer reads the same offsets.
func DecodeOutputMode(data []byte) (OutputMode, bool) {
	if len(data) < 16 {
		return OutputMode{}, false
	}
	return OutputMode{
		Flags:   Uint32(data[0:4]),
		Width:   Uint32(data[4:8]),
		Height:  Uint32(data[8:12]),
		Refresh: Uint32(data[12:16]),
	}, true
}
