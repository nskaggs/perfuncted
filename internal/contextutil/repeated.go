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
	deadline        *repeatedPointerDeadline
}

// WithRepeatedOperations lets sequential operations share one cancellation
// binding to their session. Each operation still sets its own deadline.
func WithRepeatedOperations(parent context.Context) (context.Context, func()) {
	ctx := &repeatedOperationContext{Context: Default(parent)}
	return ctx, ctx.release
}

// WithRepeatedPointerOperations is for serial X11 operations whose backend releases
// the operation context before returning. The caller must stop on the first
// failure and must never run two operations against this scope concurrently.
func WithRepeatedPointerOperations(parent context.Context) (context.Context, func()) {
	ctx := &repeatedOperationContext{Context: Default(parent), deadline: &repeatedPointerDeadline{}}
	return ctx, ctx.release
}

func (ctx *repeatedOperationContext) release() {
	ctx.once.Do(func() {})
	if ctx.deadline != nil {
		ctx.deadline.disarm()
	}
	if ctx.stop != nil {
		ctx.stop()
		ctx.cancel(context.Canceled)
	}
}

// StartRepeatedPointerDeadline uses one timer for a sequence of scoped
// pointer operations. The session-bound lifetime supplies external cancellation.
func StartRepeatedPointerDeadline(original, bound context.Context, timeout time.Duration) (context.Context, func(), bool) {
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

type repeatedPointerDeadline struct {
	context.Context   //nolint:containedctx // Implements context.Context for serial pointer operations.
	mu                sync.Mutex
	deadline          time.Time
	parentDeadline    time.Time
	hasParentDeadline bool
	timer             *time.Timer
	cancel            context.CancelCauseFunc
}

// ReusesPointerDeadline reports whether ctx belongs to a sequence of pointer
// reads that ends as soon as any one read is canceled.
func ReusesPointerDeadline(ctx context.Context) bool {
	_, ok := ctx.(*repeatedPointerDeadline)
	return ok
}

type repeatedDeadlineCause struct{}

func (repeatedDeadlineCause) Error() string { return context.DeadlineExceeded.Error() }
func (repeatedDeadlineCause) Unwrap() error { return context.DeadlineExceeded }

func (d *repeatedPointerDeadline) Deadline() (time.Time, bool) {
	d.mu.Lock()
	deadline := d.deadline
	d.mu.Unlock()
	if d.hasParentDeadline && (deadline.IsZero() || d.parentDeadline.Before(deadline)) {
		return d.parentDeadline, true
	}
	return deadline, !deadline.IsZero()
}

func (d *repeatedPointerDeadline) Err() error {
	if err := d.Context.Err(); err != nil {
		if errors.Is(context.Cause(d.Context), repeatedDeadlineCause{}) {
			return context.DeadlineExceeded
		}
		return err
	}
	return nil
}

func (d *repeatedPointerDeadline) expire() {
	d.mu.Lock()
	defer d.mu.Unlock()
	// A callback already dispatched by Stop may run during the next operation.
	// Only the currently armed deadline can cancel the sequence.
	if !d.deadline.IsZero() && !time.Now().Before(d.deadline) {
		d.cancel(repeatedDeadlineCause{})
	}
}

func (d *repeatedPointerDeadline) disarm() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadline = time.Time{}
	if d.timer != nil {
		d.timer.Stop()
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
