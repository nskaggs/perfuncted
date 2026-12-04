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
	windows []window.Info
	calls   []string
}

func (m *launchTestManager) SupportedOperations() []string {
	return []string{"discover", "info", "resize", "move", "activate"}
}
func (m *launchTestManager) List(ctx context.Context) ([]window.Info, error) {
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
