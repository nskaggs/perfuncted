// Package poll provides context-aware polling helpers.
package poll

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// ErrNilFunction is returned when a poll helper receives a nil callback.
var ErrNilFunction = errors.New("nil function")

// AdaptivePoll returns an exponentially backing-off poll duration. base is
// the starting duration and max is the cap.
func AdaptivePoll(attempt int, base, max time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if base <= 0 || max <= 0 {
		return 0
	}
	if base >= max {
		return max
	}

	d := base
	for range attempt {
		if d > max-d {
			return max
		}
		d *= 2
	}
	return d
}

// Clamp returns d, replacing non-positive durations with the default interval.
func Clamp(d time.Duration) time.Duration {
	if d <= 0 {
		return 10 * time.Millisecond
	}
	return d
}

// WaitFunc polls fn every poll interval until fn returns a value with no error,
// or ctx is done.
func WaitFunc[T any](ctx context.Context, pollInterval time.Duration, fn func() (T, error)) (T, error) {
	ctx = contextutil.Default(ctx)
	if fn == nil {
		var zero T
		return zero, fmt.Errorf("poll.WaitFunc: %w", ErrNilFunction)
	}
	pollInterval = Clamp(pollInterval)
	// Most conditions are already satisfied. Allocate a ticker only if
	// the first evaluation actually requires another observation.
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()

	for {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			var zero T
			return zero, fmt.Errorf("poll.WaitFunc: %w", err)
		}

		result, err := fn()
		if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
			var zero T
			return zero, fmt.Errorf("poll.WaitFunc: %w", ctxErr)
		}
		if err == nil {
			return result, nil
		}
		if ticker == nil {
			ticker = time.NewTicker(pollInterval)
		}
		select {
		case <-ctx.Done():
			var zero T
			return zero, fmt.Errorf("poll.WaitFunc: %w", contextutil.ErrorWithCause(ctx))
		case <-ticker.C:
		}
	}
}
