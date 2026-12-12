package perfuncted

import (
	"context"
	"errors"
	"github.com/nskaggs/perfuncted/v2/window"
	"sync"
	"time"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// operationScope is immutable policy associated with a session-bound handle.
// It never owns the underlying session or backend.
type operationScope struct {
	core     *sessionCore
	ctx      context.Context //nolint:containedctx // Immutable caller or subscription scope; never global mutable state.
	explicit bool
	timeout  time.Duration
}
type scopeDeadlineKey struct{}
type operationClass uint8

const (
	scopeShort operationClass = iota
	scopeMedium
	scopeLong
	scopeWait
	scopeStartup
	scopeDiagnostic
	scopeCleanup
	scopeStream
	scopeMotion
	scopeBatch
)

func (s operationScope) withContext(ctx context.Context) operationScope {
	s.ctx = ctx
	s.explicit = true
	return s
}
func (s operationScope) withTimeout(d time.Duration) operationScope { s.timeout = d; return s }

//nolint:gocyclo // Operation admission, deadline ownership and completion cleanup share the same lifetime.
func (s operationScope) begin(class operationClass, extra time.Duration) (context.Context, func(*error), error) {
	if s.explicit && s.ctx == nil || s.timeout < 0 {
		return nil, nil, ErrInvalidArgument
	}
	parent := contextutil.Default(s.ctx)
	var sharedLifetime bool
	if (class == scopeShort || class == scopeMedium) &&
		s.core != nil && s.core.ctx != nil {
		parent, sharedLifetime = contextutil.RepeatedOperationParent(parent, s.core.ctx, ErrSessionClosed, func(ctx context.Context) context.Context {
			return context.WithValue(ctx, scopeDeadlineKey{}, true)
		})
	}
	if err := contextutil.ErrorWithCause(parent); err != nil {
		return nil, nil, err
	}
	if class == scopeStream {
		return parent, func(*error) {}, nil
	}
	duration := s.duration(class, extra)
	// Repeated operations may share the session cancellation binding. Only
	// short operations and serial geometry or inventory scripts may reuse a timer.
	if sharedLifetime && (class == scopeShort || contextutil.X11GeometryScript(s.ctx) || contextutil.OutputListStartup(s.ctx)) {
		if ctx, disarm, ok := contextutil.StartSerialOperationDeadline(s.ctx, parent, duration); ok {
			return ctx, func(err *error) {
				disarm()
				joinScopeCause(ctx, err)
			}, nil
		}
	}
	// Without a caller context, the session itself is the cancellation parent.
	// A separate revocation hook is needed only when joining two lifetimes.
	bind := !sharedLifetime && s.core != nil && s.core.ctx != nil && class != scopeCleanup && class != scopeDiagnostic
	if bind && s.ctx == nil {
		parent = s.core.ctx
		bind = false
	}
	ctx, cancel := context.WithTimeout(parent, duration)
	// Composite waits retain bounded individual backend attempts.
	if s.ownsBackendDeadline(class, sharedLifetime) {
		ctx = context.WithValue(ctx, scopeDeadlineKey{}, true)
	}
	var stop func() bool
	if bind {
		ctx, cancel, stop = s.bindLifetime(ctx, cancel)
	}
	return ctx, func(err *error) {
		joinScopeCause(ctx, err)
		if stop != nil {
			stop()
		}
		cancel()
	}, nil
}

func (s operationScope) ownsBackendDeadline(class operationClass, sharedLifetime bool) bool {
	return !sharedLifetime && class != scopeWait && class != scopeDiagnostic && class != scopeCleanup &&
		(class != scopeBatch || s.timeout > 0)
}

func joinScopeCause(ctx context.Context, err *error) {
	if *err != nil {
		if cause := contextutil.ErrorWithCause(ctx); cause != nil && !errors.Is(*err, cause) {
			*err = errors.Join(*err, cause)
		}
	}
}
func (s operationScope) duration(class operationClass, extra time.Duration) time.Duration {
	policy := DefaultTimeoutPolicy
	if s.core != nil {
		policy = s.core.Timeouts()
	}
	duration := policy.Medium
	switch class {
	case scopeShort:
		duration = contextutil.AddTimeoutAllowance(policy.Short, extra)
	case scopeMedium:
		duration = contextutil.AddTimeoutAllowance(policy.Medium, extra)
	case scopeLong, scopeWait, scopeCleanup:
		duration = policy.Long
	case scopeBatch:
		duration = contextutil.AddTimeoutAllowance(policy.Long, extra)
	case scopeStartup:
		duration = policy.Startup
	case scopeDiagnostic:
		duration = policy.Long
	case scopeMotion:
		duration = policy.Short + extra
	}
	if s.timeout > 0 {
		duration = s.timeout
	}
	return duration
}

func (s operationScope) bindLifetime(ctx context.Context, cancel context.CancelFunc) (context.Context, context.CancelFunc, func() bool) {
	ctx, revoke := context.WithCancelCause(ctx)
	stop := context.AfterFunc(s.core.ctx, func() { revoke(ErrSessionClosed) })
	if s.core.ctx.Err() != nil {
		revoke(ErrSessionClosed)
	}
	return ctx, func() { revoke(context.Canceled); cancel() }, stop
}

func (s *Session) operationScope() operationScope {
	if s == nil {
		return operationScope{}
	}
	p := s.scope
	p.core = s.core
	return p
}
func (h InputBundle) operationScope() operationScope            { return h.scope }
func (h InputObservationBundle) operationScope() operationScope { return h.scope }
func (h ScreenBundle) operationScope() operationScope           { return h.scope }
func (h WindowBundle) operationScope() operationScope           { return h.scope }
func (h OutputBundle) operationScope() operationScope           { return h.scope }
func (h ClipboardBundle) operationScope() operationScope        { return h.scope }
func (h AccessibilityBundle) operationScope() operationScope    { return h.scope }
func (h *Window) operationScope() operationScope {
	if h == nil {
		return operationScope{}
	}
	return h.scope
}
func (h *Application) operationScope() operationScope {
	if h == nil {
		return operationScope{}
	}
	return h.scope
}
func (h *AccessibilityLocator) operationScope() operationScope {
	if h == nil {
		return operationScope{}
	}
	p := h.operation
	if p.core == nil && h.bundle != nil {
		p.core = h.bundle.session
	}
	return p
}

func (h ScreenBundle) backendHandle() screenHandle {
	if h.state == nil {
		return screenHandle{}
	}
	return h.state.screenHandle
}
func (h WindowBundle) backendHandle() windowHandle {
	if h.state == nil {
		return windowHandle{}
	}
	return h.state.windowHandle
}
func (h AccessibilityBundle) backendHandle() accessibilityHandle {
	if h.state == nil {
		return accessibilityHandle{}
	}
	return h.state.accessibilityHandle
}

// streamSetup keeps a caller-owned stream alive after the setup deadline has
// been disarmed. The session and caller can still revoke it.
type streamSetup struct {
	ctx     context.Context //nolint:containedctx // Immutable caller or subscription scope; never global mutable state.
	release func()
	finish  func() error
}

func (s operationScope) startStream() (streamSetup, error) {
	parent, _, err := s.begin(scopeStream, 0)
	if err != nil {
		return streamSetup{}, err
	}
	// Existing provider lifetime management suffices when no additional setup
	// bound was requested. In particular, avoid a retained child context.
	if s.timeout == 0 {
		return streamSetup{ctx: parent, release: func() {}, finish: func() error { return contextutil.ErrorWithCause(parent) }}, nil
	}
	ctx, cancel := context.WithCancelCause(parent)
	stopSession := func() bool { return false }
	if s.core != nil && s.core.ctx != nil {
		stopSession = context.AfterFunc(s.core.ctx, func() { cancel(ErrSessionClosed) })
		if s.core.ctx.Err() != nil {
			cancel(ErrSessionClosed)
		}
	}
	// Detach the session callback when the caller cancels independently.
	context.AfterFunc(ctx, func() { stopSession() })
	fired := make(chan struct{})
	timer := time.AfterFunc(s.timeout, func() {
		cancel(context.DeadlineExceeded)
		close(fired)
	})
	return streamSetup{
		ctx:     ctx,
		release: func() { stopSession(); cancel(context.Canceled) },
		finish: func() error {
			if !timer.Stop() {
				<-fired
			}
			return contextutil.ErrorWithCause(ctx)
		},
	}, nil
}

// scopedEvents adapts a provider stream to a caller's
// cancellation without closing the underlying provider channel.
func scopedEvents[T any](ctx context.Context, source <-chan T, release func()) <-chan T {
	out := make(chan T)
	go func() {
		defer close(out)
		defer release()
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-source:
				if !ok || ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case out <- event:
				}
			}
		}
	}()
	return out
}

// scopedObservation owns only a cancellation callback, not the observer.
// Close retains the provider's terminal error and releases the setup scope.
type scopedObservation struct {
	input.ObservationSubscription
	close func() error
}

func newScopedObservation(sub input.ObservationSubscription, setup streamSetup) input.ObservationSubscription {
	release := sync.OnceFunc(setup.release)
	// A provider may expose a separate terminal signal. Do not consume the
	// event channel to discover termination or change its overflow semantics.
	if terminal, ok := sub.(interface{ Done() <-chan struct{} }); ok {
		if done := terminal.Done(); done != nil {
			go func() {
				select {
				case <-done:
				case <-setup.ctx.Done():
				}
				release()
			}()
		}
	}
	return scopedObservation{ObservationSubscription: sub, close: sync.OnceValue(func() error {
		defer release()
		return sub.Close()
	})}
}

func (s scopedObservation) Close() error { return s.close() }

// windowEventFanout is owned by the session's fixed window capability.
// A single reader distributes bounded, lossy notifications to independent
// callers. A slow or canceled subscriber cannot drain another's stream.
type windowEventFanout struct {
	mu              sync.Mutex
	started, closed bool
	subs            map[chan window.Event]windowEventSubscriber
}

func (f *windowEventFanout) subscribe(ctx, lifetime context.Context, source <-chan window.Event, release func()) (<-chan window.Event, error) {
	f.mu.Lock()
	// Admission linearizes under the same lock as subscriber retirement.
	// Check lifetime first so a closed session retains its public error.
	var err error
	switch {
	case lifetime.Err() != nil:
		err = errors.Join(ErrSessionClosed, contextutil.ErrorWithCause(ctx))
	case ctx.Err() != nil:
		err = contextutil.ErrorWithCause(ctx)
	case f.closed || source == nil:
		err = ErrUnavailable
	}
	if err != nil {
		f.mu.Unlock()
		release()
		return nil, err
	}
	out := make(chan window.Event, 32)
	if f.subs == nil {
		f.subs = make(map[chan window.Event]windowEventSubscriber)
	}
	f.subs[out] = windowEventSubscriber{ctx, release}
	if !f.started {
		f.started = true
		go f.run(lifetime, source)
	}
	f.mu.Unlock()
	// Remove idle subscribers promptly. Release only the entry we removed,
	// and do so outside the lock.
	context.AfterFunc(ctx, func() {
		f.mu.Lock()
		sub, ok := f.subs[out]
		if ok {
			f.retireLocked(out)
		}
		f.mu.Unlock()
		if ok {
			sub.release()
		}
	})
	return out, nil
}

// retireLocked discards unread notifications before closing the subscription.
// The fan-out lock excludes all writers; concurrent readers can only reduce
// the buffered count. Notifications already received cannot be recalled.
func (f *windowEventFanout) retireLocked(ch chan window.Event) {
	delete(f.subs, ch)
	for {
		select {
		case <-ch:
		default:
			close(ch)
			return
		}
	}
}

// close retires all subscriptions synchronously. It is safe to call from
// session shutdown and from the provider reader's terminal path.
func (f *windowEventFanout) close() {
	f.mu.Lock()
	f.closed = true
	releases := make([]func(), 0, len(f.subs))
	for ch, sub := range f.subs {
		f.retireLocked(ch)
		releases = append(releases, sub.release)
	}
	f.mu.Unlock()
	for _, release := range releases {
		release()
	}
}

func (f *windowEventFanout) run(lifetime context.Context, source <-chan window.Event) {
	defer f.close()
	for {
		select {
		case <-lifetime.Done():
			return
		case event, ok := <-source:
			if !ok || lifetime.Err() != nil {
				return
			}
			f.mu.Lock()
			for ch, sub := range f.subs {
				if sub.ctx.Err() != nil || lifetime.Err() != nil {
					continue
				}
				select {
				case ch <- event:
				default:
				}
			}
			f.mu.Unlock()
		}
	}
}

type windowEventSubscriber struct {
	ctx     context.Context //nolint:containedctx // Immutable caller or subscription scope; never global mutable state.
	release func()
}
