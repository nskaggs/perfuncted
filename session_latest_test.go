package perfuncted_test

import (
	"context"
	"errors"
	"image"
	"testing"
	"testing/synctest"
	"time"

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
