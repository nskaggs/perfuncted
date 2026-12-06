package input

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// configuredPacing captures the process setting at backend creation. A zero
// delay still checks cancellation through sleepContext. Invalid settings fail
// before the backend opens a device.
func configuredPacing(name string, fallback time.Duration) (time.Duration, error) {
	raw, ok := os.LookupEnv(name)
	if !ok || raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 || d > time.Second {
		return 0, fmt.Errorf("%s must be a duration between 0 and 1s", name)
	}
	return d, nil
}

// startupPacing gives an explicit command-scoped delay precedence over the
// environment without changing process-global settings.
func startupPacing(ctx context.Context, name string) (time.Duration, error) {
	if delay, ok := contextutil.InputKeyDelay(ctx); ok {
		if delay < 0 || delay > time.Second {
			return 0, fmt.Errorf("input key delay must be between 0 and 1s")
		}
		return delay, nil
	}
	return configuredPacing(name, 0)
}
