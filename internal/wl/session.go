package wl

import (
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

	canonical, err := openSession(cancel, sock, false, nil)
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
	return openSession(setupCtx, sock, false, nil)
}

// NewOwnedFDSessionContext opens a private Wayland connection that can
// receive descriptor arguments from explicitly registered event handlers.
func NewOwnedFDSessionContext(ctx context.Context, sock string) (*Session, error) {
	setupCtx, cancelSetup := sessionSetupContext(ctx)
	defer cancelSetup()
	return openSession(setupCtx, sock, true, nil)
}

// NewOwnedFilteredSessionContext tracks only globals accepted by keep.
// The private caller must only bind interfaces tracked by that filter.
func NewOwnedFilteredSessionContext(ctx context.Context, sock string, keep func(string) bool) (*Session, error) {
	setupCtx, cancelSetup := sessionSetupContext(ctx)
	defer cancelSetup()
	return openSession(setupCtx, sock, false, keep)
}

func openSession(cancel context.Context, sock string, receiveFDs bool, keep func(string) bool) (*Session, error) {
	ctx, err := ConnectContext(cancel, sock)
	if err != nil {
		return nil, fmt.Errorf("wl: connect: %w", err)
	}
	if receiveFDs {
		ctx.incomingFDs = &fdReader{conn: ctx.conn}
	}
	d := NewDisplay(ctx)
	r := &Registry{}
	ctx.Register(r)
	canonical := &Session{
		Sock:             sock,
		Ctx:              ctx,
		Display:          d,
		Registry:         r,
		globals:          make([]GlobalEvent, 0),
		registryStarting: true,
	}
	if keep == nil {
		r.SetGlobalHandler(canonical.addGlobal)
	} else {
		r.SetGlobalHandler(func(event GlobalEvent) {
			if keep(event.Interface) {
				canonical.addGlobal(event)
			} else {
				canonical.removeGlobal(event.Name)
			}
		})
	}
	r.SetGlobalRemoveHandler(canonical.removeGlobal)
	// Send get_registry and its sync in one write. Install handlers first so
	// the registry events can be delivered as soon as the compositor answers.
	var request [24]byte
	putRegistryRequest(request[:12], r.ID())
	if err := ctx.syncUnpublished(cancel, request[:12]); err != nil {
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

// RoundTripUnpublished synchronizes a connection with a single protocol user.
// The caller must exclusively own all I/O, and cancellation closes the socket.
func (s *Session) RoundTripUnpublished(cancel context.Context, requests []byte) error {
	if s.ref != nil {
		return fmt.Errorf("wl: exclusive round trip requires an uncached connection")
	}
	return s.Ctx.syncUnpublished(cancel, requests)
}

func (ctx *Context) syncUnpublished(cancel context.Context, requests []byte) (err error) {
	if cancelErr := cancel.Err(); cancelErr != nil {
		return cancelErr
	}
	cb := &Callback{}
	done := false
	cb.SetDoneHandler(func() { done = true })
	ctx.Register(cb)
	defer ctx.Unregister(cb)
	var syncRequest [12]byte
	PutUint32(syncRequest[:], 1) // wl_display
	PutUint32(syncRequest[4:], 12<<16)
	PutUint32(syncRequest[8:], cb.ID())
	request := append(requests, syncRequest[:]...)

	stop := context.AfterFunc(cancel, func() { _ = ctx.Close() })
	defer func() {
		stop()
		if canceled := cancel.Err(); canceled != nil {
			err = canceled
		}
	}()
	n, err := ctx.conn.Write(request)
	if err != nil {
		return err
	}
	if n != len(request) {
		return io.ErrShortWrite
	}
	for !done {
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
	canonical := s.canonical()
	if canonical == nil {
		return dst
	}
	canonical.globalsMu.RLock()
	defer canonical.globalsMu.RUnlock()
	return append(dst, canonical.globals...)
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
	for i, existing := range canonical.globals {
		if existing.Name == ev.Name {
			canonical.globals[i] = ev
			sortGlobals(canonical.globals)
			return
		}
	}
	canonical.globals = append(canonical.globals, ev)
	sortGlobals(canonical.globals)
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
	remaining := canonical.globals[:0]
	for _, ev := range canonical.globals {
		if ev.Name != name {
			remaining = append(remaining, ev)
		} else {
			canonical.globalsRevision++
		}
	}
	canonical.globals = remaining
}

func sortGlobals(globals []GlobalEvent) {
	slices.SortFunc(globals, func(a, b GlobalEvent) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Interface, b.Interface); c != 0 {
			return c
		}
		return cmp.Compare(a.Version, b.Version)
	})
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
