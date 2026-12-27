package unixstream

import (
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestHangupWithUnreadData(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(pair[0]), "consumer")
	defer file.Close()
	defer unix.Close(pair[1])
	if _, err := unix.Write(pair[1], []byte{42}); err != nil {
		t.Fatal(err)
	}
	lost := make(chan error, 1)
	stop, err := WatchHangup(file, func(err error) { lost <- err })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := CheckHangup(file); err != nil {
		t.Fatal("live peer", err)
	}
	if err := unix.Shutdown(pair[1], unix.SHUT_WR); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-lost:
		if !errors.Is(err, unix.EPIPE) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missed peer shutdown")
	}
	var buf [1]byte
	if _, err := file.Read(buf[:]); err != nil || buf[0] != 42 {
		t.Fatal("lost consumer data", buf, err)
	}
}
