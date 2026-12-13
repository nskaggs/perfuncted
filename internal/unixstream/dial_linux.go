// Package unixstream opens private, pollable Unix stream sockets.
package unixstream

import (
	"context"
	"errors"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// Dial connects without reconstructing either socket address. The returned
// file stays nonblocking so Go can interrupt I/O on deadline or close.
func Dial(ctx context.Context, name string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := dial(ctx, name)
	if err != nil {
		if canceled := ctx.Err(); canceled != nil {
			return nil, canceled
		}
		return nil, &net.OpError{Op: "dial", Net: "unix", Addr: &net.UnixAddr{Name: name, Net: "unix"}, Err: err}
	}
	return stream, nil
}

func dial(ctx context.Context, name string) (*os.File, error) {
	if name == "" {
		return nil, net.InvalidAddrError("missing address")
	}
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, os.NewSyscallError("socket", err)
	}
	// os.File treats broken writes on the standard streams specially.
	if fd <= 2 {
		dup, dupErr := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 3)
		_ = unix.Close(fd)
		if dupErr != nil {
			return nil, os.NewSyscallError("fcntl", dupErr)
		}
		fd = dup
	}
	err = unix.Connect(fd, &unix.SockaddrUnix{Name: name})
	stream := os.NewFile(uintptr(fd), name)
	switch {
	case err == nil || errors.Is(err, unix.EISCONN):
		err = nil
	case errors.Is(err, unix.EINTR) || errors.Is(err, unix.EINPROGRESS) || errors.Is(err, unix.EALREADY):
		err = finishConnect(ctx, stream)
	default:
		err = os.NewSyscallError("connect", err)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	return stream, nil
}

// An interrupted connect can still be in progress. Await writability
// on this same socket and require a connected peer before sending setup.
func finishConnect(ctx context.Context, stream *os.File) error {
	raw, err := stream.SyscallConn()
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()
	var failure error
	if err := raw.Write(func(fd uintptr) bool {
		code, e := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ERROR)
		if e != nil {
			failure = e
			return true
		}
		switch unix.Errno(code) {
		case 0:
			_, failure = unix.Getpeername(int(fd))
			return failure != unix.ENOTCONN
		case unix.EINPROGRESS, unix.EALREADY, unix.EINTR:
			return false
		default:
			failure = unix.Errno(code)
			return true
		}
	}); err != nil {
		return err
	}
	return failure
}
