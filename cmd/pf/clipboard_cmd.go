package main

import "github.com/spf13/cobra"

func clipboardCmd(openPF sessionOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "clipboard", Short: "Clipboard operations"}

	var primary bool
	get := &cobra.Command{
		Use:   "get",
		Short: "Print clipboard contents",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			cb := pf.Clipboard().WithContext(cmd.Context())
			var s string
			if primary {
				s, err = cb.GetPrimary()
			} else {
				s, err = cb.Get()
			}
			if err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "%s", s)
		},
	}

	get.Flags().BoolVar(&primary, "primary", false, "read the highlighted primary selection instead of the clipboard")

	set := &cobra.Command{
		Use:   "set <text>",
		Short: "Set clipboard contents",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pf, err := openPF(cmd.Context())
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

// ── helpers ───────────────────────────────────────────────────────────────────────────
