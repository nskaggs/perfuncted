package main

import (
	"context"
	"io"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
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

	get.Flags().BoolVar(&primary, "primary", false, "read the highlighted primary selection instead of the clipboard")

	set := &cobra.Command{
		Use:   "set <text>",
		Short: "Set clipboard contents",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pf, err := openPF(contextutil.WithClipboardCommandStartup(cmd.Context()))
			if err != nil {
				return err
			}
			defer pf.Close()
			return pf.Clipboard().WithContext(cmd.Context()).Set(args[0])
		},
	}

	cmd.AddCommand(get, set)

	return cmd
}

func writeClipboardSelection(ctx context.Context, openPF sessionOpener, out io.Writer, primary bool) error {
	pf, err := openPF(contextutil.WithClipboardCommandStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close()
	cb := pf.Clipboard().WithContext(ctx)
	var value string
	if primary {
		value, err = cb.GetPrimary()
	} else {
		value, err = cb.Get()
	}
	if err != nil {
		return err
	}
	n, err := io.WriteString(out, value)
	if err == nil && n != len(value) {
		return io.ErrShortWrite
	}
	return err
}

// ── helpers ───────────────────────────────────────────────────────────────────────────
