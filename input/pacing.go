package input

import (
	"fmt"
	"os"
	"time"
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
