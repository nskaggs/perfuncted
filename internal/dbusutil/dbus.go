// Package dbusutil provides shared D-Bus utilities for perfuncted.
//go:build linux
// +build linux

package dbusutil

import (
	"context"
	"errors"
	"time"

	"github.com/godbus/dbus/v5"
)

// handshakeCleanupTimeout bounds joining a canceled authentication worker
// after its connection has been closed. It is cleanup only; the caller's
// context determines the handshake deadline.
const handshakeCleanupTimeout = 250 * time.Millisecond

// ProbeContext bounds optional bus discovery without extending a caller's
// deadline. A diagnostic probe must be able to proceed past an unresponsive bus.
func ProbeContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, 2*time.Second)
}

// SessionBusAddress returns a session bus connection using addr when provided.
// When addr is empty it falls back to the current process session bus.
func SessionBusAddress(addr string) (*dbus.Conn, error) {
	return SessionBusAddressContext(context.Background(), addr)
}

// SessionBusAddressContext connects and handshakes with addr while ctx is
// active. A successful connection is owned by the caller and is not tied to
// ctx after this function returns.
func SessionBusAddressContext(ctx context.Context, addr string) (*dbus.Conn, error) {
	if ctx == nil {
		return nil, errors.New("dbusutil: nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if addr == "" {
		// Keep the default bus private, but it still needs the same Auth and
		// Hello negotiation as a connection to an explicit address. Without
		// this, callers can obtain a socket that cannot execute bus methods.
		conn, err := dbus.SessionBusPrivate()
		if err != nil {
			return nil, err
		}
		if err := handshakeContext(ctx, conn); err != nil {
			return nil, errors.Join(err, conn.Close())
		}
		return conn, nil
	}
	return ConnectContext(ctx, addr)
}

// ConnectContext creates a private D-Bus connection and performs its
// authentication handshake under ctx. The returned connection is independent
// of ctx after success.
func ConnectContext(ctx context.Context, addr string, options ...dbus.ConnOption) (*dbus.Conn, error) {
	if ctx == nil {
		return nil, errors.New("dbusutil: nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := dbus.Dial(addr, options...)
	if err != nil {
		return nil, err
	}
	if err := handshakeContext(ctx, conn); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return conn, nil
}

// Auth and Hello predate context-aware godbus APIs. Run them under a small
// cancellation bridge and close the transport on cancellation so blocked
// authentication reads are interrupted and the worker can be joined.
func handshakeContext(ctx context.Context, conn *dbus.Conn) error {
	return runHandshakeContext(ctx, func() error {
		err := conn.Auth(nil)
		if err == nil {
			err = conn.Hello()
		}
		return err
	}, conn.Close)
}

func runHandshakeContext(ctx context.Context, handshake func() error, closeConn func() error) error {
	if ctx == nil {
		return errors.New("dbusutil: nil context")
	}
	// A canceled attempt must never start authentication nor return a late
	// success when the handshake and cancellation become ready together.
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		done <- handshake()
	}()
	select {
	case err := <-done:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	case <-ctx.Done():
		_ = closeConn()
		timer := time.NewTimer(handshakeCleanupTimeout)
		select {
		case handshakeErr := <-done:
			// Caller cancellation remains the result after closing the transport.
			_ = handshakeErr
			timer.Stop()
		case <-timer.C:
		}
		return ctx.Err()
	}
}

// HasService reports whether the given service name is present on the session bus.
func HasService(conn *dbus.Conn, name string) bool {
	available, _ := HasServiceContext(context.Background(), conn, name)
	return available
}

// HasServiceContext reports whether name is present on conn and permits the
// bus method call to be canceled before the service snapshot arrives.
func HasServiceContext(ctx context.Context, conn *dbus.Conn, name string) (bool, error) {
	if ctx == nil {
		return false, errors.New("dbusutil: nil context")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if conn == nil {
		return false, nil
	}
	var present bool
	if err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.NameHasOwner", 0, name).Store(&present); err != nil {
		return false, err
	}
	return present, nil
}
