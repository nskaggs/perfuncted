//go:build linux && nativedesktop

package native_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func kde(t *testing.T) string {
	home := os.Getenv("HOME")
	t.Setenv("XDG_CONFIG_HOME", home+"/config")
	if err := os.MkdirAll(home+"/config", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(home+"/config/kde-portals.conf", []byte("[preferred]\ndefault=kde\norg.freedesktop.impl.portal.RemoteDesktop=kde\norg.freedesktop.impl.portal.ScreenCast=kde\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(home, "display"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	x := exec.Command("Xvfb", "-displayfd", "3", "-screen", "0", "1280x800x24", "-nolisten", "tcp")
	x.ExtraFiles = []*os.File{f}
	if err := x.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.Process.Kill(); _ = x.Wait() })
	wait(t, "Xvfb", func() bool { return strings.Contains(read(f.Name()), "\n") })
	n, err := strconv.Atoi(strings.TrimSpace(read(f.Name())))
	if err != nil || n < 0 {
		t.Fatal("invalid private display")
	}
	display := ":" + strconv.Itoa(n)
	start(t, "kwin_wayland", "--x11-display", display, "--socket", "wayland-0", "--width", "1280", "--height", "800", "--no-lockscreen", "--no-kactivities")
	run(t, "gdbus", "wait", "--session", "--timeout", "12", "org.kde.KWin")
	t.Setenv("QT_QPA_PLATFORM", "wayland")
	run(t, "dbus-update-activation-environment", "XDG_CONFIG_HOME", "QT_QPA_PLATFORM", "WAYLAND_DISPLAY", "XDG_CURRENT_DESKTOP", "XDG_SESSION_TYPE")
	start(t, "pipewire")
	for _, name := range []string{"org.freedesktop.impl.portal.desktop.kde", "org.freedesktop.portal.Desktop"} {
		run(t, "gdbus", "wait", "--session", "--timeout", "12", "--activate="+name, name)
	}
	return display
}

func consent(t *testing.T, pf, display string, approve bool) {
	t.Helper()
	out, err := portalInput(t, pf, display, approve, "click --x 200 --y 200\nkey {p}{f}{enter}\n", "run", "-")
	if (err == nil) != approve || (!approve && !strings.Contains(out, "RemoteDesktop permission denied")) {
		t.Fatalf("approval %t: %v %s", approve, err, out)
	}
	t.Log(out)
}

func portalInput(t *testing.T, pf, display string, approve bool, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, pf, append([]string{"--input-backend", "remote-desktop"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	// The outer pointer is confined to this test's private Xvfb server.
	// Refuse unfamiliar dialog layouts rather than guessing button locations.
	dialog := run(t, pf, "window", "wait", "Remote Control")
	geometry := run(t, pf, "window", "geometry", "--window", "Remote Control", "--json")
	if !strings.Contains(dialog, "app_id=xdg-desktop-portal-kde\t") || !strings.Contains(geometry, `"geometry":{"h":219,"w":415,"x":432,"y":290}`) || strings.TrimSpace(run(t, pf, "window", "active")) != "Remote Control" {
		t.Fatalf("unexpected consent window %s %s", dialog, geometry)
	}
	x := "790"
	if approve {
		x = "697"
	}
	run(t, "env", "DISPLAY="+display, "xdotool", "mousemove", x, "476", "click", "1")
	err := cmd.Wait()
	if ctx.Err() != nil {
		t.Fatalf("portal input timed out: %v: %s", err, out.String())
	}
	return out.String(), err
}
