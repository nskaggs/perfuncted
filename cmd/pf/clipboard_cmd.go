package main

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/clipboard"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/spf13/cobra"
)

func clipboardCmd(openPF sessionOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "clipboard", Short: "Clipboard operations"}

	get := &cobra.Command{
		Use:   "get",
		Short: "Print clipboard contents",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeClipboardSelection(cmd.Context(), openPF, cmd.OutOrStdout(), false)
		},
	}

	var stdin bool
	set := &cobra.Command{
		Use:   "set <text>",
		Short: "Set clipboard contents",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !stdin {
				if err := cobra.ExactArgs(1)(cmd, args); err != nil {
					return err
				}
				return setClipboardSelection(cmd.Context(), openPF, args[0])
			}
			value, err := readKeyboardText(cmd.Context(), cmd.InOrStdin(), args, stdin)
			if err != nil {
				return err
			}
			if strings.IndexByte(value, 0) >= 0 {
				return errors.New("clipboard text must not contain NUL")
			}
			return setClipboardSelection(cmd.Context(), openPF, value)
		},
	}
	set.Flags().BoolVar(&stdin, "stdin", false, "read text from stdin")

	cmd.AddCommand(get, set, clipboardSelectionCmd(openPF))

	return cmd
}

func clipboardSelectionCmd(openPF sessionOpener) *cobra.Command {
	return &cobra.Command{
		Use:   "selection",
		Short: "Print highlighted text from the desktop primary selection",
		Long:  "Print text published to the desktop primary selection, without reading or modifying the ordinary clipboard. Applications that do not publish a primary selection may not expose their selected text.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeClipboardSelection(cmd.Context(), openPF, cmd.OutOrStdout(), true)
		},
	}
}

func setClipboardSelection(ctx context.Context, openPF sessionOpener, value string) error {
	startup := contextutil.WithClipboardCommandStartup(withCLIClipboardOwner(ctx))
	startup = contextutil.WithClipboardSetStartup(startup, value)
	pf, err := openPF(startup)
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
	out, closeOutput, err := cancellableOutput(ctx, out)
	if err != nil {
		return err
	}
	defer closeOutput()
	return writeClipboardText(out, value)
}

func openHostClipboard(ctx, startup context.Context) (clipboard.Clipboard, error) {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return nil, err
	}
	backend, err := clipboard.OpenRuntimeContext(startup, env.Current())
	startupErr := contextutil.ErrorWithCause(startup)
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		if backend != nil {
			_ = backend.Close()
		}
		return nil, ctxErr
	}
	if err = errors.Join(err, startupErr); err != nil {
		if backend != nil {
			_ = backend.Close()
		}
		return nil, &perfuncted.CapabilityError{Capability: perfuncted.CapabilityClipboard, Operation: "open", Err: errors.Join(perfuncted.ErrUnavailable, err)}
	}
	return backend, nil
}

func setHostX11Clipboard(ctx context.Context, value string) error {
	ctx = contextutil.Default(ctx)
	policy := perfuncted.DefaultTimeoutPolicy
	if executable := contextutil.ClipboardOwnerExecutable(withCLIClipboardOwner(ctx)); executable != "" {
		writeCtx, cancel := context.WithTimeout(ctx, policy.Medium)
		handled, err := clipboard.TryX11ClipboardOwner(writeCtx, executable, value)
		cancel()
		if handled {
			if err != nil {
				return &perfuncted.OperationError{Capability: perfuncted.CapabilityClipboard, Operation: "set", Err: err}
			}
			return nil
		}
	}
	startup, stopStartup := context.WithTimeout(contextutil.WithClipboardCommandStartup(ctx), policy.Startup)
	backend, err := openHostClipboard(ctx, startup)
	stopStartup()
	if err != nil {
		return err
	}
	defer backend.Close()
	writeCtx, cancelWrite := context.WithTimeout(ctx, policy.Medium)
	defer cancelWrite()
	if ctxErr := contextutil.ErrorWithCause(writeCtx); ctxErr != nil {
		return ctxErr
	}
	if err = backend.Set(writeCtx, value); err != nil {
		err = &perfuncted.OperationError{Capability: perfuncted.CapabilityClipboard, Operation: "set", Err: err}
	}
	if ctxErr := contextutil.ErrorWithCause(writeCtx); ctxErr != nil {
		return errors.Join(ctxErr, err)
	}
	return err
}

func setHostWaylandClipboard(ctx context.Context, value string) (bool, error) {
	policy := perfuncted.DefaultTimeoutPolicy
	writeCtx, cancel := context.WithTimeout(withCLIClipboardOwner(ctx), min(policy.Startup, policy.Medium))
	defer cancel()
	handled, err := clipboard.TryVerifiedWaylandOwner(writeCtx, env.Current(), value)
	if !handled || err == nil {
		return handled, err
	}
	return true, &perfuncted.OperationError{Capability: perfuncted.CapabilityClipboard, Operation: "set", Err: err}
}

func writeHostClipboardSelection(ctx context.Context, out io.Writer, primary bool) error {
	ctx = contextutil.Default(ctx)
	policy := perfuncted.DefaultTimeoutPolicy
	// Discovery and selection transfer share the private command lifetime.
	// Each stage still has its own timeout and completion checks.
	serial, release := contextutil.WithSerialOperationDeadlines(contextutil.WithClipboardCommandStartup(ctx))
	defer release()
	startup, op, _ := contextutil.StartSerialOperationDeadline(serial, policy.Startup)
	backend, err := openHostClipboard(ctx, startup)
	op.Finish(nil)
	if err != nil {
		return err
	}
	defer backend.Close()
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
	query, op, _ := contextutil.StartSerialOperationDeadline(serial, policy.Medium)
	defer op.Finish(nil)
	out, closeOutput, err := cancellableOutput(query, out)
	if err != nil {
		return err
	}
	defer closeOutput()
	if stdout, isFile := out.(*os.File); isFile {
		if native, ok := backend.(interface {
			WriteWaylandSelection(context.Context, bool, *os.File) (bool, error, error)
		}); ok {
			handled, readErr, writeErr := native.WriteWaylandSelection(query, primary, stdout)
			if handled {
				if readErr != nil {
					return clipboardReadError(operation, readErr)
				}
				return writeErr
			}
		}
	}
	value, err := read(query)
	if queryErr := contextutil.ErrorWithCause(query); queryErr != nil {
		return queryErr
	}
	if err != nil {
		return clipboardReadError(operation, err)
	}
	return writeClipboardText(out, value)
}

func clipboardReadError(operation string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, clipboard.ErrPrimaryUnsupported) {
		err = errors.Join(perfuncted.ErrUnsupported, err)
	}
	return &perfuncted.OperationError{Capability: perfuncted.CapabilityClipboard, Operation: operation, Err: err}
}

func writeClipboardText(out io.Writer, value string) error {
	n, err := io.WriteString(out, value)
	if err == nil && n != len(value) {
		return io.ErrShortWrite
	}
	return err
}

// ── helpers ───────────────────────────────────────────────────────────────────────────
