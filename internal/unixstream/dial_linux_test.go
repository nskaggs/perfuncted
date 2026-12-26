package unixstream

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestDialWithClosedStdin(t *testing.T) {
	// Only the child may close a standard descriptor.
	if os.Getenv("PF_TEST_DIAL_CLOSED_STDIN") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDialWithClosedStdin$")
		cmd.Env = append(os.Environ(), "PF_TEST_DIAL_CLOSED_STDIN=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("dial helper: %v: %s", err, output)
		}
		return
	}

	path := testutil.ShortSocketPath(t, "display")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Stdin.Close(); err != nil {
		t.Fatal(err)
	}
	stream, err := Dial(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := unix.FcntlInt(0, unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatalf("stdin was reopened: %v", err)
	}
	raw, err := stream.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Control(func(fd uintptr) {
		flags, err := unix.FcntlInt(fd, unix.F_GETFD, 0)
		if fd <= 2 || err != nil || flags&unix.FD_CLOEXEC == 0 {
			t.Errorf("display descriptor %d: flags=%#x err=%v", fd, flags, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	// The connection stays queued at the listener, so no peer can send data.
	if err := stream.SetReadDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("idle display read: got %v, want deadline exceeded", err)
	}
}
