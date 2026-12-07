package main

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/clipboard"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/spf13/cobra"
)

func clipboardCmd(openPF sessionOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "clipboard", Short: "Clipboard operations"}

	var primary bool
	get := &cobra.Command{
		Use:   "get",
		Short: "Print clipboard contents",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeClipboardSelection(cmd.Context(), openPF, cmd.OutOrStdout(), primary)
		},
	}

	get.Flags().BoolVar(&primary, "primary", false, "compatibility alias for selected-text")
	_ = get.Flags().MarkHidden("primary")

	set := &cobra.Command{
		Use:   "set <text>",
		Short: "Set clipboard contents",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return setClipboardSelection(cmd.Context(), openPF, args[0])
		},
	}

	cmd.AddCommand(get, set)

	return cmd
}

func selectedTextCmd(openPF sessionOpener) *cobra.Command {
	return &cobra.Command{
		Use:   "selected-text",
		Short: "Print highlighted text from the desktop primary selection",
		Long:  "Print text published to the desktop primary selection, without reading or modifying the ordinary clipboard. Applications that do not publish a primary selection may not expose their selected text.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeClipboardSelection(cmd.Context(), openPF, cmd.OutOrStdout(), true)
		},
	}
}

func setClipboardSelection(ctx context.Context, openPF sessionOpener, value string) error {
	pf, err := openPF(contextutil.WithClipboardCommandStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close()                                  //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	return pf.Clipboard().WithContext(ctx).Set(value) //nolint:contextcheck // The scoped handle already binds the caller context.
}

func writeClipboardSelection(ctx context.Context, openPF sessionOpener, out io.Writer, primary bool) error {
	pf, err := openPF(contextutil.WithClipboardCommandStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	cb := pf.Clipboard().WithContext(ctx)
	var value string
	if primary {
		value, err = cb.GetPrimary() //nolint:contextcheck // The scoped handle already binds the caller context.
	} else {
		value, err = cb.Get() //nolint:contextcheck // The scoped handle already binds the caller context.
	}
	if err != nil {
		return err
	}
	return writeClipboardText(out, value)
}

func writeHostClipboardSelection(ctx context.Context, out io.Writer, primary bool) error {
	ctx = contextutil.Default(ctx)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	policy := perfuncted.DefaultTimeoutPolicy
	startup, cancelStartup := context.WithTimeout(contextutil.WithClipboardCommandStartup(ctx), policy.Startup)
	backend, err := clipboard.OpenRuntimeContext(startup, env.Current())
	startupErr := contextutil.ErrorWithCause(startup)
	cancelStartup()
	if backend != nil {
		defer backend.Close()
	}
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		return ctxErr
	}
	if err = errors.Join(err, startupErr); err != nil {
		return &perfuncted.CapabilityError{Capability: perfuncted.CapabilityClipboard, Operation: "open", Err: errors.Join(perfuncted.ErrUnavailable, err)}
	}
	operation, read := "get", backend.Get
	if primary {
		operation = "get-primary"
		reader, ok := backend.(clipboard.PrimaryReader)
		supported, reports := backend.(interface{ SupportedOperations() []string })
		if !ok || reports && !slices.Contains(supported.SupportedOperations(), operation) {
			return &perfuncted.CapabilityError{Capability: perfuncted.CapabilityClipboard, Operation: operation, Err: perfuncted.ErrUnsupported}
		}
		read = reader.GetPrimary
	}
	query, cancelQuery := context.WithTimeout(ctx, policy.Medium)
	defer cancelQuery()
	value, err := read(query)
	if queryErr := contextutil.ErrorWithCause(query); queryErr != nil {
		return queryErr
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if errors.Is(err, clipboard.ErrPrimaryUnsupported) {
			err = errors.Join(perfuncted.ErrUnsupported, err)
		}
		return &perfuncted.OperationError{Capability: perfuncted.CapabilityClipboard, Operation: operation, Err: err}
	}
	return writeClipboardText(out, value)
}

func writeClipboardText(out io.Writer, value string) error {
	n, err := io.WriteString(out, value)
	if err == nil && n != len(value) {
		return io.ErrShortWrite
	}
	return err
}

// ── helpers ───────────────────────────────────────────────────────────────────────────
