// Package operation owns admission, cancellation, and shutdown for backends
// whose individual operations can block on external protocol or device I/O.
package operation

import (
	"context"
	"sync"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// Tracker is a zero-value-ready operation owner. One owner admits operations,
// cancels all admitted work on Close, then releases resources exactly once.
// Resource callbacks execute without holding the state mutex.
type Tracker struct {
	mu         sync.Mutex
	closed     bool
	closeOnce  sync.Once
	closeErr   error
	firstID    uint64
	first      context.CancelFunc
	active     map[uint64]context.CancelFunc
	activeDone chan struct{}
	next       uint64
}

// Begin admits one cancellable operation and returns its idempotent release.
// It refuses new work as soon as shutdown begins.
func (t *Tracker) Begin(ctx context.Context, closedErr error) (context.Context, func(), error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	opCtx, cancel := context.WithCancel(ctx)
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		cancel()
		return nil, nil, closedErr
	}
	t.next++
	id := t.next
	// Input and capture backends normally admit one call at a time.
	// Allocate an index only when multiple calls overlap.
	if t.first == nil {
		t.firstID, t.first = id, cancel
	} else {
		if t.active == nil {
			t.active = make(map[uint64]context.CancelFunc)
		}
		t.active[id] = cancel
	}
	t.mu.Unlock()

	// Each release cancels and removes only its own ID. The same mutex that protects
	// membership also lets only the last operation wake a waiting Close.
	finish := func() {
		cancel()
		t.mu.Lock()
		if t.firstID == id {
			t.first = nil
		} else {
			delete(t.active, id)
		}
		if t.activeDone != nil && t.first == nil && len(t.active) == 0 {
			close(t.activeDone)
			t.activeDone = nil
		}
		t.mu.Unlock()
	}
	return opCtx, finish, nil
}

// Closed reports whether shutdown has begun, including while resource cleanup
// or outstanding operation cancellation is still in progress.
func (t *Tracker) Closed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// Close rejects new admissions, cancels and drains existing operations, and
// runs release exactly once. Concurrent callers receive the same close error.
func (t *Tracker) Close(release func() error) error {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		first := t.first
		cancels := make([]context.CancelFunc, 0, len(t.active))
		for _, cancel := range t.active {
			cancels = append(cancels, cancel)
		}
		// Only shutdown waits for a drain. Once admission is closed, the
		// last release can signal this waiter under the same mutex.
		if first != nil || len(cancels) != 0 {
			t.activeDone = make(chan struct{})
		}
		done := t.activeDone
		t.mu.Unlock()

		if first != nil {
			first()
		}
		for _, cancel := range cancels {
			cancel()
		}
		if done != nil {
			<-done
		}
		if release != nil {
			t.closeErr = release()
		}
	})
	return t.closeErr
}
