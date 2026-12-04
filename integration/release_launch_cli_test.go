//go:build integration && linux

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/window"
)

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
			cmd := exec.CommandContext(cleanupCtx, binary, "window", "close-id", got.ID)
			cmd.Env = environment
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("close launched fixture %s: %v %s", got.ID, err, out)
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
	if err := json.Unmarshal(run("window", "list", "--output", "json"), &rows); err != nil {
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
	run("window", "get-geometry", "--id", second.ID)
}
