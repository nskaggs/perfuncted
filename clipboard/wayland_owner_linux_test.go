//go:build linux

package clipboard

import (
	"bytes"
	"io"
	"os"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

func TestWaylandOwnerDrainsAcceptedTransferAfterReplacement(t *testing.T) {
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
	data := bytes.Repeat([]byte("clipboard contents\n"), capacity/8+1)
	source := &clipboardOwnerSource{data: data, transfers: make(chan struct{}, 32)}
	mime := []byte(waylandClipboardUTF8 + "\x00")
	request := make([]byte, 4+(len(mime)+3)&^3)
	wl.PutUint32(request[:4], uint32(len(mime)))
	copy(request[4:], mime)
	source.onEvent(0, fds[1], request) // ownership of the write fd transfers here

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
