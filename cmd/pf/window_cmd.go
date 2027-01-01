package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/jsonutil"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type windowResolver func(context.Context, perfuncted.WindowBundle, string) (*perfuncted.Window, error)

type windowOutputFormat string

const (
	windowOutputPlain windowOutputFormat = "plain"
	windowOutputJSON  windowOutputFormat = "json"
)

func windowListMatch(active bool) window.Match {
	if active {
		return window.Match{Active: new(true)}
	}
	return window.Match{}
}

func requireWindowMatch(cmd *cobra.Command, args []string) error {
	if cmd.Flags().Changed("active") {
		return nil
	}
	return cobra.MinimumNArgs(1)(cmd, args)
}

func withActiveMatch(args []string, active bool) []string {
	if active {
		return append(args, "active")
	}
	return args
}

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

// Discovery fixes the selected identities. Focus, title and other fields can
// change before the refresh, so only print records that still match.
func collectWindowMatches(
	ctx context.Context,
	bundle perfuncted.WindowBundle,
	match window.Match,
	includeGeometry bool,
) ([]window.Info, error) {
	wins, err := bundle.WithContext(ctx).ListInfo(match, includeGeometry) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if err != nil || match == (window.Match{}) {
		return wins, err
	}
	return slices.DeleteFunc(wins, func(info window.Info) bool { return !match.Matches(info) }), nil
}

func readWindowMatch(ctx context.Context, target *perfuncted.Window, match window.Match) (window.Info, error) {
	info, err := target.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if err == nil && !match.Matches(info) {
		return window.Info{}, windowNotFoundError(match)
	}
	return info, err
}

func windowNotFoundError(match window.Match) error {
	return fmt.Errorf("window matching %q not found: %w", match.String(), window.ErrWindowNotFound)
}

func plainWindowField(value string) string {
	if strings.ContainsAny(value, "\t\r\n") {
		return strconv.Quote(value)
	}
	return value
}

func printWindowPlain(out io.Writer, w window.Info) error {
	id := w.StableID()
	if w.ID != 0 && w.Backend != "sway" {
		id = fmt.Sprintf("0x%x", w.ID)
	}
	return writeCLIOutput(out, "%s\t%s\tapp_id=%s\tpid=%d\tactive=%t\tminimized=%t\tmaximized=%t\tfullscreen=%t\n",
		plainWindowField(id), plainWindowField(w.Title), plainWindowField(w.AppID),
		w.PID, w.Active, w.Minimized, w.Maximized, w.Fullscreen)
}

func printWindowListPlain(out io.Writer, wins []window.Info) error {
	for _, w := range wins {
		if err := printWindowPlain(out, w); err != nil {
			return err
		}
	}
	return nil
}

type windowWaitFlags struct {
	until, poll, timeout string
	jsonOutput           bool
}

func (f *windowWaitFlags) bind(flags *pflag.FlagSet) {
	flags.BoolVar(&f.jsonOutput, "json", false, "write the matched window as one JSON object")
	flags.StringVar(&f.poll, "poll", "100ms", "poll interval")
	flags.StringVar(&f.timeout, "timeout", "5s", "timeout for the wait and its result output")
	flags.StringVar(&f.until, "until", "present", "wait until present or absent")
}

func (f windowWaitFlags) durations() (time.Duration, time.Duration, error) {
	if f.jsonOutput && f.until == "absent" {
		return 0, 0, fmt.Errorf("--json requires a present window")
	}
	if f.until != "present" && f.until != "absent" {
		return 0, 0, fmt.Errorf("--until must be present or absent")
	}
	poll, err := parseDuration(f.poll, 100*time.Millisecond)
	if err != nil {
		return 0, 0, err
	}
	timeout, err := parseDuration(f.timeout, 5*time.Second)
	return poll, timeout, err
}

// Scripts borrow their live session. The deadline covers result output and,
// for standalone waits, session startup.
func (f windowWaitFlags) run(ctx context.Context, out io.Writer, match window.Match, script *scriptRunner, open sessionOpener) error {
	poll, timeout, err := f.durations()
	if err != nil {
		return err
	}
	var pf *perfuncted.Session
	if script != nil {
		if startErr := script.prepareTimedSession(ctx, timeout); startErr != nil {
			return startErr
		}
		pf = script.pf
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if script == nil {
		pf, err = open(ctx)
		if err != nil {
			return err
		}
		defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	}
	waitSession := pf.WithTimeout(timeout)
	if f.until == "absent" {
		return waitForWindowCloseMatch(ctx, waitSession, match, poll)
	}
	w, err := waitForWindowMatch(ctx, waitSession.Windows(), match, poll)
	if err != nil {
		return err
	}
	out, closeOutput, err := cancellableOutput(ctx, out)
	if err != nil {
		return err
	}
	defer closeOutput()
	if err := writeWindowMatch(out, w, f.jsonOutput); err != nil {
		return errors.Join(err, contextutil.ErrorWithCause(ctx))
	}
	if script != nil && match.Active != nil && *match.Active {
		script.waitedActive = &w
	}
	return nil
}

func writeWindowMatch(out io.Writer, info window.Info, jsonOutput bool) error {
	if jsonOutput {
		return newCLIJSONEncoder(out).Encode(info)
	}
	return printWindowPlain(out, info)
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
	// The handle inherits the wait timeout. Keep the final refresh on its
	// normal query limit and within the remaining command deadline.
	return readWindowMatch(ctx, handle.WithTimeout(0), match)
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
// optional focus-verification transaction for all window selectors.
//
//nolint:gocyclo // Activation, selection, identity and focus observation are distinct fail-closed gates in one command.
func activateSelectedWindow(
	ctx context.Context,
	out io.Writer,
	selection string,
	openPF sessionOpener,
	cfg *cliConfig,
	find windowResolver,
	expectedSession string,
	exactID bool,
	verify bool,
	verifyTimeout, verifyPoll time.Duration,
) error {
	if verify && (verifyTimeout <= 0 || verifyPoll <= 0) {
		return fmt.Errorf("activation verification requires positive durations")
	}
	var discovery context.Context
	switch {
	case exactID && exactKWinWindowID(selection):
		discovery = contextutil.WithKWinWindowReadStartup(contextutil.WithWindowDiscoveryStartup(ctx))
	case exactID:
		discovery = windowIDDiscovery(ctx, selection)
	default:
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
	switch {
	case expectedSession != "":
		target, err = windows.WithContext(ctx).ActivateIDInSession(selection, expectedSession) //nolint:contextcheck // The scoped handle already binds the caller context.
	case backend == "*window.SwayManager":
		if verify && verifyTimeout == defaultActivationVerifyTimeout && (cfg == nil || !cfg.sync) {
			discovery = contextutil.WithSwayActivationObservation(discovery)
		}
		target, focused, err = windows.WithContext(discovery).ActivateID(selection) //nolint:contextcheck // The scoped handle already binds the caller context.
	case backend == "*window.KWinScriptManager":
		target, focused, err = windows.WithContext(ctx).ActivateID(selection) //nolint:contextcheck // The scoped handle already binds the caller context.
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
	selection = cmp.Or(selection, target.ID().String())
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
	state       window.Match
}

func windowStateActionFor(name string) windowStateAction {
	switch name {
	case "fullscreen":
		return windowStateAction{"Fullscreen a window", "fullscreen", (*perfuncted.Window).Fullscreen, window.Match{Fullscreen: new(true)}}
	case "unfullscreen":
		return windowStateAction{"Exit fullscreen for a window", "unfullscreen", (*perfuncted.Window).Unfullscreen, window.Match{}}
	case "minimize":
		return windowStateAction{"Minimize a window", "minimized", (*perfuncted.Window).Minimize, window.Match{Minimized: new(true)}}
	case "maximize":
		return windowStateAction{"Maximize a window", "maximized", (*perfuncted.Window).Maximize, window.Match{Maximized: new(true)}}
	case "restore":
		return windowStateAction{"Restore a window", "restored", (*perfuncted.Window).Restore, window.Match{}}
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
	var verification windowVerification
	cmd := &cobra.Command{
		Use:   name,
		Short: action.description,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := verification.validate(cmd); err != nil {
				return err
			}
			selection, resolve, err := canonicalWindowActionSelector(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if cmd.Flags().Changed("id") {
				if exactKWinWindowID(selection) {
					ctx = contextutil.WithKWinMutationIdentity(ctx)
				} else if (name == "fullscreen" || name == "unfullscreen") && exactSwayWindowID(selection) {
					ctx = windowIDDiscovery(ctx, selection)
				}
			}
			pf, err := openPF(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			target, err := resolve(ctx, pf.Windows(), selection)
			if err != nil {
				return err
			}
			if err := action.apply(target.WithContext(ctx)); err != nil {
				return err
			}
			if err := syncWindowCommand(ctx, cfg, pf); err != nil {
				return err
			}
			// A window manager may still be processing the request at the
			// first read. Recheck once at the activation cadence, keeping
			// explicit intervals and geometry confirmation unchanged.
			verification.early = !cmd.Flags().Changed("verify-poll")
			if err := verification.run(ctx, target, action.state.Matches); err != nil {
				return fmt.Errorf("verify %s of window %s: %w", name, target.ID().String(), err)
			}
			return writeCLIOutput(cmd.OutOrStdout(), "%s: %s\n", action.receipt, cmp.Or(selection, target.ID().String()))
		},
	}
	addCanonicalWindowActionFlags(cmd)
	// Missing state information can look like cleared flags. Only offer
	// verification for actions with a positive state to observe.
	if action.state != (window.Match{}) {
		cmd.Long = action.description + ". Use --verify to wait for the window manager to report the requested state."
		verification.addFlags(cmd, "state")
	}
	return cmd
}

const (
	defaultWindowStateVerifyTimeout = 2 * time.Second
	defaultWindowStateVerifyPoll    = 100 * time.Millisecond
)

type windowVerification struct {
	enabled       bool
	early         bool
	timeout, poll time.Duration
}

func (v *windowVerification) addFlags(cmd *cobra.Command, property string) {
	cmd.Flags().BoolVar(&v.enabled, "verify", false, "verify the window manager reports the requested "+property)
	cmd.Flags().DurationVar(&v.timeout, "verify-timeout", defaultWindowStateVerifyTimeout, "maximum time to verify the requested "+property+" (enables verification)")
	cmd.Flags().DurationVar(&v.poll, "verify-poll", defaultWindowStateVerifyPoll, "verification polling interval")
	_ = cmd.Flags().MarkHidden("verify-poll")
}

// Explicit timing opts into verification; don't silently ignore a conflict.
func resolveWindowVerification(cmd *cobra.Command, enabled bool) (bool, error) {
	flags := cmd.Flags()
	if !flags.Changed("verify-timeout") && !flags.Changed("verify-poll") {
		return enabled, nil
	}
	if flags.Changed("verify") && !enabled {
		return false, fmt.Errorf("verification timing conflicts with --verify=false")
	}
	return true, nil
}

func (v *windowVerification) validate(cmd *cobra.Command) error {
	enabled, err := resolveWindowVerification(cmd, v.enabled)
	if err != nil {
		return err
	}
	v.enabled = enabled
	if v.enabled && min(v.timeout, v.poll) <= 0 {
		return fmt.Errorf("window verification requires positive durations")
	}
	return nil
}

func (v windowVerification) run(ctx context.Context, target *perfuncted.Window, matches func(window.Info) bool) error {
	if !v.enabled {
		return nil
	}
	return v.wait(ctx, func(ctx context.Context) (bool, error) {
		info, err := target.WithContext(ctx).Info() //nolint:contextcheck // The scoped handle binds the verification deadline.
		return matches(info), err
	})
}

func (v windowVerification) wait(ctx context.Context, probe func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()
	ticker := time.NewTicker(v.poll)
	defer ticker.Stop()
	var early <-chan time.Time
	if v.early {
		early = time.After(defaultActivationVerifyPoll)
	}
	for {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		ok, err := probe(ctx)
		if err != nil {
			return errors.Join(contextutil.ErrorWithCause(ctx), err)
		}
		if ok {
			// A positive compositor observation does not authorize success
			// after the caller has canceled the verification request.
			if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
				return ctxErr
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return contextutil.ErrorWithCause(ctx)
		case <-early:
		case <-ticker.C:
		}
		early = nil
	}
}

func windowActiveTitleCmd(openPF sessionOpener) *cobra.Command {
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "active",
		Short: "Print the active window title or structured compositor identity",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if jsonOutput {
				return writeActiveWindowInfo(cmd.Context(), openPF, cmd.OutOrStdout())
			}
			return writeActiveWindowTitle(cmd.Context(), openPF, cmd.OutOrStdout())
		},
	}
	addJSONFlag(command, &jsonOutput)
	return command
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

func windowActivateCmd(openPF sessionOpener, cfg *cliConfig) *cobra.Command {
	var verifyTitle bool
	var expectedSession string
	var verifyTitleTimeout, verifyTitlePoll time.Duration
	activate := &cobra.Command{
		Use:   "activate",
		Args:  cobra.NoArgs,
		Short: "Bring a selected window to the foreground",
		RunE: func(cmd *cobra.Command, _ []string) error {
			selection, resolver, err := canonicalWindowActionSelector(cmd)
			if err != nil {
				return err
			}
			exactID := cmd.Flags().Changed("id")
			if cmd.Flags().Changed("expect-session") && (!exactID || expectedSession == "" || len(expectedSession) > 128) {
				return fmt.Errorf("--expect-session requires a nonempty session identifier and --id")
			}
			verifyTitle, err = resolveWindowVerification(cmd, verifyTitle)
			if err != nil {
				return err
			}
			return activateSelectedWindow(cmd.Context(), cmd.OutOrStdout(), selection, openPF, cfg, resolver, expectedSession, exactID, verifyTitle, verifyTitleTimeout, verifyTitlePoll)
		},
	}

	addCanonicalWindowActionFlags(activate)
	activate.Flags().StringVar(&expectedSession, "expect-session", "", "require the Sway SessionID from window list --json")
	activate.Flags().BoolVar(&verifyTitle, "verify", true, "verify actual window focus")
	activate.Flags().DurationVar(&verifyTitleTimeout, "verify-timeout", defaultActivationVerifyTimeout, "maximum time to verify focus (enables verification)")
	activate.Flags().DurationVar(&verifyTitlePoll, "verify-poll", defaultActivationVerifyPoll, "verification polling interval")
	_ = activate.Flags().MarkHidden("verify-poll")

	return activate
}

func windowCmdForOperation(openPF sessionOpener, cfg *cliConfig, name string) *cobra.Command {
	cmd := windowCommandGroup()
	switch name {
	case "active":
		cmd.AddCommand(windowActiveTitleCmd(openPF))
	case "activate":
		cmd.AddCommand(windowActivateCmd(openPF, cfg))
	default:
		cmd.AddCommand(windowStateCmd(openPF, cfg, name))
	}
	return cmd
}

func writeWindowInventory(ctx context.Context, openPF sessionOpener, out io.Writer, outputFormat string, active bool) error {
	format := strings.ToLower(outputFormat)
	// Reject unsupported output formats before session authorization.
	if format != string(windowOutputPlain) && format != string(windowOutputJSON) {
		return fmt.Errorf("unknown output format %q", outputFormat)
	}
	startup := contextutil.WithKWinWindowReadStartup(contextutil.WithSwayPeerStartup(ctx))
	pf, err := openPF(startup)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	return printWindowInventory(contextutil.WithKWinInventorySnapshot(ctx), pf.Windows(), out, active, format == string(windowOutputJSON))
}

func printWindowInventory(ctx context.Context, bundle perfuncted.WindowBundle, out io.Writer, active, asJSON bool) error {
	wins, err := collectWindowMatches(ctx, bundle, windowListMatch(active), asJSON)
	if err != nil {
		return err
	}
	if !asJSON {
		return printWindowListPlain(out, wins)
	}
	if wins == nil {
		wins = []window.Info{}
	}
	return newCLIJSONEncoder(out).Encode(wins)
}

func findAndWriteWindows(ctx context.Context, open sessionOpener, out io.Writer, args []string, one, jsonOutput bool) error {
	match, err := parseWindowMatchArgs(args)
	if err != nil {
		return err
	}
	if swayWaylandEnvironment() {
		ctx = contextutil.WithSwayPeerStartup(ctx)
	} else if os.Getenv("WAYLAND_DISPLAY") != "" && strings.EqualFold(os.Getenv("XDG_CURRENT_DESKTOP"), "KDE") {
		ctx = contextutil.WithKWinWindowReadStartup(ctx)
	}
	pf, err := open(ctx)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Session cleanup must complete after caller cancellation.
	return writeWindowFind(ctx, pf.Windows(), out, match, one, jsonOutput)
}

func writeWindowFind(ctx context.Context, bundle perfuncted.WindowBundle, out io.Writer, match window.Match, one, jsonOutput bool) error {
	if one {
		target, err := bundle.WithContext(ctx).Find(match) //nolint:contextcheck // The scoped handle already binds the caller context.
		if err != nil {
			return err
		}
		info, err := readWindowMatch(ctx, target, match)
		if err != nil {
			return err
		}
		return writeWindowMatch(out, info, jsonOutput)
	}
	wins, err := collectWindowMatches(ctx, bundle, match, true)
	if err != nil {
		return err
	}
	if len(wins) == 0 {
		return windowNotFoundError(match)
	}
	if jsonOutput {
		return newCLIJSONEncoder(out).Encode(wins)
	}
	return printWindowListPlain(out, wins)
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

	activate := windowActivateCmd(openPF, cfg)

	var mvX, mvY int
	var moveVerification windowVerification
	move := &cobra.Command{
		Use:   "move",
		Short: "Request a window move to absolute screen coordinates",
		Long:  "Request a window move. With --verify, two consecutive compositor reads must report the exact frame position. An omitted axis must be readable as an exact integer coordinate before moving.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := moveVerification.validate(cmd); err != nil {
				return err
			}
			keepX, keepY := !cmd.Flags().Changed("x"), !cmd.Flags().Changed("y")
			if keepX && keepY {
				return errors.New("window move requires --x or --y")
			}
			selection, resolve, err := canonicalWindowActionSelector(cmd)
			if err != nil {
				return err
			}
			return moveSelectedWindow(cmd.Context(), cmd.OutOrStdout(), selection, resolve, openPF, cfg, mvX, mvY, keepX, keepY, moveVerification)
		},
	}
	move.Flags().Var((*decimalGeometryValue)(&mvX), "x", "decimal x coordinate; omit to keep current x")
	move.Flags().Var((*decimalGeometryValue)(&mvY), "y", "decimal y coordinate; omit to keep current y")
	moveVerification.addFlags(move, "position")
	addCanonicalWindowActionFlags(move)

	var rsW, rsH int
	var resizeVerification windowVerification
	resize := &cobra.Command{
		Use:   "resize",
		Short: "Request a new window size",
		Long:  "Request a new window size. With --verify, two consecutive compositor reads must report the exact frame size. Window constraints can change the size the compositor applies.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := resizeVerification.validate(cmd); err != nil {
				return err
			}
			selection, resolve, err := canonicalWindowActionSelector(cmd)
			if err != nil {
				return err
			}
			return resizeSelectedWindow(cmd.Context(), cmd.OutOrStdout(), selection, resolve, openPF, cfg, rsW, rsH, resizeVerification)
		},
	}
	resize.Flags().Var((*decimalGeometryValue)(&rsW), "w", "decimal width in pixels")
	resize.Flags().Var((*decimalGeometryValue)(&rsH), "h", "decimal height in pixels")
	resizeVerification.addFlags(resize, "size")
	_ = resize.MarkFlagRequired("w")
	_ = resize.MarkFlagRequired("h")
	addCanonicalWindowActionFlags(resize)

	var listOutputFlagJSON bool

	list := &cobra.Command{
		Use:   "list",
		Short: "List windows",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeWindowInventory(cmd.Context(), openPF, cmd.OutOrStdout(), string(cliOutputMode(listOutputFlagJSON)), cmd.Flags().Changed("active"))
		},
	}
	addActiveWindowFlag(list.Flags(), nil)
	addJSONFlag(list, &listOutputFlagJSON)

	cmd.AddCommand(list, activate, windowActiveTitleCmd(openPF), move, resize,
		windowStateCmd(openPF, cfg, "fullscreen"), windowStateCmd(openPF, cfg, "unfullscreen"))
	cmd.AddCommand(kdeWindowExtraCommands(openPF)...)

	var findOne, findJSON bool
	const matchHelp = `

Supply one or more selectors. A window must match all of them.
Use title=TEXT for an exact title or title~=TEXT for a substring.
Both ignore case. Quote the whole selector when it contains spaces.
You can also use app_id=NAME, class=NAME, pid=PID, id=ID, visible-only
or a state such as minimized=false. Use visibility=visible or visibility=hidden
to require that the window backend reports that state.`
	find := &cobra.Command{
		Use:   "find [--active] [match-spec ...]",
		Short: "Find matching windows, or require exactly one with --one",
		Long:  "Find matching windows, or require exactly one with --one." + matchHelp,
		Example: `  pf window find 'title=Project Notes' --one --json
  pf window find title~=Project visible-only`,
		Args: requireWindowMatch,
		RunE: func(cmd *cobra.Command, args []string) error {
			return findAndWriteWindows(cmd.Context(), openPF, cmd.OutOrStdout(), withActiveMatch(args, cmd.Flags().Changed("active")), findOne, findJSON)
		},
	}
	find.Flags().BoolVar(&findOne, "one", false, "require exactly one match; in JSON mode emit one window object")
	addActiveWindowFlag(find.Flags(), nil)
	addJSONFlag(find, &findJSON)

	var waitFlags windowWaitFlags
	waitFor := &cobra.Command{
		Use:   "wait [--active] [match-spec ...]",
		Short: "Wait for a window to appear or all matches to disappear",
		Long:  "Wait for exactly one match, or use --until absent to wait for no matches. With --active --json, pass the matched identity to --expect-active without a second lookup. Focus can still change after verification." + matchHelp,
		Example: `  pf window wait title~=Project --active --json
  pf window wait title=Loading --until absent`,
		Args: requireWindowMatch,
		RunE: func(cmd *cobra.Command, args []string) error {
			match, err := parseWindowMatchArgs(withActiveMatch(args, cmd.Flags().Changed("active")))
			if err != nil {
				return err
			}
			return waitFlags.run(cmd.Context(), cmd.OutOrStdout(), match, nil, openPF)
		},
	}
	addActiveWindowFlag(waitFor.Flags(), nil)
	waitFlags.bind(waitFor.Flags())

	var geometryJSON bool
	getGeom := &cobra.Command{
		Use:   "geometry",
		Short: "Print reported window geometry",
		Long:  "Plain output is x0,y0,x1,y1; JSON uses x,y,w,h in compositor-reported coordinates.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			selection, resolve, err := canonicalWindowActionSelector(cmd)
			if err != nil {
				return err
			}
			var id, title string
			if cmd.Flags().Changed("id") {
				id = selection
			} else {
				title = selection
			}
			return writeWindowGeometry(cmd.Context(), openPF, cmd.OutOrStdout(), title, id, cliOutputMode(geometryJSON), resolve)
		},
	}
	addCanonicalWindowActionFlags(getGeom)
	addJSONFlag(getGeom, &geometryJSON)

	isVisible := &cobra.Command{
		Use:   "exists",
		Short: "Return whether the selector identifies one discoverable window",
		Long:  "Checks window discovery, not whether pixels are unobstructed, on screen, or unminimized. Multiple matching windows return an ambiguity error.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			selection, resolve, err := canonicalWindowActionSelector(cmd)
			if err != nil {
				return err
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			_, err = resolve(cmd.Context(), pf.Windows(), selection)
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

	addCanonicalWindowActionFlags(isVisible)

	var watchOutputFlagJSON bool
	watch := &cobra.Command{
		Use:   "watch",
		Short: "Stream window list changes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (retErr error) {
			mode := cliOutputMode(watchOutputFlagJSON)
			ctx := cmd.Context()
			out, closeOutput, err := cancellableOutput(ctx, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			defer closeOutput()
			ctx, stopReader, err := watchStreamReader(ctx, out)
			if err != nil {
				return err
			}
			defer stopReader(&retErr)
			pf, err := openPF(ctx)
			if err != nil {
				return watchError(ctx, err)
			}
			defer pf.Close()
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			filter := windowListMatch(cmd.Flags().Changed("active"))
			var last []window.Info
			enc := newCLIJSONEncoder(out)
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-ticker.C:
				}
				wins, err := collectWindowMatches(ctx, pf.Windows(), filter, true)
				if errors.Is(err, window.ErrWindowNotFound) {
					// A window closed between discovery and refresh. Keep
					// the last complete snapshot until the next sample.
					continue
				}
				if err != nil {
					return watchError(ctx, err)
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
				if err := printWindowListPlain(out, wins); err != nil {
					return err
				}
			}
		},
	}
	addActiveWindowFlag(watch.Flags(), nil)
	addJSONFlag(watch, &watchOutputFlagJSON)

	var verifyClose bool
	var verifyCloseTimeout, verifyClosePoll time.Duration
	cmd.AddCommand(find, waitFor, watch, getGeom, isVisible)

	closeWin := &cobra.Command{
		Use:   "close",
		Args:  cobra.NoArgs,
		Short: "Ask the selected window to close. Use --verify to wait for it to disappear",
		RunE: func(cmd *cobra.Command, _ []string) error {
			selection, resolver, err := canonicalWindowActionSelector(cmd)
			if err != nil {
				return err
			}
			verifyClose, err = resolveWindowVerification(cmd, verifyClose)
			if err != nil {
				return err
			}
			if verifyClose && (verifyCloseTimeout <= 0 || verifyClosePoll <= 0) {
				return fmt.Errorf("close verification requires positive durations")
			}
			if cmd.Flags().Changed("id") {
				return closeWindowByID(cmd.Context(), cmd.OutOrStdout(), selection, openPF, cfg, verifyClose, verifyCloseTimeout, verifyClosePoll)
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
			selection = cmp.Or(selection, target.ID().String())
			if verifyClose {
				if err := waitWindowGone(cmd.Context(), target, verifyCloseTimeout, verifyClosePoll); err != nil {
					return err
				}
				return writeCLIOutput(cmd.OutOrStdout(), "close verified: %s\n", selection)
			}
			return writeCLIOutput(cmd.OutOrStdout(), "close requested: %s\n", selection)
		},
	}

	addCanonicalWindowActionFlags(closeWin)
	closeWin.Flags().BoolVar(&verifyClose, "verify", false, "verify target window disappears")
	closeWin.Flags().DurationVar(&verifyCloseTimeout, "verify-timeout", defaultCloseVerifyTimeout, "maximum time to verify disappearance (enables verification)")
	closeWin.Flags().DurationVar(&verifyClosePoll, "verify-poll", defaultCloseVerifyPoll, "verification polling interval")
	_ = closeWin.Flags().MarkHidden("verify-poll")

	cmd.AddCommand(closeWin, windowStateCmd(openPF, cfg, "minimize"), windowStateCmd(openPF, cfg, "maximize"), windowStateCmd(openPF, cfg, "restore"))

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

func runHostKWinWindow(ctx context.Context, out io.Writer, action, id string, jsonOutput bool) (bool, error) {
	ctx = contextutil.Default(ctx)
	policy := perfuncted.DefaultTimeoutPolicy
	open := window.OpenKWinGeometryRuntimeContext
	if action == "close" {
		ctx = contextutil.WithKWinMutationIdentity(contextutil.WithWindowDiscoveryStartup(ctx))
		open = window.OpenRuntimeContext
	}
	startup, cancel := context.WithTimeout(ctx, policy.Startup)
	backend, err := open(startup, env.Current())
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
	if action == "close" {
		return true, requestHostKWinClose(query, out, id, kwin)
	}
	var emit func() error
	if jsonOutput {
		var info window.Info
		info, err = kwin.GeometryInfoByID(query, id)
		emit = func() error { return encodeWindowGeometry(out, info) }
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
func writeWindowGeometry(ctx context.Context, openPF sessionOpener, out io.Writer, title, id string, mode outputMode, resolve windowResolver) error {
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
	var target *perfuncted.Window
	if id == "" {
		target, err = resolve(lookup, windows, title)
	} else {
		target, err = resolveWindowID(lookup, windows, id, true)
	}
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
	switch mode {
	case outputModeJSON:
		return encodeWindowGeometry(out, info)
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

func encodeWindowGeometry(out io.Writer, info window.Info) error {
	var inline [384]byte
	line := strconv.AppendInt(append(inline[:0], `{"geometry":{"h":`...), int64(info.H), 10)
	line = strconv.AppendInt(append(line, `,"w":`...), int64(info.W), 10)
	line = strconv.AppendInt(append(line, `,"x":`...), int64(info.X), 10)
	line = strconv.AppendInt(append(line, `,"y":`...), int64(info.Y), 10)
	line = jsonutil.AppendString(append(line, `},"title":`...), info.Title)
	line = appendWindowGeometry(append(line, `,"frameGeometry":`...), info.FrameGeometry)
	line = appendWindowGeometry(append(line, `,"clientGeometry":`...), info.ClientGeometry)
	if info.CoordinateUnits != "" {
		line = jsonutil.AppendString(append(line, `,"coordinateUnits":`...), info.CoordinateUnits)
	}
	_, err := (completeCLIWriter{out}).Write(append(line, '}', '\n'))
	return err
}

func appendWindowGeometry(dst []byte, bounds window.Geometry) []byte {
	if !bounds.Available() {
		return append(dst, "null"...)
	}
	dst = strconv.AppendFloat(append(dst, `{"x":`...), bounds.X, 'g', -1, 64)
	dst = strconv.AppendFloat(append(dst, `,"y":`...), bounds.Y, 'g', -1, 64)
	dst = strconv.AppendFloat(append(dst, `,"w":`...), bounds.W, 'g', -1, 64)
	dst = strconv.AppendFloat(append(dst, `,"h":`...), bounds.H, 'g', -1, 64)
	return append(dst, '}')
}

//nolint:gocyclo // Close verification has backend-specific admission and completion branches that share cleanup.
func closeWindowByID(ctx context.Context, out io.Writer, id string, openPF sessionOpener, cfg *cliConfig, verify bool, verifyTimeout, verifyPoll time.Duration) error {
	discovery := windowIDDiscovery(ctx, id)
	if contextutil.KWinWindowCommandStartup(discovery) {
		discovery = contextutil.WithKWinWindowReadStartup(discovery)
	}
	pf, err := openPF(discovery)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	var target *perfuncted.Window
	var closed bool
	var observationDeadline time.Time
	if verify && verifyTimeout == defaultCloseVerifyTimeout && verifyPoll == defaultCloseVerifyPoll && (cfg == nil || !cfg.sync) {
		switch pf.Capability(perfuncted.CapabilityWindows).Backend {
		case "*window.SwayManager":
			observationDeadline = time.Now().Add(verifyTimeout)
			discovery = contextutil.WithSwayCloseVerificationDeadline(discovery, observationDeadline)
		case "*window.KWinScriptManager":
			discovery = contextutil.WithKWinCloseVerificationStart(discovery, func() time.Time {
				observationDeadline = time.Now().Add(verifyTimeout)
				return observationDeadline
			})
		}
		target, closed, err = pf.Windows().WithContext(discovery).CloseIDObserved(id) //nolint:contextcheck // The scoped handle already binds the caller context.
	} else {
		target, err = pf.Windows().WithContext(discovery).CloseID(id) //nolint:contextcheck // The scoped handle already binds the caller context.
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
			if !observationDeadline.IsZero() {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, observationDeadline)
				defer cancel()
			}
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

func resolveUniqueWindowID(ctx context.Context, bundle perfuncted.WindowBundle, id string) (*perfuncted.Window, error) {
	return resolveWindowID(ctx, bundle, id, true)
}

func resizeSelectedWindow(ctx context.Context, out io.Writer, selection string, resolve windowResolver, openPF sessionOpener, cfg *cliConfig, width, height int, verification windowVerification) error {
	pf, err := openPF(ctx)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Session cleanup must complete after caller cancellation.
	if contextutil.X11GeometryChange(ctx) {
		var release func()
		ctx, release = contextutil.WithSerialOperationDeadlines(ctx)
		defer release()
	}
	target, err := resolve(ctx, pf.Windows(), selection)
	if err != nil {
		return err
	}
	if err := target.WithContext(ctx).Resize(width, height); err != nil { //nolint:contextcheck // WithContext(ctx) binds the caller context to this window.
		return err
	}
	if err := syncWindowCommand(ctx, cfg, pf); err != nil {
		return err
	}
	return confirmWindowGeometry(ctx, out, target, selection, "resize", width, height, verification)
}

func moveSelectedWindow(ctx context.Context, out io.Writer, selection string, resolve windowResolver, openPF sessionOpener, cfg *cliConfig, x, y int, keepX, keepY bool, verification windowVerification) error {
	pf, err := openPF(ctx)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Session cleanup must complete after caller cancellation.
	if contextutil.X11GeometryChange(ctx) {
		var release func()
		ctx, release = contextutil.WithSerialOperationDeadlines(ctx)
		defer release()
	}
	target, err := resolve(ctx, pf.Windows(), selection)
	if err != nil {
		return err
	}
	target = target.WithContext(ctx)
	x, y, err = resolveOmittedWindowCoordinates(ctx, target, x, y, keepX, keepY)
	if err != nil {
		return err
	}
	if err := target.Move(x, y); err != nil { //nolint:contextcheck // The window handle was scoped with WithContext(ctx) above.
		return err
	}
	if err := syncWindowCommand(ctx, cfg, pf); err != nil {
		return err
	}
	return confirmWindowGeometry(ctx, out, target, selection, "move", x, y, verification)
}

// An omitted coordinate must be observed exactly regardless of whether the
// caller asks to verify the resulting move.
func resolveOmittedWindowCoordinates(ctx context.Context, target *perfuncted.Window, x, y int, keepX, keepY bool) (int, int, error) {
	if !keepX && !keepY {
		return x, y, nil
	}
	info, err := target.WithContext(ctx).Info() //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return 0, 0, err
	}
	frameX, frameY, exactX, exactY := info.ExactFramePosition()
	if keepX && !exactX || keepY && !exactY {
		return 0, 0, fmt.Errorf("move of window %s: current frame position on the omitted axis is unavailable; specify both --x and --y", target.ID().String())
	}
	if keepX {
		x = frameX
	}
	if keepY {
		y = frameY
	}
	return x, y, nil
}

func confirmWindowGeometry(ctx context.Context, out io.Writer, target *perfuncted.Window, selection, action string, a, b int, verification windowVerification) error {
	var previousMatch bool
	err := verification.run(ctx, target, func(info window.Info) bool {
		x, y, exactX, exactY := info.ExactFramePosition()
		matches := exactX && exactY && x == a && y == b
		if action == "resize" {
			matches = info.MatchesFrameSize(a, b)
		}
		// A compositor can briefly report the requested frame before the
		// client applies size constraints, such as terminal cell increments.
		confirmed := previousMatch && matches
		previousMatch = matches
		return confirmed
	})
	if err != nil {
		return fmt.Errorf("verify %s of window %s to (%d, %d): %w", action, target.ID().String(), a, b, err)
	}
	return writeWindowChange(out, action, cmp.Or(selection, target.ID().String()), a, b, verification.enabled)
}

func exactHostX11Geometry(args []string) (int, int, bool) {
	if len(args) != 8 || !plainX11Environment() {
		return 0, 0, false
	}
	a, b, ok := exactWindowMove(args)
	if !ok {
		a, b, ok = exactWindowResize(args)
	}
	if !ok {
		return 0, 0, false
	}
	cfg := cliEnvironmentConfig()
	return a, b, !cfg.traceActions && cfg.traceDelay == 0
}

// runHostX11Geometry owns a private backend for one command. Each phase
// has its normal budget. Only the original display is needed to open X11.
func runHostX11Geometry(ctx context.Context, out io.Writer, action, id string, a, b int) (bool, error) {
	rt := env.CurrentDisplay()
	if rt.Display() == "" || rt.Get("WAYLAND_DISPLAY") != "" || rt.Get("WAYLAND_SOCKET") != "" {
		return false, nil
	}
	serial, release := contextutil.WithSerialOperationDeadlines(contextutil.WithX11GeometryChange(ctx))
	defer release()
	startup, op, capped := startDisplaySetup(serial, perfuncted.DefaultTimeoutPolicy.Startup, true)
	backend, err := window.OpenRuntimeContext(startup, rt)
	if backend != nil {
		defer backend.Close()
	}
	op.Finish(nil)
	if openErr := displayOpenError(ctx, startup, capped, perfuncted.CapabilityWindows, err); openErr != nil {
		return true, openErr
	}
	x11, ok := backend.(*window.X11Backend)
	if !ok {
		return false, nil
	}
	gate := x11CommandGate{backend: x11}
	if err := gate.changeGeometry(serial, action, id, a, b); err != nil {
		return true, err
	}
	return true, writeWindowChange(out, action, id, a, b, false)
}

// The backend is open for this entire synchronous operation. Its ordinary
// target handle revalidates the identity immediately before mutation.
type x11CommandGate struct{ backend *window.X11Backend }

func (g x11CommandGate) changeGeometry(ctx context.Context, action, id string, a, b int) error {
	owner := sessionwindow.New(g, g.backend)
	if err := owner.CheckAvailable("discover"); err != nil {
		return err
	}
	timeout := perfuncted.DefaultTimeoutPolicy.Medium
	query, op, _ := contextutil.StartSerialOperationDeadline(ctx, timeout)
	info, err := g.backend.IdentityByID(query, id)
	if queryErr := query.Err(); queryErr != nil {
		err = queryErr
	}
	op.Finish(&err)
	if errors.Is(err, window.ErrWindowNotFound) {
		return fmt.Errorf("window id %q: %w", id, perfuncted.ErrWindowNotFound)
	}
	if err != nil {
		return g.OperationError("discover", err)
	}
	target := owner.Target(info)
	apply, op, _ := contextutil.StartSerialOperationDeadline(ctx, timeout)
	if err = contextutil.ErrorWithCause(apply); err == nil {
		if action == "resize" {
			err = target.Resize(apply, a, b)
		} else {
			err = target.Move(apply, a, b)
		}
	}
	op.Finish(&err)
	return err
}

func (g x11CommandGate) CheckBackend(operation string, backend any) error {
	if backend != g.backend || !slices.Contains(g.backend.SupportedOperations(), operation) {
		return &perfuncted.CapabilityError{Capability: perfuncted.CapabilityWindows, Operation: operation, Err: perfuncted.ErrUnsupported}
	}
	return nil
}

func (x11CommandGate) EnsureOpen() error { return nil }

// The query and the mutation already carry independent deadlines.
func (x11CommandGate) BackendContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return ctx, func() {}
}

func (x11CommandGate) OperationError(action string, err error) error {
	return hostWindowOperationError(action, err)
}

func hostWindowOperationError(action string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, window.ErrInvalidArgument) {
		err = errors.Join(perfuncted.ErrInvalidArgument, err)
	}
	if errors.Is(err, window.ErrNotSupported) {
		err = errors.Join(perfuncted.ErrUnsupported, err)
	}
	return &perfuncted.OperationError{Capability: perfuncted.CapabilityWindows, Operation: action, Err: err}
}

// requestHostKWinClose handles an explicit, request-only CLI close. Verified
// closes keep the session and handle alive for the removal observation.
func requestHostKWinClose(ctx context.Context, out io.Writer, id string, kwin *window.KWinScriptManager) error {
	if !slices.Contains(kwin.SupportedOperations(), "close") {
		return &perfuncted.CapabilityError{Capability: perfuncted.CapabilityWindows, Operation: "close", Err: perfuncted.ErrUnsupported}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := kwin.RequestCloseByID(ctx, id)
	if cause := contextutil.ErrorWithCause(ctx); cause != nil {
		return cause
	}
	if errors.Is(err, window.ErrWindowNotFound) {
		err = fmt.Errorf("window id %q: %w", id, err)
	}
	if err != nil {
		return hostWindowOperationError("close", err)
	}
	return writeCLIOutput(out, "close requested: %s\n", id)
}

func writeWindowChange(out io.Writer, action, id string, a, b int, verified bool) error {
	var buf [80]byte
	separator := byte(',')
	if action == "resize" {
		separator = 'x'
	}
	status := " requested: "
	if verified {
		status = " verified: "
	}
	line := strconv.AppendQuote(append(append(buf[:0], action...), status...), id)
	return writeCLIPair(out, append(line, " to "...), a, separator, b)
}
