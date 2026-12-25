package perfuncted

import (
	"context"
	"errors"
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
	info.SwayToplevel = ""
	manager.setWindows(false, info)
	if _, err := session.Screen().LatestWindow(target); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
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
