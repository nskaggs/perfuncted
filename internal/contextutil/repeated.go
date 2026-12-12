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
	ctx := &repeatedOperationContext{Context: Default(parent), deadline: &serialOperationDeadline{}}
	return ctx, ctx.release
}

func (ctx *repeatedOperationContext) release() {
	ctx.once.Do(func() {})
	if ctx.deadline != nil {
		ctx.deadline.release()
	}
	if ctx.stop != nil {
		ctx.stop()
		ctx.cancel(context.Canceled)
	}
}

// StartSerialOperationDeadline arms the shared timer for one operation.
// The session-bound lifetime supplies external cancellation.
func StartSerialOperationDeadline(original, bound context.Context, timeout time.Duration) (context.Context, func(), bool) {
	repeated, ok := original.(*repeatedOperationContext)
	if !ok || repeated.deadline == nil {
		return nil, nil, false
	}
	d := repeated.deadline
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadline = time.Now().Add(timeout)
	if d.timer == nil {
		d.Context, d.cancel = context.WithCancelCause(bound)
		d.parentDeadline, d.hasParentDeadline = bound.Deadline()
		d.timer = time.AfterFunc(timeout, d.expire)
	} else {
		d.timer.Reset(timeout)
	}
	return d, d.disarm, true
}

type serialOperationDeadline struct {
	context.Context   //nolint:containedctx // Implements context.Context for serial pointer operations.
	mu                sync.Mutex
	deadline          time.Time
	parentDeadline    time.Time
	hasParentDeadline bool
	timer             *time.Timer
	cancel            context.CancelCauseFunc
	abortTarget       interface{ Abort() }
	stopAbort         func() bool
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
		d.stopAbort = context.AfterFunc(d.Context, target.Abort) //nolint:contextcheck // Register the abort callback against the shared serial-operation deadline itself.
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
	}
}

func (d *serialOperationDeadline) disarm() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadline = time.Time{}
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
