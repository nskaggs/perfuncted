package perfuncted_test

import (
	"context"
	"errors"
	"image"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/screen"
)

type latestBackend struct {
	pftest.Screenshotter
	capture.StreamOpener[screen.Capture]
}
type delayedSource struct{}

func (delayedSource) Capture(ctx context.Context) (screen.Capture, error) {
	select {
	case <-ctx.Done():
		return screen.Capture{}, ctx.Err()
	case <-time.After(time.Second):
		return screen.Capture{Image: image.NewRGBA(image.Rect(0, 0, 1, 1))}, nil
	}
}
func (delayedSource) Check(context.Context) error { return nil }
func (delayedSource) Close() error                { return nil }

func TestLatestSetupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &latestBackend{StreamOpener: func(ctx context.Context, target capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
			if target.Output == "slow" {
				time.Sleep(2 * time.Millisecond)
			}
			return delayedSource{}, nil
		}}
		session := pftest.New(backend, nil, nil, nil)
		defer session.Close()
		bundle := session.Screen().WithTimeout(time.Millisecond)
		if _, err := bundle.Latest("slow"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		s, err := bundle.Latest("fast")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if f, err := s.Next(t.Context()); err != nil || f.Sequence != 1 {
			t.Fatal(f, err)
		}
	})
}

func TestLatestReadScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &latestBackend{StreamOpener: func(context.Context, capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
			return delayedSource{}, nil
		}}
		session := pftest.New(backend, nil, nil, nil)
		defer session.Close()
		s, err := session.Screen().Latest("owned")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		cause := errors.New("reader stopped")
		read, cancel := context.WithCancelCause(t.Context())
		cancel(cause)
		if _, err := s.Next(read); !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
			t.Errorf("lost read cancellation: %v", err)
		}
		if _, err := s.Next(nil); !errors.Is(err, perfuncted.ErrInvalidArgument) {
			t.Error(err)
		}
		if f, err := s.Next(t.Context()); err != nil || f.Sequence != 1 {
			t.Fatal("reader invalidated stream", f, err)
		}
	})
}

func TestFrameStreamUninitialized(t *testing.T) {
	for _, s := range []*perfuncted.FrameStream{nil, {}} {
		if _, err := s.Next(t.Context()); !errors.Is(err, perfuncted.ErrFrameStreamClosed) {
			t.Error(err)
		}
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}
}

type lateSource struct {
	delayedSource
	failure error
}

func (s lateSource) Close() error { return s.failure }

func TestLatestLateSetupCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failure := errors.New("late cleanup failed")
	backend := &latestBackend{StreamOpener: func(context.Context, capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
		cancel()
		return lateSource{failure: failure}, nil
	}}
	session := pftest.New(backend, nil, nil, nil)
	defer session.Close()
	stream, err := session.Screen().WithContext(ctx).Latest("owned")
	if stream != nil || !errors.Is(err, context.Canceled) || !errors.Is(err, failure) {
		t.Fatalf("late start: %v %v", stream, err)
	}
}

type gatedCloseSource struct {
	delayedSource
	closing, release chan struct{}
	failure          error
}

func (s gatedCloseSource) Close() error {
	close(s.closing)
	<-s.release
	return s.failure
}

// Session shutdown must join source cleanup even when a caller retains the
// stream and supplied an independent lifetime for it.
func TestSessionCloseJoinsLatestSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := gatedCloseSource{closing: make(chan struct{}), release: make(chan struct{}), failure: errors.New("source cleanup")}
		backend := &latestBackend{StreamOpener: func(context.Context, capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
			return source, nil
		}}
		session := pftest.New(backend, nil, nil, nil)
		stream, err := session.Screen().WithContext(t.Context()).Latest("owned")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		done := make(chan error, 1)
		go func() { done <- session.Close() }()
		<-source.closing
		synctest.Wait()
		if len(done) != 0 {
			t.Error("session returned before source cleanup")
		}
		close(source.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Next(t.Context()); !errors.Is(err, perfuncted.ErrSessionClosed) {
			t.Fatalf("read after shutdown: %v", err)
		}
		if err := stream.Close(); !errors.Is(err, source.failure) {
			t.Fatalf("lost cleanup failure: %v", err)
		}
	})
}
