//go:build !linux

package xgb

import (
	"io"
	"net"
)

func serialTransport(conn net.Conn) (io.ReadWriteCloser, func()) {
	return conn, func() { _ = conn.Close() }
}
