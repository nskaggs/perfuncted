package input

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeX11PeerFailsClosed(t *testing.T) {
	for _, display := range []string{"localhost:0", ":", ":-1", ":999999", ":00", "/:0", ":xyz", ":1.2.3", ":1.abc", ":1.-1", ":1.01"} {
		err := validateNativeX11Display(display)
		if !errors.Is(err, ErrObservationUnsupported) {
			t.Fatalf("%q: %v", display, err)
		}
	}
	if _, err := openX11Observer(t.Context(), ":65534"); !errors.Is(err, ErrObservationUnavailable) {
		t.Fatalf("missing server: %v", err)
	}
}

func TestNativeX11PeerRejectsUnrecognizedExecutable(t *testing.T) {
	// Own one high-numbered Unix socket for the duration of this test;
	// never unlink or alter any preexisting X11 server socket.
	dir := "/tmp/.X11-unix"
	n := 50000 + os.Getpid()%10000
	path := filepath.Join(dir, fmt.Sprintf("X%d", n))
	if _, err := os.Lstat(path); err == nil {
		t.Skipf("unrelated X11 socket already exists: %s", path)
	} else if !os.IsNotExist(err) {
		t.Skip(err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Skipf("cannot own isolated local X11 socket: %v", err)
	}
	defer listener.Close()
	observer, err := openX11Observer(t.Context(), fmt.Sprintf(":%d", n))
	if observer != nil || !errors.Is(err, ErrObservationUnsupported) {
		t.Fatalf("unrecognized peer: %T, %v", observer, err)
	}
	if err := listener.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var first [1]byte
	if size, err := conn.Read(first[:]); size != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF before X11 setup, got %d bytes, %v", size, err)
	}
}
