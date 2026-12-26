package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
)

func windowUnderPointerCmd(open sessionOpener) *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{Use: "under-pointer", Short: "Show the window under the pointer without changing focus (KWin or native X11)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info, err := pointerSnapshot(cmd.Context(), open)
			if err != nil {
				return err
			}
			if jsonOutput {
				return newCLIJSONEncoder(cmd.OutOrStdout()).Encode(info)
			}
			return writeCLIMessage(cmd.OutOrStdout(), info.Title)
		}}
	addJSONFlag(cmd, &jsonOutput)
	return cmd
}

func pointerSnapshot(ctx context.Context, open sessionOpener) (window.Info, error) {
	s, err := open(ctx)
	if err != nil {
		return window.Info{}, err
	}
	defer s.Close()                                       //nolint:contextcheck // Close even on cancellation.
	w, err := s.Windows().WithContext(ctx).UnderPointer() //nolint:contextcheck // Scoped context.
	if err != nil {
		return window.Info{}, err
	}
	return w.CachedInfo(), nil
}

func matchesPublicWindow(actual, expected window.Info) bool {
	return actual.StableID() == expected.NativeID && actual.PID == expected.PID && actual.AppID == expected.AppID && actual.Class == expected.Class && actual.SessionID == expected.SessionID && actual.Backend == expected.Backend
}

// Consent can move the pointer and focus. Only the window sampled before
// opening the input session is eligible to receive this command.
func dispatchPinnedKeys(windows perfuncted.WindowBundle, pin window.Info, step perfuncted.Step) error {
	target, err := windows.ResolveID(pin.NativeID, true)
	if err != nil {
		return err
	}
	current := target.CachedInfo()
	if current.Backend != pin.Backend || !sessionwindow.SameIdentity(pin, current) {
		return fmt.Errorf("pointer target changed: %w", perfuncted.ErrWindowIdentityChanged)
	}
	if !current.Active {
		if err := target.Activate(); err != nil {
			return err
		}
		if err := target.WaitActive(); err != nil {
			return err
		}
	}
	return target.DoActive(step)
}

func preflightTargetedKeys(ctx context.Context, text string, lookup sessionOpener, expected *window.Info) (window.Info, error) {
	units, err := input.AtomicKeySequences(ctx, text)
	if err != nil || lookup == nil {
		return window.Info{}, err
	}
	if len(units) == 0 {
		return window.Info{}, fmt.Errorf("empty pointer key sequence: %w", window.ErrInvalidArgument)
	}
	for _, unit := range units {
		if !strings.HasPrefix(unit, "{") {
			return window.Info{}, fmt.Errorf("--expect-pointer requires named keys or chords: %w", window.ErrInvalidArgument)
		}
	}
	info, err := pointerSnapshot(ctx, lookup)
	if err != nil {
		return window.Info{}, err
	}
	if !matchesPublicWindow(info, *expected) {
		return window.Info{}, fmt.Errorf("expected pointer window changed: %w", perfuncted.ErrWindowIdentityChanged)
	}
	return info, nil
}
