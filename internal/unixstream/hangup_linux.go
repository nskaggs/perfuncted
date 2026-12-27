package unixstream

import (
	"encoding/binary"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// WatchHangup reports peer loss without consuming data or changing file flags.
// Call the returned stop function before closing the file. It joins lost.
func WatchHangup(file *os.File, lost func(error)) (func(), error) {
	wake, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := pollHangup(file, wake, -1); err != nil {
			lost(err)
		}
	}()
	return func() {
		var signal [8]byte
		binary.NativeEndian.PutUint64(signal[:], 1)
		for {
			if _, err := unix.Write(wake, signal[:]); !errors.Is(err, unix.EINTR) {
				break
			}
		}
		<-done
		_ = unix.Close(wake)
	}, nil
}

// CheckHangup checks for a disconnect already visible at delivery time.
func CheckHangup(file *os.File) error {
	return pollHangup(file, -1, 0)
}

func pollHangup(file *os.File, wake, timeout int) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var result error
	err = raw.Control(func(fd uintptr) {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLRDHUP}, {Fd: int32(wake), Events: unix.POLLIN}}
		for {
			_, result = unix.Poll(fds, timeout)
			if errors.Is(result, unix.EINTR) {
				continue
			}
			if result == nil && fds[0].Revents != 0 && fds[1].Revents == 0 {
				result = unix.EPIPE
			}
			return
		}
	})
	if err != nil {
		return err
	}
	return result
}
