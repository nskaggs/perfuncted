package perfuncted_test

import (
	"context"
	"errors"
	"image"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/screen"
)

type desktopWatchFixture struct {
	pftest.Screenshotter
	samples chan screen.Capture
}

func (f *desktopWatchFixture) CaptureDesktop(ctx context.Context) (screen.Capture, error) {
	select {
	case <-ctx.Done():
		return screen.Capture{}, ctx.Err()
	case c := <-f.samples:
		return c, nil
	}
}

func TestScreenWatchDesktopGeometryAndOwnedPixels(t *testing.T) {
	a := image.NewRGBA(image.Rect(0, 0, 4, 4))
	b := image.NewRGBA(a.Bounds())
	b.Pix[0] = 7
	c := image.NewRGBA(image.Rect(0, 0, 6, 4))
	source := &desktopWatchFixture{samples: make(chan screen.Capture, 3)}
	source.samples <- screen.Capture{Image: a, ScreenRect: image.Rect(-2, 5, 2, 9)}
	source.samples <- screen.Capture{Image: b, ScreenRect: image.Rect(-2, 5, 2, 9)}
	source.samples <- screen.Capture{Image: c, ScreenRect: image.Rect(-3, 5, 3, 9)}
	s := pftest.New(source, nil, nil, nil)
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream, err := s.Screen().WithContext(ctx).Watch(perfuncted.ScreenWatchOptions{Poll: time.Millisecond, IncludePixels: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	next := func() screen.ChangeFrame {
		t.Helper()
		select {
		case frame, ok := <-stream.Frames():
			if !ok {
				t.Fatalf("stream stopped: %v", stream.Err())
			}
			return frame
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return screen.ChangeFrame{}
		}
	}
	first := next()
	if !first.FullFrame || first.BaseFrameID != nil || first.GeometryVersion != 1 || len(first.Pixels) != 1 {
		t.Fatalf("initial: %+v", first)
	}
	firstPixels, ok := first.Pixels[0].(*image.RGBA)
	if !ok {
		t.Fatalf("initial pixels have type %T", first.Pixels[0])
	}
	firstPixels.Pix[0] = 99
	delta := next()
	if delta.FullFrame || delta.BaseFrameID == nil || *delta.BaseFrameID != 1 || len(delta.Pixels) != 1 ||
		delta.Pixels[0].Bounds() != image.Rect(0, 0, 1, 1) {
		t.Fatalf("incorrect delta: %+v", delta)
	}
	deltaPixels, ok := delta.Pixels[0].(*image.RGBA)
	if !ok || deltaPixels.Pix[0] != 7 || a.Pix[0] != 0 {
		t.Fatalf("owned delta pixels: %T, initial capture value %d", delta.Pixels[0], a.Pix[0])
	}
	full := next()
	if !full.FullFrame || full.BaseFrameID != nil || full.GeometryVersion != 2 || full.ScreenRect.Min.X != -3 {
		t.Fatalf("geometry resync: %+v", full)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestScreenWatchBackpressureAndSessionClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := make(chan struct{}, 3)
	source := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
		started <- struct{}{}
		return image.NewRGBA(image.Rect(0, 0, 2, 2)), nil
	}}
	s := pftest.New(source, nil, nil, nil)
	defer s.Close()
	stream, err := s.Screen().WithContext(ctx).Watch(perfuncted.ScreenWatchOptions{Region: image.Rect(0, 0, 2, 2), Poll: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-started:
		t.Fatal("sampled ahead of blocked consumer")
	case <-time.After(15 * time.Millisecond):
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-stream.Frames():
		if ok {
			t.Fatal("published after session closed")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !errors.Is(stream.Err(), perfuncted.ErrSessionClosed) {
		t.Fatalf("terminal error: %v", stream.Err())
	}
}

func TestScreenWatchUnsupportedDesktopIsExplicit(t *testing.T) {
	s := pftest.New(&pftest.Screenshotter{Width: 2, Height: 2}, nil, nil, nil)
	defer s.Close()
	if _, err := s.Screen().Capture(); !errors.Is(err, perfuncted.ErrUnsupported) {
		t.Fatalf("desktop error: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	w, err := s.Screen().WithContext(ctx).Watch()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, ok := <-w.Frames(); ok {
		t.Fatal("invented desktop provenance")
	}
	if !errors.Is(w.Err(), perfuncted.ErrUnsupported) {
		t.Fatalf("terminal error: %v", w.Err())
	}
}

func TestScreenWatchPortalRegionCannotClaimDesktopCoordinates(t *testing.T) {
	s := pftest.New(&screen.PortalDBusBackend{}, nil, nil, nil)
	defer s.Close()
	region := image.Rect(1040, 220, 1060, 240)
	bundle := s.Screen().WithContext(t.Context())
	if _, err := bundle.Capture(region); !errors.Is(err, perfuncted.ErrUnsupported) {
		t.Fatalf("portal returned mapped region: %v", err)
	}
	watch, err := bundle.Watch(perfuncted.ScreenWatchOptions{Region: region})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	if _, ok := <-watch.Frames(); ok || !errors.Is(watch.Err(), perfuncted.ErrUnsupported) {
		t.Fatalf("portal region watch frame=%v terminal error=%v", ok, watch.Err())
	}
}

func TestScreenWatchSubscribersKeepIndependentBases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	slowRegion := image.Rect(0, 0, 2, 2)
	fastRegion := image.Rect(2, 0, 4, 2)
	sampledSlow := make(chan struct{}, 1)
	var fastSamples atomic.Uint32
	source := &pftest.Screenshotter{GrabFunc: func(ctx context.Context, rect image.Rectangle) (image.Image, error) {
		img := image.NewRGBA(image.Rectangle{Max: rect.Size()})
		if rect == slowRegion {
			select {
			case sampledSlow <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			img.Pix[0] = byte(fastSamples.Add(1))
		}
		return img, nil
	}}
	s := pftest.New(source, nil, nil, nil)
	defer s.Close()
	start := func(region image.Rectangle) *perfuncted.ScreenWatch {
		t.Helper()
		w, err := s.Screen().WithContext(ctx).Watch(perfuncted.ScreenWatchOptions{Region: region, Poll: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = w.Close() })
		return w
	}
	next := func(w *perfuncted.ScreenWatch) screen.ChangeFrame {
		t.Helper()
		select {
		case frame, ok := <-w.Frames():
			if !ok {
				t.Fatalf("stream stopped: %v", w.Err())
			}
			return frame
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return screen.ChangeFrame{}
		}
	}
	slow := start(slowRegion)
	select {
	case <-sampledSlow:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	fast := start(fastRegion)
	first, delta := next(fast), next(fast)
	if !first.FullFrame || first.FrameID != 1 || delta.FrameID != 2 || delta.BaseFrameID == nil || *delta.BaseFrameID != 1 {
		t.Fatalf("fast subscriber frames: %+v, %+v", first, delta)
	}
	if first := next(slow); !first.FullFrame || first.FrameID != 1 || first.BaseFrameID != nil {
		t.Fatalf("slow subscriber did not retain its independent initial frame: %+v", first)
	}
}

func TestScreenWatchReportsCallerCancellationCause(t *testing.T) {
	source := &desktopWatchFixture{samples: make(chan screen.Capture)}
	s := pftest.New(source, nil, nil, nil)
	defer s.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	stream, err := s.Screen().WithContext(ctx).Watch()
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("watch interrupted")
	cancel(cause)
	err = stream.Close()
	if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Fatalf("close error = %v, want context cancellation and %v", err, cause)
	}
}
