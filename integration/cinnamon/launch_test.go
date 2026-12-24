//go:build linux && cinnamon

package cinnamon_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/window"
)

// Each desktop gets its own X server, session bus, runtime directory and home.
// Only the nested compositor sees DISPLAY in the Wayland case.
func TestCinnamonLaunch(t *testing.T) {
	pf := os.Getenv("PF_BINARY")
	if pf == "" {
		pf = filepath.Join(t.TempDir(), "pf")
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", pf, "../../cmd/pf").CombinedOutput(); err != nil {
			t.Fatalf("build pf: %v\n%s", err, out)
		}
	}
	for _, mode := range []string{"x11", "wayland"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			rt := t.TempDir()
			if err := os.Chmod(rt, 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "xvfb-run", "-a", "-s", "-screen 0 1920x1080x24", "dbus-run-session", "--", os.Args[0], "-test.run=^TestIsolatedDesktop$", "-test.v", "-test.timeout=2m")
			cmd.Dir = home
			cmd.Env = []string{"PF_CINNAMON_CHILD=1", "PATH=" + os.Getenv("PATH"), "HOME=" + home, "XDG_RUNTIME_DIR=" + rt, "PF_BINARY=" + pf,
				"XDG_SESSION_TYPE=" + mode, "XDG_CURRENT_DESKTOP=X-Cinnamon", "GSETTINGS_BACKEND=keyfile",
				"LIBGL_ALWAYS_SOFTWARE=1", "MUTTER_DEBUG_DUMMY_MODE_SPECS=1920x1080@30", "LC_ALL=C"}
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestIsolatedDesktop(t *testing.T) {
	if os.Getenv("PF_CINNAMON_CHILD") != "1" {
		t.Skip("run through TestCinnamonLaunch")
	}
	for _, setting := range []string{"org.cinnamon desktop-effects false", "org.cinnamon.desktop.interface enable-animations false", "org.cinnamon enabled-applets []"} {
		if out, err := exec.CommandContext(t.Context(), "gsettings", append([]string{"set"}, strings.Fields(setting)...)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", setting, err, out)
		}
	}
	args := []string{"--sm-disable", "--x11"}
	wayland := os.Getenv("XDG_SESSION_TYPE") == "wayland"
	if wayland {
		args = []string{"--sm-disable", "--wayland", "--nested", "--no-x11"}
	}
	desktop := exec.CommandContext(t.Context(), "cinnamon", args...)
	desktop.Stderr = os.Stderr
	if err := desktop.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = desktop.Process.Kill(); _ = desktop.Wait() })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for {
		out, err := exec.CommandContext(ctx, "gdbus", "call", "--session", "-d", "org.Cinnamon", "-o", "/org/Cinnamon", "-m", "org.Cinnamon.GetRunState").CombinedOutput()
		if err == nil && strings.TrimSpace(string(out)) == "(2,)" {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("Cinnamon did not reach RUNNING: %v %s", err, out)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if wayland {
		t.Setenv("WAYLAND_DISPLAY", "wayland-0")
		t.Setenv("GDK_BACKEND", "wayland")
		if err := os.Unsetenv("DISPLAY"); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("Nemo", func(t *testing.T) { checkLaunch(t, 1600, 900, 1, 1, "nemo", "--no-desktop", os.Getenv("HOME")) })
	if !wayland {
		t.Run("Xterm", func(t *testing.T) { checkLaunch(t, 900, 600, 6, 13, "xterm", "-fn", "fixed", "-T", "Grid") })
	}
}

func checkLaunch(t *testing.T, w, h, cellW, cellH int, app ...string) {
	t.Helper()
	run := func(result any, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Getenv("PF_BINARY"), args...)
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("pf %v: %v", args, err)
		}
		if err := json.Unmarshal(out, result); err != nil {
			t.Fatalf("pf %v: %v %s", args, err, out)
		}
	}
	var launched struct {
		ID     string
		Window window.Info
	}
	args := append([]string{"launch", "--json", "--activate", "--timeout", "35s", "--x", "100", "--y", "50", "--w", fmt.Sprint(w), "--h", fmt.Sprint(h), "--"}, app...)
	run(&launched, args...)
	got := launched.Window
	if launched.ID == "" || got.StableID() != launched.ID || !strings.EqualFold(got.Class, app[0]) || !got.Active || got.X != 100 || got.Y != 50 || got.W > w || w-got.W >= cellW || got.H > h || h-got.H >= cellH {
		t.Fatalf("unexpected launch: %+v", launched)
	}
	var active window.Info
	run(&active, "window", "active", "--json")
	if active.StableID() != launched.ID || !active.Active || active.X != got.X || active.Y != got.Y || active.W != got.W || active.H != got.H {
		t.Fatalf("launch %+v, subsequent active window %+v", launched, active)
	}
	t.Logf("%s %s at (%d,%d), %dx%d, active", got.Class, launched.ID, got.X, got.Y, got.W, got.H)
}
