package input

import (
	"context"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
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

func TestStartupPacingOverride(t *testing.T) {
	const name = "PF_TEST_PACING"
	t.Setenv(name, "17ms")
	for _, tc := range []struct {
		ctx  context.Context
		want time.Duration
		bad  bool
	}{
		{context.Background(), 17 * time.Millisecond, false},
		{contextutil.WithInputKeyDelay(context.Background(), 0), 0, false},
		{contextutil.WithInputKeyDelay(context.Background(), 20*time.Millisecond), 20 * time.Millisecond, false},
		{contextutil.WithInputKeyDelay(context.Background(), -time.Millisecond), 0, true},
		{contextutil.WithInputKeyDelay(context.Background(), time.Second+time.Millisecond), 0, true},
	} {
		got, err := startupPacing(tc.ctx, name)
		if got != tc.want || (err != nil) != tc.bad {
			t.Fatalf("startupPacing = %v, %v; want %v, bad=%t", got, err, tc.want, tc.bad)
		}
	}
	t.Setenv(name, "invalid")
	if got, err := startupPacing(contextutil.WithInputKeyDelay(context.Background(), 0), name); err != nil || got != 0 {
		t.Fatalf("explicit override must supersede invalid environment: %v, %v", got, err)
	}
}

func TestKeyboardPacingCaptured(t *testing.T) {
	for _, tc := range []struct {
		backend Inputter
		want    time.Duration
	}{
		{nil, 0},
		{(*XTestBackend)(nil), 0},
		{&XTestBackend{delay: 20 * time.Millisecond}, 20 * time.Millisecond},
		{(*WlVirtualBackend)(nil), 0},
		{&WlVirtualBackend{}, 0},
		{&WlVirtualBackend{kbd: &wlKeyboard{keyDelay: 35 * time.Millisecond}}, 35 * time.Millisecond},
	} {
		if got := KeyboardPacing(tc.backend); got != tc.want {
			t.Fatalf("pacing for %T = %v, want %v", tc.backend, got, tc.want)
		}
	}
}
