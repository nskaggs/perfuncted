package latest

import (
	"context"
	"errors"
	"image"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nskaggs/perfuncted/v2/screen"
	"go.uber.org/goleak"
)

func TestLateFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan chan byte)
		lost := errors.New("revoked")
		s := Start(t.Context(), func(ctx context.Context) (screen.Capture, error) {
			reply := make(chan byte)
			select {
			case requests <- reply:
			case <-ctx.Done():
				return screen.Capture{}, ctx.Err()
			}
			select {
			case v, ok := <-reply:
				if !ok {
					return screen.Capture{}, lost
				}
				img := image.NewRGBA(image.Rect(0, 0, int(v), 1))
				img.Pix[0] = v
				return screen.Capture{Image: img, ScreenRect: img.Bounds()}, nil
			case <-ctx.Done():
				return screen.Capture{}, ctx.Err()
			}
		}, time.Second, nil)
		defer s.Close()
		<-requests <- 1
		first, err := s.Next(t.Context())
		if err != nil || first.Sequence != 1 || first.Skipped != 0 || !first.Captured.Equal(time.Now()) {
			t.Fatal(first, err)
		}
		<-requests <- 2
		late := <-requests
		s.Invalidate()
		late <- 3
		fresh := <-requests
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if _, err := s.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		fresh <- 4
		f, err := s.Next(t.Context())
		if err != nil || f.Generation != 2 || f.Sequence != 3 || f.Skipped != 1 || f.Image.Bounds().Dx() != 4 || first.StreamID != f.StreamID {
			t.Fatal(f, err)
		}
		for i := 5; i <= 20; i++ {
			<-requests <- byte(i)
		}
		end := <-requests
		f, err = s.Next(t.Context())
		lastImg, lastOK := f.Image.(*image.RGBA)
		firstImg, firstOK := first.Image.(*image.RGBA)
		if err != nil || f.Skipped != 15 || f.Sequence != 19 || !lastOK || !firstOK || lastImg.Pix[0] != 20 || firstImg.Pix[0] != 1 {
			t.Fatal(f, err)
		}
		go func() { synctest.Wait(); close(end) }()
		if _, err := s.Next(t.Context()); !errors.Is(err, lost) {
			t.Fatal(err)
		}
	})
}

func TestStalledClose(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	for range 100 {
		ctx, cancel := context.WithCancelCause(t.Context())
		started := make(chan struct{})
		s := Start(ctx, func(ctx context.Context) (screen.Capture, error) {
			close(started)
			<-ctx.Done()
			return screen.Capture{}, ctx.Err()
		}, time.Second, nil)
		<-started
		start := time.Now()
		cancel(context.Canceled)
		s.Close()
		s.Close()
		if _, err := s.Next(t.Context()); !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
			t.Fatal(err)
		}
	}
}

func TestRevokedBeforeDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denied := errors.New("permission revoked")
		s := Start(t.Context(), func(context.Context) (screen.Capture, error) {
			return screen.Capture{Image: image.NewRGBA(image.Rect(0, 0, 1, 1))}, nil
		}, time.Second, func(context.Context) error { return denied })
		defer s.Close()
		synctest.Wait()
		for range 2 {
			if frame, err := s.Next(t.Context()); !errors.Is(err, denied) || frame.Image != nil {
				t.Fatalf("revoked stream returned %v, %v", frame, err)
			}
		}
	})
}

func TestCloseDuringDeliveryCheck(t *testing.T) {
	checking := make(chan struct{})
	s := Start(t.Context(), func(context.Context) (screen.Capture, error) {
		return screen.Capture{Image: image.NewRGBA(image.Rect(0, 0, 1, 1))}, nil
	}, time.Hour, func(ctx context.Context) error {
		close(checking)
		<-ctx.Done()
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Errorf("check waited for the read deadline: %v", ctx.Err())
		}
		return ctx.Err()
	})
	read, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	go func() {
		<-checking
		s.Close()
	}()
	if f, err := s.Next(read); !errors.Is(err, ErrClosed) || f.Image != nil {
		t.Fatal(f, err)
	}
	<-s.Done()
}

func TestCancelDuringDeliveryCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		read, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		cause := errors.New("read abandoned")
		checks := 0
		s := Start(t.Context(), func(context.Context) (screen.Capture, error) {
			return screen.Capture{Image: image.NewRGBA(image.Rect(0, 0, 1, 1))}, nil
		}, time.Hour, func(ctx context.Context) error {
			checks++
			cancel(cause)
			return ctx.Err()
		})
		defer s.Close()
		if _, err := s.Next(read); !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
			t.Error(err)
		}
		if f, err := s.Next(t.Context()); err != nil || f.Sequence != 1 || checks != 2 {
			t.Fatal(f, checks, err)
		}
	})
}
