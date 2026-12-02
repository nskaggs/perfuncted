//go:build linux && integration

package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
)

// Exercise a real chooser on an isolated display with focus published but no
// EWMH client list or clipboard program. Window disappearance alone cannot tell
// whether completion selected the intended filename.
func TestSelectFileWithoutClientListOrClipboard(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires Python GTK 3 bindings")
	}
	check := exec.Command(python, "-c", "import gi; gi.require_version('Gtk','3.0'); from gi.repository import Gtk, GdkX11")
	if err := check.Run(); err != nil {
		t.Skip("requires Python GTK 3 bindings")
	}
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	dir := t.TempDir()
	target := filepath.Join(dir, "prefix {a} %20.txt")
	for _, name := range []string{target, target + ".old"} {
		if err := os.WriteFile(name, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range map[string]string{"DISPLAY": display, "WAYLAND_DISPLAY": "", "XDG_SESSION_TYPE": "x11", "XDG_CURRENT_DESKTOP": "", "GDK_BACKEND": "x11", "PF_FORCE_INPUT": "xtest", "HOME": dir, "GSETTINGS_BACKEND": "memory", "NO_AT_BRIDGE": "1", "DBUS_SESSION_BUS_ADDRESS": "unix:path=" + filepath.Join(dir, "no-bus")} {
		t.Setenv(key, value)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	app := exec.CommandContext(ctx, python, "-c", `
import gi
gi.require_version("Gtk","3.0")
from gi.repository import Gtk, Gdk, GdkX11, GLib
dialog = Gtk.FileChooserDialog(title="Fixture chooser", action=Gtk.FileChooserAction.OPEN)
dialog.add_button("Open", Gtk.ResponseType.ACCEPT)
dialog.set_default_response(Gtk.ResponseType.ACCEPT)
def ready():
    win = dialog.get_window()
    win.focus(Gdk.CURRENT_TIME)
    Gdk.Display.get_default().sync()
    print(GdkX11.X11Window.get_xid(win), flush=True)
    return False
GLib.idle_add(ready)
if dialog.run() == Gtk.ResponseType.ACCEPT:
    print(dialog.get_filename(), flush=True)
dialog.destroy()
`)
	app.Stderr = os.Stderr
	out, err := app.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = app.Wait() }()
	lines := bufio.NewScanner(out)
	if !lines.Scan() {
		t.Fatal("GTK chooser failed to open")
	}
	id := lines.Text()
	n, err := strconv.ParseUint(id, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const active = "_NET_ACTIVE_WINDOW"
	atom, err := xproto.InternAtom(c, false, uint16(len(active)), active).Reply()
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 4)
	xgb.Put32(data, uint32(n))
	root := xproto.Setup(c).DefaultScreen(c).Root
	if err := xproto.ChangePropertyChecked(c, xproto.PropModeReplace, root, atom.Atom, xproto.AtomWindow, 32, 1, data).Check(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir) // The chooser must work without external clipboard helpers.
	_, stderr, rc := captureRunIOContext(ctx, t, []string{"input", "select-file", "--id", id, "--path", target}, defaultOpenPFFactory)
	if rc != 0 {
		t.Fatalf("select-file exited %d: %s", rc, stderr)
	}
	if !lines.Scan() || lines.Text() != target {
		t.Fatalf("chooser returned %q, want %q: %v", lines.Text(), target, lines.Err())
	}
}
