package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

const waitTitle = "pf-benchctl-wait"

//nolint:gocyclo // The timed child, map stimulus and independent result checks have distinct failure boundaries.
func sampleWindowWait(ctx context.Context, f fixture, tool, bin string) error {
	conn, root, err := native(ctx, f)
	if err != nil {
		return failure("setup", err)
	}
	defer conn.Close()
	target, err := xproto.NewWindowId(conn)
	if err != nil {
		return failure("setup", err)
	}
	if err = xproto.CreateWindowChecked(conn, 0, target, root, 100, 100, 160, 100, 0,
		xproto.WindowClassInputOutput, 0, 0, nil).Check(); err != nil {
		return failure("setup", err)
	}
	if err = xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, target, xproto.AtomWmName,
		xproto.AtomString, 8, uint32(len(waitTitle)), []byte(waitTitle)).Check(); err != nil {
		return failure("setup", err)
	}
	var args []string
	switch tool {
	case "pf":
		args = []string{"window", "wait", "title=" + waitTitle, "--timeout", "2s"}
	case "xdotool":
		args = []string{"search", "--onlyvisible", "--sync", "--name", "^" + waitTitle + "$"}
	default:
		return failure("setup", fmt.Errorf("unknown wait tool %q", tool))
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	started := time.Now()
	if err = cmd.Start(); err != nil {
		return failure("setup", err)
	}
	type result struct {
		at  time.Time
		err error
	}
	done := make(chan result, 1)
	go func() {
		waitErr := cmd.Wait()
		done <- result{at: time.Now(), err: waitErr}
	}()
	timer := time.NewTimer(35 * time.Millisecond)
	defer timer.Stop()
	select {
	case early := <-done:
		return failure("verification", fmt.Errorf("wait completed before map: %w %s", early.err, stderr.String()))
	case <-timer.C:
	}
	mapped := time.Now()
	err = xproto.MapWindowChecked(conn, target).Check()
	if err != nil {
		cancel()
	}
	exit := <-done
	if err != nil {
		return failure("setup", err)
	}
	if exit.err != nil || !exit.at.After(mapped) {
		return failure("verification", fmt.Errorf("wait failed after map: %w %s", exit.err, stderr.String()))
	}
	got := strings.TrimSpace(stdout.String())
	if tool == "pf" {
		id, rest, ok := strings.Cut(got, "\t")
		if !ok || !strings.HasPrefix(rest, waitTitle+"\t") || id != fmt.Sprintf("0x%x", target) {
			return failure("verification", fmt.Errorf("unexpected waiting window %q", got))
		}
	} else if got != strconv.FormatUint(uint64(target), 10) {
		return failure("verification", fmt.Errorf("unexpected peer window %q", got))
	}
	info, err := xproto.GetWindowAttributes(conn, target).Reply()
	if err != nil || info == nil || info.MapState != xproto.MapStateViewable {
		return failure("verification", errors.New("the reported window is not viewable"))
	}
	waited := float64(exit.at.Sub(mapped)) / float64(time.Millisecond)
	command := float64(exit.at.Sub(started)) / float64(time.Millisecond)
	cpu := float64(cmd.ProcessState.UserTime()+cmd.ProcessState.SystemTime()) / float64(time.Millisecond)
	return emit(receipt{OK: true, Value: &waited, Diagnostics: map[string]float64{
		"command_ms": command, "command_cpu_ms": cpu,
	}})
}
