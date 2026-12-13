package main

import (
	"context"
	"io"

	"github.com/nskaggs/perfuncted/v2/internal/selfupdate"
	"github.com/spf13/cobra"
)

func updateCmd() *cobra.Command {
	return updateCommand(selfupdate.Run)
}

func updateCommand(run func(context.Context, io.Writer, string, string, bool) error) *cobra.Command {
	var check bool
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Check for and explicitly install the latest verified stable standalone release",
		Long:  "Update an official standalone release installed at ~/.local/bin/pf. Only this command contacts GitHub; ordinary commands never check or install updates. Package-managed installations must use their original installation method.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd.Context(), cmd.OutOrStdout(), reportedVersion(), builtBy, check)
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "Check for a new stable version without replacing pf")
	return cmd
}
