package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/spf13/cobra"
)

func canonicalWindowActionSelector(cmd *cobra.Command) (string, windowResolver, error) {
	var selected []string
	for _, flag := range []string{"window", "window-contains", "id"} {
		if cmd.Flags().Changed(flag) {
			selected = append(selected, flag)
		}
	}
	if len(selected) != 1 {
		return "", nil, fmt.Errorf("%w: choose exactly one of --id, --window, and --window-contains", perfuncted.ErrInvalidArgument)
	}
	flag := selected[0]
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

func addCanonicalWindowActionFlags(cmd *cobra.Command) {
	cmd.Flags().String("window", "", "unique exact case-insensitive window title")
	cmd.Flags().String("window-contains", "", "unique case-insensitive title substring")
	cmd.Flags().String("id", "", "stable native window ID")
}
