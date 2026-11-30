package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

var (
	version = ""
	commit  = "none"
	date    = "unknown"
	builtBy = "unknown"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := run(ctx, os.Args[1:])
	os.Exit(code) //nolint:gocritic // exitAfterDefer: defer stop() runs before os.Exit in process exit
}

func run(ctx context.Context, args []string) int {
	return runWithFactory(ctx, args, defaultOpenPFFactory)
}

func runWithFactory(
	ctx context.Context,
	args []string,
	openPFFactory cliOpenFactory,
) int {
	ctx = contextutil.Default(ctx)
	if len(args) == 1 && args[0] == "version" {
		// The version report has no desktop or root-flag dependency. Avoid
		// constructing the full command tree for this frequent probe.
		cmd := versionCmd()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{})
		if err := cmd.ExecuteContext(ctx); err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), err)
			return 1
		}
		return 0
	}
	cmd := newRootCmd(openPFFactory) //nolint:contextcheck // cobra command doesn't accept context at construction time
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
		return 1
	}
	return 0
}
