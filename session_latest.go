package perfuncted

import (
	"context"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/latest"
	"github.com/nskaggs/perfuncted/v2/screen"
)

// LatestFrame owns the complete image. Captured is local completion time.
// Sequence starts at one. Skipped counts accepted images since the last read.
type LatestFrame struct {
	screen.Capture
	StreamID          string
	Sequence, Skipped uint64
	Captured          time.Time
	Backend, Mode     string
}

// FrameStream delivers the newest complete image from one fixed output.
type FrameStream struct {
	stream   *latest.Stream
	done     chan struct{}
	closeErr error
}

// ErrFrameStreamClosed reports explicit stream closure to waiting readers.
var ErrFrameStreamClosed = latest.ErrClosed

// Latest starts native image copy on a named, unrotated Sway output.
// Frames retain native pixels at fractional scales. A mapping change ends
// the stream without falling back to desktop capture or polling. Close the
// stream when finished.
func (h ScreenBundle) Latest(output string) (*FrameStream, error) {
	if output == "" {
		return nil, ErrInvalidArgument
	}
	parent, _, err := h.operationScope().begin(scopeStream, 0)
	if err != nil {
		return nil, err
	}
	if h.state == nil {
		return nil, ErrNilSession
	}
	if unavailable := h.state.checkAvailable("capture"); unavailable != nil {
		return nil, unavailable
	}
	open := capture.NativeOutput[screen.Capture](h.state.backend())
	if open == nil {
		return nil, ErrUnsupported
	}
	core := h.state.session
	core.lifecycleMu.Lock()
	if core.closed {
		core.lifecycleMu.Unlock()
		return nil, ErrSessionClosed
	}
	core.screenWatches.Add(1)
	core.lifecycleMu.Unlock()
	ctx, cancel := context.WithCancelCause(parent)

	stop := context.AfterFunc(core.ctx, func() { cancel(ErrSessionClosed) })
	setup, finish := context.WithTimeout(ctx, h.operationScope().duration(scopeMedium, 0))
	source, err := open(setup, output)
	if setup.Err() != nil {
		if source != nil {
			_ = source.Close()
		}
		err = context.Cause(setup)
	}
	finish()
	if err != nil {
		stop()
		cancel(err)
		core.screenWatches.Done()
		return nil, context.Cause(ctx)
	}
	s := &FrameStream{stream: latest.Start(ctx, source.Capture, (time.Second+29)/30, source.Check), done: make(chan struct{})}
	go func() {
		defer core.screenWatches.Done()
		defer close(s.done)
		defer stop()
		defer cancel(ErrFrameStreamClosed)
		<-s.stream.Done()
		s.closeErr = source.Close()
	}()
	return s, nil
}

// Next waits for a new frame. Canceling ctx ends only this read.
func (s *FrameStream) Next(ctx context.Context) (LatestFrame, error) {
	f, err := s.stream.Next(ctx)
	if err != nil {
		return LatestFrame{}, err
	}
	return LatestFrame{Capture: f.Capture, StreamID: f.StreamID, Sequence: f.Sequence, Skipped: f.Skipped, Captured: f.Captured, Backend: "ext-image-copy", Mode: "native"}, nil
}

// Close stops acquisition and waits for backend cleanup. It is safe to repeat.
func (s *FrameStream) Close() error {
	s.stream.Close()
	<-s.done
	return s.closeErr
}
