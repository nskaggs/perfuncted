package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/jsonutil"
	"github.com/spf13/cobra"
)

func inputStateCmd(openObserver sessionOpener) *cobra.Command {
	var keyName, lockName, buttonName, until string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "state",
		Short: "Query or wait for a key, lock, or mouse-button state",
		Long: `Query one input state through a read-only observation backend.
With --until, return immediately if the state already matches, otherwise
sample until it matches. Brief transitions can be missed. For events use
pf input hotkey listen.
On X11, results report aggregate logical state with unknown physical-versus-
synthetic provenance. They do not record key history or infer state from prior
Perfuncted input commands. Other backends return an explicit unsupported error.
This currently requires native X11 with XI2; Wayland and XWayland are unsupported.
It does not request root or input-device access. Caps Lock's lock state is
separate from whether the Caps Lock key is held.`,
		Example: "pf input state --key shift --until released && pf type hello\npf input state --lock capslock\npf input state --button left",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var kind, value string
			for _, selector := range [...]struct{ kind, value string }{
				{"key", keyName}, {"lock", lockName}, {"button", buttonName},
			} {
				if cmd.Flags().Changed(selector.kind) {
					if kind != "" {
						return fmt.Errorf("select exactly one of --key, --lock, or --button")
					}
					kind, value = selector.kind, selector.value
				}
			}
			ctx := cmd.Context()
			if cmd.Flags().Changed("until") {
				valid := until == "pressed" || until == "released"
				if kind == "lock" {
					valid = until == "enabled" || until == "disabled"
				}
				if !valid {
					return fmt.Errorf("invalid --until %q for %s", until, kind)
				}
				if timeout <= 0 {
					return fmt.Errorf("--timeout must be positive")
				}
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			} else if cmd.Flags().Changed("timeout") {
				return fmt.Errorf("--timeout requires --until")
			}
			return writeInputState(ctx, openObserver, cmd.OutOrStdout(), kind, value, input.StateValue(until))
		},
	}
	cmd.Flags().StringVar(&keyName, "key", "", "named key or modifier to query")
	cmd.Flags().StringVar(&lockName, "lock", "", "lock-key state to query (capslock, numlock, scrolllock)")
	cmd.Flags().StringVar(&buttonName, "button", "", "mouse button to query (left, middle, right, button4, button5)")
	cmd.Flags().StringVar(&until, "until", "", "wait for pressed or released (locks: enabled or disabled)")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Second, "maximum wait with --until")
	return cmd
}

func validateInputStateQuery(kind, value string) (button int, err error) {
	switch kind {
	case "key":
		return 0, input.ValidateKeyStateQuery(value)
	case "lock":
		return 0, input.ValidateLockStateQuery(value)
	case "button":
		return parseInputStateButton(value)
	default:
		return 0, fmt.Errorf("select exactly one of --key, --lock, or --button")
	}
}

func writeInputState(ctx context.Context, openObserver sessionOpener, out io.Writer, kind, value string, until input.StateValue) error {
	button, err := validateInputStateQuery(kind, value)
	if err != nil {
		return err
	}
	pf, err := openObserver(contextutil.WithInputStateStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.

	observer := pf.InputObservation().WithContext(ctx)
	var state input.StateObservation
	for {
		switch kind {
		case "key":
			state, err = observer.KeyState(value) //nolint:contextcheck // The scoped handle already binds the caller context.
		case "lock":
			state, err = observer.LockState(value) //nolint:contextcheck // The scoped handle already binds the caller context.
		case "button":
			state, err = observer.MouseButtonState(button) //nolint:contextcheck // The scoped handle already binds the caller context.
		}
		if err != nil {
			return err
		}
		if until == "" || state.State == until {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	var inline [256]byte
	line := jsonutil.AppendString(append(inline[:0], `{"kind":`...), state.Kind)
	line = jsonutil.AppendString(append(line, `,"name":`...), state.Name)
	line = jsonutil.AppendString(append(line, `,"state":`...), string(state.State))
	line = jsonutil.AppendString(append(line, `,"provider":`...), state.Provider)
	line = jsonutil.AppendString(append(line, `,"provenance":`...), state.Provenance)
	line, err = state.ObservedAt.AppendText(append(line, `,"observed_at":"`...))
	if err != nil {
		return err
	}
	_, err = (completeCLIWriter{out}).Write(append(line, '"', '}', '\n'))
	return err
}

func parseInputStateButton(value string) (int, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "left", "1", "button1":
		return 1, nil
	case "middle", "2", "button2":
		return 2, nil
	case "right", "3", "button3":
		return 3, nil
	case "button4", "4":
		return 4, nil
	case "button5", "5":
		return 5, nil
	default:
		return 0, fmt.Errorf("invalid mouse button %q", value)
	}
}
