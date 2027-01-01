package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/sessionaccessibility"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
)

// accessibilityCLIOptions contains only selectors and bounds used by the
// workflow commands. Protocol handles belong under raw, where they are
// intentionally explicit and never confused with semantic selectors.
type accessibilityCLIOptions struct {
	selectedWindow *perfuncted.Window
	json           bool
	appName        string
	pid            int32
	window         string
	windowContains string
	windowID       string
	active         bool
	maxDepth       int
	maxNodes       int
	maxTextBytes   int
	maxTotalBytes  int
	visibleOnly    bool
	allowSensitive bool
}

func (o *accessibilityCLIOptions) requireWorkflowScope(cmd *cobra.Command, script *scriptRunner) error {
	if script != nil {
		for _, flag := range []string{"active", "pid", "app", "window", "window-contains", "id"} {
			if cmd.Flags().Changed(flag) {
				return o.requireScopeFlags(cmd)
			}
		}
		if script.checkOnly && script.checkedSelection {
			return o.validateBounds()
		}
		o.selectedWindow = script.selectedWindow
	}
	return o.requireScopeFlags(cmd)
}

// An empty selector supplied alongside a valid one must not silently
// broaden an action from a window to its entire application.
func (o accessibilityCLIOptions) requireScopeFlags(cmd *cobra.Command) error {
	if err := o.requireScope(); err != nil {
		return err
	}
	if cmd.Flags().Changed("pid") && o.pid == 0 {
		return fmt.Errorf("accessibility: --pid must be positive")
	}
	return requireNonemptyAccessibilityFlags(cmd, "app", "window", "window-contains", "id")
}

func (o accessibilityCLIOptions) validateBounds() error {
	for _, bound := range []struct {
		name  string
		value int
	}{
		{"--max-depth", o.maxDepth},
		{"--max-nodes", o.maxNodes},
		{"--max-text-bytes", o.maxTextBytes},
		{"--max-total-bytes", o.maxTotalBytes},
	} {
		if bound.value < 0 {
			return fmt.Errorf("accessibility: %s must be nonnegative", bound.name)
		}
	}
	return nil
}

// requireScope enforces the local semantic selector before any AT-SPI session
// authorization. An incomplete query must never prompt for desktop access.
func (o accessibilityCLIOptions) requireScope() error {
	if o.pid < 0 {
		return fmt.Errorf("accessibility: --pid must be positive")
	}
	if err := o.validateBounds(); err != nil {
		return err
	}
	if o.active && (o.window != "" || o.windowID != "" || o.windowContains != "") {
		return fmt.Errorf("accessibility: --active cannot be combined with another window selector")
	}
	if strings.TrimSpace(o.windowContains) != "" && (strings.TrimSpace(o.window) != "" || strings.TrimSpace(o.windowID) != "") {
		return fmt.Errorf("accessibility: --window-contains cannot be combined with another window selector")
	}
	if strings.TrimSpace(o.appName) == "" && o.pid == 0 && !o.hasWindowScope() {
		return fmt.Errorf("accessibility: an explicit --app, --pid, --active, --window, --window-contains, or --id scope is required")
	}
	return nil
}

func (o accessibilityCLIOptions) root(ctx context.Context, pf *perfuncted.Session) (accessibility.NodeID, error) {
	if err := o.requireScope(); err != nil {
		return accessibility.NodeID{}, err
	}
	if o.hasWindowScope() {
		return o.windowRoot(ctx, pf)
	}
	app, err := pf.Accessibility().WithContext(ctx).FindApplication(accessibility.ApplicationFilter{ //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		Name:        strings.TrimSpace(o.appName),
		PID:         o.pid,
		WindowID:    strings.TrimSpace(o.windowID),
		WindowTitle: strings.TrimSpace(o.window),
	})
	if err != nil {
		return accessibility.NodeID{}, err
	}
	return app.ID, nil
}

func (o accessibilityCLIOptions) windowRoot(ctx context.Context, pf *perfuncted.Session) (accessibility.NodeID, error) {
	target, err := o.accessibilityWindow(ctx, pf)
	if err != nil {
		return accessibility.NodeID{}, err
	}
	managedWindowID := target.ID().String()
	// Preserve additional app/PID scope constraints even though the returned
	// root is the selected window rather than its application.
	if strings.TrimSpace(o.appName) != "" || o.pid != 0 {
		if _, scopeErr := pf.Accessibility().WithContext(ctx).FindApplication(accessibility.ApplicationFilter{ //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
			Name:     strings.TrimSpace(o.appName),
			PID:      o.pid,
			WindowID: managedWindowID,
		}); scopeErr != nil {
			return accessibility.NodeID{}, scopeErr
		}
	}
	scope, err := pf.Accessibility().WithContext(ctx).WindowRoot(managedWindowID) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if err != nil {
		return accessibility.NodeID{}, err
	}
	if _, err := target.WithContext(ctx).Info(); err != nil { //nolint:contextcheck // Bound to the original managed window and the caller's context.
		return accessibility.NodeID{}, err
	}
	return scope.Root, nil
}

func (o accessibilityCLIOptions) accessibilityWindow(ctx context.Context, pf *perfuncted.Session) (*perfuncted.Window, error) {
	if o.selectedWindow != nil {
		info := o.selectedWindow.CachedInfo()
		if info.PID == 0 && info.AppID == "" && info.Class == "" {
			return nil, perfuncted.ErrUnsupported
		}
		return o.selectedWindow, nil
	}
	windows := pf.Windows()
	title, contains, id := strings.TrimSpace(o.window), strings.TrimSpace(o.windowContains), strings.TrimSpace(o.windowID)
	switch {
	case o.active:
		return activeWindow(ctx, windows)
	case contains != "":
		return findWindowByTitle(ctx, windows, contains)
	case title == "":
		return resolveWindowID(ctx, windows, id, true)
	}
	target, err := windows.WithContext(ctx).Find(window.Title(title)) //nolint:contextcheck // Bound by WithContext.
	if err != nil {
		return nil, err
	}
	if id != "" && id != target.ID().String() {
		byID, idErr := resolveWindowID(ctx, windows, id, true)
		if idErr != nil {
			return nil, fmt.Errorf("accessibility: --window and --id identify different managed windows: %w", idErr)
		}
		initial, matched := target.CachedInfo(), byID.CachedInfo()
		if initial.Backend != matched.Backend || !sessionwindow.SameIdentity(initial, matched) {
			return nil, fmt.Errorf("accessibility: --window and --id identify different managed windows")
		}
	}
	return target, nil
}

func (o accessibilityCLIOptions) locator(ctx context.Context, pf *perfuncted.Session, selector accessibility.Selector) (*perfuncted.AccessibilityLocator, error) {
	if o.hasWindowScope() {
		target, err := o.accessibilityWindow(ctx, pf)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(o.appName) != "" || o.pid != 0 {
			if _, err := pf.Accessibility().WithContext(ctx).FindApplication(accessibility.ApplicationFilter{ //nolint:contextcheck // Bound by WithContext.
				Name: strings.TrimSpace(o.appName), PID: o.pid, WindowID: target.ID().String(),
			}); err != nil {
				return nil, err
			}
		}
		return target.LocatorWithOptions(selector, o.snapshot()), nil
	}
	return pf.Accessibility().LocatorForApplication(accessibility.ApplicationFilter{
		Name: strings.TrimSpace(o.appName), PID: o.pid,
	}, selector, o.snapshot()), nil
}

func (o accessibilityCLIOptions) snapshot() accessibility.SnapshotOptions {
	return accessibility.SnapshotOptions{
		MaxDepth:       o.maxDepth,
		MaxNodes:       o.maxNodes,
		MaxTextBytes:   o.maxTextBytes,
		MaxTotalBytes:  o.maxTotalBytes,
		VisibleOnly:    o.visibleOnly,
		AllowSensitive: o.allowSensitive,
	}
}

type accessibilityRawOptions struct {
	json       bool
	bus        string
	path       string
	generation uint64
}

func (o accessibilityRawOptions) node() (accessibility.NodeID, error) {
	if strings.TrimSpace(o.bus) == "" || strings.TrimSpace(o.path) == "" {
		return accessibility.NodeID{}, fmt.Errorf("raw node operation requires both --bus and --path")
	}
	if o.generation == 0 {
		return accessibility.NodeID{}, fmt.Errorf("raw node operation requires --generation from a current snapshot")
	}
	path := strings.TrimSpace(o.path)
	if !dbus.ObjectPath(path).IsValid() {
		return accessibility.NodeID{}, fmt.Errorf("raw node operation requires a valid D-Bus object path; got %q", path)
	}
	return accessibility.NodeID{BusName: strings.TrimSpace(o.bus), ObjectPath: path, Generation: o.generation}, nil
}

func accessibilityOutput(w io.Writer, jsonMode bool, value any) error {
	if jsonMode {
		return newCLIJSONEncoder(w).Encode(value)
	}
	return writeAccessibilityText(completeCLIWriter{w}, value)
}

func writeAccessibilityText(w io.Writer, value any) error {
	switch typed := value.(type) {
	case []accessibility.Application:
		return writeAccessibilityApplications(w, typed)
	case accessibility.Node:
		return writeAccessibilityNode(w, typed, "")
	case []accessibility.Node:
		for _, node := range typed {
			if err := writeAccessibilityNode(w, node, ""); err != nil {
				return err
			}
		}
		return nil
	case accessibility.Snapshot:
		return writeAccessibilityText(w, accessibility.BuildOutline(typed, accessibility.OutlineOptions{}))
	case accessibility.Outline:
		return writeAccessibilityOutline(w, typed)
	case accessibility.Action:
		_, err := fmt.Fprintf(w, "action index=%d name=%q localized=%q description=%q key=%q\n", typed.Index, typed.Name, typed.LocalizedName, typed.Description, typed.KeyBinding)
		return err
	case accessibility.ActionReceipt:
		if err := writeAccessibilityNode(w, typed.Node, "target "); err != nil {
			return err
		}
		_, err := fmt.Fprintf(w, "action index=%d name=%q localized=%q mechanism=%s generation=%d\n", typed.Action.Index, typed.Action.Name, typed.Action.LocalizedName, typed.Mechanism, typed.Generation)
		return err
	case accessibilityActionCLIResult:
		if _, err := fmt.Fprintf(w, "action status=%s dispatch=%s outcome=%s evaluations=%d wakeups=%d error=%s\n", typed.Status, typed.Receipt.Dispatch, typed.Receipt.Outcome.Status, typed.Evidence.Evaluations, typed.Evidence.Wakeups, typed.ErrorCode); err != nil {
			return err
		}
		return writeAccessibilityText(w, typed.Receipt)
	case accessibilityWaitCLIResult:
		return writeAccessibilityWaitResult(w, typed)
	default:
		_, err := fmt.Fprintln(w, value)
		return err
	}
}

func writeAccessibilityApplications(w io.Writer, apps []accessibility.Application) error {
	for _, app := range apps {
		if _, err := fmt.Fprintf(w, "%s\tpid=%d\t%s/%s@%d\n", app.Name, app.PID, app.ID.BusName, app.ID.ObjectPath, app.ID.Generation); err != nil {
			return err
		}
	}
	return nil
}

func writeAccessibilityWaitResult(w io.Writer, result accessibilityWaitCLIResult) error {
	if _, err := fmt.Fprintf(w, "wait state=%s satisfied=%t evaluations=%d wakeups=%d\n", result.State, result.Satisfied, result.Evidence.Evaluations, result.Evidence.Wakeups); err != nil {
		return err
	}
	if result.Node != nil {
		return writeAccessibilityNode(w, *result.Node, "target ")
	}
	return nil
}

type accessibilityWaitCLIResult struct {
	State     perfuncted.AccessibilityWaitState `json:"state"`
	Satisfied bool                              `json:"satisfied"`
	Node      *accessibility.Node               `json:"node,omitempty"`
	Evidence  perfuncted.WaitEvidence           `json:"evidence"`
}

type accessibilityActionCLIResult struct {
	Status    string                      `json:"status"`
	Receipt   accessibility.ActionReceipt `json:"receipt"`
	Evidence  perfuncted.WaitEvidence     `json:"evidence"`
	ErrorCode string                      `json:"errorCode,omitempty"`
}

func newAccessibilityActionResult(status string, receipt accessibility.ActionReceipt, evidence perfuncted.WaitEvidence, err error) accessibilityActionCLIResult {
	result := accessibilityActionCLIResult{Status: status, Receipt: receipt, Evidence: evidence}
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
	return result
}

// writeAccessibilityOutline preserves incomplete-tree diagnostic evidence.
func writeAccessibilityOutline(w io.Writer, outline accessibility.Outline) error {
	if err := writeAccessibilityOutlineNode(w, outline.Root, ""); err != nil {
		return err
	}
	if outline.Truncated || outline.ProviderErrors > 0 {
		_, err := fmt.Fprintf(w, "[partial generation=%d truncated=%t provider_errors=%d warnings=%v]\n", outline.Generation, outline.Truncated, outline.ProviderErrors, outline.Warnings)
		return err
	}
	return nil
}

func writeAccessibilityNode(w io.Writer, node accessibility.Node, prefix string) error {
	_, err := fmt.Fprintf(w, "%s%s %q [%s/%s@%d]\n", prefix, node.Role, node.Name, node.ID.BusName, node.ID.ObjectPath, node.ID.Generation)
	return err
}

func writeAccessibilityOutlineNode(w io.Writer, node accessibility.OutlineNode, indent string) error {
	label := node.Name
	if label == "" {
		label = node.Text
	}
	if _, err := fmt.Fprintf(w, "%s%s %q [%s/%s@%d]\n", indent, node.Role, label, node.ID.BusName, node.ID.ObjectPath, node.ID.Generation); err != nil {
		return err
	}
	for _, child := range node.Children {
		if err := writeAccessibilityOutlineNode(w, child, indent+"  "); err != nil {
			return err
		}
	}
	return nil
}

func addJSONFlag(cmd *cobra.Command, target *bool) {
	cmd.Flags().BoolVar(target, "json", false, "write machine-readable JSON")
}

func addScopeFlags(cmd *cobra.Command, opts *accessibilityCLIOptions) {
	cmd.Flags().StringVar(&opts.appName, "app", "", "accessible application name substring")
	cmd.Flags().Var((*decimalPIDValue)(&opts.pid), "pid", "exact application process ID in decimal")
	addAccessibilityWindowScopeFlags(cmd, opts)
}

func addAccessibilityWindowScopeFlags(cmd *cobra.Command, opts *accessibilityCLIOptions) {
	addActiveWindowFlag(cmd.Flags(), &opts.active)
	cmd.Flags().StringVar(&opts.window, "window", "", "exact managed window title")
	cmd.Flags().StringVar(&opts.windowContains, "window-contains", "", "unique managed window title substring")
	cmd.Flags().StringVar(&opts.windowID, "id", "", "managed window ID")
}

func addSnapshotFlags(cmd *cobra.Command, opts *accessibilityCLIOptions) {
	cmd.Flags().IntVar(&opts.maxDepth, "max-depth", 0, "maximum tree depth")
	cmd.Flags().IntVar(&opts.maxNodes, "max-nodes", 0, "maximum nodes")
	cmd.Flags().IntVar(&opts.maxTextBytes, "max-text-bytes", 0, "maximum UTF-8 text bytes per node")
	cmd.Flags().IntVar(&opts.maxTotalBytes, "max-total-bytes", 0, "hard maximum serialized snapshot bytes")
	cmd.Flags().BoolVar(&opts.visibleOnly, "visible-only", false, "exclude invisible/off-screen nodes")
	cmd.Flags().BoolVar(&opts.allowSensitive, "allow-sensitive", false, "include protected text and values")
}

func addQueryFlags(cmd *cobra.Command, query *accessibility.Query, attributes *[]string) {
	cmd.Flags().StringVar(&query.Name, "name", "", "accessible name substring")
	cmd.Flags().StringVar(&query.Role, "role", "", "accessible role substring")
	cmd.Flags().StringVar(&query.NameExact, "name-exact", "", "exact accessible name (case-insensitive)")
	cmd.Flags().StringVar(&query.RoleExact, "role-exact", "", "exact accessible role (case-insensitive)")
	cmd.Flags().StringVar(&query.Text, "text", "", "accessible text substring")
	cmd.Flags().StringArrayVar(&query.States, "state", nil, "required accessible state (repeatable)")
	cmd.Flags().StringArrayVar(attributes, "attribute", nil, "required attribute key=value (repeatable)")
}

func parseAccessibilityWaitState(value string) (perfuncted.AccessibilityWaitState, error) {
	state := perfuncted.AccessibilityWaitState(strings.ToLower(strings.TrimSpace(value)))
	switch state {
	case perfuncted.AccessibilityWaitPresent,
		perfuncted.AccessibilityWaitAbsent,
		perfuncted.AccessibilityWaitFocused,
		perfuncted.AccessibilityWaitUnfocused,
		perfuncted.AccessibilityWaitVisible,
		perfuncted.AccessibilityWaitHidden,
		perfuncted.AccessibilityWaitEnabled,
		perfuncted.AccessibilityWaitDisabled,
		perfuncted.AccessibilityWaitChecked, perfuncted.AccessibilityWaitUnchecked,
		perfuncted.AccessibilityWaitSelected, perfuncted.AccessibilityWaitUnselected,
		perfuncted.AccessibilityWaitValueChanged,
		perfuncted.AccessibilityWaitValueAtMax:
		return state, nil
	default:
		return "", fmt.Errorf("accessibility: unknown --until state %q", value)
	}
}

func openAccessibilitySession(ctx context.Context, openPF sessionOpener) (*perfuncted.Session, error) {
	pf, err := openPF(ctx)
	if err != nil {
		return nil, err
	}
	if pf == nil || !pf.Has(perfuncted.CapabilityAccessibility) {
		if pf != nil {
			_ = pf.Close() //nolint:contextcheck // close is the bounded cleanup for a rejected session.
		}
		return nil, fmt.Errorf("accessibility: capability unavailable")
	}
	return pf, nil
}

func openAccessibilityScopeSession(ctx context.Context, openPF, openWindowPF sessionOpener, opts accessibilityCLIOptions) (*perfuncted.Session, error) {
	if opts.hasWindowScope() && openWindowPF != nil {
		return openAccessibilitySession(ctx, openWindowPF)
	}
	return openAccessibilitySession(ctx, openPF)
}

func accessibilityPoint(ctx context.Context, pf *perfuncted.Session, scope accessibilityCLIOptions, x, y int) (accessibility.Node, error) {
	bundle := pf.Accessibility().WithContext(ctx)
	if scope.hasWindowScope() {
		root, err := scope.windowRoot(ctx, pf)
		if err != nil {
			return accessibility.Node{}, err
		}
		return bundle.AtWindowPoint(root, x, y) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	}
	node, err := bundle.AtPoint(x, y) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if errors.Is(err, accessibility.ErrNotFound) {
		return accessibility.Node{}, fmt.Errorf("accessibility: no screen-wide hit at (%d, %d); use a window selector with window-relative coordinates: %w", x, y, err)
	}
	return node, err
}

func accessibilityWorkflowSession(ctx context.Context, openPF, openWindowPF sessionOpener, opts accessibilityCLIOptions, script *scriptRunner) (*perfuncted.Session, func() error, error) {
	if script != nil {
		pf, err := script.session(ctx)
		if err != nil {
			return nil, nil, err
		}
		if !pf.Has(perfuncted.CapabilityAccessibility) {
			return nil, nil, fmt.Errorf("accessibility: capability unavailable")
		}
		return pf, func() error { return nil }, nil
	}
	pf, err := openAccessibilityScopeSession(ctx, openPF, openWindowPF, opts)
	if err != nil {
		return nil, nil, err
	}
	return pf, pf.Close, nil
}

func listAccessibleApplications(ctx context.Context, open sessionOpener, out io.Writer, jsonOutput bool) error {
	pf, err := openAccessibilitySession(ctx, open)
	if err != nil {
		return err
	}
	defer pf.Close()                                                        //nolint:contextcheck // Session cleanup must complete after caller cancellation.
	applications, err := pf.Accessibility().WithContext(ctx).Applications() //nolint:contextcheck // WithContext(ctx) already binds the caller context to the bundle.
	if err != nil {
		return err
	}
	return accessibilityOutput(out, jsonOutput, applications)
}

func (o accessibilityCLIOptions) hasWindowScope() bool {
	return o.selectedWindow != nil || o.active || strings.TrimSpace(o.window) != "" || strings.TrimSpace(o.windowID) != "" || strings.TrimSpace(o.windowContains) != ""
}

func accessibilityFindGroup(openPF, openWindowPF sessionOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "a11y", Short: "Inspect and operate the AT-SPI accessibility tree"}
	cmd.AddCommand(accessibilityFindCmd(openPF, openWindowPF, nil))
	return cmd
}

// Read-only searches should fit the supplied text and a final line ending
// added on save. Limit automatic growth because the budget applies to every
// node in the snapshot. Larger documents still need an explicit limit.
func (o accessibilityCLIOptions) forTextSearch(text string) accessibilityCLIOptions {
	const ordinary = capability.AccessibilityDefaultTextBytes
	if o.maxTextBytes == 0 && len(text)+2 > ordinary {
		o.maxTextBytes = min(len(text)+2, 4*ordinary)
	}
	return o
}

func accessibilityFindCmd(openPF, openWindowPF sessionOpener, script *scriptRunner) *cobra.Command {
	var findOpts accessibilityCLIOptions
	var findQuery accessibility.Query
	var findAttributes []string
	find := &cobra.Command{
		Use:   "find",
		Short: "Find semantic nodes in one application or managed window",
		Long:  "Query a fresh, structurally complete AT-SPI snapshot. If a complete result is unavailable, use pf a11y tree --json with the same scope to inspect available nodes and warnings.",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if err := findOpts.requireWorkflowScope(c, script); err != nil {
				return err
			}
			attributes, err := parseAccessibilityQueryFlags(c, findAttributes)
			if err != nil {
				return err
			}
			findQuery.Attributes = attributes
			if script != nil && script.checkOnly {
				return nil
			}
			pf, closeSession, err := accessibilityWorkflowSession(c.Context(), openPF, openWindowPF, findOpts, script)
			if err != nil {
				return err
			}
			defer func() { _ = closeSession() }()
			root, err := findOpts.root(c.Context(), pf)
			if err != nil {
				return err
			}
			opts := findOpts.forTextSearch(findQuery.Text)
			value, err := pf.Accessibility().WithContext(c.Context()).Find(root, findQuery, opts.snapshot())
			if errors.Is(err, accessibility.ErrIncompleteSnapshot) {
				return fmt.Errorf("%w\nUse pf a11y tree --json with the same scope to inspect available nodes and warnings", err)
			}
			if err != nil {
				return err
			}
			return accessibilityOutput(c.OutOrStdout(), findOpts.json, value)
		},
	}
	addJSONFlag(find, &findOpts.json)
	addScopeFlags(find, &findOpts)
	addSnapshotFlags(find, &findOpts)
	addQueryFlags(find, &findQuery, &findAttributes)
	return find
}

func accessibilityWaitDuration(opts accessibilityCLIOptions, state perfuncted.AccessibilityWaitState, timeout, poll time.Duration) (time.Duration, error) {
	if timeout <= 0 {
		return 0, fmt.Errorf("accessibility: --timeout must be positive")
	}
	if poll < 0 {
		return 0, fmt.Errorf("accessibility: --poll must be nonnegative")
	}
	if opts.visibleOnly && (state == perfuncted.AccessibilityWaitAbsent || state == perfuncted.AccessibilityWaitHidden) {
		return 0, fmt.Errorf("accessibility: --visible-only cannot prove absence or a hidden state")
	}
	return timeout, nil
}

func accessibilityWaitCmd(openPF, openWindowPF sessionOpener, script *scriptRunner) *cobra.Command {
	var opts accessibilityCLIOptions
	var query accessibility.Query
	var attributeFlags []string
	var until string
	var timeoutFlag, poll time.Duration
	wait := &cobra.Command{
		Use:   "wait",
		Short: "Wait for a scoped accessible control state",
		Long:  "Wait for one uniquely matched accessible control using fresh complete snapshots. Notifications only wake the wait; they do not establish success. --state filters initial target selection using the provider's raw states, while --until names the state to wait for; after the first match, the wait follows that node identity. The enabled wait accepts AT-SPI enabled or sensitive; disabled requires both to be absent. Unselected requires a selectable item. Keyboard focus alone does not prove selection. Unchecked requires a checkable control. An indeterminate state satisfies neither checked nor unchecked. The timeout defaults to 5s. --visible-only cannot be used to prove absence or a hidden state.",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if err := opts.requireWorkflowScope(c, script); err != nil {
				return err
			}
			state, err := parseAccessibilityWaitState(until)
			if err != nil {
				return err
			}
			timeout, err := accessibilityWaitDuration(opts, state, timeoutFlag, poll)
			if err != nil {
				return err
			}
			attributes, err := parseAccessibilityQueryFlags(c, attributeFlags)
			if err != nil {
				return err
			}
			query.Attributes = attributes
			if script != nil && script.checkOnly {
				return nil
			}
			pf, closeSession, err := accessibilityWorkflowSession(c.Context(), openPF, openWindowPF, opts, script)
			if err != nil {
				return err
			}
			defer func() { _ = closeSession() }()

			locator, err := opts.forTextSearch(query.Text).locator(c.Context(), pf, query.Selector())
			if err != nil {
				return err
			}
			var options []perfuncted.WaitOption
			if poll > 0 {
				options = append(options, perfuncted.WaitEvery(poll))
			}
			node, evidence, err := locator.WithContext(c.Context()).WaitForState(state, timeout, options...)
			if err != nil {
				return err
			}
			result := accessibilityWaitCLIResult{State: state, Satisfied: true, Evidence: evidence}
			if state != perfuncted.AccessibilityWaitAbsent {
				result.Node = &node
			}
			return accessibilityOutput(c.OutOrStdout(), opts.json, result)
		},
	}
	addJSONFlag(wait, &opts.json)
	addScopeFlags(wait, &opts)
	addSnapshotFlags(wait, &opts)
	addQueryFlags(wait, &query, &attributeFlags)
	wait.Flags().StringVar(&until, "until", string(perfuncted.AccessibilityWaitPresent), "state to wait for: present, absent, focused, unfocused, visible, hidden, enabled, disabled, checked, unchecked, selected, unselected, value-changed, value-at-max")
	wait.Flags().DurationVar(&timeoutFlag, "timeout", 5*time.Second, "maximum wait duration")
	wait.Flags().DurationVar(&poll, "poll", 0, "fallback polling interval (defaults to the session interval)")
	return wait
}

func accessibilityActionCmd(openPF, openWindowPF sessionOpener, script *scriptRunner) *cobra.Command { //nolint:gocyclo // Keep preflight, dispatch, and verification receipts together.
	var actionOpts accessibilityCLIOptions
	var actionQuery accessibility.Query
	var actionAttributes []string
	var actionExpectText string
	var actionExpectState string
	var targetValue float64
	var actionTimeout time.Duration
	action := &cobra.Command{
		Use:   "action [name]",
		Short: "Invoke one semantic AT-SPI action and optionally verify its result",
		Long: `Invoke one uniquely resolved semantic AT-SPI action.

Optional --expect-text or --expect-state changed waits for fresh accessible
state with a bounded timeout. A verified result means the condition was
observed; it does not prove the action caused it. A timeout never retries the
action. Without an expectation, the existing one-shot receipt is returned.

Use --set-value to set and verify the exact numeric value on a unique
accessible control, such as a slider or spin button. This option requires
a semantic selector and cannot be combined with an action name or expectation.

Examples:
  pf a11y action --app Editor --role button --name Save --expect-text Saved
  pf a11y action --app Editor --role button --name Save --expect-state changed
  pf a11y action --window Settings --role-exact slider --name-exact Zoom --set-value 75`,
		Args: cobra.MaximumNArgs(1), RunE: func(c *cobra.Command, args []string) error {
			var actionName string
			if len(args) == 1 {
				actionName = args[0]
			}
			if err := actionOpts.requireWorkflowScope(c, script); err != nil {
				return err
			}
			setValue := c.Flags().Changed("set-value")
			explicitExpectation := c.Flags().Changed("expect-text") || c.Flags().Changed("expect-state")
			verificationRequested := setValue || explicitExpectation
			if c.Flags().Changed("timeout") && !verificationRequested {
				return fmt.Errorf("accessibility: --timeout requires --expect-text, --expect-state, or --set-value")
			}
			if verificationRequested && actionTimeout <= 0 {
				return fmt.Errorf("accessibility: --timeout must be positive")
			}
			if c.Flags().Changed("expect-text") && strings.TrimSpace(actionExpectText) == "" {
				return fmt.Errorf("accessibility: --expect-text must not be empty")
			}
			if c.Flags().Changed("expect-state") && actionExpectState != "changed" {
				return fmt.Errorf("accessibility: --expect-state supports only changed")
			}
			if c.Flags().Changed("expect-text") && c.Flags().Changed("expect-state") {
				return fmt.Errorf("accessibility: choose only one of --expect-text or --expect-state")
			}
			attributes, err := parseAccessibilityQueryFlags(c, actionAttributes)
			if err != nil {
				return err
			}
			actionQuery.Attributes = attributes
			if setValue {
				switch {
				case len(args) != 0 || explicitExpectation:
					return fmt.Errorf("accessibility: --set-value cannot be combined with an action name or expectation")
				case math.IsNaN(targetValue) || math.IsInf(targetValue, 0):
					return fmt.Errorf("accessibility: --set-value requires a finite number")
				case !hasAccessibilityActionSelector(actionQuery):
					return fmt.Errorf("accessibility: --set-value requires an explicit semantic selector")
				}
			}
			if script != nil && script.checkOnly {
				return nil
			}
			pf, closeSession, err := accessibilityWorkflowSession(c.Context(), openPF, openWindowPF, actionOpts, script)
			if err != nil {
				return err
			}
			defer func() { _ = closeSession() }()
			if setValue {
				loc, locErr := actionOpts.locator(c.Context(), pf, actionQuery.Selector())
				if locErr != nil {
					result := newAccessibilityActionResult("verified", accessibility.ActionReceipt{}, perfuncted.WaitEvidence{}, locErr)
					return errors.Join(locErr, accessibilityOutput(c.OutOrStdout(), actionOpts.json, result))
				}
				receipt, evidence, valueErr := loc.WithContext(c.Context()).WithTimeout(actionTimeout).SetValueVerified(targetValue)
				result := newAccessibilityActionResult("verified", receipt, evidence, valueErr)
				return errors.Join(valueErr, accessibilityOutput(c.OutOrStdout(), actionOpts.json, result))
			}
			root, err := actionOpts.root(c.Context(), pf)
			if err != nil {
				if verificationRequested {
					result := accessibilityActionCLIResult{Status: "preflight-failed", ErrorCode: "preflight-failed"}
					if outputErr := accessibilityOutput(c.OutOrStdout(), actionOpts.json, result); outputErr != nil {
						return outputErr
					}
				}
				return err
			}
			if !verificationRequested {
				receipt, err := pf.Accessibility().WithContext(c.Context()).InvokeSemanticAction(root, actionQuery, actionName, actionOpts.snapshot())
				if err != nil {
					return err
				}
				return accessibilityOutput(c.OutOrStdout(), actionOpts.json, receipt)
			}

			var postcondition perfuncted.Condition
			if c.Flags().Changed("expect-text") {
				postcondition = perfuncted.AccessibilityTextContains(root, actionExpectText, actionOpts.snapshot())
			} else {
				baseline, findErr := pf.Accessibility().WithContext(c.Context()).FindOne(root, actionQuery, actionOpts.snapshot())
				if findErr != nil {
					result := accessibilityActionCLIResult{Status: "preflight-failed", ErrorCode: "preflight-failed"}
					if outputErr := accessibilityOutput(c.OutOrStdout(), actionOpts.json, result); outputErr != nil {
						return outputErr
					}
					return findErr
				}
				postcondition = perfuncted.AccessibilityNodeChanged(root, baseline, actionOpts.snapshot())
			}

			receipt, evidence, actionErr := pf.WithContext(c.Context()).WithTimeout(actionTimeout).InvokeAccessibilityActionAndWait(
				root, actionQuery, actionName, actionOpts.snapshot(), postcondition,
			)
			result := newAccessibilityActionResult("verified", receipt, evidence, actionErr)
			if outputErr := accessibilityOutput(c.OutOrStdout(), actionOpts.json, result); outputErr != nil {
				return outputErr
			}
			return actionErr
		}}
	addJSONFlag(action, &actionOpts.json)
	addScopeFlags(action, &actionOpts)
	addSnapshotFlags(action, &actionOpts)
	addQueryFlags(action, &actionQuery, &actionAttributes)
	action.Flags().StringVar(&actionExpectText, "expect-text", "", "verify that accessible state exposes this text after the action")
	action.Flags().StringVar(&actionExpectState, "expect-state", "", "verify an observable state transition; supported value: changed")
	action.Flags().Float64Var(&targetValue, "set-value", 0, "set and verify the exact AT-SPI numeric value")
	action.Flags().DurationVar(&actionTimeout, "timeout", 5*time.Second, "maximum time for a verified action (must be positive)")
	return action
}

func accessibilityCmd(openPF, openWindowPF sessionOpener) *cobra.Command { //nolint:gocyclo // command wiring keeps the public workflow in one place.
	cmd := accessibilityFindGroup(openPF, openWindowPF)

	var appsJSON bool
	apps := &cobra.Command{Use: "apps", Short: "List registered accessible applications", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		return listAccessibleApplications(c.Context(), openPF, c.OutOrStdout(), appsJSON)
	}}
	addJSONFlag(apps, &appsJSON)

	var treeOpts accessibilityCLIOptions
	tree := &cobra.Command{Use: "tree", Short: "Capture a bounded tree for one application or managed window", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		if err := treeOpts.requireScopeFlags(c); err != nil {
			return err
		}
		pf, err := openAccessibilityScopeSession(c.Context(), openPF, openWindowPF, treeOpts)
		if err != nil {
			return err
		}
		defer pf.Close()
		root, err := treeOpts.root(c.Context(), pf)
		if err != nil {
			return err
		}
		snapshot, err := pf.Accessibility().WithContext(c.Context()).Snapshot(root, treeOpts.snapshot())
		if err != nil {
			return err
		}
		if treeOpts.json {
			return accessibilityOutput(c.OutOrStdout(), true, snapshot)
		}
		return accessibilityOutput(c.OutOrStdout(), false, accessibility.BuildOutline(snapshot, accessibility.OutlineOptions{MaxDepth: treeOpts.maxDepth, MaxNodes: treeOpts.maxNodes}))
	}}
	addJSONFlag(tree, &treeOpts.json)
	addScopeFlags(tree, &treeOpts)
	addSnapshotFlags(tree, &treeOpts)

	wait := accessibilityWaitCmd(openPF, openWindowPF, nil)

	var focusedJSON bool
	focused := &cobra.Command{Use: "focused", Short: "Show the currently focused accessible node", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		pf, err := openAccessibilitySession(c.Context(), openPF)
		if err != nil {
			return err
		}
		defer pf.Close()
		value, err := pf.Accessibility().WithContext(c.Context()).Focused(accessibility.SnapshotOptions{})
		if err != nil {
			return err
		}
		return accessibilityOutput(c.OutOrStdout(), focusedJSON, value)
	}}
	addJSONFlag(focused, &focusedJSON)

	var pointJSON bool
	var pointX, pointY int
	var pointScope accessibilityCLIOptions
	atPoint := &cobra.Command{Use: "at-point", Short: "Show the accessible object at a screen or window point",
		Long: "Show the provider's accessible hit at a point. With a window selector, coordinates are relative to the top-level accessible window. Without one, screen coordinates require desktop-wide support from the accessibility provider.",
		Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
			if !c.Flags().Changed("x") || !c.Flags().Changed("y") {
				return fmt.Errorf("at-point requires --x and --y")
			}
			// AT-SPI Component.GetAccessibleAtPoint takes signed 32-bit values.
			// Reject unrepresentable values before requesting desktop access.
			if int64(pointX) != int64(int32(pointX)) || int64(pointY) != int64(int32(pointY)) {
				return fmt.Errorf("at-point: coordinates exceed signed 32-bit range")
			}
			if err := requireNonemptyAccessibilityFlags(c, "window", "window-contains", "id"); err != nil {
				return err
			}
			if pointScope.hasWindowScope() {
				if err := pointScope.requireScope(); err != nil {
					return err
				}
			}
			pf, err := openAccessibilityScopeSession(c.Context(), openPF, openWindowPF, pointScope)
			if err != nil {
				return err
			}
			defer pf.Close()
			value, err := accessibilityPoint(c.Context(), pf, pointScope, pointX, pointY)
			if err != nil {
				return err
			}
			return accessibilityOutput(c.OutOrStdout(), pointJSON, value)
		}}
	addJSONFlag(atPoint, &pointJSON)
	addAccessibilityWindowScopeFlags(atPoint, &pointScope)
	decimalIntVar(atPoint.Flags(), &pointX, "x", 0, "screen or window-relative x coordinate")
	decimalIntVar(atPoint.Flags(), &pointY, "y", 0, "screen or window-relative y coordinate")

	var eventBuffer int
	events := &cobra.Command{Use: "events", Short: "Stream bounded AT-SPI invalidation events", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) (retErr error) {
		if eventBuffer < 0 {
			return fmt.Errorf("accessibility: --buffer must be nonnegative")
		}
		ctx := c.Context()
		out, closeOutput, err := cancellableOutput(ctx, c.OutOrStdout())
		if err != nil {
			return err
		}
		defer closeOutput()
		ctx, stopReader, err := watchStreamReader(ctx, out)
		if err != nil {
			return err
		}
		defer stopReader(&retErr)
		pf, err := openAccessibilitySession(ctx, openPF)
		if err != nil {
			return err
		}
		defer pf.Close()
		stream, err := pf.Accessibility().WithContext(ctx).Events(accessibility.EventOptions{Buffer: eventBuffer})
		if err != nil {
			return err
		}
		enc := newCLIJSONEncoder(out)
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case event, ok := <-stream:
				if !ok {
					return nil
				}
				if err := enc.Encode(event); err != nil {
					return err
				}
			}
		}
	}}
	events.Flags().IntVar(&eventBuffer, "buffer", 0, "event buffer size")

	action := accessibilityActionCmd(openPF, openWindowPF, nil)

	var focusOpts accessibilityCLIOptions
	var focusQuery accessibility.Query
	var focusAttributes []string
	focus := &cobra.Command{Use: "focus", Short: "Resolve one semantic node and request AT-SPI focus", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		if err := focusOpts.requireScopeFlags(c); err != nil {
			return err
		}
		attributes, err := parseAccessibilityQueryFlags(c, focusAttributes)
		if err != nil {
			return err
		}
		focusQuery.Attributes = attributes
		pf, err := openAccessibilityScopeSession(c.Context(), openPF, openWindowPF, focusOpts)
		if err != nil {
			return err
		}
		defer pf.Close()
		root, err := focusOpts.root(c.Context(), pf)
		if err != nil {
			return err
		}
		acc := pf.Accessibility().WithContext(c.Context())
		node, err := acc.FindOne(root, focusQuery, focusOpts.snapshot())
		if err != nil {
			return err
		}
		if dispatchErr := acc.FocusNode(node.ID); dispatchErr != nil {
			return dispatchErr
		}
		if !focusOpts.json {
			return accessibilityOutput(c.OutOrStdout(), false, node)
		}
		state, err := acc.ReadNodeState(node.ID)
		if err != nil {
			return fmt.Errorf("focus request accepted, but target state could not be read: %w", err)
		}
		if state.ID != node.ID {
			return fmt.Errorf("focus request accepted, but target state could not be read: %w", accessibility.ErrStaleNode)
		}
		node.States = state.States
		node.Focused = state.Focused
		node.Visible = state.Visible
		node.Showing = state.Showing
		node.Enabled = state.Enabled
		return accessibilityOutput(c.OutOrStdout(), true, node)
	}}
	focus.Long = focus.Short + ". JSON reports the target's state immediately after the request. To wait for focus, repeat the scope and identifying selector with pf a11y wait and add --until focused."
	addJSONFlag(focus, &focusOpts.json)
	addScopeFlags(focus, &focusOpts)
	addSnapshotFlags(focus, &focusOpts)
	addQueryFlags(focus, &focusQuery, &focusAttributes)

	var textOpts accessibilityCLIOptions
	var textQuery accessibility.Query
	var textAttributes []string
	var textStdin bool
	text := &cobra.Command{Use: "text [TEXT | --stdin]", Hidden: true, Short: "Resolve one editable semantic node and replace its text (empty text clears the control)", Args: cobra.MaximumNArgs(1), RunE: func(c *cobra.Command, args []string) error {
		if err := textOpts.requireScopeFlags(c); err != nil {
			return err
		}
		attributes, err := parseAccessibilityQueryFlags(c, textAttributes)
		if err != nil {
			return err
		}
		textQuery.Attributes = attributes
		value, err := readKeyboardText(c.Context(), c.InOrStdin(), args, textStdin)
		if err != nil {
			return err
		}
		pf, err := openAccessibilityScopeSession(c.Context(), openPF, openWindowPF, textOpts)
		if err != nil {
			return err
		}
		defer pf.Close()
		root, err := textOpts.root(c.Context(), pf)
		if err != nil {
			return err
		}
		node, err := pf.Accessibility().WithContext(c.Context()).FindOne(root, textQuery, textOpts.snapshot())
		if err != nil {
			return err
		}
		if err := sessionaccessibility.RequireEditableText(node); err != nil {
			return err
		}
		if err := pf.Accessibility().WithContext(c.Context()).ReplaceEditableText(node.ID, value); err != nil {
			return err
		}
		return accessibilityOutput(c.OutOrStdout(), textOpts.json, node)
	}}
	text.Flags().BoolVar(&textStdin, "stdin", false, "read replacement text from stdin, including trailing newlines")
	addJSONFlag(text, &textOpts.json)
	addScopeFlags(text, &textOpts)
	addSnapshotFlags(text, &textOpts)
	addQueryFlags(text, &textQuery, &textAttributes)

	rawOpts := &accessibilityRawOptions{}
	var rawOp string
	var rawActionName string
	var rawActionIndex int32
	var rawAlignment string
	var rawCoord string
	var rawX, rawY, rawWidth, rawHeight int
	var rawValue float64
	var rawText, rawRangeText, rawSelectionsJSON string
	var rawStart, rawEnd, rawOffset, rawSelection, rawPosition, rawIndex int32
	raw := &cobra.Command{Use: "raw", Short: "Invoke one typed AT-SPI primitive with an explicit handle", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		// Invalid syntax must not open AT-SPI connections or prompt users for
		// desktop accessibility authorization. Reopen alone needs no handle.
		op := strings.ToLower(strings.TrimSpace(rawOp))
		if op == "" {
			return fmt.Errorf("raw requires --op")
		}
		var node accessibility.NodeID
		if op != "reopen" {
			var err error
			node, err = rawOpts.node()
			if err != nil {
				return err
			}
		}
		// Pure request validation precedes any D-Bus connection or portal
		// authorization, including typed values and operation names.
		inv := rawInvocation{op: op, actionName: rawActionName, actionIndex: rawActionIndex, alignment: rawAlignment, coord: rawCoord, x: rawX, y: rawY, width: rawWidth, height: rawHeight, value: rawValue, text: rawText, rangeText: rawRangeText, selectionsJSON: rawSelectionsJSON, start: rawStart, end: rawEnd, offset: rawOffset, selection: rawSelection, position: rawPosition, index: rawIndex}
		if op != "reopen" {
			if err := validateRawInvocation(c, inv); err != nil {
				return err
			}
		}
		pf, err := openAccessibilitySession(c.Context(), openPF)
		if err != nil {
			return err
		}
		defer pf.Close()
		if op == "reopen" {
			if reopenErr := pf.Accessibility().WithContext(c.Context()).Reopen(); reopenErr != nil {
				return reopenErr
			}
			return accessibilityOutput(c.OutOrStdout(), rawOpts.json, "ok")
		}
		value, err := invokeRawOp(c.Context(), pf.Accessibility(), node, inv)
		if err != nil {
			return err
		}
		if value == nil {
			value = "ok"
		}
		return accessibilityOutput(c.OutOrStdout(), rawOpts.json, value)
	}}
	addJSONFlag(raw, &rawOpts.json)
	raw.Flags().StringVar(&rawOp, "op", "", "primitive: action, focus, scroll, scroll-to-point, set-position, set-size, set-extents, set-value, set-text-contents, insert-text, delete-text, copy-text, cut-text, paste-text, set-caret, set-text-selection, add-text-selection, remove-text-selection, set-document-text-selections, select-child, deselect-child, select-all, clear-selection, deselect-selected-child, select-row, deselect-row, select-column, deselect-column, reopen")
	raw.Flags().StringVar(&rawOpts.bus, "bus", "", "AT-SPI object bus name")
	raw.Flags().StringVar(&rawOpts.path, "path", "", "AT-SPI object path")
	raw.Flags().Uint64Var(&rawOpts.generation, "generation", 0, "current accessibility generation")
	raw.Flags().Int32Var(&rawActionIndex, "action-index", -1, "stable AT-SPI action index")
	raw.Flags().StringVar(&rawActionName, "action-name", "", "exact AT-SPI action name")
	raw.Flags().StringVar(&rawAlignment, "alignment", "anywhere", "alignment for scroll")
	raw.Flags().StringVar(&rawCoord, "coordinate-space", "screen", "coordinate space: screen, window, or parent")
	decimalIntVar(raw.Flags(), &rawX, "x", 0, "x coordinate")
	decimalIntVar(raw.Flags(), &rawY, "y", 0, "y coordinate")
	decimalIntVar(raw.Flags(), &rawWidth, "width", 0, "component width")
	decimalIntVar(raw.Flags(), &rawHeight, "height", 0, "component height")
	raw.Flags().Float64Var(&rawValue, "value", 0, "new finite current value (required for set-value)")
	raw.Flags().StringVar(&rawText, "text", "", "replacement text (required for set-text-contents; --text= clears it)")
	raw.Flags().StringVar(&rawRangeText, "range-text", "", "range replacement text")
	raw.Flags().StringVar(&rawSelectionsJSON, "selections", "[]", "JSON array of DocumentTextSelection values")
	raw.Flags().Int32Var(&rawStart, "start", 0, "start character offset")
	raw.Flags().Int32Var(&rawEnd, "end", 0, "end character offset")
	raw.Flags().Int32Var(&rawOffset, "offset", 0, "character offset")
	raw.Flags().Int32Var(&rawSelection, "selection", 0, "selection number")
	raw.Flags().Int32Var(&rawPosition, "position", 0, "paste character position")
	raw.Flags().Int32Var(&rawIndex, "index", 0, "child/row/column index")
	raw.Long = "Invoke one typed AT-SPI primitive with an explicit handle.\ndeselect-selected-child removes the first selected child. Use deselect-child --index to target a position in the parent."

	cmd.AddCommand(apps, tree, wait, focused, atPoint, events, action, focus, text, raw, semanticActionCmd(openPF, openWindowPF, false, nil), semanticActionCmd(openPF, openWindowPF, true, nil))
	return cmd
}

type rawInvocation struct {
	op              string
	actionName      string
	actionIndex     int32
	alignment       string
	coord           string
	x, y            int
	width, height   int
	value           float64
	text, rangeText string
	selectionsJSON  string
	start, end      int32
	offset          int32
	selection       int32
	position        int32
	index           int32
}

// validateRawInvocation rejects malformed local syntax before backend access.
// Backend-dependent authorization, node generations and bounds remain the
// responsibility of the typed accessibility operations themselves.
func validateRawInvocation(cmd *cobra.Command, in rawInvocation) error {
	switch in.op {
	case "action", "focus", "set-size", "insert-text", "delete-text", "copy-text", "cut-text", "paste-text", "set-caret", "set-text-selection", "add-text-selection", "remove-text-selection", "select-child", "deselect-child", "select-all", "clear-selection", "select-row", "deselect-row", "select-column", "deselect-column":
		return nil
	case "set-value":
		if !cmd.Flags().Changed("value") {
			return fmt.Errorf("set-value requires --value")
		}
		if math.IsNaN(in.value) || math.IsInf(in.value, 0) {
			return fmt.Errorf("--value must be finite")
		}
		return nil
	case "set-text-contents":
		if !cmd.Flags().Changed("text") {
			return fmt.Errorf("set-text-contents requires --text")
		}
		return nil
	case "deselect-selected-child":
		if in.index != 0 {
			return fmt.Errorf("deselect-selected-child uses index 0 in the selection. Use deselect-child --index for a position in the parent")
		}
		return nil
	case "scroll":
		_, err := parseAccessibilityScrollType(in.alignment)
		return err
	case "scroll-to-point", "set-position", "set-extents":
		_, err := parseAccessibilityCoordType(in.coord)
		return err
	case "set-document-text-selections":
		var selections []accessibility.DocumentTextSelection
		if err := json.Unmarshal([]byte(in.selectionsJSON), &selections); err != nil {
			return fmt.Errorf("invalid --selections JSON: %w", err)
		}
		// Empty batches cannot be applied by the AT-SPI Document backend.
		// Reject them before opening a desktop authorization session.
		if len(selections) == 0 {
			return fmt.Errorf("accessibility: document selections list must not be empty")
		}
		return nil
	default:
		return fmt.Errorf("unknown raw op %q", in.op)
	}
}

func invokeRawOp(ctx context.Context, bundle perfuncted.AccessibilityBundle, node accessibility.NodeID, in rawInvocation) (any, error) { //nolint:gocyclo // one dispatch table over the typed primitive surface.
	switch in.op {
	case "action":
		if strings.TrimSpace(in.actionName) != "" {
			return bundle.WithContext(ctx).InvokeActionByName(node, in.actionName) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		}
		if in.actionIndex >= 0 {
			return nil, bundle.WithContext(ctx).InvokeAction(node, in.actionIndex) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		}
		return bundle.WithContext(ctx).InvokeDefaultAction(node) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "focus":
		return nil, bundle.WithContext(ctx).FocusNode(node) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "scroll":
		kind, err := parseAccessibilityScrollType(in.alignment)
		if err != nil {
			return nil, err
		}
		return nil, bundle.WithContext(ctx).ScrollTo(node, kind) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "scroll-to-point":
		coord, err := parseAccessibilityCoordType(in.coord)
		if err != nil {
			return nil, err
		}
		return nil, bundle.WithContext(ctx).ScrollToPoint(node, coord, in.x, in.y) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "set-position":
		coord, err := parseAccessibilityCoordType(in.coord)
		if err != nil {
			return nil, err
		}
		return nil, bundle.WithContext(ctx).SetPosition(node, in.x, in.y, coord) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "set-size":
		return nil, bundle.WithContext(ctx).SetSize(node, in.width, in.height) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "set-extents":
		coord, err := parseAccessibilityCoordType(in.coord)
		if err != nil {
			return nil, err
		}
		return nil, bundle.WithContext(ctx).SetExtents(node, in.x, in.y, in.width, in.height, coord) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "set-value":
		return nil, bundle.WithContext(ctx).SetValue(node, in.value) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "set-text-contents":
		return nil, bundle.WithContext(ctx).ReplaceEditableText(node, in.text) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "insert-text":
		text := in.rangeText
		if text == "" {
			text = in.text
		}
		return nil, bundle.WithContext(ctx).InsertText(node, in.offset, text) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "delete-text":
		return nil, bundle.WithContext(ctx).DeleteText(node, in.start, in.end) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "copy-text":
		return nil, bundle.WithContext(ctx).CopyText(node, in.start, in.end) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "cut-text":
		return nil, bundle.WithContext(ctx).CutText(node, in.start, in.end) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "paste-text":
		return nil, bundle.WithContext(ctx).PasteText(node, in.position) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "set-caret":
		return nil, bundle.WithContext(ctx).SetCaretOffset(node, in.offset) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "set-text-selection":
		return nil, bundle.WithContext(ctx).SetTextSelection(node, in.selection, in.start, in.end) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "add-text-selection":
		return nil, bundle.WithContext(ctx).AddTextSelection(node, in.start, in.end) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "remove-text-selection":
		return nil, bundle.WithContext(ctx).RemoveTextSelection(node, in.selection) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "set-document-text-selections":
		var selections []accessibility.DocumentTextSelection
		if err := json.Unmarshal([]byte(in.selectionsJSON), &selections); err != nil {
			return nil, fmt.Errorf("invalid --selections JSON: %w", err)
		}
		return nil, bundle.WithContext(ctx).SetTextSelections(node, selections) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "select-child":
		return nil, bundle.WithContext(ctx).SelectChild(node, in.index) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "deselect-child":
		return nil, bundle.WithContext(ctx).DeselectChild(node, in.index) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "select-all":
		return nil, bundle.WithContext(ctx).SelectAll(node) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "clear-selection":
		return nil, bundle.WithContext(ctx).ClearSelection(node) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "deselect-selected-child":
		return nil, bundle.WithContext(ctx).DeselectSelectedChild(node) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "select-row":
		return nil, bundle.WithContext(ctx).SelectRow(node, in.index) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "deselect-row":
		return nil, bundle.WithContext(ctx).DeselectRow(node, in.index) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "select-column":
		return nil, bundle.WithContext(ctx).SelectColumn(node, in.index) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "deselect-column":
		return nil, bundle.WithContext(ctx).DeselectColumn(node, in.index) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	default:
		return nil, fmt.Errorf("unknown raw op %q", in.op)
	}
}

func parseAccessibilityScrollType(value string) (accessibility.ScrollType, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "top-left":
		return accessibility.ScrollTopLeft, nil
	case "bottom-right":
		return accessibility.ScrollBottomRight, nil
	case "top-edge":
		return accessibility.ScrollTopEdge, nil
	case "bottom-edge":
		return accessibility.ScrollBottomEdge, nil
	case "left-edge":
		return accessibility.ScrollLeftEdge, nil
	case "right-edge":
		return accessibility.ScrollRightEdge, nil
	case "anywhere", "any-where":
		return accessibility.ScrollAnyWhere, nil
	default:
		return 0, fmt.Errorf("unknown alignment %q", value)
	}
}

func parseAccessibilityCoordType(value string) (accessibility.CoordType, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "screen":
		return accessibility.CoordTypeScreen, nil
	case "window":
		return accessibility.CoordTypeWindow, nil
	case "parent":
		return accessibility.CoordTypeParent, nil
	default:
		return 0, fmt.Errorf("unknown coordinate space %q (want screen, window, or parent)", value)
	}
}

func requireNonemptyAccessibilityFlags(cmd *cobra.Command, flags ...string) error {
	for _, flag := range flags {
		if cmd.Flags().Changed(flag) {
			value, err := cmd.Flags().GetString(flag)
			if err != nil {
				return err
			}
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("accessibility: --%s must be nonempty", flag)
			}
		}
	}
	return nil
}

func parseAccessibilityQueryFlags(cmd *cobra.Command, attributes []string) (map[string]string, error) {
	if err := requireNonemptyAccessibilityFlags(cmd, "name", "role", "text", "name-exact", "role-exact"); err != nil {
		return nil, err
	}
	return parseAccessibilityAttributes(attributes)
}

func parseAccessibilityAttributes(values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	attributes := make(map[string]string, len(values))
	for index, value := range values {
		key, raw, ok := strings.Cut(value, "=")
		key, raw = strings.TrimSpace(key), strings.TrimSpace(raw)
		if !ok || key == "" {
			return nil, fmt.Errorf("accessibility: --attribute #%d must be key=value with a nonempty key", index+1)
		}
		if prior, exists := attributes[key]; exists && prior != raw {
			return nil, fmt.Errorf("accessibility: conflicting --attribute values for %q", key)
		}
		attributes[key] = raw
	}
	return attributes, nil
}
