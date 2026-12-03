// Package contextutil contains implementation-only context helpers.
package contextutil

import (
	"context"
	"errors"
	"io"
	"time"
)

// Default returns ctx when non-nil and a background context otherwise.
func Default(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// WithTimeoutFallback bounds direct calls that do not carry a deadline while
// leaving a caller or session deadline authoritative when one is present.
func WithTimeoutFallback(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx = Default(ctx)
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

// ErrorWithCause keeps the standard cancellation/deadline category
// while retaining a caller-supplied cancellation cause for diagnostics.
func ErrorWithCause(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	err := ctx.Err()
	if err == nil {
		return nil
	}
	cause := context.Cause(ctx)
	if cause == nil {
		return err
	}
	if errors.Is(cause, err) {
		return cause
	}
	return errors.Join(err, cause)
}

// Writer checks ctx before each chunk and rejects incomplete writes. A write
// already in progress remains owned by dst.
func Writer(ctx context.Context, dst io.Writer) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		if err := ErrorWithCause(ctx); err != nil {
			return 0, err
		}
		n, err := dst.Write(p)
		if err == nil && n != len(p) {
			return n, io.ErrShortWrite
		}
		return n, err
	})
}

type writerFunc func([]byte) (int, error)

func (write writerFunc) Write(p []byte) (int, error) { return write(p) }

// Reader checks ctx before handing each read to src. The caller owns
// interrupting a read that is already in progress.
func Reader(ctx context.Context, src io.Reader) io.Reader {
	return readerFunc(func(p []byte) (int, error) {
		if err := ErrorWithCause(ctx); err != nil {
			return 0, err
		}
		return src.Read(p)
	})
}

type readerFunc func([]byte) (int, error)

func (read readerFunc) Read(p []byte) (int, error) { return read(p) }

// noninteractiveStartupKey carries only a restriction on implicit backend
// acquisition. It cannot grant access to a provider or alter operation policy.
type noninteractiveStartupKey struct{}

// WithNoninteractiveStartup forbids provisioning and consent-sensitive
// fallback during implicit session capability acquisition.
func WithNoninteractiveStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), noninteractiveStartupKey{}, true)
}

// NoninteractiveStartup reports whether startup is restricted to existing,
// noninteractive resources.
func NoninteractiveStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(noninteractiveStartupKey{}) == true
}
