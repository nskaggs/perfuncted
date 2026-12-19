//go:build linux && integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestPersistentInputSessionRecipient(t *testing.T) {
	s := mustSuite(t)
	bin := integrationCLIBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	send, receive, finish := startPersistentInputCLI(t, ctx, bin, s.rt.EnvList())
	if s.mode == displayHeadlessX11 || s.mode == displayNestedX11 {
		testPersistentInputX11(t, ctx, s, send, receive)
	} else {
		testPersistentInputWayland(t, ctx, s, send, receive)
	}
	finish()
}

func BenchmarkPersistentInputSession(b *testing.B) {
	if currentSuite == nil || currentSuite.mode != displayHeadlessX11 {
		b.Skip("requires private headless X11")
	}
	bin, env := integrationCLIBinary(b), currentSuite.rt.EnvList()
	b.Run("one-shot", func(b *testing.B) {
		for b.Loop() {
			cmd := exec.CommandContext(b.Context(), bin, "type", "pf")
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				b.Fatalf("one-shot type: %v: %s", err, out)
			}
		}
	})
	b.Run("persistent", func(b *testing.B) {
		send, receive, finish := startPersistentInputCLI(b, b.Context(), bin, env)
		id := 0
		for b.Loop() {
			id++
			send(fmt.Sprintf(`{"id":%d,"op":"type","text":"pf"}`, id))
			receive(id, "completed")
		}
		send(fmt.Sprintf(`{"id":%d,"op":"shutdown"}`, id+1))
		receive(id+1, "completed")
		finish()
	})
}

func startPersistentInputCLI(t testing.TB, ctx context.Context, bin string, env []string) (func(string), func(int, string), func()) {
	t.Helper()
	cmd := exec.CommandContext(ctx, bin, "input", "session")
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wait := syncWaitCLI(t, cmd)
	decoder := json.NewDecoder(out)
	send := func(frame string) {
		t.Helper()
		if _, err := fmt.Fprintln(in, frame); err != nil {
			t.Fatal(err)
		}
	}
	receive := func(id int, state string) {
		t.Helper()
		var reply struct {
			ID                         int
			State, Error, CleanupError string
		}
		if err := decoder.Decode(&reply); err != nil {
			_ = wait()
			t.Fatalf("read receipt %d: %v: %s", id, err, &stderr)
		}
		if reply.ID != id || reply.State != state || reply.CleanupError != "" {
			t.Fatalf("receipt %d: %+v, want %s", id, reply, state)
		}
	}
	finish := func() {
		t.Helper()
		_ = in.Close()
		if err := wait(); err != nil {
			t.Fatalf("input session exit: %v: %s", err, &stderr)
		}
	}
	return send, receive, finish
}

func syncWaitCLI(t testing.TB, cmd *exec.Cmd) func() error {
	t.Helper()
	wait := sync.OnceValue(cmd.Wait)
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = wait() })
	return wait
}

func testPersistentInputX11(t *testing.T, ctx context.Context, s *suite, send func(string), receive func(int, string)) {
	t.Helper()
	display := s.rt.Get("DISPLAY")
	id := newX11CaptureFixture(t, ctx, display)
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const mask = xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease | xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease
	if err := xproto.ChangeWindowAttributesChecked(conn, xproto.Window(id), xproto.CwEventMask, []uint32{mask}).Check(); err != nil {
		t.Fatal(err)
	}
	target, err := s.pf.Windows().WithContext(ctx).Wait(window.Match{ID: &id})
	if err != nil {
		t.Fatal(err)
	}
	if err := target.WithContext(ctx).Activate(); err != nil {
		t.Fatal(err)
	}
	bounds, err := target.WithContext(ctx).Info()
	if err != nil {
		t.Fatal(err)
	}
	x, y := bounds.X+bounds.W/2, bounds.Y+bounds.H/2
	send(`{"id":1,"op":"type","text":"pf"}`)
	receive(1, "completed")
	assertX11KeyboardDelivery(t, conn, id, 2)
	send(fmt.Sprintf(`{"id":2,"op":"drag","x":%d,"y":%d,"toX":%d,"toY":%d,"button":1,"durationMs":9000}`, x, y, x+20, y+20))
	if err := observePersistentX11Button(t, conn, id, true); err != nil {
		receive(2, "completed")
		t.Fatal(err)
	}
	send(`{"id":3,"op":"cancel","target":2}`)
	receive(2, "uncertain")
	receive(3, "completed")
	assertPersistentX11Button(t, conn, id, false, "drag cancel")
	send(`{"id":4,"op":"mousedown","button":1}`)
	receive(4, "completed")
	assertPersistentX11Button(t, conn, id, true, "explicit hold")
	send(fmt.Sprintf(`{"id":5,"op":"drag","x":%d,"y":%d,"toX":%d,"toY":%d,"button":1}`, x+10, y+10, x+20, y+20))
	receive(5, "not_dispatched")
	state, err := xproto.QueryPointer(conn, xproto.Setup(conn).DefaultScreen(conn).Root).Reply()
	if err != nil || state == nil || int(state.RootX) != x || int(state.RootY) != y || state.Mask&xproto.KeyButMaskButton1 == 0 {
		t.Fatalf("rejected drag moved the pointer or released the existing hold: %+v %v", state, err)
	}
	send(fmt.Sprintf(`{"id":6,"op":"drag","x":%d,"y":%d,"toX":32768,"toY":%d,"button":1}`, x, y, y))
	receive(6, "not_dispatched")
	state, err = xproto.QueryPointer(conn, xproto.Setup(conn).DefaultScreen(conn).Root).Reply()
	if err != nil || state == nil || state.Mask&xproto.KeyButMaskButton1 == 0 {
		t.Fatalf("invalid drag released the existing hold: %+v %v", state, err)
	}
	send(`{"id":7,"op":"keydown","key":"p"}`)
	receive(7, "completed")
	send(`{"id":8,"op":"type","text":"p"}`)
	receive(8, "not_dispatched")
	for i, operation := range []string{
		`"op":"keyup","key":"not-a-real-key"`,
		`"op":"type","text":"🧪"`,
		`"op":"move","x":32768,"y":0`,
	} {
		id := 9 + i
		send(fmt.Sprintf(`{"id":%d,%s}`, id, operation))
		receive(id, "not_dispatched")
	}
	send(`{"id":12,"op":"keyup","key":"p"}`)
	receive(12, "completed")
	state, err = xproto.QueryPointer(conn, xproto.Setup(conn).DefaultScreen(conn).Root).Reply()
	if err != nil || state == nil || state.Mask&xproto.KeyButMaskButton1 == 0 {
		t.Fatalf("rejected commands released the recorded button hold: %+v %v", state, err)
	}
	send(`{"id":13,"op":"shutdown"}`)
	receive(13, "completed")
	assertPersistentX11Button(t, conn, id, false, "shutdown")
}

func assertPersistentX11Button(t *testing.T, conn *xgb.Conn, id uint64, down bool, operation string) {
	t.Helper()
	if err := observePersistentX11Button(t, conn, id, down); err != nil {
		t.Fatalf("%s: %v", operation, err)
	}
}

func observePersistentX11Button(t *testing.T, conn *xgb.Conn, id uint64, down bool) error {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		event, err := conn.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		switch ev := event.(type) {
		case xproto.ButtonPressEvent:
			if !down || ev.Detail != 1 || uint64(ev.Event) != id {
				t.Fatalf("unexpected native press: %+v", ev)
			}
			return nil
		case xproto.ButtonReleaseEvent:
			if down || ev.Detail != 1 || uint64(ev.Event) != id {
				t.Fatalf("unexpected native release: %+v", ev)
			}
			return nil
		case nil:
			time.Sleep(5 * time.Millisecond)
		}
	}
	root := xproto.Setup(conn).DefaultScreen(conn).Root
	state, err := xproto.QueryPointer(conn, root).Reply()
	return fmt.Errorf("no native button event (down=%v) at window %d, root pointer %+v, %v", down, id, state, err)
}

func testPersistentInputWayland(t *testing.T, ctx context.Context, s *suite, send func(string), receive func(int, string)) {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "recipient.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	fixtureCtx, stop, _ := startWaylandMotionFixture(t, ctx, s.rt.EnvList(), file)
	defer stop()
	target, err := s.pf.Windows().WithContext(fixtureCtx).Wait(window.Match{AppID: "wev", Active: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	info, err := target.WithContext(fixtureCtx).Info()
	if err != nil {
		t.Fatal(err)
	}
	point := image.Pt(info.X+info.W/2, info.Y+info.H/2)
	waitReleasePointerFocus(t, fixtureCtx, s, file.Name(), point)
	offset := releaseLogSize(t, file.Name())
	send(`{"id":1,"op":"type","text":"pf"}`)
	receive(1, "completed")
	send(`{"id":2,"op":"mousedown","button":1}`)
	receive(2, "completed")
	send(`{"id":3,"op":"mousedown","button":1}`)
	receive(3, "not_dispatched")
	send(`{"id":4,"op":"keydown","key":"a"}`)
	receive(4, "completed")
	send(`{"id":5,"op":"type","text":"a"}`)
	receive(5, "not_dispatched")
	send(`{"id":6,"op":"keydown","key":"not-a-real-key"}`)
	receive(6, "not_dispatched")
	send(`{"id":7,"op":"move","x":-999999,"y":-999999}`)
	receive(7, "not_dispatched")
	send(`{"id":8,"op":"click","x":-999999,"y":-999999,"button":2}`)
	receive(8, "not_dispatched")
	send(`{"id":9,"op":"keyup","key":"a"}`)
	receive(9, "completed")
	send(`{"id":10,"op":"mouseup","button":1}`)
	receive(10, "completed")
	send(`{"id":11,"op":"shutdown"}`)
	receive(11, "completed")
	waitReleaseLog(t, file.Name(), func(log string) bool {
		trace := log[offset:]
		return strings.Count(trace, "wl_keyboard] key:") == 6 &&
			slices.Equal(waylandButtonTransitions(trace), []string{"272:1", "272:0"})
	})
}
