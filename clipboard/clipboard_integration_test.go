//go:build integration
// +build integration

package clipboard

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
)

func TestX11ReadReportsUnsetSelection(t *testing.T) {
	if _, err := exec.LookPath("Xvfb"); err != nil {
		t.Skip("Xvfb unavailable")
	}
	// Separate clipboard and primary reads reconnect to the same display.
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XAUTHORITY", "")
	t.Setenv("XAUTHLOCALHOSTNAME", "")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, primary := range []bool{false, true} {
		value, handled, err := readX11Selection(ctx, display, primary)
		if value != "" || !handled || !errors.Is(err, ErrSelectionUnset) {
			t.Fatalf("primary=%t: value=%q handled=%t error=%v", primary, value, handled, err)
		}
	}
}

func TestTemporaryX11ClipboardOwnerPreservesCompetingSelection(t *testing.T) {
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	dir := t.TempDir()
	for key, value := range map[string]string{
		"DISPLAY": display, "WAYLAND_DISPLAY": "", "WAYLAND_SOCKET": "", "XDG_SESSION_TYPE": "x11",
		"XAUTHORITY": "", "XAUTHLOCALHOSTNAME": "", "XDG_RUNTIME_DIR": dir, "HOME": dir,
	} {
		t.Setenv(key, value)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cb, err := OpenRuntimeContext(ctx, env.Current())
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()
	if _, err := cb.Get(ctx); !errors.Is(err, ErrSelectionUnset) {
		t.Fatalf("initial clipboard: %v, want unset selection", err)
	}
	var release func()
	stage := contextutil.WithTemporaryClipboardOwnerForUnsetSelection(ctx, func(stop func()) { release = stop })
	if err := cb.Set(stage, "first scoped owner"); err != nil {
		t.Fatal(err)
	}
	if release == nil {
		t.Fatal("temporary clipboard owner did not provide a release")
	}
	defer release()
	competing := contextutil.WithTemporaryClipboardOwnerForUnsetSelection(ctx, func(stop func()) {
		stop()
		t.Error("a second temporary owner was started over an existing selection")
	})
	if err := cb.Set(competing, "must not be staged"); err == nil || !strings.Contains(err.Error(), "no longer unset") {
		t.Fatalf("competing Set = %v, want refusal", err)
	}
	if got, err := cb.Get(ctx); err != nil || got != "first scoped owner" {
		t.Fatalf("clipboard after refusal = %q, %v", got, err)
	}
	const replacement = "new owner café"
	if err := cb.Set(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	if got, err := cb.Get(ctx); err != nil || got != replacement {
		t.Fatalf("clipboard immediately after Set = %q, %v", got, err)
	}
	release()
	if got, err := cb.Get(ctx); err != nil || got != replacement {
		t.Fatalf("clipboard after release = %q, %v", got, err)
	}
}

func TestX11ClipboardSetRequiresPublication(t *testing.T) {
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XAUTHORITY", "")
	t.Setenv("XAUTHLOCALHOSTNAME", "")
	t.Setenv("DISPLAY", display)
	path, err := exec.LookPath("xclip")
	if err != nil {
		t.Fatal(err)
	}
	cb := &extCmdClipboard{x11Display: display, x11Home: dir, setCmd: []string{path, "-selection", "clipboard"}}
	for _, value := range []string{"first", "", "third", "third"} {
		if err := cb.Set(t.Context(), value); err != nil {
			t.Fatal(err)
		}
		got, handled, err := readX11Selection(t.Context(), display, false)
		if err != nil || !handled || got != value {
			t.Fatalf("immediate read = %q, %v, %v, want %q", got, handled, err, value)
		}
	}
	// A successful helper exit without a new owner must not acknowledge
	// the old selection, even when the requested text is identical.
	stub := filepath.Join(dir, "xclip")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ncat >/dev/null\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cb.setCmd[0] = stub
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := cb.Set(ctx, "third"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unpublished write = %v, want deadline exceeded", err)
	}
}

func TestGuardedX11ClipboardWritePreservesRichSelection(t *testing.T) {
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	dir := t.TempDir()
	for key, value := range map[string]string{
		"DISPLAY": display, "WAYLAND_DISPLAY": "", "WAYLAND_SOCKET": "", "XDG_SESSION_TYPE": "x11",
		"XAUTHORITY": "", "XAUTHLOCALHOSTNAME": "", "XDG_RUNTIME_DIR": dir, "HOME": dir,
	} {
		t.Setenv(key, value)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := xgb.NewConnDisplayContext(ctx, display)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Abort()
	const text = "original selection"
	window, atoms, err := createX11Owner(conn, len(text))
	if err != nil {
		t.Fatal(err)
	}
	rich, err := xproto.InternAtom(conn, false, uint16(len("text/html")), "text/html").Reply()
	if err != nil {
		t.Fatal(err)
	}
	if err := acquireX11Selection(conn, window, atoms[0]); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var formats [12]byte
		for i, atom := range []xproto.Atom{atoms[1], atoms[2], rich.Atom} {
			xgb.Put32(formats[i*4:], uint32(atom))
		}
		for {
			event, err := conn.WaitForEvent()
			if err != nil || event == nil {
				return
			}
			if request, ok := event.(xproto.SelectionRequestEvent); ok && request.Owner == window {
				replyX11Selection(conn, request, atoms[1], atoms[2], formats[:], []byte(text), nil)
			}
		}
	}()
	defer func() {
		conn.Abort()
		<-done
	}()

	cb, err := OpenRuntimeContext(ctx, env.Current())
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()
	guarded := contextutil.WithClipboardPlainTextWrite(ctx)
	if err := cb.Set(guarded, "temporary path"); err == nil || !strings.Contains(err.Error(), "requires a verified plain-text or unset selection") {
		t.Fatalf("guarded Set = %v, want refusal", err)
	}
	owner, err := xproto.GetSelectionOwner(conn, atoms[0]).Reply()
	if err != nil || owner == nil || owner.Owner != window {
		t.Fatalf("selection owner changed: %v, %v", owner, err)
	}
	if got, err := cb.Get(ctx); err != nil || got != text {
		t.Fatalf("selection after refusal = %q, %v", got, err)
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
