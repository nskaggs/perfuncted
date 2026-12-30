//go:build linux && integration

package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
	selectFileX11(t, "", "prefix {a} %20.txt")
}

func TestSelectFileWithUnsetX11Clipboard(t *testing.T) {
	xclip, err := exec.LookPath("xclip")
	if err != nil {
		t.Fatal(err)
	}
	selectFileX11(t, xclip, "café {a} %20 東京.txt")
}

func selectFileX11(t *testing.T, xclip, name string) {
	t.Helper()
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	dir := t.TempDir()
	target := filepath.Join(dir, name)
	for _, name := range []string{target, target + ".old"} {
		if err := os.WriteFile(name, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range map[string]string{
		"DISPLAY": display, "WAYLAND_DISPLAY": "", "WAYLAND_SOCKET": "", "XDG_SESSION_TYPE": "x11", "XDG_CURRENT_DESKTOP": "",
		"XAUTHORITY": "", "XAUTHLOCALHOSTNAME": "", "QT_QPA_PLATFORM": "xcb", "XDG_RUNTIME_DIR": dir, "PF_FORCE_INPUT": "xtest",
		"HOME": dir, "DBUS_SESSION_BUS_ADDRESS": "unix:path=" + filepath.Join(dir, "no-bus"),
	} {
		t.Setenv(key, value)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	app := exec.CommandContext(ctx, "kdialog", "--title", "Fixture chooser", "--getopenfilename", dir+"/")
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
	raw, err := exec.CommandContext(ctx, "xdotool", "search", "--sync", "--onlyvisible", "--name", "Fixture chooser", "windowfocus", "--sync", "getwindowfocus").Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(raw))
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
	// Limit helper discovery to the tools for this case.
	t.Setenv("PATH", dir)
	if xclip != "" {
		if err := os.Symlink(xclip, filepath.Join(dir, "xclip")); err != nil {
			t.Fatal(err)
		}
	}
	assertUnset := func() {
		t.Helper()
		if xclip == "" {
			return
		}
		stdout, stderr, rc := captureRunIOContext(ctx, t, []string{"clipboard", "get"}, defaultOpenPFFactory)
		if rc != 1 || stdout != "" || !strings.Contains(stderr, "no selection is set") {
			t.Fatalf("clipboard get = %d, stdout=%q, stderr=%q; want unset selection", rc, stdout, stderr)
		}
	}
	assertUnset()
	_, stderr, rc := captureRunIOContext(ctx, t, []string{"input", "select-file", "--id", id, target}, defaultOpenPFFactory)
	if rc != 0 {
		t.Fatalf("select-file exited %d: %s", rc, stderr)
	}
	if !lines.Scan() || lines.Text() != target {
		t.Fatalf("chooser returned %q, want %q: %v", lines.Text(), target, lines.Err())
	}
	assertUnset()
}
