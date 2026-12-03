package screen_test

import (
	"context"
	"errors"
	"image"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/screen"
)

func TestObserveChangesRejectsInvalidCaptureGeometry(t *testing.T) {
	frame := screen.Capture{
		Image:      image.NewRGBA(image.Rect(0, 0, 4, 4)),
		ScreenRect: image.Rect(8, 12, 12, 14),
	}
	err := screen.ObserveChanges(t.Context(), time.Millisecond, false,
		func(context.Context) (screen.Capture, error) { return frame, nil },
		func(screen.ChangeFrame) error {
			t.Fatal("published a frame with inconsistent desktop geometry")
			return nil
		})
	if err == nil {
		t.Fatal("expected an invalid capture geometry error")
	}
}

func TestObserveChangesBoundsPixelExportsWithoutRejectingMetadata(t *testing.T) {
	bounds := image.Rect(0, 0, 16385, 1)
	frame := screen.Capture{Image: image.NewRGBA(bounds), ScreenRect: bounds}
	sample := func(context.Context) (screen.Capture, error) { return frame, nil }
	stop := errors.New("metadata received")
	err := screen.ObserveChanges(t.Context(), time.Millisecond, false, sample, func(got screen.ChangeFrame) error {
		if got.ImageBounds != bounds || !got.FullFrame || len(got.Pixels) != 0 {
			t.Fatalf("invalid metadata frame: %+v", got)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("metadata watch returned %v, want %v", err, stop)
	}

	err = screen.ObserveChanges(t.Context(), time.Millisecond, true, sample, func(screen.ChangeFrame) error {
		t.Fatal("published a pixel frame over the export dimension limit")
		return nil
	})
	if err == nil {
		t.Fatal("expected a pixel export error")
	}
}
