package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Reject explicit false instead of falling back to the entire desktop or
// an untargeted input command when a window selector was supplied.
func addActiveWindowFlag(flags *pflag.FlagSet, active *bool) {
	flags.BoolFunc("active", "select the window with keyboard focus", func(value string) error {
		if on, err := strconv.ParseBool(value); err != nil || !on {
			return fmt.Errorf("%w: --active requires true", perfuncted.ErrInvalidArgument)
		}
		if active != nil {
			*active = true
		}
		return nil
	})
}

func activeWindow(ctx context.Context, bundle perfuncted.WindowBundle) (*perfuncted.Window, error) {
	target, err := bundle.WithContext(ctx).Find(windowListMatch(true)) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if err != nil {
		return nil, err
	}
	return target, checkWaitedActive(ctx, target)
}

func canonicalWindowActionSelector(cmd *cobra.Command) (string, windowResolver, error) {
	return windowActionSelector(cmd, nil)
}

func windowActionSelector(cmd *cobra.Command, script *scriptRunner) (string, windowResolver, error) {
	var selected []string
	for _, flag := range []string{"window", "window-contains", "id", "active"} {
		if cmd.Flags().Changed(flag) {
			selected = append(selected, flag)
		}
	}
	if len(selected) == 0 && script != nil && (script.checkedSelection || script.selectedWindow != nil) {
		return "", func(context.Context, perfuncted.WindowBundle, string) (*perfuncted.Window, error) {
			return script.resolveScriptWindow(screenWindowSelector{})
		}, nil
	}
	if len(selected) != 1 {
		return "", nil, fmt.Errorf("%w: choose exactly one of --active, --id, --window, or --window-contains", perfuncted.ErrInvalidArgument)
	}
	flag := selected[0]
	if flag == "active" {
		return "", func(ctx context.Context, bundle perfuncted.WindowBundle, _ string) (*perfuncted.Window, error) {
			if script == nil {
				return activeWindow(ctx, bundle)
			}
			return script.activeInputTarget(ctx, bundle)
		}, nil
	}
	value, err := cmd.Flags().GetString(flag)
	if err != nil {
		return "", nil, err
	}
	if strings.TrimSpace(value) == "" {
		return "", nil, fmt.Errorf("%w: --%s must be nonempty", perfuncted.ErrInvalidArgument, flag)
	}
	return value, func(ctx context.Context, bundle perfuncted.WindowBundle, _ string) (*perfuncted.Window, error) {
		selector := screenWindowSelector{kind: flag, title: value, id: value}
		return resolveScreenWindow(ctx, bundle, selector)
	}, nil
}

func (s *scriptRunner) activeInputTarget(ctx context.Context, bundle perfuncted.WindowBundle) (*perfuncted.Window, error) {
	target := s.pendingActivation
	if target == nil {
		return activeWindow(ctx, bundle)
	}
	if err := waitWindowActive(contextutil.WithX11ActivationLookup(ctx), target, defaultActivationVerifyTimeout, 2*time.Millisecond); err != nil {
		return nil, err
	}
	return target, checkWaitedActive(ctx, target)
}

type waitedActiveKey struct{}

func waitedActive(ctx context.Context) *window.Info {
	expected, _ := ctx.Value(waitedActiveKey{}).(*window.Info)
	return expected
}

func checkWaitedActive(ctx context.Context, target *perfuncted.Window) error {
	if expected := waitedActive(ctx); expected != nil {
		current := target.CachedInfo()
		if current.Backend != expected.Backend || !sessionwindow.SameIdentity(*expected, current) {
			return fmt.Errorf("active window changed after window wait: %w", perfuncted.ErrWindowIdentityChanged)
		}
	}
	return nil
}

func addCanonicalWindowActionFlags(cmd *cobra.Command) {
	addActiveWindowFlag(cmd.Flags(), nil)
	cmd.Flags().String("window", "", "unique exact case-insensitive window title")
	cmd.Flags().String("window-contains", "", "unique case-insensitive title substring")
	cmd.Flags().String("id", "", "stable native window ID (use --window across commands for session-only wlr- IDs)")
}

// Session-local wlroots IDs cannot be resolved in a separate preflight session.
func shouldCheckRemoteInputWindow(cfg *cliConfig, id string) bool {
	return cfg != nil && cfg.inputBackend == "remote-desktop" && !cfg.nested &&
		id != "" && !strings.HasPrefix(strings.TrimSpace(id), "wlr-")
}

func checkWindowBeforeInput(ctx context.Context, open sessionOpener, id string, expected *window.Info) error {
	if open == nil {
		return nil
	}
	session, err := open(ctx)
	if err != nil {
		return err
	}
	defer session.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	if expected != nil {
		id = expected.NativeID
	}
	target, err := resolveWindowID(ctx, session.Windows(), id, true)
	// Before authorization only check identity. The target may gain focus
	// during authorization, so focus still needs checking before dispatch.
	if expected != nil && (errors.Is(err, window.ErrWindowNotFound) ||
		(err == nil && !matchesPublicWindow(target.CachedInfo(), *expected))) {
		return errExpectedActiveWindowChanged
	}
	return err
}

func preflightWindowClick(ctx context.Context, open sessionOpener, resolve windowResolver, selection string) error {
	session, err := open(ctx)
	if err != nil {
		return err
	}
	defer session.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	_, _, err = windowClickInfo(ctx, session.Windows(), resolve, selection)
	return err
}

func windowClickInfo(ctx context.Context, windows perfuncted.WindowBundle, resolve windowResolver, selection string) (window.Info, string, error) {
	target, err := resolve(ctx, windows, selection)
	if err != nil {
		return window.Info{}, "", err
	}
	info, err := target.WithContext(ctx).Info() //nolint:contextcheck // The scoped handle binds the caller context.
	if err != nil {
		return window.Info{}, "", err
	}
	id := target.ID().String()
	if info.Minimized || info.Visibility == "hidden" {
		return window.Info{}, "", fmt.Errorf("cannot click relative to hidden or minimized window %s: %w", id, perfuncted.ErrUnsupported)
	}
	return info, id, nil
}
