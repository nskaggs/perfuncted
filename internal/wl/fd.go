package wl

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const maxIncomingFDs = 32

// A descriptor can arrive with any byte in the stream. Keep descriptors in
// delivery order until a proxy consumes the matching event argument.
type fdReader struct {
	conn *displaySocket
	// The dispatch gate owns the read callback and its arguments.
	raw                  syscall.RawConn
	recv                 func(uintptr) bool
	iov                  unix.Iovec
	n, controlLen, flags int
	errno                syscall.Errno
	// Reads are serialized by the connection dispatch gate. Socket close
	// interrupts reads without accessing this scratch buffer.
	controls [unix.SizeofCmsghdr + maxIncomingFDs*4 + 8]byte
	mu       sync.Mutex
	closed   bool
	queued   []int
}

// A connected stream needs only the payload and descriptor controls.
// Leave msg_name unset so neither the kernel nor Go has to reconstruct
// the compositor's Unix address for each message.
func (r *fdReader) receive(fd uintptr) bool {
	for {
		msg := unix.Msghdr{Iov: &r.iov, Control: &r.controls[0]}
		msg.SetIovlen(1)
		msg.SetControllen(unix.CmsgSpace(maxIncomingFDs * 4))
		n, _, errno := syscall.Syscall(unix.SYS_RECVMSG, fd, uintptr(unsafe.Pointer(&msg)), unix.MSG_CMSG_CLOEXEC|unix.MSG_DONTWAIT)
		switch errno {
		case unix.EINTR:
			continue
		case unix.EAGAIN:
			return false
		case 0:
			r.n, r.controlLen, r.flags = int(n), int(msg.Controllen), int(msg.Flags)
		}
		r.errno = errno
		return true
	}
}

func (r *fdReader) readMsg(buf []byte) (int, int, int, error) {
	if r.raw == nil {
		raw, err := r.conn.SyscallConn()
		if err != nil {
			return 0, 0, 0, err
		}
		r.raw, r.recv = raw, r.receive
	}
	// These ports use socketcall on kernels predating direct recvmsg.
	if runtime.GOARCH == "386" || runtime.GOARCH == "s390x" {
		return r.readSocketcall(buf)
	}
	// RawConn holds the read lock and handles readiness, deadlines and
	// concurrent close. Release the caller's buffer before returning.
	r.iov.Base = &buf[0]
	r.iov.SetLen(len(buf))
	err := r.raw.Read(r.recv)
	r.iov.Base = nil
	if err != nil {
		return 0, 0, 0, r.conn.opError("read", err)
	}
	if r.errno != 0 {
		return 0, 0, 0, r.conn.opError("read", os.NewSyscallError("recvmsg", r.errno))
	}
	if r.n == 0 {
		return 0, 0, 0, io.EOF
	}
	return r.n, r.controlLen, r.flags, nil
}

func (r *fdReader) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	n, controlLen, flags, err := r.readMsg(buf)
	if err != nil || controlLen == 0 {
		return n, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	controls := r.controls[:controlLen]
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

func (r *fdReader) readSocketcall(buf []byte) (int, int, int, error) {
	var n, controlLen, flags int
	var recvErr error
	err := r.raw.Read(func(fd uintptr) bool {
		for {
			n, controlLen, flags, _, recvErr = unix.Recvmsg(int(fd), buf, r.controls[:unix.CmsgSpace(maxIncomingFDs*4)], unix.MSG_DONTWAIT|unix.MSG_CMSG_CLOEXEC)
			if recvErr != unix.EINTR {
				return recvErr != unix.EAGAIN
			}
		}
	})
	if err != nil {
		return 0, 0, 0, r.conn.opError("read", err)
	}
	if recvErr != nil {
		return 0, 0, 0, r.conn.opError("read", os.NewSyscallError("recvmsg", recvErr))
	}
	if n == 0 {
		return 0, 0, 0, io.EOF
	}
	return n, controlLen, flags, nil
}
