//go:build integration && linux

package input

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xtest"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
)

func TestXTestDetachedKeyOwnership(t *testing.T) {
	ctx, cancelTest := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancelTest()
	pf := os.Getenv("PF_BINARY")
	if pf == "" {
		pf = filepath.Join(t.TempDir(), "pf")
		build := exec.CommandContext(ctx, "go", "build", "-o", pf, "./cmd/pf")
		build.Dir = ".."
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build pf: %v: %s", err, out)
		}
	}
	display, stop, err := x11test.StartXvfbNoReset()
	if os.Getenv("PF_X11_OWNERSHIP_XEPHYR") == "1" {
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		display, stop, err = x11test.StartXephyr(display)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	t.Setenv("DISPLAY", display)
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("SWAYSOCK", "")
	t.Setenv("XDG_SESSION_TYPE", "x11")

	connect := func() *xgb.Conn {
		conn, err := xgb.NewConnDisplay(display)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		if err := xtest.Init(conn); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	observer := connect()
	var wantShiftOn xproto.Keycode
	root := xproto.Setup(observer).DefaultScreen(observer).Root
	window, err := xproto.NewWindowId(observer)
	if err != nil {
		t.Fatal(err)
	}
	mask := uint32(xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease)
	if err := xproto.CreateWindowChecked(observer, 0, window, root, 10, 10, 100, 100, 0, xproto.WindowClassInputOutput, 0, xproto.CwEventMask, []uint32{mask}).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.MapWindowChecked(observer, window).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.SetInputFocusChecked(observer, xproto.InputFocusPointerRoot, window, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}
	events := func(label string, want ...string) {
		observer.Sync()
		var got []string
		for {
			event, err := observer.PollForEvent()
			if err != nil {
				t.Fatal(err)
			}
			if event == nil {
				break
			}
			switch event := event.(type) {
			case xproto.KeyPressEvent:
				if event.Detail == wantShiftOn && event.State&xproto.KeyButMaskShift == 0 {
					t.Fatalf("%s: native keypress lacked Shift, state=%#x", label, event.State)
				}
				got = append(got, fmt.Sprintf("down:%d", event.Detail))
			case xproto.KeyReleaseEvent:
				got = append(got, fmt.Sprintf("up:%d", event.Detail))
			}
		}
		t.Logf("%s: native events %v", label, got)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: expected %v", label, want)
		}
	}
	b, c := connect(), connect()
	a, err := NewXTestBackend(display)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	xi, err := xproto.QueryExtension(observer, 15, "XInputExtension").Reply()
	if err != nil || !xi.Present {
		t.Fatalf("XI: %v %v", xi, err)
	}
	request := func(op, arg byte) []byte {
		req := []byte{xi.MajorOpcode, op, 2, 0, arg, 0, 0, 0}
		cookie := observer.NewCookie(true, true)
		observer.NewRequest(req, cookie)
		reply, err := cookie.Reply()
		if err != nil || len(reply) < 32 {
			t.Fatalf("XI opcode %d: %v", op, err)
		}
		return reply
	}
	if _, err := xproto.QueryPointer(observer, xproto.Setup(observer).DefaultScreen(observer).Root).Reply(); err != nil {
		t.Fatal(err)
	}
	pointer := request(45, 0)
	if pointer[8] == 0 {
		t.Fatal("could not resolve client pointer")
	}
	masterPointer := binary.LittleEndian.Uint16(pointer[10:])
	reply := request(48, 0)
	type device struct {
		id, kind, attachment uint16
		name                 string
	}
	var devices []device
	at := 32
	for i := uint16(0); i < binary.LittleEndian.Uint16(reply[8:]); i++ {
		data := reply[at:]
		n := int(binary.LittleEndian.Uint16(data[8:]))
		dev := device{
			id: binary.LittleEndian.Uint16(data), kind: binary.LittleEndian.Uint16(data[2:]),
			attachment: binary.LittleEndian.Uint16(data[4:]), name: string(data[12 : 12+n]),
		}
		devices = append(devices, dev)
		at += 12 + (n+3)&^3
		for j := uint16(0); j < binary.LittleEndian.Uint16(data[6:]); j++ {
			at += 4 * int(binary.LittleEndian.Uint16(reply[at+2:]))
		}
	}
	var master, synthetic, virtual uint16
	for _, d := range devices {
		if d.kind == 2 && d.attachment == masterPointer {
			master = d.id
		}
	}
	for _, d := range devices {
		if d.kind == 4 && d.attachment == master {
			switch d.name {
			case "Virtual core XTEST keyboard":
				synthetic = d.id
			case "Xvfb keyboard", "Xephyr virtual keyboard":
				virtual = d.id
			}
		}
	}
	if master == 0 || synthetic == 0 || virtual == 0 {
		t.Fatalf("unresolved devices: %+v", devices)
	}
	t.Logf("master pointer=%d keyboard=%d, XTEST=%d, separate virtual keyboard=%d", masterPointer, master, synthetic, virtual)

	readDevice := func(device uint16, key byte) bool {
		reply := request(30, byte(device))
		at := 32
		for i := 0; i < int(reply[8]); i++ {
			state := reply[at:]
			if state[0] == 0 {
				return state[4+key/8]&(1<<(key%8)) != 0
			}
			at += int(state[1])
		}
		t.Fatalf("device %d had no key bitmap", device)
		return false
	}
	check := func(label string, key byte, want [3]bool) {
		reply, err := xproto.QueryKeymap(observer).Reply()
		if err != nil {
			t.Fatal(err)
		}
		got := [3]bool{reply.Keys[key/8]&(1<<(key%8)) != 0, readDevice(synthetic, key), readDevice(virtual, key)}
		t.Logf("%s: core/XTEST/other-slave=%v", label, got)
		if got != want {
			t.Fatalf("%s: expected %v", label, want)
		}
	}
	fake := func(conn *xgb.Conn, event byte, key byte, device byte) {
		if err := xtest.FakeInputChecked(conn, event, key, 0, 0, 0, 0, device).Check(); err != nil {
			t.Fatalf("event %d device %d: %v", event, device, err)
		}
	}
	run := func(action, key string, success bool) {
		cmd := exec.CommandContext(ctx, pf, "input", action, key)
		output, err := cmd.CombinedOutput()
		t.Logf("separate pf %s %s: %q, %v", action, key, strings.TrimSpace(string(output)), err)
		if (err == nil) != success {
			t.Fatalf("unexpected process result: %v", err)
		}
		if !success {
			want := "not held"
			if action == "keydown" {
				want = "hold already exists"
			}
			if !strings.Contains(string(output), want) {
				t.Fatalf("expected ownership rejection %q: %s", want, output)
			}
		}
	}
	shift, err := a.keycodeFor("shift")
	if err != nil {
		t.Fatal(err)
	}
	f8, err := a.keycodeFor("f8")
	if err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.KeyDown(cancelled, "shift"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled down: %v", err)
	}
	events("cancelled down")
	check("cancelled down", byte(shift), [3]bool{})
	for _, brokenReceipt := range []bool{false, true} {
		name := "abandon-after-press"
		if brokenReceipt {
			name = "broken-receipt-pipe"
		}
		t.Run(name, func(t *testing.T) {
			certifyAbandonedXTestHold(t, ctx, pf, display, shift, brokenReceipt)
		})
		check(name, byte(shift), [3]bool{})
		events(name, fmt.Sprintf("down:%d", shift), fmt.Sprintf("up:%d", shift))
	}

	run("keydown", "shift", true)
	check("exited producer", byte(shift), [3]bool{true, true, false})
	events("independent Shift press", fmt.Sprintf("down:%d", shift))
	run("keydown", "shift", false)
	check("independent duplicate down preserves owner", byte(shift), [3]bool{true, true, false})
	events("independent duplicate down is silent")
	wantShiftOn = f8
	fake(b, xproto.KeyPress, byte(f8), 0)
	fake(b, xproto.KeyRelease, byte(f8), 0)
	events("Shift composes with a normal-master key", fmt.Sprintf("down:%d", f8), fmt.Sprintf("up:%d", f8))
	wantShiftOn = 0
	addUnrelatedXIMaster(t, b, xi.MajorOpcode)
	run("keyup", "shift", true)
	check("detached Shift release after unrelated device arrival", byte(shift), [3]bool{})
	events("detached Shift release", fmt.Sprintf("up:%d", shift))
	run("keydown", "f8", true)
	check("ordinary exited producer", byte(f8), [3]bool{true, true, false})
	run("keyup", "f8", true)
	check("ordinary separate release", byte(f8), [3]bool{})
	events("independent F8 pair", fmt.Sprintf("down:%d", f8), fmt.Sprintf("up:%d", f8))
	for _, expr := range []string{"no_such_key_abcdef", "ctrl+no_such_key_abcdef"} {
		out, err := exec.CommandContext(ctx, pf, "key", "prefix{"+expr+"}{enter}").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "no_such_key_abcdef") {
			t.Fatalf("unknown key %s: %v %s", expr, err, out)
		}
		events("invalid key after literal prefix")
	}

	run("keydown", "shift", true)
	releases := make(chan error, 2)
	for range 2 {
		go func() {
			releases <- exec.CommandContext(ctx, pf, "input", "keyup", "shift").Run()
		}()
	}
	first, second := <-releases, <-releases
	if (first == nil) == (second == nil) {
		t.Fatalf("expected one release receipt, got %v and %v", first, second)
	}
	check("concurrent release", byte(shift), [3]bool{})
	events("concurrent callers release exactly once", fmt.Sprintf("down:%d", shift), fmt.Sprintf("up:%d", shift))

	pressOther := xi.FirstEvent + 1
	releaseOther := xi.FirstEvent + 2
	fake(b, pressOther, byte(shift), byte(virtual))
	check("other slave only", byte(shift), [3]bool{true, false, true})
	run("keyup", "shift", false)
	check("physical-source stand-in remains held", byte(shift), [3]bool{true, false, true})
	fake(c, xproto.KeyPress, byte(shift), 0)
	check("overlapping sources", byte(shift), [3]bool{true, true, true})
	run("keyup", "shift", false)
	check("overlapping sources remain held", byte(shift), [3]bool{true, true, true})
	fake(c, xproto.KeyRelease, byte(shift), 0)
	check("XTEST release while other slave remains pressed", byte(shift), [3]bool{false, false, true})
	fake(b, releaseOther, byte(shift), byte(virtual))
	check("other slave released", byte(shift), [3]bool{})
	events("source overlap trace", fmt.Sprintf("down:%d", shift), fmt.Sprintf("up:%d", shift))

	run("keydown", "shift", true)
	fake(b, pressOther, byte(shift), byte(virtual))
	run("keyup", "shift", false)
	check("owned hold refuses release after a second slave presses", byte(shift), [3]bool{true, true, true})
	fake(b, releaseOther, byte(shift), byte(virtual))
	run("keyup", "shift", false)
	check("owned hold invalidation persists after overlap ends", byte(shift), [3]bool{false, true, false})
	fake(c, xproto.KeyRelease, byte(shift), 0)
	events("owned overlap emitted only the fixture's native transitions", fmt.Sprintf("down:%d", shift), fmt.Sprintf("up:%d", shift))

	readBitmaps := func() [3][]byte {
		core, err := xproto.QueryKeymap(observer).Reply()
		if err != nil {
			t.Fatal(err)
		}
		return [3][]byte{core.Keys[:], request(30, byte(synthetic))[32:], request(30, byte(virtual))[32:]}
	}
	run("keydown", "ctrl", true)
	ctrl, err := a.keycodeFor("ctrl")
	if err != nil {
		t.Fatal(err)
	}
	events("unrelated Control press", fmt.Sprintf("down:%d", ctrl))
	// A separate CLI owns Control. Lock compensation must not add Shift
	// to its chord, even though this backend has no local hold.
	lockXTestFixture(t, observer, 0, xproto.ModMaskLock)
	if err := a.TypeLiteral(ctx, "v"); err != nil {
		t.Fatal(err)
	}
	events("locked Ctrl+V", "down:55", "up:55")
	lockXTestFixture(t, observer, 0, 0)
	run("keydown", "shift", true)
	check("A held", byte(shift), [3]bool{true, true, false})
	ownedByA := readBitmaps()
	fake(b, xproto.KeyRelease, byte(shift), 0)
	check("B released", byte(shift), [3]bool{})
	fake(c, xproto.KeyPress, byte(shift), 0)
	check("C held; same queried bits as A held", byte(shift), [3]bool{true, true, false})
	for i, differentOwner := range readBitmaps() {
		if !bytes.Equal(differentOwner, ownedByA[i]) {
			t.Fatalf("bitmap %d exposed an ownership difference", i)
		}
	}
	run("keyup", "shift", false)
	check("detached release preserves C's replacement hold", byte(shift), [3]bool{true, true, false})
	fake(c, xproto.KeyRelease, byte(shift), 0)
	events("A-B-C-A transitions", fmt.Sprintf("down:%d", shift), fmt.Sprintf("up:%d", shift), fmt.Sprintf("down:%d", shift), fmt.Sprintf("up:%d", shift))
	check("unrelated Control survives Shift ABA", byte(ctrl), [3]bool{true, true, false})
	run("keyup", "ctrl", true)
	events("unrelated Control released by a fresh command", fmt.Sprintf("up:%d", ctrl))

	t.Run("layout changes across CLI processes", func(t *testing.T) {
		if _, err := exec.LookPath("setxkbmap"); err != nil {
			t.Skip("setxkbmap is unavailable")
		}
		cmd := exec.CommandContext(ctx, "setxkbmap", "-display", display, "-layout", "us,de")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("set XKB layouts: %v: %s", err, out)
		}
		if err := xproto.ChangeKeyboardControlChecked(observer, xproto.KbAutoRepeatMode,
			[]uint32{xproto.AutoRepeatModeOff}).Check(); err != nil {
			t.Fatal(err)
		}
		lockXTestFixture(t, observer, 0, 0)
		run("keydown", "y", true)
		check("US Y held by exited producer", 29, [3]bool{true, true, false})
		events("US Y press", "down:29")
		lockXTestFixture(t, observer, 1, 0)
		run("keyup", "z", false)
		run("keydown", "y", false)
		check("German Z and duplicate Y preserve US hold", 29, [3]bool{true, true, false})
		check("German Y did not press", 52, [3]bool{})
		events("denied commands are silent")
		run("keyup", "y", true)
		check("fresh command releases original US code", 29, [3]bool{})
		events("fresh German group Y up", "up:29")
		run("keydown", "y", true)
		run("keyup", "y", true)
		events("new hold uses German Y", "down:52", "up:52")
	})
}

func certifyAbandonedXTestHold(t *testing.T, ctx context.Context, pf, display string, shift xproto.Keycode, brokenReceipt bool) {
	t.Helper()
	abandoned := exec.CommandContext(ctx, pf, XTestHoldCommand, display,
		strconv.FormatUint(uint64(xTestNamedKeysym("shift")), 10), strconv.Itoa(int(shift)))
	gate, err := abandoned.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	status, err := abandoned.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := abandoned.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = gate.Close()
		_ = abandoned.Process.Kill()
		_ = abandoned.Wait()
	}()
	reader := bufio.NewReader(status)
	if err := readXTestHoldStatus(reader, "ready"); err != nil {
		t.Fatal(err)
	}
	if brokenReceipt {
		if err := status.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := gate.Write([]byte("p")); err != nil {
		t.Fatal(err)
	}
	if !brokenReceipt {
		if err := readXTestHoldStatus(reader, "pressed"); err != nil {
			t.Fatal(err)
		}
	}
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}
	if err := abandoned.Wait(); err == nil {
		t.Fatal("abandoned hold reported success")
	}
}

func addUnrelatedXIMaster(t *testing.T, conn *xgb.Conn, opcode byte) {
	t.Helper()
	const name = "PF integration secondary master"
	const changeHierarchy = 43
	const addMaster = 1
	req := make([]byte, 16+xgb.Pad(len(name)))
	req[0], req[1], req[4] = opcode, changeHierarchy, 1
	xgb.Put16(req[2:], uint16(len(req)/4))
	xgb.Put16(req[8:], addMaster)
	xgb.Put16(req[10:], uint16((len(req)-8)/4))
	xgb.Put16(req[12:], uint16(len(name)))
	req[15] = 1 // Enable the new devices, with send_core disabled.
	copy(req[16:], name)
	cookie := conn.NewCookie(true, false)
	conn.NewRequest(req, cookie)
	if err := cookie.Check(); err != nil {
		t.Fatalf("add unrelated XI master: %v", err)
	}
}
