package xgb

import (
	"context"
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nskaggs/perfuncted/v2/internal/unixstream"
)

// A local fixed-reply stream can wait for X11 on the calling thread.
// Only the serial reader owns the socket after the pollable handshake.
func serialTransport(conn io.ReadWriteCloser) (io.ReadWriteCloser, func()) {
	if file, ok := conn.(*os.File); ok {
		raw, err := file.SyscallConn()
		if err == nil {
			var blocking bool
			if raw.Control(func(fd uintptr) {
				blocking = unix.SetNonblock(int(fd), false) == nil
			}) == nil && blocking {
				s := &serialSocket{file, raw}
				return s, s.interrupt
			}
		}
	}
	return conn, func() { _ = conn.Close() }
}

type serialSocket struct {
	*os.File
	raw syscall.RawConn
}

func (s *serialSocket) interrupt() {
	_ = s.raw.Control(func(fd uintptr) { _ = unix.Shutdown(int(fd), unix.SHUT_RDWR) })
}

func (s *serialSocket) Close() error {
	// File.Close can wait for an in-flight operation on a descriptor
	// originally opened for nonblocking I/O. Always wake it first.
	s.interrupt()
	return s.File.Close()
}

func dialLocalRoot(ctx context.Context, name string) (displayTransport, error) {
	stream, err := unixstream.Dial(ctx, name)
	if err != nil {
		return nil, err
	}
	return stream, nil
}
