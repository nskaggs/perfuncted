package perfuncted

import (
	"context"
	"errors"
	"image"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

type rejectingStreamBackend struct {
	syntheticMalformedScreenshotter
	capture.StreamOpener[screen.Capture]
}

func TestLatestWindowRequiresStableTarget(t *testing.T) {
	info := window.Info{ID: 5, NativeID: "5", Title: "scene", Backend: "sway", SessionID: "session", SwayToplevel: "original"}
	manager := newHandleWindowManager(info)
	backend := &rejectingStreamBackend{StreamOpener: func(context.Context, capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
		t.Fatal("opened unverified source")
		return nil, nil
	}}
	session := wrapSession(newSessionForTesting(backend, nil, manager, nil, nil))
	defer session.Close()
	other := wrapSession(newSessionForTesting(backend, nil, newHandleWindowManager(info), nil, nil))
	defer other.Close()
	target, err := session.Windows().Find(window.Title("scene"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Screen().LatestWindow(nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := other.Screen().LatestWindow(target); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
	info.SwayToplevel = "replacement"
	manager.setWindows(false, info)
	if _, err := session.Screen().LatestWindow(target); !errors.Is(err, ErrWindowIdentityChanged) {
		t.Fatal(err)
	}
	if _, err := session.Screen().CaptureWindowBackground(target); !errors.Is(err, ErrWindowIdentityChanged) {
		t.Fatal(err)
	}
	info.SwayToplevel = ""
	manager.setWindows(false, info)
	if _, err := session.Screen().LatestWindow(target); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if _, err := session.Screen().CaptureWindowBackground(target); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
}

type stillSource struct {
	checked, closed bool
	closeErr        error
}

func (*stillSource) Capture(context.Context) (screen.Capture, error) {
	return screen.Capture{Image: image.NewRGBA(image.Rect(0, 0, 12, 8))}, nil
}

func (s *stillSource) Check(context.Context) error {
	s.checked = true
	return nil
}

func (s *stillSource) Close() error {
	s.closed = true
	return s.closeErr
}

func TestCaptureWindowBackgroundSway(t *testing.T) {
	cleanup := errors.New("source cleanup failed")
	for _, want := range []error{nil, ErrWindowIdentityChanged, cleanup} {
		info := window.Info{NativeID: "5", Title: "scene", Backend: "sway", SessionID: "session", SwayToplevel: "original"}
		manager := newHandleWindowManager(info)
		source := &stillSource{}
		backend := &rejectingStreamBackend{StreamOpener: func(_ context.Context, target capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
			if target != (capture.StreamTarget{SessionID: "session", Toplevel: "original"}) {
				t.Fatal("wrong source", target)
			}
			if errors.Is(want, ErrWindowIdentityChanged) {
				info.SwayToplevel = "replacement"
				manager.setWindows(false, info)
			} else {
				source.closeErr = want
			}
			return source, nil
		}}
		session := wrapSession(newSessionForTesting(backend, nil, manager, nil, nil))
		target, err := session.Windows().Find(window.Title("scene"))
		if err != nil {
			t.Fatal(err)
		}
		frame, err := session.Screen().CaptureWindowBackground(target)
		session.Close()
		if !errors.Is(err, want) || !source.checked || !source.closed || (frame.Image == nil) != (want != nil) {
			t.Fatalf("want %v, got %v, image %t, source %+v", want, err, frame.Image != nil, source)
		}
		if want == nil && (frame.Mode != screen.WindowCaptureSwayToplevel || frame.PixelScaleX != 0 || frame.PixelScaleY != 0) {
			t.Fatal("unexpected mapping", frame.Mode, frame.PixelScaleX, frame.PixelScaleY)
		}
	}
}

func TestLatestPortalRequiresExplicitScope(t *testing.T) {
	s := wrapSession(newSessionForTesting(nil, nil, nil, nil, nil))
	defer s.Close()
	for _, kind := range []string{"", "desktop", "monitor,window", "5"} {
		if _, err := s.Screen().LatestPortal(kind); !errors.Is(err, ErrInvalidArgument) {
			t.Fatal(kind, err)
		}
	}
	if _, err := s.Screen().LatestPortal("monitor"); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}
