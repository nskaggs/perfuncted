package wl

import (
	"fmt"
	"net"
	"sync"

	"golang.org/x/sys/unix"
)

const maxIncomingFDs = 32

// A descriptor can arrive with any byte in the stream. Keep descriptors in
// delivery order until a proxy consumes the matching event argument.
type fdReader struct {
	conn   *net.UnixConn
	mu     sync.Mutex
	closed bool
	queued []int
}

func (r *fdReader) Read(buf []byte) (int, error) {
	oob := make([]byte, unix.CmsgSpace(maxIncomingFDs*4))
	n, controlLen, flags, _, err := r.conn.ReadMsgUnix(buf, oob)
	if err != nil || controlLen == 0 {
		return n, err
	}
	controls, err := unix.ParseSocketControlMessage(oob[:controlLen])
	if err != nil {
		return n, fmt.Errorf("wl: read descriptor controls: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, control := range controls {
		if control.Header.Level != unix.SOL_SOCKET || control.Header.Type != unix.SCM_RIGHTS {
			continue
		}
		fds, err := unix.ParseUnixRights(&control)
		if err != nil {
			closeFDs(r.queued)
			r.queued = nil
			return n, fmt.Errorf("wl: decode descriptors: %w", err)
		}
		r.queued = append(r.queued, fds...)
	}
	if r.closed || flags&unix.MSG_CTRUNC != 0 || len(r.queued) > maxIncomingFDs {
		closeFDs(r.queued)
		r.queued = nil
		if r.closed {
			return n, net.ErrClosed
		}
		return n, fmt.Errorf("wl: too many pending descriptors")
	}
	return n, nil
}

func (r *fdReader) pop() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queued) == 0 {
		return -1
	}
	fd := r.queued[0]
	r.queued = r.queued[1:]
	return fd
}

func (r *fdReader) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	closeFDs(r.queued)
	r.queued = nil
}

func closeFDs(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}
