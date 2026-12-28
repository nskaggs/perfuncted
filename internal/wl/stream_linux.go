package wl

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// SyncIfPending processes queued compositor updates before using cached
// state. A sync finishes event batches even when only a fragment has arrived.
// This is a preflight check, not a lock against subsequent compositor changes.
func (ctx *Context) SyncIfPending(cancel context.Context) error {
	if ctx == nil || ctx.conn == nil {
		return nil
	}
	if err := ctx.dispatchGate.acquire(cancel); err != nil {
		return err
	}
	reader := ctx.takeReader()
	pending := ctx.headerRead != 0 || reader.Buffered() != 0
	// A sync commonly leaves just wl_display.delete_id for its callback.
	// Another sync for that event would repeat on every motion.
	if ctx.headerRead == 0 && reader.Buffered() == 12 {
		frame, _ := reader.Peek(12)
		pending = Uint32(frame) != 1 || Uint32(frame[4:]) != 12<<16|1
	}
	ctx.reader.Store(reader)
	ctx.dispatchGate.release()
	if !pending {
		raw, err := ctx.conn.SyscallConn()
		if err != nil {
			return err
		}
		if err := raw.Control(func(fd uintptr) {
			n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
			pending = err != nil || n != 0
		}); err != nil {
			return err
		}
	}
	if pending {
		return ctx.RoundTripContext(cancel)
	}
	return cancel.Err()
}

// The display stream uses file deadlines and the Go poller. Retain socket
// error semantics, including net.ErrClosed for an interrupted operation.
type displaySocket struct {
	*os.File
	closed atomic.Bool
}

func (s *displaySocket) Close() error {
	// File deadlines and RawConn return private poller errors on close.
	// Mark shutdown before waking any blocked readers and writers.
	s.closed.Store(true)
	return s.File.Close()
}

func (s *displaySocket) opError(op string, err error) error {
	if err == nil || errors.Is(err, io.EOF) {
		return err
	}
	if errors.Is(err, os.ErrClosed) {
		err = net.ErrClosed
	} else if s.closed.Load() && !errors.Is(err, os.ErrDeadlineExceeded) {
		err = errors.Join(net.ErrClosed, err)
	}
	return &net.OpError{Op: op, Net: "unix", Source: &net.UnixAddr{Name: "@", Net: "unix"}, Addr: &net.UnixAddr{Name: s.Name(), Net: "unix"}, Err: err}
}

func (s *displaySocket) Read(buf []byte) (int, error) {
	n, err := s.File.Read(buf)
	if err != nil {
		err = s.opError("read", err)
	}
	return n, err
}

func (s *displaySocket) Write(buf []byte) (int, error) {
	n, err := s.File.Write(buf)
	if err != nil {
		err = s.opError("write", err)
	}
	return n, err
}

func (s *displaySocket) SetReadDeadline(t time.Time) error {
	return s.opError("set", s.File.SetReadDeadline(t))
}

func (s *displaySocket) SetWriteDeadline(t time.Time) error {
	return s.opError("set", s.File.SetWriteDeadline(t))
}

// send holds the poller's write lock. With wait false, only
// try the socket once. Never retry after transferring a descriptor.
func (s *displaySocket) send(data, rights []byte, wait bool) (int, error) {
	raw, err := s.SyscallConn()
	if err != nil {
		return 0, s.opError("write", err)
	}
	var n int
	var sendErr error
	err = raw.Write(func(fd uintptr) bool {
		for {
			n, sendErr = unix.SendmsgN(int(fd), data, rights, nil, unix.MSG_DONTWAIT|unix.MSG_NOSIGNAL)
			if !wait {
				return true
			}
			if sendErr != unix.EINTR {
				return sendErr != unix.EAGAIN
			}
		}
	})
	if err != nil {
		return 0, s.opError("write", err)
	}
	if sendErr == nil {
		return n, nil
	}
	if !wait && (sendErr == unix.EAGAIN || sendErr == unix.EINTR) {
		return 0, nil
	}
	return 0, s.opError("write", os.NewSyscallError("sendmsg", sendErr))
}

func (s *displaySocket) writeRights(data, rights []byte) (int, int, error) {
	n, err := s.send(data, rights, true)
	if err != nil {
		return 0, 0, err
	}
	return n, len(rights), nil
}
