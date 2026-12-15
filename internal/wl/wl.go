// Package wl is a minimal pure-Go Wayland client.
package wl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/pathutil"
	"github.com/nskaggs/perfuncted/v2/internal/unixstream"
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
	conn           *displaySocket
	objects        map[uint32]Proxy
	denseObjects   []Proxy
	initialObjects [2]Proxy // Client IDs 2 and 3 normally hold the registry and its first fence.
	nextID         uint32
	unpublished    roundTripCallback // Used only by the exclusive protocol reader.
	filtered       bool              // Filtered control connections use a smaller read buffer.
	compact        bool              // No descriptor queue or per-output event burst.

	// The dispatch gate owns frame progress across interrupted reads.
	reader      atomic.Pointer[protocolReader]
	incomingFDs *fdReader
	buf         []byte
	header      [8]byte
	headerRead  int
	bodyRead    int

	objectsMu      sync.Mutex
	closeOnce      sync.Once
	closeErr       error
	readInterrupt  socketInterrupt
	writeInterrupt socketInterrupt

	writeGate     protocolGate
	dispatchGate  protocolGate
	roundTripGate protocolGate
	operationGate protocolGate
}

func (ctx *Context) ensureOpen() error {
	if ctx == nil || ctx.conn == nil || !ctx.conn.closed.Load() {
		return nil
	}
	return net.ErrClosed
}

// PeerPID reports the process that opened this Unix Wayland socket.
func (ctx *Context) PeerPID() (uint32, error) {
	raw, err := ctx.conn.SyscallConn()
	if err != nil {
		return 0, ctx.conn.opError("raw-control", err)
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, ctx.conn.opError("raw-control", err)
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
	stream, err := unixstream.Dial(cancel, addr)
	if err != nil {
		return nil, err
	}
	ctx := &Context{
		conn:   &displaySocket{File: stream},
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
	size := max(2, min(int(ctx.nextID)+1+min(count, limit), limit)-2)
	ctx.denseObjects = make([]Proxy, size)
	for id, proxy := range ctx.objects {
		if slot := denseObjectSlot(id); slot < uint32(size) {
			ctx.denseObjects[slot] = proxy
			delete(ctx.objects, id)
		}
	}
	if len(ctx.objects) == 0 {
		ctx.objects = nil
	}
}

// Client IDs 2 and 3 already live in initialObjects. Reserve slots 0 and
// 1 for the first two compositor objects (often data offers), followed by
// client ID 4 onward. Unsigned subtraction leaves IDs 0 and 1 out of range.
func denseObjectSlot(id uint32) uint32 {
	const serverBase = 0xff000000
	if id-serverBase < 2 {
		return id - serverBase
	}
	return id - 2
}

// Both helpers require objectsMu. Sparse IDs and IDs beyond a reserved prefix
// use the map.
func (ctx *Context) object(id uint32) Proxy {
	if id == 2 || id == 3 {
		return ctx.initialObjects[id-2]
	}
	if slot := denseObjectSlot(id); slot < uint32(len(ctx.denseObjects)) {
		return ctx.denseObjects[slot]
	}
	return ctx.objects[id]
}

func (ctx *Context) storeObject(id uint32, proxy Proxy) {
	if id == 2 || id == 3 {
		ctx.initialObjects[id-2] = proxy
		return
	}
	slot := denseObjectSlot(id)
	switch {
	case slot < uint32(len(ctx.denseObjects)):
		ctx.denseObjects[slot] = proxy
	case proxy == nil:
		delete(ctx.objects, id)
	default:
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

// WriteMsgTimeout sends a descriptor-free request with a bounded lifetime.
// An uncontended send needs no timer. Contention and backpressure share
// the original deadline, including any time spent on the initial send.
func WriteMsgTimeout(parent context.Context, target Ctx, data []byte, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	ctx, ok := target.(*Context)
	if !ok || ctx == nil || ctx.conn == nil || !ctx.writeGate.state.CompareAndSwap(nil, &singleHolder) {
		timed, stop := context.WithDeadline(parent, deadline)
		defer stop()
		return target.WriteMsgContext(timed, data, nil)
	}
	defer ctx.writeGate.release()
	if err := ctx.checkOpen(parent); err != nil {
		return err
	}
	if !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	n, err := ctx.conn.send(data, nil, false)
	if err != nil || n == len(data) {
		return finishWriteResult(parent.Err(), n, 0, err, nil, len(data), 0)
	}
	// Keep the gate through any remaining bytes. An interrupted prefix
	// makes the connection unusable even if no further bytes were written.
	timed, stop := context.WithDeadline(parent, deadline)
	defer stop()
	if err = ctx.checkOpen(timed); err == nil {
		err = ctx.writeLocked(timed, data[n:], nil)
	}
	if n != 0 && err != nil {
		return errors.Join(err, ctx.Close())
	}
	return err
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

	if err := ctx.writeGate.acquire(cancel); err != nil {
		return err
	}
	defer ctx.writeGate.release()
	if err := ctx.checkOpen(cancel); err != nil {
		return err
	}

	return ctx.writeLocked(cancel, data, oob)
}

func (ctx *Context) writeLocked(cancel context.Context, data, oob []byte) error {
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

// Arm a deadline callback only when the socket may block. The write gate
// covers both attempts. Once a send transfers rights, never send them again.
func (ctx *Context) writeMsgUnixContext(cancel context.Context, data, oob []byte) (n, oobn int, err, resetErr error) {
	if len(data) != 0 && cancel.Done() != nil {
		n, err = ctx.conn.send(data, oob, false)
		if err != nil {
			return 0, 0, err, nil
		}
		if n == len(data) || n > 0 && len(oob) != 0 {
			return n, len(oob), nil, nil
		}
		if cancelErr := cancel.Err(); cancelErr != nil {
			return n, 0, cancelErr, nil
		}
	}
	stop := ctx.writeInterrupt.start(cancel, ctx.conn, false)
	if len(oob) == 0 {
		var tail int
		tail, err = ctx.conn.Write(data[n:])
		n += tail
	} else {
		n, oobn, err = ctx.conn.writeRights(data, oob)
	}
	resetErr = ctx.writeInterrupt.finish(stop, ctx.conn.SetWriteDeadline)
	return n, oobn, err, resetErr
}

// The read and write gates each own one watcher. On cancellation wait for
// that direction's callback before clearing the deadline and releasing the
// gate. Successful requests only need to detach the callback.
type socketInterrupt struct {
	interrupt func()
	done      chan struct{}
}

func (i *socketInterrupt) start(ctx context.Context, conn *displaySocket, read bool) func() bool {
	if ctx.Done() == nil {
		return nil
	}
	if i.interrupt == nil {
		i.done = make(chan struct{}, 1)
		i.interrupt = func() {
			if read {
				_ = conn.SetReadDeadline(time.Now())
			} else {
				_ = conn.SetWriteDeadline(time.Now())
			}
			i.done <- struct{}{}
		}
	}
	return context.AfterFunc(ctx, i.interrupt)
}

func (i *socketInterrupt) finish(stop func() bool, reset func(time.Time) error) error {
	if stop == nil || stop() {
		return nil
	}
	<-i.done
	return reset(time.Time{})
}

// Retain at most one idle reader per wire buffer size. A closed connection
// never shares read-ahead or its descriptor queue with the next session.
const (
	filteredReadBufferSize = 1536
	compactReadBufferSize  = 512
	// Filtered descriptor receivers use separate descriptors for large payloads.
	filteredFDReadBufferSize = 1024
	defaultReadBufferSize    = 4096
)

// Keep the registry reader with the wire buffer. Both are private to the
// current reader until recycleReader detaches the socket and unread data.
type protocolReader struct {
	bufio.Reader
	registry registryStream
}

var compactReader, filteredReader, filteredFDReader, fullReader atomic.Pointer[protocolReader]

// The dispatch gate or an unpublished session serializes reads. Remove the
// reader from the connection while in use so a concurrent Close can only
// recycle an idle reader. A reader in use at close can be garbage collected.
func (ctx *Context) takeReader() *protocolReader {
	if reader := ctx.reader.Swap(nil); reader != nil {
		return reader
	}
	var wire io.Reader = ctx.conn
	if ctx.incomingFDs != nil {
		wire = ctx.incomingFDs
	}
	slot, size := &fullReader, defaultReadBufferSize
	if ctx.filtered {
		slot, size = &filteredReader, filteredReadBufferSize
		if ctx.incomingFDs != nil {
			slot, size = &filteredFDReader, filteredFDReadBufferSize
		} else if ctx.compact {
			slot, size = &compactReader, compactReadBufferSize
		}
	}
	if reader := slot.Load(); reader != nil && slot.CompareAndSwap(reader, nil) {
		reader.Reset(wire)
		return reader
	}
	return &protocolReader{Reader: *bufio.NewReaderSize(wire, size)}
}

func (ctx *Context) recycleReader() {
	reader := ctx.reader.Swap(nil)
	if reader == nil {
		return
	}
	reader.Reset(nil)
	reader.registry = registryStream{}
	switch reader.Size() {
	case compactReadBufferSize:
		compactReader.CompareAndSwap(nil, reader)
	case filteredFDReadBufferSize:
		filteredFDReader.CompareAndSwap(nil, reader)
	case filteredReadBufferSize:
		filteredReader.CompareAndSwap(nil, reader)
	default:
		fullReader.CompareAndSwap(nil, reader)
	}
}

// Dispatch reads and dispatches exactly one Wayland message.
// Messages from unknown sender IDs are silently discarded (not an error).
func (ctx *Context) Dispatch() error {
	return ctx.DispatchContext(context.Background())
}

// dispatch reads and dispatches exactly one Wayland message.
func (ctx *Context) dispatch(reader *bufio.Reader) error {
	n, err := io.ReadFull(reader, ctx.header[ctx.headerRead:])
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
	if size > 0 && size <= reader.Size() {
		// Keep even a fragmented small frame in the socket buffer.
		// Borrow this frame through dispatch, which consumes data synchronously.
		data, err = reader.Peek(size)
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
			_, _ = reader.Discard(size)
		}()
	} else if size > 0 {
		if size > len(ctx.buf) {
			ctx.buf = make([]byte, size)
		}
		data = ctx.buf[:size:size]
		n, err := io.ReadFull(reader, data[ctx.bodyRead:])
		ctx.bodyRead += n
		if err != nil {
			return fmt.Errorf("wl: %w", err)
		}
	}
	ctx.headerRead, ctx.bodyRead = 0, 0
	return ctx.deliver(senderID, opcode, data)
}

// readSync uses the resumable reader for the first message of each read,
// then consumes complete buffered events up to the requested callback.
func (ctx *Context) readSync(cancel context.Context, reader *bufio.Reader, callback *roundTripCallback) error {
	for !callback.done {
		if err := ctx.dispatch(reader); err != nil {
			return err
		}
		if !callback.done && reader.Buffered() >= 8 {
			if err := ctx.drainSync(cancel, reader, callback); err != nil {
				return err
			}
		}
		if err := cancel.Err(); err != nil {
			return err
		}
	}
	return nil
}

// Drain whole buffered events through the sync callback. Leave fragmented
// or invalid frames to the resumable reader and never consume the event
// following the callback, even when it arrived in the same socket read.
func (ctx *Context) drainSync(cancel context.Context, reader *bufio.Reader, callback *roundTripCallback) error {
	n := reader.Buffered()
	frames, _ := reader.Peek(n)
	defer func() { _, _ = reader.Discard(n - len(frames)) }()
	for len(frames) >= 8 && !callback.done {
		word := Uint32(frames[4:])
		size := int(word >> 16)
		if size < 8 || size%4 != 0 || size > len(frames) {
			break
		}
		if err := cancel.Err(); err != nil {
			return err
		}
		id := Uint32(frames)
		var data []byte
		if size > 8 {
			data = frames[8:size:size]
		}
		frames = frames[size:]
		if err := ctx.deliver(id, word&0xffff, data); err != nil {
			return err
		}
	}
	return nil
}

func (ctx *Context) deliver(senderID, opcode uint32, data []byte) error {
	ctx.objectsMu.Lock()
	p := ctx.object(senderID)
	ctx.objectsMu.Unlock()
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
	if err := ctx.dispatchGate.acquire(cancel); err != nil {
		return err
	}
	defer ctx.dispatchGate.release()
	if err := ctx.checkOpen(cancel); err != nil {
		return err
	}
	return ctx.dispatchThrough(cancel, callback, done)
}

// bufferedFrame reports whether dispatch can finish without a socket
// read. Interrupted headers and bodies always resume with cancellation
// armed, even if the remaining bytes happen to be buffered.
func (ctx *Context) bufferedFrame(reader *bufio.Reader) bool {
	if ctx.headerRead != 0 || reader.Buffered() < 8 {
		return false
	}
	header, _ := reader.Peek(8)
	return int(Uint32(header[4:])>>16) <= reader.Buffered()
}

// dispatchThrough owns the socket read deadline until one message or a
// requested completion has been dispatched.
func (ctx *Context) dispatchThrough(cancel context.Context, callback *roundTripCallback, done func() bool) (err error) {
	slot := ctx.takeReader()
	reader := &slot.Reader
	var stop func() bool
	if callback != nil || done != nil || !ctx.bufferedFrame(reader) {
		stop = ctx.readInterrupt.start(cancel, ctx.conn, true)
	}
	// A caller-supplied dispatch predicate can panic. Always detach its
	// callback before reusing this reader and its cancellation signal.
	defer func() {
		resetErr := ctx.readInterrupt.finish(stop, ctx.conn.SetReadDeadline)
		ctx.reader.Store(slot)
		if cancelErr := cancel.Err(); cancelErr != nil {
			err = cancelErr
		}
		if resetErr != nil {
			cause := fmt.Errorf("wl: reset read deadline: %w", resetErr)
			if err == nil {
				err = cause
			} else {
				err = errors.Join(err, cause)
			}
		}
		if err == nil {
			err = ctx.ensureOpen()
		}
	}()
	if callback != nil {
		return ctx.readSync(cancel, reader, callback)
	}
	for done == nil || !done() {
		err = ctx.dispatch(reader)
		if err != nil || done == nil || cancel.Err() != nil {
			break
		}
	}
	return err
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
		// Closing the socket wakes blocked reads and writes. Never take
		// an I/O gate here, since an interrupted caller may hold it.
		ctx.closeErr = ctx.conn.Close()
		ctx.recycleReader()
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

// A gate starts idle (nil), then has either a single holder or a permanent
// token channel. Only contention needs a queue for cancelable waits.
// All callers recheck cancellation and connection closure after admission.
type protocolGate struct {
	state atomic.Pointer[chan struct{}]
}

var singleHolder chan struct{} // Only its address is used.

func (g *protocolGate) acquire(ctx context.Context) error {
	for {
		state := g.state.Load()
		if state == nil {
			if g.state.CompareAndSwap(nil, &singleHolder) {
				return nil
			}
			continue
		}
		if state == &singleHolder {
			// The current holder will pass the first token on release.
			queue := make(chan struct{}, 1)
			if !g.state.CompareAndSwap(state, &queue) {
				continue
			}
			state = &queue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-*state:
			return nil
		}
	}
}

func (g *protocolGate) release() {
	state := g.state.Load()
	if state == &singleHolder {
		if g.state.CompareAndSwap(state, nil) {
			return
		}
		// Only the transition to a permanent queue can win this race.
		state = g.state.Load()
	}
	*state <- struct{}{}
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
	if err := ctx.operationGate.acquire(cancel); err != nil {
		return err
	}
	defer ctx.operationGate.release()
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
	if err := ctx.roundTripGate.acquire(cancel); err != nil {
		return err
	}
	defer ctx.roundTripGate.release()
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
	id     uint32
	done   bool
	serial uint32
}

func (c *roundTripCallback) ID() uint32      { return c.id }
func (c *roundTripCallback) SetID(id uint32) { c.id = id }
func (*roundTripCallback) SetCtx(Ctx)        {}

func (c *roundTripCallback) Dispatch(opcode uint32, _ int, data []byte) {
	if opcode == 0 {
		if len(data) == 4 {
			c.serial = Uint32(data)
		}
		c.done = true
	}
}

// ── Registry ──────────────────────────────────────────────────────────────────

// GlobalEvent carries the data of a wl_registry.global event.
type GlobalEvent struct {
	Interface string
	Name      uint32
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
		if len(name) == 0 || bytes.IndexByte(name, 0) >= 0 || !utf8.Valid(name) {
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

// SocketIdentity holds the device and inode of a Wayland socket.
type SocketIdentity struct {
	device, inode uint64
}

func statSocket(path string) (SocketIdentity, bool) {
	var info syscall.Stat_t
	err := pathutil.Stat(path, &info)
	for err != nil && errors.Is(err, syscall.EINTR) {
		err = pathutil.Stat(path, &info)
	}
	if err != nil || info.Mode&syscall.S_IFMT != syscall.S_IFSOCK {
		return SocketIdentity{}, false
	}
	return SocketIdentity{device: info.Dev, inode: info.Ino}, true
}

// IdentifySocket follows symbolic links and returns nil for missing or non-socket paths.
func IdentifySocket(path string) *SocketIdentity {
	id, ok := statSocket(path)
	if !ok {
		return nil
	}
	return &id
}

// Matches rechecks the current socket without allocating an os.FileInfo.
func (id *SocketIdentity) Matches(path string) bool {
	current, ok := statSocket(path)
	return ok && id != nil && *id == current
}

// SocketReachable checks whether sock is an existing Wayland socket.
func SocketReachable(sock string) bool {
	_, ok := statSocket(sock)
	return ok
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

// globalNameBit uses the wire length (including the NUL) and first byte.
// Collisions go through the full interface comparison in Dispatch.
func globalNameBit(size int, first byte) uint64 {
	return 1 << ((size ^ int(first)) & 63)
}

func (r *Registry) interfaceMask() uint64 {
	var mask uint64
	for _, name := range r.trackedInterfaces {
		if name != "" {
			mask |= globalNameBit(len(name)+1, name[0])
		}
	}
	return mask
}

// dispatchBuffered consumes complete registry events during the initial sync
// of a private filtered session. Leave other senders, split frames, malformed
// sizes and the sync callback to the ordinary dispatcher.
func (s *Session) dispatchBuffered(reader *bufio.Reader) {
	n := reader.Buffered()
	if n < 8 {
		return
	}
	frames, _ := reader.Peek(n)
	rest := s.registryPrefix(frames)
	_, _ = reader.Discard(n - len(rest))
}

// registryPrefix dispatches only complete advertisements and returns the
// untouched suffix for the regular frame decoder.
func (s *Session) registryPrefix(frames []byte) []byte {
	r := s.Registry
	mask := r.interfaceMask()
	for len(frames) >= 8 && Uint32(frames) == r.ID() {
		word := Uint32(frames[4:])
		size := int(word >> 16)
		if size < 8 || size%4 != 0 || size > len(frames) {
			break
		}
		opcode := word & 0xffff
		data := frames[8:size:size]
		frames = frames[size:]
		// An unrelated global above the sorted snapshot's largest ID cannot
		// affect it. Older IDs need validation even for a filter miss since
		// a valid replacement must remove the previously tracked global.
		if opcode == 0 && len(data) > 8 && mask&globalNameBit(int(Uint32(data[4:])), data[8]) == 0 {
			if count := len(s.globals); count == 0 || Uint32(data) > s.globals[count-1].Name {
				continue
			}
		}
		r.Dispatch(opcode, -1, data)
	}
	return frames
}
