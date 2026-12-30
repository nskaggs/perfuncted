//go:build integration && linux

package integration_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestExpectedKeyboardSwayPeer(t *testing.T) {
	bin := integrationCLIBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	open := func(role string) (*perfuncted.Session, string) {
		t.Helper()
		session, err := perfuncted.Open(perfuncted.WithStartupContext(ctx), perfuncted.WithHeadless(sessionConfig(role)), perfuncted.Require(perfuncted.CapabilityWindows))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		log, err := os.Create(filepath.Join(t.TempDir(), "recipient.log"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = log.Close() })
		_, stop, _ := startWaylandMotionFixture(t, ctx, session.Env(), log)
		t.Cleanup(stop)
		if _, err := session.Windows().WithContext(ctx).Wait(window.Match{AppID: "wev", Active: new(true)}); err != nil {
			t.Fatal(err)
		}
		return session, log.Name()
	}
	first, firstLog := open("keyboard-focus-first")
	second, secondLog := open("keyboard-focus-second")
	run := func(environ []string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = environ
		return cmd.CombinedOutput()
	}
	expected, err := run(first.Env(), "window", "active", "--json")
	if err != nil {
		t.Fatalf("observe focus: %v: %s", err, expected)
	}
	crossed := env.FromEnviron(second.Env()).With("SWAYSOCK", first.SwaySocket()).EnvList()
	for _, command := range []string{"key", "type"} {
		payload := "a"
		if command == "key" {
			payload = "{a}"
		}
		out, err := run(crossed, command, "--expect-active", string(expected), payload)
		if err == nil || !strings.Contains(string(out), "expected active window changed") {
			t.Errorf("crossed %s: %v: %s", command, err, out)
		}
	}
	// A successful same-session command fences recipient processing on the
	// first compositor. Both logs are matched after receiving its key events.
	if out, err := run(first.Env(), "key", "--expect-active", string(expected), "{a}"); err != nil {
		t.Fatalf("matching Sway session: %v: %s", err, out)
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		data, _ := os.ReadFile(firstLog)
		if strings.Contains(string(data), "state: 0 (released)") || strings.Contains(string(data), "state: 0 (Released)") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	firstData, _ := os.ReadFile(firstLog)
	secondData, _ := os.ReadFile(secondLog)
	if strings.Count(string(firstData), "sym: a ") != 2 || strings.Contains(string(secondData), "sym: a ") {
		t.Fatalf("wrong Sway recipient: first %q, second %q", firstData, secondData)
	}
}

func TestExpectedKeyboardX11CoreFocus(t *testing.T) {
	bin := integrationCLIBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	display, stop, err := x11test.StartXvfb()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	runtime := env.FromEnviron(os.Environ()).Without("WAYLAND_DISPLAY", "SWAYSOCK", "XAUTHORITY").With("DISPLAY", display).With("XDG_SESSION_TYPE", "x11")
	first := newX11CaptureFixture(t, ctx, display)
	decoy := newX11CaptureFixture(t, ctx, display)
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	root := xproto.Setup(conn).DefaultScreen(conn).Root
	const mask = xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease
	for _, id := range []uint64{first, decoy} {
		if err := xproto.ChangeWindowAttributesChecked(conn, xproto.Window(id), xproto.CwEventMask, []uint32{mask}).Check(); err != nil {
			t.Fatal(err)
		}
	}
	// A private Xvfb without a window manager makes the stale property and
	// divergent native focus deterministic. XTEST and recipient events remain real.
	for property, ids := range map[string][]uint64{"_NET_ACTIVE_WINDOW": {first}, "_NET_CLIENT_LIST": {first, decoy}} {
		atom, err := xproto.InternAtom(conn, false, uint16(len(property)), property).Reply()
		if err != nil || atom.Atom == 0 {
			t.Fatalf("missing X11 property %s: %v", property, err)
		}
		var data []byte
		for _, id := range ids {
			data = binary.LittleEndian.AppendUint32(data, uint32(id))
		}
		if err := xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, root, atom.Atom, xproto.AtomWindow, 32, uint32(len(ids)), data).Check(); err != nil {
			t.Fatal(err)
		}
	}
	focusWindow := func(id uint64) {
		t.Helper()
		if err := xproto.SetInputFocusChecked(conn, xproto.InputFocusParent, xproto.Window(id), xproto.TimeCurrentTime).Check(); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = runtime.EnvList()
		return cmd.CombinedOutput()
	}
	observe := func() []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, bin, "window", "active", "--json")
		cmd.Env = runtime.EnvList()
		data, err := cmd.Output()
		var info window.Info
		if err != nil || json.Unmarshal(data, &info) != nil || info.ID != first {
			t.Fatalf("observe focus on %d: %v: %s", first, err, data)
		}
		return data
	}
	focusWindow(first)
	expected := observe()
	focusWindow(decoy)
	focus, err := xproto.GetInputFocus(conn).Reply()
	if err != nil || focus.Focus != xproto.Window(decoy) {
		t.Fatalf("fixture failed to establish divergent core focus: %v: %+v", err, focus)
	}
	observe()
	for _, command := range []string{"key", "type"} {
		out, err := run(command, "--expect-active", string(expected), "a")
		if err == nil || !strings.Contains(string(out), "window focus unverified") {
			t.Errorf("divergent X11 %s: %v: %s", command, err, out)
		}
	}
	focusWindow(first)
	if out, err := run("key", "--expect-active", string(expected), "{a}"); err != nil {
		t.Fatalf("restored X11 focus: %v: %s", err, out)
	}
	assertX11KeyboardDelivery(t, conn, first, 1)

	manager, err := window.NewX11Backend(display)
	if err != nil {
		t.Fatal(err)
	}
	keyboard, err := input.NewXTestBackend(display)
	if err != nil {
		_ = manager.Close()
		t.Fatal(err)
	}
	session := perfuncted.NewSessionForTesting(nil, keyboard, manager, nil, nil)
	defer session.Close()
	receiver, err := session.Windows().WithContext(ctx).Find(window.Match{ID: &first, Active: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	controls := session.Input().WithContext(ctx)
	if err := controls.KeyDown("b"); err != nil {
		t.Fatal(err)
	}
	conn.Sync()
	if event, err := conn.PollForEvent(); err != nil {
		t.Fatal(err)
	} else if press, ok := event.(xproto.KeyPressEvent); !ok || press.Event != xproto.Window(first) {
		t.Fatalf("recipient did not observe held b: %T %+v", event, event)
	} else {
		held := press.Detail
		err := receiver.WithContext(ctx).DoActive(perfuncted.Type("ab"))
		var step *perfuncted.StepError
		if !errors.As(err, &step) || step.MayHaveDispatched {
			t.Errorf("expected held-key collision before dispatch: %v", err)
		}
		state, err := xproto.QueryKeymap(conn).Reply()
		if err != nil || state == nil || state.Keys[held/8]&(1<<(held%8)) == 0 {
			t.Fatalf("rejected literal changed the held key: %v", err)
		}
		assertX11KeyboardDelivery(t, conn, first, 0)

		swapX11HeldKeyMapping(t, conn, held, 'c')
		err = receiver.WithContext(ctx).DoActive(perfuncted.Type("ac"))
		if !errors.As(err, &step) || step.MayHaveDispatched {
			t.Errorf("expected remapped held-key collision before dispatch: %v", err)
		}
		state, err = xproto.QueryKeymap(conn).Reply()
		if err != nil || state == nil || state.Keys[held/8]&(1<<(held%8)) == 0 {
			t.Fatalf("rejected literal changed the remapped hold: %v", err)
		}
		assertX11KeyboardDelivery(t, conn, first, 0)
		if err := controls.KeyUp("b"); err != nil {
			t.Fatal(err)
		}
		conn.Sync()
		if event, err := conn.PollForEvent(); err != nil {
			t.Fatal(err)
		} else if release, ok := event.(xproto.KeyReleaseEvent); !ok || release.Event != xproto.Window(first) || release.Detail != held {
			t.Fatalf("recipient did not observe explicit release of b: %T %+v", event, event)
		}
		swapX11HeldKeyMapping(t, conn, held, 'b')
	}
	t.Run("held-letter-becomes-modifier", func(t *testing.T) {
		assertX11LayoutRoleCollision(t, conn, receiver, controls, first, false, "b", 'b', 0xffe1, perfuncted.Type("aA"))
	})
	t.Run("held-modifier-becomes-letter", func(t *testing.T) {
		assertX11LayoutRoleCollision(t, conn, receiver, controls, first, false, "shift", 0xffe1, 'c', perfuncted.Type("ac"))
	})
	t.Run("shortcut-with-held-primary", func(t *testing.T) {
		assertX11LayoutRoleCollision(t, conn, receiver, controls, first, false, "b", 'b', 'b', perfuncted.SendKeys("{ctrl+b}"))
	})
	t.Run("shortcut-with-remapped-held-primary", func(t *testing.T) {
		assertX11LayoutRoleCollision(t, conn, receiver, controls, first, false, "b", 'b', 'c', perfuncted.SendKeys("{ctrl+c}"))
	})
	t.Run("shortcut-with-remapped-held-modifier", func(t *testing.T) {
		assertX11LayoutRoleCollision(t, conn, receiver, controls, first, false, "b", 'b', 0xffe1, perfuncted.SendKeys("{shift+a}"))
	})
	for _, test := range []struct {
		name        string
		replacement xproto.Keysym
		action      perfuncted.Step
	}{
		{"shortcut", 'b', perfuncted.SendKeys("{ctrl+b}")},
		{"shortcut-remapped-primary", 'c', perfuncted.SendKeys("{ctrl+c}")},
		{"shortcut-remapped-modifier", 0xffe1, perfuncted.SendKeys("{shift+a}")},
		{"literal", 'b', perfuncted.Type("ab")},
		{"literal-remapped", 'c', perfuncted.Type("ac")},
	} {
		t.Run("syntax-hold-"+test.name, func(t *testing.T) {
			assertX11LayoutRoleCollision(t, conn, receiver, controls, first, true, "b", 'b', test.replacement, test.action)
		})
	}
}

func swapX11HeldKeyMapping(t *testing.T, conn *xgb.Conn, held xproto.Keycode, replacement xproto.Keysym) {
	t.Helper()
	setup := xproto.Setup(conn)
	count := byte(setup.MaxKeycode - setup.MinKeycode + 1)
	keymap, err := xproto.GetKeyboardMapping(conn, setup.MinKeycode, count).Reply()
	if err != nil || keymap == nil || keymap.KeysymsPerKeycode == 0 {
		t.Fatalf("read initial native keymap: %v", err)
	}
	stride := int(keymap.KeysymsPerKeycode)
	for i := 0; i < len(keymap.Keysyms); i += stride {
		code := setup.MinKeycode + xproto.Keycode(i/stride)
		if keymap.Keysyms[i] != replacement || code == held {
			continue
		}
		offset := int(held-setup.MinKeycode) * stride
		if err := xproto.ChangeKeyboardMappingChecked(conn, 1, code, keymap.KeysymsPerKeycode, keymap.Keysyms[offset:offset+stride]).Check(); err != nil {
			t.Fatalf("move original keysym away from held code: %v", err)
		}
		if err := xproto.ChangeKeyboardMappingChecked(conn, 1, held, keymap.KeysymsPerKeycode, keymap.Keysyms[i:i+stride]).Check(); err != nil {
			t.Fatalf("bind replacement to held code: %v", err)
		}
		return
	}
	t.Fatalf("replacement keysym %#x was not present in the keymap", replacement)
}

func assertX11LayoutRoleCollision(t *testing.T, conn *xgb.Conn, receiver *perfuncted.Window, controls perfuncted.InputBundle, id uint64, holdViaType bool, key string, original, replacement xproto.Keysym, action perfuncted.Step) {
	t.Helper()
	assertX11KeyboardDelivery(t, conn, id, 0)
	hold := controls.KeyDown
	if holdViaType {
		hold = func(key string) error { return controls.SendKeys("{" + key + " down}") }
	}
	if err := hold(key); err != nil {
		t.Fatal(err)
	}
	conn.Sync()
	event, err := conn.PollForEvent()
	press, ok := event.(xproto.KeyPressEvent)
	if err != nil || !ok || press.Event != xproto.Window(id) {
		t.Fatalf("recipient did not observe held %s: %T %+v (%v)", key, event, event, err)
	}
	code := press.Detail
	if replacement != original {
		swapX11HeldKeyMapping(t, conn, code, replacement)
	}
	released := false
	defer func() {
		if !released {
			_ = controls.KeyUp(key)
		}
		if replacement != original {
			swapX11HeldKeyMapping(t, conn, code, original)
		}
	}()

	dispatchErr := receiver.WithContext(t.Context()).DoActive(action)
	var step *perfuncted.StepError
	if !errors.As(dispatchErr, &step) || step.MayHaveDispatched {
		t.Errorf("expected held %s to reject the action before dispatch: %v", key, dispatchErr)
	}
	state, queryErr := xproto.QueryKeymap(conn).Reply()
	if queryErr != nil || state == nil || state.Keys[code/8]&(1<<(code%8)) == 0 {
		t.Errorf("rejected action changed the physical %s hold: %v", key, queryErr)
	}
	t.Run("no-input", func(t *testing.T) {
		assertX11KeyboardDelivery(t, conn, id, 0)
	})
	if err := controls.KeyUp(key); err != nil {
		t.Fatal(err)
	}
	released = true
	conn.Sync()
	event, err = conn.PollForEvent()
	release, ok := event.(xproto.KeyReleaseEvent)
	if err != nil || !ok || release.Event != xproto.Window(id) || release.Detail != code {
		t.Fatalf("recipient did not observe explicit release at original %s keycode %d: %T %+v (%v)", key, code, event, event, err)
	}
}
