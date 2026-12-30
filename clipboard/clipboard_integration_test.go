//go:build integration
// +build integration

package clipboard

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
)

func TestX11ReadReportsUnsetSelection(t *testing.T) {
	if _, err := exec.LookPath("Xvfb"); err != nil {
		t.Skip("Xvfb unavailable")
	}
	display, stop, err := x11test.StartXvfb()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, primary := range []bool{false, true} {
		value, handled, err := readX11Selection(ctx, display, primary)
		if value != "" || !handled || !errors.Is(err, ErrSelectionUnset) {
			t.Fatalf("primary=%t: value=%q handled=%t error=%v", primary, value, handled, err)
		}
	}
}

func TestOpenCapturesSessionEnv(t *testing.T) {
	runtimeDir := testutil.ShortSocketDir(t)
	socketPath := filepath.Join(runtimeDir, "wayland-77")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("Listen(unix): %v", err)
	}
	defer ln.Close()

	t.Setenv("WAYLAND_DISPLAY", "wayland-77")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(runtimeDir, "bus"))

	cb, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	wl, ok := cb.(*extCmdClipboard)
	if !ok {
		t.Fatalf("clipboard type = %T, want *extCmdClipboard", cb)
	}

	env := make(map[string]string)
	for _, kv := range wl.env {
		for i := 0; i < len(kv); i++ {
			if kv[i] == '=' {
				env[kv[:i]] = kv[i+1:]
				break
			}
		}
	}

	if got := env["WAYLAND_DISPLAY"]; got != "wayland-77" {
		t.Fatalf("WAYLAND_DISPLAY = %q", got)
	}
	if got := env["XDG_RUNTIME_DIR"]; got != runtimeDir {
		t.Fatalf("XDG_RUNTIME_DIR = %q", got)
	}
	if got := env["DBUS_SESSION_BUS_ADDRESS"]; got != "unix:path="+filepath.Join(runtimeDir, "bus") {
		t.Fatalf("DBUS_SESSION_BUS_ADDRESS = %q", got)
	}
	copyPath, err := exec.LookPath("wl-copy")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := wl.setCmd, []string{copyPath, "--foreground"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Wayland clipboard set command = %v, want %v", got, want)
	}
}

func TestOpenPrefersCapturedWaylandEnv(t *testing.T) {
	runtimeDir := testutil.ShortSocketDir(t)
	socketPath := filepath.Join(runtimeDir, "wayland-88")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("Listen(unix): %v", err)
	}
	defer ln.Close()

	t.Setenv("WAYLAND_DISPLAY", "wayland-88")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	cb, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	wl := cb.(*extCmdClipboard)
	found := false
	for _, kv := range wl.env {
		if kv == "WAYLAND_DISPLAY=wayland-88" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("captured env missing WAYLAND_DISPLAY")
	}
}
