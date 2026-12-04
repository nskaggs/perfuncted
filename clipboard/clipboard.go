// Package clipboard provides cross-platform clipboard access for Linux desktops.
// On Wayland it uses wl-copy/wl-paste; on X11, it uses xclip.
package clipboard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/shmutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	pollpkg "github.com/nskaggs/perfuncted/v2/poll"
)

// ErrNoClipboardTool reports that no supported clipboard executable is installed.
var ErrNoClipboardTool = errors.New("no supported clipboard tool found (install wl-clipboard or xclip)")

// PrimaryReader is an optional backend capability for reading the primary selection.
// It must not substitute the regular clipboard for the primary selection.
type PrimaryReader interface {
	GetPrimary(context.Context) (string, error)
}

// ErrPrimaryUnsupported indicates that the primary selection cannot be read.
var ErrPrimaryUnsupported = errors.New("primary selection is not supported")

// Clipboard is the interface for system clipboard access.
type Clipboard interface {
	// Get returns the current clipboard text. External clipboard helpers
	// reject selections larger than 16 MiB.
	Get(ctx context.Context) (string, error)
	// Set replaces the clipboard text. External clipboard helpers reject
	// selections larger than 16 MiB before changing the selection.
	Set(ctx context.Context, text string) error
	// Close releases clipboard resources.
	Close() error
}

// Open returns a Clipboard for the current runtime environment.
func Open() (Clipboard, error) {
	return OpenRuntime(env.Current())
}

// OpenRuntime detects the environment represented by rt and returns the
// appropriate Clipboard backend.
func OpenRuntime(rt env.Runtime) (Clipboard, error) {
	return OpenRuntimeContext(context.Background(), rt)
}

// OpenRuntimeContext opens the clipboard backend for rt while honoring ctx
// during context-aware GNOME bridge setup.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func OpenRuntimeContext(ctx context.Context, rt env.Runtime) (Clipboard, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Capture current session-specific environment so external clipboard
	// tools (wl-copy/wl-paste) are invoked against the correct Wayland
	// compositor when the parent process later calls Set/Get.
	extraEnv := captureRuntimeEnv(rt)
	display := rt.Display()
	sock := rt.SocketPath()

	compositorKind, registry, err := compositor.InspectRuntimeContext(ctx, rt)
	if registry != nil {
		defer registry.Close()
	}
	if err != nil {
		return nil, err
	}
	if compositorKind == compositor.GNOME {
		if clipboard, err := NewGnomeNativeClipboardForRuntimeContext(ctx, rt); err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				_ = clipboard.Close()
				return nil, ctxErr
			}
			return clipboard, nil
		} else if errors.Is(err, gnomebridge.ErrSessionRestartRequired) {
			return nil, err
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}

	if sock != "" && wl.SocketReachable(sock) {
		if copyPath, copyErr := executil.LookPath("wl-copy"); copyErr == nil {
			if pastePath, pasteErr := executil.LookPath("wl-paste"); pasteErr == nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				var primary []string
				if registry != nil && waylandPrimaryAdvertised(registry.GlobalsSnapshot()) {
					primary = []string{pastePath, "--primary", "--no-newline", "--type", "text"}
				}
				return &extCmdClipboard{
					getCmd:     []string{pastePath, "--no-newline"},
					primaryCmd: primary,
					// Keep the owner in the foreground. Set starts it asynchronously
					// so multiple consumers can read the selection without waiting on
					// wl-copy first.
					setCmd: []string{copyPath, "--foreground"},
					env:    extraEnv,
				}, nil
			}
		}
	}

	if display != "" {
		if path, lookupErr := executil.LookPath("xclip"); lookupErr == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			var primary []string
			if sock == "" && rt.Get("WAYLAND_DISPLAY") == "" && rt.Get("WAYLAND_SOCKET") == "" && !strings.EqualFold(rt.Get("XDG_SESSION_TYPE"), "wayland") {
				primary = []string{path, "-selection", "primary", "-o"}
			}
			return &extCmdClipboard{
				primaryCmd: primary,
				getCmd:     []string{path, "-selection", "clipboard", "-o"},
				setCmd:     []string{path, "-selection", "clipboard"},
				env:        extraEnv,
			}, nil
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, ErrNoClipboardTool
}

// waylandPrimaryAdvertised checks the registry already collected at startup.
// Advertisement does not guarantee a selection exists or that access remains
// authorized; the actual helper read must still succeed.
func waylandPrimaryAdvertised(globals []wl.GlobalEvent) bool {
	for _, g := range globals {
		switch g.Interface {
		case "zwp_primary_selection_device_manager_v1", "ext_data_control_manager_v1":
			if g.Version >= 1 {
				return true
			}
		case "zwlr_data_control_manager_v1":
			if g.Version >= 2 {
				return true
			}
		}
	}
	return false
}

type extCmdClipboard struct {
	getCmd     []string
	primaryCmd []string
	setCmd     []string
	env        []string
}

const maxExternalClipboardBytes = 16 << 20

// foregroundCommand bounds pipe cleanup after the helper exits or its
// context expires. A descendant holding an inherited descriptor cannot
// keep a clipboard operation waiting indefinitely.
func (c *extCmdClipboard) foregroundCommand(ctx context.Context, args []string) *exec.Cmd {
	cmd := executil.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = c.env
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd
}

func (c *extCmdClipboard) Get(ctx context.Context) (string, error) {
	if c == nil {
		return "", fmt.Errorf("clipboard get: command is not configured")
	}
	return c.get(ctx, c.getCmd)
}

func (c *extCmdClipboard) GetPrimary(ctx context.Context) (string, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c == nil || len(c.primaryCmd) == 0 {
		return "", ErrPrimaryUnsupported
	}
	return c.get(ctx, c.primaryCmd)
}

func (c *extCmdClipboard) get(ctx context.Context, args []string) (string, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("clipboard get: %w", err)
	}
	if len(args) == 0 || args[0] == "" {
		return "", fmt.Errorf("clipboard get: command is not configured")
	}
	commandCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := c.foregroundCommand(commandCtx, args)
	out := executil.BoundedBuffer{Limit: maxExternalClipboardBytes, OnOverflow: cancel}
	cmd.Stdout = &out
	// A failing clipboard reader can echo the current selection to stderr.
	// Unlike Set, Get does not know the selection and cannot redact it.
	// Preserve the subprocess exit error without capturing private output.
	cmd.Stderr = nil
	runErr := cmd.Run()
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("clipboard get: %w", err)
	}
	if out.Overflowed() {
		return "", fmt.Errorf("clipboard selection exceeds %d bytes: %w", maxExternalClipboardBytes, executil.ErrOutputLimit)
	}
	if runErr != nil {
		return "", fmt.Errorf("clipboard get: %w", runErr)
	}
	return string(out.Bytes()), nil
}

func (c *extCmdClipboard) Set(ctx context.Context, text string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clipboard set: %w", err)
	}
	if c == nil || len(c.setCmd) == 0 || c.setCmd[0] == "" {
		return fmt.Errorf("clipboard set: command is not configured")
	}
	if len(text) > maxExternalClipboardBytes {
		return fmt.Errorf("clipboard selection exceeds %d bytes", maxExternalClipboardBytes)
	}
	if filepath.Base(c.setCmd[0]) == "wl-copy" {
		return c.setWayland(ctx, text)
	}
	cmd := c.foregroundCommand(ctx, c.setCmd)

	cmd.Stdin = bytes.NewBufferString(text)
	// Even an empty write may cause a failed owner to echo the *previous*
	// selection to stderr. Never read or publish clipboard-owner stderr.
	// A nil Stderr connects the child directly to the null device, including
	// daemonized xclip descendants that keep the descriptor open.
	cmd.Stderr = nil
	if runErr := cmd.Run(); runErr != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("clipboard set: %w", ctx.Err())
		}
		return fmt.Errorf("clipboard set: %w", runErr)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clipboard set: %w", err)
	}
	return nil
}

// setWayland starts a foreground clipboard owner and returns after the
// compositor advertises the selection. wl-copy cannot exit until its selection
// is replaced or the process is stopped, while the caller cannot send the
// request until Set returns. The owner is bounded and reaped in the background
// so a failed paste cannot leave an unbounded child.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (c *extCmdClipboard) setWayland(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clipboard set: %w", err)
	}
	input, err := waylandInput(text)
	if err != nil {
		return err
	}
	// The owner intentionally outlives the setup context. Before detaching
	// it, recheck cancellation after input staging to avoid spawning an
	// unauthorized clipboard owner for a request that already ended.
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = input.Close()
		return fmt.Errorf("clipboard set: %w", ctxErr)
	}
	// A live foreground owner alone does not prove we own the selection.
	if len(c.getCmd) == 0 || c.getCmd[0] == "" {
		_ = input.Close()
		return fmt.Errorf("clipboard set: Wayland readiness command is not configured")
	}
	// A reaped owner cannot establish the selection. Interrupt an in-flight
	// paste probe immediately, even when the caller has a long deadline.
	readyCtx, readyCancel := waylandReadinessContext(ctx)
	defer readyCancel()
	cmd, done, err := c.startWaylandOwner(ctx, input, readyCancel)
	_ = input.Close()
	if err != nil {
		return err
	}
	retained := false
	defer func() {
		if !retained {
			stopWaylandOwner(cmd, done)
		}
	}()

	readyErr := c.waitWaylandContent(readyCtx, text)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clipboard set: %w", err)
	}
	// The compositor may already be serving the requested bytes from an old
	// selection. A matching paste alone must not authorize success when the
	// foreground wl-copy process failed before acquiring this selection.
	select {
	case <-done:
		return fmt.Errorf("clipboard set: foreground owner exited before selection readiness")
	default:
	}

	if readyErr != nil {
		return fmt.Errorf("clipboard set: owner readiness: %w", readyErr)
	}

	// The owner must remain alive long enough for readers to consume the
	// selection, but its lifetime is bounded independently from the caller's
	// readiness operation. A session deadline still caps this duration.
	ownerTimeout := 5 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < ownerTimeout {
			ownerTimeout = remaining
		}
	}
	if ownerTimeout <= 0 {
		return fmt.Errorf("clipboard set: %w", context.DeadlineExceeded)
	}
	retained = true
	go func() {
		timer := time.NewTimer(ownerTimeout)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			stopWaylandOwner(cmd, done)
		}
	}()
	return nil
}

func waylandReadinessContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx = contextutil.Default(ctx)
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Second)
}

func waylandInput(text string) (*os.File, error) {
	input, err := shmutil.CreateUnlinkedTemp("", "perfuncted-clipboard-input-*")
	if err != nil {
		return nil, fmt.Errorf("clipboard set: create input: %w", err)
	}
	if _, err := input.WriteString(text); err != nil {
		_ = input.Close()
		return nil, fmt.Errorf("clipboard set: write input: %w", err)
	}
	if _, err := input.Seek(0, 0); err != nil {
		_ = input.Close()
		return nil, fmt.Errorf("clipboard set: rewind input: %w", err)
	}
	return input, nil
}

func (c *extCmdClipboard) startWaylandOwner(ctx context.Context, input *os.File, cancelReadiness context.CancelFunc) (*exec.Cmd, <-chan struct{}, error) {
	cmd := executil.CommandContext(context.WithoutCancel(ctx), c.setCmd[0], c.setCmd[1:]...)
	cmd.Env = c.env
	cmd.Stdin = input
	// The foreground owner can outlive the caller. Discard its diagnostics
	// without creating a file whose cleanup depends on the caller surviving.
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("clipboard set: %w", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
		cancelReadiness()
	}()
	return cmd, done, nil
}

func stopWaylandOwner(cmd *exec.Cmd, done <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	// Reaping is best-effort cleanup after the caller has already requested a
	// stop; this short grace is deliberately independent of operation policy.
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

const (
	// waylandPollMinInterval and waylandPollMaxInterval bound how often the
	// compositor is asked for the new selection. Every read forks wl-paste, so
	// the interval is the fork rate: asking more often than the compositor can
	// answer only spends process creation.
	waylandPollMinInterval = 10 * time.Millisecond
	waylandPollMaxInterval = 250 * time.Millisecond
)

// clipboardContentMatcher compares a stream without buffering the previous
// selection. A mismatch settles the comparison even if the source stalls.
type clipboardContentMatcher struct {
	want       string
	offset     int
	mismatch   bool
	onMismatch func()
}

func (m *clipboardContentMatcher) Write(p []byte) (int, error) {
	if m.mismatch {
		return len(p), nil
	}
	remaining := m.want[m.offset:]
	if len(p) > len(remaining) || string(p) != remaining[:len(p)] {
		m.mismatch = true
		if m.onMismatch != nil {
			m.onMismatch()
		}
		return len(p), nil
	}
	m.offset += len(p)
	return len(p), nil
}

func (m *clipboardContentMatcher) matches() bool {
	return !m.mismatch && m.offset == len(m.want)
}

// waylandContentMatches reports whether the compositor already serves want.
func (c *extCmdClipboard) waylandContentMatches(ctx context.Context, want string) bool {
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := c.foregroundCommand(probeCtx, c.getCmd)
	matcher := &clipboardContentMatcher{want: want, onMismatch: cancel}
	cmd.Stdout = matcher
	return cmd.Run() == nil && matcher.matches()
}

// waitWaylandContent waits until the compositor serves want.
//
// Clipboard ownership has no readiness event in this external-tool protocol.
// The owner is started with --foreground precisely so it keeps running while it
// holds the selection, which means its exit is a death signal rather than
// evidence that the new content is being served. Observation of the compositor
// is therefore polled, and the interval backs off because each read forks
// wl-paste: the compositor needs the same order of time to answer no matter how
// often it is asked, so a fixed short interval converts a slow compositor into
// thousands of process creations inside one readiness budget.
func (c *extCmdClipboard) waitWaylandContent(ctx context.Context, want string) error {
	if c == nil || len(c.getCmd) == 0 || c.getCmd[0] == "" {
		return fmt.Errorf("clipboard set: Wayland readiness command is not configured")
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.waylandContentMatches(ctx, want) {
			// A subprocess can finish with a matching value as the caller
			// cancels. Completion does not override the canceled request.
			return ctx.Err()
		}
		timer := time.NewTimer(pollpkg.AdaptivePoll(attempt, waylandPollMinInterval, waylandPollMaxInterval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *extCmdClipboard) Close() error { return nil }

func captureRuntimeEnv(rt env.Runtime) []string {
	return rt.EnvList()
}

func (c *extCmdClipboard) SupportedOperations() []string {
	if c == nil || len(c.primaryCmd) == 0 {
		return capability.Operations("clipboard", "get-primary")
	}
	return capability.Operations("clipboard")
}

// SupportedOperations reports the operations supported by the GNOME backend.
func (c *GnomeNativeClipboard) SupportedOperations() []string {
	return capability.Operations("clipboard")
}
