//go:build linux && nativedesktop

package native_test

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/window"
)

type launchDesktop struct {
	name, desktop, wm string
	wayland           bool
	app               []string
}

var launchDesktops = []launchDesktop{
	{"Cinnamon-X11", "X-Cinnamon", "cinnamon", false, []string{"nemo", "--no-desktop"}},
	{"Xfce-X11", "XFCE", "xfwm4", false, []string{"thunar"}},
	{"MATE-X11", "MATE", "marco", false, []string{"caja", "--no-desktop"}},
	{"LXQt-X11", "LXQt", "openbox", false, []string{"pcmanfm-qt"}},
	{"KDE-X11", "KDE", "kwin_x11", false, []string{"featherpad", "--standalone"}},
	{"Cinnamon-Wayland", "X-Cinnamon", "cinnamon", true, []string{"nemo", "--no-desktop"}},
	{"Sway", "sway", "sway", true, []string{"featherpad", "--standalone"}},
	{"GNOME", "GNOME", "gnome-shell", true, []string{"featherpad", "--standalone"}},
	{"KDE-Wayland", "KDE", "kwin_wayland", true, []string{"featherpad", "--standalone"}},
	{"LXQt-KWin", "LXQt:kwin_wayland", "kwin_wayland", true, []string{"pcmanfm-qt"}},
	{"LXQt-Sway", "LXQt:sway:wlroots", "sway", true, []string{"pcmanfm-qt"}},
	{"Xfce-Sway", "XFCE", "sway", true, []string{"thunar"}},

	{"Caja-Xwayland", "sway", "sway", true, []string{"caja", "--no-desktop"}},
	{"Xfce-Labwc", "XFCE", "labwc", true, []string{"thunar"}},
	{"LXQt-Labwc", "LXQt:labwc:wlroots", "labwc", true, []string{"pcmanfm-qt"}},
}

func TestDesktopLaunch(t *testing.T) {
	if flag.Arg(0) == "launch-child" {
		for _, session := range launchDesktops {
			if session.name == flag.Arg(1) {
				session.check(t)
				return
			}
		}
		t.Fatal("unknown private launch session")
	}
	pf := os.Getenv("PF_BINARY")
	if pf == "" {
		pf = filepath.Join(t.TempDir(), "pf")
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", pf, "../../cmd/pf").CombinedOutput(); err != nil {
			t.Fatalf("build pf: %v\n%s", err, out)
		}
	}
	for _, session := range launchDesktops {
		t.Run(session.name, func(t *testing.T) { session.isolate(t, pf) })
	}
}

func (s launchDesktop) isolate(t *testing.T, pf string) {
	// Short paths leave room for compositor and D-Bus socket names.
	home, err := os.MkdirTemp("/tmp", "pf-launch-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"dbus-run-session", "--", exe, "-test.run=^TestDesktopLaunch$", "-test.v", "-test.timeout=2m", "--", "launch-child", s.name}
	if !s.wayland || s.wm == "cinnamon" {
		args = append([]string{"xvfb-run", "-a", "-s", "-screen 0 1920x1080x24"}, args...)
	}
	cmd := exec.CommandContext(t.Context(), args[0], args[1:]...)
	kind := "x11"
	if s.wayland {
		kind = "wayland"
	}
	cmd.Env = []string{"HOME=" + home, "XDG_RUNTIME_DIR=" + home, "XDG_DATA_HOME=" + home + "/data", "XDG_CONFIG_HOME=" + home + "/config",
		"PATH=" + os.Getenv("PATH"), "PF_BINARY=" + pf, "XDG_CURRENT_DESKTOP=" + s.desktop, "XDG_SESSION_TYPE=" + kind,
		"LIBGL_ALWAYS_SOFTWARE=1", "GALLIUM_DRIVER=llvmpipe", "GSETTINGS_BACKEND=keyfile", "LANG=C.UTF-8",
		"__EGL_VENDOR_LIBRARY_FILENAMES=/usr/share/glvnd/egl_vendor.d/50_mesa.json"}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}

func (s launchDesktop) setup(t *testing.T) {
	home := os.Getenv("HOME")
	if home == "" || os.Getenv("XDG_RUNTIME_DIR") != home || os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" || os.Getenv("PF_BINARY") == "" {
		t.Fatal("missing private session")
	}
	if s.wayland && s.wm != "cinnamon" {
		t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	}
	switch s.wm {
	case "gnome-shell":
		startGNOME(t)
	case "sway":
		if s.name == "Caja-Xwayland" {
			sway(t, true)
			t.Setenv("GDK_BACKEND", "x11")
			return
		}
		sway(t, false)
	case "kwin_wayland":
		t.Setenv("QT_QPA_PLATFORM", "offscreen")
		start(t, s.wm, "--virtual", "--socket", "wayland-0", "--width", "1600", "--height", "1000", "--no-lockscreen", "--no-kactivities")
		run(t, "gdbus", "wait", "--session", "--timeout", "12", "org.kde.KWin")
	case "labwc":
		t.Setenv("WLR_BACKENDS", "headless")
		t.Setenv("WLR_RENDERER", "pixman")
		t.Setenv("WLR_LIBINPUT_NO_DEVICES", "1")
		start(t, s.wm)
		wait(t, "Labwc socket", func() bool {
			socks, _ := filepath.Glob(home + "/wayland-?")
			if len(socks) != 1 {
				return false
			}
			t.Setenv("WAYLAND_DISPLAY", filepath.Base(socks[0]))
			return true
		})
	case "cinnamon":
		startLaunchCinnamon(t, s.wayland)
	default:
		args := map[string][]string{"xfwm4": {"--compositor=off"}, "marco": {"--no-composite"}, "openbox": {"--sm-disable"}}
		start(t, s.wm, args[s.wm]...)
		wait(t, s.wm, func() bool {
			out, err := exec.CommandContext(t.Context(), "xprop", "-root", "_NET_SUPPORTING_WM_CHECK").Output()
			return err == nil && strings.Contains(string(out), "window id # 0x")
		})
	}
	if s.wayland {
		t.Setenv("QT_QPA_PLATFORM", "wayland")
		t.Setenv("GDK_BACKEND", "wayland")
		if err := os.Unsetenv("DISPLAY"); err != nil {
			t.Fatal(err)
		}
	}
}

func startLaunchCinnamon(t *testing.T, wayland bool) {
	t.Setenv("MUTTER_DEBUG_DUMMY_MODE_SPECS", "1920x1080@30")
	run(t, "gsettings", "set", "org.cinnamon", "desktop-effects", "false")
	run(t, "gsettings", "set", "org.cinnamon.desktop.interface", "enable-animations", "false")
	run(t, "gsettings", "set", "org.cinnamon", "enabled-applets", "[]")
	if wayland {
		start(t, "cinnamon", "--sm-disable", "--wayland", "--nested", "--no-x11")
		t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	} else {
		start(t, "cinnamon", "--sm-disable", "--x11")
	}
	if out, err := exec.CommandContext(t.Context(), "gdbus", "wait", "--session", "--timeout", "20", "org.Cinnamon").CombinedOutput(); err != nil {
		t.Fatalf("Cinnamon session bus: %v %s", err, out)
	}
	wait(t, "Cinnamon RUNNING", func() bool {
		// The bus name can appear before the shell object is exported.
		out, err := exec.CommandContext(t.Context(), "gdbus", "call", "--session", "-d", "org.Cinnamon", "-o", "/org/Cinnamon", "-m", "org.Cinnamon.GetRunState").Output()
		return err == nil && strings.TrimSpace(string(out)) == "(2,)"
	})
}

func (s launchDesktop) check(t *testing.T) {
	s.setup(t)
	pf := os.Getenv("PF_BINARY")
	home := os.Getenv("HOME")
	app := s.app
	if app[0] == "featherpad" {
		path := filepath.Join(home, "editor.txt")
		if err := os.WriteFile(path, []byte("Saved document\n"), 0600); err != nil {
			t.Fatal(err)
		}
		app = append(app, path)
	} else {
		app = append(app, home)
	}
	if s.wm == "labwc" {
		checkDiscoveryOnly(t, pf, app)
		return
	}
	var first, terminal window.Info
	t.Run("application", func(t *testing.T) {
		w, h := 900, 600
		if s.wm == "cinnamon" {
			w, h = 1600, 900
		}
		first = checkPlacement(t, pf, app, w, h)
	})
	if s.wayland {
		t.Run("terminal-pixels", func(t *testing.T) {
			terminal = checkPlacement(t, pf, []string{"foot", "--override=resize-by-cells=no", "--title=Pixels"}, 901, 603)
		})
	} else {
		t.Run("Xterm", func(t *testing.T) {
			terminal = checkPlacement(t, pf, []string{"xterm", "-fn", "fixed", "-T", "Grid"}, 900, 600)
		})
	}
	if !t.Failed() {
		t.Run("retarget", func(t *testing.T) { checkPriorWindow(t, pf, first, terminal) })
	}
	if s.name == "GNOME" {
		t.Run("workspaces", func(t *testing.T) { checkGNOMEWorkspaces(t, pf) })
	}
	if s.name == "Sway" {
		t.Run("size-limit", func(t *testing.T) {
			// A compositor cap can look exactly like a terminal rounding to cells.
			run(t, "swaymsg", "floating_maximum_size 898 x 599")
			out, err := exec.CommandContext(t.Context(), pf, "launch", "--timeout", "4s", "--w", "901", "--h", "603",
				"--", "foot", "--override=resize-by-cells=no", "--title=Capped").CombinedOutput()
			if err == nil || !strings.Contains(string(out), "requested 901x603, observed 898x599") || strings.Contains(string(out), "foot.ini") {
				t.Fatalf("unexpected result for a capped window: %v %s", err, out)
			}
		})
	}
}

func checkGNOMEWorkspaces(t *testing.T, pf string) {
	t.Helper()
	inventory := func() []window.DesktopInfo {
		t.Helper()
		var desktops []window.DesktopInfo
		if err := json.Unmarshal([]byte(run(t, pf, "desktop", "list", "--json")), &desktops); err != nil {
			t.Fatal(err)
		}
		return desktops
	}
	setCount := func(count int) {
		t.Helper()
		run(t, "gsettings", "set", "org.gnome.desktop.wm.preferences", "num-workspaces", fmt.Sprint(count))
		wait(t, "requested workspace count", func() bool { return len(inventory()) == count })
	}
	run(t, "gsettings", "set", "org.gnome.mutter", "dynamic-workspaces", "false")
	run(t, "gsettings", "set", "org.gnome.desktop.wm.keybindings", "toggle-on-all-workspaces", "['<Control><Alt>9']")
	setCount(3)
	run(t, pf, "desktop", "switch", "--position", "1")
	initial := inventory()
	seen := make(map[string]bool)
	for i, desktop := range initial {
		if desktop.Position != i+1 || desktop.Current != (i == 0) || desktop.ID == "" || seen[desktop.ID] {
			t.Fatalf("unexpected initial workspace inventory: %+v", initial)
		}
		seen[desktop.ID] = true
	}

	const title = "PF workspace terminal"
	start(t, "foot", "--title="+title)
	terminalActive := func() bool {
		out, err := exec.CommandContext(t.Context(), pf, "window", "active").Output()
		return err == nil && strings.Contains(string(out), title)
	}
	wait(t, "terminal focused on the first workspace", terminalActive)
	run(t, pf, "window", "set-desktop", "--active", "--position", "2")
	wait(t, "terminal leaves the original workspace", func() bool { return !terminalActive() })
	run(t, pf, "desktop", "switch", initial[1].ID)
	wait(t, "moved terminal focused on the second workspace", terminalActive)
	if desktops := inventory(); len(desktops) != 3 || desktops[1].ID != initial[1].ID || !desktops[1].Current {
		t.Fatalf("workspace switch wasn't reflected in the inventory: %+v", desktops)
	}

	setCount(2)
	setCount(3)
	reject(t, pf, "virtual desktop not found", "desktop", "switch", initial[2].ID)
	reject(t, pf, "virtual desktop not found", "window", "set-desktop", "--active", initial[2].ID)
	if !terminalActive() {
		t.Fatal("stale workspace operation displaced the focused terminal")
	}
	if desktops := inventory(); len(desktops) != 3 || !desktops[1].Current ||
		desktops[1].ID != initial[1].ID || desktops[2].ID == "" || desktops[2].ID == initial[2].ID {
		t.Fatalf("workspace identity changed or stale switch had an effect: %+v", desktops)
	}
	checkGNOMEStickyWindow(t, pf, initial[1].ID, initial[0].ID)
}

func checkGNOMEStickyWindow(t *testing.T, pf, homeID, destinationID string) {
	t.Helper()
	var active window.Info
	if err := json.Unmarshal([]byte(run(t, pf, "window", "active", "--json")), &active); err != nil {
		t.Fatal(err)
	}
	id := active.StableID()
	bridge, err := gnomebridge.NewClientForBus(t.Context(), os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	checkAssignment := func(wantID string, wantSticky bool) {
		t.Helper()
		wait(t, "window workspace assignment", func() bool {
			_, actualID, sticky, err := bridge.GetWindowDesktop(t.Context(), id)
			return err == nil && sticky == wantSticky && actualID == wantID
		})
	}
	checkAssignment(homeID, false)
	run(t, pf, "key", "{ctrl+alt+9}")
	checkAssignment("", true)
	session, err := perfuncted.Open(perfuncted.Require(perfuncted.CapabilityWindows))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	err = session.Windows().WithContext(t.Context()).SetWindowDesktopByID(id, destinationID)
	if !errors.Is(err, perfuncted.ErrUnsupported) || errors.Is(err, perfuncted.ErrUnavailable) {
		t.Errorf("sticky window move returned %v, want unsupported", err)
	}
	checkAssignment("", true)
	run(t, pf, "key", "{ctrl+alt+9}")
	checkAssignment(homeID, false)
}

// The original handle must still address the same window after another
// launch. Exercise fresh CLI connections, including the plain title reader.
func checkPriorWindow(t *testing.T, pf string, first, terminal window.Info) {
	t.Helper()
	id := first.StableID()
	run(t, pf, "window", "activate", "--id", id, "--verify")
	var current window.Info
	if err := json.Unmarshal([]byte(run(t, pf, "window", "active", "--json")), &current); err != nil {
		t.Fatal(err)
	}
	if current.StableID() != id || !current.Active || current.X != first.X || current.Y != first.Y || current.W != first.W || current.H != first.H {
		t.Fatalf("first window changed: %+v, now %+v", first, current)
	}
	if title := strings.TrimRight(run(t, pf, "window", "active"), "\n"); title != current.Title {
		t.Fatalf("plain title %q, JSON %q", title, current.Title)
	}
	run(t, pf, "window", "close", "--id", id, "--verify")
	foundTerminal := false
	for _, other := range launchList(t, pf) {
		if other.StableID() == id {
			t.Fatalf("closed window %s still listed", id)
		}
		if other.StableID() == terminal.StableID() && other.Title == terminal.Title {
			foundTerminal = true
		}
	}
	if !foundTerminal {
		t.Fatalf("lost terminal %s after closing %s", terminal.StableID(), id)
	}
}

func launchList(t *testing.T, pf string) []window.Info {
	t.Helper()
	var windows []window.Info
	if err := json.Unmarshal([]byte(run(t, pf, "window", "list", "--json")), &windows); err != nil {
		t.Fatal(err)
	}
	return windows
}

func checkPlacement(t *testing.T, pf string, app []string, w, h int) window.Info {
	t.Helper()
	args := []string{pf, "launch", "--timeout", "10s", "--json", "--activate", "--x", "100", "--y", "50", "--w", fmt.Sprint(w), "--h", fmt.Sprint(h)}
	var launched struct {
		ID     string
		Window window.Info
	}
	if err := json.Unmarshal([]byte(run(t, append(append(args, "--"), app...)...)), &launched); err != nil {
		t.Fatal(err)
	}
	got := launched.Window
	if launched.ID == "" || launched.ID == "0" || got.StableID() != launched.ID || !got.Active || got.X != 100 || got.Y != 50 {
		t.Fatalf("unexpected placement: %+v", launched)
	}
	if !strings.EqualFold(got.Class, app[0]) && !strings.EqualFold(got.AppID, app[0]) {
		t.Fatalf("unexpected app: %+v", got)
	}
	dw, dh := 0, 0
	if app[0] == "xterm" {
		dw, dh = 5, 12
	}
	if got.W > w || w-got.W > dw || got.H > h || h-got.H > dh {
		t.Fatalf("unexpected size: %+v", got)
	}
	var active window.Info
	if err := json.Unmarshal([]byte(run(t, pf, "window", "active", "--json")), &active); err != nil {
		t.Fatal(err)
	}
	if active.StableID() != launched.ID || !active.Active || active.X != got.X || active.Y != got.Y || active.W != got.W || active.H != got.H {
		t.Fatalf("launch %+v, subsequent focus %+v", got, active)
	}
	t.Logf("%s %s at (%d,%d), %dx%d, active", app[0], launched.ID, got.X, got.Y, got.W, got.H)
	return got
}

func checkDiscoveryOnly(t *testing.T, pf string, app []string) {
	// Foreign-toplevel has no geometry requests. A rejected launch must not start the app.
	marker := filepath.Join(os.Getenv("HOME"), "unexpected")
	for op, flags := range map[string][]string{"move": {"--x", "0", "--y", "0"}, "resize": {"--w", "900", "--h", "600"}} {
		out, err := exec.CommandContext(t.Context(), pf, "launch", flags[0], flags[1], flags[2], flags[3], "--", "touch", marker).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "does not advertise "+op) {
			t.Fatalf("missing unsupported %s: %v %s", op, err, out)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("started unsupported launch")
		}
	}
	var result struct {
		ID     string
		Window window.Info
	}
	if err := json.Unmarshal([]byte(run(t, append([]string{pf, "launch", "--json", "--timeout", "8s", "--"}, app...)...)), &result); err != nil {
		t.Fatal(err)
	}
	if result.ID == "" || !strings.EqualFold(result.Window.AppID, app[0]) {
		t.Fatalf("unexpected discovery: %+v", result)
	}
	for _, w := range launchList(t, pf) {
		if w.AppID == result.Window.AppID && w.Title == result.Window.Title {
			t.Logf("discovered %s, placement refused before launch", result.Window.AppID)
			return
		}
	}
	t.Fatalf("launched application missing from fresh list: %+v", result.Window)
}
