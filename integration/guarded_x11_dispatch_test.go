//go:build linux && integration

package integration_test

import (
	"context"
	"encoding/json"
	"image"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestGuardedX11DispatchEntryPoints(t *testing.T) {
	s := mustSuite(t)
	if s.mode != displayHeadlessX11 && s.mode != displayNestedX11 {
		t.Skip("requires an isolated X11 desktop")
	}
	bin := integrationCLIBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	display := s.rt.Get("DISPLAY")
	recipient := newX11CaptureFixture(t, ctx, display)
	conn, err := xgb.NewConnDisplayContext(ctx, display)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Abort()
	if err := xproto.ChangeWindowAttributesChecked(conn, xproto.Window(recipient), xproto.CwEventMask,
		[]uint32{xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease}).Check(); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = s.rt.EnvList()
		raw, err := cmd.Output()
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatalf("pf %v: %s", args, exit.Stderr)
		}
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	target, err := s.pf.Windows().WithContext(ctx).Wait(window.Match{ID: &recipient})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := target.WithContext(ctx).Info()
	if err != nil {
		t.Fatal(err)
	}
	if err := target.WithContext(ctx).Activate(); err != nil {
		t.Fatal(err)
	}
	assertClick := func() {
		t.Helper()
		eventCtx, cancelEvents := context.WithTimeout(ctx, 2*time.Second)
		defer cancelEvents()
		stopAbort := context.AfterFunc(eventCtx, conn.Abort)
		defer stopAbort()
		var press, release bool
		for !press || !release {
			event, err := conn.WaitForEvent()
			if err != nil {
				t.Fatal(err)
			}
			switch event := event.(type) {
			case xproto.ButtonPressEvent:
				press = press || uint64(event.Event) == recipient && event.Detail == 1
			case xproto.ButtonReleaseEvent:
				release = release || uint64(event.Event) == recipient && event.Detail == 1
			case nil:
				t.Fatalf("recipient %d observed press=%t release=%t: %v", recipient, press, release, eventCtx.Err())
			}
		}
	}
	var outputs []output.X11Target
	if err := json.Unmarshal(run("output", "targets"), &outputs); err != nil || len(outputs) != 1 {
		t.Fatalf("native output inventory: %v, %v", outputs, err)
	}
	raw := run("output", "targets", outputs[0].Name)
	point := image.Pt(identity.X+identity.W/2, identity.Y+identity.H/2)
	var progress input.XTestDispatchProgress
	if err := json.Unmarshal(run("input", "on-output", "click", "--target", string(raw),
		"--x", strconv.Itoa(point.X), "--y", strconv.Itoa(point.Y)), &progress); err != nil || progress.CompletedTaps != 1 {
		t.Fatalf("guarded output receipt: %+v, %v", progress, err)
	}
	assertClick()
}
