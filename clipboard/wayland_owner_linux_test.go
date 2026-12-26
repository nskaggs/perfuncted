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
	"strings"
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
	t.Run("partial stream", func(t *testing.T) {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		reader := os.NewFile(uintptr(fds[0]), "clipboard-reader")
		defer reader.Close()
		if err := unix.SetsockoptInt(fds[1], unix.SOL_SOCKET, unix.SO_SNDBUF, 4096); err != nil {
			_ = unix.Close(fds[1])
			t.Fatal(err)
		}
		checkAcceptedTransfer(t, reader, fds[1], waylandClipboardMedium, false)
	})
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
	checkAcceptedTransfer(t, reader, fds[1], capacity, probe)
}

func checkAcceptedTransfer(t *testing.T, reader *os.File, writer, capacity int, probe bool) {
	t.Helper()
	data := bytes.Repeat([]byte("clipboard contents\n"), max(capacity, waylandClipboardMedium)/8+1)
	source := &clipboardOwnerSource{data: data, transfers: make(chan struct{}, 32)}
	if probe {
		var info unix.Stat_t
		if statErr := unix.Fstat(writer, &info); statErr != nil {
			_ = unix.Close(writer)
			t.Fatal(statErr)
		}
		source.probeIdentity.Store(&clipboardProbeIdentity{device: info.Dev, inode: info.Ino})
	}
	mime := []byte(waylandClipboardUTF8 + "\x00")
	request := make([]byte, 4+(len(mime)+3)&^3)
	wl.PutUint32(request[:4], uint32(len(mime)))
	copy(request[4:], mime)
	source.Dispatch(0, writer, request) // ownership of the write fd transfers here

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
	source.Dispatch(1, -1, nil)

	var late [2]int
	if err := unix.Pipe2(late[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	lateReader := os.NewFile(uintptr(late[0]), "late-clipboard-reader")
	defer lateReader.Close()
	source.Dispatch(0, late[1], request)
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

func TestWaylandOwnerMappingRequiresImmutableInput(t *testing.T) {
	fd, err := unix.MemfdCreate("clipboard", unix.MFD_ALLOW_SEALING|unix.MFD_CLOEXEC)
	if err != nil {
		t.Skipf("no sealable memory file: %v", err)
	}
	f := os.NewFile(uintptr(fd), "clipboard")
	defer f.Close()
	if err = f.Truncate(mappedOwnerMinimum); err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte("ok"), 0); err != nil {
		t.Fatal(err)
	}
	reject := func(size int64) {
		t.Helper()
		if data := mapOwnerInput(f, size); data != nil {
			_ = unix.Munmap(data)
			t.Fatal("mapped untrusted input")
		}
	}
	reject(mappedOwnerMinimum)
	for _, seal := range []int{unix.F_SEAL_SHRINK, unix.F_SEAL_GROW, unix.F_SEAL_WRITE} {
		if _, err = unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, seal); err != nil {
			t.Fatal(err)
		}
		if seal != unix.F_SEAL_WRITE {
			reject(mappedOwnerMinimum)
		}
	}
	reject(mappedOwnerMinimum + 1)
	if _, err = f.Seek(1, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	reject(mappedOwnerMinimum)
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	copyFD, err := unix.Dup(fd)
	if err != nil {
		t.Fatal(err)
	}
	duplicate := os.NewFile(uintptr(copyFD), "duplicate")
	defer duplicate.Close()
	data, mapped, err := readWaylandOwnerFile(f)
	if err != nil || !mapped {
		t.Fatalf("sealed input: mapped=%v err=%v", mapped, err)
	}
	defer func() { _ = unix.Munmap(data) }()
	if off, seekErr := duplicate.Seek(0, io.SeekCurrent); seekErr != nil || off != mappedOwnerMinimum {
		t.Fatalf("owner offset: %d, %v", off, seekErr)
	}
	if len(data) != mappedOwnerMinimum || string(data[:2]) != "ok" {
		t.Fatal("input changed after closing descriptor")
	}
}

func reusableOwnerClipboard(t *testing.T) *extCmdClipboard {
	t.Helper()
	path := filepath.Join(testutil.ShortSocketDir(t), "wayland")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	c := &extCmdClipboard{
		setCmd:                []string{filepath.Join(path, "wl-copy")},
		nativeOwnerExecutable: filepath.Join(path, "owner"),
		waylandSocket:         path,
		observerSocketInfo:    wl.IdentifySocket(path),
		reuseWaylandOwner:     true,
		verifyReusableOwner:   true,
	}
	c.wayland.Store(&waylandClipboard{})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestReusableWaylandOwnerExitBeforeConfirmation(t *testing.T) {
	c := reusableOwnerClipboard(t)
	c.nativeOwnerExecutable = "/bin/false"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := c.Set(ctx, "test")
	if err == nil || !strings.Contains(err.Error(), "reusable native owner") || errors.Is(err, context.Canceled) || ctx.Err() != nil {
		t.Fatalf("owner exit: Set = %v, caller = %v", err, ctx.Err())
	}
}

func TestReusableWaylandOwnerExitDuringVerification(t *testing.T) {
	ctx := t.Context()
	ready, cancel := waylandReadinessContext(ctx)
	defer cancel()
	owner := &reusableWaylandOwner{done: reapClipboardOwner(func() error { return nil }, cancel)}
	<-ready.Done()
	// The owner acknowledged publication but exited before the observer
	// could confirm it. The canceled probe must not run a clipboard reader.
	c := &extCmdClipboard{getCmd: []string{"/unused"}}
	err := c.waitWaylandContent(ready, "test")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("readiness after exit: %v", err)
	}
	if err := owner.checkPublication(ctx, err); err == nil || !strings.Contains(err.Error(), "owner exited") || errors.Is(err, context.Canceled) {
		t.Fatalf("verification after exit: %v", err)
	}
}

func TestReusableWaylandOwnerCanceledBeforeConfirmation(t *testing.T) {
	c := reusableOwnerClipboard(t)
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	control := os.NewFile(uintptr(fds[0]), "control")
	defer control.Close()
	peer := os.NewFile(uintptr(fds[1]), "peer")
	defer peer.Close()

	deadline := time.Now().Add(5 * time.Second)
	if err := peer.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	c.reusableOwner.Store(&reusableWaylandOwner{control: control, lease: deadline})
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- c.Set(ctx, "test") }()

	// Wait for the full request, then cancel without acknowledging it.
	payload, err := readClipboardOwnerFrame(peer, maxExternalClipboardBytes)
	if err != nil || string(payload) != "test" {
		t.Fatalf("request = %q, %v", payload, err)
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("Set: want cancellation, got %v", err)
	}
	if c.reusableOwner.Load() != nil {
		t.Fatal("unconfirmed owner was cached")
	}
}
