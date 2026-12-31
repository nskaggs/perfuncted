package runtime

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func seatFixture(t *testing.T) (string, io.Writer) {
	t.Helper()
	dir, err := os.MkdirTemp("", "perfuncted-xdg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	sock := filepath.Join(dir, "wayland-1")
	if err := os.WriteFile(sock+".observed", nil, 0600); err != nil {
		t.Fatal(err)
	}
	return sock, NewSeatObserver(sock)
}

func TestSeatObserverFocusGenerations(t *testing.T) {
	sock, w := seatFixture(t)
	write := func(msg string) {
		t.Helper()
		if _, err := io.WriteString(w, msg); err != nil {
			t.Fatal(err)
		}
	}
	const enter = "[12:34:56.000123]  -> wl_pointer#15.enter(41, wl_surface#3, 2.000, 1.000)\n"
	write("arbitrary diagnostics\n[12.00] wl_pointer@4.enter(99, wl_surface@3, 1, 2)\n")
	write(strings.Repeat("x", 1024) + enter)
	write(enter[:15])
	if _, err := os.Stat(sock + ".pointer"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected focus: %v", err)
	}
	write(enter[15:] + "[ 123.000]  -> wl_keyboard@2.enter(42, wl_surface@4, array[0])\n")
	for device, want := range map[string]string{"pointer": "41", "keyboard": "42"} {
		data, err := os.ReadFile(sock + "." + device)
		if err != nil || string(data) != want {
			t.Fatalf("%s published %q, %v", device, data, err)
		}
		if err := WaitSeatEnter(t.Context(), sock, 40, device); err != nil {
			t.Fatal(err)
		}
	}
	for _, after := range []uint32{41, 42} {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		err := WaitSeatEnter(ctx, sock, after, "pointer")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stale serial after %d: %v", after, err)
		}
	}
	write("[12.00]  -> wl_pointer@15.leave(43, wl_surface@3)\n")
	if _, err := os.Stat(sock + ".pointer"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("focus survived leave: %v", err)
	}
	if err := WaitSeatEnter(t.Context(), sock, ^uint32(0), "keyboard"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := WaitSeatEnter(ctx, sock, 40, "keyboard"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled focus: %v", err)
	}
}
func TestSeatObserverRejectsUntrustedPaths(t *testing.T) {
	sock, _ := seatFixture(t)
	if err := os.Symlink(sock+".observed", sock+".pointer"); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(sock+".keyboard", 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock+".source", []byte("41"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(sock+".source", sock+".linked"); err != nil {
		t.Fatal(err)
	}
	for _, device := range []string{"pointer", "keyboard", "linked"} {
		if err := WaitSeatEnter(t.Context(), sock, 0, device); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unsafe %s: %v", device, err)
		}
	}
	if err := WaitSeatEnter(t.Context(), filepath.Join(t.TempDir(), "wayland-1"), 0, "pointer"); err == nil {
		t.Fatal("unmanaged seat accepted")
	}
}

func TestSeatSerialReplacedAfterOpen(t *testing.T) {
	sock, _ := seatFixture(t)
	path := sock + ".pointer"
	if err := WriteManagedSessionFile(path, []byte("41"), 0600); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := WriteManagedSessionFile(path, []byte("42"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := readOpenedSeatSerial(int(old.Fd())); !errors.Is(err, os.ErrNotExist) || len(data) != 0 {
		t.Fatalf("retired serial = %q, %v", data, err)
	}
	if err := WaitSeatEnter(t.Context(), sock, 41, "pointer"); err != nil {
		t.Fatalf("replacement serial did not satisfy readiness: %v", err)
	}
}
