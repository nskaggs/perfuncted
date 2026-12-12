package wl

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync"

	"golang.org/x/sys/unix"
)

const maxIncomingFDs = 32

// A descriptor can arrive with any byte in the stream. Keep descriptors in
// delivery order until a proxy consumes the matching event argument.
type fdReader struct {
	conn *net.UnixConn
	// Reads are serialized by the connection dispatch gate. Socket close
	// interrupts reads without accessing this scratch buffer.
	controls [unix.SizeofCmsghdr + maxIncomingFDs*4 + 8]byte
	mu       sync.Mutex
	closed   bool
	queued   []int
}

func (r *fdReader) Read(buf []byte) (int, error) {
	oob := r.controls[:unix.CmsgSpace(maxIncomingFDs*4)]
	n, controlLen, flags, _, err := r.conn.ReadMsgUnix(buf, oob)
	if err != nil || controlLen == 0 {
		// ReadMsgUnix can report -1 on interruption. io.Reader counts
		// bytes transferred, and bufio rejects a negative count.
		return max(n, 0), err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	controls := oob[:controlLen]
	start := len(r.queued)
	for len(controls) >= unix.CmsgLen(0) {
		header, data, rest, err := unix.ParseOneSocketControlMessage(controls)
		if err != nil {
			closeFDs(r.queued[start:])
			r.queued = r.queued[:start]
			return n, fmt.Errorf("wl: read descriptor controls: %w", err)
		}
		controls = rest
		if header.Level != unix.SOL_SOCKET || header.Type != unix.SCM_RIGHTS {
			continue
		}
		// The kernel delivers SCM_RIGHTS as native signed 32-bit descriptors.
		for len(data) >= 4 {
			r.queued = append(r.queued, int(int32(binary.NativeEndian.Uint32(data))))
			data = data[4:]
		}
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
	copy(r.queued, r.queued[1:])
	r.queued = r.queued[:len(r.queued)-1]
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
