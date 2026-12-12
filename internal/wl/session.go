package wl

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// Session encapsulates a Wayland connection and the display/registry helpers.
// It performs a registry round-trip to populate its advertised-global snapshot.
// NewSession shares a reference-counted connection per socket.
// NewOwnedSessionContext gives the caller its own connection.
type Session struct {
	Sock     string
	Ctx      *Context
	Display  *Display
	Registry *Registry

	ref             *sessionRef
	globalsMu       sync.RWMutex
	globals         []GlobalEvent
	globalsRevision uint64
	// Only the opening goroutine can see the registry until its first sync.
	registryStarting bool
	closeMu          sync.Mutex
	closeDone        bool
}

// sessionRef tracks a cached session and its reference count.
type sessionRef struct {
	sess *Session
	refs int
}

var (
	sessionCacheMu sync.Mutex
	sessionCache   = make(map[string]*sessionRef)
)

// liveSessionRef requires sessionCacheMu. Existing handles can release their
// old reference independently after the closed transport is evicted.
func liveSessionRef(sock string) *sessionRef {
	ref := sessionCache[sock]
	if ref != nil && ref.sess.Ctx.ensureOpen() != nil {
		delete(sessionCache, sock)
		return nil
	}
	return ref
}

// NewSession returns a cached, reference-counted Session for sock. If no
// session exists, a new connection is established and cached. Call Close() on
// the returned Session to release the reference.
func NewSession(sock string) (*Session, error) {
	return NewSessionContext(context.Background(), sock)
}

// NewSessionContext returns a cached, reference-counted Session for sock or
// establishes one while honoring cancel through connection and registry setup.
// A successful session is independent of cancel after this function returns.
func NewSessionContext(cancel context.Context, sock string) (*Session, error) {
	cancel = contextutil.Default(cancel)
	if err := cancel.Err(); err != nil {
		return nil, err
	}
	setupCtx, cancelSetup := sessionSetupContext(cancel)
	defer cancelSetup()
	cancel = setupCtx
	sessionCacheMu.Lock()
	if ref := liveSessionRef(sock); ref != nil {
		if err := cancel.Err(); err != nil {
			sessionCacheMu.Unlock()
			return nil, err
		}
		ref.refs++
		s := newSessionHandle(ref)
		sessionCacheMu.Unlock()
		return s, nil
	}
	sessionCacheMu.Unlock()

	canonical, err := openSession(cancel, sock, false, nil, nil)
	if err != nil {
		return nil, err
	}
	sessionCacheMu.Lock()
	// Another goroutine may have created the session while we were dialing.
	if ref := liveSessionRef(sock); ref != nil {
		if err := cancel.Err(); err != nil {
			sessionCacheMu.Unlock()
			_ = canonical.Ctx.Close()
			return nil, err
		}
		ref.refs++
		sessionCacheMu.Unlock()
		_ = canonical.Ctx.Close()
		return newSessionHandle(ref), nil
	}
	if err := cancel.Err(); err != nil {
		sessionCacheMu.Unlock()
		_ = canonical.Ctx.Close()
		return nil, err
	}
	ref := &sessionRef{sess: canonical, refs: 1}
	canonical.ref = ref
	sessionCache[sock] = ref
	sessionCacheMu.Unlock()
	return newSessionHandle(ref), nil
}

// NewOwnedSessionContext opens an independent connection for a backend that
// releases compositor objects by closing the connection.
func NewOwnedSessionContext(ctx context.Context, sock string) (*Session, error) {
	setupCtx, cancelSetup := sessionSetupContext(ctx)
	defer cancelSetup()
	return openSession(setupCtx, sock, false, nil, nil)
}

// NewOwnedFDSessionContext opens a private Wayland connection that can
// receive descriptor arguments from explicitly registered event handlers.
func NewOwnedFDSessionContext(ctx context.Context, sock string) (*Session, error) {
	setupCtx, cancelSetup := sessionSetupContext(ctx)
	defer cancelSetup()
	return openSession(setupCtx, sock, true, nil, nil)
}

// NewOwnedFilteredFDSessionContext accepts descriptors and tracks only the
// listed interfaces on a private connection.
// When supplied, afterRegistryRequest runs after the first write and must
// finish before registry events are dispatched.
func NewOwnedFilteredFDSessionContext(ctx context.Context, sock string, afterRegistryRequest func() error, interfaces ...string) (*Session, error) {
	setupCtx, cancelSetup := sessionSetupContext(ctx)
	defer cancelSetup()
	return openSession(setupCtx, sock, true, interfaces, afterRegistryRequest)
}

// NewOwnedFilteredSessionContext tracks only the listed interfaces.
// The private caller must only bind interfaces tracked by that filter.
func NewOwnedFilteredSessionContext(ctx context.Context, sock string, interfaces ...string) (*Session, error) {
	setupCtx, cancelSetup := sessionSetupContext(ctx)
	defer cancelSetup()
	return openSession(setupCtx, sock, false, interfaces, nil)
}

func openSession(cancel context.Context, sock string, receiveFDs bool, interfaces []string, afterRegistryRequest func() error) (*Session, error) {
	ctx, err := ConnectContext(cancel, sock)
	if err != nil {
		return nil, fmt.Errorf("wl: connect: %w", err)
	}
	if receiveFDs {
		ctx.incomingFDs = &fdReader{conn: ctx.conn}
	}
	if interfaces != nil {
		// Filtered clients bind a small set of control objects. Larger
		// messages still use the dispatcher's exact, resumable body read.
		const filteredReadBufferSize = 2048
		var wire io.Reader = ctx.conn
		if ctx.incomingFDs != nil {
			wire = ctx.incomingFDs
		}
		ctx.reader = bufio.NewReaderSize(wire, filteredReadBufferSize)
	}
	d := NewDisplay(ctx)
	r := &Registry{trackedInterfaces: interfaces}
	ctx.Register(r)
	// An unfiltered registry normally advertises dozens of interfaces.
	// A filtered client typically tracks just a manager and a few globals.
	capacity := 32
	if interfaces != nil {
		capacity = 4
	}
	canonical := &Session{
		Sock:             sock,
		Ctx:              ctx,
		Display:          d,
		Registry:         r,
		globals:          make([]GlobalEvent, 0, capacity),
		registryStarting: true,
	}
	r.SetGlobalHandler(canonical.addGlobal)
	r.SetGlobalRemoveHandler(canonical.removeGlobal)
	// Send get_registry and its sync in one write. Install handlers first so
	// the registry events can be delivered as soon as the compositor answers.
	var request [24]byte
	putRegistryRequest(request[:12], r.ID())
	if err := ctx.syncUnpublished(cancel, request[:12], nil, afterRegistryRequest); err != nil {
		_ = ctx.Close()
		return nil, fmt.Errorf("wl: registry round-trip: %w", err)
	}
	if err := cancel.Err(); err != nil {
		_ = ctx.Close()
		return nil, err
	}
	canonical.registryStarting = false

	return canonical, nil
}

// WriteUnpublished sends a batch on an exclusively owned connection.
// On any failure the caller must discard the connection. Cancellation
// closes the socket, including while a write is blocked.
func (s *Session) WriteUnpublished(cancel context.Context, requests []byte) error {
	if s.ref != nil {
		return fmt.Errorf("wl: exclusive write requires an uncached connection")
	}
	if err := s.Ctx.checkOpen(cancel); err != nil {
		return err
	}
	stop := s.Ctx.interruptUnpublished(cancel)
	n, err := s.Ctx.conn.Write(requests)
	stop()
	if canceled := cancel.Err(); canceled != nil {
		return canceled
	}
	if err == nil && n != len(requests) {
		return io.ErrShortWrite
	}
	return err
}

// RoundTripUnpublished synchronizes a connection with a single protocol user.
// The caller must exclusively own all I/O, and cancellation closes the socket.
func (s *Session) RoundTripUnpublished(cancel context.Context, requests, rights []byte) error {
	if s.ref != nil {
		return fmt.Errorf("wl: exclusive round trip requires an uncached connection")
	}
	return s.Ctx.syncUnpublished(cancel, requests, rights, nil)
}

// Abort interrupts an exclusive protocol operation on cancellation.
func (ctx *Context) Abort() { _ = ctx.Close() }

func (ctx *Context) interruptUnpublished(cancel context.Context) func() bool {
	if contextutil.BindSerialOperationAbort(cancel, ctx) {
		return func() bool { return true }
	}
	return context.AfterFunc(cancel, ctx.Abort)
}

func (ctx *Context) syncUnpublished(cancel context.Context, requests, rights []byte, afterRequest func() error) (err error) {
	if cancelErr := cancel.Err(); cancelErr != nil {
		return cancelErr
	}
	cb := &ctx.unpublished
	cb.done = false
	ctx.Register(cb)
	defer ctx.Unregister(cb)
	var syncRequest [12]byte
	PutUint32(syncRequest[:], 1) // wl_display
	PutUint32(syncRequest[4:], 12<<16)
	PutUint32(syncRequest[8:], cb.ID())
	requests = append(requests, syncRequest[:]...)
	request := requests

	stop := ctx.interruptUnpublished(cancel)
	defer func() {
		stop()
		if canceled := cancel.Err(); canceled != nil {
			err = canceled
		}
	}()
	if len(rights) == 0 {
		var n int
		n, err = ctx.conn.Write(request)
		if err == nil && n != len(request) {
			err = io.ErrShortWrite
		}
	} else {
		var n, sentRights int
		n, sentRights, err = ctx.conn.WriteMsgUnix(request, rights, nil)
		if err == nil && (n != len(request) || sentRights != len(rights)) {
			err = io.ErrShortWrite
		}
	}
	if err != nil {
		return err
	}
	if afterRequest != nil {
		if err := afterRequest(); err != nil {
			return err
		}
	}
	for !cb.done {
		if err := ctx.dispatch(); err != nil {
			return err
		}
	}
	return nil
}

func sessionSetupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return contextutil.WithTimeoutFallback(ctx, defaultRoundTripTimeout)
}

func newSessionHandle(ref *sessionRef) *Session {
	canonical := ref.sess
	return &Session{
		Sock:     canonical.Sock,
		Ctx:      canonical.Ctx,
		Display:  canonical.Display,
		Registry: canonical.Registry,
		ref:      ref,
	}
}

// GlobalsSnapshot returns all globals currently advertised by the compositor,
// sorted by their stable registry name. The returned slice is independent of
// the session and safe for callers to retain or modify.
func (s *Session) GlobalsSnapshot() []GlobalEvent {
	canonical := s.canonical()
	if canonical == nil {
		return []GlobalEvent{}
	}
	canonical.globalsMu.RLock()
	defer canonical.globalsMu.RUnlock()
	return slices.Clone(canonical.globals)
}

// AppendGlobalsSnapshot appends an independent registry snapshot to dst.
func (s *Session) AppendGlobalsSnapshot(dst []GlobalEvent) []GlobalEvent {
	globals, _ := s.AppendGlobalsSnapshotWithRevision(dst)
	return globals
}

// AppendGlobalsSnapshotWithRevision adds one event per global name, in ascending
// name order, and returns the revision of the same snapshot.
// With interface names, only matching globals are copied.
func (s *Session) AppendGlobalsSnapshotWithRevision(dst []GlobalEvent, interfaces ...string) ([]GlobalEvent, uint64) {
	canonical := s.canonical()
	if canonical == nil {
		return dst, 0
	}
	canonical.globalsMu.RLock()
	defer canonical.globalsMu.RUnlock()
	if len(interfaces) != 0 {
		for _, ev := range canonical.globals {
			if slices.Contains(interfaces, ev.Interface) {
				dst = append(dst, ev)
			}
		}
		return dst, canonical.globalsRevision
	}
	return append(dst, canonical.globals...), canonical.globalsRevision
}

// GlobalsRevision changes when a tracked global is advertised or removed.
func (s *Session) GlobalsRevision() uint64 {
	canonical := s.canonical()
	if canonical == nil {
		return 0
	}
	canonical.globalsMu.RLock()
	defer canonical.globalsMu.RUnlock()
	return canonical.globalsRevision
}

func (s *Session) canonical() *Session {
	if s == nil {
		return nil
	}
	if s.ref != nil && s.ref.sess != nil {
		return s.ref.sess
	}
	return s
}

func (s *Session) addGlobal(ev GlobalEvent) {
	canonical := s.canonical()
	if canonical == nil {
		return
	}
	if !canonical.registryStarting {
		canonical.globalsMu.Lock()
		defer canonical.globalsMu.Unlock()
	}
	canonical.globalsRevision++
	globals := canonical.globals
	if n := len(globals); n == 0 || ev.Name > globals[n-1].Name {
		globals = append(globals, ev)
		canonical.globals = globals
		return
	}
	i, found := slices.BinarySearchFunc(globals, ev.Name, compareGlobalName)
	if found {
		globals[i] = ev
		return
	}
	canonical.globals = slices.Insert(globals, i, ev)
}

func (s *Session) removeGlobal(name uint32) {
	canonical := s.canonical()
	if canonical == nil {
		return
	}
	if !canonical.registryStarting {
		canonical.globalsMu.Lock()
		defer canonical.globalsMu.Unlock()
	}
	if n := len(canonical.globals); n == 0 || name > canonical.globals[n-1].Name {
		return
	}
	i, found := slices.BinarySearchFunc(canonical.globals, name, compareGlobalName)
	if found {
		canonical.globals = slices.Delete(canonical.globals, i, i+1)
		canonical.globalsRevision++
	}
}

func compareGlobalName(ev GlobalEvent, name uint32) int {
	return cmp.Compare(ev.Name, name)
}

// Sync performs a synchronous wl_display.sync, pumping events until the
// sync callback is received. Mirrors Display.RoundTrip but operates on the
// Session's Display and Context.
func (s *Session) Sync() error {
	return s.SyncContext(context.Background())
}

// SyncContext performs a synchronous wl_display.sync that can be interrupted
// by ctx. It preserves the session's operation serialization for shared
// reference-counted connections.
func (s *Session) SyncContext(ctx context.Context) error {
	if s == nil || s.Display == nil {
		return nil
	}
	if s.isClosed() {
		return net.ErrClosed
	}
	return WithOperationContext(ctx, s.Ctx, func() error {
		return s.Display.RoundTripContext(ctx)
	})
}

func (s *Session) isClosed() bool {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	return s.closeDone
}

// OwnsConnection reports whether closing this handle closes its transport.
func (s *Session) OwnsConnection() bool { return s.ref == nil }

// Close closes an owned connection or releases one reference to a cached
// connection. The last cached reference closes the connection.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.closeMu.Lock()
	if s.closeDone {
		s.closeMu.Unlock()
		return nil
	}
	s.closeDone = true
	s.closeMu.Unlock()

	sessionCacheMu.Lock()
	ref, ok := sessionCache[s.Sock]
	if !ok || (s.ref != nil && ref != s.ref) || (s.ref == nil && ref.sess != s) {
		sessionCacheMu.Unlock()
		// The handle was already released, or it was never cached.
		if s.ref != nil || s.Ctx == nil {
			return nil
		}
		return s.Ctx.Close()
	}
	ref.refs--
	if ref.refs <= 0 {
		delete(sessionCache, s.Sock)
		sessionCacheMu.Unlock()
		if ref.sess.Ctx == nil {
			return nil
		}
		return ref.sess.Ctx.Close()
	}
	sessionCacheMu.Unlock()
	return nil
}

// VisitGlobals visits current globals in registry name order until visit returns

// false. The callback must not call back into the session.
func (s *Session) VisitGlobals(visit func(GlobalEvent) bool) {
	canonical := s.canonical()
	if canonical == nil {
		return
	}
	canonical.globalsMu.RLock()
	defer canonical.globalsMu.RUnlock()
	for _, ev := range canonical.globals {
		if !visit(ev) {
			return
		}
	}
}
