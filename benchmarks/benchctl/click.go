package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

func samplePointerButton(ctx context.Context, f fixture, workload, tool, bin string) error {
	conn, root, err := native(ctx, f)
	if err != nil {
		return failure("setup", err)
	}
	defer conn.Close()
	target := xproto.Window(f.Window)
	point, err := xproto.TranslateCoordinates(conn, target, root, 80, 80).Reply()
	if err != nil || point == nil || !point.SameScreen {
		return failure("setup", fmt.Errorf("cannot translate the fixture target: %w", err))
	}
	if err = xproto.ChangeWindowAttributesChecked(conn, target, xproto.CwEventMask,
		[]uint32{xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease}).Check(); err != nil {
		return failure("setup", err)
	}
	x, y := strconv.Itoa(int(point.DstX)), strconv.Itoa(int(point.DstY))
	button := xproto.Button(1)
	count := 1
	if workload == "pointer-scroll" || workload == "pointer-scroll-batch" {
		button = 4
		if workload == "pointer-scroll-batch" {
			count = 32
		}
		if _, moveErr := run(ctx, toolPath("xdotool"), "mousemove", "--sync", x, y); moveErr != nil {
			return failure("setup", moveErr)
		}
		if verifyErr := verifyPointer(conn, root, int(point.DstX), int(point.DstY)); verifyErr != nil {
			return failure("setup", verifyErr)
		}
	}
	args := pointerButtonArgs(tool, button, count, x, y)
	if args == nil {
		return failure("setup", fmt.Errorf("unknown pointer tool %q", tool))
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	started := time.Now()
	err = cmd.Run()
	command := float64(time.Since(started)) / float64(time.Millisecond)
	if err != nil {
		return failure("verification", fmt.Errorf("pointer command failed: %w: %s", err, stderr.String()))
	}
	if err := verifyPointerButton(conn, root, target, point, button, count); err != nil {
		return failure("verification", err)
	}
	verified := float64(time.Since(started)) / float64(time.Millisecond)
	cpu := float64(cmd.ProcessState.UserTime()+cmd.ProcessState.SystemTime()) / float64(time.Millisecond)
	return emit(receipt{OK: true, Value: &command, Diagnostics: map[string]float64{
		"command_cpu_ms": cpu, "verified_ms": verified,
	}})
}

func pointerButtonArgs(tool string, button xproto.Button, count int, x, y string) []string {
	switch tool {
	case "pf":
		if button == 4 {
			return []string{"scroll", "up", "--clicks", strconv.Itoa(count)}
		}
		return []string{"click", "--x", x, "--y", y}
	case "xdotool":
		if button == 4 {
			return []string{"click", "--delay", "0", "--repeat", strconv.Itoa(count), "4"}
		}
		return []string{"mousemove", x, y, "click", "--delay", "0", "1"}
	default:
		return nil
	}
}

func verifyPointerButton(conn *xgb.Conn, root, target xproto.Window, point *xproto.TranslateCoordinatesReply, button xproto.Button, count int) error {
	// The pointer reply both checks the final state and drains the observer's
	// events after the timed command has finished sending its requests.
	if err := verifyPointer(conn, root, int(point.DstX), int(point.DstY)); err != nil {
		return err
	}
	position := [2]int16{point.DstX, point.DstY}
	for range count {
		if err := verifyButtonPair(conn, target, position, button); err != nil {
			return err
		}
	}
	if event, err := conn.PollForEvent(); event != nil || err != nil {
		return fmt.Errorf("unexpected additional click event: %v %w", event, err)
	}
	return nil
}

func verifyButtonPair(conn *xgb.Conn, target xproto.Window, position [2]int16, button xproto.Button) error {
	event, err := conn.PollForEvent()
	press, ok := event.(xproto.ButtonPressEvent)
	if err != nil || !ok || press.Event != target || press.Detail != button || ([2]int16{press.RootX, press.RootY}) != position {
		return fmt.Errorf("invalid press: %v %w", event, err)
	}
	event, err = conn.PollForEvent()
	release, ok := event.(xproto.ButtonReleaseEvent)
	if err != nil || !ok || release.Event != target || release.Detail != button || ([2]int16{release.RootX, release.RootY}) != position {
		return fmt.Errorf("invalid release: %v %w", event, err)
	}
	return nil
}
