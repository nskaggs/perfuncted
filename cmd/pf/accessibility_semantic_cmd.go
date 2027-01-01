package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/spf13/cobra"
)

func hasAccessibilityActionSelector(query accessibility.Query) bool {
	return strings.TrimSpace(query.Name) != "" || strings.TrimSpace(query.Role) != "" ||
		query.NameExact != "" || query.RoleExact != "" || strings.TrimSpace(query.Text) != "" ||
		len(query.States) != 0 || len(query.Attributes) != 0
}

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
	var stdin, verifyValue bool
	if fill {
		use, short = "fill [TEXT | --stdin]", "Replace a unique accessible control's editable text (empty text clears the control)"
		validateArgs = cobra.MaximumNArgs(1)
	}
	cmd := &cobra.Command{Use: use, Short: short, Args: validateArgs, RunE: func(c *cobra.Command, args []string) error {
		opts := opts
		selected := script != nil && (script.selectedWindow != nil || script.checkedSelection)
		implicitActive := !fill && !selected && strings.TrimSpace(query.NameExact) != "" &&
			!opts.allowSensitive && !c.Flags().Changed("expect-text") && !accessibilityScopeExplicit(c)
		if implicitActive {
			opts.active = true
		}
		if err := opts.requireWorkflowScope(c, script); err != nil {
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
		if !hasAccessibilityActionSelector(query) {
			return fmt.Errorf("accessibility: an explicit semantic selector is required")
		}
		expectText := c.Flags().Changed("expect-text")
		if fill && c.Flags().Changed("timeout") && !c.Flags().Changed("verify") && !expectText {
			verifyValue = true
		}
		if verifyValue && expectText {
			return fmt.Errorf("accessibility: choose either --verify or --expect-text")
		}
		if expectText && strings.TrimSpace(expect) == "" {
			return fmt.Errorf("accessibility: --expect-text requires nonempty text")
		}
		verify := verifyValue || expectText
		if verify && timeout <= 0 {
			return fmt.Errorf("accessibility: verification requires positive --timeout")
		}
		if !verify && c.Flags().Changed("timeout") {
			return fmt.Errorf("accessibility: --timeout requires a verification option")
		}
		ctx := c.Context()
		var value string
		scriptStdin := script != nil && stdin && len(args) == 0
		if scriptStdin {
			if claimErr := script.claimStdin(); claimErr != nil {
				return claimErr
			}
			if script.checkOnly && script.scriptFromStdin {
				_, err = readKeyboardText(ctx, script.in, nil, true)
				return err
			}
		} else if fill {
			value, err = readKeyboardText(ctx, c.InOrStdin(), args, stdin)
			if err != nil {
				return err
			}
		}
		if script != nil && script.checkOnly {
			return nil
		}
		startup := ctx
		if implicitActive {
			startup = contextutil.WithNoninteractiveStartup(ctx)
		}
		pf, closeSession, err := accessibilityWorkflowSession(startup, openPF, openWindowPF, opts, script)
		if err != nil {
			return err
		}
		defer func() { _ = closeSession() }()
		if scriptStdin {
			// Optional session startup can succeed without accessibility.
			// Only consume the payload once that capability is available.
			value, err = readKeyboardText(ctx, script.in, nil, true)
			if err != nil {
				return err
			}
		}
		loc, err := opts.locator(ctx, pf, query.Selector())
		if err != nil {
			return err
		}
		if implicitActive {
			ctx = contextutil.WithActiveAccessibilityWindow(ctx)
		}
		loc = loc.WithContext(ctx)
		var receipt accessibility.ActionReceipt
		var evidence perfuncted.WaitEvidence
		switch {
		case verifyValue:
			receipt, evidence, err = loc.WithTimeout(timeout).FillVerified(value)
		case expectText:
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
		status := "dispatched"
		if verify {
			status = "verified"
		}
		result := newAccessibilityActionResult(status, receipt, evidence, err)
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
		cmd.Flags().BoolVar(&verifyValue, "verify", false, "verify the original control reports the exact replacement, including empty text")
	}
	cmd.Flags().StringVar(&expect, "expect-text", "", "independently observe this accessible text after dispatch; does not prove causation")
	timeoutHelp := "maximum duration of a verified action"
	if fill {
		timeoutHelp += " (verifies the replacement value unless another expectation is supplied)"
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Second, timeoutHelp)
	return cmd
}
