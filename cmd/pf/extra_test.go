package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	diagnostic "github.com/nskaggs/perfuncted/v2/internal/diagnostic"
	"github.com/nskaggs/perfuncted/v2/internal/workflow"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/window"
	"golang.org/x/sys/unix"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDiagnosticEnvironmentFiltersAndRedacts(t *testing.T) {
	got := diagnostic.Environment([]string{
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=wayland-1",
		"XDG_CURRENT_DESKTOP=Sway",
		"XDG_RUNTIME_DIR=/run/user/1000",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus;nonce=synthetic",
		"PF_AUDIT_SECRET=synthetic-secret",
	})

	if got["DISPLAY"] != ":0" || got["WAYLAND_DISPLAY"] != "wayland-1" {
		t.Fatalf("diagnostic environment lost safe display metadata: %v", got)
	}
	if got["XDG_CURRENT_DESKTOP"] != "Sway" {
		t.Fatalf("diagnostic environment lost desktop metadata: %v", got)
	}
	if got["XDG_RUNTIME_DIR"] != "<set>" || got["DBUS_SESSION_BUS_ADDRESS"] != "<set>" {
		t.Fatalf("diagnostic environment did not redact routing paths: %v", got)
	}
	if _, ok := got["PF_AUDIT_SECRET"]; ok {
		t.Fatalf("diagnostic environment exposed inherited secret: %v", got)
	}
}

func TestBuildInfoReportUsesSessionRuntime(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", "")
	t.Setenv("XDG_CURRENT_DESKTOP", "")
	t.Setenv("SWAYSOCK", "")

	session, err := perfuncted.Open(perfuncted.WithStartupContext(context.Background()), perfuncted.Optional(), perfuncted.WithTarget(perfuncted.EnvironmentTarget([]string{
		"WAYLAND_DISPLAY=/tmp/perfuncted-session-wayland",
		"XDG_CURRENT_DESKTOP=Sway",
	})))
	if err != nil {
		t.Fatalf("perfuncted.Open: %v", err)
	}
	defer session.Close()

	got, err := buildInfoReport(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := got.Compositor, "wlroots Wayland"; got != want {
		t.Fatalf("Compositor = %q, want %q", got, want)
	}
}

func TestInfoCancellationAfterOpenWritesNoReport(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := infoCmd(func(context.Context) (*perfuncted.Session, error) {
		cancel()
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil), nil
	})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"--json"})
	if err := cmd.ExecuteContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("info returned %v after cancellation", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("info wrote %d bytes after cancellation", stdout.Len())
	}
}

// Missing window matches and malformed script arguments must fail locally
// rather than acting on a previously selected or similarly named window.
func TestScriptRunnerUnmatchedAndMalformedCommandBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*scriptRunner) error
		want string
	}{
		{"find unmatched", func(s *scriptRunner) error { return s.execWindow(4, []string{"find", "title=DoesNotExist"}) }, "not found"},
		{"duplicate move title", func(s *scriptRunner) error {
			_, _, _, err := parseWindowGeometryArgs([]string{"--window", "Editor", "--id", "Another"}, "--x", "--y")
			return err
		}, "multiple window selectors"},
		{"missing screen subcommand", func(s *scriptRunner) error { return s.execScopedCommand([]string{"screen"}) }, "missing screen subcommand"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, input, manager, output := newScriptFixture(t)
			err := tc.run(runner)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("boundary returned %v, want %q", err, tc.want)
			}
			if len(input.Calls) > 0 || len(manager.Activated) > 0 || output.Len() > 0 {
				t.Fatalf("rejected script caused side effects: input=%v activation=%v output=%q", input.Calls, manager.Activated, output.String())
			}
		})
	}
}

func TestScriptLiteralInputPreservesQuotedBackslashesEndToEnd(t *testing.T) {
	s, input, _, _ := newScriptFixture(t)
	value := `C:\Users\Public\notes.txt`
	if err := s.run(strings.NewReader("type '" + value + "'\n")); err != nil {
		t.Fatal(err)
	}
	if len(input.Calls) != 1 || input.Calls[0] != "type-literal:"+value {
		t.Fatalf("script changed literal keyboard content: %#v", input.Calls)
	}
}

// When the script itself is read from stdin, type --stdin must receive the
// remaining bytes rather than losing data prefetched by the script parser.
func TestRunRejectsWriteOnlyStdinBeforeSessionOpen(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
		t.Fatal("opened a desktop session for unreadable stdin")
		return nil, nil
	}, nil)
	cmd.SetArgs([]string{"-"})
	cmd.SetIn(w)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, unix.EBADF) {
		t.Fatalf("write-only stdin: got %v, want EBADF", err)
	}
}

func TestScriptClosedStdoutFailsOnlyOnWrite(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	inputter := &pftest.Inputter{}
	cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(nil, inputter, nil, nil), nil
	}, nil)
	cmd.SetIn(strings.NewReader("type first\ninfo\ntype second\n"))
	cmd.SetOut(out)
	cmd.SetArgs([]string{"-"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, os.ErrClosed) || len(inputter.Calls) != 1 || inputter.Calls[0] != "type-literal:first" {
		t.Fatalf("closed output: %v, calls %v", err, inputter.Calls)
	}
}

func TestPipeCancellationDiscardsPartialStdin(t *testing.T) {
	for _, mode := range []string{"script", "payload", "keyboard"} {
		t.Run(mode, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			inputter := &pftest.Inputter{}
			open := func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, inputter, nil, nil), nil
			}
			cmd := runCmd(open, nil)
			cmd.SetArgs([]string{"-"})
			partial := "key partial"
			if mode != "payload" {
				// Match an inherited blocking stdin descriptor.
				_ = r.Fd()
			}
			switch mode {
			case "payload":
				partial = "key --stdin\npartial"
			case "keyboard":
				cmd = keyboardTextCmd(open, open, nil, inputCommandSync(nil), true, nil)
				cmd.SetArgs([]string{"--stdin"})
				partial = "partial"
			}
			if _, err := io.WriteString(w, partial); err != nil {
				t.Fatal(err)
			}
			cmd.SetIn(r)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- cmd.ExecuteContext(ctx) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) || len(inputter.Calls) != 0 {
					t.Fatalf("partial input: err=%v calls=%v", err, inputter.Calls)
				}
			case <-time.After(2 * time.Second):
				_ = w.Close()
				t.Fatal("blocked after cancellation", <-done)
			}
			if _, err := w.WriteString("x"); err != nil {
				t.Fatal(err)
			}
			var b [1]byte
			if _, err := r.Read(b[:]); err != nil || b[0] != 'x' {
				t.Fatalf("caller pipe changed: %q, %v", b, err)
			}
		})
	}
}

func TestKeyboardStdinUsesInheritedFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Until the first writer connects, read returns EOF even though poll
	// reports no hangup on a nonblocking FIFO.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if got, err := readKeyboardText(ctx, r, nil, true); err != nil || got != "" {
		t.Fatalf("FIFO without a writer returned %q, %v", got, err)
	}
	w, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString("complete"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := readKeyboardText(t.Context(), r, nil, true); err != nil || got != "complete" {
		t.Fatalf("inherited FIFO returned %q, %v", got, err)
	}
}

func TestRunScriptStdinPassesUnconsumedBytesToInputType(t *testing.T) {
	inputter := &pftest.Inputter{}
	cmd := runCmd(func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, inputter, nil, nil), nil }, nil)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := w.WriteString("key --stdin\nconfidential payload\nsecond line\n"); err != nil {
		t.Fatal(err)
	}
	// Blocking stdin must drain POLLIN|POLLHUP, then finish on POLLHUP alone.
	_ = r.Fd()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	cmd.SetIn(r)
	cmd.SetArgs([]string{"-"})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	if err := cmd.Execute(); err != nil {
		t.Fatalf("stdin script failed: %v", err)
	}
	if got, want := inputter.Calls, []string{"type:confidential payload\nsecond line\n"}; len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("scanner lost stdin payload: got=%q want=%q", got, want)
	}
}

// A mistyped script option must fail before a window mutation, image capture,
// or hash of an unintended region. Silently ignoring options makes defaults
// unexpectedly authoritative and can publish a screenshot to another path.
func TestScriptCommandsRejectUnknownOptionsBeforeSideEffects(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"window move", "window move --window-contains Editor --x 20 --y 30 --z 90"},
		{"window resize", "window resize --window-contains Editor --w 300 --h 200 --depth 90"},
		{"screen hash", "screen hash --rect 0,0,2,2 --region 1,1,1,1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _ := newScriptFixture(t)
			if err := s.run(strings.NewReader(tc.script + "\n")); err == nil || !strings.Contains(err.Error(), "unknown") {
				t.Fatalf("unknown option was ignored: %q err=%v", tc.script, err)
			}
		})
	}
	t.Run("screenshot", func(t *testing.T) {
		s, _, _, _ := newScriptFixture(t)
		dest := filepath.Join(t.TempDir(), "capture.png")
		err := s.run(strings.NewReader("screenshot --rect 0,0,2,2 --out '" + dest + "' --output typo\n"))
		if err == nil || !strings.Contains(err.Error(), "unknown") {
			t.Fatalf("unknown screen capture option accepted: %v", err)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("unexpected screenshot created: %v", err)
		}
	})
}

func TestScriptScreenCommandsUseFullCaptureWhenRegionIsOmitted(t *testing.T) {
	frame := image.NewRGBA(image.Rect(0, 0, 11, 7))
	frame.Pix[len(frame.Pix)-1] = 255
	backend := &pftest.Screenshotter{GrabFunc: func(_ context.Context, rect image.Rectangle) (image.Image, error) {
		if rect != (image.Rectangle{}) {
			return nil, fmt.Errorf("requested %v instead of the full framebuffer", rect)
		}
		return frame, nil
	}}
	for _, command := range []string{"screen hash", "screenshot --out -"} {
		t.Run(command, func(t *testing.T) {
			session := pftest.New(backend, nil, nil, nil)
			defer session.Close()
			var out bytes.Buffer
			runner := &scriptRunner{ctx: t.Context(), pf: session, out: &out}
			if err := runner.run(strings.NewReader(command + "\n")); err != nil {
				t.Fatal(err)
			}
			if command == "screen hash" {
				want := fmt.Sprintf("0x%08x\n", crc32.ChecksumIEEE(frame.Pix))
				if got := out.String(); got != want {
					t.Fatalf("hash = %q, want %q", got, want)
				}
				return
			}
			got, err := png.Decode(&out)
			if err != nil {
				t.Fatal(err)
			}
			if got.Bounds() != frame.Bounds() {
				t.Fatalf("screenshot bounds = %v, want %v", got.Bounds(), frame.Bounds())
			}
		})
	}
}

func TestScriptScreenshotMissingPathStopsBeforeCapture(t *testing.T) {
	for _, args := range []string{"''", "'' --out later.png", "--rect", "--rect=0,0,2,3 --out later.png", "--window=Editor", "--id", "--pid=12", "--background", "--help", "--out"} {
		t.Run(args, func(t *testing.T) {
			t.Chdir(t.TempDir())
			s, inp, _, _ := newScriptFixture(t)
			err := s.run(strings.NewReader("screenshot --out " + args + "\ntype unexpected\n"))
			if err == nil || !strings.Contains(err.Error(), "--out requires a value") {
				t.Errorf("missing output path returned %v", err)
			}
			files, err := os.ReadDir(".")
			if err != nil || len(files) != 0 || len(inp.Calls) != 0 {
				t.Fatalf("files=%v err=%v input=%v", files, err, inp.Calls)
			}
		})
	}
}

func TestScriptScreenshotWindowSelectors(t *testing.T) {
	s, input, mgr, out := newScriptFixture(t)
	mgr.Lists = [][]window.Info{{
		{NativeID: "saved", ID: 7, Title: "Notes", Active: true, W: 1, H: 1},
		{NativeID: "other", ID: 8, Title: "Notes File", PID: 42, X: 1, Y: 2, W: 4, H: 3},
	}}
	if err := s.run(strings.NewReader("window select --active")); err != nil {
		t.Fatal(err)
	}
	for _, selector := range []string{"--id other", "--window 'Notes File'", "--window-contains=File", "--pid 42"} {
		out.Reset()
		if err := s.run(strings.NewReader("screenshot " + selector + " --out -")); err != nil {
			t.Fatal(err)
		}
		cfg, err := png.DecodeConfig(out)
		if err != nil || cfg.Width != 4 || cfg.Height != 3 || s.selectedWindow.ID().String() != "saved" {
			t.Fatalf("%s: capture %+v selection %v error %v", selector, cfg, s.selectedWindow.ID(), err)
		}
	}
	for _, selector := range []string{"--window-contains Notes", "--id missing", "--pid 999", "--id saved --active"} {
		out.Reset()
		if err := s.run(strings.NewReader("screenshot " + selector + " --out -\ntype unexpected")); err == nil || out.Len() != 0 || len(input.Calls) != 0 {
			t.Fatalf("%s: err=%v bytes=%d calls=%v", selector, err, out.Len(), input.Calls)
		}
	}
}

func TestScriptScreenshotActive(t *testing.T) {
	s, _, mgr, out := newScriptFixture(t)
	mgr.Lists = [][]window.Info{{
		{NativeID: "saved", ID: 7, Title: "Editor", W: 1, H: 1},
		{NativeID: "focus", Title: "Editor", Active: true, X: 1, Y: 2, W: 4, H: 3},
	}}
	if err := s.run(strings.NewReader("window select id=7\nscreenshot --active --out -\n")); err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(out)
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Size() != image.Pt(4, 3) || s.selectedWindow.ID().String() != "saved" {
		t.Fatalf("crop %v, saved selection %v", img.Bounds(), s.selectedWindow.ID())
	}

	path := filepath.Join(t.TempDir(), "active.png")
	for _, flags := range []string{"--active --rect 0,0,2,2", "--rect 0,0,2,2 --active", "--active=false", "--active"} {
		mgr.Lists[0][1].Active = flags != "--active"
		if err := s.run(strings.NewReader("screenshot " + flags + " --out " + path)); err == nil {
			t.Fatalf("accepted %s without a unique target", flags)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected screenshot for %s: %v", flags, err)
		}
	}
	mgr.Lists[0][0].Active = true
	if err := s.run(strings.NewReader("screenshot --out " + path + " --active")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err := png.DecodeConfig(bytes.NewReader(data)); err != nil || cfg.Width != 1 || cfg.Height != 1 {
		t.Fatalf("refocused capture = %+v, %v", cfg, err)
	}
}

func TestScriptWindowTargetSelectionRequiresExplicitOrPriorSelection(t *testing.T) {
	selected := &perfuncted.Window{}
	runner := &scriptRunner{selectedWindow: selected}

	for _, tc := range []struct {
		name    string
		resolve func() (*perfuncted.Window, error)
	}{
		{name: "no arguments use prior selection", resolve: func() (*perfuncted.Window, error) { return runner.windowTarget(nil) }},
		{name: "empty title uses prior selection", resolve: func() (*perfuncted.Window, error) { return runner.resolveScriptWindow(screenWindowSelector{}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.resolve()
			if err != nil || got != selected {
				t.Fatalf("selected target = %p, %v; want %p", got, err, selected)
			}
		})
	}

	runner.selectedWindow = nil
	for _, tc := range []struct {
		name    string
		resolve func() (*perfuncted.Window, error)
	}{
		{name: "no arguments", resolve: func() (*perfuncted.Window, error) { return runner.windowTarget(nil) }},
		{name: "empty title", resolve: func() (*perfuncted.Window, error) { return runner.resolveScriptWindow(screenWindowSelector{}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.resolve()
			if got != nil || err == nil || !strings.Contains(err.Error(), "requires a window selector or a prior window select") {
				t.Fatalf("missing selection = %p, %v; want explicit error", got, err)
			}
		})
	}
}

type failingScriptOutputs struct{ err error }

func (o failingScriptOutputs) List(context.Context) ([]output.Info, error) { return nil, o.err }
func (o failingScriptOutputs) Close() error                                { return nil }

// A script must stop at a failed command instead of dispatching the next
// command. A backend returning an error is not authorization for other work.
func TestScriptRunnerBackendFailureStopsFollowingInput(t *testing.T) {
	failure := errors.New("synthetic backend unavailable")
	for _, tc := range []struct {
		name, script string
		prepare      func(*testing.T, *scriptRunner, *pftest.Inputter, *pftest.Manager)
	}{
		{"window listing", "window list", func(_ *testing.T, _ *scriptRunner, _ *pftest.Inputter, m *pftest.Manager) { m.Err = failure }},
		{"window active title", "window active", func(_ *testing.T, _ *scriptRunner, _ *pftest.Inputter, m *pftest.Manager) { m.Err = failure }},
		{"window find", "window find title=Editor", func(_ *testing.T, _ *scriptRunner, _ *pftest.Inputter, m *pftest.Manager) { m.Err = failure }},
		{"window activate", "window activate --window-contains Editor", func(_ *testing.T, _ *scriptRunner, _ *pftest.Inputter, m *pftest.Manager) { m.Err = failure }},
		{"window move", "window move --x 10 --y 20", func(t *testing.T, s *scriptRunner, _ *pftest.Inputter, m *pftest.Manager) {
			if err := s.execWindow(1, []string{"select", "title=Editor"}); err != nil {
				t.Fatal(err)
			}
			m.Err = failure
		}},
		{"window resize", "window resize --w 10 --h 20", func(t *testing.T, s *scriptRunner, _ *pftest.Inputter, m *pftest.Manager) {
			if err := s.execWindow(1, []string{"select", "title=Editor"}); err != nil {
				t.Fatal(err)
			}
			m.Err = failure
		}},
		{"type", "key private", func(_ *testing.T, _ *scriptRunner, i *pftest.Inputter, _ *pftest.Manager) { i.Err = failure }},
		{"key literal", "type private", func(_ *testing.T, _ *scriptRunner, i *pftest.Inputter, _ *pftest.Manager) { i.Err = failure }},
		{"pointer location", "cursor", func(_ *testing.T, _ *scriptRunner, i *pftest.Inputter, _ *pftest.Manager) { i.Err = failure }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, inputter, manager, _ := newScriptFixture(t)
			tc.prepare(t, runner, inputter, manager)
			err := runner.run(strings.NewReader(tc.script + "\nkey should-not-run\n"))
			if !errors.Is(err, failure) {
				t.Fatalf("script continued after backend failure: %v", err)
			}
			for _, call := range inputter.Calls {
				if strings.Contains(call, "should-not-run") {
					t.Fatalf("script executed command after error: %v", inputter.Calls)
				}
			}
		})
	}
}

func TestScriptRunnerScreenAndOutputFailuresPreventFollowingInput(t *testing.T) {
	failure := errors.New("synthetic capture failed")
	for _, tc := range []struct {
		name, script  string
		screenFailure bool
	}{
		{"screen hash", "screen hash --rect 0,0,3,3", true},
		{"screenshot", "screenshot --rect 0,0,3,3 --out /not-a-real-place/perfuncted.png", true},
		{"output list", "output list", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inp := &pftest.Inputter{}
			sc := &pftest.Screenshotter{Width: 10, Height: 10}
			if tc.screenFailure {
				sc.Err = failure
			}
			out := failingScriptOutputs{err: failure}
			session := pftest.NewWithOutputs(sc, inp, &pftest.Manager{}, out, nil)
			defer session.Close()
			runner := &scriptRunner{ctx: context.Background(), out: &strings.Builder{}, pf: session}
			err := runner.run(strings.NewReader(tc.script + "\nkey should-not-run\n"))
			if !errors.Is(err, failure) {
				t.Fatalf("failed backend allowed script to continue: %v", err)
			}
			if len(inp.Calls) != 0 {
				t.Fatalf("later input executed after backend failure: %v", inp.Calls)
			}
		})
	}
}

func TestOpenScriptFileResolvesSymlinkBeforeParent(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("target/child", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target/child", "link"); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{"task.pf": "local", "target/task.pf": "selected"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{"task.pf": "local", "link/../task.pf": "selected"} {
		file, size, err := openScriptFile(path)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(file)
		file.Close()
		if err != nil || string(got) != want || size != int64(len(want)) {
			t.Errorf("%s: read %q, size %d, error %v, want %q", path, got, size, err, want)
		}
	}
}

func TestScriptWindowHash(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 3, 2))
	frame.Pix[2] = 123
	w := window.Info{NativeID: "editor", Active: true, Title: "Notes File", PID: 42, X: 7, Y: 8, W: 3, H: 2}
	sc := &pftest.Screenshotter{GrabFunc: func(_ context.Context, rect image.Rectangle) (image.Image, error) {
		if rect != image.Rect(7, 8, 10, 10) {
			t.Fatalf("unexpected grab %v", rect)
		}
		return frame, nil
	}}
	pf := pftest.New(sc, nil, &pftest.Manager{Lists: [][]window.Info{{w}}}, nil)
	defer pf.Close()
	var out bytes.Buffer
	s := scriptRunner{ctx: t.Context(), pf: pf, out: &out}
	for _, selector := range []string{"--active", "--id editor", "--window 'Notes File'", "--window-contains=Notes", "--pid 42"} {
		out.Reset()
		if err := s.run(strings.NewReader("screen hash " + selector + "\nwait stable --stable 1 " + selector)); err != nil {
			t.Fatal(err)
		}
		if want := strings.Repeat(fmt.Sprintf("0x%08x\n", find.PixelHash(frame, nil)), 2); out.String() != want {
			t.Fatalf("%s: got %q want %q", selector, out.String(), want)
		}
	}
}

func TestScriptHashSavedPNG(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 4, 3))
	frame.Pix[6] = 255
	path := writeTemplatePNG(t, frame)
	var out bytes.Buffer
	s := scriptRunner{ctx: t.Context(), out: &out, openPF: func(context.Context) (*perfuncted.Session, error) {
		t.Fatal("saved PNG hash opened a desktop")
		return nil, nil
	}}
	script := fmt.Sprintf("screen hash --image '%[1]s'\nscreen hash --rect 1,1,3,3 --image '%[1]s'\nscreen hash --image='%[1]s' --rect=1,1,3,3\n", path)
	crop := find.PixelHash(frame.SubImage(image.Rect(1, 1, 3, 3)), nil)
	want := fmt.Sprintf("0x%08x\n0x%08x\n0x%08x\n", find.PixelHash(frame, nil), crop, crop)
	if err := s.run(strings.NewReader(script)); err != nil || out.String() != want {
		t.Fatalf("hashes = %q, error %v, want %q", out.String(), err, want)
	}
	for _, opt := range []string{"--image", "--image ''", "--image -", "--image=", "--image=-", "--rect=", "--rect=1,1,1,2", "--image missing.png --active"} {
		if err := s.run(strings.NewReader("screen hash " + opt)); err == nil {
			t.Fatalf("accepted %s", opt)
		}
	}
}

func TestScriptCommandsValidateBeforeDesktop(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{"screeen hash", "unknown command"},
		{"click --x 10", "requires --x and --y"},
		{"move --y 10", "requires --x and --y"},
		{"drag --x1 0", "required flag"},
		{"scroll up --clicks -1", "non-negative"},
		{"type --bad", "unsupported type option"},
		{"key --bad", "unsupported key option"},
		{"key {unfinished", "invalid key sequence"},
		{"paste --bad", "unsupported paste option"},
		{"info --bogus", "info takes no arguments"},
		{"cursor --bogus", "cursor takes no arguments"},
		{"a11y wait --app Test --until enabled --timeout 0s", "--timeout must be positive"},
		{"a11y action --app Test --role button --expect-state changed --expect-text Saved", "choose only one"},
		{"a11y fill --app Test --name Field --stdin extra", "choose either text or --stdin"},
		{"screenshot --rect bad", "--rect must be"},
		{"screenshot --active --rect 0,0,2,2", "cannot be combined"},
		{"screenshot --out --active", "--out requires a value"},
		{"screenshot --background", "prior window select"},
		{"find color invalid --rect 0,0,5,5", "6-digit hex"},
		{"find image '" + filepath.Join(t.TempDir(), "missing.png") + "' --rect 0,0,5,5", "open template PNG"},
		{"find text hello --provider invalid --rect 0,0,5,5", "unsupported OCR provider"},
		{"wait match malformed", "invalid wait match pair"},
		{"wait hash bad-hash", "invalid hash"},
		{"wait change --initial bad-hash", "invalid hash"},
		{"wait stable --rect broken", "--rect must be"},
		{"wait stable --id 12 --rect 0,0,5,5", "cannot be combined"},
	} {
		s := scriptRunner{ctx: t.Context(), out: io.Discard, openPF: func(context.Context) (*perfuncted.Session, error) {
			t.Fatalf("%s opened a desktop", tc.line)
			return nil, nil
		}}
		err := s.run(strings.NewReader(tc.line))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want %q", tc.line, err, tc.want)
		}
	}
}

func TestScriptKeySyntaxWithOpenSession(t *testing.T) {
	s, backend, _, _ := newScriptFixture(t)
	err := s.run(strings.NewReader("type {unfinished\nkey {ctrl+s}\nkey {unfinished\n"))
	if err == nil || !strings.Contains(err.Error(), "script line 3: input: invalid key sequence") {
		t.Fatalf("unexpected syntax error: %v", err)
	}
	if !slices.Equal(backend.Calls, []string{"type-literal:{unfinished", "type:{ctrl+s}"}) {
		t.Fatalf("unexpected input dispatch: %v", backend.Calls)
	}
}

func TestScriptSessionFailurePreservesInput(t *testing.T) {
	denied := errors.New("desktop unavailable")
	in := strings.NewReader("payload")
	s := scriptRunner{ctx: t.Context(), in: in, openPF: func(context.Context) (*perfuncted.Session, error) {
		return nil, denied
	}}
	if err := s.run(strings.NewReader("type --stdin")); !errors.Is(err, denied) || in.Len() != len("payload") {
		t.Fatalf("error %v, %d unread bytes", err, in.Len())
	}
}

func TestScriptZeroTimeoutWaitSkipsDesktop(t *testing.T) {
	for _, line := range []string{
		"wait match 0,0,5,5=0",
		"wait hash 0",
		"wait change --initial 0",
		"wait stable --rect 0,0,5,5",
		"wait change --active --initial 0",
		"wait stable --id 12",
	} {
		s := scriptRunner{ctx: t.Context(), out: io.Discard, openPF: func(context.Context) (*perfuncted.Session, error) {
			return nil, errors.New("unexpected desktop startup")
		}}
		if err := s.run(strings.NewReader(line + " --timeout 0")); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: got %v, want deadline exceeded", line, err)
		}
	}
}

func TestRunSavedImageBeforeDesktop(t *testing.T) {
	path := writeTemplatePNG(t, image.NewGray(image.Rect(0, 0, 2, 2)))
	search := "find color 000000 --image '" + path + "'\n"
	denied := errors.New("desktop unavailable")
	for _, tc := range []struct {
		script string
		opens  int
		want   error
	}{
		{search, 0, nil},
		{search + "window list\n", 1, denied},
		{search + "find color 000000 --rect 0,0,2,2\n", 1, denied},
		{search + "wait match 0,0,2,2=0\n", 1, denied},
		{search + "wait change --initial 0 --id 12\n", 1, denied},
		{search + "wait stable --rect 0,0,2,2\n", 1, denied},
	} {
		opens := 0
		var out bytes.Buffer
		cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
			opens++
			return nil, denied
		}, nil)
		cmd.SetArgs([]string{"-"})
		cmd.SetIn(strings.NewReader(tc.script))
		cmd.SetOut(&out)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.ExecuteContext(t.Context())
		if !errors.Is(err, tc.want) || opens != tc.opens || out.String() != "0,0\n" {
			t.Fatalf("script %q: opens=%d, output=%q, err=%v", tc.script, opens, out.String(), err)
		}
	}
}

// Script commands must reject inaccessible or nonexistent files before opening
// a desktop session. Once the input is valid, an unavailable session must fail
// rather than interpreting script contents without authorization.
func TestRunCLIRejectsBadScriptFilesBeforeSessionOpening(t *testing.T) {
	failure := errors.New("synthetic session open denied")
	root := t.TempDir()
	blocker := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("outside script"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		open       bool
	}{
		{"file as parent", filepath.Join(blocker, "script.txt"), false},
		{"file with trailing slash", blocker + "/", false},
		{"missing script", filepath.Join(root, "missing.txt"), false},
		{"stdin session unavailable", "-", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			cmd := runCmd(func(context.Context) (*perfuncted.Session, error) { opens++; return nil, failure }, nil)
			cmd.SetArgs([]string{tc.path})
			cmd.SetIn(strings.NewReader("key unauthorized\n"))
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			err := cmd.Execute()
			if err == nil {
				t.Fatal("unauthorized script accepted")
			}
			if (opens != 0) != tc.open {
				t.Fatalf("session opens=%d, expected open=%v, err=%v", opens, tc.open, err)
			}
			if tc.open && !errors.Is(err, failure) {
				t.Fatalf("session opening failure was lost: %v", err)
			}
		})
	}
}

func TestOutputCLIRefusesBackendAndWriterFailures(t *testing.T) {
	failure := errors.New("synthetic output listing failed")
	for _, tc := range []struct {
		name                              string
		openError, listError, writerError bool
	}{
		{"open", true, false, false},
		{"backend", false, true, false},
		{"json destination", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			cmd := outputCmd(func(context.Context) (*perfuncted.Session, error) {
				opens++
				if tc.openError {
					return nil, failure
				}
				if tc.listError {
					return pftest.NewWithOutputs(nil, nil, nil, failingScriptOutputs{err: failure}, nil), nil
				}
				return pftest.NewWithOutputs(nil, nil, nil, &outputTestLister{outs: []output.Info{{Name: "private-display"}}}, nil), nil
			})
			args := []string{"list"}
			if tc.writerError {
				args = append(args, "--json")
				cmd.SetOut(scriptBrokenWriter{})
			}
			cmd.SetArgs(args)
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			err := cmd.Execute()
			if err == nil || opens != 1 {
				t.Fatalf("failed output listing accepted: opens=%d err=%v", opens, err)
			}
			if !tc.writerError && !errors.Is(err, failure) {
				t.Fatalf("backend failure missing: %v", err)
			}
		})
	}
}

func TestScriptRunnerRejectsInvalidMatchWithoutDesktopEffect(t *testing.T) {
	runner, inp, _, _ := newScriptFixture(t)
	for _, script := range []string{"window select --no-such-match=value", "window find --no-such-match=value"} {
		if err := runner.run(strings.NewReader(script + "\n")); err == nil {
			t.Fatalf("invalid window selector accepted: %q", script)
		}
	}
	if len(inp.Calls) != 0 {
		t.Fatalf("invalid selector injected input: %v", inp.Calls)
	}
	if err := runner.exec(1, nil); err != nil {
		t.Fatalf("empty script command should be a no-op: %v", err)
	}
	if got := string(appendOutputScale(nil, output.Info{Scale: 2})); got != "2" {
		t.Fatalf("integer output scale=%q", got)
	}
}

func newScriptFixture(t *testing.T) (*scriptRunner, *pftest.Inputter, *pftest.Manager, *bytes.Buffer) {
	t.Helper()
	sc := &pftest.Screenshotter{Width: 6, Height: 6}
	inp := &pftest.Inputter{}
	mgr := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "win", Title: "Editor", X: 30, Y: 40, W: 200, H: 100}}}, Titles: []string{"Editor"}}
	out := &outputTestLister{outs: []output.Info{{Name: "eDP-1", Backend: "test", Available: true, Geometry: output.Geometry{X: -200, Y: 0, W: 200, H: 100}, ResolutionW: 400, ResolutionH: 200, ScaleNumerator: 2, ScaleDenominator: 1}}}
	session := pftest.NewWithOutputs(sc, inp, mgr, out, nil)
	t.Cleanup(func() { _ = session.Close() })
	buffer := &bytes.Buffer{}
	return &scriptRunner{ctx: context.Background(), in: strings.NewReader("stdin payload"), out: buffer, pf: session}, inp, mgr, buffer
}

func TestScriptKeyboardRejectsFlagsBeforeDispatch(t *testing.T) {
	s, inp, _, _ := newScriptFixture(t)
	for _, command := range []string{"type", "paste", "key"} {
		for _, flag := range []string{"--help", "-h", "--output", "--stdin=true"} {
			if err := s.exec(7, []string{command, flag}); err == nil || !strings.Contains(err.Error(), "unsupported "+command+" option") {
				t.Fatalf("%s %s: error = %v", command, flag, err)
			}
		}
	}
	if len(inp.Calls) != 0 {
		t.Fatalf("malformed command performed input: %v", inp.Calls)
	}
	if err := s.run(strings.NewReader(`type -- "--help"`)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inp.Calls, []string{"type-literal:--help"}) {
		t.Fatalf("explicit operand was not typed: %v", inp.Calls)
	}
}

func TestScriptActiveWindowOverride(t *testing.T) {
	s, _, mgr, _ := newScriptFixture(t)
	mgr.Lists = [][]window.Info{{
		{NativeID: "saved", ID: 7, AppID: "editor", Title: "Title with --active"},
		{NativeID: "focus", ID: 8, AppID: "editor", Title: "Editor", Active: true},
	}}
	for _, args := range []string{"--active app=editor", "app=editor --active"} {
		if err := s.run(strings.NewReader("window select " + args)); err != nil || s.selectedWindow.ID().String() != "focus" {
			t.Fatalf("select %s: target=%v, err=%v", args, s.selectedWindow, err)
		}
	}
	if err := s.run(strings.NewReader("window select active=false --active")); err == nil {
		t.Fatal("accepted conflicting focus selectors")
	}
	script := "window select id=7\nwindow move --active --x 3 --y 4\nwindow activate --active\nwindow find --active --one\nwindow activate\n"
	if err := s.run(strings.NewReader(script)); err != nil {
		t.Fatal(err)
	}
	if s.selectedWindow.ID().String() != "saved" || !reflect.DeepEqual(mgr.Activated, []string{"focus", "saved"}) {
		t.Fatalf("selection %v, activated %v", s.selectedWindow.ID(), mgr.Activated)
	}
	for _, args := range []string{"--id saved --active", "--active --id saved", "--active=false"} {
		if err := s.run(strings.NewReader("window close " + args)); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
}

func TestScriptImageWait(t *testing.T) {
	blank := image.NewGray(image.Rect(0, 0, 2, 2))
	marked := image.NewGray(blank.Bounds())
	marked.Pix[3] = 255
	path := writeTemplatePNG(t, marked.SubImage(image.Rect(1, 1, 2, 2)))
	line := fmt.Sprintf("find image %q --rect 0,0,2,2 --confidence 1", path)
	t.Run("cancel during capture", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sc := &verifiedTemplateTestScreenshotter{&pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
			cancel()
			return marked, nil
		}}}
		input := &pftest.Inputter{}
		session := pftest.New(sc, input, nil, nil)
		defer session.Close()
		var out bytes.Buffer
		s := scriptRunner{ctx: ctx, out: &out, pf: session}
		err := s.run(strings.NewReader(line + " --until present\ntype early"))
		if !errors.Is(err, context.Canceled) || out.Len() != 0 || len(input.Calls) != 0 {
			t.Fatalf("canceled wait: %v, output %q, input %v", err, &out, input.Calls)
		}
	})
	for _, tc := range []struct {
		name    string
		frames  []image.Image
		script  string
		wantErr error
	}{
		{"appear and disappear", []image.Image{blank, marked, marked, blank}, line + " --until present\n" + line + " --until absent", nil},
		{"timeout", []image.Image{blank}, line + " --until present --timeout 1s", context.DeadlineExceeded},
		{"no match", []image.Image{blank}, line, find.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				input := &pftest.Inputter{}
				sc := &verifiedTemplateTestScreenshotter{&pftest.Screenshotter{Frames: tc.frames}}
				session := pftest.New(sc, input, nil, nil)
				defer session.Close()
				var out bytes.Buffer
				s := scriptRunner{ctx: t.Context(), out: &out, pf: session}
				err := s.run(strings.NewReader(tc.script + "\ntype ready"))
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got %v, want %v", err, tc.wantErr)
				}
				if err == nil {
					if input.Typed() != "ready" || out.String() != "match x=1 y=1 width=1 height=1 confidence=1.000000\n" {
						t.Fatalf("input %v, output %q", input.Calls, &out)
					}
				} else if len(input.Calls) != 0 || out.Len() != 0 || !strings.HasPrefix(err.Error(), "script line 1:") {
					t.Fatalf("error %v, input %v, output %q", err, input.Calls, &out)
				}
			})
		})
	}
}

func TestScriptFindInSavedCapture(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 4, 2))
	frame.Pix[0] = 255
	frame.Pix[6] = 255
	template := writeTemplatePNG(t, frame.SubImage(image.Rect(2, 1, 3, 2)))
	path := filepath.Join(t.TempDir(), "saved capture.png")
	backend := &pftest.Screenshotter{Frames: []image.Image{frame}}
	session := pftest.New(backend, nil, nil, nil)
	defer session.Close()
	var out bytes.Buffer
	runner := scriptRunner{ctx: t.Context(), out: &out, pf: session}
	script := fmt.Sprintf("screenshot --rect 0,0,4,2 --out %q\nfind image %q --image %q --rect 1,1,4,2 --confidence 1\nfind color ffffff --image %q --rect 1,1,4,2\n", path, template, path, path)
	if err := runner.run(strings.NewReader(script)); err != nil {
		t.Fatal(err)
	}
	if want := "match x=2 y=1 width=1 height=1 confidence=1.000000 coordinates=image-pixels\n2,1\n"; out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}

func TestScriptWindowWait(t *testing.T) {
	t.Run("guard identity", func(t *testing.T) {
		s, _, mgr, out := newScriptFixture(t)
		mgr.Lists = [][]window.Info{{{NativeID: "editor", AppID: "writer", Title: "Notes", Active: true}}}
		if err := s.run(strings.NewReader("window wait title=Notes --active --json")); err != nil {
			t.Fatal(err)
		}
		info, err := parseExpectedWindow(out.String(), true)
		if err != nil || info.NativeID != "editor" || s.selectedWindow != nil {
			t.Fatalf("unexpected identity %q: %v", out, err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		s, input, mgr, out := newScriptFixture(t)
		editor := []window.Info{{NativeID: "editor", Title: "Editor", Active: true}}
		mgr.Lists = [][]window.Info{nil, editor, editor, editor, nil}
		err := s.run(strings.NewReader("window wait title=Editor --active\nwindow wait title=Editor --until absent\ntype ready"))
		if err != nil || strings.Count(out.String(), "Editor") != 1 || s.selectedWindow != nil || input.Typed() != "ready" {
			t.Fatalf("wait: %v, output %q, typed %q", err, out, input.Typed())
		}
	})
	synctest.Test(t, func(t *testing.T) {
		s, input, _, out := newScriptFixture(t)
		err := s.run(strings.NewReader("window wait --active --timeout 1s\ntype early"))
		if !errors.Is(err, context.DeadlineExceeded) || len(input.Calls) != 0 || out.Len() != 0 {
			t.Fatalf("timeout: %v, output %q, input %v", err, out, input.Calls)
		}
	})
}

func TestScriptWindowFindMatchesStandalone(t *testing.T) {
	s, _, mgr, out := newScriptFixture(t)
	matches := []window.Info{{NativeID: "first", Title: "Editor"}, {NativeID: "second", Title: "Editor"}}
	mgr.Lists = [][]window.Info{matches}
	if err := s.exec(1, []string{"window", "find", "title=Editor", "--json"}); err != nil {
		t.Fatal(err)
	}
	var got []window.Info
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got) != 2 || got[0].NativeID != "first" || got[1].NativeID != "second" {
		t.Fatalf("expected both matching windows, got %s (%v)", out, err)
	}
	out.Reset()
	err := s.exec(1, []string{"window", "find", "--one", "title=Editor"})
	if !errors.Is(err, window.ErrWindowAmbiguous) || out.Len() != 0 || s.selectedWindow != nil {
		t.Fatalf("ambiguous find wrote or selected a window: %v, %q", err, out)
	}
	mgr.Lists = [][]window.Info{matches[:1]}
	if err := s.exec(1, []string{"window", "find", "title=Editor", "--one", "--json"}); err != nil {
		t.Fatal(err)
	}
	var one window.Info
	if err := json.Unmarshal(out.Bytes(), &one); err != nil || one.NativeID != "first" || s.selectedWindow != nil {
		t.Fatalf("unique find returned wrong window or set the selection: %s (%v)", out, err)
	}
}

type changingScriptOutputs struct{ calls int }

func (l *changingScriptOutputs) Close() error { return nil }
func (l *changingScriptOutputs) List(ctx context.Context) ([]output.Info, error) {
	l.calls++
	rows := contextutil.OutputListBuffer[output.Info](ctx)
	if rows == nil {
		return nil, errors.New("missing scoped output buffer")
	}
	rows.Unchanged = l.calls > 2
	if !rows.Unchanged {
		rows.Rows = []output.Info{{Name: fmt.Sprintf("display-%d", l.calls)}}
	}
	return rows.Rows, nil
}

func TestScriptWaitStartup(t *testing.T) {
	scoped := newScriptOpeners(nil, nil)
	const reads = "screen hash\nwait hash 0\nwait match 0,0,2,2=0\nwait change --initial 0\nwait stable --rect=0,0,2,2\nwait settle --rect 0,0,2,2\n"
	if got, _ := classifyScriptStartup([]byte(reads), scoped); got != screenReadScript {
		t.Fatalf("region waits requested startup %v", got)
	}
	for _, selector := range []string{"--active", "--id=12", "--window 'Editor Pane'", "--window-contains=Editor", "--pid 42", "--window --image"} {
		for _, wait := range []string{"screen hash ", "wait stable ", "wait settle ", "wait change --initial 0 "} {
			if got, _ := classifyScriptStartup([]byte(reads+wait+selector), scoped); got != screenReadScript|windowReadScript {
				t.Errorf("%s%s requested startup %v", wait, selector, got)
			}
		}
	}
}

func TestScriptAccessibilityStartup(t *testing.T) {
	scoped := newScriptOpeners(nil, nil)
	for _, tc := range []struct {
		script string
		want   scriptStartup
	}{
		{"a11y find --active --state editable", accessibilityScript | windowReadScript},
		{"a11y find --app Editor --name --active", accessibilityScript},
		{"a11y wait --active --text Ready", accessibilityScript | windowReadScript},
		{"a11y wait --window 'Editor Pane' --text Ready", accessibilityScript | windowReadScript},
		{"a11y action --window-contains=Editor --name Save", accessibilityScript | windowReadScript},
		{"a11y click --name-exact Save", accessibilityScript | windowReadScript},
		{"a11y click --app Editor --name-exact Save", accessibilityScript},
		{"a11y fill --id 12 --name Name value", accessibilityScript | windowReadScript},
		{"a11y fill --pid 12 --name Name -- --active", accessibilityScript},
		{"a11y action --app Test --name --window", accessibilityScript},
		{"a11y wait --app Test --text Ready --timeout 1s\nkey Enter", accessibilityScript | keyboardScript},
		{"a11y wait --app Test --text Ready --timeout 1s\ninfo", generalScript},
	} {
		if got, _ := classifyScriptStartup([]byte(tc.script), scoped); got != tc.want {
			t.Errorf("%q: startup %v, want %v", tc.script, got, tc.want)
		}
	}
}

func TestRunScreenReadsScopeCapabilities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checks.pf")
	pngPath := writeTemplatePNG(t, image.NewGray(image.Rect(0, 0, 2, 2)))
	offline := "screen hash --image '" + pngPath + "'\n"
	live := "find color 000000 --rect 0,0,2,2\nscreen hash\n"
	for _, tc := range []struct {
		script string
		opens  int
	}{
		{offline, 0},
		{"screenshot --rect 0,0,2,2 --out -", 1},
		{offline + "screenshot --out -", 1},
		{offline + live, 1},
		{live + offline, 1},
		{live + "wait stable --rect 0,0,2,2 --stable 2 --poll 1ms\n", 1},
	} {
		if err := os.WriteFile(path, []byte(tc.script), 0600); err != nil {
			t.Fatal(err)
		}
		opens := 0
		cmd := newRootCmd(func(cfg *cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				opens++
				if !slices.Equal(cfg.optional, []perfuncted.Capability{perfuncted.CapabilityScreen}) || len(cfg.required) != 0 {
					t.Fatalf("required %v, optional %v", cfg.required, cfg.optional)
				}
				return pftest.New(&pftest.Screenshotter{Width: 2, Height: 2}, nil, nil, nil), nil
			}
		})
		cmd.SetArgs([]string{"run", path})
		cmd.SetOut(io.Discard)
		if err := cmd.ExecuteContext(t.Context()); err != nil || opens != tc.opens {
			t.Fatalf("script %q opened %d sessions, want %d, error %v", tc.script, opens, tc.opens, err)
		}
	}
}

func TestRunInventoryValidatesBeforeDesktop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inventory.pf")
	for _, tc := range []struct{ line, want string }{
		{"window list --bad", "window list takes no arguments"},
		{"window active --bad", "window active takes no arguments"},
		{"output list --bad", "output list takes no arguments"},
		{"window find", "requires a match spec"},
		{"window select", "requires a match spec"},
		{"window wait --active --until bad", "--until must be present or absent"},
		{"window wait --active --timeout 0", "context deadline exceeded"},
		{"window find\noutput list", "requires a match spec"},
	} {
		if err := os.WriteFile(path, []byte(tc.line), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := newRootCmd(func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return nil, errors.New("unexpected desktop startup")
			}
		})
		cmd.SetArgs([]string{"run", path})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %q", tc.line, err, tc.want)
		}
	}
}

func TestRunMixedScreenReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reads.pf")
	const wait = "a11y wait --app Test --pid 123 --role button --name Save --timeout 1s"
	for _, tc := range []struct {
		script string
		want   []perfuncted.Capability
	}{
		{"screen hash\nwindow list", []perfuncted.Capability{perfuncted.CapabilityScreen, perfuncted.CapabilityWindows}},
		{wait, []perfuncted.Capability{perfuncted.CapabilityAccessibility}},
		{"screen hash\n" + wait, []perfuncted.Capability{perfuncted.CapabilityScreen, perfuncted.CapabilityAccessibility}},
		{"output list\nscreen hash", []perfuncted.Capability{perfuncted.CapabilityScreen, perfuncted.CapabilityOutputs}},
		{"window list\noutput list\nfind color 000000 --rect 0,0,2,2", []perfuncted.Capability{perfuncted.CapabilityScreen, perfuncted.CapabilityWindows, perfuncted.CapabilityOutputs}},
	} {
		if err := os.WriteFile(path, []byte(tc.script), 0600); err != nil {
			t.Fatal(err)
		}
		opens := 0
		cmd := newRootCmd(func(cfg *cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				opens++
				if len(cfg.required) != 0 || !slices.Equal(cfg.optional, tc.want) {
					t.Errorf("%q: required %v, optional %v, want %v", tc.script, cfg.required, cfg.optional, tc.want)
				}
				return perfuncted.NewSessionForTesting(&pftest.Screenshotter{Width: 2, Height: 2}, nil, &pftest.Manager{}, &outputTestLister{}, nil, cliWaitAccessibilityFake{}), nil
			}
		})
		cmd.SetArgs([]string{"run", path})
		cmd.SetOut(io.Discard)
		if err := cmd.ExecuteContext(t.Context()); err != nil || opens != 1 {
			t.Fatalf("%q: opened %d sessions, error %v", tc.script, opens, err)
		}
	}
}

func TestScriptSavedImagesPreserveLiveReadsAndActions(t *testing.T) {
	t.Setenv("DISPLAY", ":1")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	scoped := newScriptOpeners(nil, nil)
	for _, script := range []string{
		"screen hash --image saved.png\nwindow move --id 12 --x 10 --y 20",
		"window list\nscreen hash\nwindow move --id 12 --x 10 --y 20",
		"screenshot --out -\nwindow move --id 12 --x 10 --y 20",
	} {
		if got, _ := classifyScriptStartup([]byte(script), scoped); got != generalScript {
			t.Errorf("%q: unexpected startup %v", script, got)
		}
	}
	for _, script := range []string{
		"window list\nfind text --provider tesseract --rect 0,0,2,2 -- --image",
		"find image --rect 0,0,2,2 -- --image=literal\nwindow list",
		"window list\nscreen hash --image saved.png\nscreen hash",
		"screenshot --active --out -",
		"screenshot --out - --active=true",
		"screenshot --id 12 --out -",
		"screenshot --window-contains=Notes --out -",
		"screenshot --background --pid 42 --out -",
		"window select --active\nscreenshot --background --out -",
	} {
		if got, _ := classifyScriptStartup([]byte(script), scoped); got != screenReadScript|windowReadScript {
			t.Errorf("%q: unexpected startup %v", script, got)
		}
	}
}

func TestRunWindowReadsScopeCapabilities(t *testing.T) {
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	path := filepath.Join(t.TempDir(), "windows.pf")
	png := writeTemplatePNG(t, image.NewGray(image.Rect(0, 0, 2, 2)))
	saved := fmt.Sprintf("screen hash --image %q\nfind color 000000 --rect 0,0,2,2 --image=%q\n", png, png)
	const reads = "window list\nwindow active --json\nwindow find --active\nwindow wait --active\nwindow select --active\n"
	for _, script := range []string{reads, "\ufeff" + reads, reads + "output list\n", "output list --json\n" + reads + "output list\n",
		saved + reads, reads + saved, reads + saved + "output list\n", fmt.Sprintf("screen hash --image=%q\n", png) + reads} {
		if err := os.WriteFile(path, []byte(script), 0600); err != nil {
			t.Fatal(err)
		}
		var requested []perfuncted.Capability
		cmd := newRootCmd(func(cfg *cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				requested = cfg.optional
				manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "editor", Active: true}}}}
				return pftest.NewWithOutputs(nil, nil, manager, &outputTestLister{}, nil), nil
			}
		})
		cmd.SetArgs([]string{"run", path})
		cmd.SetOut(io.Discard)
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		want := []perfuncted.Capability{perfuncted.CapabilityWindows}
		if strings.Contains(script, "output list") {
			want = append(want, perfuncted.CapabilityOutputs)
		}
		if !slices.Equal(requested, want) {
			t.Fatalf("script %q requested %v, want %v", script, requested, want)
		}
	}
}

func TestRemoteDesktopScriptScope(t *testing.T) {
	const inventory = "window list --json\noutput list --json\n"
	for _, tc := range []struct {
		name, script string
		optional     []perfuncted.Capability
	}{
		{"inventory", inventory, []perfuncted.Capability{perfuncted.CapabilityWindows, perfuncted.CapabilityOutputs}},
		{"mixed with input", inventory + "move --x 10 --y 20\n", []perfuncted.Capability{
			perfuncted.CapabilityScreen, perfuncted.CapabilityInput, perfuncted.CapabilityWindows,
			perfuncted.CapabilityOutputs, perfuncted.CapabilityClipboard, perfuncted.CapabilityAccessibility,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "script.pf")
			if err := os.WriteFile(path, []byte(tc.script), 0600); err != nil {
				t.Fatal(err)
			}
			var requested []perfuncted.Capability
			cmd := newRootCmd(func(cfg *cliConfig) sessionOpener {
				requested = cfg.optional
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.NewWithOutputs(nil, &pftest.Inputter{}, &pftest.Manager{}, &outputTestLister{}, nil), nil
				}
			})
			cmd.SetArgs([]string{"--input-backend", "remote-desktop", "run", path})
			cmd.SetOut(io.Discard)
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(requested, tc.optional) {
				t.Fatalf("requested %v, want %v", requested, tc.optional)
			}
		})
	}
}

func TestScriptOutputJSONUsesScopedSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outputs.pf")
	if err := os.WriteFile(path, []byte("output list\noutput list --json\noutput list\n"), 0600); err != nil {
		t.Fatal(err)
	}
	unexpected := func(context.Context) (*perfuncted.Session, error) {
		return nil, errors.New("opened unrelated capabilities")
	}
	scoped := newScriptOpeners(func(cfg *cliConfig) sessionOpener {
		if !slices.Equal(cfg.optional, []perfuncted.Capability{perfuncted.CapabilityOutputs}) {
			return unexpected
		}
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.NewWithOutputs(nil, nil, nil, &changingScriptOutputs{}, nil), nil
		}
	}, &cliConfig{})
	var out bytes.Buffer
	if err := runScript(t.Context(), path, nil, &out, unexpected, &cliConfig{}, "", false, scoped); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "display-1\t") || !json.Valid([]byte(lines[1])) ||
		!strings.Contains(lines[1], "display-2") || !strings.HasPrefix(lines[2], "display-2\t") {
		t.Fatalf("stale or incorrectly formatted inventory: %q", out.String())
	}
}

func TestScriptInventoryJSON(t *testing.T) {
	s, _, mgr, out := newScriptFixture(t)
	mgr.Lists = [][]window.Info{{
		{NativeID: "saved", Title: "Notes"},
		{NativeID: "focus", Title: "Line\nTwo", Active: true, X: -120, W: 100},
	}}
	err := s.run(strings.NewReader("window select title=Notes\nwindow list --json\nwindow list --json --active\nwindow active --json\noutput list --json\n"))
	if err != nil {
		t.Fatal(err)
	}
	var all, focused []window.Info
	var active window.Info
	var outputs []output.Info
	for _, dst := range []any{&all, &focused, &active, &outputs} {
		if err := json.Unmarshal(out.Next(bytes.IndexByte(out.Bytes(), '\n')+1), dst); err != nil {
			t.Fatal(err)
		}
	}
	if len(all) != 2 || len(focused) != 1 || focused[0] != active || active.NativeID != "focus" || active.Title != "Line\nTwo" || active.X != -120 {
		t.Fatalf("windows=%+v focused=%+v active=%+v", all, focused, active)
	}
	if len(outputs) != 1 || outputs[0].Geometry.X != -200 || out.Len() != 0 || s.selectedWindow.ID().String() != "saved" {
		t.Fatalf("outputs=%+v trailing=%q selection=%v", outputs, out, s.selectedWindow)
	}
}

func TestInventoryJSONReturnsArrays(t *testing.T) {
	var out bytes.Buffer
	if err := writeOutputList(&out, "json", nil); err != nil || out.String() != "[]\n" {
		t.Fatalf("empty output inventory = %q, %v", &out, err)
	}
	out.Reset()
	infos := []output.Info{{Name: "one\n\""}, {Name: "two"}}
	if err := writeOutputList(&out, "json", infos); err != nil {
		t.Fatal(err)
	}
	var got []output.Info
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || !reflect.DeepEqual(got, infos) {
		t.Fatalf("inventory = %s, %v", &out, err)
	}
}

func TestScriptRunnerExercisesWindowInputScreenAndOutput(t *testing.T) {
	s, inp, mgr, out := newScriptFixture(t)
	destination := filepath.Join(t.TempDir(), "screenshot.png")
	script := strings.Join([]string{
		"# comments and blank lines must be ignored",
		"",
		"key 'hello world'",
		"type 'literal {enter}'",
		"cursor",
		"window list",
		"window active",
		"window find title=Editor",
		"window select title=Editor",
		"window activate",
		"window move --window-contains Editor --x 12 --y 34",
		"window resize --window-contains Editor --w 120 --h 80",
		"window minimize --window-contains Editor",
		"window maximize --window-contains Editor",
		"window fullscreen --window-contains Editor",
		"window unfullscreen --window-contains Editor",
		"window restore --window-contains Editor",
		"screen hash --rect 0,0,3,3",
		"screenshot --rect 0,0,3,3 --out '" + destination + "'",
		"output list",
	}, "\n")
	if err := s.run(strings.NewReader(script)); err != nil {
		t.Fatalf("script returned %v; output=%q", err, out.String())
	}
	if len(inp.Calls) != 2 || inp.Calls[0] != "type:hello world" || inp.Calls[1] != "type-literal:literal {enter}" {
		t.Fatalf("typed input not preserved: %v", inp.Calls)
	}
	if len(mgr.Activated) != 1 || mgr.Activated[0] != "win" {
		t.Fatalf("window action did not activate selected ID: %v", mgr.Activated)
	}
	if _, err := os.Stat(destination); err != nil {
		t.Fatalf("capture file absent: %v", err)
	}
	text := out.String()
	for _, want := range []string{"0,0", "Editor", "eDP-1", "2/1"} {
		if !strings.Contains(text, want) {
			t.Fatalf("script output missing %q in %q", want, text)
		}
	}
}

func TestScriptReselectionFailureIdentifiesSourceLine(t *testing.T) {
	s, inp, mgr, out := newScriptFixture(t)
	mgr.Lists = append(mgr.Lists, nil)
	script := "window select title=Editor\n# check again\n\nwindow select title=Editor\ntype unexpected\n"
	err := s.run(strings.NewReader(script))
	if !errors.Is(err, window.ErrWindowNotFound) || !strings.HasPrefix(err.Error(), "script line 4: ") {
		t.Fatalf("second selection failure = %v", err)
	}
	if len(inp.Calls) != 0 || out.Len() != 0 {
		t.Fatalf("failed selection produced input %v or output %q", inp.Calls, out.String())
	}
}

func TestScriptRunnerErrorsStopBeforeSideEffects(t *testing.T) {
	cases := []struct {
		name    string
		script  string
		message string
	}{
		{"unclosed quote", "key 'oops", "unterminated quote"},
		{"escape at end", "key foo\\", "trailing escape"},
		{"unknown group", "evil command", "unknown command"},
		{"missing input", "input", "unknown command"},
		{"unknown input", "input execute", "unknown command"},
		{"missing window", "window", "missing window"},
		{"unknown window", "window execute", "unsupported window"},
		{"missing target", "window maximize", "requires a window selector"},
		{"bad move", "window move --window-contains Editor --x nan", "invalid syntax"},
		{"bad resize", "window resize --window-contains Editor --w nan", "invalid syntax"},
		{"bad geometry", "screen hash --rect not-a-rectangle", "must be"},
		{"missing rect", "screen hash --rect", "requires a value"},
		{"missing output", "output hash", "unsupported output"},
		{"invalid selection", "window select 'title=['", "not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, inp, _, _ := newScriptFixture(t)
			err := s.run(strings.NewReader(tc.script + "\n"))
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.message)) {
				t.Fatalf("script %q returned %v, want %q", tc.script, err, tc.message)
			}
			if !strings.HasPrefix(err.Error(), "script line 1: ") || strings.Count(err.Error(), "script line ") != 1 {
				t.Fatalf("expected one source line in %v", err)
			}
			if len(inp.Calls) > 0 {
				t.Fatalf("invalid script emitted input: %v", inp.Calls)
			}
		})
	}
}

func TestScriptRunnerStoppedOnCanceledContext(t *testing.T) {
	s, inp, _, _ := newScriptFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.ctx = ctx
	if err := s.run(strings.NewReader("key forbidden")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled script: %v", err)
	}
	if len(inp.Calls) > 0 {
		t.Fatal("canceled script emitted input")
	}
}

type scriptMoveRecorder struct {
	pftest.Manager
	moves []image.Point
}

func (m *scriptMoveRecorder) MoveByID(_ context.Context, _ string, x, y int) error {
	m.moves = append(m.moves, image.Pt(x, y))
	return nil
}

func TestScriptWindowMovePreservesOmittedAxes(t *testing.T) {
	for _, tc := range []struct {
		args string
		want image.Point
	}{
		{"--x 80", image.Pt(80, 40)},
		{"--y 90", image.Pt(30, 90)},
		{"--x 0 --y 0", image.Point{}},
		{"--x 010 --y -008", image.Pt(10, -8)},
	} {
		t.Run(tc.args, func(t *testing.T) {
			manager := &scriptMoveRecorder{}
			manager.Lists = [][]window.Info{{{NativeID: "win", Title: "Editor", X: 30, Y: 40, W: 200, H: 100}}}
			session := pftest.New(nil, nil, manager, nil)
			defer session.Close()
			runner := &scriptRunner{ctx: t.Context(), pf: session, out: io.Discard}
			if err := runner.run(strings.NewReader("window select title=Editor\nwindow move " + tc.args + "\n")); err != nil {
				t.Fatal(err)
			}
			if len(manager.moves) != 1 || manager.moves[0] != tc.want {
				t.Fatalf("moves = %v, want one move to %v", manager.moves, tc.want)
			}
		})
	}
}

func TestScriptWindowMoveRequiresEvidenceForOmittedAxes(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		info       window.Info
		want       image.Point
		fail       bool
	}{
		{"unknown x", "--y 23", window.Info{}, image.Point{}, true},
		{"unknown y", "--x 23", window.Info{}, image.Point{}, true},
		{"explicit both with no geometry", "--x 12 --y 23", window.Info{}, image.Pt(12, 23), false},
		{"genuine zero x", "--y 23", window.Info{W: 200, H: 100, Y: 10}, image.Pt(0, 23), false},
		{"genuine zero y", "--x 23", window.Info{W: 200, H: 100, X: 10}, image.Pt(23, 0), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.info.NativeID, tc.info.Title = "win", "Editor"
			manager := &scriptMoveRecorder{}
			manager.Lists = [][]window.Info{{tc.info}}
			session := pftest.New(nil, nil, manager, nil)
			defer session.Close()
			runner := &scriptRunner{ctx: t.Context(), pf: session, out: io.Discard}
			err := runner.run(strings.NewReader("window select title=Editor\nwindow move " + tc.args + "\n"))
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), "specify both --x and --y") || len(manager.moves) != 0 {
					t.Fatalf("err=%v moves=%v", err, manager.moves)
				}
			} else if err != nil || len(manager.moves) != 1 || manager.moves[0] != tc.want {
				t.Fatalf("err=%v moves=%v want=%v", err, manager.moves, tc.want)
			}
		})
	}
}

func TestScriptRunnerValidatesMoveResizeOptions(t *testing.T) {
	for _, args := range [][]string{{"--window-contains"}, {"--x"}, {"--y"}, {"--x", "x"}, {"--y", "x"}, {"--x", "0x10"}, {"--y", "10x"}} {
		if _, _, _, err := parseWindowGeometryArgs(args, "--x", "--y"); err == nil {
			t.Fatalf("accepted invalid move args %v", args)
		}
	}
	for _, args := range [][]string{{"--window-contains"}, {"--w"}, {"--h"}, {"--w", "x"}, {"--h", "x"}, {"--w", "0o10"}} {
		if _, _, _, err := parseWindowGeometryArgs(args, "--w", "--h"); err == nil {
			t.Fatalf("accepted invalid resize args %v", args)
		}
	}
	title, x, y, err := parseWindowGeometryArgs([]string{"--window-contains", "Editor", "--x", "-30", "--y", "22"}, "--x", "--y")
	if err != nil || title.title != "Editor" || !x.set || !y.set || x.value != -30 || y.value != 22 {
		t.Fatalf("move options parsed incorrectly for %+v: %v", title, err)
	}
	title, w, h, err := parseWindowGeometryArgs([]string{"--window", "Editor", "--w", "010", "--h", "008"}, "--w", "--h")
	if err != nil || title.title != "Editor" || !w.set || !h.set || w.value != 10 || h.value != 8 {
		t.Fatalf("resize options parsed incorrectly for %+v: %v", title, err)
	}
	_, x, y, err = parseWindowGeometryArgs([]string{"--x", "55", "--x=0"}, "--x", "--y")
	if err != nil || !x.set || x.value != 0 || y.set {
		t.Fatalf("partial move --x=0 parsed as %+v, %+v, %v", x, y, err)
	}
}

func TestScriptRunnerScreenCaptureFallbackAndInputStdin(t *testing.T) {
	s, inp, _, _ := newScriptFixture(t)
	if err := s.exec(1, []string{"key", "--stdin"}); err != nil {
		t.Fatal(err)
	}
	if len(inp.Calls) != 1 || inp.Calls[0] != "type:stdin payload" {
		t.Fatalf("stdin mismatch: %v", inp.Calls)
	}
	if err := s.exec(2, []string{"screenshot", "--rect", "0,0,2,2", "--out"}); err == nil {
		t.Fatal("screenshot without out path was accepted")
	}
	if err := s.exec(3, []string{"type", "a", "b"}); err == nil || !strings.Contains(err.Error(), "exactly one text argument or --stdin") {
		t.Fatalf("multiple arguments missing usage hint: %v", err)
	}
	if err := s.exec(4, []string{"type", "z"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.pf.Screen().WithContext(context.Background()).Resolution(); err != nil {
		t.Fatal(err)
	}
	_, err := s.pf.Screen().WithContext(context.Background()).Grab(image.Rect(0, 0, 1, 1))
	if err != nil {
		t.Fatal(err)
	}
}

type scriptBrokenWriter struct{}

func (scriptBrokenWriter) Write([]byte) (int, error) {
	return 0, errors.New("synthetic output failure")
}

func TestScriptReadCommandsRejectTrailingArgumentsBeforeDesktopAccess(t *testing.T) {
	for _, tc := range []struct {
		tokens  []string
		command string
	}{
		{[]string{"output", "list", "--output", "json"}, "output list"},
		{[]string{"window", "list", "--output", "plain"}, "window list"},
		{[]string{"window", "active", "unexpected"}, "window active"},
		{[]string{"info", "--output", "json"}, "info"},
	} {
		t.Run(strings.Join(tc.tokens, " "), func(t *testing.T) {
			var out bytes.Buffer
			// No session is present, so even a desktop read would fail this test.
			runner := scriptRunner{ctx: context.Background(), out: &out}
			err := runner.exec(7, tc.tokens)
			want := "script line 7: " + tc.command + " takes no arguments"
			if err == nil || err.Error() != want || out.Len() != 0 {
				t.Fatalf("err=%v, want %q; output=%q", err, want, out.String())
			}
		})
	}
}

func TestScriptRunnerFailClosedCommandAndOutputBoundaries(t *testing.T) {
	s, inp, _, output := newScriptFixture(t)
	for _, tc := range []struct{ script, want string }{
		{"window select", "requires a match spec"},
		{"window move --window-contains", "requires a value"},
		{"window move --x", "requires a value"},
		{"window move --y", "requires a value"},
		{"window resize --window-contains", "requires a value"},
		{"window resize --w", "requires a value"},
		{"window resize --h", "requires a value"},
		{"window resize --w 10", "requires --w and --h"},
		{"window move --window Editor", "requires --x or --y"},
		{"window move --x keep --y 10", "invalid syntax"},
		{"screenshot --rect", "requires a value"},
		{"screenshot --out", "requires a value"},
		{"screenshot --out --active", "requires a value"},
		{"screen hash --rect", "requires a value"},
		{"screen unknown", "unsupported screen"},
		{"type", "requires exactly one"},
		{"output unknown", "unsupported output"},
		{"window move --window-contains Missing --x 1 --y 2", "not found"},
		{"window resize --window-contains Missing --w 1 --h 2", "not found"},
	} {
		if err := s.run(strings.NewReader(tc.script + "\n")); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("invalid command %q returned %v (want %q)", tc.script, err, tc.want)
		}
	}
	if len(inp.Calls) != 0 {
		t.Fatalf("invalid script produced input events: %v", inp.Calls)
	}
	if err := s.runWindowAction("invalid", nil); err == nil || !strings.Contains(err.Error(), "unknown window action") {
		t.Fatalf("unknown action accepted: %v", err)
	}
	if err := s.execWindow(1, []string{"activate"}); err == nil || !strings.Contains(err.Error(), "requires a window selector") {
		t.Fatalf("unselected window action accepted: %v", err)
	}
	if err := s.run(strings.NewReader("type ''\n")); err != nil {
		t.Fatalf("empty literal should be passed through: %v", err)
	}
	if len(inp.Calls) != 1 || inp.Calls[0] != "type-literal:" {
		t.Fatalf("empty literal mutated: %v", inp.Calls)
	}
	output.Reset()
	if err := s.execInfo(nil); err != nil || !strings.Contains(output.String(), "capabilities") {
		t.Fatalf("script info report invalid: %v %q", err, output.String())
	}
}

func TestScriptRunnerScannerFailureAndAdversarialStreams(t *testing.T) {
	s, inp, _, _ := newScriptFixture(t)
	if err := s.run(strings.NewReader(strings.Repeat("a", 128*1024))); err == nil || !strings.Contains(err.Error(), "token too long") {
		t.Fatalf("oversized script line accepted: %v", err)
	}
	if len(inp.Calls) != 0 {
		t.Fatal("scanner failure produced input events")
	}
	failure := errors.New("synthetic stdin failure")
	s.in = scriptFailingSourceReader{failure: failure}
	if err := s.exec(1, []string{"key", "--stdin"}); !errors.Is(err, failure) || err.Error() != "script line 1: key: synthetic stdin failure" {
		t.Fatalf("misreported stdin failure: %v", err)
	}
	s.out = scriptBrokenWriter{}
	if err := s.exec(2, []string{"cursor"}); err == nil || !strings.Contains(err.Error(), "synthetic output failure") {
		t.Fatalf("script location writer failure lost: %v", err)
	}
	if err := s.execOutput([]string{"list"}); err == nil || !strings.Contains(err.Error(), "synthetic output failure") {
		t.Fatalf("output-list writer failure lost: %v", err)
	}
	if err := s.execWindow(4, []string{"active"}); err == nil || !strings.Contains(err.Error(), "synthetic output failure") {
		t.Fatalf("active-title writer failure lost: %v", err)
	}
	s.ctx = context.Background()
	s.out = io.Discard
	if err := s.exec(5, []string{"type", "from script"}); err != nil {
		t.Fatal(err)
	}
	if len(inp.Calls) != 1 || inp.Calls[0] != "type-literal:from script" {
		t.Fatalf("script recovery failed: %v", inp.Calls)
	}
}

type scriptFailingSourceReader struct{ failure error }

func (r scriptFailingSourceReader) Read([]byte) (int, error) { return 0, r.failure }

// The script parser must propagate a real reader failure instead of treating
// it like a clean EOF or silently accepting an incomplete instruction.
func TestScriptRunPropagatesSourceReadFailure(t *testing.T) {
	failure := errors.New("synthetic script transport failed")
	runner := &scriptRunner{ctx: context.Background(), out: io.Discard}
	if err := runner.run(scriptFailingSourceReader{failure: failure}); !errors.Is(err, failure) {
		t.Fatalf("source failure lost: %v", err)
	}
}

// Multiword typing is a single literal input operation, and malformed grab
// coordinates are rejected before any capture destination can be created.
func TestScriptRunnerMultiwordInputAndInvalidGrabPath(t *testing.T) {
	runner, backend, _, _ := newScriptFixture(t)
	if err := runner.run(strings.NewReader("key \"alpha beta gamma\"\n")); err != nil {
		t.Fatal(err)
	}
	if len(backend.Calls) != 1 || backend.Calls[0] != "type:alpha beta gamma" {
		t.Fatalf("input tokens were not joined: %v", backend.Calls)
	}
	if err := runner.execScopedCommand([]string{"screen", "grab", "--rect", "invalid", "--out", t.TempDir() + "/must-not-exist.png"}); err == nil {
		t.Fatal("invalid grab bounds accepted")
	}
}

// Once a window has been selected, a stale target must not report a successful
// close when the compositor refuses the command.
func TestScriptSelectedWindowClosePropagatesRejection(t *testing.T) {
	runner, _, manager, _ := newScriptFixture(t)
	selected, err := findWindowByTitle(context.Background(), runner.pf.Windows(), "Editor")
	if err != nil {
		t.Fatal(err)
	}
	runner.selectedWindow = selected
	failure := errors.New("synthetic compositor rejected close")
	manager.Err = failure
	if err := runner.runWindowAction("close", selected); !errors.Is(err, failure) {
		t.Fatalf("rejected window close returned %v", err)
	}
}

type workflowTestInput struct {
	pftest.Inputter
	entered chan string
	proceed chan struct{}
	cleaned chan struct{}
}

func (i *workflowTestInput) Type(ctx context.Context, text string) error {
	i.entered <- text
	if text != "first" {
		return nil
	}
	defer close(i.cleaned)
	select {
	case <-i.proceed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func workflowReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("workflow test timed out")
		var zero T
		return zero
	}
}

func workflowAwaitState(t *testing.T, w *workflow.Lifecycle, want workflow.State) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		_, state, changed := w.Snapshot()
		if state == want {
			return
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("state %s, want %s", state, want)
		}
	}
}

func TestWorkflowRunnerLifecycle(t *testing.T) {
	for _, mode := range []string{"resume", "stop-paused", "stop-in-flight", "parent-cancel", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := workflow.New(parent, "")
			defer w.Stop()
			inp := &workflowTestInput{entered: make(chan string, 3), proceed: make(chan struct{}), cleaned: make(chan struct{})}
			session := pftest.New(&pftest.Screenshotter{}, inp, &pftest.Manager{}, nil)
			defer session.Close()
			runner := &scriptRunner{ctx: parent, lifecycle: w, out: io.Discard, pf: session}
			done := make(chan error, 1)
			go func() { done <- runner.run(strings.NewReader("key first\nkey second\n")) }()
			if got := workflowReceive(t, inp.entered); got != "first" {
				t.Fatal(got)
			}
			id, state, _ := w.Snapshot()
			if id == "" || state != workflow.Running {
				t.Fatalf("initial identity/state: %q %s", id, state)
			}
			switch mode {
			case "resume", "stop-paused":
				if !w.Pause() {
					t.Fatal("pause refused")
				}
				workflowAwaitState(t, w, workflow.Pausing)
				close(inp.proceed)
				workflowAwaitState(t, w, workflow.Paused)
				select {
				case got := <-inp.entered:
					t.Fatalf("dispatch while paused: %s", got)
				default:
				}
				if mode == "resume" {
					if !w.Resume() {
						t.Fatal("resume refused")
					}
				} else if !w.Stop() {
					t.Fatal("stop refused")
				}
			case "stop-in-flight":
				if !w.Stop() {
					t.Fatal("stop refused")
				}
			case "parent-cancel":
				cancel()
			case "legacy":
				close(inp.proceed)
			}
			err := workflowReceive(t, done)
			workflowReceive(t, inp.cleaned)
			want := workflow.Stopped
			if mode == "legacy" || mode == "resume" {
				want = workflow.Completed
				if err != nil {
					t.Fatal(err)
				}
				if got := workflowReceive(t, inp.entered); got != "second" {
					t.Fatal(got)
				}
			} else if !errors.Is(err, context.Canceled) {
				t.Fatalf("want cancellation, got %v", err)
			}
			gotID, gotState, _ := w.Snapshot()
			if gotID != id || gotState != want {
				t.Fatalf("final identity/state: %q %s", gotID, gotState)
			}
			if w.Resume() || w.Pause() || w.Stop() {
				t.Fatal("terminal state accepted control")
			}
			select {
			case got := <-inp.entered:
				t.Fatalf("unexpected dispatch: %s", got)
			default:
			}
		})
	}
}

func TestWorkflowFailureAndIdentity(t *testing.T) {
	w := workflow.New(context.Background(), "")
	other := workflow.New(context.Background(), "")
	defer other.Stop()
	if w.ID() == other.ID() {
		t.Fatal("duplicate run identity")
	}
	runner := &scriptRunner{lifecycle: w}
	if err := runner.run(strings.NewReader("unknown\n")); err == nil {
		t.Fatal("expected script error")
	}
	workflowAwaitState(t, w, workflow.Failed)
}

func TestWorkflowCommandLocalCancellationFails(t *testing.T) {
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(err.Error(), func(t *testing.T) {
			w := workflow.New(context.Background(), "")
			if got := w.Finish(err); !errors.Is(got, err) {
				t.Fatalf("finish returned %v, want %v", got, err)
			}
			workflowAwaitState(t, w, workflow.Failed)
		})
	}
}

func TestScriptLiteralWindowFlagPrefixIsData(t *testing.T) {
	runner, input, _, _ := newScriptFixture(t)
	if err := runner.run(strings.NewReader("type -- '--window-example'\n")); err != nil {
		t.Fatal(err)
	}
	if len(input.Calls) != 1 || input.Calls[0] != "type-literal:--window-example" {
		t.Fatalf("literal changed: %v", input.Calls)
	}
	if err := runner.run(strings.NewReader("type 'text' --window 'Editor'\n")); err == nil {
		t.Fatal("unsupported workflow targeting accepted")
	}
	if len(input.Calls) != 1 {
		t.Fatal("unsupported workflow targeting dispatched")
	}
}

func TestScriptLiteralStdinFlagDoesNotConsumeCommands(t *testing.T) {
	for _, controlled := range []bool{false, true} {
		t.Run(fmt.Sprint(controlled), func(t *testing.T) {
			s, inp, _, _ := newScriptFixture(t)
			s.externalLifecycle = controlled
			s.scriptFromStdin = !controlled
			err := s.run(strings.NewReader("type -- '--stdin'\nkey -- '--stdin'\ntype -- '--'\ntype 'next command'\n"))
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"type-literal:--stdin", "type:--stdin", "type-literal:--", "type-literal:next command"}
			if !reflect.DeepEqual(inp.Calls, want) {
				t.Fatalf("calls=%v want=%v", inp.Calls, want)
			}
		})
	}
}

func TestOutputFormatBelongsToItsCommand(t *testing.T) {
	open := func(context.Context) (*perfuncted.Session, error) {
		return pftest.NewWithOutputs(nil, nil, nil, &outputTestLister{outs: []output.Info{{Name: "display"}}}, nil), nil
	}
	jsonCommand := outputCmd(open)
	plainCommand := outputCmd(open)
	var jsonOutput, plainOutput bytes.Buffer
	jsonCommand.SetOut(&jsonOutput)
	plainCommand.SetOut(&plainOutput)
	jsonCommand.SetArgs([]string{"list", "--json"})
	plainCommand.SetArgs([]string{"list"})
	if err := jsonCommand.Execute(); err != nil {
		t.Fatal(err)
	}
	if err := plainCommand.Execute(); err != nil {
		t.Fatal(err)
	}
	var inventory []output.Info
	if err := json.Unmarshal(jsonOutput.Bytes(), &inventory); err != nil || len(inventory) != 1 || inventory[0].Name != "display" || !strings.HasPrefix(plainOutput.String(), "display\t") {
		t.Fatalf("json output = %q, plain output = %q", &jsonOutput, &plainOutput)
	}
}

func TestOutputInvalidFormatDoesNotOpenSession(t *testing.T) {
	cmd := outputCmd(func(context.Context) (*perfuncted.Session, error) {
		t.Fatal("invalid format reached the desktop")
		return nil, nil
	})
	cmd.SetArgs([]string{"list", "--output", "csv"})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown flag: --output") {
		t.Fatalf("invalid output format returned %v", err)
	}
}

type failingScriptCleanup struct {
	pftest.Inputter
	closeErr error
}

func (i *failingScriptCleanup) Close() error { return i.closeErr }

func TestRunScriptReportsSessionCleanupFailure(t *testing.T) {
	closeErr := errors.New("synthetic input cleanup failure")
	inputter := &failingScriptCleanup{closeErr: closeErr}
	cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(nil, inputter, nil, nil), nil
	}, nil)
	cmd.SetIn(strings.NewReader("type text\n"))
	cmd.SetArgs([]string{"-"})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	if err := cmd.Execute(); !errors.Is(err, closeErr) {
		t.Fatalf("run error = %v, want input cleanup failure", err)
	}
	if len(inputter.Calls) != 1 || inputter.Calls[0] != "type-literal:text" {
		t.Fatalf("script calls = %v, want one successful dispatch", inputter.Calls)
	}
}

func TestRunPreservesEscapedTrailingWhitespace(t *testing.T) {
	for _, ending := range []string{"\n", "\r\n", ""} {
		runner, keyboard, _, _ := newScriptFixture(t)
		err := runner.run(strings.NewReader("type hello\\ " + ending))
		if err != nil || !reflect.DeepEqual(keyboard.Calls, []string{"type-literal:hello "}) {
			t.Errorf("line ending %q: calls=%q, err=%v", ending, keyboard.Calls, err)
		}
	}
}

func TestScriptWindowRejectsExplicitEmptyOrConflictingTitle(t *testing.T) {
	for _, action := range []string{`window select ""`, `window activate ""`, `window move --window-contains "" --x 3`,
		`window resize "" --w 10 --h 20`, `window move First --window-contains Editor --x 3`,
		`window resize --window-contains First --window-contains Editor --w 10 --h 20`} {
		t.Run(action, func(t *testing.T) {
			runner, _, manager, _ := newScriptFixture(t)
			err := runner.run(strings.NewReader("window select title=Editor\n" + action))
			if err == nil || len(manager.Activated) != 0 {
				t.Fatalf("invalid selector: activated=%v, err=%v", manager.Activated, err)
			}
		})
	}
}

func TestScriptScreenGrabWritesPNGToStdout(t *testing.T) {
	t.Chdir(t.TempDir())
	runner, _, _, output := newScriptFixture(t)
	if err := runner.run(strings.NewReader("screenshot --rect 0,0,2,3 --out -")); err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(output.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds() != image.Rect(0, 0, 2, 3) {
		t.Fatal(img.Bounds())
	}
	if _, err := os.Stat("-"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected file output: %v", err)
	}
}

func TestRunRejectsExplicitEmptyWorkflowIDBeforeStartup(t *testing.T) {
	opened := false
	cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
		opened = true
		return nil, errors.New("unexpected desktop startup")
	}, nil)
	cmd.SetArgs([]string{"-", "--workflow-id="})
	cmd.SetIn(strings.NewReader(""))
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.Execute(); err == nil || opened {
		t.Fatalf("empty workflow ID: opened=%t, err=%v", opened, err)
	}
}

func TestRunCheck(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "script.pf")
	output := filepath.Join(dir, "capture.png")
	check := func(script string, args ...string) error {
		t.Helper()
		if err := os.WriteFile(file, []byte(script), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
			t.Fatal("opened a desktop session while checking")
			return nil, nil
		}, nil)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs(append([]string{"--check", file}, args...))
		cmd.SetOut(io.Discard)
		return cmd.ExecuteContext(t.Context())
	}
	script := `find image 'missing template.png' alternative.png --rect 0,0,32,32 --until present
screen hash --image 'missing source.png' --rect 0,0,2,2
screen hash --image='missing=source file.png' --rect=0,0,2,2
find color ef1234 --rect 0,0,8,8 --until absent --timeout 1s
find image 'missing template.png' --image 'missing capture.png' --rect 0,0,32,32
find text 'Ready for review' --provider tesseract --rect 0,0,400,200 --until present
find text 'Ready for review' --provider tesseract --rect 0,0,400,200
find text "Ready for review" --rect 0,0,400,200
find text --extract --provider tesseract --rect 0,0,400,200
find text 'Ready for review' --provider tesseract --image missing.png --rect 0,0,400,200 --json
find text --extract --provider tesseract --image missing.png
wait change --capture-initial --rect 0,0,8,8
wait change
wait change --initial 0x12345678 --id 17
wait match 0,0,8,8=0x12345678 8,0,16,8=0 --poll 20ms --timeout 1s
wait hash 0x12345678 --rect 0,0,8,8 --poll 20ms --timeout 1s
wait stable --id 17 --stable 3 --poll 20ms --timeout 1s
wait settle --active --stable 2 --poll 34ms --timeout 3s
a11y wait --app 'Test App' --role button --name Save --until enabled --timeout 1s
a11y wait --window Editor --text Ready
a11y wait --app Test --role button --name Save --until enabled
window wait title=Missing --active
window select --active
window activate
window move --x 10
window resize --w 200 --h 200
window list
window active
window list --active --json
window active --json
output list --json
window find --active
cursor
move --x 2 --y 3
click --x 4 --y 5
drag --x1 3 --y1 4 --x2 5 --y2 6
scroll down --clicks 559240
paste --terminal text
key {enter}
screen hash
screen hash --active
screen hash --window 'Notes File'
a11y action --app Test --role button --name Save --expect-text Saved
a11y fill '' --app Test --role text --name Field
output list
info
screenshot --out ` + output + `
screenshot --background --out ` + output + `
screenshot --background --active --out ` + output + `
screenshot --background --window 'Notes File' --out ` + output + `
type --stdin
`
	if err := check(script); err != nil {
		t.Fatal(err)
	}
	if err := check("a11y fill --stdin --app Test --name Field --verify\n"); err != nil {
		t.Fatal(err)
	}
	const launch = "launch --activate -- nonexistent-fixture --app-option\n"
	if err := check(launch + "a11y click --name Save\nwindow activate\n"); err != nil {
		t.Fatal(err)
	}
	if err := check("a11y click --name-exact Save\n"); err != nil {
		t.Fatal(err)
	}
	if err := check(launch, "--workflow-id", "controlled"); err == nil || !strings.Contains(err.Error(), "launch cannot be used with --workflow-id") {
		t.Fatalf("managed launch check: %v", err)
	}
	if err := check("launch --x 10 -- nonexistent-fixture\n"); err == nil || !strings.Contains(err.Error(), "requires both --x and --y") {
		t.Fatalf("invalid launch geometry check: %v", err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("screenshot output: %v", err)
	}
	for _, line := range []string{
		"find image --help", "window wait -h", "window select --help", "window find --help",
		"a11y wait --help", "a11y action --role button", "a11y raw action", "a11y wait --app Test --until enabled --timeout 0s",
		"a11y click --name Save", "a11y click --allow-sensitive --name-exact Save",
		"a11y fill --app Test --name Field --stdin", "a11y fill --app Test --name Field",
		"a11y wait --app Test --until absent --visible-only --timeout 1s",
		"find image missing.png", "find image --rect 0,0,2,2", "find image file --rect 0,0,2,2 --until bad",
		"find image file --rect 0,0,2,2 --all", "find image file --image other.png --rect 0,0,0,2", "find image file --rect 0,0,2,2 --timeout bad",
		"find image file --image other.png --until present", "find image file --image -", "find image file --image=",
		"find text Ready --provider tesseract",
		"find text --extract --provider tesseract --rect 0,0,400,200 --until present",
		"find color ef1234 --rect 0,0,8,8 --until unknown",
		"find color ef1234 --rect 0,0,8,8 --timeout 1s",
		"find color ef1234 --until absent",
		"find color ef1234 --image -",
		"find color ef1234 --image saved.png --until absent",
		"find text Ready --provider tesseract --image capture.png --until present",
		"find text --extract --provider tesseract --image -",
		"find text --extract --provider tesseract --image=",
		"find text Ready --provider tesseract --image capture.png --rect 0,0,400,0",
		"find text --extract --provider tesseract --image capture.png --match normalize",
		"find text Ready --provider tesseract --rect 0,0,400,200 --until bad",
		"find text Ready --provider tesseract --rect 0,0,400,200 --until present --match bogus",
		"find text 'Not  ready' --provider tesseract --rect 0,0,400,200 --until present",
		"wait change --capture-initial=false", "wait change --initial 0 --capture-initial", "wait change --initial invalid",
		"wait change --capture-initial --id 17 --rect 0,0,8,8",
		"wait match", "wait match 0,0,8,8", "wait match 0,0,8,8=0x12345678 8,0,16,8=bad",
		"wait match 0,0,8,8=0 --timeout bad",
		"screen hash --image - --image saved.png", "screen hash --rect bad --rect 0,0,1,1",
		"screen hash --active --id 17", "screen hash --active=false", "screen hash --id 17 --rect 0,0,8,8", "screen hash --window Editor --image saved.png",
		"wait stable --id 17 --rect 0,0,8,8", "wait stable --stable 0", "wait stable --initial invalid",
		"wait stable --poll invalid", "wait stable --timeout invalid",
		"wait settle --stable 0", "wait settle --active --rect 0,0,8,8", "wait settle --poll invalid",
		"screenshot --background", "screenshot --background --rect 0,0,2,2",
		"screenshot --background=false", "screenshot --pid 0", "screenshot --window ''", "screenshot --id 12 --rect 0,0,2,2",
		"typo extra", "scroll down --clicks -1", "scroll left --clicks 559241", "type 'unterminated", "drag --x1 1 --y1 2 --x2 3", "window close", "window wait --active --timeout bad", "window wait --active --until absent --json", "screenshot --active --rect 1,2,3,4", "key {", "type --stdin",
	} {
		err := check("type first\n# comment\n"+line+"\n", "--workflow-id", "controlled")
		if err == nil || !strings.HasPrefix(err.Error(), "script line 3: ") {
			t.Errorf("%s: %v", line, err)
		}
	}
}

func TestScriptPointerActionsAndValidation(t *testing.T) {
	s, inp, _, _ := newScriptFixture(t)
	for _, bad := range []string{
		"move --x 10",
		"click --x 10 --y 20 --button 4",
		"move --x 10 --x 11 --y 20",
		"move --x nope --y 20",
		"move --x 10 --y 20 --button 1",
		"click --x 10 --y 20 --oops",
		"drag --x1 1 --y1 2 --x2 3",
		"drag --x1 1 --y1 2 --x2 3 --y2 4 --x1 5",
		"drag --x1 1 --y1 2 --x2 3 --y2 4 --button 0",
		"drag --x1 1 --y1 2 --x2 3 --y2 4 --curve 0.2",
		"scroll", "scroll sideways", "scroll up --clicks", "scroll down --clicks nope",
	} {
		if err := s.run(strings.NewReader(bad + "\n")); err == nil {
			t.Errorf("accepted invalid pointer action %q", bad)
		}
	}
	if len(inp.Calls) != 0 {
		t.Fatalf("invalid actions dispatched: %v", inp.Calls)
	}
	if err := s.run(strings.NewReader("move --x 010 --y 020\nclick --x 011 --y 021 --button 02\ndrag --x1 01 --y1 2 --x2 3 --y2 4\nscroll down --clicks 02\nscroll right\n")); err != nil {
		t.Fatal(err)
	}
	if want := []string{"move:10,20", "click:11,21", "move:1,2", "mousedown", "move:3,4", "mouseup", "scroll-down:2", "scroll-right:3"}; !reflect.DeepEqual(inp.Calls, want) {
		t.Fatalf("got %v, want %v", inp.Calls, want)
	}
}

func TestScriptWaitTimeoutStartsAfterSessionOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame := image.NewRGBA(image.Rect(0, 0, 2, 2))
		hash := find.PixelHash(frame, nil)
		for _, command := range []string{
			fmt.Sprintf("wait match 0,0,2,2=%d", hash),
			fmt.Sprintf("wait hash %d --rect 0,0,2,2", hash),
			"wait change --rect 0,0,2,2 --initial 0",
			"wait stable --rect 0,0,2,2 --stable 1",
		} {
			s := scriptRunner{ctx: t.Context(), out: io.Discard, openPF: func(ctx context.Context) (*perfuncted.Session, error) {
				time.Sleep(time.Second)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil), nil
			}}
			err := s.run(strings.NewReader(command + " --timeout 50ms"))
			_ = s.pf.Close()
			if err != nil {
				t.Errorf("%s: %v", command, err)
			}
		}
	})
}

func TestScriptWaitHashStopsOnMismatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame := image.NewRGBA(image.Rect(0, 0, 2, 2))
		hash := find.PixelHash(frame, nil)
		pf := pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil)
		defer pf.Close()
		var out bytes.Buffer
		s := scriptRunner{ctx: t.Context(), pf: pf, out: &out}
		script := fmt.Sprintf("wait hash 0x%08x --rect 0,0,2,2\nwait hash %d --rect 0,0,2,2 --timeout 20ms\nscreen hash\n", hash, hash^1)
		err := s.run(strings.NewReader(script))
		if !errors.Is(err, context.DeadlineExceeded) || out.String() != fmt.Sprintf("0x%08x\n", hash) {
			t.Fatalf("output %q, error %v", out.String(), err)
		}
	})
}

func TestScriptWaitChangeUsesCapturedBaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := image.NewRGBA(image.Rect(0, 0, 8, 8))
		after := image.NewRGBA(before.Bounds())
		after.Pix[0] = 100
		in := &pftest.Inputter{}
		pf := pftest.New(&pftest.Screenshotter{Frames: []image.Image{before, before, after}}, in, nil, nil)
		defer pf.Close()
		var out bytes.Buffer
		runner := &scriptRunner{ctx: t.Context(), pf: pf, out: &out}
		script := "wait change --rect 0,0,8,8 --poll 10ms --timeout 1s\ntype ready\n"
		if err := runner.run(strings.NewReader(script)); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("0x%08x\n", find.PixelHash(after, nil)); out.String() != want || !reflect.DeepEqual(in.Calls, []string{"type-literal:ready"}) {
			t.Fatalf("output=%q want=%q input=%v", out.String(), want, in.Calls)
		}
	})
}

func TestScriptWaitStableContinuesAfterMatchingSamples(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := image.NewRGBA(image.Rect(0, 0, 8, 8))
		after := image.NewRGBA(before.Bounds())
		after.Pix[0] = 100
		sc := &pftest.Screenshotter{Frames: []image.Image{before, after, before, after, after}}
		in := &pftest.Inputter{}
		pf := pftest.New(sc, in, nil, nil)
		defer pf.Close()
		var out bytes.Buffer
		runner := &scriptRunner{ctx: t.Context(), pf: pf, out: &out}
		script := "wait stable --rect 0,0,8,8 --stable 2 --poll 10ms --timeout 90ms\ntype ready\n"
		if err := runner.run(strings.NewReader(script)); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("0x%08x\n", find.PixelHash(after, nil)); out.String() != want || !reflect.DeepEqual(in.Calls, []string{"type-literal:ready"}) {
			t.Fatalf("output=%q want=%q input=%v", out.String(), want, in.Calls)
		}
	})
}

func TestScriptWaitStableTimeoutStopsFollowingLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := image.NewRGBA(image.Rect(0, 0, 8, 8))
		after := image.NewRGBA(before.Bounds())
		after.Pix[0] = 100
		captures := 0
		sc := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
			captures++
			if captures%2 == 0 {
				return after, nil
			}
			return before, nil
		}}
		in := &pftest.Inputter{}
		pf := pftest.New(sc, in, nil, nil)
		defer pf.Close()
		var out bytes.Buffer
		runner := &scriptRunner{ctx: t.Context(), pf: pf, out: &out}
		script := "wait stable --rect 0,0,8,8 --stable 2 --poll 10ms --timeout 35ms\ntype premature\n"
		err := runner.run(strings.NewReader(script))
		if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "script line 1: ") {
			t.Fatalf("want line-scoped deadline, got %v", err)
		}
		if captures < 2 || out.Len() != 0 || len(in.Calls) != 0 {
			t.Fatalf("captures=%d output=%q input=%v", captures, out.String(), in.Calls)
		}
	})
}

func TestScriptWaitTimeoutInterruptsBlockedOutput(t *testing.T) {
	frame := image.NewRGBA(image.Rect(0, 0, 8, 8))
	initial := find.PixelHash(frame, nil) ^ 1
	in := &pftest.Inputter{}
	pf := pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, in, nil, nil)
	defer pf.Close()
	r, w, _ := fullOutputPipe(t)
	runner := &scriptRunner{ctx: t.Context(), pf: pf, out: w}
	script := fmt.Sprintf("wait change --rect 0,0,8,8 --initial %d --timeout 250ms\ntype premature\n", initial)
	result := make(chan error, 1)
	go func() { result <- runner.run(strings.NewReader(script)) }()
	select {
	case err := <-result:
		if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "script line 1: ") {
			t.Fatalf("want line-scoped output deadline, got %v", err)
		}
	case <-time.After(3 * time.Second):
		_ = r.Close()
		t.Fatal("wait timeout did not interrupt output", <-result)
	}
	if len(in.Calls) != 0 {
		t.Fatalf("script continued after the output deadline: %v", in.Calls)
	}
}

func TestPointerStepErrorsIdentifyScriptLines(t *testing.T) {
	steps, _ := parsePlainPointerSteps([]byte("move --x 1 --y 2\nmove --x 3 --y 4\ncursor\n"))
	failure := errors.New("pointer failure")
	move := func(x, y int) error { return nil }
	read := func() (int, int, error) { return 0, 0, failure }
	check := func(err error, prefix string) {
		t.Helper()
		if !errors.Is(err, failure) || !strings.HasPrefix(err.Error(), prefix) {
			t.Errorf("got %v, want %q wrapping %v", err, prefix, failure)
		}
	}
	check(writePointerSteps(t.Context(), io.Discard, steps, read, func(x, y int) error {
		if x == 3 {
			return failure
		}
		return nil
	}, nil), "script line 2: ")
	check(writePointerSteps(t.Context(), io.Discard, steps, read, move, nil), "script line 3: ")
	pair := func(x, y int) (int, int, bool, error) { return x, y, true, failure }
	check(writePointerSteps(t.Context(), io.Discard, steps, read, move, pair), "script lines 2-3: ")
	success := func(x, y int) (int, int, bool, error) { return x, y, true, nil }
	check(writePointerSteps(t.Context(), scriptOutputError{failure}, steps, read, move, success), "script line 3: ")
}

func TestRunInputOnlySelectsScopedOpener(t *testing.T) {
	failure := errors.New("synthetic input-only session failure")
	path := filepath.Join(t.TempDir(), "input.pf")
	if err := os.WriteFile(path, []byte("move --x 1 --y 2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	full, scoped := 0, 0
	cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
		full++
		return nil, failure
	}, nil, scriptOpeners{input: func(context.Context) (*perfuncted.Session, error) {
		scoped++
		return nil, failure
	}})
	cmd.SetArgs([]string{"--input-only", path})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, failure) || full != 0 || scoped != 1 {
		t.Fatalf("unexpected opener selection: full=%d scoped=%d err=%v", full, scoped, err)
	}
}

func TestRunFileScopesInputAndPaste(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input.pf")
	for _, tc := range []struct {
		script string
		want   []perfuncted.Capability
		calls  []string
	}{
		{"type literal\nkey {enter}\nscroll down --clicks 2", []perfuncted.Capability{perfuncted.CapabilityInput},
			[]string{"type-literal:literal", "type:{enter}", "scroll-down:2"}},
		{"paste first\npaste --terminal second", []perfuncted.Capability{perfuncted.CapabilityInput, perfuncted.CapabilityClipboard},
			[]string{"type:{ctrl+v}", "type:{ctrl+shift+v}"}},
		{"screen hash\nkey {enter}", []perfuncted.Capability{perfuncted.CapabilityScreen, perfuncted.CapabilityInput},
			[]string{"type:{enter}"}},
	} {
		if err := os.WriteFile(path, []byte(tc.script), 0600); err != nil {
			t.Fatal(err)
		}
		in := &pftest.Inputter{}
		opens := 0
		cmd := newRootCmd(func(cfg *cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				opens++
				if len(cfg.required) != 0 || !slices.Equal(cfg.optional, tc.want) {
					t.Errorf("%q: required %v, optional %v, want %v", tc.script, cfg.required, cfg.optional, tc.want)
				}
				return pftest.New(&pftest.Screenshotter{Width: 2, Height: 2}, in, nil, &pftest.Clipboard{}), nil
			}
		})
		cmd.SetArgs([]string{"run", path})
		cmd.SetOut(io.Discard)
		if err := cmd.ExecuteContext(t.Context()); err != nil || opens != 1 || !slices.Equal(in.Calls, tc.calls) {
			t.Fatalf("%q: opened %d sessions, calls %v, error %v", tc.script, opens, in.Calls, err)
		}
	}
}

func TestScriptExplicitPasteNeverFallsBackToTyping(t *testing.T) {
	for _, withClipboard := range []bool{true, false} {
		in := &pftest.Inputter{}
		var cb *pftest.Clipboard
		if withClipboard {
			cb = &pftest.Clipboard{Text: "original"}
		}
		cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(nil, in, nil, cb), nil
		}, nil)
		cmd.SetIn(strings.NewReader("type 'literal'\npaste 'explicit café'\n"))
		cmd.SetArgs([]string{"-"})
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		err := cmd.Execute()
		if withClipboard {
			if err != nil || cb.Text != "explicit café" || len(in.Calls) != 2 || in.Calls[0] != "type-literal:literal" || in.Calls[1] != "type:{ctrl+v}" {
				t.Fatalf("script paste: error=%v clipboard=%q input=%v", err, cb.Text, in.Calls)
			}
		} else if !errors.Is(err, perfuncted.ErrUnavailable) || len(in.Calls) != 1 || in.Calls[0] != "type-literal:literal" {
			t.Fatalf("unavailable clipboard: error=%v input=%v", err, in.Calls)
		}
	}
}

type scriptPasteClipboard struct {
	pftest.Clipboard
	afterSet func()
}

func (c *scriptPasteClipboard) Set(ctx context.Context, text string) error {
	if err := c.Clipboard.Set(ctx, text); err != nil {
		return err
	}
	c.afterSet()
	return nil
}

func TestScriptScopedCommandsPreservePendingActivation(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 2, 2))
	path := writeTemplatePNG(t, frame)
	for _, line := range []string{
		fmt.Sprintf("find image %q --rect 0,0,2,2 --until present", path),
		"screen hash --rect 0,0,2,2",
		"window wait title=Editor --active",
		"a11y action --app Test --role button --name Save",
	} {
		manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "win", Title: "Editor", PID: 100, Active: true}}}}
		in := &pftest.Inputter{}
		sc := &verifiedTemplateTestScreenshotter{&pftest.Screenshotter{Frames: []image.Image{frame}}}
		session := perfuncted.NewSessionForTesting(sc, in, manager, nil, nil, &cliVerifiedActionFake{})
		t.Cleanup(func() { _ = session.Close() })
		var out bytes.Buffer
		s := scriptRunner{ctx: t.Context(), out: &out, pf: session}
		if err := s.execWindow(1, []string{"select", "title=Editor"}); err != nil {
			t.Fatal(err)
		}
		s.pendingActivation = s.selectedWindow
		manager.Lists[0][0].PID++
		err := s.run(strings.NewReader(line + "\ntype payload"))
		if !errors.Is(err, perfuncted.ErrWindowIdentityChanged) || !strings.Contains(err.Error(), "script line 2:") || out.Len() == 0 || len(in.Calls) != 0 {
			t.Errorf("%s: error=%v output=%q input=%v", line, err, &out, in.Calls)
		}
	}
}

func TestScriptSwayActivationChecksRecipientBeforeInput(t *testing.T) {
	for _, line := range []string{"type payload", "key {a}", "paste payload"} {
		runner, in, manager, _ := newScriptFixture(t)
		editor := &manager.Lists[0][0]
		editor.Backend, editor.SessionID, editor.PID = "sway", "first", 100
		if err := runner.run(strings.NewReader("window select title=Editor\nwindow activate")); err != nil {
			t.Fatal(err)
		}
		// A new compositor can reuse the same window ID for the same client.
		editor.Active, editor.SessionID = true, "second"
		err := runner.exec(3, strings.Fields(line))
		if !errors.Is(err, perfuncted.ErrWindowIdentityChanged) || len(in.Calls) != 0 {
			t.Errorf("%s: error=%v input=%v", line, err, in.Calls)
		}
	}
}

func TestScriptGeometryPreservesPendingActivation(t *testing.T) {
	for _, line := range []string{"window move --x 100 --y 90", "window resize --w 512 --h 224"} {
		runner, in, manager, _ := newScriptFixture(t)
		manager.Lists[0][0].PID = 100
		if err := runner.execWindow(1, []string{"select", "title=Editor"}); err != nil {
			t.Fatal(err)
		}
		runner.pendingActivation = runner.selectedWindow
		if err := runner.exec(2, strings.Fields(line)); err != nil {
			t.Fatal(err)
		}
		manager.Lists[0][0].PID++
		err := runner.exec(3, []string{"type", "payload"})
		if !errors.Is(err, perfuncted.ErrWindowIdentityChanged) || len(in.Calls) != 0 {
			t.Errorf("%s: error=%v input=%v", line, err, in.Calls)
		}
	}
}

func TestScriptEmptyInputPreservesPendingActivation(t *testing.T) {
	for _, tc := range []struct{ script, want string }{
		{"type ''\nkey a", "type-literal:"},
		{"key \"\"\ntype a", "type:"},
	} {
		runner, in, manager, _ := newScriptFixture(t)
		manager.Lists[0][0].PID = 100
		if err := runner.execWindow(1, []string{"select", "title=Editor"}); err != nil {
			t.Fatal(err)
		}
		runner.pendingActivation = runner.selectedWindow
		manager.Lists[0][0].PID++
		err := runner.run(strings.NewReader(tc.script))
		if !errors.Is(err, perfuncted.ErrWindowIdentityChanged) || !strings.Contains(err.Error(), "script line 2:") ||
			!reflect.DeepEqual(in.Calls, []string{tc.want}) {
			t.Errorf("script %q: error=%v input=%v", tc.script, err, in.Calls)
		}
	}
}

func TestScriptPasteRevalidatesFocusAfterClipboardPublication(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*window.Info)
		want   error
	}{
		{"retained focus", func(*window.Info) {}, nil},
		{"lost focus", func(w *window.Info) { w.Active = false }, perfuncted.ErrWindowFocusUnverified},
		{"reused identity", func(w *window.Info) { w.PID++ }, perfuncted.ErrWindowIdentityChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := window.Info{NativeID: "win", Title: "Editor", Active: true, PID: 100}
			manager := &pftest.Manager{Lists: [][]window.Info{{active}}}
			in := &pftest.Inputter{}
			cb := &scriptPasteClipboard{afterSet: func() {
				tc.change(&active)
				manager.Lists = [][]window.Info{{active}}
			}}
			session := pftest.New(nil, in, manager, cb)
			t.Cleanup(func() { _ = session.Close() })
			runner := &scriptRunner{ctx: t.Context(), pf: session, out: io.Discard}
			if err := runner.execWindow(1, []string{"select", "title=Editor"}); err != nil {
				t.Fatal(err)
			}
			// The real X11 activation path records this handle after activating.
			runner.pendingActivation = runner.selectedWindow
			err := runner.execInputType([]string{"paste", "--terminal", "payload"})
			if cb.Text != "payload" {
				t.Fatalf("clipboard was not published: %q", cb.Text)
			}
			if tc.want == nil {
				if err != nil || !reflect.DeepEqual(in.Calls, []string{"type:{ctrl+shift+v}"}) {
					t.Fatalf("focused paste: error=%v calls=%v", err, in.Calls)
				}
			} else if !errors.Is(err, tc.want) || len(in.Calls) != 0 {
				t.Fatalf("focus/identity change: error=%v want=%v calls=%v", err, tc.want, in.Calls)
			}
			if len(manager.Activated) != 0 {
				t.Fatalf("paste unexpectedly reactivated window: %v", manager.Activated)
			}
		})
	}
}

func TestDisplaySetupLimitsAndErrorPriority(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		x11                   bool
		parent, startup, want time.Duration
		backendTimeout        bool
	}{
		{"direct X11", true, time.Minute, time.Minute, 5 * time.Second, true},
		{"display discovery", false, time.Minute, 10 * time.Second, 10 * time.Second, false},
		{"shorter startup", true, time.Minute, 2 * time.Second, 2 * time.Second, false},
		{"shorter caller", true, time.Second, time.Minute, time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				callerErr := errors.New("caller expired")
				parent, cancel := context.WithTimeoutCause(t.Context(), tc.parent, callerErr)
				defer cancel()
				serial, release := contextutil.WithSerialOperationDeadlines(parent)
				defer release()
				start := time.Now()
				setup, op, capped := startDisplaySetup(serial, tc.startup, tc.x11)
				<-setup.Done()
				op.Finish(nil)
				if got := time.Since(start); got != tc.want {
					t.Fatalf("setup duration %v, want %v", got, tc.want)
				}
				err := displayOpenError(parent, setup, capped, perfuncted.CapabilityOutputs, context.DeadlineExceeded)
				if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, perfuncted.ErrUnavailable) != tc.backendTimeout || errors.Is(err, callerErr) != (tc.parent == tc.want) {
					t.Fatalf("setup returned %v", err)
				}
			})
		})
	}
}

func TestPlainOutputBufferResetsAtCommandBoundaries(t *testing.T) {
	var buf plainOutputBuffer
	var out bytes.Buffer
	long := strings.Repeat("x", 8192)
	row := output.Info{Name: "B", Backend: "wayland", Scale: 1}
	rows := []output.Info{{Name: long, Backend: "wayland", Scale: 1}, row}
	const fields = "\twayland\t0,0,0,0\tscale=1\tresolution=0x0\n"
	for _, inventory := range [][]output.Info{rows, nil, {row}} {
		if err := buf.write(&out, inventory, true); err != nil {
			t.Fatal(err)
		}
	}
	if out.String() != long+fields+"B"+fields+"B"+fields {
		t.Fatal("plain output changed across flush or command boundary")
	}
	if string(buf) != "B"+fields {
		t.Fatalf("retained output %q", buf)
	}
	if err := buf.write(&shortOutputWriter{max: 1}, rows, true); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short flush error = %v", err)
	}
	if len(buf) != 0 {
		t.Fatal("retained a failed write")
	}
	if err := buf.write(cliFailedWriter{err: io.ErrClosedPipe}, rows[1:], true); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("final write error = %v", err)
	}
}

func TestOutputListJSONHandlesEmptyAndEscapedInventories(t *testing.T) {
	var out bytes.Buffer
	if err := writeOutputList(&out, "json", nil); err != nil || out.String() != "[]\n" {
		t.Fatalf("empty inventory = %q, err = %v", out.String(), err)
	}
	out.Reset()
	want := []output.Info{
		{Name: "A", Description: strings.Repeat("\x01\n<&>\"", 512), SwapsAxes: true, RefreshMilliHz: 59940},
		{Name: "B", Reason: "unavailable", Geometry: output.Geometry{X: -2048}},
	}
	if err := writeOutputList(&out, "json", want); err != nil {
		t.Fatal(err)
	}
	var got []output.Info
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("escaped inventory failed to round trip, err = %v", err)
	}
	if err := writeOutputList(&shortOutputWriter{max: 64}, "json", want); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("truncated output error = %v", err)
	}
}

func TestPlainOutputBufferFlushesBeforeGrowingForOrdinaryRows(t *testing.T) {
	var buf plainOutputBuffer
	rows := make([]output.Info, 64)
	for i := range rows {
		rows[i] = output.Info{Name: "DP-1", Backend: "wayland", ScaleNumerator: 5, ScaleDenominator: 4, RefreshMilliHz: 59940}
	}
	out := &shortOutputWriter{max: 2048}
	if err := buf.write(out, rows, true); err != nil {
		t.Fatal(err)
	}
	if len(buf) != 0 {
		t.Fatal("retained an incomplete inventory")
	}
	const row = "DP-1\twayland\t0,0,0,0\tscale=5/4\tresolution=0x0\trefresh=59.94Hz\n"
	if got := out.buf.String(); got != strings.Repeat(row, len(rows)) {
		t.Fatal("a flush changed the output inventory")
	}
}

func TestScriptGeometryHintsFollowAdjacentCommands(t *testing.T) {
	t.Setenv("DISPLAY", ":1")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	scoped := newScriptOpeners(nil, nil)
	const script = "window resize --id=12 --w 330 --h 180\n" +
		"# keep the next move adjacent\n\n" +
		"window move --id=34 --x 10 --y 15\n" +
		"window resize --id=56 --w 400 --h 220\n" +
		"window resize --id=78 --w 0 --h 120\n" +
		"window move --id=90 --x 5 --y 7\n"
	startup, hints := classifyScriptStartup([]byte(script), scoped)
	if startup != x11GeometryScript {
		t.Fatalf("unexpected script scope %v", startup)
	}
	runner := scriptRunner{x11GeometryHints: hints}
	for _, step := range []struct {
		line int
		want string
	}{{1, "34"}, {4, "56"}, {5, ""}, {6, ""}, {7, ""}} {
		if got := runner.nextGeometryID(step.line); got != step.want {
			t.Fatalf("next target after line %d = %q, want %q", step.line, got, step.want)
		}
	}
}

func TestRunKeyboardStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input.pf")
	for _, tc := range []struct {
		script       string
		keyboardOnly bool
	}{
		{"type abc\nkey {enter}", true},
		{"paste abc\nkey {enter}", true},
		{fmt.Sprintf("input select-file --active %q", path), true},
		{fmt.Sprintf("input select-file --active %q\nmove --x 1 --y 2", path), false},
		{"screen hash\ntype abc", true},
		{"key {enter}\nclick", false},
		{"move --x 1 --y 2\npaste abc", false},
		{"type abc\ninfo", false},
	} {
		if err := os.WriteFile(path, []byte(tc.script), 0600); err != nil {
			t.Fatal(err)
		}
		stop := errors.New("stop at desktop startup")
		cmd := newRootCmd(func(*cliConfig) sessionOpener {
			return func(ctx context.Context) (*perfuncted.Session, error) {
				if got := contextutil.KeyboardCommandStartup(ctx); got != tc.keyboardOnly {
					t.Errorf("%q: keyboard-only startup = %t, want %t", tc.script, got, tc.keyboardOnly)
				}
				return nil, stop
			}
		})
		cmd.SetArgs([]string{"run", path})
		cmd.SetErr(io.Discard)
		if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, stop) {
			t.Errorf("%q: expected desktop startup, got %v", tc.script, err)
		}
	}
}

func TestScriptWaitSettle(t *testing.T) {
	for _, selector := range []string{"--active", "--rect 0,0,8,8"} {
		t.Run(selector, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before := image.NewRGBA(image.Rect(0, 0, 8, 8))
				changing := image.NewRGBA(before.Bounds())
				changing.Pix[0] = 50
				after := image.NewRGBA(before.Bounds())
				after.Pix[0] = 100
				sc := &pftest.Screenshotter{Frames: []image.Image{before, before, before, changing, after, after}}
				in := &pftest.Inputter{}
				w := window.Info{NativeID: "editor", Active: true, W: 8, H: 8}
				pf := pftest.New(sc, in, &pftest.Manager{Lists: [][]window.Info{{w}}}, nil)
				defer pf.Close()
				var out bytes.Buffer
				runner := scriptRunner{ctx: t.Context(), pf: pf, out: &out}
				wait := "wait settle " + selector + " --stable 2 --poll 10ms --timeout 100ms\n"
				err := runner.run(strings.NewReader(wait + "type ready\n" + wait + "type premature\n"))
				if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "script line 3: ") {
					t.Fatalf("unchanged screen should stop the second wait: %v", err)
				}
				if want := fmt.Sprintf("0x%08x\n", find.PixelHash(after, nil)); out.String() != want || !reflect.DeepEqual(in.Calls, []string{"type-literal:ready"}) {
					t.Fatalf("output=%q want=%q input=%v", out.String(), want, in.Calls)
				}
			})
		})
	}
}
func TestScriptActiveRecipient(t *testing.T) {
	editor := window.Info{NativeID: "editor", Title: "Notes", PID: 123, Active: true, W: 8, H: 8}
	decoy := editor
	decoy.NativeID = "other"
	for _, command := range []string{"a11y fill --active --name Name private", "window activate --active", "screenshot --active --out -", "screen hash --active", "wait settle --active --timeout 100ms", "a11y wait --active --name Name"} {
		t.Run(command, func(t *testing.T) {
			mgr := &pftest.Manager{Lists: [][]window.Info{{editor}, {editor}, {decoy}}}
			backend := &scriptSelectionFake{}
			captures := 0
			sc := &pftest.Screenshotter{Width: 8, Height: 8, GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
				captures++
				return image.NewRGBA(image.Rect(0, 0, 8, 8)), nil
			}}
			pf := perfuncted.NewSessionForTesting(sc, nil, mgr, nil, nil, backend)
			defer pf.Close()
			s := scriptRunner{ctx: t.Context(), pf: pf, out: io.Discard}
			err := s.run(strings.NewReader("window wait title=Notes --active\n" + command))
			if !errors.Is(err, perfuncted.ErrWindowIdentityChanged) || captures != 0 || backend.fills != 0 || len(mgr.Activated) != 0 || len(backend.windows) != 0 {
				t.Fatalf("err=%v captures=%d fills=%d windows=%v activated=%v", err, captures, backend.fills, backend.windows, mgr.Activated)
			}
		})
	}
}
