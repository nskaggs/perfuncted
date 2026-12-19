//go:build integration && linux

package integration_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xtest"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestExpectedActiveLiteralX11Recipient(t *testing.T) {
	s := mustSuite(t)
	if s.mode != displayHeadlessX11 && s.mode != displayNestedX11 {
		t.Skip("requires an isolated X11 desktop")
	}
	binary := integrationCLIBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	display := s.rt.Get("DISPLAY")
	receiverID := newX11CaptureFixture(t, ctx, display)
	decoyID := newX11CaptureFixture(t, ctx, display)
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, id := range []uint64{receiverID, decoyID} {
		if _, err := s.pf.Windows().WithContext(ctx).Wait(window.Match{ID: &id}); err != nil {
			t.Fatal(err)
		}
		if err := xproto.ChangeWindowAttributesChecked(conn, xproto.Window(id), xproto.CwEventMask, []uint32{
			xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease,
		}).Check(); err != nil {
			t.Fatal(err)
		}
	}
	activate := func(id uint64) error {
		cmd := exec.CommandContext(ctx, binary, "window", "activate", "--id", strconv.FormatUint(id, 10), "--verify")
		cmd.Env = s.rt.EnvList()
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("activate native recipient: %w: %s", err, out)
		}
		return xproto.SetInputFocusChecked(conn, xproto.InputFocusParent, xproto.Window(id), xproto.TimeCurrentTime).Check()
	}
	if err := activate(receiverID); err != nil {
		t.Fatal(err)
	}
	manager, err := window.NewX11Backend(display)
	if err != nil {
		t.Fatal(err)
	}
	keyboard, err := input.NewXTestBackend(display)
	if err != nil {
		_ = manager.Close()
		t.Fatal(err)
	}
	switching := &literalFocusSwitch{Inputter: keyboard, after: func() error { return activate(decoyID) }}
	session := perfuncted.NewSessionForTesting(nil, switching, manager, nil, nil)
	defer session.Close()
	receiver, err := session.Windows().WithContext(ctx).Find(window.Match{ID: &receiverID, Active: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	err = receiver.DoActive(perfuncted.Type("Ab"))
	var step *perfuncted.StepError
	if !errors.Is(err, perfuncted.ErrWindowFocusUnverified) || !errors.As(err, &step) || !step.MayHaveDispatched {
		t.Fatalf("expected a partial dispatch after focus change: %v", err)
	}
	assertX11KeyboardDelivery(t, conn, receiverID, 2)

	if err := activate(receiverID); err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancelInput := context.WithCancel(ctx)
	defer cancelInput()
	switching.after = func() error {
		cancelInput()
		return nil
	}
	err = receiver.WithContext(cancelCtx).DoActive(perfuncted.Type("Ab"))
	if !errors.Is(err, context.Canceled) || !errors.As(err, &step) || !step.MayHaveDispatched {
		t.Fatalf("expected canceled partial dispatch: %v", err)
	}
	assertX11KeyboardDelivery(t, conn, receiverID, 2)

	switching.after = nil
	for _, value := range []string{"A👩", "A－"} {
		err = receiver.DoActive(perfuncted.Type(value))
		if err == nil || !errors.As(err, &step) || step.MayHaveDispatched {
			t.Fatalf("expected whole-literal rejection before dispatch for %q: %v", value, err)
		}
		assertX11KeyboardDelivery(t, conn, receiverID, 0)
	}
}

func assertX11KeyboardDelivery(t *testing.T, conn *xgb.Conn, receiverID uint64, want int) {
	t.Helper()
	conn.Sync()
	var pressed, released int
	for {
		event, err := conn.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		switch event := event.(type) {
		case xproto.KeyPressEvent:
			if uint64(event.Event) != receiverID {
				t.Fatalf("key press reached unexpected window %d", event.Event)
			}
			pressed++
		case xproto.KeyReleaseEvent:
			if uint64(event.Event) != receiverID {
				t.Fatalf("key release reached unexpected window %d", event.Event)
			}
			released++
		case nil:
			if pressed != want || released != want {
				t.Fatalf("want %d paired presses/releases, got %d presses and %d releases", want, pressed, released)
			}
			return
		}
	}
}

func certifyReleaseX11InputCommands(t *testing.T, ctx context.Context, s *suite, binary string, conn *xgb.Conn, win, root xproto.Window) {
	t.Helper()
	if err := xtest.Init(conn); err != nil {
		t.Fatal(err)
	}
	trace := false
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = s.rt.EnvList()
		if trace {
			cmd.Env = append(cmd.Env, "PF_TRACE_ACTIONS=1")
		}
		var diagnostic bytes.Buffer
		cmd.Stderr = &diagnostic
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("pf %v: %v: %s", args, err, diagnostic.String())
		}
		return strings.TrimSpace(string(out))
	}
	mask := uint32(xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease | xproto.EventMaskPointerMotion |
		xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease)
	if err := xproto.ChangeWindowAttributesChecked(conn, win, xproto.CwEventMask, []uint32{mask}).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.SetInputFocusChecked(conn, xproto.InputFocusPointerRoot, win, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}
	setup := xproto.Setup(conn)
	mapping, err := xproto.GetKeyboardMapping(conn, setup.MinKeycode, byte(int(setup.MaxKeycode)-int(setup.MinKeycode)+1)).Reply()
	if err != nil || mapping == nil || mapping.KeysymsPerKeycode == 0 {
		t.Fatalf("native keymap: %v", err)
	}
	var key byte
	for i, sym := range mapping.Keysyms {
		if sym == 0xffc5 {
			key = byte(int(setup.MinKeycode) + i/int(mapping.KeysymsPerKeycode))
			break
		}
	}
	if key == 0 {
		t.Fatal("F8 not mapped")
	}
	// Independent fallback cleanup protects the private display even when the
	// CLI press succeeds but a later assertion or release fails.
	defer func() {
		_ = xtest.FakeInputChecked(conn, xproto.KeyRelease, key, xproto.TimeCurrentTime, root, 0, 0, 0).Check()
		_ = xtest.FakeInputChecked(conn, xproto.ButtonRelease, 1, xproto.TimeCurrentTime, root, 0, 0, 0).Check()
	}()
	for _, pressed := range []bool{true, false} {
		command := "keyup"
		if pressed {
			command = "keydown"
		}
		run("input", command, "f8")
		state, err := xproto.QueryKeymap(conn).Reply()
		if err != nil || state == nil {
			t.Fatalf("native key state: %v", err)
		}
		if got := state.Keys[key/8]&(1<<(key%8)) != 0; got != pressed {
			t.Fatalf("%s did not change native F8 state: %t", command, got)
		}
	}
	for _, pressed := range []bool{true, false} {
		command := "mouseup"
		if pressed {
			command = "mousedown"
		}
		run("input", command, "--button", "1", "--x", "150", "--y", "150")
		state, err := xproto.QueryPointer(conn, root).Reply()
		if err != nil || state == nil {
			t.Fatalf("native button state: %v", err)
		}
		if got := state.Mask&xproto.KeyButMaskButton1 != 0; got != pressed {
			t.Fatalf("%s did not change native button state: %t", command, got)
		}
	}
	drain := func() {
		conn.Sync()
		for {
			ev, err := conn.PollForEvent()
			if err != nil {
				t.Fatal(err)
			}
			if ev == nil {
				return
			}
		}
	}
	type pointerEvents struct {
		motions         int
		motionWhileDown bool
		pressTimes      []xproto.Timestamp
	}
	assertButtons := func(button byte, count int, args ...string) pointerEvents {
		t.Helper()
		drain()
		run(args...)
		conn.Sync()
		var transitions []string
		var events pointerEvents
		pressed := false
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			ev, err := conn.PollForEvent()
			if err != nil {
				t.Fatal(err)
			}
			if ev == nil {
				if len(transitions) >= 2*count {
					break
				}
				time.Sleep(10 * time.Millisecond)
				continue
			}
			switch e := ev.(type) {
			case xproto.ButtonPressEvent:
				transitions = append(transitions, fmt.Sprintf("down:%d", e.Detail))
				events.pressTimes = append(events.pressTimes, e.Time)
				pressed = true
			case xproto.ButtonReleaseEvent:
				transitions = append(transitions, fmt.Sprintf("up:%d", e.Detail))
				pressed = false
			case xproto.MotionNotifyEvent:
				events.motions++
				events.motionWhileDown = events.motionWhileDown || pressed
			}
		}
		want := strings.TrimSpace(strings.Repeat(fmt.Sprintf("down:%d up:%d ", button, button), count))
		if got := strings.Join(transitions, " "); got != want {
			t.Fatalf("native events for %v: %q, want %q", args, got, want)
		}
		return events
	}
	assertButtons(1, 1, "click", "--x", "150", "--y", "150")
	assertButtons(1, 1, "click", "--rect", "140,140,160,160")
	assertButtons(1, 2, "click", "--repeat", "2", "--delay", "20ms", "--x", "150", "--y", "150")
	for _, button := range []byte{1, 2, 3} {
		got := assertButtons(button, 2, "click", "--button", fmt.Sprint(button), "--repeat", "2", "--delay", "50ms")
		if got.motions != 0 {
			t.Fatalf("coordinate-free clicks for button %d generated %d native motion events", button, got.motions)
		}
		if delta := got.pressTimes[1] - got.pressTimes[0]; delta < 45 {
			t.Fatalf("coordinate-free clicks for button %d were only %dms apart", button, delta)
		}
	}
	assertPointer := func(x, y int16) {
		t.Helper()
		state, err := xproto.QueryPointer(conn, root).Reply()
		if err != nil || state == nil || state.RootX != x || state.RootY != y ||
			state.Mask&(xproto.KeyButMaskButton1|xproto.KeyButMaskButton2|xproto.KeyButMaskButton3) != 0 {
			t.Fatalf("native pointer at (%d,%d) released: %+v, %v", x, y, state, err)
		}
	}
	assertPointer(150, 150)
	run("move", "--dx=-15", "--dy=10")
	assertPointer(135, 160)
	run("move", "--dx=-135", "--dy=-160")
	assertPointer(0, 0)
	run("move", "--dx=135", "--dy=160")
	assertPointer(135, 160)
	trace = true
	if got := assertButtons(1, 1, "drag", "--x1", "135", "--y1", "160", "--x2", "140", "--y2", "155"); !got.motionWhileDown {
		t.Fatal("traced X11 default drag didn't move with the primary button held")
	}
	trace = false
	assertPointer(140, 155)
	run("move", "--dx=-5", "--dy=5")
	invalid := exec.CommandContext(ctx, binary, "move", "--dx=32000", "--dy=0", "--verify=false")
	invalid.Env = s.rt.EnvList()
	if out, err := invalid.CombinedOutput(); err == nil {
		t.Fatalf("out-of-root move succeeded: %s", out)
	}
	assertPointer(135, 160)
	middle := assertButtons(2, 1, "drag", "--button", "2", "--x1=135", "--y1=160", "--x2=155", "--y2=155")
	right := assertButtons(3, 1, "drag", "--button", "3", "--x1=155", "--y1=155", "--x2=150", "--y2=150")
	if !middle.motionWhileDown || !right.motionWhileDown {
		t.Fatalf("native drag motion must occur between press and release: middle=%+v right=%+v", middle, right)
	}
	assertPointer(150, 150)
	for _, test := range []struct {
		direction string
		button    byte
	}{{"up", 4}, {"down", 5}, {"left", 6}, {"right", 7}} {
		assertButtons(test.button, 2, "scroll", test.direction, "--clicks", "2")
	}
	assertButtons(1, 1, "click", "--x", "150", "--y", "150", "--sync")
	drain()
	certifyX11HeldButton(t, ctx, s, conn)
	run("key", "{shift+f8}{f8}{f8}")
	certifyX11Chord(t, conn, xproto.Keycode(key))
}

func certifyX11Chord(t *testing.T, conn *xgb.Conn, f8 xproto.Keycode) {
	t.Helper()
	conn.Sync()
	var transitions []string
	var modifier xproto.Keycode
	for {
		event, err := conn.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		switch e := event.(type) {
		case xproto.KeyPressEvent:
			if e.Detail != f8 && modifier == 0 {
				modifier = e.Detail
			}
			transitions = append(transitions, fmt.Sprintf("%d:1:%t", e.Detail, e.State&xproto.KeyButMaskShift != 0))
		case xproto.KeyReleaseEvent:
			transitions = append(transitions, fmt.Sprintf("%d:0:%t", e.Detail, e.State&xproto.KeyButMaskShift != 0))
		case nil:
			want := []string{
				fmt.Sprintf("%d:1:false", modifier), fmt.Sprintf("%d:1:true", f8), fmt.Sprintf("%d:0:true", f8),
				fmt.Sprintf("%d:0:true", modifier), fmt.Sprintf("%d:1:false", f8), fmt.Sprintf("%d:0:false", f8),
				fmt.Sprintf("%d:1:false", f8), fmt.Sprintf("%d:0:false", f8),
			}
			if modifier == 0 || !slices.Equal(transitions, want) {
				t.Fatalf("native chord and repeats: got %v, want %v", transitions, want)
			}
			return
		}
	}
}

func certifyX11HeldButton(t *testing.T, ctx context.Context, s *suite, conn *xgb.Conn) {
	t.Helper()
	pointer, err := input.NewXTestBackend(s.rt.Get("DISPLAY"))
	if err != nil {
		t.Fatal(err)
	}
	defer pointer.Close()
	exerciseHeldPointer(t, ctx, pointer, 150, 150, nil)
	conn.Sync()
	var events []string
	for {
		event, err := conn.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		if event == nil {
			break
		}
		switch e := event.(type) {
		case xproto.ButtonPressEvent:
			events = append(events, fmt.Sprintf("%d:1", e.Detail))
		case xproto.ButtonReleaseEvent:
			events = append(events, fmt.Sprintf("%d:0", e.Detail))
		case xproto.MotionNotifyEvent:
			if e.RootX != 150 || e.RootY != 150 {
				t.Errorf("unexpected native motion to (%d,%d)", e.RootX, e.RootY)
			}
		}
	}
	want := []string{"1:1", "2:1", "2:0", "3:1", "1:0", "1:1", "1:0", "3:0"}
	if !slices.Equal(events, want) {
		t.Errorf("native button transitions %v, want %v", events, want)
	}
}

func exerciseHeldPointer(t *testing.T, ctx context.Context, pointer input.Inputter, x, y int, whileHeld func()) {
	t.Helper()
	if err := pointer.MouseDown(ctx, 1); err != nil {
		t.Fatal(err)
	}
	// Both operations contend with the existing hold under the backend's
	// operation gate. Neither may queue a transition or move the pointer.
	rejected := make(chan error, 2)
	go func() { rejected <- pointer.MouseDown(ctx, 1) }()
	go func() { rejected <- pointer.MouseClick(ctx, x+25, y, 1) }()
	for range 2 {
		if err := <-rejected; !errors.Is(err, input.ErrButtonAlreadyHeld) {
			t.Errorf("overlapping pointer operation: expected already held, got %v", err)
		}
	}
	session := perfuncted.NewSessionForTesting(nil, pointer, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	gestures := session.Input().WithContext(ctx)
	if err := gestures.DoubleClick(x+25, y); !errors.Is(err, input.ErrButtonAlreadyHeld) {
		t.Errorf("double click while held: %v", err)
	}
	if err := gestures.DragAndDrop(x+25, y, x+35, y); !errors.Is(err, input.ErrButtonAlreadyHeld) {
		t.Errorf("drag while held: %v", err)
	}
	if whileHeld != nil {
		whileHeld()
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := pointer.MouseClick(canceled, x+25, y, 3); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled click: %v", err)
	}
	if err := pointer.MouseClick(ctx, x, y, 2); err != nil {
		t.Fatal(err)
	}
	// Overlap two holds, cancel one release, then release out of order.
	// The freed button must be reusable while the other stays protected.
	if err := pointer.MouseDown(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if err := pointer.MouseUp(canceled, 3); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled release: %v", err)
	}
	if err := pointer.MouseUp(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := pointer.MouseClick(ctx, x, y, 1); err != nil {
		t.Fatal(err)
	}
	if err := pointer.MouseClick(ctx, x+25, y, 3); !errors.Is(err, input.ErrButtonAlreadyHeld) {
		t.Errorf("click on remaining hold: %v", err)
	}
	if err := pointer.MouseUp(ctx, 3); err != nil {
		t.Fatal(err)
	}
}
