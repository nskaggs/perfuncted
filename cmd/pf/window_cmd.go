package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
)

type windowOutputFormat string

const (
	windowOutputPlain windowOutputFormat = "plain"
	windowOutputJSON  windowOutputFormat = "json"
)

func parseWindowMatchArgs(args []string) (window.Match, error) {
	if len(args) == 0 {
		return window.Match{}, nil
	}
	// Shell quoting is removed before Cobra receives arguments. Preserve each
	// shell argument as a single match token, including positional titles.
	parts := append([]string(nil), args...)
	for i, arg := range parts {
		if strings.TrimSpace(arg) == "" {
			return window.Match{}, fmt.Errorf("%w: empty window match argument", window.ErrInvalidArgument)
		}
		if strings.ContainsAny(arg, " \t\n\r,\"'") {
			parts[i] = strconv.Quote(arg)
		}
	}
	return window.ParseMatchSpec(strings.Join(parts, " "))
}

func collectWindowMatches(
	ctx context.Context,
	bundle perfuncted.WindowBundle,
	match window.Match,
) ([]window.Info, error) {
	return bundle.WithContext(ctx).ListInfo(match, true) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
}

func windowNotFoundError(match window.Match) error {
	return fmt.Errorf("window matching %q not found: %w", match.String(), window.ErrWindowNotFound)
}

func printWindowPlain(out io.Writer, w window.Info) error {
	id := w.StableID()
	if w.ID != 0 {
		id = fmt.Sprintf("0x%x", w.ID)
	}
	return writeCLIOutput(out, "%s\t%s\tapp_id=%s\tpid=%d\tactive=%t\tminimized=%t\tmaximized=%t\tfullscreen=%t\n",
		id, w.Title, w.AppID, w.PID, w.Active, w.Minimized, w.Maximized, w.Fullscreen)
}

func printWindowListPlain(out io.Writer, wins []window.Info) error {
	for _, w := range wins {
		if err := printWindowPlain(out, w); err != nil {
			return err
		}
	}
	return nil
}

func waitForWindowMatch(
	ctx context.Context,
	bundle perfuncted.WindowBundle,
	match window.Match,
	poll time.Duration,
) (window.Info, error) {
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}
	handle, err := bundle.WithContext(ctx).Wait(match, perfuncted.WaitEvery(poll)) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if err != nil {
		return window.Info{}, err
	}
	return handle.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
}

func waitForWindowCloseMatch(
	ctx context.Context,
	session *perfuncted.Session,
	match window.Match,
	poll time.Duration,
) error {
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}
	return session.WithContext(ctx).Wait( //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		perfuncted.Not(perfuncted.WindowExists(match)),
		perfuncted.WaitEvery(poll),
	)
}

func findWindowByTitle(
	ctx context.Context,
	bundle perfuncted.WindowBundle,
	title string,
) (*perfuncted.Window, error) {
	return bundle.WithContext(ctx).Find( //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		window.Match{TitleContains: title},
	)
}

// findWindowByStableID resolves a concrete native ID rather than a title. The
// ID is displayed by `window list`; UUIDs and numeric X11 identifiers both work.
func findWindowByStableID(ctx context.Context, bundle perfuncted.WindowBundle, id string) (*perfuncted.Window, error) {
	return resolveWindowID(ctx, bundle, id, false)
}

func resolveWindowID(ctx context.Context, bundle perfuncted.WindowBundle, id string, unique bool) (*perfuncted.Window, error) {
	return bundle.WithContext(ctx).ResolveID(id, unique) //nolint:contextcheck // The scoped handle already binds the caller context.
}

// windowSelectorArgs preserves the existing title syntax unless --id is
// explicitly supplied. Conflicts and empty IDs fail before opening a session.
func windowSelectorArgs(flagTitle bool) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if flagTitle {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return err
			}
		} else if !cmd.Flags().Changed("id") {
			return cobra.ExactArgs(1)(cmd, args)
		}
		if !cmd.Flags().Changed("id") {
			if !cmd.Flags().Changed("title") {
				return fmt.Errorf("required flag(s) %q not set", "title")
			}
			return nil
		}
		if len(args) != 0 || (flagTitle && cmd.Flags().Changed("title")) {
			return fmt.Errorf("%w: choose either a title or --id", window.ErrInvalidArgument)
		}
		id, err := cmd.Flags().GetString("id")
		if err != nil {
			return err
		}
		if id == "" {
			return fmt.Errorf("%w: --id must be non-empty", window.ErrInvalidArgument)
		}
		return nil
	}
}

func windowSelectionTitle(cmd *cobra.Command, args []string) string {
	if cmd.Flags().Changed("id") {
		return ""
	}
	return args[0]
}

func resolveWindowSelection(ctx context.Context, bundle perfuncted.WindowBundle, title, id string) (*perfuncted.Window, error) {
	if id != "" {
		return resolveWindowID(ctx, bundle, id, true)
	}
	return findWindowByTitle(ctx, bundle, title)
}

func windowSelectionLabel(title, id string) string {
	if id != "" {
		return id
	}
	return title
}

func windowIDDiscovery(ctx context.Context, id string) context.Context {
	if exactSwayWindowID(id) {
		return contextutil.WithSwayPeerStartup(ctx)
	}
	discovery := contextutil.WithWindowDiscoveryStartup(ctx)
	if len(id) == 38 && id[0] == '{' && id[37] == '}' {
		return contextutil.WithKWinWindowCommandStartup(discovery)
	}
	return discovery
}

// activateSelectedWindow shares the exact activation, synchronization, and
// optional focus-verification transaction for title and stable-ID selectors.
//
//nolint:gocyclo // Activation, selection, identity and focus observation are distinct fail-closed gates in one command.
func activateSelectedWindow(
	ctx context.Context,
	out io.Writer,
	selection string,
	openPF sessionOpener,
	cfg *cliConfig,
	find func(context.Context, perfuncted.WindowBundle, string) (*perfuncted.Window, error),
	exactID bool,
	verify bool,
	verifyTimeout, verifyPoll time.Duration,
) error {
	if verify && (verifyTimeout <= 0 || verifyPoll <= 0) {
		return fmt.Errorf("activation verification requires positive durations")
	}
	var discovery context.Context
	if exactID {
		discovery = windowIDDiscovery(ctx, selection)
	} else {
		discovery = contextutil.WithWindowDiscoveryStartup(ctx)
	}
	session, err := openPF(discovery)
	if err != nil {
		return err
	}
	defer session.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	var target *perfuncted.Window
	focused := false
	windows := session.Windows()
	var backend string
	if exactID {
		backend = session.Capability(perfuncted.CapabilityWindows).Backend
	}
	switch backend {
	case "*window.KWinScriptManager":
		target, focused, err = windows.WithContext(ctx).ActivateID(selection) //nolint:contextcheck // The scoped handle already binds the caller context.
	case "*window.SwayManager":
		if verify && verifyTimeout == defaultActivationVerifyTimeout && (cfg == nil || !cfg.sync) {
			discovery = contextutil.WithSwayActivationObservation(discovery)
		}
		target, focused, err = windows.WithContext(discovery).ActivateID(selection) //nolint:contextcheck // The scoped handle already binds the caller context.
	default:
		if backend == "*window.X11Backend" {
			discovery = contextutil.WithX11ActivationLookup(discovery)
		}
		target, err = find(discovery, windows, selection)
		if err == nil {
			err = target.WithContext(ctx).Activate() //nolint:contextcheck // The scoped handle already binds the caller context.
		}
	}
	if err != nil {
		return err
	}
	if err := syncWindowCommand(ctx, cfg, session); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if verify {
		if (cfg != nil && cfg.sync) || !focused {
			if err := waitWindowActive(contextutil.WithX11ActivationLookup(ctx), target, verifyTimeout, verifyPoll); err != nil {
				return err
			}
		}
		return writeCLIOutput(out, "activation verified: %s\n", selection)
	}
	return writeCLIOutput(out, "activation requested: %s\n", selection)
}

type windowStateAction struct {
	description string
	receipt     string
	apply       func(*perfuncted.Window) error
}

func windowStateActionFor(name string) windowStateAction {
	switch name {
	case "fullscreen":
		return windowStateAction{"Fullscreen a window by title or stable ID", "fullscreen", (*perfuncted.Window).Fullscreen}
	case "unfullscreen":
		return windowStateAction{"Exit fullscreen for a window by title or stable ID", "unfullscreen", (*perfuncted.Window).Unfullscreen}
	case "minimize":
		return windowStateAction{"Minimize a window by title or stable ID", "minimized", (*perfuncted.Window).Minimize}
	case "maximize":
		return windowStateAction{"Maximize a window by title or stable ID", "maximized", (*perfuncted.Window).Maximize}
	default:
		return windowStateAction{}
	}
}

func windowCommandGroup() *cobra.Command {
	return &cobra.Command{Use: "window", Short: "Window management"}
}

func syncWindowCommand(ctx context.Context, cfg *cliConfig, pf *perfuncted.Session) error {
	if cfg != nil && cfg.sync {
		return pf.Windows().WithContext(ctx).Sync() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	}
	return nil
}

func windowStateCmd(openPF sessionOpener, cfg *cliConfig, name string) *cobra.Command {
	action := windowStateActionFor(name)
	var id string
	cmd := &cobra.Command{
		Use:   name + " [title]",
		Short: action.description,
		Args:  windowSelectorArgs(false),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			pf, err := openPF(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			title := windowSelectionTitle(cmd, args)
			target, err := resolveWindowSelection(ctx, pf.Windows(), title, id)
			if err != nil {
				return err
			}
			if err := action.apply(target.WithContext(ctx)); err != nil {
				return err
			}
			if err := syncWindowCommand(ctx, cfg, pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "%s: %s\n", action.receipt, windowSelectionLabel(title, id))
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "stable window ID from window list (instead of positional title)")
	return cmd
}

func windowActiveTitleCmd(openPF sessionOpener) *cobra.Command {
	return &cobra.Command{
		Use:   "active",
		Short: "Print the title of the currently focused window",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeActiveWindowTitle(cmd.Context(), openPF, cmd.OutOrStdout())
		},
	}
}

func writeActiveWindowTitle(ctx context.Context, openPF sessionOpener, out io.Writer) error {
	discovery := activeWindowTitleDiscovery(ctx)
	pf, err := openPF(contextutil.WithActiveTitleStartup(discovery))
	if err != nil {
		return err
	}
	defer pf.Close()                                                //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	title, err := pf.Windows().WithContext(discovery).ActiveTitle() //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return err
	}
	return writeCLIMessage(out, title)
}

func activeWindowTitleDiscovery(ctx context.Context) context.Context {
	return contextutil.WithKWinWindowCommandStartup(contextutil.WithWindowDiscoveryStartup(ctx))
}

func writeHostActiveWindowTitle(ctx context.Context, out io.Writer) error {
	ctx = activeWindowTitleDiscovery(contextutil.Default(ctx))
	policy := perfuncted.DefaultTimeoutPolicy
	startup, stopStartup := context.WithTimeout(contextutil.WithActiveTitleStartup(ctx), policy.Startup)
	backend, err := window.OpenRuntimeContext(startup, env.Current())
	startupErr := contextutil.ErrorWithCause(startup)
	stopStartup()
	if backend != nil {
		defer backend.Close()
	}
	if startupErr != nil {
		return startupErr
	}
	if err != nil {
		return &perfuncted.CapabilityError{Capability: perfuncted.CapabilityWindows, Operation: "open", Err: errors.Join(perfuncted.ErrUnavailable, err)}
	}
	const operation = "active-title"
	if reporter, ok := backend.(interface{ SupportedOperations() []string }); ok && !slices.Contains(reporter.SupportedOperations(), operation) {
		return &perfuncted.CapabilityError{Capability: perfuncted.CapabilityWindows, Operation: operation, Err: perfuncted.ErrUnsupported}
	}
	query, stopQuery := context.WithTimeout(ctx, policy.Medium)
	defer stopQuery()
	title, err := backend.ActiveTitle(query)
	if queryErr := contextutil.ErrorWithCause(query); queryErr != nil {
		return queryErr
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		var unsupported capability.UnsupportedError
		if errors.Is(err, window.ErrNotSupported) || errors.As(err, &unsupported) {
			err = errors.Join(perfuncted.ErrUnsupported, err)
		}
		return &perfuncted.OperationError{Capability: perfuncted.CapabilityWindows, Operation: operation, Err: err}
	}
	return writeCLIMessage(out, title)
}

const (
	defaultActivationVerifyTimeout = 2 * time.Second
	defaultActivationVerifyPoll    = 10 * time.Millisecond
)

func windowActivateIDCmd(openPF sessionOpener, cfg *cliConfig) *cobra.Command {
	var verifyActivation bool
	var activationVerifyTimeout, activationVerifyPoll time.Duration
	activateID := &cobra.Command{Use: "activate-id <stable-id>", Short: "Activate a specific window even when titles are duplicated", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return activateSelectedWindow(cmd.Context(), cmd.OutOrStdout(), args[0], openPF, cfg, findWindowByStableID, true, verifyActivation, activationVerifyTimeout, activationVerifyPoll)
	}}
	activateID.Flags().BoolVar(&verifyActivation, "verify", true, "wait for actual target focus confirmation")
	activateID.Flags().DurationVar(&activationVerifyTimeout, "verify-timeout", defaultActivationVerifyTimeout, "maximum wait for target to become active")
	activateID.Flags().DurationVar(&activationVerifyPoll, "verify-poll", defaultActivationVerifyPoll, "focus verification poll interval")
	return activateID
}

func windowCmdForOperation(openPF sessionOpener, cfg *cliConfig, name string) *cobra.Command {
	cmd := windowCommandGroup()
	switch name {
	case "active":
		cmd.AddCommand(windowActiveTitleCmd(openPF))
	case "activate-id":
		cmd.AddCommand(windowActivateIDCmd(openPF, cfg))
	default:
		cmd.AddCommand(windowStateCmd(openPF, cfg, name))
	}
	return cmd
}

func writeWindowInventory(ctx context.Context, openPF sessionOpener, out io.Writer, outputFormat string) error {
	format := strings.ToLower(outputFormat)
	// Reject unsupported output formats before session authorization.
	if format != string(windowOutputPlain) && format != string(windowOutputJSON) {
		return fmt.Errorf("unknown output format %q", outputFormat)
	}
	startup := contextutil.WithKWinWindowCommandStartup(contextutil.WithSwayPeerStartup(ctx))
	pf, err := openPF(startup)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	bundle := pf.Windows().WithContext(ctx)
	var wins []window.Info
	if pf.Capability(perfuncted.CapabilityWindows).Backend == "*window.KWinScriptManager" {
		// KWin selects clients and their metadata in one compositor callback.
		var handles []*perfuncted.Window
		handles, err = bundle.List(window.Match{}) //nolint:contextcheck // The scoped handle already binds the caller context.
		wins = make([]window.Info, len(handles))
		for i, handle := range handles {
			wins[i] = handle.CachedInfo()
		}
	} else {
		wins, err = bundle.ListInfo(window.Match{}, format == string(windowOutputJSON)) //nolint:contextcheck // The scoped handle already binds the caller context.
	}
	if err != nil {
		return err
	}
	if format == string(windowOutputPlain) {
		return printWindowListPlain(out, wins)
	}
	return newCLIJSONEncoder(out).Encode(wins)
}

//nolint:gocyclo // Cobra command assembly is intentionally centralized
func windowCmd(
	openPF sessionOpener,
	cfg *cliConfig,
) *cobra.Command {
	cmd := windowCommandGroup()
	syncIf := func(ctx context.Context, pf *perfuncted.Session) error {
		return syncWindowCommand(ctx, cfg, pf)
	}

	var verifyTitle bool
	var verifyTitleTimeout, verifyTitlePoll time.Duration
	activate := &cobra.Command{
		Use:   "activate [pattern]",
		Short: "Bring a selected window to the foreground",
		RunE: func(cmd *cobra.Command, args []string) error {
			selection, resolver, err := canonicalWindowActionSelector(cmd, args)
			if err != nil {
				return err
			}
			return activateSelectedWindow(cmd.Context(), cmd.OutOrStdout(), selection, openPF, cfg, resolver, false, verifyTitle, verifyTitleTimeout, verifyTitlePoll)
		},
	}

	addCanonicalWindowActionFlags(activate)
	activate.Flags().BoolVar(&verifyTitle, "verify", true, "verify actual window focus")
	activate.Flags().DurationVar(&verifyTitleTimeout, "verify-timeout", 2*time.Second, "maximum time to verify focus")
	activate.Flags().DurationVar(&verifyTitlePoll, "verify-poll", 10*time.Millisecond, "verification polling interval")

	var mvTitle, mvID string
	var mvX, mvY string
	move := &cobra.Command{
		Use:   "move",
		Short: "Move a window to absolute screen coordinates",
		Args:  windowSelectorArgs(true),
		RunE: func(cmd *cobra.Command, _ []string) error {
			x, keepX, err := parseOptionalIntToken(mvX)
			if err != nil {
				return err
			}
			y, keepY, err := parseOptionalIntToken(mvY)
			if err != nil {
				return err
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			target, err := resolveWindowSelection(cmd.Context(), pf.Windows(), mvTitle, mvID)
			if err != nil {
				return err
			}
			target = target.WithContext(cmd.Context())
			if keepX || keepY {
				info, err := target.Info()
				if err != nil {
					return err
				}
				if keepX {
					x = info.X
				}
				if keepY {
					y = info.Y
				}
			}
			if err := target.Move(x, y); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "moved %q to %d,%d\n", windowSelectionLabel(mvTitle, mvID), x, y)
		},
	}
	move.Flags().StringVar(&mvTitle, "title", "", "unique case-insensitive title substring (required unless --id)")
	move.Flags().StringVar(&mvX, "x", "keep", "x coordinate or keep")
	move.Flags().StringVar(&mvY, "y", "keep", "y coordinate or keep")
	move.Flags().StringVar(&mvID, "id", "", "stable window ID from window list (instead of --title)")

	var rsTitle, rsID string
	var rsW, rsH int
	resize := &cobra.Command{
		Use:   "resize",
		Short: "Resize a window",
		Args:  windowSelectorArgs(true),
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			target, err := resolveWindowSelection(cmd.Context(), pf.Windows(), rsTitle, rsID)
			if err != nil {
				return err
			}
			if err := target.WithContext(cmd.Context()).Resize(rsW, rsH); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "resized %q to %dx%d\n", windowSelectionLabel(rsTitle, rsID), rsW, rsH)
		},
	}
	resize.Flags().StringVar(&rsTitle, "title", "", "unique case-insensitive title substring (required unless --id)")
	resize.Flags().IntVar(&rsW, "w", 800, "width in pixels")
	resize.Flags().IntVar(&rsH, "h", 600, "height in pixels")
	resize.Flags().StringVar(&rsID, "id", "", "stable window ID from window list (instead of --title)")

	listOutputFlag := string(windowOutputPlain)

	list := &cobra.Command{
		Use:   "list",
		Short: "List windows",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeWindowInventory(cmd.Context(), openPF, cmd.OutOrStdout(), listOutputFlag)
		},
	}
	list.Flags().StringVar(&listOutputFlag, "output", listOutputFlag, "plain|json")

	cmd.AddCommand(list, activate, windowActiveTitleCmd(openPF), move, resize,
		windowStateCmd(openPF, cfg, "fullscreen"), windowStateCmd(openPF, cfg, "unfullscreen"))
	cmd.AddCommand(kdeWindowExtraCommands(openPF)...)

	var waitForPollFlag, waitForTimeoutFlag string
	var findOne, findJSON bool
	find := &cobra.Command{
		Use:   "find [match-spec ...]",
		Short: "Find matching windows, or require exactly one with --one",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			match, err := parseWindowMatchArgs(args)
			if err != nil {
				return err
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			ctx := cmd.Context()
			if findOne {
				target, findErr := pf.Windows().WithContext(ctx).Find(match)
				if findErr != nil {
					return findErr
				}
				info, infoErr := target.WithContext(ctx).Info()
				if infoErr != nil {
					return infoErr
				}
				if findJSON {
					return newCLIJSONEncoder(cmd.OutOrStdout()).Encode(info)
				}
				return printWindowPlain(cmd.OutOrStdout(), info)
			}
			wins, err := collectWindowMatches(
				cmd.Context(),
				pf.Windows(),
				match,
			)
			if err != nil {
				return err
			}
			if len(wins) == 0 {
				return windowNotFoundError(match)
			}
			if findJSON {
				return newCLIJSONEncoder(cmd.OutOrStdout()).Encode(wins)
			}
			return printWindowListPlain(cmd.OutOrStdout(), wins)
		},
	}
	find.Flags().BoolVar(&findOne, "one", false, "require exactly one match; in JSON mode emit one window object")
	addJSONFlag(find, &findJSON)

	waitFor := &cobra.Command{
		Use:   "wait-for [match-spec ...]",
		Short: "Wait until a matching window appears",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			match, err := parseWindowMatchArgs(args)
			if err != nil {
				return err
			}
			poll, err := parseDuration(waitForPollFlag, 100*time.Millisecond)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(waitForTimeoutFlag, 5*time.Second)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			pf, err := openPF(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			w, err := waitForWindowMatch(ctx, pf.Windows(), match, poll)
			if err != nil {
				return err
			}
			return printWindowPlain(cmd.OutOrStdout(), w)
		},
	}
	waitFor.Flags().StringVar(&waitForPollFlag, "poll", "100ms", "poll interval")
	waitFor.Flags().StringVar(&waitForTimeoutFlag, "timeout", "5s", "timeout duration")

	var waitClosePollFlag, waitCloseTimeoutFlag string
	waitClose := &cobra.Command{
		Use:   "wait-close [match-spec ...]",
		Short: "Wait until matching windows disappear",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			match, err := parseWindowMatchArgs(args)
			if err != nil {
				return err
			}
			poll, err := parseDuration(waitClosePollFlag, 100*time.Millisecond)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(waitCloseTimeoutFlag, 5*time.Second)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			pf, err := openPF(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := waitForWindowCloseMatch(ctx, pf, match, poll); err != nil {
				return err
			}
			return nil
		},
	}
	waitClose.Flags().StringVar(&waitClosePollFlag, "poll", "100ms", "poll interval")
	waitClose.Flags().StringVar(&waitCloseTimeoutFlag, "timeout", "5s", "timeout duration")

	var geomOutputFlag string
	var getGeomID string
	getGeom := &cobra.Command{
		Use:   "get-geometry [title]",
		Short: "Print reported window geometry",
		Long:  "Select one window by unique case-insensitive title substring or --id. Plain output is x0,y0,x1,y1; JSON uses x,y,w,h in compositor-reported coordinates. For --id, JSON title is the reported window title.",
		Args:  windowSelectorArgs(false),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode, err := parseOutputMode(geomOutputFlag)
			if err != nil {
				return err
			}
			return writeWindowGeometry(cmd.Context(), openPF, cmd.OutOrStdout(), windowSelectionTitle(cmd, args), getGeomID, mode)
		},
	}
	getGeom.Flags().StringVar(&geomOutputFlag, "output", "plain", "plain|json")
	getGeom.Flags().StringVar(&getGeomID, "id", "", "stable window ID from window list (instead of positional title)")

	// Manual wrappers for additional WindowBundle APIs
	findByTitle := &cobra.Command{
		Use:   "find-by-title <pattern>",
		Short: "Find a window by title and print info",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			target, err := findWindowByTitle(
				cmd.Context(),
				pf.Windows(),
				args[0],
			)
			if err != nil {
				return err
			}
			info, err := target.WithContext(cmd.Context()).Info()
			if err != nil {
				return err
			}
			if err := writeCLIOutput(cmd.OutOrStdout(), "0x%x\t%s\n", info.ID, info.Title); err != nil {
				return err
			}
			if err := writeCLIOutput(cmd.OutOrStdout(), "x=%d y=%d w=%d h=%d\n", info.X, info.Y, info.W, info.H); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "pid=%d\n", info.PID)
		},
	}

	isVisible := &cobra.Command{
		Use:   "is-visible <title>",
		Short: "Return whether a title identifies one discoverable window",
		Long:  "Checks window discovery, not whether pixels are unobstructed, on screen, or unminimized. Multiple matching windows return an ambiguity error.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			_, err = findWindowByTitle(
				cmd.Context(),
				pf.Windows(),
				args[0],
			)
			switch {
			case err == nil:
				return writeCLIMessage(cmd.OutOrStdout(), "true")
			case errors.Is(err, window.ErrWindowNotFound):
				return writeCLIMessage(cmd.OutOrStdout(), "false")
			default:
				return err
			}
		},
	}

	watchOutputFlag := "plain"
	watch := &cobra.Command{
		Use:   "watch",
		Short: "Stream window list changes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mode, err := parseOutputMode(watchOutputFlag)
			if err != nil {
				return err
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			var last []window.Info
			enc := newCLIJSONEncoder(cmd.OutOrStdout())
			ctx := cmd.Context()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-ticker.C:
				}
				wins, err := collectWindowMatches(
					ctx,
					pf.Windows(),
					window.Match{},
				)
				if err != nil {
					if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
						return nil
					}
					return err
				}
				if last != nil && slices.Equal(wins, last) {
					continue
				}
				last = wins
				if mode == outputModeJSON {
					if err := enc.Encode(map[string]any{"windows": wins, "count": len(wins)}); err != nil {
						return err
					}
					continue
				}
				if err := printWindowListPlain(cmd.OutOrStdout(), wins); err != nil {
					return err
				}
			}
		},
	}
	watch.Flags().StringVar(&watchOutputFlag, "output", "plain", "plain|json")

	var verifyClose bool
	var verifyCloseTimeout, verifyClosePoll time.Duration
	closeID := &cobra.Command{Use: "close-id <stable-id>", Short: "Close a specific window even when titles are duplicated", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return closeWindowByID(cmd.Context(), cmd.OutOrStdout(), args[0], openPF, cfg, verifyClose, verifyCloseTimeout, verifyClosePoll)
	}}
	closeID.Flags().BoolVar(&verifyClose, "verify", false, "verify target window disappears")
	closeID.Flags().DurationVar(&verifyCloseTimeout, "verify-timeout", defaultCloseVerifyTimeout, "maximum time to verify disappearance")
	closeID.Flags().DurationVar(&verifyClosePoll, "verify-poll", defaultCloseVerifyPoll, "verification polling interval")

	cmd.AddCommand(windowActivateIDCmd(openPF, cfg), closeID)
	cmd.AddCommand(find, waitFor, waitClose, watch, findByTitle, getGeom, isVisible)

	closeWin := &cobra.Command{
		Use:   "close [title]",
		Short: "Close a selected window",
		RunE: func(cmd *cobra.Command, args []string) error {
			selection, resolver, err := canonicalWindowActionSelector(cmd, args)
			if err != nil {
				return err
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			target, err := resolver(cmd.Context(), pf.Windows(), selection)
			if err != nil {
				return err
			}
			if err := target.WithContext(cmd.Context()).Close(); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "closed: %s\n", selection)
		},
	}

	addCanonicalWindowActionFlags(closeWin)

	cmd.AddCommand(closeWin, windowStateCmd(openPF, cfg, "minimize"), windowStateCmd(openPF, cfg, "maximize"))

	return cmd
}

// ── find ──────────────────────────────────────────────────────────────────────────────

// windowRelativePoint translates compositor-logical window client coordinates
// to the input backend's *declared* global space. Unknown coordinate spaces
// fail closed rather than silently clicking the wrong window.
func windowRelativePoint(w window.Info, x, y int, space input.CoordinateSpaceInfo) (int, int, error) {
	if err := space.Validate(); err != nil {
		return 0, 0, fmt.Errorf("window-relative input requires a declared coordinate space: %w", err)
	}
	if w.W <= 0 || w.H <= 0 || x < 0 || y < 0 || x >= w.W || y >= w.H {
		return 0, 0, fmt.Errorf("window-relative coordinates (%d,%d) outside window %dx%d: %w", x, y, w.W, w.H, window.ErrInvalidArgument)
	}
	px, py := float64(w.X)+float64(x), float64(w.Y)+float64(y)
	px *= space.ScaleX
	py *= space.ScaleY
	if math.IsInf(px, 0) || math.IsInf(py, 0) || px >= float64(math.MaxInt) || px <= float64(math.MinInt) || py >= float64(math.MaxInt) || py <= float64(math.MinInt) {
		return 0, 0, fmt.Errorf("window-relative point exceeds input coordinate range: %w", window.ErrInvalidArgument)
	}
	return int(math.Round(px)), int(math.Round(py)), nil
}

var errFocusNotVerified = errors.New("window activation not verified")

// waitWindowActive reports success only after the authoritative window manager
// confirms the chosen stable ID is active, not when an event is merely queued.
func waitWindowActive(ctx context.Context, w *perfuncted.Window, timeout, poll time.Duration) error {
	if timeout <= 0 || poll <= 0 {
		return fmt.Errorf("verification durations must be positive")
	}
	err := w.WithContext(ctx).WithTimeout(timeout).WaitActive(perfuncted.WaitEvery(poll)) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("window %s never reported active: %w", w.ID().String(), errors.Join(errFocusNotVerified, err))
	}
	if err != nil {
		return fmt.Errorf("verify activation of window %s: %w", w.ID().String(), err)
	}
	return nil
}

const (
	defaultCloseVerifyTimeout = 2 * time.Second
	defaultCloseVerifyPoll    = 2 * time.Millisecond
)

func writeHostKWinGeometry(ctx context.Context, out io.Writer, id string, jsonOutput bool) (bool, error) {
	ctx = contextutil.Default(ctx)
	policy := perfuncted.DefaultTimeoutPolicy
	startup, cancel := context.WithTimeout(contextutil.WithKWinWindowCommandStartup(ctx), policy.Startup)
	backend, err := window.OpenRuntimeContext(startup, env.Current())
	startupErr := contextutil.ErrorWithCause(startup)
	cancel()
	if backend != nil {
		defer backend.Close()
	}
	if startupErr != nil {
		return true, startupErr
	}
	if err != nil {
		return true, &perfuncted.CapabilityError{Capability: perfuncted.CapabilityWindows, Operation: "open", Err: errors.Join(perfuncted.ErrUnavailable, err)}
	}
	kwin, ok := backend.(*window.KWinScriptManager)
	if !ok {
		// The socket identifies a different compositor from the desktop hint.
		return false, nil
	}
	query, stop := context.WithTimeout(ctx, policy.Medium)
	defer stop()
	var emit func() error
	if jsonOutput {
		var info window.Info
		info, err = kwin.GeometryInfoByID(query, id)
		emit = func() error { return encodeWindowGeometry(out, info.Title, info) }
	} else {
		bounds, readErr := kwin.GeometryByID(query, id)
		err = readErr
		emit = func() error {
			return writeWindowBounds(out, bounds.Min.X, bounds.Min.Y, bounds.Max.X, bounds.Max.Y)
		}
	}
	if queryErr := contextutil.ErrorWithCause(query); queryErr != nil {
		return true, queryErr
	}
	if errors.Is(err, window.ErrWindowNotFound) {
		return true, fmt.Errorf("window id %q: %w", id, err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true, err
	}
	if err != nil {
		return true, &perfuncted.OperationError{Capability: perfuncted.CapabilityWindows, Operation: "discover", Err: err}
	}
	return true, emit()
}

//nolint:gocyclo // Backend-specific snapshot selection and output-mode handling retain one identity-checked observation.
func writeWindowGeometry(ctx context.Context, openPF sessionOpener, out io.Writer, title, id string, mode outputMode) error {
	startup := ctx
	if id != "" && (mode != outputModeJSON || exactKWinWindowID(id)) {
		startup = contextutil.WithKWinWindowCommandStartup(startup)
	}
	if plainX11Environment() && canonicalX11WindowID(id) {
		startup = contextutil.WithX11GeometryLookup(startup)
	}
	if exactSwayWindowID(id) {
		startup = contextutil.WithSwayPeerStartup(startup)
	}
	pf, err := openPF(startup)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	lookup := ctx
	backend := pf.Capability(perfuncted.CapabilityWindows).Backend
	kwin := backend == "*window.KWinScriptManager"
	swaySnapshot := backend == "*window.SwayManager" && contextutil.WindowDiscoveryStartup(startup)
	if id != "" {
		switch {
		case kwin && mode == outputModeJSON:
			lookup = contextutil.WithKWinGeometryInfo(lookup)
		case backend == "*window.X11Backend":
			lookup = contextutil.WithX11GeometryLookup(lookup)
		case swaySnapshot:
			lookup = startup
		}
	}
	windows := pf.Windows().WithContext(lookup)
	if id != "" && mode != outputModeJSON && kwin {
		bounds, geometryErr := windows.GeometryByID(id) //nolint:contextcheck // The scoped handle already binds the caller context.
		if geometryErr != nil {
			return geometryErr
		}
		return writeWindowBounds(out, bounds.Min.X, bounds.Min.Y, bounds.Max.X, bounds.Max.Y)
	}
	target, err := resolveWindowSelection(lookup, windows, title, id)
	if err != nil {
		return err
	}
	var info window.Info
	if id != "" && (kwin || swaySnapshot) {
		// Exact-ID resolution already returned the geometry from this
		// command's compositor snapshot. There is no prior handle to refresh.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		info = target.CachedInfo()
	} else {
		info, err = target.WithContext(lookup).Info() //nolint:contextcheck // The scoped handle already binds the caller context.
		if err != nil {
			return err
		}
	}
	if id != "" {
		title = info.Title
	}
	switch mode {
	case outputModeJSON:
		return encodeWindowGeometry(out, title, info)
	default:
		return writeWindowBounds(out, info.X, info.Y, info.X+info.W, info.Y+info.H)
	}
}

func writeWindowBounds(out io.Writer, left, top, right, bottom int) error {
	var inline [84]byte
	line := strconv.AppendInt(inline[:0], int64(left), 10)
	line = strconv.AppendInt(append(line, ','), int64(top), 10)
	line = strconv.AppendInt(append(line, ','), int64(right), 10)
	line = strconv.AppendInt(append(line, ','), int64(bottom), 10)
	_, err := (completeCLIWriter{out}).Write(append(line, '\n'))
	return err
}

func encodeWindowGeometry(out io.Writer, title string, info window.Info) error {
	var inline [256]byte
	line := strconv.AppendInt(append(inline[:0], `{"geometry":{"h":`...), int64(info.H), 10)
	line = strconv.AppendInt(append(line, `,"w":`...), int64(info.W), 10)
	line = strconv.AppendInt(append(line, `,"x":`...), int64(info.X), 10)
	line = strconv.AppendInt(append(line, `,"y":`...), int64(info.Y), 10)
	line = appendCLIJSONString(append(line, `},"title":`...), title)
	_, err := (completeCLIWriter{out}).Write(append(line, '}', '\n'))
	return err
}

func closeWindowByID(ctx context.Context, out io.Writer, id string, openPF sessionOpener, cfg *cliConfig, verify bool, verifyTimeout, verifyPoll time.Duration) error {
	discovery := windowIDDiscovery(ctx, id)
	pf, err := openPF(discovery)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	windows := pf.Windows().WithContext(discovery)
	var target *perfuncted.Window
	var closed bool
	if verify && verifyTimeout == defaultCloseVerifyTimeout && verifyPoll == defaultCloseVerifyPoll && (cfg == nil || !cfg.sync) {
		target, closed, err = windows.CloseIDObserved(id) //nolint:contextcheck // The scoped handle already binds the caller context.
	} else {
		target, err = windows.CloseID(id) //nolint:contextcheck // The scoped handle already binds the caller context.
	}
	if err != nil {
		return err
	}
	if err := syncWindowCommand(ctx, cfg, pf); err != nil {
		return err
	}
	if verify {
		if closed {
			if err := ctx.Err(); err != nil {
				return err
			}
		} else {
			if err := waitWindowGone(ctx, target, verifyTimeout, verifyPoll); err != nil {
				return err
			}
		}
		return writeCLIOutput(out, "close verified: %s\n", id)
	}
	return writeCLIOutput(out, "close requested: %s\n", id)
}

// waitWindowGone confirms a dialog or window disappeared, which is stronger
// than observing that a close or Enter keystroke was merely sent. It also
// prevents restoring clipboard contents before an asynchronous paste is read.
func waitWindowGone(ctx context.Context, target *perfuncted.Window, timeout, poll time.Duration) error {
	if target == nil || target.ID().String() == "" || timeout <= 0 || poll <= 0 {
		return fmt.Errorf("window disappearance verification needs an ID and positive durations")
	}
	err := target.WithContext(ctx).WithTimeout(timeout).WaitClosed(perfuncted.WaitEvery(poll), perfuncted.WaitFailFast()) //nolint:contextcheck // The scoped handle binds ctx explicitly.
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("window %s remains open: %w", target.ID().String(), errors.Join(errWindowNotGone, err))
	}
	if err != nil {
		return fmt.Errorf("verify window %s disappeared: %w", target.ID().String(), err)
	}
	return nil
}

var errWindowNotGone = errors.New("window disappearance not verified")
