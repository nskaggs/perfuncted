package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

func samplePointerClick(ctx context.Context, f fixture, tool, bin string) error {
	conn, root, err := native(ctx, f)
	if err != nil {
		return failure("setup", err)
	}
	defer conn.Close()
	target := xproto.Window(f.Window)
	point, err := xproto.TranslateCoordinates(conn, target, root, 80, 80).Reply()
	if err != nil || point == nil || !point.SameScreen {
		return failure("setup", fmt.Errorf("cannot translate the fixture target: %v", err))
	}
	if err = xproto.ChangeWindowAttributesChecked(conn, target, xproto.CwEventMask,
		[]uint32{xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease}).Check(); err != nil {
		return failure("setup", err)
	}
	x, y := strconv.Itoa(int(point.DstX)), strconv.Itoa(int(point.DstY))
	var args []string
	switch tool {
	case "pf":
		args = []string{"click", "--x", x, "--y", y}
	case "xdotool":
		args = []string{"mousemove", x, y, "click", "--delay", "0", "1"}
	default:
		return failure("setup", fmt.Errorf("unknown click tool %q", tool))
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	started := time.Now()
	err = cmd.Run()
	command := float64(time.Since(started)) / float64(time.Millisecond)
	if err != nil {
		return failure("verification", fmt.Errorf("click failed: %w: %s", err, stderr.String()))
	}
	// The pointer reply both checks the final state and drains the observer's
	// events after the timed command has finished sending its requests.
	if err = verifyPointer(conn, root, int(point.DstX), int(point.DstY)); err != nil {
		return failure("verification", err)
	}
	event, err := conn.PollForEvent()
	press, ok := event.(xproto.ButtonPressEvent)
	if err != nil || !ok || press.Event != target || press.Detail != 1 || press.RootX != point.DstX || press.RootY != point.DstY {
		return failure("verification", fmt.Errorf("invalid press: %v %v", event, err))
	}
	event, err = conn.PollForEvent()
	release, ok := event.(xproto.ButtonReleaseEvent)
	if err != nil || !ok || release.Event != target || release.Detail != 1 || release.RootX != point.DstX || release.RootY != point.DstY {
		return failure("verification", fmt.Errorf("invalid release: %v %v", event, err))
	}
	if event, err = conn.PollForEvent(); event != nil || err != nil {
		return failure("verification", fmt.Errorf("unexpected additional click event: %v %v", event, err))
	}
	verified := float64(time.Since(started)) / float64(time.Millisecond)
	cpu := float64(cmd.ProcessState.UserTime()+cmd.ProcessState.SystemTime()) / float64(time.Millisecond)
	return emit(receipt{OK: true, Value: &command, Diagnostics: map[string]float64{
		"command_cpu_ms": cpu, "verified_ms": verified,
	}})
}
