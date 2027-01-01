//go:build integration && linux

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestReleaseLaunchScript(t *testing.T) {
	s := mustSuite(t)
	binary := integrationCLIBinary(t)
	dir := t.TempDir()
	environment := env.Merge(s.rt.EnvList(), "XDG_CONFIG_HOME="+filepath.Join(dir, "config"),
		"XDG_CACHE_HOME="+filepath.Join(dir, "cache"), "XDG_DATA_HOME="+filepath.Join(dir, "data"))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	run := func(script string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = environment
		cmd.Stdin = strings.NewReader(script)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("pf %v: %v: %s", args, err, stderr.String())
		}
		return out
	}
	target := filepath.Join(dir, "launch-script-target.txt")
	decoy := filepath.Join(dir, "launch-script-decoy.txt")
	for _, path := range []string{target, decoy} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	registerCleanup := func(raw []byte) {
		t.Helper()
		var result struct {
			Window window.Info `json:"window"`
		}
		if err := json.Unmarshal(raw, &result); err != nil || result.Window.PID <= 0 {
			t.Fatalf("invalid fixture window: %s (%v)", raw, err)
		}
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			process, err := os.FindProcess(int(result.Window.PID))
			if err != nil {
				t.Error(err)
				return
			}
			if err := process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Error(err)
			}
			if err := waitReleaseLaunchProcessExit(cleanup, result.Window.PID); err != nil {
				t.Error(err)
			}
		})
	}
	registerCleanup(run("", "launch", "--activate", "--json", "--", "featherpad", "--standalone", decoy))
	const text = "script launch saved this"
	script := fmt.Sprintf("launch --json -- featherpad --standalone %q\nwindow activate\ntype %q\nkey {ctrl+s}\n", target, text)
	run(script, "run", "--check", "-")
	start := time.Now()
	registerCleanup(run(script, "run", "-"))
	for {
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) == text+"\n" || string(got) == text {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("launched editor did not save exact text: %q", got)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got, err := os.ReadFile(decoy); err != nil || len(got) != 0 {
		t.Fatalf("decoy changed: %q (%v)", got, err)
	}
	t.Logf("one invocation from launch to exact save in %s", time.Since(start))
}

// Run the actual CLI in the isolated X11 or native Wayland release desktop.
// Independent subsequent listings verify lifetime, stable identity and geometry.
func certifyReleaseLaunch(ctx context.Context, t *testing.T, s *suite, binary string) {
	t.Helper()
	dir := t.TempDir()
	environment := env.Merge(s.rt.EnvList(), "XDG_CONFIG_HOME="+filepath.Join(dir, "config"),
		"XDG_CACHE_HOME="+filepath.Join(dir, "cache"), "XDG_DATA_HOME="+filepath.Join(dir, "data"))
	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = environment
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("pf %v: %v: %s", args, err, stderr.String())
		}
		return out
	}
	type launchResult struct {
		ID     string      `json:"id"`
		Window window.Info `json:"window"`
	}
	launch := func(name, x, y, w, h string) launchResult {
		t.Helper()
		path := filepath.Join(dir, name+".txt")
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		var got launchResult
		if err := json.Unmarshal(run("launch", "--x", x, "--y", y, "--w", w, "--h", h, "--activate", "--json", "--", "featherpad", "--standalone", path), &got); err != nil || got.ID == "" || got.Window.StableID() != got.ID {
			t.Fatalf("bad launch: %+v %v", got, err)
		}
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(cleanupCtx, binary, "window", "close", "--id", got.ID)
			cmd.Env = environment
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("close launched fixture %s: %v %s", got.ID, err, out)
			}
			// close-id only acknowledges the window-manager request. The
			// detached editor can still write its settings while exiting.
			// Wait before TempDir's cleanup removes its private profile.
			if err := waitReleaseLaunchProcessExit(cleanupCtx, got.Window.PID); err != nil {
				t.Errorf("wait for launched fixture %s (pid %d): %v", got.ID, got.Window.PID, err)
			}
		})
		return got
	}
	first := launch("launch-first", "40", "50", "740", "520")
	second := launch("launch-second", "150", "120", "800", "560")
	if first.ID == second.ID {
		t.Fatal("launch reused old window ID")
	}
	var rows []window.Info
	if err := json.Unmarshal(run("window", "list", "--json"), &rows); err != nil {
		t.Fatal(err)
	}
	actual := map[string]window.Info{}
	for _, row := range rows {
		actual[row.StableID()] = row
	}
	old, ok := actual[first.ID]
	if !ok || old.X != 40 || old.Y != 50 || old.W != 740 || old.H != 520 {
		t.Fatalf("old window moved/disappeared: %+v", old)
	}
	current, ok := actual[second.ID]
	if !ok || current.X != 150 || current.Y != 120 || current.W != 800 || current.H != 560 || !current.Active {
		t.Fatalf("new window geometry/focus not observed: %+v", current)
	}
	// A separate command consumes the returned stable ID.
	run("window", "geometry", "--id", second.ID)
}

// The fixture is a standalone local Linux process. A zombie has already
// finished all writes even if its new parent has not reaped it yet.
func waitReleaseLaunchProcessExit(ctx context.Context, pid int32) error {
	if pid <= 0 {
		return errors.New("standalone fixture has no process ID")
	}
	path := fmt.Sprintf("/proc/%d/stat", pid)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		stat, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if err != nil {
			return err
		}
		// comm is enclosed in parentheses and may itself contain spaces
		// and parentheses. The state is the first field after the last ).
		end := bytes.LastIndexByte(stat, ')')
		if end < 0 || end+2 >= len(stat) {
			return fmt.Errorf("malformed process stat for pid %d", pid)
		}
		if state := stat[end+2]; state == 'Z' || state == 'X' {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
