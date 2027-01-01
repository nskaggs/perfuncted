package main

import (
	"context"
	"errors"
	"fmt"
	"image"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	sessionruntime "github.com/nskaggs/perfuncted/v2/internal/runtime"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
)

type launchedWindowProcess struct {
	pid   int
	group *sessionruntime.Group
	done  <-chan error
}

type windowProcessStarter func(context.Context, []string, []string) (launchedWindowProcess, error)

// The CLI launches an independent application, not a Session-owned process.
// Closing the short-lived discovery session must not stop the application.
func startWindowProcess(ctx context.Context, args, environment []string) (launchedWindowProcess, error) {
	if err := ctx.Err(); err != nil {
		return launchedWindowProcess{}, err
	}
	child := exec.Command(args[0], args[1:]...) //nolint:gosec // The caller explicitly supplies the executable and arguments.
	child.Env = slices.DeleteFunc(slices.Clone(environment), func(entry string) bool {
		return strings.HasPrefix(entry, "WAYLAND_SOCKET=")
	})
	// No inherited terminal or pipes: an application may outlive this CLI.
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		return launchedWindowProcess{}, err
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	group := sessionruntime.NewGroup(child, child.Process.Pid)
	return launchedWindowProcess{pid: child.Process.Pid, group: &group, done: done}, nil
}

type windowLaunchOptions struct {
	match      window.Match
	timeout    time.Duration
	position   bool
	size       bool
	activate   bool
	reuse      bool
	x, y, w, h int
	grid       image.Point
}

type windowLaunchResult struct {
	ID     string      `json:"id"`
	Window window.Info `json:"window"`
	Reused bool        `json:"reused,omitempty"`
	target *perfuncted.Window
}

func windowLaunchCmd(openPF sessionOpener, cfg *cliConfig, start windowProcessStarter) *cobra.Command {
	return windowLaunchCommand(cfg, func(cmd *cobra.Command, args []string, opts windowLaunchOptions, asJSON bool) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), opts.timeout)
		defer cancel()
		session, err := openPF(ctx)
		if err != nil {
			return err
		}
		result, err := launchWindow(ctx, session, args, opts, start)
		return finishWindowLaunch(ctx, cmd, result, errors.Join(err, session.Close()), asJSON)
	})
}

func windowLaunchCommand(cfg *cliConfig, run func(*cobra.Command, []string, windowLaunchOptions, bool) error) *cobra.Command {
	var opts windowLaunchOptions
	var matchSpec string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "launch [flags] -- PROGRAM [ARGS...]",
		Short: "Launch an application or reuse a matching window and print its ID",
		Long: "Launch an application on the current desktop and wait for exactly one new matching window. " +
			"IDs starting with wlr- expire when the launch session closes. In later commands, use --window with a unique title. " +
			"By default existing window IDs are excluded, including windows whose titles change. " +
			"With --reuse, focus the sole existing --match instead of running PROGRAM or passing its arguments. " +
			"Multiple matches fail. If none match, launch and focus a new window. Geometry applies in either case. " +
			"By default, match the launched process ID. If the compositor omits it, match the executable name against the application ID or class. " +
			"After a successful launcher exit, use the executable name only if the process group is already gone. Otherwise require a PID in that group and stop if the group disappears. " +
			"If a splash belonging to the original launcher closes during confirmation, wait only for that process. " +
			"Use --match to override automatic selection for wrappers or applications with different window identities. " +
			"Pass one match expression, with quotes inside the expression around selector values that contain spaces or commas. " +
			"The candidate must remain the only new match for a short observation interval. " +
			"Do not concurrently open another window matching that selector; observed uniqueness cannot prove which launch created a window or guarantee that no later window appears. " +
			"For apps with splash screens, use a selector specific to the intended window. " +
			"Requested geometry and focus are checked before returning the ID. " +
			"Sizes must match exactly unless an X11 window reports resize increments. In that case the size may round down to the nearest increment. Use --json to see the actual size. " +
			"The application may already be running after any post-launch error; inspect existing windows before retrying. " +
			"Executables are resolved using the invoking environment's PATH. Child standard streams are detached. An ephemeral --nested session is not supported.",
		Example: "  pf launch --x 100 --y 50 --w 1600 --h 900 -- dolphin --new-window\n" +
			"  pf launch --reuse --match app_id=foot -- foot\n" +
			`  pf launch --match 'title~="Project Notes"' -- featherpad "Project Notes.txt"`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cfg != nil && cfg.nested {
				return fmt.Errorf("launch requires a persistent desktop; --nested is not supported")
			}
			flags := cmd.Flags()
			if flags.Changed("x") != flags.Changed("y") || flags.Changed("w") != flags.Changed("h") {
				return fmt.Errorf("launch requires both --x and --y, or both --w and --h, for each requested geometry change")
			}
			opts.position, opts.size = flags.Changed("x"), flags.Changed("w")
			if opts.reuse && flags.Changed("activate") && !opts.activate {
				return fmt.Errorf("launch: --reuse requires activation and conflicts with --activate=false")
			}
			if flags.Changed("match") && strings.TrimSpace(matchSpec) == "" {
				return fmt.Errorf("launch: --match must not be empty")
			}
			if err := opts.validate(matchSpec, args[0]); err != nil {
				return err
			}
			return run(cmd, args, opts, asJSON)
		},
	}
	f := cmd.Flags()
	f.StringVar(&matchSpec, "match", "", "override automatic window selection, e.g. class=org.kde.dolphin")
	f.DurationVar(&opts.timeout, "timeout", 15*time.Second, "deadline for launch, new window discovery and verification")
	decimalIntVar(f, &opts.x, "x", 0, "window x coordinate (requires --y)")
	decimalIntVar(f, &opts.y, "y", 0, "window y coordinate (requires --x)")
	decimalIntVar(f, &opts.w, "w", 0, "window width (requires --h)")
	decimalIntVar(f, &opts.h, "h", 0, "window height (requires --w)")
	f.BoolVar(&opts.activate, "activate", false, "focus the window after positioning")
	f.BoolVar(&opts.reuse, "reuse", false, "focus one existing --match or launch and focus if absent")
	f.BoolVar(&asJSON, "json", false, "return the window ID and observed metadata as JSON")
	return cmd
}

func (s *scriptRunner) launchWindowCmd() *cobra.Command {
	return windowLaunchCommand(nil, func(cmd *cobra.Command, args []string, opts windowLaunchOptions, asJSON bool) error {
		if s.externalLifecycle {
			return errors.New("launch cannot be used with --workflow-id because the application outlives the script")
		}
		if s.checkOnly {
			s.checkedSelection = true
			return nil
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), opts.timeout)
		defer cancel()
		session, err := s.session(ctx)
		if err != nil {
			return err
		}
		result, err := launchWindow(ctx, session, args, opts, startWindowProcess)
		if finishErr := finishWindowLaunch(ctx, cmd, result, err, asJSON); finishErr != nil {
			return finishErr
		}
		s.selectedWindow = result.target
		s.pendingActivation = nil
		if opts.activate {
			s.pendingActivation = result.target
		}
		return nil
	})
}

// A nonzero status after starting an application does not authorize replay.
// Preserve the known window ID even when cleanup, cancellation or output fails.
func finishWindowLaunch(ctx context.Context, cmd *cobra.Command, result windowLaunchResult, err error, asJSON bool) error {
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		if asJSON {
			err = newCLIJSONEncoder(cmd.OutOrStdout()).Encode(result)
		} else {
			err = writeCLIMessage(cmd.OutOrStdout(), result.ID)
		}
	}
	if err != nil && result.ID != "" {
		if result.Reused {
			return fmt.Errorf("launch: reused window %s: %w", result.ID, err)
		}
		return fmt.Errorf("launch: application was started; window %s: %w", result.ID, err)
	}
	return err
}

func (opts *windowLaunchOptions) validate(matchSpec, executable string) error {
	opts.match = window.Match{}
	if matchSpec != "" {
		match, err := window.ParseMatchSpec(matchSpec)
		if err != nil {
			return fmt.Errorf("launch: invalid --match expression: %w", err)
		}
		if !hasLaunchIdentitySelector(match) {
			return fmt.Errorf("launch: --match requires an application ID, class, title or positive PID")
		}
		opts.match = match
	}
	if opts.reuse {
		if matchSpec == "" {
			return fmt.Errorf("launch: --reuse requires --match")
		}
		opts.activate = true
	}
	if opts.position {
		if positionErr := window.ValidatePosition(opts.x, opts.y); positionErr != nil {
			return positionErr
		}
	}
	if opts.size {
		if sizeErr := window.ValidateSize(opts.w, opts.h); sizeErr != nil {
			return sizeErr
		}
	}
	if opts.timeout <= 0 {
		return fmt.Errorf("launch timeout must be positive")
	}
	if strings.TrimSpace(executable) == "" {
		return fmt.Errorf("launch requires a nonempty executable")
	}
	return nil
}

func validateLaunchSession(session *perfuncted.Session, opts windowLaunchOptions) error {
	if session.Target().Kind() == perfuncted.TargetNested || session.Target().Kind() == perfuncted.TargetHeadless {
		return fmt.Errorf("launch requires a desktop that outlives the command")
	}
	capability := session.Capability(perfuncted.CapabilityWindows)
	for _, operation := range []struct {
		name string
		want bool
	}{{"discover", true}, {"info", true}, {"resize", opts.size}, {"move", opts.position}, {"activate", opts.activate}} {
		if operation.want && !capability.Supports(operation.name) {
			return fmt.Errorf("launch: backend %s does not advertise %s: %w", capability.Backend, operation.name, perfuncted.ErrUnsupported)
		}
	}
	return nil
}

func launchWindow(ctx context.Context, session *perfuncted.Session, args []string, opts windowLaunchOptions, start windowProcessStarter) (windowLaunchResult, error) {
	var result windowLaunchResult
	if err := validateLaunchSession(session, opts); err != nil {
		return result, err
	}
	// Snapshot all IDs, not merely matching windows: an old window might
	// change title or another property after launch.
	windows := session.Windows().WithContext(ctx)
	existing, err := windows.WithContext(ctx).List() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if err != nil {
		return result, err
	}
	before, reuse, err := launchSnapshot(existing, opts)
	if err != nil {
		return result, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return result, ctxErr
	}
	if reuse != nil {
		return reuseLaunchWindow(ctx, reuse, opts)
	}
	process, err := start(ctx, args, session.Env())
	if err != nil {
		return result, fmt.Errorf("launch: start %q: %w", args[0], err)
	}
	selection := launchSelection{match: opts.match, executable: filepath.Base(args[0]), pid: process.pid, group: process.group}
	target, err := waitForNewLaunchWindow(ctx, windows, &selection, before, &process.done)
	if err != nil {
		return result, describeLaunchDiscoveryError(target, opts.match, err)
	}
	id := target.ID().String()
	// Discovery has resolved an identity-checked handle. Never retarget it
	// during preparation, but keep observing failures of the original launch.
	checkLauncher := func() error {
		if exitErr := selection.checkLauncher(&process.done); exitErr != nil {
			return exitErr
		}
		if selection.pid == 0 && selection.group != nil && !selection.matchesTarget(ctx, target) {
			return window.ErrWindowNotFound
		}
		return nil
	}
	info, err := prepareLaunchWindow(ctx, target, opts, checkLauncher)
	if err != nil {
		if opts.suggestFootSizing(args, info, err) {
			err = fmt.Errorf("%w. If foot is rounding to whole cells, set resize-by-cells=no in foot.ini", err)
		}
		return result, fmt.Errorf("launch: application was started; window %s: %w", id, err)
	}
	return windowLaunchResult{ID: id, Window: info, target: target}, nil
}

func reuseLaunchWindow(ctx context.Context, target *perfuncted.Window, opts windowLaunchOptions) (windowLaunchResult, error) {
	scoped := target.WithContext(ctx)
	info, err := scoped.Info() //nolint:contextcheck // Context is bound by the scoped API.
	if err != nil {
		return windowLaunchResult{}, err
	}
	if !opts.match.Matches(info) {
		return windowLaunchResult{}, fmt.Errorf("launch: existing window no longer matches: %w", window.ErrWindowNotFound)
	}
	result := windowLaunchResult{ID: target.ID().String(), Reused: true, target: target}
	// Sway rejects geometry changes while a window is hidden in the
	// scratchpad. Reuse already requests activation, so show it first.
	if opts.activate && info.Backend == "sway" && info.Minimized && (opts.size || opts.position) {
		if activateErr := scoped.Activate(); activateErr != nil { //nolint:contextcheck // Context is bound by the scoped API.
			return result, activateErr
		}
	}
	result.Window, err = prepareLaunchWindow(ctx, target, opts, ctx.Err)
	return result, err
}

func (opts windowLaunchOptions) suggestFootSizing(args []string, info window.Info, err error) bool {
	if filepath.Base(args[0]) != "foot" || !errors.Is(err, errLaunchGeometryUnsettled) || !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if info.W <= 0 || info.H <= 0 || info.W > opts.w || info.H > opts.h || opts.matchesSize(info) {
		return false
	}
	return !slices.ContainsFunc(args[1:], func(arg string) bool {
		return strings.HasSuffix(arg, "resize-by-cells=no")
	})
}

func launchSnapshot(existing []*perfuncted.Window, opts windowLaunchOptions) (map[string]bool, *perfuncted.Window, error) {
	before := make(map[string]bool, len(existing))
	var reuse *perfuncted.Window
	for _, w := range existing {
		id := w.ID().String()
		if id == "" || before[id] {
			return nil, nil, fmt.Errorf("launch: invalid or duplicate existing window identity")
		}
		before[id] = true
		if opts.reuse && opts.match.Matches(w.CachedInfo()) {
			if reuse != nil {
				return nil, nil, fmt.Errorf("launch: multiple existing matches: %w", perfuncted.ErrWindowAmbiguous)
			}
			reuse = w
		}
	}

	return before, reuse, nil
}

func describeLaunchDiscoveryError(target *perfuncted.Window, match window.Match, err error) error {
	if !hasLaunchIdentitySelector(match) && errors.Is(err, context.DeadlineExceeded) && target == nil {
		err = fmt.Errorf("automatic window selection did not finish; inspect open windows before retrying with --match: %w", err)
	}
	return launchDiscoveryError(target, err)
}

func launchDiscoveryError(target *perfuncted.Window, err error) error {
	if target != nil {
		return fmt.Errorf("launch: application was started; window %s: %w", target.ID().String(), err)
	}
	return fmt.Errorf("launch: application was started; %w", err)
}

func waitForNewLaunchWindow(ctx context.Context, windows perfuncted.WindowBundle, selection *launchSelection, before map[string]bool, done *<-chan error) (*perfuncted.Window, error) {
	const poll = 100 * time.Millisecond
	timer := time.NewTimer(poll)
	stopAndDrainTimer(timer)
	defer timer.Stop()
	firstPollWindow := time.Now().Add(poll)
	var candidate launchCandidate
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := candidate.checkLauncher(selection, done); err != nil {
			return nil, err
		}
		matches, err := windows.WithContext(ctx).List() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		if err != nil {
			return nil, err
		}
		// The launcher may have exited while the compositor was listing
		// windows. Apply the current policy to the entire observation.
		if exitErr := candidate.checkLauncher(selection, done); exitErr != nil {
			return nil, exitErr
		}
		target, err := uniqueNewLaunchWindow(ctx, matches, before, selection)
		if err != nil {
			return nil, err
		}
		if candidate.observe(target, time.Now()) {
			confirmed, confirmErr := candidate.confirm(ctx, target, selection, done)
			if confirmed != nil || confirmErr != nil {
				return confirmed, confirmErr
			}
			continue
		}
		timer.Reset(launchPollDelay(poll, candidate.since, firstPollWindow))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-*done:
			stopAndDrainTimer(timer)
			*done = nil
			priorPID := selection.usesPID()
			exitErr := selection.launcherExited(err)
			candidate.resetOnPolicyChange(priorPID, selection)
			if exitErr != nil {
				return nil, exitErr
			}
		case <-timer.C:
		}
	}
}

func launchPollDelay(poll time.Duration, since, firstPollWindow time.Time) time.Duration {
	if !since.IsZero() {
		// Recheck at the end of the uniqueness interval even between polls.
		return min(poll, time.Until(since.Add(launchStabilization)))
	}
	if remaining := time.Until(firstPollWindow); remaining > 0 {
		// Catch prompt mappings without increasing long-running polling.
		return min(25*time.Millisecond, remaining)
	}
	return poll
}

// Reset only when the matching policy changes, not on a successful exit
// under an explicit selector.
func (c *launchCandidate) resetOnPolicyChange(priorPID bool, selection *launchSelection) {
	if selection.usesPID() != priorPID {
		*c = launchCandidate{}
	}
}

func (c *launchCandidate) checkLauncher(selection *launchSelection, done *<-chan error) error {
	priorPID := selection.usesPID()
	err := selection.checkLauncher(done)
	c.resetOnPolicyChange(priorPID, selection)
	return err
}

// Confirm the stable handle and current selector before mutation. If the
// launcher exited during the refresh and broadened the selection, restart
// discovery rather than trusting the old observation.
func (c *launchCandidate) confirm(ctx context.Context, target *perfuncted.Window, selection *launchSelection, done *<-chan error) (*perfuncted.Window, error) {
	_, err := target.WithContext(ctx).Info() //nolint:contextcheck // Context is bound by the scoped API.
	if errors.Is(err, window.ErrWindowNotFound) && selection.usesPID() && int(c.identity.PID) == selection.pid {
		// A splash may close between the final list and this read. Only
		// restart discovery for the same process, before any window action.
		selection.requirePID = true
		*c = launchCandidate{}
		return nil, nil
	}
	if err != nil {
		return target, err
	}
	if exitErr := c.checkLauncher(selection, done); exitErr != nil {
		return target, exitErr
	}
	if c.since.IsZero() {
		return nil, nil
	}
	if !selection.matchesTarget(ctx, target) {
		return target, fmt.Errorf("new window no longer matches the launch identity: %w", window.ErrWindowNotFound)
	}
	return target, ctx.Err()
}

func (s *launchSelection) checkLauncher(done *<-chan error) error {
	select {
	case err := <-*done:
		*done = nil
		return s.launcherExited(err)
	default:
		if s.pid == 0 && s.group != nil && !s.group.GroupAlive() {
			return window.ErrWindowNotFound
		}
		return nil
	}
}

// A surviving group provides stronger attribution than the executable name.
// Once observed, its disappearance cannot establish a forwarding relationship.
func (s *launchSelection) launcherExited(err error) error {
	s.pid = 0
	if err != nil {
		return fmt.Errorf("launcher exited: %w", err)
	}
	if s.requirePID {
		return window.ErrWindowNotFound
	}
	if hasLaunchIdentitySelector(s.match) || !s.group.GroupAlive() {
		s.group = nil
	}
	return nil
}

// The PID covers apps whose window class differs from the executable. The
// application/class fallback covers forwarding and missing compositor PIDs.
// Never infer ownership from a title or from being the only new window.
type launchSelection struct {
	match      window.Match
	executable string
	pid        int
	group      *sessionruntime.Group
	requirePID bool
}

func (s launchSelection) usesPID() bool {
	return s.pid > 0 && !hasLaunchIdentitySelector(s.match)
}

func (s launchSelection) matches(info window.Info) bool {
	if hasLaunchIdentitySelector(s.match) {
		return s.match.Matches(info)
	}
	if s.pid > 0 && (info.PID > 0 || s.requirePID) {
		return int(info.PID) == s.pid
	}
	if s.pid == 0 && s.group != nil {
		return s.group.ContainsPID(info.PID)
	}
	return launchAppNameMatches(s.executable, info.AppID) || launchAppNameMatches(s.executable, info.Class)
}

func launchAppNameMatches(executable, identity string) bool {
	if executable == "" || identity == "" {
		return false
	}
	if strings.EqualFold(executable, identity) {
		return true
	}
	// Reverse-DNS application IDs, e.g. org.kde.dolphin. Do not use
	// substring or title matching; "notdolphin" is a different identity.
	_, name, ok := strings.Cut(identity, ".")
	if !ok {
		return false
	}
	return strings.EqualFold(executable, name[strings.LastIndex(name, ".")+1:])
}

const launchStabilization = 400 * time.Millisecond

type launchCandidate struct {
	identity window.Info
	since    time.Time
}

// An observed disappearance or replacement starts a fresh interval. This
// rejects overlapping matches but allows a short-lived splash to give way
// to the real window without operating on the splash.
func (c *launchCandidate) observe(target *perfuncted.Window, now time.Time) bool {
	if target == nil {
		*c = launchCandidate{}
		return false
	}
	info := target.CachedInfo()
	if c.since.IsZero() || !sessionwindow.SameIdentity(c.identity, info) {
		c.identity, c.since = info, now
		return false
	}
	return now.Sub(c.since) >= launchStabilization
}

func (s launchSelection) matchesTarget(ctx context.Context, w *perfuncted.Window) bool {
	info := w.CachedInfo()
	info.PID = sessionwindow.LaunchPID(ctx, info, s.match, s.pid == 0 && s.group != nil, func(ctx context.Context) (window.Info, error) {
		return w.WithContext(ctx).Info() //nolint:contextcheck // Scoped refresh.
	})
	return s.matches(info)
}

func uniqueNewLaunchWindow(ctx context.Context, matches []*perfuncted.Window, before map[string]bool, selection *launchSelection) (*perfuncted.Window, error) {
	var target *perfuncted.Window
	for _, w := range matches {
		id := w.ID().String()
		if before[id] || !selection.matchesTarget(ctx, w) {
			continue
		}
		if id == "" {
			return nil, fmt.Errorf("launch: new window has no stable identity")
		}
		if target != nil {
			return nil, fmt.Errorf("multiple new matching windows: %w", perfuncted.ErrWindowAmbiguous)
		}
		target = w
	}
	return target, nil
}

func prepareLaunchWindow(ctx context.Context, target *perfuncted.Window, opts windowLaunchOptions, checkLauncher func() error) (window.Info, error) {
	// Discovery has just refreshed the selected handle. When no mutations
	// are requested, return that observation rather than querying it again.
	if !opts.size && !opts.position && !opts.activate {
		if err := checkLauncher(); err != nil {
			return window.Info{}, err
		}
		return target.CachedInfo(), ctx.Err()
	}
	// Resize first: some window managers reposition a resized window.
	if opts.size {
		info, err := resizeLaunchWindow(ctx, target, opts, checkLauncher)
		if err != nil || (!opts.position && !opts.activate) {
			// A size-only launch is already verified. Only subsequent
			// mutations require another stabilization interval.
			return info, err
		}
		// Verify this same settled size again after moving or focusing.
		opts.w, opts.h = info.W, info.H
	}
	if opts.position {
		if err := checkLauncher(); err != nil {
			return window.Info{}, err
		}
		if err := target.WithContext(ctx).Move(opts.x, opts.y); err != nil { //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
			return window.Info{}, err
		}
	}
	if opts.activate {
		return activateLaunchWindow(ctx, target, opts, checkLauncher)
	}
	return observeLaunchWindow(ctx, target, opts, checkLauncher)
}

func activateLaunchWindow(ctx context.Context, target *perfuncted.Window, opts windowLaunchOptions, checkLauncher func() error) (window.Info, error) {
	if err := checkLauncher(); err != nil {
		return window.Info{}, err
	}
	// Confirm focus after discovery. If the window is already active and
	// its geometry was left alone, there is no mutation to wait for.
	if !opts.size && !opts.position && target.CachedInfo().Active {
		info, err := target.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		if err != nil {
			return info, err
		}
		if err := checkLauncher(); err != nil {
			return info, err
		}
		if info.Active {
			return info, ctx.Err()
		}
	}
	if err := target.WithContext(ctx).Activate(); err != nil { //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		return window.Info{}, err
	}
	return observeLaunchWindow(ctx, target, opts, checkLauncher)
}

// A newly floated Wayland window can acknowledge a requested resize and
// then commit its initial size instead. Give the first request a bounded
// observation window, and reapply the same size once if it has not settled.
// All mutations retain the original identity-checked handle.
func resizeLaunchWindow(ctx context.Context, target *perfuncted.Window, opts windowLaunchOptions, checkLauncher func() error) (window.Info, error) {
	// A window reopened maximized may ignore explicit size requests.
	current := target.CachedInfo()
	if current.Maximized && !current.Minimized && !current.Fullscreen && !opts.matchesSize(current) {
		if err := checkLauncher(); err != nil {
			return window.Info{}, err
		}
		if err := target.WithContext(ctx).Restore(); err != nil { //nolint:contextcheck // Context is bound by the scoped API.
			return window.Info{}, err
		}
	}
	size := windowLaunchOptions{size: true, w: opts.w, h: opts.h}
	for attempt := 0; attempt < 2; attempt++ {
		if err := checkLauncher(); err != nil {
			return window.Info{}, err
		}
		size.grid = image.Point{}
		resizeCtx := contextutil.WithLaunchGrid(ctx, &size.grid)
		if err := target.WithContext(resizeCtx).Resize(opts.w, opts.h); err != nil { //nolint:contextcheck // Context is bound by the scoped API.
			return window.Info{}, err
		}
		verifyCtx := ctx
		cancel := func() {}
		if attempt == 0 {
			verifyCtx, cancel = context.WithTimeout(ctx, time.Second)
		}
		info, err := observeLaunchWindow(verifyCtx, target, size, checkLauncher)
		cancel()
		// Retry only an observation timeout, never an unrelated launcher
		// or backend failure that happens to coincide with the deadline.
		if ctx.Err() != nil || attempt == 1 || !errors.Is(err, errLaunchGeometryUnsettled) || !errors.Is(err, context.DeadlineExceeded) {
			return info, err
		}
	}
	return window.Info{}, context.DeadlineExceeded
}

// A compositor may report its pending geometry before the client has
// committed the configure event. Require a short stable observation before
// issuing a dependent move or reporting completion.
const (
	launchGeometryStabilization = 250 * time.Millisecond
	launchGeometryPollInterval  = 100 * time.Millisecond
)

var errLaunchGeometryUnsettled = errors.New("requested geometry or focus not observed")

func observeLaunchWindow(ctx context.Context, target *perfuncted.Window, opts windowLaunchOptions, checkLauncher func() error) (window.Info, error) {
	ticker := time.NewTicker(launchGeometryPollInterval)
	defer ticker.Stop()
	var stableSince time.Time
	var stableSize image.Point
	for {
		if err := checkLauncher(); err != nil {
			return window.Info{}, err
		}
		info, err := target.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		if err != nil {
			return info, err
		}
		if err := checkLauncher(); err != nil {
			return info, err
		}
		delay := launchGeometryPollInterval
		if opts.matchesPreparedWindow(info) {
			now := time.Now()
			if stableSince.IsZero() || (opts.size && stableSize != image.Pt(info.W, info.H)) {
				stableSize = image.Pt(info.W, info.H)
				stableSince = now
			}
			remaining := launchGeometryStabilization - now.Sub(stableSince)
			if (!opts.position && !opts.size && !opts.activate) || remaining <= 0 {
				return info, ctx.Err()
			}
			delay = min(delay, remaining)
		} else {
			stableSince = time.Time{}
		}
		// Schedule the next sample from this observation, not from a
		// potentially stale tick. Do not start another read when its
		// scheduled time would be at or beyond the deadline.
		if waitErr := waitLaunchGeometryPoll(ctx, ticker, delay); waitErr != nil {
			if !opts.matchesSize(info) {
				return info, fmt.Errorf("%w (requested %dx%d, observed %dx%d): %w", errLaunchGeometryUnsettled, opts.w, opts.h, info.W, info.H, waitErr)
			}
			return info, fmt.Errorf("%w (observed %dx%d at %d,%d; active=%t): %w", errLaunchGeometryUnsettled, info.W, info.H, info.X, info.Y, info.Active, waitErr)
		}
	}
}

func waitLaunchGeometryPoll(ctx context.Context, ticker *time.Ticker, delay time.Duration) error {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
		<-ctx.Done()
	} else {
		ticker.Reset(delay)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return ctx.Err()
}

func (opts windowLaunchOptions) matchesPreparedWindow(info window.Info) bool {
	return (!opts.position || (info.X == opts.x && info.Y == opts.y)) &&
		opts.matchesSize(info) &&
		(!opts.activate || info.Active)
}

func (opts windowLaunchOptions) matchesSize(info window.Info) bool {
	return !opts.size || (info.W == opts.w && info.H == opts.h) || (opts.grid.X > 0 && opts.grid == image.Pt(info.W, info.H))
}

func hasLaunchIdentitySelector(match window.Match) bool {
	return match.Class != "" || match.AppID != "" || match.TitleExact != "" || match.TitleContains != "" ||
		(match.PID != nil && *match.PID > 0)
}
