//go:build integration && linux

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/screen"
)

func certifyReleaseCaptureClickX11(t *testing.T, ctx context.Context, s *suite, binary string, conn *xgb.Conn, root *xproto.ScreenInfo) {
	t.Helper()
	win, err := xproto.NewWindowId(conn)
	if err != nil {
		t.Fatal(err)
	}
	if err := xproto.CreateWindowChecked(conn, root.RootDepth, win, root.Root, 100, 100, 160, 100, 0,
		xproto.WindowClassInputOutput, root.RootVisual, xproto.CwBackPixel|xproto.CwEventMask,
		[]uint32{0x0000ff, xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease}).Check(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = xproto.DestroyWindowChecked(conn, win).Check() }()
	class := []byte("pf-capture-click\x00PerfunctedFixture\x00")
	if err := xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, win, xproto.AtomWmClass, xproto.AtomString, 8, uint32(len(class)), class).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.MapWindowChecked(conn, win).Check(); err != nil {
		t.Fatal(err)
	}

	output := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = s.rt.EnvList()
		return cmd.CombinedOutput()
	}
	run := func(args ...string) []byte {
		t.Helper()
		out, err := output(args...)
		if err != nil {
			t.Fatalf("pf %v: %v: %s", args, err, out)
		}
		return out
	}
	id := strconv.FormatUint(uint64(win), 10)
	run("window", "wait-for", "id="+id, "--timeout", "5s")
	run("window", "activate", "--window-id", id)
	dir := t.TempDir()
	metadata := filepath.Join(dir, "window.json")
	capture := func() screen.WindowCapture {
		t.Helper()
		run("screen", "grab", "--window-id", id, "--out", filepath.Join(dir, "window.png"), "--metadata", metadata)
		payload, err := os.ReadFile(metadata)
		if err != nil {
			t.Fatal(err)
		}
		var result screen.WindowCapture
		if err := json.Unmarshal(payload, &result); err != nil {
			t.Fatal(err)
		}
		if result.WindowID != id || result.InputMapping == nil || result.InputMapping.Space != "x11-root-pixels" {
			t.Fatalf("unsupported or incorrect native capture: %+v", result)
		}
		return result
	}
	before := capture()
	clientOrigin := func() *xproto.TranslateCoordinatesReply {
		t.Helper()
		origin, err := xproto.TranslateCoordinates(conn, win, root.Root, 0, 0).Reply()
		if err != nil || origin == nil || !origin.SameScreen {
			t.Fatalf("native client origin: %+v %v", origin, err)
		}
		return origin
	}
	origin := clientOrigin()
	run("window", "move", "--id", id, "--x", strconv.Itoa(before.ScreenRect.Min.X+220), "--y", "keep")
	for deadline := time.Now().Add(3 * time.Second); clientOrigin().DstX == origin.DstX; {
		if time.Now().After(deadline) {
			t.Fatal("native window did not move")
		}
		time.Sleep(10 * time.Millisecond)
	}
	args := []string{"input", "click-window", "--capture", metadata, "--x", "20", "--y", "50"}
	pointerBefore, err := xproto.QueryPointer(conn, root.Root).Reply()
	if err != nil {
		t.Fatal(err)
	}
	if out, err := output(args...); err == nil || !strings.Contains(string(out), "moved or resized since capture") {
		t.Fatalf("stale capture: %v: %s", err, out)
	}
	pointerAfter, err := xproto.QueryPointer(conn, root.Root).Reply()
	if err != nil || pointerAfter.RootX != pointerBefore.RootX || pointerAfter.RootY != pointerBefore.RootY || pointerAfter.Mask != pointerBefore.Mask {
		t.Fatalf("stale click changed pointer: before=%+v after=%+v err=%v", pointerBefore, pointerAfter, err)
	}
	next := capture()
	origin = clientOrigin()
	const x, y = 30, 40
	// Derive the pixel from the independent X client geometry, not pf's
	// coordinate conversion. The oracle below observes native button events.
	click := []string{"input", "click-window", "--capture", metadata,
		"--x", strconv.Itoa(int(origin.DstX) + x - next.ScreenRect.Min.X),
		"--y", strconv.Itoa(int(origin.DstY) + y - next.ScreenRect.Min.Y)}
	run(click...)
	conn.Sync()
	var events []string
	for {
		ev, err := conn.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		if ev == nil {
			break
		}
		switch e := ev.(type) {
		case xproto.ButtonPressEvent:
			if e.Event == win {
				events = append(events, fmt.Sprintf("down:%d:%d:%d", e.Detail, e.EventX, e.EventY))
			}
		case xproto.ButtonReleaseEvent:
			if e.Event == win {
				events = append(events, fmt.Sprintf("up:%d:%d:%d", e.Detail, e.EventX, e.EventY))
			}
		}
	}
	if got := strings.Join(events, " "); got != "down:1:30:40 up:1:30:40" {
		t.Fatalf("native events: %q", got)
	}
}
