package xgb

import (
	"io"
	"net"

	"golang.org/x/sys/unix"
)

// A local fixed-reply stream can wait for X11 directly on the calling
// thread. Shutdown wakes blocking reads and writes when the request ends.
func serialTransport(conn net.Conn) (io.ReadWriteCloser, func()) {
	if local, ok := conn.(*net.UnixConn); ok {
		file, err := local.File()
		if err == nil {
			raw, err := file.SyscallConn()
			if err == nil {
				_ = local.Close()
				_ = file.Fd() // Switch this privately owned socket to blocking I/O.
				return file, func() {
					_ = raw.Control(func(fd uintptr) { _ = unix.Shutdown(int(fd), unix.SHUT_RDWR) })
				}
			}
			_ = file.Close()
		}
	}
	return conn, func() { _ = conn.Close() }
}
