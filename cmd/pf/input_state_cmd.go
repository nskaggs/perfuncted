package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/spf13/cobra"
)

func inputStateCmd(openObserver sessionOpener) *cobra.Command {
	var keyName, lockName, buttonName, output string
	cmd := &cobra.Command{
		Use:   "state",
		Short: "Query one current key, lock, or mouse-button state",
		Long: `Query one input state on demand through a read-only observation backend.
On X11, results report aggregate logical state with unknown physical-versus-
synthetic provenance. They do not record key history or infer state from prior
Perfuncted input commands. Other backends return an explicit unsupported error.
This currently requires native X11 with XI2; Wayland and XWayland are unsupported.
It does not request root or input-device access. Caps Lock's lock state is
separate from whether the Caps Lock key is held.`,
		Example: "pf input state --key shift\npf input state --lock capslock\npf input state --button left",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if output != "json" {
				return fmt.Errorf("unsupported output %q (use json)", output)
			}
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
			return writeInputState(cmd.Context(), openObserver, cmd.OutOrStdout(), kind, value)
		},
	}
	cmd.Flags().StringVar(&keyName, "key", "", "named key or modifier to query")
	cmd.Flags().StringVar(&lockName, "lock", "", "lock-key state to query (capslock, numlock, scrolllock)")
	cmd.Flags().StringVar(&buttonName, "button", "", "mouse button to query (left, middle, right, button4, button5)")
	cmd.Flags().StringVar(&output, "output", "json", "output format: json")
	return cmd
}

func writeInputState(ctx context.Context, openObserver sessionOpener, out io.Writer, kind, value string) error {
	var button int
	var err error
	switch kind {
	case "key":
		err = input.ValidateKeyStateQuery(value)
	case "lock":
		err = input.ValidateLockStateQuery(value)
	case "button":
		button, err = parseInputStateButton(value)
	default:
		return fmt.Errorf("select exactly one of --key, --lock, or --button")
	}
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
	var inline [256]byte
	line := appendCLIJSONString(append(inline[:0], `{"kind":`...), state.Kind)
	line = appendCLIJSONString(append(line, `,"name":`...), state.Name)
	line = appendCLIJSONString(append(line, `,"state":`...), string(state.State))
	line = appendCLIJSONString(append(line, `,"provider":`...), state.Provider)
	line = appendCLIJSONString(append(line, `,"provenance":`...), state.Provenance)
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
