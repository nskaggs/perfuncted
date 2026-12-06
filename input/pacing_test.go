package input

import (
	"testing"
	"time"
)

func TestConfiguredPacing(t *testing.T) {
	const name = "PF_TEST_PACING"
	for _, tc := range []struct {
		raw  string
		want time.Duration
		bad  bool
	}{
		{"", 7 * time.Millisecond, false},
		{"0", 0, false},
		{"50ms", 50 * time.Millisecond, false},
		{"1s", time.Second, false},
		{"-1ms", 0, true},
		{"1001ms", 0, true},
		{"fast", 0, true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv(name, tc.raw)
			got, err := configuredPacing(name, 7*time.Millisecond)
			if (err != nil) != tc.bad || got != tc.want {
				t.Fatalf("configuredPacing(%q) = %v, %v; want %v, bad=%t", tc.raw, got, err, tc.want, tc.bad)
			}
		})
	}
}
