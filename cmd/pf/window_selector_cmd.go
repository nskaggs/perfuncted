package main

import (
	"context"
	"fmt"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/spf13/cobra"
)

// canonicalWindowActionSelector retains positional substring semantics while
// making new flag forms mutually exclusive and exact by default.
func canonicalWindowActionSelector(cmd *cobra.Command, args []string) (string, func(context.Context, perfuncted.WindowBundle, string) (*perfuncted.Window, error), error) {
	var selected []string
	for _, flag := range []string{"window", "window-contains", "window-id"} {
		if cmd.Flags().Changed(flag) {
			selected = append(selected, flag)
		}
	}
	if len(selected) == 0 {
		if err := cobra.ExactArgs(1)(cmd, args); err != nil {
			return "", nil, err
		}
		return args[0], findWindowByTitle, nil
	}
	if len(selected) != 1 || len(args) != 0 {
		return "", nil, fmt.Errorf("%w: choose one positional title or window selector", perfuncted.ErrInvalidArgument)
	}
	flag := selected[0]
	value, err := cmd.Flags().GetString(flag)
	if err != nil {
		return "", nil, err
	}
	if value == "" {
		return "", nil, fmt.Errorf("%w: --%s must be nonempty", perfuncted.ErrInvalidArgument, flag)
	}
	return value, func(ctx context.Context, bundle perfuncted.WindowBundle, _ string) (*perfuncted.Window, error) {
		selector := screenWindowSelector{kind: flag, title: value, id: value}
		return resolveScreenWindow(ctx, bundle, selector)
	}, nil
}

func addCanonicalWindowActionFlags(cmd *cobra.Command) {
	cmd.Flags().String("window", "", "unique exact case-insensitive window title")
	cmd.Flags().String("window-contains", "", "unique case-insensitive title substring")
	cmd.Flags().String("window-id", "", "stable native window ID")
}
