//go:build !linux

package xgb

import (
	"context"
	"io"
)

func serialTransport(conn io.ReadWriteCloser) (io.ReadWriteCloser, func()) {
	return conn, func() { _ = conn.Close() }
}

func dialLocalRoot(ctx context.Context, name string) (displayTransport, error) {
	return dialUnixDisplay(ctx, name)
}
