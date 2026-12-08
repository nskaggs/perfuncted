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

//nolint:gocyclo // Each gesture has a distinct setup and independently verified delivery.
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
	start := [2]int16{point.DstX, point.DstY}
	finish := start
	events := uint32(xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease)
	if workload == "pointer-drag" {
		finish = [2]int16{point.DstX + 60, point.DstY + 30}
		events |= xproto.EventMaskButton1Motion
	}
	if err = xproto.ChangeWindowAttributesChecked(conn, target, xproto.CwEventMask, []uint32{events}).Check(); err != nil {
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
	args := pointerButtonArgs(tool, button, count, start, finish)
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
	if err := verifyPointerButton(conn, root, target, start, finish, button, count); err != nil {
		return failure("verification", err)
	}
	verified := float64(time.Since(started)) / float64(time.Millisecond)
	cpu := float64(cmd.ProcessState.UserTime()+cmd.ProcessState.SystemTime()) / float64(time.Millisecond)
	return emit(receipt{OK: true, Value: &command, Diagnostics: map[string]float64{
		"command_cpu_ms": cpu, "verified_ms": verified,
	}})
}

func pointerButtonArgs(tool string, button xproto.Button, count int, start, finish [2]int16) []string {
	x, y := strconv.Itoa(int(start[0])), strconv.Itoa(int(start[1]))
	x2, y2 := strconv.Itoa(int(finish[0])), strconv.Itoa(int(finish[1]))
	switch tool {
	case "pf":
		if button == 4 {
			return []string{"scroll", "up", "--clicks", strconv.Itoa(count)}
		}
		if start != finish {
			return []string{"drag", "--x1", x, "--y1", y, "--x2", x2, "--y2", y2}
		}
		return []string{"click", "--x", x, "--y", y}
	case "xdotool":
		if button == 4 {
			return []string{"click", "--delay", "0", "--repeat", strconv.Itoa(count), "4"}
		}
		if start != finish {
			return []string{"mousemove", x, y, "mousedown", "1", "mousemove", x2, y2, "mouseup", "1"}
		}
		return []string{"mousemove", x, y, "click", "--delay", "0", "1"}
	default:
		return nil
	}
}

func verifyPointerButton(conn *xgb.Conn, root, target xproto.Window, start, finish [2]int16, button xproto.Button, count int) error {
	// The pointer reply both checks the final state and drains the observer's
	// events after the timed command has finished sending its requests.
	if err := verifyPointer(conn, root, int(finish[0]), int(finish[1])); err != nil {
		return err
	}
	for range count {
		if err := verifyButtonPair(conn, target, start, finish, button); err != nil {
			return err
		}
	}
	if event, err := conn.PollForEvent(); event != nil || err != nil {
		return fmt.Errorf("unexpected additional click event: %v %w", event, err)
	}
	return nil
}

func verifyButtonPair(conn *xgb.Conn, target xproto.Window, start, finish [2]int16, button xproto.Button) error {
	event, err := conn.PollForEvent()
	press, ok := event.(xproto.ButtonPressEvent)
	if err != nil || !ok || press.Event != target || press.Detail != button || ([2]int16{press.RootX, press.RootY}) != start {
		return fmt.Errorf("invalid press: %v %w", event, err)
	}
	if start != finish {
		if motionErr := verifyDragMotion(conn, target, finish); motionErr != nil {
			return motionErr
		}
	}
	event, err = conn.PollForEvent()
	release, ok := event.(xproto.ButtonReleaseEvent)
	if err != nil || !ok || release.Event != target || release.Detail != button || ([2]int16{release.RootX, release.RootY}) != finish {
		return fmt.Errorf("invalid release: %v %w", event, err)
	}
	return nil
}

func verifyDragMotion(conn *xgb.Conn, target xproto.Window, finish [2]int16) error {
	event, err := conn.PollForEvent()
	motion, ok := event.(xproto.MotionNotifyEvent)
	if err != nil || !ok || motion.Event != target || motion.State&xproto.KeyButMaskButton1 == 0 ||
		([2]int16{motion.RootX, motion.RootY}) != finish {
		return fmt.Errorf("invalid drag motion: %v %w", event, err)
	}
	return nil
}
