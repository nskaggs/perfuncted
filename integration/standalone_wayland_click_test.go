//go:build integration && linux

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/nskaggs/perfuncted/v2/poll"
	"github.com/nskaggs/perfuncted/v2/window"
	"golang.org/x/sys/unix"
)

var standaloneButton = regexp.MustCompile(`wl_pointer\] button: [^\n]*; button: ([0-9]+) \([^)]*\), state: ([01])`)
var waylandKeyTransition = regexp.MustCompile(`wl_keyboard\] key: [^\n]*; state: ([01])[^\n]*\n[ \t]+sym: ([^ \t]+)`)
var waylandKeyboardEnter = regexp.MustCompile(`wl_keyboard[^\s]+\.enter\(`)
var waylandModifiers = regexp.MustCompile(`wl_keyboard[^\s]+\.modifiers\([0-9]+, ([0-9]+), 0, 0, 0\)`)

func TestExpectedActiveKeySwayRecipient(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	desktop, err := perfuncted.Open(perfuncted.WithStartupContext(ctx),
		perfuncted.WithHeadless(sessionConfig("expected-active-key")),
		perfuncted.Require(perfuncted.CapabilityWindows))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = desktop.Close() })
	binary := integrationCLIBinary(t)
	run := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = desktop.Env()
		return cmd.CombinedOutput()
	}
	receiver := func(previousID string) (*perfuncted.Window, string, string) {
		t.Helper()
		log, err := os.Create(filepath.Join(t.TempDir(), "wev.log"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = log.Close() })
		_, stop, _ := startWaylandMotionFixture(t, ctx, append(desktop.Env(), "WAYLAND_DEBUG=client"), log)
		t.Cleanup(stop)
		waitReleaseLog(t, log.Name(), func(trace string) bool { return strings.Contains(trace, ".ack_configure(") })
		w, err := poll.WaitFunc(ctx, 20*time.Millisecond, func() (*perfuncted.Window, error) {
			active, err := desktop.Windows().WithContext(ctx).Find(window.Match{TitleContains: "wev", Active: new(true)})
			if err == nil && active.CachedInfo().StableID() == previousID {
				err = errors.New("previous receiver still has focus")
			}
			return active, err
		})
		if err != nil {
			t.Fatal(err)
		}
		identity, err := run("window", "active", "--json")
		if err != nil {
			t.Fatalf("active identity: %v: %s", err, identity)
		}
		var info window.Info
		if err := json.Unmarshal(identity, &info); err != nil || info.StableID() != w.CachedInfo().StableID() || info.StableID() == previousID {
			t.Fatalf("active identity %s: %v", identity, err)
		}
		return w, string(identity), log.Name()
	}
	first, expected, firstLog := receiver("")
	offset := releaseLogSize(t, firstLog)
	out, err := run("key", "--expect-active", expected, "{enter}")
	if err != nil {
		t.Fatalf("expected receiver: %v: %s", err, out)
	}
	trace := waitReleaseLog(t, firstLog, func(trace string) bool {
		return strings.Count(trace[offset:], "sym: Return") == 2
	})[offset:]
	if strings.Count(trace, "wl_keyboard] key:") != 2 {
		t.Fatalf("expected one Return press and release: %s", trace)
	}
	second, current, secondLog := receiver(first.CachedInfo().StableID())
	firstOffset, secondOffset := releaseLogSize(t, firstLog), releaseLogSize(t, secondLog)
	if out, err := run("key", "--expect-active", expected, "{enter}"); err == nil {
		t.Fatalf("stale identity accepted: %s", out)
	}
	if out, err := run("key", "--expect-active", current, "{f8}"); err != nil {
		t.Fatalf("current identity: %v: %s", err, out)
	}
	secondTrace := waitReleaseLog(t, secondLog, func(trace string) bool {
		return strings.Count(trace[secondOffset:], "sym: F8") == 2
	})[secondOffset:]
	if strings.Count(secondTrace, "wl_keyboard] key:") != 2 ||
		strings.Contains(observedWaylandInput(t, firstLog, firstOffset), "wl_keyboard] key:") {
		t.Fatalf("stale guard emitted input: %s", secondTrace)
	}
	t.Run("literal-focus-change-after-first-grapheme", func(t *testing.T) {
		testSwayLiteralRecipient(t, ctx, desktop, first, second, firstLog, secondLog)
	})
}

type literalFocusSwitch struct {
	input.Inputter
	after func() error
}

func (b *literalFocusSwitch) PreflightLiteral(ctx context.Context, text string) error {
	return b.Inputter.(input.LiteralPreflighter).PreflightLiteral(ctx, text)
}

func (b *literalFocusSwitch) TypeLiteral(ctx context.Context, text string) error {
	if err := b.Inputter.TypeLiteral(ctx, text); err != nil {
		return err
	}
	if b.after == nil {
		return nil
	}
	after := b.after
	b.after = nil
	return after()
}

func testSwayLiteralRecipient(t *testing.T, ctx context.Context, desktop *perfuncted.Session, first, second *perfuncted.Window, firstLog, secondLog string) {
	t.Helper()
	rt := env.FromEnviron(desktop.Env())
	manager, err := window.NewSwayManagerRuntimeContext(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	keyboard, err := input.OpenRuntimeContext(ctx, rt, 0, 0)
	if err != nil {
		_ = manager.Close()
		t.Fatal(err)
	}
	switching := &literalFocusSwitch{Inputter: keyboard, after: func() error {
		if err := first.WithContext(ctx).Activate(); err != nil {
			return err
		}
		id := first.CachedInfo().ID
		_, err := desktop.Windows().WithContext(ctx).Wait(window.Match{ID: &id, Active: new(true)})
		return err
	}}
	session := perfuncted.NewSessionForTesting(nil, switching, manager, nil, nil)
	defer session.Close()
	// Synchronize the fixture with the first recipient's virtual keyboard enter.
	waitReleaseLog(t, secondLog, func(trace string) bool {
		return waylandKeyboardEnter.MatchString(trace[strings.LastIndex(trace, ".capabilities(0)")+1:])
	})
	firstOffset, secondOffset := releaseLogSize(t, firstLog), releaseLogSize(t, secondLog)
	id := second.CachedInfo().ID
	target, err := session.Windows().WithContext(ctx).Find(window.Match{ID: &id, Active: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	err = target.DoActive(perfuncted.Type("AéB"))
	var step *perfuncted.StepError
	if !errors.Is(err, perfuncted.ErrWindowFocusUnverified) || !errors.As(err, &step) || !step.MayHaveDispatched {
		t.Fatalf("expected partial guarded dispatch: %v", err)
	}
	secondTrace := waitReleaseLog(t, secondLog, func(trace string) bool {
		return strings.Count(trace[secondOffset:], "sym: A") == 2
	})[secondOffset:]
	if strings.Count(secondTrace, "wl_keyboard] key:") != 2 ||
		strings.Contains(observedWaylandInput(t, firstLog, firstOffset), "wl_keyboard] key:") {
		t.Fatalf("unexpected native literal delivery: %s", secondTrace)
	}
}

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
	fixtureCtx, stopFixture, pgid := startWaylandMotionFixture(t, ctx, append(rt.EnvList(), "WAYLAND_DEBUG=client"), log)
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
	checkClick := func(trial int, args []string, code string, repeat int, trace string) {
		t.Helper()
		got := waylandButtonTransitions(trace)
		var want []string
		for range repeat {
			want = append(want, code+":1", code+":0")
		}
		if !slices.Equal(got, want) || strings.Count(trace, "wl_pointer] button:") != len(want) ||
			strings.Contains(trace, "wl_keyboard] key:") {
			t.Errorf("trial %d %v: events %v, want %v", trial, args, got, want)
		}
	}
	// Start with a coordinate click on the pristine seat, before any move.
	for n := range 24 {
		trial := (n + 2) % 24
		args, code, repeat := clickArgs(trial)
		localX := info.W/2 + trial
		if trial%4 >= 2 {
			args[len(args)-3] = strconv.Itoa(info.X + localX)
		}
		offset := releaseLogSize(t, log.Name())
		out, err := run(args...)
		trace := waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Contains(s[offset:], pointerGone) })[offset:]
		if err != nil || !strings.Contains(trace, ".capabilities(1)") ||
			(trial%4 < 2 && strings.Contains(trace, "wl_pointer] motion:")) {
			t.Fatalf("empty seat trial %d %v: %v: %s\n%s", trial, args, err, out, trace)
		}
		checkClick(trial, args, code, repeat, trace)
		if trial%4 >= 2 && !strings.Contains(trace, "x, y: "+strconv.Itoa(localX)+".000000, "+strconv.Itoa(info.H/2)+".000000") {
			t.Fatalf("click missed requested position: %s", trace)
		}
	}
	for i, direction := range []string{"up", "down", "left", "right"} {
		offset := releaseLogSize(t, log.Name())
		out, err := run("scroll", direction, "--clicks", "3")
		trace := waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Contains(s[offset:], pointerGone) })[offset:]
		got := releaseScrollPattern.FindAllStringSubmatch(trace, -1)
		if err != nil || len(got) != 1 || got[0][1] != strconv.Itoa(i/2) || got[0][2] != []string{"-45", "45"}[i%2] ||
			strings.Contains(trace, "wl_pointer] motion:") || strings.Contains(trace, "wl_pointer] button:") || strings.Contains(trace, "wl_keyboard] key:") {
			t.Fatalf("empty seat scroll %s: %v %s %s", direction, err, out, trace)
		}
	}
	for _, args := range [][]string{{"click"}, {"scroll", "up", "--clicks", "1"}, {"key", "{f8}"}} {
		offset := releaseLogSize(t, log.Name())
		if err := unix.Kill(-pgid, unix.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		var stopped unix.Siginfo
		const cldStopped = 5
		if err := unix.Waitid(unix.P_PID, pgid, &stopped, unix.WSTOPPED, nil); err != nil || stopped.Code != cldStopped {
			t.Fatalf("stop fixture: %v %v", err, stopped.Code)
		}
		out, err := run(args...)
		if releaseLogSize(t, log.Name()) != offset {
			t.Fatal("receiver ran while stopped")
		}
		if resumeErr := unix.Kill(-pgid, unix.SIGCONT); resumeErr != nil {
			t.Fatal(resumeErr)
		}
		trace := waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Contains(s[offset:], pointerGone) })[offset:]
		if err == nil || !strings.Contains(out, "focus") || strings.Contains(trace, "wl_pointer] button:") || strings.Contains(trace, "wl_keyboard] key:") || strings.Contains(trace, "wl_pointer] axis:") {
			t.Fatalf("stalled %v: %v %s %s", args, err, out, trace)
		}
		offset = releaseLogSize(t, log.Name())
		if out, err := run(args...); err != nil {
			t.Fatalf("resumed %v: %v %s", args, err, out)
		}
		trace = waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Contains(s[offset:], pointerGone) })[offset:]
		if args[0] == "click" {
			checkClick(-1, args, "272", 1, trace)
		} else if args[0] == "scroll" {
			if got := releaseScrollPattern.FindAllStringSubmatch(trace, -1); len(got) != 1 || got[0][1] != "0" || got[0][2] != "-15" {
				t.Fatalf("scroll recovery: %s", trace)
			}
		} else if strings.Count(trace, "wl_keyboard] key:") != 2 || strings.Count(trace, "sym: F8") != 2 || strings.Contains(trace, ".keymap(0,") {
			t.Fatalf("keyboard recovery: %s", trace)
		}
	}
	t.Run("first-keyboard-with-recipient-readiness", func(t *testing.T) {
		certifyWaylandFirstKeyboard(t, fixtureCtx, rt.SocketPath(), log.Name())
	})

	// Keep a separate pointer connected only for the established-seat
	// control. The preceding commands never ran with this fixture.
	offset := releaseLogSize(t, log.Name())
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
		checkClick(trial, args, code, repeat, trace)
		offset = releaseLogSize(t, log.Name())
		if err := pointer.MouseMove(ctx, ix, iy); err != nil {
			t.Fatal(err)
		}
		waitReleaseLog(t, log.Name(), func(s string) bool {
			return strings.Contains(s[offset:], "x, y: "+strconv.Itoa(info.W/2)+".000000, "+strconv.Itoa(info.H/2)+".000000")
		})
	}
	if !t.Failed() {
		t.Log("observed 36 ordered clicks starting empty and 36 on an established seat")
	}
	t.Run("keyboard-after-transient-device", func(t *testing.T) {
		// Leave one keyboard attached while a second becomes active
		// and disappears. A newly mapped client must get a usable
		// keymap before modifiers, even with no further key presses.
		offset := releaseLogSize(t, log.Name())
		persistent, err := input.NewWlVirtualBackendContext(fixtureCtx, rt.SocketPath())
		if err != nil {
			t.Fatal(err)
		}
		defer persistent.Close()
		waitReleaseLog(t, log.Name(), func(s string) bool { return waylandKeyboardEnter.MatchString(s[offset:]) })
		if out, err := run("key", "{f8}"); err != nil {
			t.Fatalf("transient F8: %v %s", err, out)
		}
		waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Count(s[offset:], "sym: F8") == 2 })
		certifyNewKeyboardReceiver(t, fixtureCtx, rt.EnvList())
	})
}

func certifyNewKeyboardReceiver(t *testing.T, ctx context.Context, environ []string) {
	t.Helper()
	next, err := os.Create(filepath.Join(t.TempDir(), "next.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	_, stop, _ := startWaylandMotionFixture(t, ctx, append(environ, "WAYLAND_DEBUG=client"), next)
	defer stop()
	trace := waitReleaseLog(t, next.Name(), func(s string) bool { return strings.Contains(s, ".modifiers(") })
	pos := strings.Index(trace, ".keymap(1,")
	if pos < 0 || pos > strings.Index(trace, ".modifiers(") || strings.Contains(trace, "wl_keyboard] key:") {
		t.Fatalf("new client received modifiers without a valid keymap or unsolicited keys: %s", trace)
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
