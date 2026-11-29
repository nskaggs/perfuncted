package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/spf13/cobra"
)

// semanticActionCmd is a thin adapter to the guarded locator transaction.
// Legacy action/text commands retain their existing wire contracts.
func semanticActionCmd(openPF, openWindowPF sessionOpener, fill bool) *cobra.Command { //nolint:gocyclo // Validate flags before opening the session and serialize one guarded action.
	var opts accessibilityCLIOptions
	var query accessibility.Query
	var attributes []string
	var value, expect string
	var timeout time.Duration
	use, short := "click", "Invoke a unique accessible control's default action"
	if fill {
		use, short = "fill", "Replace a unique accessible control's editable text"
	}
	cmd := &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		if err := opts.requireScope(); err != nil {
			return err
		}
		if strings.TrimSpace(opts.window) != "" && strings.TrimSpace(opts.windowID) != "" {
			return fmt.Errorf("accessibility: choose exactly one window selector")
		}
		parsed, err := parseAccessibilityAttributes(attributes)
		if err != nil {
			return err
		}
		query.Attributes = parsed
		if strings.TrimSpace(query.Name) == "" && strings.TrimSpace(query.Role) == "" && strings.TrimSpace(query.Text) == "" && len(query.States) == 0 && len(query.Attributes) == 0 {
			return fmt.Errorf("accessibility: an explicit semantic selector is required")
		}
		if fill && (!c.Flags().Changed("value") || !utf8.ValidString(value)) {
			return fmt.Errorf("accessibility: --value is required and must be valid UTF-8")
		}
		verify := c.Flags().Changed("expect-text")
		if verify && (strings.TrimSpace(expect) == "" || timeout <= 0) {
			return fmt.Errorf("accessibility: nonempty --expect-text and positive --timeout required")
		}
		if !verify && c.Flags().Changed("timeout") {
			return fmt.Errorf("accessibility: --timeout requires --expect-text")
		}
		ctx := c.Context()
		if verify {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		pf, err := openAccessibilityScopeSession(ctx, openPF, openWindowPF, opts)
		if err != nil {
			return err
		}
		defer pf.Close()
		loc, err := opts.locator(ctx, pf, accessibility.Selector{Name: query.Name, Role: query.Role, Text: query.Text, States: query.States, Attributes: query.Attributes})
		if err != nil {
			return err
		}
		loc = loc.WithContext(ctx)
		var receipt accessibility.ActionReceipt
		var evidence perfuncted.WaitEvidence
		switch {
		case verify:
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
		cmd.Flags().StringVar(&value, "value", "", "replacement text (required; empty clears the control)")
	}
	cmd.Flags().StringVar(&expect, "expect-text", "", "independently observe this accessible text after dispatch; does not prove causation")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Second, "maximum duration of a verified action")
	return cmd
}
