package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/spf13/cobra"
)

// semanticActionCmd is a thin adapter to the guarded locator transaction.
// Legacy action/text commands retain their existing wire contracts.
func semanticActionCmd(openPF, openWindowPF sessionOpener, fill bool, script *scriptRunner) *cobra.Command { //nolint:gocyclo // Validate flags before opening the session and serialize one guarded action.
	var opts accessibilityCLIOptions
	var query accessibility.Query
	var attributes []string
	var expect string
	var timeout time.Duration
	use, short := "click", "Invoke a unique accessible control's default action"
	validateArgs := cobra.NoArgs
	var stdin bool
	if fill {
		use, short = "fill [TEXT | --stdin]", "Replace a unique accessible control's editable text (empty text clears the control)"
		validateArgs = cobra.MaximumNArgs(1)
	}
	cmd := &cobra.Command{Use: use, Short: short, Args: validateArgs, RunE: func(c *cobra.Command, args []string) error {
		if err := opts.requireScopeFlags(c); err != nil {
			return err
		}
		if strings.TrimSpace(opts.window) != "" && strings.TrimSpace(opts.windowID) != "" {
			return fmt.Errorf("accessibility: choose exactly one window selector")
		}
		parsed, err := parseAccessibilityQueryFlags(c, attributes)
		if err != nil {
			return err
		}
		query.Attributes = parsed
		if strings.TrimSpace(query.Name) == "" && strings.TrimSpace(query.Role) == "" && query.NameExact == "" && query.RoleExact == "" && strings.TrimSpace(query.Text) == "" && len(query.States) == 0 && len(query.Attributes) == 0 {
			return fmt.Errorf("accessibility: an explicit semantic selector is required")
		}
		verify := c.Flags().Changed("expect-text")
		if verify && (strings.TrimSpace(expect) == "" || timeout <= 0) {
			return fmt.Errorf("accessibility: nonempty --expect-text and positive --timeout required")
		}
		if !verify && c.Flags().Changed("timeout") {
			return fmt.Errorf("accessibility: --timeout requires --expect-text")
		}
		if script != nil && stdin {
			return fmt.Errorf("accessibility: --stdin is not supported in scripts")
		}
		ctx := c.Context()
		var value string
		if fill {
			value, err = readKeyboardText(ctx, c.InOrStdin(), args, stdin)
			if err != nil {
				return err
			}
		}
		if script != nil && script.checkOnly {
			return nil
		}
		pf, closeSession, err := accessibilityWorkflowSession(ctx, openPF, openWindowPF, opts, script)
		if err != nil {
			return err
		}
		defer func() { _ = closeSession() }()
		loc, err := opts.locator(ctx, pf, query.Selector())
		if err != nil {
			return err
		}
		loc = loc.WithContext(ctx)
		var receipt accessibility.ActionReceipt
		var evidence perfuncted.WaitEvidence
		switch {
		case verify:
			loc = loc.WithTimeout(timeout)
			condition := loc.TextContains(expect)
			if fill {
				receipt, evidence, err = loc.FillAndWait(value, condition)
			} else {
				receipt, evidence, err = loc.ClickAndWait(condition)
			}
		case fill:
			receipt, err = loc.Fill(value)
		default:
			receipt, err = loc.Click()
		}
		result := accessibilityActionCLIResult{Status: "dispatched", Receipt: receipt, Evidence: evidence}
		if verify {
			result.Status = "verified"
		}
		if err != nil {
			result.Status, result.ErrorCode = "action-failed", "action-failed"
			if receipt.Dispatch == "" {
				result.Status, result.ErrorCode = "preflight-failed", "preflight-failed"
			}
			var verification *perfuncted.ActionVerificationError
			if errors.As(err, &verification) {
				result.Status, result.ErrorCode = "verification-failed", "verification-failed"
				if errors.Is(err, context.DeadlineExceeded) {
					result.Status, result.ErrorCode = "verification-timeout", "deadline-exceeded"
				}
			}
		}
		if outputErr := accessibilityOutput(c.OutOrStdout(), opts.json, result); outputErr != nil {
			return errors.Join(err, outputErr)
		}
		return err
	}}
	addJSONFlag(cmd, &opts.json)
	addScopeFlags(cmd, &opts)
	addSnapshotFlags(cmd, &opts)
	addQueryFlags(cmd, &query, &attributes)
	if fill {
		cmd.Flags().BoolVar(&stdin, "stdin", false, "read replacement text from stdin, including trailing newlines")
	}
	cmd.Flags().StringVar(&expect, "expect-text", "", "independently observe this accessible text after dispatch; does not prove causation")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Second, "maximum duration of a verified action")
	return cmd
}
