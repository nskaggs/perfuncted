package perfuncted

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/nskaggs/perfuncted/v2/internal/env"
	sessionruntime "github.com/nskaggs/perfuncted/v2/internal/runtime"
	"github.com/nskaggs/perfuncted/v2/window"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

var sessionRoutingKeys = []string{
	"XDG_RUNTIME_DIR",
	"WAYLAND_DISPLAY",
	"DBUS_SESSION_BUS_ADDRESS",
	"XDG_SESSION_TYPE",
	"DISPLAY",
	"SWAYSOCK",
	"HYPRLAND_INSTANCE_SIGNATURE",
	"AT_SPI_BUS",
	"ATSPI_BUS_ADDRESS",
	"AT_SPI_BUS_ADDRESS",
}

// Command describes an external program to launch as an Application.
type Command struct {
	// Name is the executable to start. Explicit relative paths resolve from Dir.
	Name string
	// Args contains arguments passed to Name.
	Args []string
	// Dir is the child working directory.
	Dir string
	// Env supplies the complete child environment base when non-nil. The
	// session environment is used when Env is nil, and authoritative session
	// routing keys always come from the session. A routing key absent from the
	// session is removed from the child environment. An empty, non-nil slice
	// intentionally launches with only the routing keys present in the session.
	// WAYLAND_SOCKET is removed because Launch does not pass a Wayland socket
	// descriptor to the child.
	Env []string
	// Stdin supplies standard input to the child.
	Stdin io.Reader
	// Stdout receives child standard output.
	Stdout io.Writer
	// Stderr receives child standard error.
	Stderr io.Writer
}

// Application is a process group launched and owned by a Session.
type applicationState struct {
	session *sessionCore
	proc    sessionruntime.Group
	path    string

	done chan struct{}
	err  error // Published by closing done.
}

// Launch starts cmd as a managed process group. ctx governs startup only:
// cancelling it after Launch returns does not terminate the application.
func (s *sessionCore) Launch(
	ctx context.Context,
	command Command,
) (*applicationState, error) {
	if s == nil {
		return nil, ErrNilSession
	}
	if ctx == nil {
		return nil, fmt.Errorf("perfuncted: launch: %w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if command.Name == "" {
		return nil, fmt.Errorf("perfuncted: launch: %w: command name is empty", ErrInvalidArgument)
	}

	resolved, err := resolveApplicationExecutable(command)
	if err != nil {
		return nil, fmt.Errorf("perfuncted: launch %q: %w", command.Name, err)
	}

	execCommand := exec.Command(resolved, command.Args...)
	execCommand.Dir = command.Dir
	if command.Env == nil {
		execCommand.Env = s.env.EnvList()
	} else {
		base := env.FromEnviron(command.Env).Without(sessionRoutingKeys...)
		execCommand.Env = env.Merge(base.EnvList(), s.routingEnvironment()...)
	}
	execCommand.Env = slices.DeleteFunc(execCommand.Env, func(entry string) bool {
		return strings.HasPrefix(entry, "WAYLAND_SOCKET=")
	})
	execCommand.Stdin = command.Stdin
	execCommand.Stdout = command.Stdout
	execCommand.Stderr = command.Stderr
	execCommand.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closed || s.ctx == nil {
		return nil, ErrSessionClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := execCommand.Start(); err != nil {
		return nil, fmt.Errorf("perfuncted: launch %q: %w", command.Name, err)
	}

	app := &applicationState{
		session: s,
		proc:    sessionruntime.NewGroup(execCommand, execCommand.Process.Pid),
		path:    resolved,
		done:    make(chan struct{}),
	}
	s.apps = append(s.apps, app)
	go app.reap()
	return app, nil
}

func resolveApplicationExecutable(command Command) (string, error) {
	name := command.Name
	if filepath.IsAbs(name) || !strings.ContainsRune(name, filepath.Separator) {
		return exec.LookPath(name)
	}
	// Preserve path components so a symlink followed by ".." is resolved
	// by the filesystem just as it would be after changing into Dir.
	const separator = string(filepath.Separator)
	if command.Dir != "" {
		name = command.Dir + separator + name
	}
	if !filepath.IsAbs(name) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		name = cwd + separator + name
	}
	return exec.LookPath(name)
}

func (s *sessionCore) routingEnvironment() []string {
	overlays := make([]string, 0, len(sessionRoutingKeys))
	for _, key := range sessionRoutingKeys {
		if val, ok := s.env.Lookup(key); ok {
			overlays = append(overlays, key+"="+val)
		}
	}
	return overlays
}

func (a *applicationState) reap() {
	a.err = a.proc.WaitLeader()
	// An exited leader can still have descendants in its process group.
	if !a.proc.GroupAlive() {
		a.session.untrackApplication(a)
	}
	close(a.done)
	a.session.notifyWaiters()
}

func (s *sessionCore) untrackApplication(app *applicationState) {
	if s == nil {
		return
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if i := slices.Index(s.apps, app); i >= 0 {
		s.apps = slices.Delete(s.apps, i, i+1)
	}
}

// Wait waits for the process-group leader to exit. It is safe to call
// repeatedly or concurrently; Stop and Session.Close additionally wait for
// the entire owned process group.
func (a *applicationState) Wait(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		return fmt.Errorf("perfuncted: application wait: %w: nil context", ErrInvalidArgument)
	}
	// When both the process exit and cancellation are ready, select alone
	// chooses nondeterministically. A canceled wait must not report success.
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-a.done:
		if err := ctx.Err(); err != nil {
			return err
		}
		return a.err
	}
}

// PID returns the process-group leader's PID.
func (a *applicationState) PID() int {
	if a == nil {
		return 0
	}
	return a.proc.PID()
}

// Path returns the resolved executable path.
func (a *applicationState) Path() string {
	if a == nil {
		return ""
	}
	return a.path
}

// Exited reports whether the process-group leader has been reaped. Descendants
// may still be alive until Stop or Session.Close completes.
func (a *applicationState) Exited() bool {
	if a == nil {
		return true
	}
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

// Stop sends SIGTERM to the application process group and waits for ctx.
func (a *applicationState) Stop(ctx context.Context) error {
	if a == nil || a.proc.PID() <= 0 {
		return nil
	}
	if ctx == nil {
		return fmt.Errorf("perfuncted: stop application: %w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return contextutil.ErrorWithCause(ctx)
	}
	if err := a.proc.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("perfuncted: stop application %d: %w", a.proc.PID(), err)
	}
	if err := a.proc.WaitGroup(ctx, ErrInvalidArgument); err != nil {
		return err
	}
	a.session.untrackApplication(a)
	return nil
}

// Kill sends SIGKILL to the application process group.
func (a *applicationState) Kill() error {
	if a == nil || a.proc.PID() <= 0 {
		return nil
	}
	if err := a.proc.Signal(syscall.SIGKILL); err != nil {
		return fmt.Errorf("perfuncted: kill application %d: %w", a.proc.PID(), err)
	}
	return nil
}

func (s *sessionCore) stopApplication(app *applicationState) error {
	if app == nil {
		return nil
	}
	grace := s.config.ApplicationGracePeriod
	if grace <= 0 {
		grace = s.config.Timeouts.WithDefaults().Short
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := app.Stop(ctx); err == nil {
		return nil
	} else if !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if err := app.Kill(); err != nil {
		return err
	}
	killCtx, killCancel := context.WithTimeout(
		context.Background(),
		grace,
	)
	defer killCancel()
	if err := app.proc.WaitGroup(killCtx, ErrInvalidArgument); err != nil {
		return err
	}
	if err := app.Wait(killCtx); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil
		}
		return err
	}
	return nil
}

func (a *applicationState) ownsPID(pid int32) bool {
	if a == nil || pid <= 0 || !a.proc.GroupAlive() {
		return false
	}
	pgid, err := syscall.Getpgid(int(pid))
	return err == nil && pgid == a.proc.PID()
}

// LogPath returns the unique private log directory used by owned session
// infrastructure. The directory is retained for bounded post-failure
// inspection and is cleaned up by CleanupSessionLogs when it expires.
func (s *sessionCore) LogPath() string {
	if s == nil || s.infra == nil {
		return ""
	}
	return s.infra.logDir
}

// SwaySocket returns the owned Sway IPC socket, when present.
func (s *sessionCore) SwaySocket() string {
	if s == nil || s.infra == nil {
		return ""
	}
	return sessionruntime.SwaySocketPath(s.infra.xdgDir, s.infra.swayCmd)
}

// Application is a detached, non-owning handle to a session-owned process group.
type Application struct {
	state *applicationState
	scope operationScope
}

func (a *Application) privateState() *applicationState {
	if a == nil {
		return nil
	}
	return a.state
}

func wrapApplication(a *applicationState, scope operationScope) *Application {
	if a == nil {
		return nil
	}
	return &Application{state: a, scope: scope}
}

// Launch starts cmd as a managed process group. ctx governs startup only:
// cancelling it after Launch returns does not terminate the application.
func (s *Session) launchContext(
	ctx context.Context,
	command Command,
) (*Application, error) {
	v, err := s.coreState().Launch(ctx, command)
	return wrapApplication(v, s.operationScope()), err
}

// Wait waits for the process-group leader to exit. It is safe to call
// repeatedly or concurrently; Stop and Session.Close additionally wait for
// the entire owned process group.
func (a *Application) waitContext(ctx context.Context) error {
	return a.privateState().Wait(ctx)
}

// PID returns the process-group leader's PID.
func (a *Application) PID() int {
	return a.privateState().PID()
}

// Path returns the resolved executable path.
func (a *Application) Path() string {
	return a.privateState().Path()
}

// Exited reports whether the process-group leader has been reaped. Descendants
// may still be alive until Stop or Session.Close completes.
func (a *Application) Exited() bool {
	return a.privateState().Exited()
}

// Kill sends SIGKILL to the application process group.
func (a *Application) Kill() error {
	return a.privateState().Kill()
}

// LogPath returns the unique private log directory used by owned session
// infrastructure. The directory is retained for bounded post-failure
// inspection and is cleaned up by CleanupSessionLogs when it expires.
func (s *Session) LogPath() string {
	return s.coreState().LogPath()
}

// SwaySocket returns the owned Sway IPC socket, when present.
func (s *Session) SwaySocket() string {
	return s.coreState().SwaySocket()
}

// WaitForWindow waits for a window belonging to the application's process
// group. When the backend has no PID data, match must identify one window.
func (a *Application) waitForWindowContext(
	ctx context.Context,
	match window.Match,
) (*Window, error) {
	v, err := a.privateState().WaitForWindow(ctx, match)
	return wrapWindow(v, a.scope), err
}
