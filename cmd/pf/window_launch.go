package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
)

type windowProcessStarter func(context.Context, []string, []string) (<-chan error, error)

// The CLI launches an independent application, not a Session-owned process.
// Closing the short-lived discovery session must not stop the application.
func startWindowProcess(ctx context.Context, args, environment []string) (<-chan error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	child := exec.Command(args[0], args[1:]...) //nolint:gosec // The caller explicitly supplies the executable and arguments.
	child.Env = slices.DeleteFunc(slices.Clone(environment), func(entry string) bool {
		return strings.HasPrefix(entry, "WAYLAND_SOCKET=")
	})
	// No inherited terminal or pipes: an application may outlive this CLI.
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	return done, nil
}

type windowLaunchOptions struct {
	match      window.Match
	timeout    time.Duration
	position   bool
	size       bool
	activate   bool
	x, y, w, h int
}

type windowLaunchResult struct {
	ID     string      `json:"id"`
	Window window.Info `json:"window"`
}

func windowLaunchCmd(openPF sessionOpener, cfg *cliConfig, start windowProcessStarter) *cobra.Command {
	var opts windowLaunchOptions
	var matchSpec string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "launch --match SELECTOR [flags] -- PROGRAM [ARGS...]",
		Short: "Launch an application, prepare its new window, and print its stable ID",
		Long: "Launch an application on the current desktop and wait for exactly one new matching window. " +
			"Existing window IDs are excluded, including windows whose titles change. " +
			"Use an explicit application, class, title or PID selector. " +
			"The candidate must remain the only new match for a short observation interval. " +
			"Do not concurrently open another window matching that selector; observed uniqueness cannot prove which launch created a window or guarantee that no later window appears. " +
			"Use a selector specific to the intended window, especially for apps with splash screens. " +
			"Requested geometry and focus are checked before returning the ID. " +
			"The application may already be running after any post-launch error; inspect existing windows before retrying. " +
			"Executables are resolved using the invoking environment's PATH. Child standard streams are detached. An ephemeral --nested session is not supported.",
		Example: "  pf launch --match class=org.kde.dolphin --x 100 --y 50 --w 1600 --h 900 -- dolphin --new-window",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cfg != nil && cfg.nested {
				return fmt.Errorf("launch requires a persistent desktop; --nested is not supported")
			}
			flags := cmd.Flags()
			if flags.Changed("x") != flags.Changed("y") || flags.Changed("w") != flags.Changed("h") {
				return fmt.Errorf("launch requires both --x and --y, or both --w and --h, for each requested geometry change")
			}
			opts.position, opts.size = flags.Changed("x"), flags.Changed("w")
			if err := opts.validate(matchSpec, args[0]); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), opts.timeout)
			defer cancel()
			session, err := openPF(ctx)
			if err != nil {
				return err
			}
			result, err := launchWindow(ctx, session, args, opts, start)
			return finishWindowLaunch(ctx, cmd, result, errors.Join(err, session.Close()), asJSON)
		},
	}
	f := cmd.Flags()
	f.StringVar(&matchSpec, "match", "", "window match specification, e.g. class=org.kde.dolphin")
	f.DurationVar(&opts.timeout, "timeout", 15*time.Second, "deadline for launch, new window discovery and verification")
	f.IntVar(&opts.x, "x", 0, "window x coordinate (requires --y)")
	f.IntVar(&opts.y, "y", 0, "window y coordinate (requires --x)")
	f.IntVar(&opts.w, "w", 0, "window width (requires --h)")
	f.IntVar(&opts.h, "h", 0, "window height (requires --w)")
	f.BoolVar(&opts.activate, "activate", false, "focus the new window after positioning")
	f.BoolVar(&asJSON, "json", false, "return the stable ID and observed window metadata as JSON")
	return cmd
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
		return fmt.Errorf("launch: application was started; window %s: %w", result.ID, err)
	}
	return err
}

func (opts *windowLaunchOptions) validate(matchSpec, executable string) error {
	match, err := window.ParseMatchSpec(matchSpec)
	if err != nil {
		return err
	}
	if !hasLaunchIdentitySelector(match) {
		return fmt.Errorf("launch requires --match with an application, class, title or PID selector")
	}
	opts.match = match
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
	before := make(map[string]bool, len(existing))
	for _, w := range existing {
		id := w.ID().String()
		if id == "" || before[id] {
			return result, fmt.Errorf("launch: invalid or duplicate existing window identity")
		}
		before[id] = true
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return result, ctxErr
	}
	done, err := start(ctx, args, session.Env())
	if err != nil {
		return result, fmt.Errorf("launch: start %q: %w", args[0], err)
	}
	target, err := waitForNewLaunchWindow(ctx, windows, opts.match, before, done)
	if err != nil {
		return result, fmt.Errorf("launch: application was started; %w", err)
	}
	id := target.ID().String()
	// Rediscover fresh metadata on the identity-checked handle before any
	// mutation. A splash or title transition may invalidate the selector.
	fresh, err := target.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if err == nil && !opts.match.Matches(fresh) {
		err = fmt.Errorf("new window no longer matches %q: %w", opts.match.String(), window.ErrWindowNotFound)
	}
	if err != nil {
		return result, fmt.Errorf("launch: application was started; window %s: %w", id, err)
	}
	info, err := prepareLaunchWindow(ctx, target, opts)
	if err != nil {
		return result, fmt.Errorf("launch: application was started; window %s: %w", id, err)
	}
	return windowLaunchResult{ID: id, Window: info}, nil
}

func waitForNewLaunchWindow(ctx context.Context, windows perfuncted.WindowBundle, match window.Match, before map[string]bool, done <-chan error) (*perfuncted.Window, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var candidate launchCandidate
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A successful launcher may forward the request to an existing
		// process and exit before the new window appears (e.g. Dolphin).
		select {
		case err := <-done:
			done = nil
			if err != nil {
				return nil, fmt.Errorf("launcher exited: %w", err)
			}
		default:
		}
		matches, err := windows.WithContext(ctx).List(match) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		if err != nil {
			return nil, err
		}
		target, err := uniqueNewLaunchWindow(matches, before)
		if err != nil {
			return nil, err
		}
		if candidate.observe(target, time.Now()) {
			return target, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-done:
			done = nil
			if err != nil {
				return nil, fmt.Errorf("launcher exited: %w", err)
			}
		case <-ticker.C:
		}
	}
}

const launchStabilization = 400 * time.Millisecond

type launchCandidate struct {
	id    string
	since time.Time
}

// An observed disappearance or replacement starts a fresh interval. This
// rejects overlapping matches but allows a short-lived splash to give way
// to the real window without operating on the splash.
func (c *launchCandidate) observe(target *perfuncted.Window, now time.Time) bool {
	if target == nil {
		*c = launchCandidate{}
		return false
	}
	id := target.ID().String()
	if c.id != id {
		c.id, c.since = id, now
		return false
	}
	return now.Sub(c.since) >= launchStabilization
}

func uniqueNewLaunchWindow(matches []*perfuncted.Window, before map[string]bool) (*perfuncted.Window, error) {
	var target *perfuncted.Window
	for _, w := range matches {
		id := w.ID().String()
		if id == "" {
			return nil, fmt.Errorf("launch: new window has no stable identity")
		}
		if before[id] {
			continue
		}
		if target != nil {
			return nil, fmt.Errorf("multiple new matching windows: %w", perfuncted.ErrWindowAmbiguous)
		}
		target = w
	}
	return target, nil
}

func prepareLaunchWindow(ctx context.Context, target *perfuncted.Window, opts windowLaunchOptions) (window.Info, error) {
	// Resize first: some window managers reposition a resized window.
	if opts.size {
		if err := target.WithContext(ctx).Resize(opts.w, opts.h); err != nil { //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
			return window.Info{}, err
		}
		// Wayland resize requests can be acknowledged before the client commits
		// its new size. Moving too early can overwrite pending frame geometry.
		if _, err := observeLaunchWindow(ctx, target, windowLaunchOptions{size: true, w: opts.w, h: opts.h}); err != nil {
			return window.Info{}, err
		}
	}
	if opts.position {
		if err := target.WithContext(ctx).Move(opts.x, opts.y); err != nil { //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
			return window.Info{}, err
		}
	}
	if opts.activate {
		if err := target.WithContext(ctx).Activate(); err != nil { //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
			return window.Info{}, err
		}
	}
	return observeLaunchWindow(ctx, target, opts)
}

func observeLaunchWindow(ctx context.Context, target *perfuncted.Window, opts windowLaunchOptions) (window.Info, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, err := target.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		if err != nil {
			return info, err
		}
		if opts.matchesPreparedWindow(info) {
			return info, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return info, fmt.Errorf("requested geometry or focus not observed (observed %dx%d at %d,%d; active=%t): %w", info.W, info.H, info.X, info.Y, info.Active, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (opts windowLaunchOptions) matchesPreparedWindow(info window.Info) bool {
	return (!opts.position || (info.X == opts.x && info.Y == opts.y)) &&
		(!opts.size || (info.W == opts.w && info.H == opts.h)) &&
		(!opts.activate || info.Active)
}

func hasLaunchIdentitySelector(match window.Match) bool {
	return match.Class != "" || match.AppID != "" || match.TitleExact != "" || match.TitleContains != "" || match.PID != nil
}
