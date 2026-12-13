package contextutil

import (
	"context"
	"errors"
	"sync"
	"time"
)

type repeatedOperationContext struct {
	context.Context //nolint:containedctx // Implements context.Context for one explicitly scoped batch.
	once            sync.Once
	owner           context.Context //nolint:containedctx // Exact session lifetime identity for the shared binding.
	bound           context.Context //nolint:containedctx // Cached derived context released with this batch.
	cancel          context.CancelCauseFunc
	stop            func() bool
	deadline        *serialOperationDeadline
}

// WithRepeatedOperations lets sequential operations share one cancellation
// binding to their session. Each operation still sets its own deadline.
func WithRepeatedOperations(parent context.Context) (context.Context, func()) {
	ctx := &repeatedOperationContext{Context: Default(parent)}
	return ctx, ctx.release
}

// WithSerialOperationDeadlines reuses one timer for serial operations whose
// backend releases the operation context before returning. The caller must
// stop on the first failure and use the scope for one operation at a time.
func WithSerialOperationDeadlines(parent context.Context) (context.Context, func()) {
	// Keep the batch and its sole reusable deadline in one allocation.
	var scope struct {
		batch    repeatedOperationContext
		deadline serialOperationDeadline
	}
	scope.batch.Context = Default(parent)
	scope.batch.deadline = &scope.deadline
	return &scope.batch, scope.batch.release
}

func (ctx *repeatedOperationContext) release() {
	ctx.once.Do(func() {})
	if ctx.deadline != nil {
		ctx.deadline.release()
	}
	if ctx.stop != nil {
		ctx.stop()
		ctx.cancel(context.Canceled)
	} else if ctx.deadline != nil && ctx.deadline.cancel != nil {
		ctx.deadline.cancel(context.Canceled)
	}
}

// StartSerialOperationDeadline arms the shared timer for one operation.
// Pass the operation result to Finish to retain a concurrent cancellation
// cause, or nil when the caller has already checked for cancellation.
func StartSerialOperationDeadline(original context.Context, timeout time.Duration) (context.Context, OperationCompletion, bool) {
	repeated, ok := original.(*repeatedOperationContext)
	if !ok || repeated.deadline == nil {
		return nil, OperationCompletion{}, false
	}
	d := repeated.deadline
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadline = time.Now().Add(timeout)
	if d.timer == nil {
		// Serial batches stop at their first failure. A session binding
		// already owns cancellation, including deadline expiry.
		if repeated.bound != nil {
			d.Context, d.cancel = repeated.bound, repeated.cancel
		} else {
			d.Context, d.cancel = context.WithCancelCause(repeated.Context)
			d.abortParent = repeated
		}
		d.parentDeadline, d.hasParentDeadline = d.Context.Deadline()
		d.timer = time.AfterFunc(timeout, d.expire)
	} else {
		d.timer.Reset(timeout)
	}
	return d, OperationCompletion{ctx: d}, true
}

type serialOperationDeadline struct {
	context.Context   //nolint:containedctx // Implements context.Context for serial operations.
	mu                sync.Mutex
	deadline          time.Time
	abortParent       *repeatedOperationContext // Set only on standalone operations.
	parentDeadline    time.Time
	hasParentDeadline bool
	timer             *time.Timer
	cancel            context.CancelCauseFunc
	abortTarget       interface{ Abort() }
	stopAbort         func() bool
	transfer          func()
}

func (d *serialOperationDeadline) abort() {
	// A parent callback may run before the child has inherited its cause.
	<-d.Done()
	d.mu.Lock()
	target, interrupt := d.abortTarget, d.transfer
	d.mu.Unlock()
	target.Abort()
	if interrupt != nil {
		interrupt()
	}
}

// BindSerialTransfer extends a dedicated transport's cancellation handler
// to a final blocking transfer. Recheck ctx.Err before starting the read.
func BindSerialTransfer(ctx context.Context, interrupt func()) bool {
	d, ok := ctx.(*serialOperationDeadline)
	if !ok {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.abortTarget == nil || d.transfer != nil {
		return false
	}
	d.transfer = interrupt
	return true
}

// BindSerialOperationAbort interrupts a dedicated transport if the serial
// scope is canceled. The first transport remains bound until scope release.
// Targets must be comparable pointers. Other contexts or targets return false.
func BindSerialOperationAbort(ctx context.Context, target interface{ Abort() }) bool {
	d, ok := ctx.(*serialOperationDeadline)
	if !ok {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.abortTarget == nil {
		d.abortTarget = target
		// A standalone scope only ends on parent cancellation or expiry.
		// Share the parent's callback set with the child cancellation, and
		// let the timer dispatch the same abort if it wins. Session-bound
		// scopes also have a separate owner and must observe the child.
		binding := d.Context
		if d.abortParent != nil && d.Context.Err() == nil {
			binding = d.abortParent.Context
		}
		d.stopAbort = context.AfterFunc(binding, d.abort) //nolint:contextcheck // The serial scope owns both the shared parent and its timer.
	}
	return d.abortTarget == target
}

// ReusesSerialOperationDeadline reports whether ctx belongs to a serial
// sequence that ends on cancellation.
func ReusesSerialOperationDeadline(ctx context.Context) bool {
	_, ok := ctx.(*serialOperationDeadline)
	return ok
}

type repeatedDeadlineCause struct{}

func (repeatedDeadlineCause) Error() string { return context.DeadlineExceeded.Error() }
func (repeatedDeadlineCause) Unwrap() error { return context.DeadlineExceeded }

func (d *serialOperationDeadline) Deadline() (time.Time, bool) {
	d.mu.Lock()
	deadline := d.deadline
	d.mu.Unlock()
	if d.hasParentDeadline && (deadline.IsZero() || d.parentDeadline.Before(deadline)) {
		return d.parentDeadline, true
	}
	return deadline, !deadline.IsZero()
}

func (d *serialOperationDeadline) Err() error {
	if err := d.Context.Err(); err != nil {
		if errors.Is(context.Cause(d.Context), repeatedDeadlineCause{}) {
			return context.DeadlineExceeded
		}
		return err
	}
	return nil
}

func (d *serialOperationDeadline) expire() {
	d.mu.Lock()
	defer d.mu.Unlock()
	// A callback already dispatched by Stop may run during the next operation.
	// Only the currently armed deadline can cancel the sequence.
	if !d.deadline.IsZero() && !time.Now().Before(d.deadline) {
		d.cancel(repeatedDeadlineCause{})
		// Only a pending parent callback can be claimed by this timer.
		// A dispatched callback is already responsible for interrupting I/O.
		if d.abortParent != nil && d.stopAbort != nil && d.stopAbort() {
			go d.abort()
		}
	}
}

func (d *serialOperationDeadline) disarm() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadline = time.Time{}
	d.transfer = nil
	if d.timer != nil {
		d.timer.Stop()
	}
}

func (d *serialOperationDeadline) release() {
	d.disarm()
	if d.stopAbort != nil {
		d.stopAbort()
	}
}

// RepeatedOperationParent returns the shared lifetime binding when ctx is the
// exact batch parent. Decorate runs once for the binding. Explicitly derived
// child contexts keep their own scope.
func RepeatedOperationParent(ctx, owner context.Context, cause error, decorate func(context.Context) context.Context) (context.Context, bool) {
	repeated, ok := ctx.(*repeatedOperationContext)
	if !ok {
		return ctx, false
	}
	repeated.once.Do(func() {
		repeated.owner = owner
		repeated.bound, repeated.cancel = context.WithCancelCause(repeated.Context)
		repeated.bound = decorate(repeated.bound)
		repeated.stop = context.AfterFunc(owner, func() { repeated.cancel(cause) })
	})
	if repeated.owner != owner {
		return ctx, false
	}
	if owner.Err() != nil {
		repeated.cancel(cause)
	}
	return repeated.bound, true
}

// OperationCompletion holds cleanup for a single operation. Keeping Finish a
// concrete method lets the caller's named error stay on its stack.
type OperationCompletion struct {
	ctx    context.Context //nolint:containedctx // Scoped to one deferred completion, never stored on the session.
	cancel context.CancelFunc
	stop   func() bool
}

// NewOperationCompletion owns an operation's timeout and optional session binding.
func NewOperationCompletion(ctx context.Context, cancel context.CancelFunc, stop func() bool) OperationCompletion {
	return OperationCompletion{ctx: ctx, cancel: cancel, stop: stop}
}

// Finish joins a concurrent cancellation with a failed operation before
// releasing its context. A serial deadline is disarmed without canceling its batch.
func (c OperationCompletion) Finish(err *error) {
	if d, ok := c.ctx.(*serialOperationDeadline); ok {
		d.disarm()
	}
	if err != nil && *err != nil {
		if cause := ErrorWithCause(c.ctx); cause != nil && !errors.Is(*err, cause) {
			*err = errors.Join(*err, cause)
		}
	}
	if c.stop != nil {
		c.stop()
	}
	if c.cancel != nil {
		c.cancel()
	}
}
