package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	sessionruntime "github.com/nskaggs/perfuncted/v2/internal/runtime"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestScriptLaunchTimeoutIncludesSessionStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &scriptRunner{
			ctx: t.Context(),
			out: &bytes.Buffer{},
			openPF: func(ctx context.Context) (*perfuncted.Session, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("launch timeout was not passed to first session startup")
				}
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		err := runner.runScopedCommand(runner.launchWindowCmd(), []string{"--timeout", "1ms", "--", "nonexistent-fixture"})
		if !errors.Is(err, context.DeadlineExceeded) || runner.selectedWindow != nil {
			t.Fatalf("expected launch to stop at the startup deadline, got %v", err)
		}
	})
}

type launchTestManager struct {
	pftest.Manager
	windows    []window.Info
	calls      []string
	nextList   func()
	beforeInfo func()
	closeErr   error
}

func (m *launchTestManager) Close() error { return m.closeErr }

func (m *launchTestManager) SupportedOperations() []string {
	return []string{"discover", "info", "resize", "move", "activate", "restore"}
}
func (m *launchTestManager) List(ctx context.Context) ([]window.Info, error) {
	if m.nextList != nil {
		m.nextList()
	}
	return slices.Clone(m.windows), ctx.Err()
}
func (m *launchTestManager) IterateWindows(ctx context.Context) iter.Seq2[window.Info, error] {
	return func(yield func(window.Info, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(window.Info{}, err)
			return
		}
		for _, w := range m.windows {
			if !yield(w, nil) {
				return
			}
		}
	}
}
func (m *launchTestManager) InfoByID(ctx context.Context, id string) (window.Info, error) {
	if m.beforeInfo != nil {
		m.beforeInfo()
	}
	for _, w := range m.windows {
		if w.StableID() == id {
			return w, ctx.Err()
		}
	}
	return window.Info{}, window.ErrWindowNotFound
}
func (m *launchTestManager) change(id, action string, update func(*window.Info)) error {
	m.calls = append(m.calls, action+":"+id)
	for i := range m.windows {
		if m.windows[i].StableID() == id {
			update(&m.windows[i])
			return nil
		}
	}
	return window.ErrWindowNotFound
}
func (m *launchTestManager) ResizeByID(_ context.Context, id string, w, h int) error {
	return m.change(id, "resize", func(info *window.Info) {
		if !info.Maximized {
			info.W, info.H = w, h
		}
	})
}
func (m *launchTestManager) RestoreByID(_ context.Context, id string) error {
	return m.change(id, "restore", func(info *window.Info) { info.Maximized = false })
}
func (m *launchTestManager) MoveByID(_ context.Context, id string, x, y int) error {
	return m.change(id, "move", func(info *window.Info) { info.X, info.Y = x, y })
}
func (m *launchTestManager) ActivateByID(_ context.Context, id string) error {
	return m.change(id, "activate", func(info *window.Info) { info.Active = true })
}

func TestWindowLaunchSelectsOnlyNewWindowAndReturnsID(t *testing.T) {
	manager := &launchTestManager{windows: []window.Info{
		{NativeID: "old", Title: "Dolphin", Class: "org.kde.dolphin", PID: 123, W: 700, H: 500},
		{NativeID: "old-other", Title: "Other", Class: "other", PID: 124},
	}}
	open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, manager, nil), nil }
	start := func(_ context.Context, args, _ []string) (launchedWindowProcess, error) {
		if !slices.Equal(args, []string{"dolphin", "--new-window"}) {
			t.Fatalf("launch arguments: %v", args)
		}
		// Existing window whose class/title now also matches must not be selected.
		manager.windows[1].Title = "Dolphin"
		manager.windows[1].Class = "org.kde.dolphin"
		manager.windows = append(manager.windows, window.Info{NativeID: "new", Class: "org.kde.dolphin", Title: "Dolphin", PID: 123, W: 800, H: 600})
		done := make(chan error, 1)
		done <- nil // D-Bus forwarding launcher exits successfully.
		return launchedWindowProcess{done: done}, nil
	}
	cmd := windowLaunchCmd(open, &cliConfig{}, start)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--match", "class=org.kde.dolphin", "--x", "100", "--y", "50", "--w", "1600", "--h", "900", "--activate", "--json", "--", "dolphin", "--new-window"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var got windowLaunchResult
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "new" || got.Window.X != 100 || got.Window.Y != 50 || got.Window.W != 1600 || got.Window.H != 900 || !got.Window.Active {
		t.Fatalf("unexpected launch result: %+v", got)
	}
	if !slices.Equal(manager.calls, []string{"resize:new", "move:new", "activate:new"}) {
		t.Fatalf("incorrect mutations: %v", manager.calls)
	}
}

func TestWindowLaunchReuse(t *testing.T) {
	manager := &launchTestManager{}
	open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, manager, nil), nil }
	start := func(context.Context, []string, []string) (launchedWindowProcess, error) {
		if len(manager.windows) != 0 {
			t.Fatal("launched again")
		}
		manager.windows = []window.Info{{NativeID: "editor", Title: "Draft", PID: 123}}
		return launchedWindowProcess{pid: 123}, nil
	}
	launch := func() (windowLaunchResult, error) {
		cmd := windowLaunchCmd(open, &cliConfig{}, start)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"--reuse", "--match", "title=Draft", "--json", "--", "editor"})
		var result windowLaunchResult
		if err := cmd.Execute(); err != nil {
			return result, err
		}
		err := json.Unmarshal(out.Bytes(), &result)
		return result, err
	}
	for _, reused := range []bool{false, true} {
		got, err := launch()
		if err != nil || got.ID != "editor" || got.Reused != reused || !got.Window.Active {
			t.Fatalf("reuse %t: %+v, %v", reused, got, err)
		}
		manager.windows[0].Active = false
	}
	manager.calls = nil
	manager.windows = append(manager.windows, window.Info{NativeID: "other", Title: "Draft"})
	if _, err := launch(); !errors.Is(err, perfuncted.ErrWindowAmbiguous) {
		t.Fatal(err)
	}
	manager.windows = manager.windows[:1]
	manager.beforeInfo = func() { manager.windows[0].Title = "Changed" }
	if _, err := launch(); !errors.Is(err, window.ErrWindowNotFound) || len(manager.calls) != 0 {
		t.Fatalf("unexpected action on ambiguous or changed window: %v, %v", manager.calls, err)
	}
}

func TestWindowLaunchReuseShowsSwayScratchpadBeforeGeometry(t *testing.T) {
	for _, tt := range []struct {
		name, backend string
		minimized     bool
		geometry      []string
		want          []string
	}{
		{"scratchpad resize", "sway", true, []string{"--w", "800", "--h", "600"}, []string{"activate:editor", "resize:editor", "activate:editor"}},
		{"scratchpad move", "sway", true, []string{"--x", "50", "--y", "60"}, []string{"activate:editor", "move:editor", "activate:editor"}},
		{"scratchpad focus only", "sway", true, nil, []string{"activate:editor"}},
		{"visible resize", "sway", false, []string{"--w", "800", "--h", "600"}, []string{"resize:editor", "activate:editor"}},
		{"X11 resize", "x11", true, []string{"--w", "800", "--h", "600"}, []string{"resize:editor", "activate:editor"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := &launchTestManager{windows: []window.Info{
					{NativeID: "editor", Title: "Draft", Backend: tt.backend, Minimized: tt.minimized},
				}}
				open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, manager, nil), nil }
				cmd := windowLaunchCmd(open, &cliConfig{}, nil)
				cmd.SetOut(&bytes.Buffer{})
				args := append([]string{"--reuse", "--match", "title=Draft"}, tt.geometry...)
				cmd.SetArgs(append(args, "--", "editor"))
				wantDuration := launchGeometryStabilization
				if slices.Contains(tt.geometry, "--w") {
					wantDuration += launchGeometryStabilization
				}
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), wantDuration+time.Millisecond)
				defer cancel()
				if err := cmd.ExecuteContext(ctx); err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != wantDuration {
					t.Fatalf("settled in %v, want %v", elapsed, wantDuration)
				}
				if !slices.Equal(manager.calls, tt.want) {
					t.Fatalf("mutations %v, want %v", manager.calls, tt.want)
				}
			})
		})
	}
}

func TestWindowLaunchRejectsAmbiguityAndDoesNotMutate(t *testing.T) {
	manager := &launchTestManager{}
	open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, manager, nil), nil }
	start := func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "a", Class: "dolphin"}, {NativeID: "b", Class: "dolphin"}}
		return launchedWindowProcess{}, nil
	}
	cmd := windowLaunchCmd(open, &cliConfig{}, start)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"--match", "class=dolphin", "--x", "1", "--y", "2", "--", "dolphin"})
	if err := cmd.Execute(); !errors.Is(err, perfuncted.ErrWindowAmbiguous) {
		t.Fatalf("expected ambiguity, got %v", err)
	}
	if len(manager.calls) != 0 || out.Len() != 0 {
		t.Fatalf("unexpected calls/output: %v %q", manager.calls, out.String())
	}
}

func TestWindowLaunchValidatesBeforeOpeningOrStarting(t *testing.T) {
	for _, args := range [][]string{
		{"--reuse", "--", "dolphin"},
		{"--reuse", "--activate=false", "--match", "class=dolphin", "--", "dolphin"},
		{"--match", "", "--", "dolphin"},
		{"--match", "active", "--", "dolphin"},
		{"--match", "pid=0", "--", "dolphin"},
		{"--match", "pid=-1", "--", "dolphin"},
		{"--match", "class=dolphin", "--x", "2", "--", "dolphin"},
		{"--match", "class=dolphin", "--w", "0", "--h", "50", "--", "dolphin"},
		{"--match", "class=dolphin", "--timeout", "0s", "--", "dolphin"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := windowLaunchCmd(func(context.Context) (*perfuncted.Session, error) {
				t.Fatal("unexpected session open")
				return nil, nil
			}, &cliConfig{}, nil)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(args)
			if err := cmd.Execute(); err == nil {
				t.Fatal("invalid launch accepted")
			}
		})
	}
}

func TestWindowLaunchWaitDoesNotSelectExistingWindow(t *testing.T) {
	manager := &launchTestManager{windows: []window.Info{{NativeID: "old", Class: "dolphin"}}}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{Class: "dolphin"}}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		return launchedWindowProcess{}, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || len(manager.calls) != 0 {
		t.Fatalf("existing window selected or bad error: %v %v", err, manager.calls)
	}
}

func TestWindowLaunchDetachedProcessSurvivesCancellation(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "launched")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	process, err := startWindowProcess(ctx, []string{"/bin/sh", "-c", "sleep 0.1; printf alive > \"$1\"", "sh", marker}, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-process.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("detached child did not finish")
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "alive" {
		t.Fatalf("detached child did not survive cancellation: %q %v", data, err)
	}
}

func TestWindowLaunchReportsLauncherFailure(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	failure := errors.New("launcher failed")
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{Class: "dolphin"}}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		done := make(chan error, 1)
		done <- failure
		return launchedWindowProcess{done: done}, nil
	})
	if !errors.Is(err, failure) || len(manager.calls) != 0 {
		t.Fatalf("launch failure was not preserved: %v %v", err, manager.calls)
	}
}

type deferredLaunchResizeManager struct {
	*launchTestManager
	readsUntilResize int
	width, height    int
}

func (m *deferredLaunchResizeManager) ResizeByID(_ context.Context, id string, w, h int) error {
	m.calls = append(m.calls, "resize:"+id)
	m.width, m.height = w, h
	m.readsUntilResize = 2
	return nil
}

func (m *deferredLaunchResizeManager) InfoByID(ctx context.Context, id string) (window.Info, error) {
	info, err := m.launchTestManager.InfoByID(ctx, id)
	if m.readsUntilResize > 0 {
		m.readsUntilResize--
		if m.readsUntilResize == 0 {
			for i := range m.windows {
				if m.windows[i].StableID() == id {
					m.windows[i].W, m.windows[i].H = m.width, m.height
				}
			}
		}
	}
	return info, err
}

func (m *deferredLaunchResizeManager) MoveByID(ctx context.Context, id string, x, y int) error {
	if m.readsUntilResize > 0 {
		return errors.New("move dispatched before resize was committed")
	}
	return m.launchTestManager.MoveByID(ctx, id, x, y)
}

func TestWindowLaunchObservesResizeBeforeMove(t *testing.T) {
	manager := &deferredLaunchResizeManager{launchTestManager: &launchTestManager{}}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{
		match: window.Match{Class: "dolphin"}, size: true, position: true, w: 1600, h: 900, x: 100, y: 50,
	}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin", W: 800, H: 600}}
		return launchedWindowProcess{}, nil
	})
	if err != nil || got.ID != "new" || got.Window.W != 1600 || got.Window.H != 900 || got.Window.X != 100 || got.Window.Y != 50 {
		t.Fatalf("launch did not observe committed resize and move: %+v, %v", got, err)
	}
	if !slices.Equal(manager.calls, []string{"resize:new", "move:new"}) {
		t.Fatalf("unexpected mutations: %v", manager.calls)
	}
}

func TestWindowLaunchStabilizesNewWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		second  []window.Info
		wantID  string
		wantErr error
	}{
		{"overlap", []window.Info{{NativeID: "splash", Class: "dolphin"}, {NativeID: "main", Class: "dolphin"}}, "", perfuncted.ErrWindowAmbiguous},
		{"replacement", []window.Info{{NativeID: "main", Class: "dolphin"}}, "main", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := &launchTestManager{}
			session := pftest.New(nil, nil, manager, nil)
			defer session.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			got, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{Class: "dolphin"}, position: true, x: 100, y: 50}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
				reads := 0
				manager.windows = []window.Info{{NativeID: "splash", Class: "dolphin"}}
				manager.nextList = func() {
					reads++
					if reads == 2 {
						manager.windows = tc.second
					}
				}
				return launchedWindowProcess{}, nil
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || len(manager.calls) != 0 {
					t.Fatalf("ambiguous startup mutated a window: %v %v", err, manager.calls)
				}
				return
			}
			if err != nil || got.ID != tc.wantID || !slices.Equal(manager.calls, []string{"move:main"}) {
				t.Fatalf("splash was selected or launch failed: %+v %v %v", got, err, manager.calls)
			}
		})
	}
}

func TestWindowLaunchSplashClosesDuringConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := &launchTestManager{}
		session := pftest.New(nil, nil, manager, nil)
		defer session.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		starts := 0
		var replaced time.Time
		start := func(context.Context, []string, []string) (launchedWindowProcess, error) {
			starts++
			manager.windows = []window.Info{{NativeID: "splash", PID: 1234}}
			manager.beforeInfo = func() {
				manager.beforeInfo = nil
				replaced = time.Now()
				manager.windows = []window.Info{
					{NativeID: "other", Class: "editor", PID: 4321},
					{NativeID: "unknown", Class: "editor"},
					{NativeID: "main", PID: 1234},
				}
			}
			return launchedWindowProcess{pid: 1234}, nil
		}
		opts := windowLaunchOptions{position: true, x: 10, y: 20}
		got, err := launchWindow(ctx, session, []string{"editor"}, opts, start)
		if err != nil || got.ID != "main" || starts != 1 || !slices.Equal(manager.calls, []string{"move:main"}) {
			t.Fatalf("result=%+v err=%v starts=%d actions=%v", got, err, starts, manager.calls)
		}
		if time.Since(replaced) < launchStabilization {
			t.Fatal("main window did not receive its own stabilization interval")
		}
	})
}

func TestWindowLaunchVanishedSplashDoesNotAllowForwarding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := &launchTestManager{}
		session := pftest.New(nil, nil, manager, nil)
		defer session.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done := make(chan error, 1)
		start := func(context.Context, []string, []string) (launchedWindowProcess, error) {
			manager.windows = []window.Info{{NativeID: "splash", PID: 1234}}
			manager.beforeInfo = func() {
				manager.beforeInfo = nil
				manager.windows = []window.Info{{NativeID: "other", Class: "editor", PID: 4321}}
				done <- nil
			}
			return launchedWindowProcess{pid: 1234, done: done}, nil
		}
		got, err := launchWindow(ctx, session, []string{"editor"}, windowLaunchOptions{activate: true}, start)
		if !errors.Is(err, window.ErrWindowNotFound) || got.ID != "" || len(manager.calls) != 0 {
			t.Fatalf("unexpected forwarding after splash closed: %+v %v %v", got, err, manager.calls)
		}
	})
}

func TestWindowLaunchRechecksSelector(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{TitleExact: "Ready"}, position: true, x: 10, y: 20}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Title: "Ready", Class: "dolphin"}}
		manager.beforeInfo = func() { manager.windows[0].Title = "Not Ready" }
		return launchedWindowProcess{}, nil
	})
	if err == nil || len(manager.calls) != 0 || !strings.Contains(err.Error(), "window new") {
		t.Fatalf("changed selector permitted mutation: %v %v", err, manager.calls)
	}
}

func TestWindowLaunchCancelDuringStabilization(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{Class: "dolphin"}, position: true, x: 10, y: 20}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin"}}
		reads := 0
		manager.nextList = func() {
			reads++
			if reads == 2 {
				cancel()
			}
		}
		return launchedWindowProcess{}, nil
	})
	if !errors.Is(err, context.Canceled) || len(manager.calls) != 0 || !strings.Contains(err.Error(), "application was started") {
		t.Fatalf("cancellation not preserved: %v %v", err, manager.calls)
	}
}

type launchFailWriter struct{ err error }

func (w launchFailWriter) Write([]byte) (int, error) { return 0, w.err }

func TestWindowLaunchPostStartFailuresPreserveID(t *testing.T) {
	failure := errors.New("synthetic failure")
	for _, mode := range []string{"cleanup", "output", "json-output", "cancellation"} {
		t.Run(mode, func(t *testing.T) {
			manager := &launchTestManager{}
			if mode == "cleanup" {
				manager.closeErr = failure
			}
			open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, manager, nil), nil }
			cmd := windowLaunchCmd(open, &cliConfig{}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
				manager.windows = []window.Info{{NativeID: "new", Class: "dolphin"}}
				return launchedWindowProcess{}, nil
			})
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			args := []string{"--match", "class=dolphin"}
			if mode == "json-output" {
				args = append(args, "--json")
			}
			if mode == "output" || mode == "json-output" {
				cmd.SetOut(launchFailWriter{failure})
			}
			cmd.SetArgs(append(args, "--", "dolphin"))
			want := failure
			var err error
			if mode == "cancellation" {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				want = context.Canceled
				err = finishWindowLaunch(ctx, cmd, windowLaunchResult{ID: "new"}, nil, false)
			} else {
				err = cmd.Execute()
			}
			if !errors.Is(err, want) || !strings.Contains(err.Error(), "application was started; window new") || out.Len() != 0 {
				t.Fatalf("lost side-effect evidence: %v, stdout=%q", err, out.String())
			}
		})
	}
}

func TestWindowLaunchAutomaticSelection(t *testing.T) {
	for _, tc := range []struct {
		name, executable string
		pid              int
		exit             bool
		target           window.Info
	}{
		{"direct-pid", "/usr/bin/actual-app", 1234, false, window.Info{NativeID: "new", PID: 1234, Class: "OtherClass"}},
		{"forwarded-class", "dolphin", 1234, true, window.Info{NativeID: "new", PID: 4321, Class: "org.kde.dolphin"}},
		{"wayland-app-id", "featherpad", 0, false, window.Info{NativeID: "new", AppID: "org.example.FeatherPad"}},
		{"x11-class", "featherpad", 0, false, window.Info{NativeID: "new", Class: "FeatherPad"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := &launchTestManager{windows: []window.Info{{NativeID: "old", Class: tc.target.Class, AppID: tc.target.AppID}}}
			open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, manager, nil), nil }
			cmd := windowLaunchCmd(open, &cliConfig{}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
				manager.windows = append(manager.windows, window.Info{NativeID: "unrelated", Class: "not" + filepath.Base(tc.executable), Title: filepath.Base(tc.executable)}, tc.target)
				p := launchedWindowProcess{pid: tc.pid}
				if tc.exit {
					done := make(chan error, 1)
					done <- nil
					p.done = done
				}
				return p, nil
			})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"--x", "100", "--y", "50", "--", tc.executable})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(out.String()) != "new" || !slices.Equal(manager.calls, []string{"move:new"}) {
				t.Fatalf("selected wrong window: %q %v", out.String(), manager.calls)
			}
		})
	}
}

func TestWindowLaunchAutomaticSelectionNeverGuessesByTitle(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{position: true, x: 100, y: 50}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "unrelated", Title: "Dolphin", Class: "notdolphin", PID: 4321}}
		return launchedWindowProcess{pid: 1234}, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || len(manager.calls) != 0 {
		t.Fatalf("guessed target: %v %v", err, manager.calls)
	}
}

func TestWindowLaunchExplicitSelectorOverridesInference(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, err := launchWindow(ctx, session, []string{"wrapper"}, windowLaunchOptions{match: window.Match{Class: "custom"}, position: true, x: 100, y: 50}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "wrapper", Class: "wrapper", PID: 1234}, {NativeID: "wanted", Class: "custom", PID: 4321}}
		return launchedWindowProcess{pid: 1234}, nil
	})
	if err != nil || got.ID != "wanted" || !slices.Equal(manager.calls, []string{"move:wanted"}) {
		t.Fatalf("explicit override failed: %+v %v %v", got, err, manager.calls)
	}
}

func TestWindowLaunchStabilizationResetsOnReusedIdentity(t *testing.T) {
	manager := &launchTestManager{windows: []window.Info{{NativeID: "same", PID: 11, Class: "dolphin"}}}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	get := func() *perfuncted.Window {
		t.Helper()
		handles, err := session.Windows().List()
		if err != nil || len(handles) != 1 {
			t.Fatalf("fixture: %v %v", handles, err)
		}
		return handles[0]
	}
	var c launchCandidate
	now := time.Now()
	if c.observe(get(), now) {
		t.Fatal("first observation accepted")
	}
	manager.windows[0].PID = 22
	if c.observe(get(), now.Add(launchStabilization)) {
		t.Fatal("reused ID inherited stabilization")
	}
	if !c.observe(get(), now.Add(2*launchStabilization)) {
		t.Fatal("stable replacement was not accepted")
	}
	manager.windows[0].Class = "replacement"
	if c.observe(get(), now.Add(3*launchStabilization)) {
		t.Fatal("changed class inherited stabilization")
	}
	manager.windows[0].SessionID = "new-sway"
	if c.observe(get(), now.Add(4*launchStabilization)) {
		t.Fatal("new Sway session inherited stabilization")
	}
	manager.windows[0].KWinOwner = ":1.55"
	if c.observe(get(), now.Add(5*launchStabilization)) {
		t.Fatal("new KWin owner inherited stabilization")
	}
}

func TestWindowLaunchDiscoveryErrorPreservesKnownID(t *testing.T) {
	manager := &launchTestManager{windows: []window.Info{{NativeID: "new", Class: "dolphin"}}}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	windows, err := session.Windows().List()
	if err != nil || len(windows) != 1 {
		t.Fatalf("fixture: %v", err)
	}
	got := launchDiscoveryError(windows[0], context.Canceled)
	if !errors.Is(got, context.Canceled) || !strings.Contains(got.Error(), "window new") || len(manager.calls) != 0 {
		t.Fatalf("lost ID or mutated: %v %v", got, manager.calls)
	}
}

func TestWindowLaunchFinalDiscoveryFailure(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	failure := errors.New("launcher failed during discovery")
	done := make(chan error, 1)
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{position: true, x: 1, y: 2}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin", PID: 1234}}
		first := time.Now()
		manager.nextList = func() {
			if time.Since(first) >= launchStabilization {
				select {
				case done <- failure:
				default:
				}
			}
		}
		return launchedWindowProcess{pid: 1234, done: done}, nil
	})
	if !errors.Is(err, failure) || len(manager.calls) != 0 {
		t.Fatalf("launcher failure did not prevent mutation: %v %v", err, manager.calls)
	}
}

func TestWindowLaunchKnownDifferentPIDDoesNotInferUntilDelegation(t *testing.T) {
	selection := launchSelection{executable: "dolphin", pid: 1234}
	info := window.Info{NativeID: "new", PID: 4321, Class: "org.kde.dolphin"}
	if selection.matches(info) {
		t.Fatal("different PID accepted before successful forwarding")
	}
	if err := selection.launcherExited(nil); err != nil || !selection.matches(info) {
		t.Fatalf("successful forwarding was not recognized: %v", err)
	}
	info.Class = "notdolphin"
	if selection.matches(info) {
		t.Fatal("substring match accepted")
	}
}

func TestWindowLaunchAfterSuccessfulExitRequiresMembershipInSurvivingGroup(t *testing.T) {
	pgid, err := syscall.Getpgid(0)
	if err != nil {
		t.Fatal(err)
	}
	group := sessionruntime.NewGroup(nil, pgid)
	selection := launchSelection{executable: "fixture", pid: pgid, group: &group}
	if err := selection.launcherExited(nil); err != nil {
		t.Fatal(err)
	}
	if !selection.matches(window.Info{PID: int32(os.Getpid()), Class: "Editor"}) {
		t.Fatal("surviving group member rejected because its class differs")
	}
	for _, pid := range []int32{0, 1 << 30} {
		if selection.matches(window.Info{PID: pid, Class: "fixture"}) {
			t.Errorf("matching class accepted without group membership for PID %d", pid)
		}
	}
}

func TestWindowLaunchLosingSurvivingGroupStopsDiscovery(t *testing.T) {
	child := exec.CommandContext(t.Context(), "cat")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	group := sessionruntime.NewGroup(child, child.Process.Pid)
	selection := launchSelection{executable: "editor", pid: group.PID(), group: &group}
	exitErr := selection.launcherExited(nil)
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	if exitErr != nil {
		t.Fatal(exitErr)
	}
	var done <-chan error
	if err := selection.checkLauncher(&done); !errors.Is(err, window.ErrWindowNotFound) {
		t.Fatalf("lost process group permitted forwarding: %v", err)
	}
}

func TestWindowLaunchAutomaticDelegationAmbiguity(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{position: true, x: 1, y: 2}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "a", Class: "org.kde.dolphin", PID: 4321}, {NativeID: "b", AppID: "dolphin", PID: 4321}}
		done := make(chan error, 1)
		done <- nil
		return launchedWindowProcess{pid: 1234, done: done}, nil
	})
	if !errors.Is(err, perfuncted.ErrWindowAmbiguous) || len(manager.calls) != 0 {
		t.Fatalf("ambiguous delegation accepted: %v %v", err, manager.calls)
	}
}

type revertingLaunchResizeManager struct {
	*launchTestManager
	attempts int
	revert   bool
}

func (m *revertingLaunchResizeManager) ResizeByID(ctx context.Context, id string, w, h int) error {
	m.attempts++
	m.revert = m.attempts == 1
	return m.launchTestManager.ResizeByID(ctx, id, w, h)
}

func (m *revertingLaunchResizeManager) InfoByID(ctx context.Context, id string) (window.Info, error) {
	info, err := m.launchTestManager.InfoByID(ctx, id)
	if m.revert {
		m.revert = false
		for i := range m.windows {
			if m.windows[i].StableID() == id {
				m.windows[i].W, m.windows[i].H = 700, 500
			}
		}
	}
	return info, err
}

func TestWindowLaunchMaximizedSize(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opts  windowLaunchOptions
		calls []string
	}{
		{"different size", windowLaunchOptions{size: true, w: 900, h: 600}, []string{"restore:new", "resize:new"}},
		{"same size", windowLaunchOptions{size: true, w: 1024, h: 736}, []string{"resize:new"}},
		{"focus only", windowLaunchOptions{activate: true}, []string{"activate:new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &launchTestManager{windows: []window.Info{{NativeID: "old", Class: "dolphin", Maximized: true}}}
				session := pftest.New(nil, nil, m, nil)
				defer session.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				got, err := launchWindow(ctx, session, []string{"dolphin"}, tc.opts, func(context.Context, []string, []string) (launchedWindowProcess, error) {
					m.windows = append(m.windows, window.Info{NativeID: "new", Class: "dolphin", Maximized: true, W: 1024, H: 736})
					return launchedWindowProcess{}, nil
				})
				if err != nil || got.ID != "new" || !tc.opts.matchesPreparedWindow(got.Window) || !slices.Equal(m.calls, tc.calls) {
					t.Fatalf("result=%+v err=%v calls=%v", got, err, m.calls)
				}
			})
		})
	}
}

func TestWindowLaunchRecoversRevertedResizeOnce(t *testing.T) {
	manager := &revertingLaunchResizeManager{launchTestManager: &launchTestManager{}}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	got, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{size: true, w: 800, h: 600, position: true, x: 40, y: 50}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin", W: 700, H: 500}}
		return launchedWindowProcess{}, nil
	})
	if err != nil || got.ID != "new" || got.Window.W != 800 || got.Window.H != 600 || got.Window.X != 40 || got.Window.Y != 50 ||
		!slices.Equal(manager.calls, []string{"resize:new", "resize:new", "move:new"}) {
		t.Fatalf("resize recovery did not converge on the same window: %+v %v %v", got, err, manager.calls)
	}
}

// The last list may contain another matching app window that was not eligible
// until the direct launcher exited. Check the entire list under the new policy.
func TestWindowLaunchRechecksAllCandidatesOnDelegation(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{position: true, x: 10, y: 20}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "direct", Class: "dolphin", PID: 1234}}
		reads := 0
		manager.nextList = func() {
			reads++
			if reads == 2 {
				time.Sleep(launchStabilization)
				manager.windows = append(manager.windows, window.Info{NativeID: "forwarded", Class: "dolphin", PID: 4321})
				done <- nil
			}
		}
		return launchedWindowProcess{pid: 1234, done: done}, nil
	})
	if !errors.Is(err, perfuncted.ErrWindowAmbiguous) || len(manager.calls) != 0 {
		t.Fatalf("delegation widened selection without rechecking: %v %v", err, manager.calls)
	}
}

func TestWindowLaunchRechecksOwnershipAfterSuccessfulExitDuringResize(t *testing.T) {
	pgid, err := syscall.Getpgid(0)
	if err != nil {
		t.Fatal(err)
	}
	group := sessionruntime.NewGroup(nil, pgid)
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	start := func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "editor"}}
		manager.beforeInfo = func() {
			if len(manager.calls) > 0 {
				manager.beforeInfo = nil
				done <- nil
			}
		}
		return launchedWindowProcess{pid: pgid, group: &group, done: done}, nil
	}
	opts := windowLaunchOptions{size: true, w: 800, h: 600, position: true, x: 10, y: 20}
	got, err := launchWindow(ctx, session, []string{"editor"}, opts, start)
	if !errors.Is(err, window.ErrWindowNotFound) || got.ID != "" || !slices.Equal(manager.calls, []string{"resize:new"}) {
		t.Fatalf("unverified window after exit: %+v %v actions=%v", got, err, manager.calls)
	}
}

func TestWindowLaunchChecksLauncherDuringPreparation(t *testing.T) {
	for _, phase := range []string{"initial-info", "after-resize"} {
		t.Run(phase, func(t *testing.T) {
			manager := &launchTestManager{}
			session := pftest.New(nil, nil, manager, nil)
			defer session.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			failure := errors.New("launcher failed after discovery")
			_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{
				size: true, w: 800, h: 600, position: true, x: 10, y: 20,
			}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
				manager.windows = []window.Info{{NativeID: "new", Class: "dolphin", PID: 1234}}
				manager.beforeInfo = func() {
					if phase == "initial-info" || len(manager.calls) > 0 {
						manager.beforeInfo = nil
						done <- failure
					}
				}
				return launchedWindowProcess{pid: 1234, done: done}, nil
			})
			var want []string
			if phase == "after-resize" {
				want = []string{"resize:new"}
			}
			if !errors.Is(err, failure) || !strings.Contains(err.Error(), "window new") || !slices.Equal(manager.calls, want) {
				t.Fatalf("late failure ignored: %v mutations=%v want=%v", err, manager.calls, want)
			}
		})
	}
}

// Discovery already refreshes the selected stable handle. With no
// preparation requested, a second immediate Info call is redundant.
func TestWindowLaunchDiscoveryOnlyInfoReads(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	reads := 0
	got, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin", W: 700, H: 500}}
		manager.beforeInfo = func() { reads++ }
		return launchedWindowProcess{}, nil
	})
	if err != nil || got.ID != "new" || got.Window.W != 700 || len(manager.calls) != 0 {
		t.Fatalf("launch failed: %+v %v %v", got, err, manager.calls)
	}
	if reads != 1 {
		t.Fatalf("want one fresh metadata read, got %d", reads)
	}
}

func TestWindowLaunchActivationChecksCurrentFocus(t *testing.T) {
	for _, tc := range []struct {
		name             string
		activeAfterQuery bool
		wantActivation   []string
	}{
		{name: "already focused", activeAfterQuery: true},
		{name: "focus changed", wantActivation: []string{"activate:editor"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := &launchTestManager{windows: []window.Info{{NativeID: "editor", PID: 123, Active: true}}}
			session := pftest.New(nil, nil, manager, nil)
			defer session.Close()
			windows, err := session.Windows().List()
			if err != nil || len(windows) != 1 {
				t.Fatalf("fixture windows=%v err=%v", windows, err)
			}
			manager.windows[0].Active = tc.activeAfterQuery
			info, err := prepareLaunchWindow(t.Context(), windows[0], windowLaunchOptions{activate: true}, func() error { return nil })
			if err != nil || !info.Active || !slices.Equal(manager.calls, tc.wantActivation) {
				t.Fatalf("info=%+v calls=%v err=%v", info, manager.calls, err)
			}
		})
	}
}

func TestWindowLaunchSizeOnlyDoesNotRestabilize(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	reads := 0
	got, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{size: true, w: 800, h: 600}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin", W: 700, H: 500}}
		manager.beforeInfo = func() {
			if len(manager.calls) > 0 {
				reads++
			}
		}
		return launchedWindowProcess{}, nil
	})
	if err != nil || got.Window.W != 800 || got.Window.H != 600 || !slices.Equal(manager.calls, []string{"resize:new"}) {
		t.Fatalf("launch failed: %+v %v %v", got, err, manager.calls)
	}
	// A 250ms stabilization sampled every 100ms takes four reads
	// on an idle machine; allow one extra for scheduling jitter.
	if reads > 5 {
		t.Fatalf("redundant post-resize observations: %d", reads)
	}
	t.Logf("post-resize metadata reads: %d", reads)
}

func BenchmarkWindowLaunchPreparation(b *testing.B) {
	for _, mode := range []string{"none", "size", "size-and-position"} {
		b.Run(mode, func(b *testing.B) {
			totalReads := 0
			for i := 0; i < b.N; i++ {
				manager := &launchTestManager{windows: []window.Info{{NativeID: "new", Class: "dolphin", W: 700, H: 500}}}
				session := pftest.New(nil, nil, manager, nil)
				windows, err := session.Windows().List()
				if err != nil || len(windows) != 1 {
					b.Fatalf("fixture: %v %v", windows, err)
				}
				reads := 0
				manager.beforeInfo = func() { reads++ }
				opts := windowLaunchOptions{size: mode != "none", w: 800, h: 600, position: mode == "size-and-position", x: 40, y: 50}
				if _, err := prepareLaunchWindow(context.Background(), windows[0], opts, func() error { return nil }); err != nil {
					b.Fatal(err)
				}
				totalReads += reads
				if err := session.Close(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(totalReads)/float64(b.N), "info-reads/op")
		})
	}
}

// An explicit selector is independent of the PID. A successful launcher
// exit must not reset its already observed stabilization interval.
func TestWindowLaunchExplicitSelectorExitDoesNotRestabilize(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	reads := 0
	got, err := launchWindow(ctx, session, []string{"wrapper"}, windowLaunchOptions{match: window.Match{Class: "dolphin"}}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin", PID: 4321}}
		manager.nextList = func() {
			reads++
			if reads == 2 {
				time.Sleep(launchStabilization)
				done <- nil
			}
		}
		return launchedWindowProcess{pid: 1234, done: done}, nil
	})
	if err != nil || got.ID != "new" || reads != 2 {
		t.Fatalf("explicit selection restarted discovery: %+v %v lists=%d", got, err, reads)
	}
}

// A launcher error wrapping DeadlineExceeded is not a resize observation
// timeout. Retrying would consume the original failure and report success.
func TestWindowLaunchDoesNotRetryLauncherDeadline(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{size: true, w: 800, h: 600}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin", PID: 1234}}
		manager.beforeInfo = func() {
			if len(manager.calls) > 0 {
				manager.beforeInfo = nil
				done <- context.DeadlineExceeded
			}
		}
		return launchedWindowProcess{pid: 1234, done: done}, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "launcher exited") || !slices.Equal(manager.calls, []string{"resize:new"}) {
		t.Fatalf("launcher deadline lost or retried: %v mutations=%v", err, manager.calls)
	}
}

// When the first verification deadline and an unrelated failure coincide,
// only a genuine unsettled-geometry observation is eligible for retry.
func TestWindowLaunchCoincidentDeadlineDoesNotRetry(t *testing.T) {
	for _, source := range []string{"launcher", "metadata"} {
		t.Run(source, func(t *testing.T) {
			manager := &launchTestManager{windows: []window.Info{{NativeID: "new", Class: "dolphin", W: 700, H: 500}}}
			session := pftest.New(nil, nil, manager, nil)
			defer session.Close()
			windows, err := session.Windows().List()
			if err != nil || len(windows) != 1 {
				t.Fatalf("fixture: %v %v", windows, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			failed := false
			checkLauncher := func() error {
				if source == "launcher" && !failed && len(manager.calls) > 0 {
					failed = true
					// The bounded verification context has already been
					// created. Deliver the failure after its deadline.
					time.Sleep(1100 * time.Millisecond)
					return context.DeadlineExceeded
				}
				return nil
			}
			if source == "metadata" {
				manager.beforeInfo = func() {
					if !failed && len(manager.calls) > 0 {
						failed = true
						time.Sleep(1100 * time.Millisecond)
					}
				}
			}
			_, err = resizeLaunchWindow(ctx, windows[0], windowLaunchOptions{size: true, w: 800, h: 600}, checkLauncher)
			if !failed || !errors.Is(err, context.DeadlineExceeded) || !slices.Equal(manager.calls, []string{"resize:new"}) {
				t.Fatalf("coincident %s deadline lost or retried: %v mutations=%v", source, err, manager.calls)
			}
		})
	}
}

type gridLaunchManager struct{ *launchTestManager }

func (m *gridLaunchManager) ResizeByID(ctx context.Context, id string, w, h int) error {
	if w != 900 || h != 600 {
		return errors.New("expected 900x600 resize")
	}
	if grid := contextutil.LaunchGrid(ctx); grid != nil {
		*grid = image.Pt(898, 600)
	}
	return m.launchTestManager.ResizeByID(ctx, id, 898, 600)
}

func TestWindowLaunchAcceptsOnlyDeclaredGridSize(t *testing.T) {
	manager := &gridLaunchManager{&launchTestManager{}}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	opts := windowLaunchOptions{size: true, w: 900, h: 600, position: true, x: 100, y: 50, activate: true}
	got, err := launchWindow(ctx, session, []string{"xterm"}, opts, func(context.Context, []string, []string) (launchedWindowProcess, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "XTerm", W: 500, H: 400}}
		return launchedWindowProcess{}, nil
	})
	if err != nil || got.Window.W != 898 || got.Window.H != 600 || got.Window.X != 100 || got.Window.Y != 50 || !got.Window.Active || !slices.Equal(manager.calls, []string{"resize:new", "move:new", "activate:new"}) {
		t.Fatalf("launch: %+v %v %v", got, err, manager.calls)
	}
	if opts.matchesPreparedWindow(got.Window) {
		t.Fatal("accepted rounded size without hints")
	}
	opts.grid = image.Pt(898, 600)
	for _, invalid := range []window.Info{
		{W: 899, H: 600, X: 100, Y: 50, Active: true},
		{W: 898, H: 600, X: 99, Y: 50, Active: true},
		{W: 898, H: 600, X: 100, Y: 50},
	} {
		if opts.matchesPreparedWindow(invalid) {
			t.Fatalf("accepted %+v", invalid)
		}
	}
}

func TestWindowLaunchRejectsUndeclaredRounding(t *testing.T) {
	for _, tc := range []struct {
		args []string
		w, h int
		hint bool
	}{
		{[]string{"/usr/bin/foot"}, 898, 599, true},
		{[]string{"foot", "--override=resize-by-cells=no"}, 898, 599, false},
		{[]string{"foot", "-o", "resize-by-cells=no"}, 898, 599, false},
		{[]string{"editor"}, 898, 599, false},
		{[]string{"foot"}, 0, 599, false},
		{[]string{"foot"}, 898, 0, false},
		{[]string{"foot"}, 902, 603, false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &launchTestManager{}
				session := pftest.New(nil, nil, m, nil)
				defer session.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				opts := windowLaunchOptions{size: true, w: 901, h: 603, activate: true}
				_, err := launchWindow(ctx, session, tc.args, opts, func(context.Context, []string, []string) (launchedWindowProcess, error) {
					m.windows = []window.Info{{NativeID: "new", AppID: filepath.Base(tc.args[0])}}
					m.beforeInfo = func() { m.windows[0].W, m.windows[0].H = tc.w, tc.h }
					return launchedWindowProcess{}, nil
				})
				if !errors.Is(err, errLaunchGeometryUnsettled) || !errors.Is(err, context.DeadlineExceeded) ||
					!strings.Contains(err.Error(), "window new") || !strings.Contains(err.Error(), fmt.Sprintf("requested 901x603, observed %dx%d", tc.w, tc.h)) ||
					strings.Contains(err.Error(), "resize-by-cells=no") != tc.hint || !slices.Equal(m.calls, []string{"resize:new", "resize:new"}) {
					t.Fatalf("unexpected resize: %v %v", m.calls, err)
				}
			})
		})
	}
}

func TestWindowLaunchRefusesMissingIdentity(t *testing.T) {
	for _, existing := range []bool{false, true} {
		m := &launchTestManager{}
		missing := window.Info{Class: "app"}
		if existing {
			m.windows = []window.Info{missing}
		}
		session := pftest.New(nil, nil, m, nil)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		started := false
		_, err := launchWindow(ctx, session, []string{"app"}, windowLaunchOptions{activate: true}, func(context.Context, []string, []string) (launchedWindowProcess, error) {
			started = true
			m.windows = []window.Info{missing}
			return launchedWindowProcess{}, nil
		})
		cancel()
		session.Close()
		if err == nil || !strings.Contains(err.Error(), "identity") || started == existing || len(m.calls) != 0 {
			t.Fatalf("existing=%v, started=%v, calls=%v, error=%v", existing, started, m.calls, err)
		}
	}
}

type driftingLaunchManager struct{ *gridLaunchManager }

func (m *driftingLaunchManager) MoveByID(ctx context.Context, id string, x, y int) error {
	m.windows[0].W--
	return m.launchTestManager.MoveByID(ctx, id, x, y)
}

func TestWindowLaunchLimitsRoundingToResize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &driftingLaunchManager{&gridLaunchManager{&launchTestManager{}}}
		session := pftest.New(nil, nil, m, nil)
		defer session.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		opts := windowLaunchOptions{size: true, w: 900, h: 600, position: true, x: 100, y: 50}
		_, err := launchWindow(ctx, session, []string{"xterm"}, opts, func(context.Context, []string, []string) (launchedWindowProcess, error) {
			m.windows = []window.Info{{NativeID: "new", Class: "XTerm"}}
			return launchedWindowProcess{}, nil
		})
		if !errors.Is(err, errLaunchGeometryUnsettled) || !errors.Is(err, context.DeadlineExceeded) ||
			!slices.Equal(m.calls, []string{"resize:new", "move:new"}) || !strings.Contains(err.Error(), "requested 898x600, observed 897x600") {
			t.Fatalf("size changed after move: %v %v", m.calls, err)
		}
	})
}
