package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// SeatObserver consumes the private headless compositor's server trace.
// Never forward protocol traffic to the session log. Only the most recent
// focus serial for each device is published in the private runtime directory.
type SeatObserver struct {
	path     string
	line     []byte
	overflow bool
}

func NewSeatObserver(socket string) io.Writer {
	return &SeatObserver{path: socket}
}

var seatFocus = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^\[[0-9.: ]+\] +-> wl_(pointer|keyboard)[#@][0-9]+\.(enter|leave)\(([0-9]+), wl_surface[#@][0-9]+[,)]`)
})

func (o *SeatObserver) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		if len(o.line)+len(part) > 256 {
			o.overflow = true
		}
		if !o.overflow {
			o.line = append(o.line, part...)
		}
		if complete {
			if !o.overflow && (bytes.Contains(o.line, []byte("-> wl_pointer")) || bytes.Contains(o.line, []byte("-> wl_keyboard"))) {
				if m := seatFocus().FindSubmatch(o.line); m != nil {
					path := o.path + "." + string(m[1])
					if bytes.Equal(m[2], []byte("leave")) {
						_ = os.Remove(path)
					} else if err := WriteManagedSessionFile(path, m[3], 0600); err != nil {
						_ = os.Remove(path)
					}
				}
			}
			o.line = o.line[:0]
			o.overflow = false
		}
		p = rest
	}
	return n, nil
}

func ObservedSeat(socket string) bool {
	if !IsPrivateManagedSessionDir(filepath.Dir(socket)) {
		return false
	}
	_, err := os.Lstat(socket + ".observed")
	return err == nil
}

// WaitSeatEnter requires a new device enter after the sender opened
// its registry. Old files (including a delayed notification from the last
// device) cannot satisfy the next command. Watch before sampling the file.
func WaitSeatEnter(ctx context.Context, socket string, after uint32, device string) error {
	dir := filepath.Dir(socket)
	if !ObservedSeat(socket) {
		return errors.New("unobserved Wayland seat")
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return err
	}
	watcher := os.NewFile(uintptr(fd), "seat readiness")
	defer watcher.Close()
	if _, err = unix.InotifyAddWatch(fd, dir, unix.IN_MOVED_TO|unix.IN_DELETE_SELF); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = watcher.Close() })
	defer stop()
	var buf [4096]byte
	for {
		data, err := readSeatSerial(socket + "." + device)
		if err == nil {
			serial, parseErr := strconv.ParseUint(string(data), 10, 32)
			if parseErr == nil && int32(uint32(serial)-after) > 0 {
				return ctx.Err()
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err = watcher.Read(buf[:]); err != nil {
			return fmt.Errorf("waiting for %s focus: %w", device, errors.Join(ctx.Err(), err))
		}
	}
}

func readSeatSerial(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	return readOpenedSeatSerial(fd)
}

func readOpenedSeatSerial(fd int) ([]byte, error) {
	var stat unix.Stat_t
	if statErr := unix.Fstat(fd, &stat); statErr != nil {
		return nil, statErr
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Size < 1 || stat.Size > 10 || stat.Nlink > 1 || stat.Uid != uint32(os.Geteuid()) {
		return nil, errors.New("invalid seat serial file")
	}
	// An atomic publication or focus leave can unlink the inode after open.
	// Wait for the next publication instead of using the retired serial.
	if stat.Nlink == 0 {
		return nil, os.ErrNotExist
	}
	var buf [10]byte
	n, err := unix.Read(fd, buf[:])
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}
