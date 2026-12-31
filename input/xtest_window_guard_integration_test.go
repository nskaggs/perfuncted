//go:build linux && integration

package input

import (
	"context"
	"errors"
	"fmt"
	"image"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/randr"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xtest"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestXTestOutputGuardStaleCRTC(t *testing.T) {
	client, backend, newWindow := guardedX11Fixture(t)
	recipient := newWindow()
	root := backend.root
	if err := randr.Init(client); err != nil {
		t.Fatal(err)
	}
	targets, err := output.ObserveX11Targets(t.Context(), backend.display)
	if err != nil || len(targets) != 1 {
		t.Fatalf("expected one native RandR target: %v, %v", targets, err)
	}
	target := targets[0]
	point := image.Pt(50, 50)
	gesture := X11OutputGesture{Action: "click", Button: 1, Points: []image.Point{point}}
	if progress, err := backend.DispatchOutput(t.Context(), target, gesture); err != nil || progress.CompletedTaps != 1 {
		t.Fatalf("unchanged output click: %+v, %v", progress, err)
	}
	if pressed := observedX11Press(t, client); pressed != recipient {
		t.Fatalf("click reached %d, want %d", pressed, recipient)
	}
	if err := randr.SelectInputChecked(client, root, randr.NotifyMaskCrtcChange).Check(); err != nil {
		t.Fatal(err)
	}
	changeResult := make(chan error, 1)
	var detachedEarly bool
	progress, err := backend.dispatchOutput(t.Context(), target, gesture, func() {
		request := randr.SetCrtcConfig(client, randr.Crtc(target.CRTC), xproto.TimeCurrentTime,
			xproto.Timestamp(target.ConfigTimestamp), 0, 0, 0, randr.RotationRotate0, nil)
		go func() {
			reply, err := request.Reply()
			if err != nil || reply == nil || reply.Status != randr.SetConfigSuccess {
				err = fmt.Errorf("queued native CRTC change: %v, %v", reply, err)
			}
			changeResult <- err
		}()
		select {
		case err := <-changeResult:
			detachedEarly = true
			changeResult <- err
		case <-time.After(20 * time.Millisecond):
		}
	})
	if err != nil || progress.CompletedTaps != 1 {
		t.Fatalf("output click during competing detach: %+v, %v", progress, err)
	}
	select {
	case err := <-changeResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		client.Abort()
		t.Fatal("competing RandR request did not complete after guarded dispatch")
	}
	if detachedEarly {
		t.Error("competing detach completed between output verification and XTEST dispatch")
	}
	if got := observeX11PressBeforeDetach(t, client, target.CRTC); got != recipient {
		t.Fatalf("guarded press before detach reached %d, want %d", got, recipient)
	}
	resources, err := randr.GetScreenResourcesCurrent(client, root).Reply()
	if err != nil {
		t.Fatal(err)
	}
	detached, err := randr.GetOutputInfo(client, randr.Output(target.Output), resources.ConfigTimestamp).Reply()
	if err != nil || detached == nil || detached.Crtc != 0 {
		t.Fatalf("native CRTC was not detached: %v, %v", detached, err)
	}
	if progress, err := backend.DispatchOutput(t.Context(), target, gesture); !errors.Is(err, output.ErrX11TargetChanged) || progress.Moved {
		t.Fatalf("stale output: %+v, %v", progress, err)
	}
	if pressed := observedX11Press(t, client); pressed != 0 {
		t.Fatalf("stale click reached %d", pressed)
	}
}

func observeX11PressBeforeDetach(t *testing.T, client *xgb.Conn, crtc uint32) xproto.Window {
	t.Helper()
	if _, err := xproto.GetInputFocus(client).Reply(); err != nil {
		t.Fatalf("synchronize recipient events: %v", err)
	}
	var pressed xproto.Window
	for {
		event, err := client.PollForEvent()
		if err != nil || event == nil {
			t.Fatalf("missing native CRTC detach event: %v", err)
		}
		switch event := event.(type) {
		case xproto.ButtonPressEvent:
			pressed = event.Event
		case randr.NotifyEvent:
			if event.SubCode == randr.NotifyCrtcChange && uint32(event.U.Cc.Crtc) == crtc && event.U.Cc.Mode == 0 {
				return pressed
			}
		}
	}
}

func TestXTestServerSectionTimeoutReleasesGrab(t *testing.T) {
	client, backend, _ := guardedX11Fixture(t)
	conn, err := backend.openGuardedConnection(t.Context(), func(*x11.XgbConnection) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Abort()
	err = conn.GuardedServerSection(t.Context(), func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("guarded section did not time out: %v", err)
	}
	finished := make(chan error, 1)
	go func() {
		_, replyErr := xproto.GetInputFocus(client).Reply()
		finished <- replyErr
	}()
	select {
	case replyErr := <-finished:
		if replyErr != nil {
			t.Fatal(replyErr)
		}
	case <-time.After(time.Second):
		client.Abort()
		t.Fatal("competing client still blocked after timeout")
	}
}

func TestXTestOutputGuardMotionScrollAndCanceledDrag(t *testing.T) {
	client, backend, newWindow := guardedX11Fixture(t)
	recipient := newWindow()
	targets, err := output.ObserveX11Targets(t.Context(), backend.display)
	if err != nil || len(targets) != 1 {
		t.Fatalf("native RandR targets: %v, %v", targets, err)
	}
	target, start, end := targets[0], image.Pt(50, 50), image.Pt(100, 100)
	if result, err := backend.DispatchOutput(t.Context(), target, X11OutputGesture{
		Action: "move", Points: []image.Point{start},
	}); err != nil || result.ConfirmedMoves != 1 || result.ButtonAttempt {
		t.Fatalf("move: %+v, %v", result, err)
	}
	if result, err := backend.DispatchOutput(t.Context(), target, X11OutputGesture{
		Action: "scroll", Button: 4, Taps: 3, Points: []image.Point{start},
	}); err != nil || result.CompletedTaps != 3 {
		t.Fatalf("scroll: %+v, %v", result, err)
	}
	for range 3 {
		if got := observedX11Press(t, client); got != recipient {
			t.Fatalf("scroll reached %d, want %d", got, recipient)
		}
	}
	if got := observedX11Press(t, client); got != 0 {
		t.Fatalf("extra scroll press to %d", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	pressed := make(chan xproto.Window, 1)
	go func() {
		for ctx.Err() == nil {
			event, err := client.WaitForEvent()
			if err != nil {
				return
			}
			if press, ok := event.(xproto.ButtonPressEvent); ok {
				pressed <- press.Event
				cancel()
				return
			}
		}
	}()
	result, err := backend.DispatchOutput(ctx, target, X11OutputGesture{
		Action: "drag", Button: 1, Interval: time.Second, Points: []image.Point{start, end},
	})
	if !errors.Is(err, context.Canceled) || result.ConfirmedMoves != 1 || !result.ButtonAttempt {
		t.Fatalf("canceled drag: %+v, %v", result, err)
	}
	select {
	case got := <-pressed:
		if got != recipient {
			t.Fatalf("drag press reached %d, want %d", got, recipient)
		}
	case <-time.After(2 * time.Second):
		client.Abort()
		t.Fatal("recipient did not observe the drag press")
	}
	pointer, err := xproto.QueryPointer(client, backend.root).Reply()
	if err != nil || pointer == nil || pointer.Mask&xproto.KeyButMaskButton1 != 0 || int(pointer.RootX) != start.X || int(pointer.RootY) != start.Y {
		t.Fatalf("cancel moved the pointer or left the drag held: %+v, %v", pointer, err)
	}
}

func TestXTestOutputGuardStopsDragAfterNativeDetach(t *testing.T) {
	client, backend, newWindow := guardedX11Fixture(t)
	recipient := newWindow()
	changer := guardedX11TestClient(t, backend.display)
	if err := randr.Init(changer); err != nil {
		t.Fatal(err)
	}
	targets, err := output.ObserveX11Targets(t.Context(), backend.display)
	if err != nil || len(targets) != 1 {
		t.Fatalf("native RandR targets: %v, %v", targets, err)
	}
	target, start, end := targets[0], image.Pt(50, 50), image.Pt(100, 100)
	type observation struct {
		press, release xproto.Window
		err            error
	}
	events := make(chan observation, 1)
	go func() {
		var seen observation
		defer func() { events <- seen }()
		for {
			event, err := client.WaitForEvent()
			if err != nil || event == nil {
				seen.err = fmt.Errorf("read recipient events: %v", err)
				return
			}
			switch event := event.(type) {
			case xproto.ButtonPressEvent:
				seen.press = event.Event
				detached, err := randr.SetCrtcConfig(changer, randr.Crtc(target.CRTC), xproto.TimeCurrentTime,
					xproto.Timestamp(target.ConfigTimestamp), 0, 0, 0, randr.RotationRotate0, nil).Reply()
				if err != nil || detached == nil || detached.Status != randr.SetConfigSuccess {
					seen.err = fmt.Errorf("detach observed CRTC after native press: %v, %v", detached, err)
					return
				}
			case xproto.ButtonReleaseEvent:
				seen.release = event.Event
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	progress, err := backend.DispatchOutput(ctx, target, X11OutputGesture{
		Action: "drag", Button: 1, Interval: 500 * time.Millisecond, Points: []image.Point{start, end},
	})
	if !errors.Is(err, output.ErrX11TargetChanged) || progress.ConfirmedMoves != 1 || !progress.ButtonAttempt {
		t.Fatalf("changed topology during drag: %+v, %v", progress, err)
	}
	select {
	case got := <-events:
		if got.err != nil || got.press != recipient || got.release != recipient {
			t.Fatalf("recipient %d observed %+v", recipient, got)
		}
	case <-ctx.Done():
		t.Fatal("recipient did not observe drag release after the CRTC detached")
	}
	pointer, err := xproto.QueryPointer(client, backend.root).Reply()
	if err != nil || pointer == nil || pointer.Mask&xproto.KeyButMaskButton1 != 0 || int(pointer.RootX) != start.X || int(pointer.RootY) != start.Y {
		t.Fatalf("changed topology moved the pointer or left the drag held: %+v, %v", pointer, err)
	}
}

func TestXTestOutputGuardStopsDragAfterCompetingRelease(t *testing.T) {
	client, backend, newWindow := guardedX11Fixture(t)
	recipient := newWindow()
	if err := xtest.Init(client); err != nil {
		t.Fatal(err)
	}
	targets, err := output.ObserveX11Targets(t.Context(), backend.display)
	if err != nil || len(targets) != 1 {
		t.Fatalf("native RandR targets: %v, %v", targets, err)
	}
	start, end := image.Pt(50, 50), image.Pt(100, 100)
	released := make(chan error, 1)
	go func() {
		for {
			event, err := client.WaitForEvent()
			if err != nil || event == nil {
				released <- fmt.Errorf("observe original drag press: %v", err)
				return
			}
			if press, ok := event.(xproto.ButtonPressEvent); ok && press.Event == recipient {
				released <- xtest.FakeInputChecked(client, xproto.ButtonRelease, 1, xproto.TimeCurrentTime, backend.root, 0, 0, 0).Check()
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	progress, err := backend.DispatchOutput(ctx, targets[0], X11OutputGesture{
		Action: "drag", Button: 1, Interval: 500 * time.Millisecond, Points: []image.Point{start, end},
	})
	if err == nil || !strings.Contains(err.Error(), "no longer held") || progress.ConfirmedMoves != 1 || !progress.ButtonAttempt {
		t.Fatalf("drag after another client released its button: %+v, %v", progress, err)
	}
	select {
	case err := <-released:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("competing X11 client did not release the observed button")
	}
	pointer, err := xproto.QueryPointer(client, backend.root).Reply()
	if err != nil || pointer == nil || int(pointer.RootX) != start.X || int(pointer.RootY) != start.Y {
		t.Fatalf("interrupted drag moved from its first position: %+v, %v", pointer, err)
	}
}

func fixtureX11Focus(t *testing.T, client *xgb.Conn, root, target xproto.Window) window.Info {
	t.Helper()
	atom, err := xproto.InternAtom(client, false, uint16(len("_NET_ACTIVE_WINDOW")), "_NET_ACTIVE_WINDOW").Reply()
	if err != nil {
		t.Fatal(err)
	}
	var data [4]byte
	xgb.Put32(data[:], uint32(target))
	if err := xproto.ChangePropertyChecked(client, xproto.PropModeReplace, root, atom.Atom, xproto.AtomWindow, 32, 1, data[:]).Check(); err != nil {
		t.Fatal(err)
	}
	class := []byte("fixture\x00Fixture\x00")
	if err := xproto.ChangePropertyChecked(client, xproto.PropModeReplace, target, xproto.AtomWmClass, xproto.AtomString, 8, uint32(len(class)), class).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.SetInputFocusChecked(client, xproto.InputFocusPointerRoot, target, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}
	return window.Info{NativeID: fmt.Sprint(target), AppID: "fixture", Class: "Fixture"}
}

func guardedX11Fixture(t *testing.T) (*xgb.Conn, *XTestBackend, func() xproto.Window) {
	t.Helper()
	display, stop, err := x11test.StartXvfb()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	client := guardedX11TestClient(t, display)
	root := xproto.Setup(client).DefaultScreen(client)
	newWindow := func() xproto.Window {
		t.Helper()
		win, err := xproto.NewWindowId(client)
		if err != nil {
			t.Fatal(err)
		}
		if err := xproto.CreateWindowChecked(client, root.RootDepth, win, root.Root, 30, 30, 100, 100, 0,
			xproto.WindowClassInputOutput, root.RootVisual, xproto.CwEventMask,
			[]uint32{xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease}).Check(); err != nil {
			t.Fatal(err)
		}
		if err := xproto.MapWindowChecked(client, win).Check(); err != nil {
			t.Fatal(err)
		}
		return win
	}
	backend, err := NewXTestBackend(display)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	return client, backend, newWindow
}

func guardedX11TestClient(t *testing.T, display string) *xgb.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	client, err := xgb.NewConnDisplayContext(ctx, display)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Abort)
	return client
}

func observedX11Press(t *testing.T, client *xgb.Conn) xproto.Window {
	t.Helper()
	if _, err := xproto.GetInputFocus(client).Reply(); err != nil {
		t.Fatalf("synchronize recipient events: %v", err)
	}
	for {
		event, err := client.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		if pressed, ok := event.(xproto.ButtonPressEvent); ok {
			return pressed.Event
		}
		if event == nil {
			return 0
		}
	}
}

type abortAfterXTestKeyPress struct {
	x11.Connection
	pressed []byte
	cancel  context.CancelFunc
	abort   func()
}

func (c *abortAfterXTestKeyPress) FakeInputChecked(event, detail byte, timestamp uint32, root xproto.Window, x, y int16, device byte) x11.XTestFakeInputCookie {
	cookie := c.Connection.FakeInputChecked(event, detail, timestamp, root, x, y, device)
	if event != xproto.KeyPress {
		return cookie
	}
	return xTestAfterCheck{XTestFakeInputCookie: cookie, after: func() {
		c.pressed = append(c.pressed, detail)
		c.cancel()
		c.abort()
	}}
}

type xTestAfterCheck struct {
	x11.XTestFakeInputCookie
	after func()
}

func (c xTestAfterCheck) Check() error {
	err := c.XTestFakeInputCookie.Check()
	if err == nil {
		c.after()
	}
	return err
}

func TestXTestExpectedKeyboardCleansModifiersAfterConnectionAbort(t *testing.T) {
	for _, tc := range []struct {
		name, text, modifier string
		dispatch             func(*XTestBackend, context.Context, string) error
	}{
		{"shortcut", "{ctrl+s}", "ctrl", (*XTestBackend).typeContext},
		{"literal", "A", "shift", (*XTestBackend).typeText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, backend, newWindow := guardedX11Fixture(t)
			target := newWindow()
			expected := fixtureX11Focus(t, client, backend.root, target)
			const events = xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease
			if err := xproto.ChangeWindowAttributesChecked(client, target, xproto.CwEventMask, []uint32{events}).Check(); err != nil {
				t.Fatal(err)
			}
			if err := backend.KeyDown(t.Context(), "alt"); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = backend.KeyUp(t.Context(), "alt") }()
			alt, err := backend.keycodeFor("alt")
			if err != nil {
				t.Fatal(err)
			}
			mod, err := backend.keycodeFor(tc.modifier)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = contextutil.WithKeyboardRecipient(ctx, contextutil.KeyboardRecipient{
				Backend: "x11", NativeID: expected.NativeID, AppID: expected.AppID, Class: expected.Class,
			})
			ctx = contextutil.WithKeyboardDispatchGuard(ctx, func(context.Context) error { return nil })
			var interrupted *abortAfterXTestKeyPress
			err = backend.withExpectedKeyboardRecipient(ctx, tc.text, func(wire *XTestBackend, ctx context.Context, text string) error {
				conn := wire.conn.(*x11.XgbConnection)
				interrupted = &abortAfterXTestKeyPress{Connection: conn, cancel: cancel, abort: conn.Abort}
				wire.conn = interrupted
				return tc.dispatch(wire, ctx, text)
			})
			if !errors.Is(err, context.Canceled) || interrupted == nil || len(interrupted.pressed) != 1 || interrupted.pressed[0] != byte(mod) {
				t.Fatalf("expected cancellation after only the temporary modifier was confirmed: wire=%+v err=%v", interrupted, err)
			}
			state, err := xproto.QueryKeymap(client).Reply()
			if err != nil || state == nil {
				t.Fatalf("query modifier state: %v", err)
			}
			if state.Keys[alt/8]&(1<<(alt%8)) == 0 || state.Keys[mod/8]&(1<<(mod%8)) != 0 {
				t.Fatalf("caller-held Alt must survive and temporary %s must be released: %x", tc.modifier, state.Keys)
			}
			var presses, releases int
			for event, err := client.PollForEvent(); event != nil || err != nil; event, err = client.PollForEvent() {
				if err != nil {
					t.Fatal(err)
				}
				switch observed := event.(type) {
				case xproto.KeyPressEvent:
					if observed.Detail != alt {
						if observed.Event != target || observed.Detail != mod {
							t.Fatalf("unexpected key press: %+v", observed)
						}
						presses++
					}
				case xproto.KeyReleaseEvent:
					if observed.Event != target || observed.Detail != mod {
						t.Fatalf("unexpected key release: %+v", observed)
					}
					releases++
				}
			}
			if presses != 1 || releases != 1 {
				t.Fatalf("target saw modifier presses=%d releases=%d", presses, releases)
			}
		})
	}
}

func TestXTestOutputGuardRemappedDragDoesNotStrandButton(t *testing.T) {
	client, backend, newWindow := guardedX11Fixture(t)
	recipient := newWindow()
	mapping, err := xproto.GetPointerMapping(client).Reply()
	if err != nil || mapping == nil || mapping.MapLen < 3 {
		t.Fatalf("pointer mapping unavailable: %+v, %v", mapping, err)
	}
	mapping.Map[0], mapping.Map[2] = mapping.Map[2], mapping.Map[0]
	status, err := xproto.SetPointerMapping(client, mapping.MapLen, mapping.Map[:mapping.MapLen]).Reply()
	if err != nil || status == nil || status.Status != xproto.MappingStatusSuccess {
		t.Fatalf("swap native buttons 1 and 3: %+v, %v", status, err)
	}
	targets, err := output.ObserveX11Targets(t.Context(), backend.display)
	if err != nil || len(targets) != 1 {
		t.Fatalf("native RandR targets: %v, %v", targets, err)
	}

	progress, dispatchErr := backend.DispatchOutput(t.Context(), targets[0], X11OutputGesture{
		Action: "drag", Button: 1, Points: []image.Point{image.Pt(50, 50), image.Pt(90, 90)},
	})
	state, err := xproto.QueryPointer(client, backend.root).Reply()
	if err != nil || state == nil || state.Mask&xproto.KeyButMaskButton3 != 0 {
		t.Fatalf("guarded drag left remapped button down: %+v %v, dispatch %+v %v", state, err, progress, dispatchErr)
	}
	if _, err := xproto.GetInputFocus(client).Reply(); err != nil {
		t.Fatalf("synchronize recipient events: %v", err)
	}
	var pressed, released int
	for {
		event, err := client.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		if event == nil {
			break
		}
		switch event := event.(type) {
		case xproto.ButtonPressEvent:
			if event.Event != recipient || event.Detail != 3 {
				t.Fatalf("unexpected button event: %+v", event)
			}
			pressed++
		case xproto.ButtonReleaseEvent:
			if event.Event != recipient || event.Detail != 3 {
				t.Fatalf("unexpected button event: %+v", event)
			}
			released++
		}
	}
	if dispatchErr != nil || pressed != 1 || released != 1 {
		t.Fatalf("remapped drag: %+v %v, recipient observed %d presses and %d releases", progress, dispatchErr, pressed, released)
	}
}

func TestXTestNamedKeysAcrossLayoutChanges(t *testing.T) {
	if _, err := exec.LookPath("setxkbmap"); err != nil {
		t.Skip("setxkbmap unavailable")
	}
	client, backend, newWindow := guardedX11Fixture(t)
	recipient := newWindow()
	mask := uint32(xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease)
	if err := xproto.ChangeWindowAttributesChecked(client, recipient, xproto.CwEventMask, []uint32{mask}).Check(); err != nil {
		t.Fatal(err)
	}
	fixtureX11Focus(t, client, backend.root, recipient)

	setLayout := func(layout string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "setxkbmap", "-display", backend.display, "-layout", layout)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("setxkbmap %s: %v: %s", layout, err, out)
		}
	}
	type keyEvent struct {
		code  xproto.Keycode
		state uint16
	}
	receive := func(want keyEvent, release bool) {
		t.Helper()
		// A reply fences delivery on this connection without a timing sleep.
		if _, err := xproto.GetInputFocus(client).Reply(); err != nil {
			t.Fatal(err)
		}
		for {
			event, err := client.PollForEvent()
			if err != nil || event == nil {
				t.Fatalf("missing key event %+v, release=%v: %v", want, release, err)
			}
			var got keyEvent
			switch event := event.(type) {
			case xproto.KeyPressEvent:
				if release {
					continue
				}
				got = keyEvent{event.Detail, event.State}
			case xproto.KeyReleaseEvent:
				if !release {
					continue
				}
				got = keyEvent{event.Detail, event.State}
			default:
				continue
			}
			if got == want {
				return
			}
		}
	}

	setLayout("us")
	if err := backend.KeyDown(t.Context(), "y"); err != nil {
		t.Fatal(err)
	}
	receive(keyEvent{29, 0}, false)
	setLayout("de")
	for _, op := range []struct {
		run  func() error
		want string
	}{
		{func() error { return backend.KeyUp(t.Context(), "z") }, "not held"},
		{func() error { return backend.KeyDown(t.Context(), "y") }, "already held"},
		{func() error { return backend.Type(t.Context(), "{y up}{z up}") }, "not held"},
		{func() error { return backend.Type(t.Context(), "{y down}") }, "already held"},
		{func() error { return backend.Type(t.Context(), "z") }, "already held"},
	} {
		if err := op.run(); err == nil || !strings.Contains(err.Error(), op.want) {
			t.Fatalf("invalid hold transition: got %v, want %q", err, op.want)
		}
	}
	noEvents := func() {
		t.Helper()
		if _, err := xproto.GetInputFocus(client).Reply(); err != nil {
			t.Fatal(err)
		}
		for {
			event, err := client.PollForEvent()
			if err != nil {
				t.Fatal(err)
			}
			if event == nil {
				break
			}
			switch event.(type) {
			case xproto.KeyPressEvent, xproto.KeyReleaseEvent:
				t.Fatalf("rejected operation emitted %v", event)
			}
		}
	}
	noEvents()
	if err := backend.KeyUp(t.Context(), "y"); err != nil {
		t.Fatal(err)
	}
	receive(keyEvent{29, 0}, true)
	if err := backend.Type(t.Context(), "{y}{@}{<}"); err != nil {
		t.Fatal(err)
	}
	receive(keyEvent{52, 0}, false)               // German Y at the US Z position.
	receive(keyEvent{24, xproto.ModMask5}, false) // AltGr+Q.
	receive(keyEvent{94, 0}, false)               // ISO extra key.
	lockXTestFixture(t, client, 0, xproto.ModMaskLock)
	if err := backend.Type(t.Context(), "yY@<"); err != nil {
		t.Fatal(err)
	}
	receive(keyEvent{52, xproto.ModMaskLock | xproto.ModMaskShift}, false)
	receive(keyEvent{52, xproto.ModMaskLock}, false)
	receive(keyEvent{24, xproto.ModMaskLock | xproto.ModMask5}, false)
	receive(keyEvent{94, xproto.ModMaskLock}, false)
	lockXTestFixture(t, client, 0, 0)
	setLayout("fr")
	if err := backend.Type(t.Context(), "{a}{1}{+}"); err != nil {
		t.Fatal(err)
	}
	receive(keyEvent{24, 0}, false)                   // AZERTY A at the US Q position.
	receive(keyEvent{10, xproto.ModMaskShift}, false) // Shift required for the digit.
	receive(keyEvent{21, xproto.ModMaskShift}, false) // Shift required for plus.

	// On French AZERTY, Lock inverts A but does not invert the digit row.
	// A lowercase é shares its key with 2 and cannot be obtained with Shift.
	const lock = xproto.ModMaskLock
	lockXTestFixture(t, client, 0, lock)
	if err := backend.TypeLiteral(t.Context(), "aA1"); err != nil {
		t.Fatal(err)
	}
	receive(keyEvent{24, lock | xproto.ModMaskShift}, false)
	receive(keyEvent{24, lock}, false)
	receive(keyEvent{10, lock | xproto.ModMaskShift}, false)
	if err := backend.Type(t.Context(), "{ctrl+v}"); err != nil {
		t.Fatal(err)
	}
	receive(keyEvent{55, lock | xproto.ModMaskControl}, false)
	receive(keyEvent{37, lock | xproto.ModMaskControl}, true)
	if err := backend.Type(t.Context(), "{ctrl down}v{ctrl up}a"); err != nil {
		t.Fatal(err)
	}
	receive(keyEvent{55, lock | xproto.ModMaskControl}, false)
	receive(keyEvent{24, lock | xproto.ModMaskShift}, false)
	receive(keyEvent{50, lock | xproto.ModMaskShift}, true)
	for _, mod := range []struct {
		name string
		mask uint16
	}{{"ctrl", xproto.ModMaskControl}, {"alt", xproto.ModMask1}, {"super", xproto.ModMask4}} {
		if err := backend.KeyDown(t.Context(), mod.name); err != nil {
			t.Fatal(err)
		}
		if err := backend.TypeLiteral(t.Context(), "v"); err != nil {
			t.Fatal(err)
		}
		receive(keyEvent{55, lock | mod.mask}, false)
		if err := backend.Type(t.Context(), "{"+mod.name+" up}a"); err != nil {
			t.Fatal(err)
		}
		receive(keyEvent{24, lock | xproto.ModMaskShift}, false)
		receive(keyEvent{50, lock | xproto.ModMaskShift}, true)
	}
	for _, send := range []func(context.Context, string) error{backend.PreflightLiteral, backend.TypeLiteral, backend.Type} {
		if err := send(t.Context(), "aé"); !errors.Is(err, ErrNotSupported) {
			t.Fatalf("unreachable locked literal: %v", err)
		}
		noEvents()
	}
	lockXTestFixture(t, client, 0, 0)
	if err := backend.TypeLiteral(t.Context(), "aé"); err != nil {
		t.Fatal(err)
	}
	receive(keyEvent{24, 0}, false)
	receive(keyEvent{11, 0}, false)

	// Change the effective XKB group without replacing the map. The first
	// two symbols of group zero must not be used for the active German group.
	setLayout("us,de")
	lockXTestFixture(t, client, 1, 0)
	if err := backend.Type(t.Context(), "{y}{z}"); err != nil {
		t.Fatal(err)
	}
	const secondGroup = 1 << 13
	receive(keyEvent{52, secondGroup}, false)
	receive(keyEvent{29, secondGroup}, false)
}

func lockXTestFixture(t *testing.T, client *xgb.Conn, group, mods byte) {
	t.Helper()
	ext, err := xproto.QueryExtension(client, 9, "XKEYBOARD").Reply()
	if err != nil || ext == nil || !ext.Present {
		t.Fatalf("query XKEYBOARD: %v, %v", ext, err)
	}
	use := []byte{ext.MajorOpcode, 0, 2, 0, 1, 0, 0, 0}
	cookie := client.NewCookie(true, true)
	client.NewRequest(use, cookie)
	reply, err := cookie.Reply()
	if err != nil || len(reply) < 32 || reply[1] == 0 {
		t.Fatalf("enable XKEYBOARD: %v", err)
	}
	const xkbCoreKeyboard = 0x0100
	lock := []byte{ext.MajorOpcode, 5, 4, 0, 0, 0, xproto.ModMaskLock, mods, 1, group, 0, 0, 0, 0, 0, 0}
	xgb.Put16(lock[4:], xkbCoreKeyboard)
	cookie = client.NewCookie(true, false)
	client.NewRequest(lock, cookie)
	if err := cookie.Check(); err != nil {
		t.Fatalf("lock XKB group %d: %v", group, err)
	}
}
