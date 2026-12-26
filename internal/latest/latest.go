// Package latest delivers complete captures from a single owned producer.
package latest

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/screen"
)

// ErrClosed records explicit shutdown.
var ErrClosed = errors.New("capture stream closed")

// Frame is an accepted full image and its delivery metadata.
type Frame struct {
	screen.Capture
	StreamID                      string
	Sequence, Skipped, Generation uint64
	Captured                      time.Time
}

// Source returns independently owned images and honors cancellation.
type Source func(context.Context) (screen.Capture, error)

// Stream holds one pending image and one acquisition at a time.
type Stream struct {
	ctx                             context.Context //nolint:containedctx // Stream lifetime.
	cancel                          context.CancelCauseFunc
	ready                           chan struct{}
	done                            chan struct{}
	mu                              sync.Mutex
	pending                         Frame
	generation, sequence, delivered uint64
	check                           func(context.Context) error
}

// Start runs source at most once per interval. Check validates the target at delivery.
func Start(parent context.Context, source Source, interval time.Duration, check func(context.Context) error) *Stream {
	ctx, cancel := context.WithCancelCause(parent)
	s := &Stream{check: check, ctx: ctx, cancel: cancel, ready: make(chan struct{}, 1), done: make(chan struct{}), generation: 1}
	go s.run(source, interval)
	return s
}

func (s *Stream) run(source Source, interval time.Duration) {
	defer close(s.done)
	defer s.Invalidate()
	id := rand.Text()
	for s.ctx.Err() == nil {
		s.mu.Lock()
		generation := s.generation
		s.mu.Unlock()
		start := time.Now()
		c, err := source(s.ctx)
		if err != nil {
			s.cancel(err)
			return
		}
		frame := Frame{Capture: c, StreamID: id, Generation: generation, Captured: time.Now()}
		s.mu.Lock()
		if generation == s.generation && s.ctx.Err() == nil {
			s.sequence++
			frame.Sequence = s.sequence
			s.pending = frame
			select {
			case s.ready <- struct{}{}:
			default:
			}
		}
		s.mu.Unlock()
		if remaining := interval - time.Since(start); remaining > 0 {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(remaining):
			}
		}
	}
}

// Invalidate retires both queued and in-flight images before a mapping change.
func (s *Stream) Invalidate() {
	s.mu.Lock()
	s.generation++
	s.pending = Frame{}
	s.mu.Unlock()
}

// Next consumes one frame. A read deadline preserves the pending image.
func (s *Stream) Next(ctx context.Context) (Frame, error) {
	for {
		select {
		case <-ctx.Done():
			return Frame{}, contextutil.ErrorWithCause(ctx)
		case <-s.ctx.Done():
			return Frame{}, s.cause()
		case <-s.ready:
		}
		f, err := s.take(ctx)
		if err != nil || f.Sequence != 0 {
			return f, err
		}
	}
}

func (s *Stream) take(ctx context.Context) (Frame, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.pending
	if f.Sequence == 0 || f.Generation != s.generation {
		return Frame{}, nil
	}
	if s.check != nil && ctx.Err() == nil && s.ctx.Err() == nil {
		// Shutdown needs this lock to retire the pending frame. Interrupt
		// a blocked check even when the reader outlives the stream.
		checkCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(s.ctx, cancel) //nolint:contextcheck // The check inherits the read context and also stops with the stream.
		err := s.check(checkCtx)
		stop()
		cancel()
		if err != nil && ctx.Err() == nil {
			s.cancel(err)
		}
	}
	if err := s.cause(); err != nil {
		return Frame{}, err
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		select {
		case s.ready <- struct{}{}:
		default:
		}
		return Frame{}, err
	}
	s.pending = Frame{}
	f.Skipped = f.Sequence - s.delivered - 1
	s.delivered = f.Sequence
	return f, nil
}

// Close cancels capture and joins the producer.
func (s *Stream) Close() { s.cancel(ErrClosed); <-s.done }

// Done closes after the producer has stopped.
func (s *Stream) Done() <-chan struct{} { return s.done }
func (s *Stream) cause() error          { return context.Cause(s.ctx) }
