package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/window"
)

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
	return []string{"discover", "info", "resize", "move", "activate"}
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
	return m.change(id, "resize", func(info *window.Info) { info.W, info.H = w, h })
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
	start := func(_ context.Context, args, _ []string) (<-chan error, error) {
		if !slices.Equal(args, []string{"dolphin", "--new-window"}) {
			t.Fatalf("launch arguments: %v", args)
		}
		// Existing window whose class/title now also matches must not be selected.
		manager.windows[1].Title = "Dolphin"
		manager.windows[1].Class = "org.kde.dolphin"
		manager.windows = append(manager.windows, window.Info{NativeID: "new", Class: "org.kde.dolphin", Title: "Dolphin", PID: 123, W: 800, H: 600})
		done := make(chan error, 1)
		done <- nil // D-Bus forwarding launcher exits successfully.
		return done, nil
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

func TestWindowLaunchRejectsAmbiguityAndDoesNotMutate(t *testing.T) {
	manager := &launchTestManager{}
	open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, manager, nil), nil }
	start := func(context.Context, []string, []string) (<-chan error, error) {
		manager.windows = []window.Info{{NativeID: "a", Class: "dolphin"}, {NativeID: "b", Class: "dolphin"}}
		return nil, nil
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
		{"--", "dolphin"},
		{"--match", "active", "--", "dolphin"},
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
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{Class: "dolphin"}}, func(context.Context, []string, []string) (<-chan error, error) { return nil, nil })
	if !errors.Is(err, context.DeadlineExceeded) || len(manager.calls) != 0 {
		t.Fatalf("existing window selected or bad error: %v %v", err, manager.calls)
	}
}

func TestWindowLaunchDetachedProcessSurvivesCancellation(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "launched")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, err := startWindowProcess(ctx, []string{"/bin/sh", "-c", "sleep 0.1; printf alive > \"$1\"", "sh", marker}, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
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
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{Class: "dolphin"}}, func(context.Context, []string, []string) (<-chan error, error) {
		done := make(chan error, 1)
		done <- failure
		return done, nil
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
	}, func(context.Context, []string, []string) (<-chan error, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin", W: 800, H: 600}}
		return nil, nil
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
			got, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{Class: "dolphin"}, position: true, x: 100, y: 50}, func(context.Context, []string, []string) (<-chan error, error) {
				reads := 0
				manager.windows = []window.Info{{NativeID: "splash", Class: "dolphin"}}
				manager.nextList = func() {
					reads++
					if reads == 2 {
						manager.windows = tc.second
					}
				}
				return nil, nil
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

func TestWindowLaunchRechecksSelector(t *testing.T) {
	manager := &launchTestManager{}
	session := pftest.New(nil, nil, manager, nil)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{TitleExact: "Ready"}, position: true, x: 10, y: 20}, func(context.Context, []string, []string) (<-chan error, error) {
		manager.windows = []window.Info{{NativeID: "new", Title: "Ready", Class: "dolphin"}}
		manager.beforeInfo = func() { manager.windows[0].Title = "Not Ready" }
		return nil, nil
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
	_, err := launchWindow(ctx, session, []string{"dolphin"}, windowLaunchOptions{match: window.Match{Class: "dolphin"}, position: true, x: 10, y: 20}, func(context.Context, []string, []string) (<-chan error, error) {
		manager.windows = []window.Info{{NativeID: "new", Class: "dolphin"}}
		reads := 0
		manager.nextList = func() {
			reads++
			if reads == 2 {
				cancel()
			}
		}
		return nil, nil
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
			cmd := windowLaunchCmd(open, &cliConfig{}, func(context.Context, []string, []string) (<-chan error, error) {
				manager.windows = []window.Info{{NativeID: "new", Class: "dolphin"}}
				return nil, nil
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
