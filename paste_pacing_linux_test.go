//go:build linux

package perfuncted

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
)

func TestPasteFallbackHonorsEffectiveKeyboardPacing(t *testing.T) {
	if _, err := exec.LookPath("Xvfb"); err != nil {
		t.Skip("requires Xvfb")
	}
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	observer, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	screen := xproto.Setup(observer).DefaultScreen(observer)
	id, err := xproto.NewWindowId(observer)
	if err != nil {
		t.Fatal(err)
	}
	mask := uint32(xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease)
	if err := xproto.CreateWindowChecked(observer, screen.RootDepth, id, screen.Root, 0, 0, 200, 200, 0, xproto.WindowClassInputOutput, screen.RootVisual, xproto.CwEventMask, []uint32{mask}).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.MapWindowChecked(observer, id).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.SetInputFocusChecked(observer, xproto.InputFocusNone, id, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PF_X11_INPUT_DELAY", "100ms")
	backend, err := input.NewXTestBackend(display)
	if err != nil {
		t.Fatal(err)
	}
	core := newSessionForTesting(nil, backend, nil, nil, nil)
	core.config.Timeouts.Medium = 50 * time.Millisecond
	pf := wrapSession(core)
	t.Cleanup(func() { _ = pf.Close() })
	if err := pf.Paste("abc"); err != nil {
		t.Fatalf("paced fallback: %v", err)
	}
	observer.Sync()
	presses, releases := pasteKeyEvents(t, observer)
	if presses != 3 || releases != 3 {
		t.Fatalf("expected 3 complete taps, got %d presses, %d releases", presses, releases)
	}
	checkCanceledPaste := func(session *Session) {
		t.Helper()
		if err := session.Paste("abc"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("explicit shorter timeout: %v", err)
		}
		observer.Sync()
		presses, releases := pasteKeyEvents(t, observer)
		if presses >= 3 || presses != releases {
			t.Fatalf("canceled fallback dispatched %d presses, %d releases", presses, releases)
		}
	}
	// Both explicit timeout policies and parent deadlines remain authoritative.
	checkCanceledPaste(pf.WithTimeout(40 * time.Millisecond))
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	checkCanceledPaste(pf.WithContext(ctx))
}

func pasteKeyEvents(t *testing.T, observer *xgb.Conn) (presses, releases int) {
	t.Helper()
	for {
		ev, err := observer.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		switch ev.(type) {
		case nil:
			return
		case xproto.KeyPressEvent:
			presses++
		case xproto.KeyReleaseEvent:
			releases++
		}
	}
}
