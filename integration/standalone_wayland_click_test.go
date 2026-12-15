//go:build integration && linux

package integration_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/window"
)

var standaloneButton = regexp.MustCompile(`wl_pointer\] button: [^\n]*; button: ([0-9]+) \([^)]*\), state: ([01])`)
var waylandKeyTransition = regexp.MustCompile(`wl_keyboard\] key: [^\n]*; state: ([01])[^\n]*\n[ \t]+sym: ([^ \t]+)`)
var waylandKeyboardEnter = regexp.MustCompile(`wl_keyboard[^\s]+\.enter\(`)
var waylandModifiers = regexp.MustCompile(`wl_keyboard[^\s]+\.modifiers\([0-9]+, ([0-9]+), 0, 0, 0\)`)

func waylandButtonTransitions(trace string) []string {
	var transitions []string
	for _, event := range standaloneButton.FindAllStringSubmatch(trace, -1) {
		transitions = append(transitions, event[1]+":"+event[2])
	}
	return transitions
}

func certifyStandaloneClickWayland(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	// No input capability: the harness must never keep a virtual pointer
	// connected to this compositor between the standalone commands.
	desktop, err := perfuncted.Open(perfuncted.WithStartupContext(ctx),
		perfuncted.WithHeadless(sessionConfig("standalone-click")),
		perfuncted.Require(perfuncted.CapabilityWindows))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = desktop.Close() })
	rt := env.FromEnviron(desktop.Env())
	log, err := os.Create(filepath.Join(t.TempDir(), "wev.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	fixtureCtx, stopFixture := startWaylandMotionFixture(t, ctx, append(rt.EnvList(), "WAYLAND_DEBUG=client"), log)
	defer stopFixture()
	win, err := desktop.Windows().WithContext(fixtureCtx).Wait(window.Match{TitleContains: "wev"}, perfuncted.WaitEvery(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	info, err := win.WithContext(fixtureCtx).Info()
	if err != nil {
		t.Fatal(err)
	}
	if err := win.WithContext(fixtureCtx).Activate(); err != nil {
		t.Fatal(err)
	}
	binary := integrationCLIBinary(t)
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(fixtureCtx, binary, args...)
		cmd.Env = rt.EnvList()
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// A capability-loss event fences the observer after each sender exits.
	// It also proves the fixture did not keep a pointer alive.
	const pointerGone = ".capabilities(0)"
	waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Contains(s, pointerGone) })
	x, y := strconv.Itoa(info.X+info.W/2), strconv.Itoa(info.Y+info.H/2)
	offset := releaseLogSize(t, log.Name())
	if out, err := run("move", "--x", x, "--y", y); err != nil {
		t.Fatalf("position pointer: %v: %s", err, out)
	}
	waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Contains(s[offset:], pointerGone) })
	clickArgs := func(trial int) ([]string, string, int) {
		button := trial%3 + 1
		code := [...]string{"272", "274", "273"}[button-1]
		args := []string{"click", "--button", strconv.Itoa(button)}
		repeat := 1
		if trial%2 == 1 {
			repeat = 2
			args = append(args, "--repeat", "2", "--delay", "50ms")
		}
		if trial%4 >= 2 {
			args = append(args, "--x", x, "--y", y)
		}
		return args, code, repeat
	}
	for trial := range 12 {
		args, _, _ := clickArgs(trial)
		offset := releaseLogSize(t, log.Name())
		out, err := run(args...)
		trace := waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Contains(s[offset:], pointerGone) })[offset:]
		if err == nil || !strings.Contains(out, "requires an existing seat pointer") ||
			strings.Contains(trace, "wl_pointer] button:") || strings.Contains(trace, "wl_pointer] motion:") ||
			strings.Contains(trace, "wl_keyboard] key:") {
			t.Errorf("trial %d %v should fail before input on an empty seat: %v: %s\n%s", trial, args, err, out, trace)
		}
	}
	t.Run("first-keyboard-with-recipient-readiness", func(t *testing.T) {
		certifyWaylandFirstKeyboard(t, fixtureCtx, rt.SocketPath(), log.Name())
	})

	// Keep a separate pointer connected only for the established-seat
	// control. The preceding commands never ran with this fixture.
	offset = releaseLogSize(t, log.Name())
	pointer, err := input.OpenPointerRuntimeContext(ctx, rt, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pointer.Close()
	ix, iy := info.X+info.W/2, info.Y+info.H/2
	if err := pointer.MouseMove(ctx, ix, iy); err != nil {
		t.Fatal(err)
	}
	waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Contains(s[offset:], "wl_pointer] enter:") })
	for trial := range 24 {
		args, code, repeat := clickArgs(trial)
		offset := releaseLogSize(t, log.Name())
		if out, err := run(args...); err != nil {
			t.Fatalf("trial %d %v: %v: %s", trial, args, err, out)
		}
		// A distinct final move fences delivery and exposes any extra
		// button or keyboard events from this independent command.
		if err := pointer.MouseMove(ctx, ix+5, iy+5); err != nil {
			t.Fatal(err)
		}
		trace := waitReleaseLog(t, log.Name(), func(s string) bool {
			return strings.Contains(s[offset:], "x, y: "+strconv.Itoa(info.W/2+5)+".000000, "+strconv.Itoa(info.H/2+5)+".000000")
		})[offset:]
		got := waylandButtonTransitions(trace)
		var want []string
		for range repeat {
			want = append(want, code+":1", code+":0")
		}
		if !slices.Equal(got, want) || strings.Count(trace, "wl_pointer] button:") != len(want) ||
			strings.Contains(trace, "wl_keyboard] key:") {
			t.Errorf("trial %d %v: events %v, want %v", trial, args, got, want)
		}
		offset = releaseLogSize(t, log.Name())
		if err := pointer.MouseMove(ctx, ix, iy); err != nil {
			t.Fatal(err)
		}
		waitReleaseLog(t, log.Name(), func(s string) bool {
			return strings.Contains(s[offset:], "x, y: "+strconv.Itoa(info.W/2)+".000000, "+strconv.Itoa(info.H/2)+".000000")
		})
	}
	if !t.Failed() {
		t.Log("observed 12 rejected clicks with no input on an empty seat and 36 ordered clicks on an established seat")
	}
}

func certifyWaylandFirstKeyboard(t *testing.T, ctx context.Context, socket, path string) {
	t.Helper()
	offset := releaseLogSize(t, path)
	backend, err := input.NewWlVirtualBackendContext(ctx, socket)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	// This control proves delivery from the first keyboard once the
	// recipient has bound and entered it. A stand-alone sender cannot
	// use this fixture's observation as a readiness signal.
	waitReleaseLog(t, path, func(log string) bool {
		return waylandKeyboardEnter.MatchString(log[offset:])
	})
	if err := backend.Type(ctx, "{shift+f8}{f8}{f8}"); err != nil {
		t.Fatal(err)
	}
	if err := backend.Close(); err != nil {
		t.Fatal(err)
	}
	trace := waitReleaseLog(t, path, func(log string) bool {
		return strings.Contains(log[offset:], ".capabilities(0)")
	})[offset:]
	var got []string
	for _, event := range waylandKeyTransition.FindAllStringSubmatchIndex(trace, -1) {
		mods := waylandModifiers.FindAllStringSubmatch(trace[:event[0]], -1)
		shift := len(mods) != 0 && mods[len(mods)-1][1] == "1"
		got = append(got, trace[event[4]:event[5]]+":"+trace[event[2]:event[3]]+":"+strconv.FormatBool(shift))
	}
	want := []string{"F8:1:true", "F8:0:true", "F8:1:false", "F8:0:false", "F8:1:false", "F8:0:false"}
	if !slices.Equal(got, want) || strings.Count(trace, "wl_keyboard] key:") != len(want) ||
		strings.Contains(trace, "wl_pointer] button:") || strings.Contains(trace, "wl_pointer] motion:") {
		t.Fatalf("first keyboard chord and repeats: got %v, want %v\n%s", got, want, trace)
	}
}
