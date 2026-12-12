//go:build linux

package clipboard

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

func TestPreparedWaylandOwnerRequiresConnectionPermission(t *testing.T) {
	for _, test := range []struct {
		name       string
		permission []byte
	}{
		{name: "caller closes the gate"},
		{name: "publish byte cannot authorize connection", permission: []byte{clipboardOwnerPublish}},
	} {
		t.Run(test.name, func(t *testing.T) {
			socket := filepath.Join(testutil.ShortSocketDir(t), "wayland")
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			input, err := waylandInput("staged text")
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			parent := os.NewFile(uintptr(fds[0]), "clipboard-owner-parent")
			defer parent.Close()
			child := os.NewFile(uintptr(fds[1]), "clipboard-owner-child")
			defer child.Close()
			if len(test.permission) != 0 {
				if _, err := parent.Write(test.permission); err != nil {
					t.Fatal(err)
				}
			}
			if err := parent.Close(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := ServePreparedWaylandOwner(ctx, socket, input, child); err == nil {
				t.Fatal("owner accepted the invalid connection permission")
			}
			if err := listener.SetDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			conn, err := listener.AcceptUnix()
			if err == nil {
				_ = conn.Close()
				t.Fatal("owner connected before receiving permission")
			}
			var timeout net.Error
			if !errors.As(err, &timeout) || !timeout.Timeout() {
				t.Fatal(err)
			}
		})
	}
}

func TestWaylandOwnerDrainsAcceptedTransferAfterReplacement(t *testing.T) {
	t.Run("external", func(t *testing.T) { checkOwnerDrain(t, false) })
	t.Run("partial probe", func(t *testing.T) { checkOwnerDrain(t, true) })
}

func checkOwnerDrain(t *testing.T, probe bool) {
	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	reader := os.NewFile(uintptr(fds[0]), "clipboard-reader")
	defer reader.Close()
	capacity, err := unix.FcntlInt(uintptr(fds[1]), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		_ = unix.Close(fds[1])
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("clipboard contents\n"), max(capacity, waylandClipboardMedium)/8+1)
	source := &clipboardOwnerSource{data: data, transfers: make(chan struct{}, 32)}
	if probe {
		var info unix.Stat_t
		if statErr := unix.Fstat(fds[1], &info); statErr != nil {
			_ = unix.Close(fds[1])
			t.Fatal(statErr)
		}
		source.probeIdentity.Store(&clipboardProbeIdentity{device: info.Dev, inode: info.Ino})
	}
	mime := []byte(waylandClipboardUTF8 + "\x00")
	request := make([]byte, 4+(len(mime)+3)&^3)
	wl.PutUint32(request[:4], uint32(len(mime)))
	copy(request[4:], mime)
	source.onEvent(0, fds[1], request) // ownership of the write fd transfers here

	if source.probeServed != probe || source.probeIdentity.Load() != nil {
		t.Fatalf("probe correlation: served=%v, want %v", source.probeServed, probe)
	}
	if err := reader.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Observe an actual transfer before replacing the selection; the
	// remaining payload is larger than the pipe and cannot yet have drained.
	var first [1]byte
	if _, err := io.ReadFull(reader, first[:]); err != nil {
		t.Fatal(err)
	}
	source.onEvent(1, -1, nil)

	var late [2]int
	if err := unix.Pipe2(late[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	lateReader := os.NewFile(uintptr(late[0]), "late-clipboard-reader")
	defer lateReader.Close()
	source.onEvent(0, late[1], request)
	if err := lateReader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := lateReader.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("replacement accepted another request: n=%d err=%v", n, err)
	}

	done := make(chan struct{})
	go func() {
		source.drainTransfers()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("owner stopped before the accepted transfer drained")
	case <-time.After(20 * time.Millisecond):
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if got := append(first[:], rest...); !bytes.Equal(got, data) {
		t.Fatalf("accepted transfer was truncated: got %d bytes, want %d", len(got), len(data))
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("owner did not finish after the accepted transfer")
	}
}
