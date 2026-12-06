package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// WaitForFile waits for the exact file path to exist.
func WaitForFile(
	ctx context.Context,
	path string,
	attempts int,
	interval time.Duration,
) error {
	err := PollCondition(ctx, attempts, interval, func() bool {
		_, statErr := os.Stat(path)
		return statErr == nil
	})
	if err == nil {
		return nil
	}
	if errors.Is(err, errPollTimeout) {
		return fmt.Errorf("%s did not appear within %s", path, time.Duration(attempts)*interval)
	}
	return err
}

// WaitForGlob waits for a valid glob to match a filesystem entry.
func WaitForGlob(
	ctx context.Context,
	pattern string,
	attempts int,
	interval time.Duration,
) error {
	var globErr error
	err := PollCondition(ctx, attempts, interval, func() bool {
		var matches []string
		matches, globErr = filepath.Glob(pattern)
		// An invalid pattern cannot become valid on a later poll.
		return globErr != nil || len(matches) > 0
	})
	if err == nil {
		if globErr != nil {
			return fmt.Errorf("invalid readiness glob %q: %w", pattern, globErr)
		}
		return nil
	}
	if errors.Is(err, errPollTimeout) {
		return fmt.Errorf("pattern %s did not match within %s", pattern, time.Duration(attempts)*interval)
	}
	return err
}

var errPollTimeout = errors.New("poll timeout")

// PollCondition observes readiness within the supplied attempt budget.
func PollCondition(ctx context.Context, attempts int, interval time.Duration, done func() bool) error {
	return pollCondition(ctx, nil, attempts, interval, done)
}

func readinessInterrupted(ctx context.Context, process *SessionProcess, exited <-chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-exited:
		if process.waitErr != nil {
			return fmt.Errorf("managed process exited before readiness: %w", process.waitErr)
		}
		return errors.New("managed process exited before readiness")
	default:
		return nil
	}
}
func pollCondition(ctx context.Context, process *SessionProcess, attempts int, interval time.Duration, done func() bool) error {
	var exited <-chan struct{}
	if process != nil {
		exited = process.waitDone
	}
	interrupted := func() error { return readinessInterrupted(ctx, process, exited) }
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// Fresh managed sockets often become ready before the first regular
	// tick. Check once sooner without shortening the configured wait budget.
	const earlySocketProbe = 20 * time.Millisecond
	var early <-chan time.Time
	if process != nil && attempts > 1 && interval > earlySocketProbe {
		timer := time.NewTimer(earlySocketProbe)
		defer timer.Stop()
		early = timer.C
	}
	for i := 0; i < attempts; {
		if err := interrupted(); err != nil {
			return err
		}
		ready := done()
		// A readiness probe may finish just as the owner cancels startup.
		// Never accept a successful predicate after authorization has ended.
		if err := interrupted(); err != nil {
			return err
		}
		if ready {
			return nil
		}
		if i == attempts-1 {
			break
		}
		select {
		case <-ctx.Done():
			return interrupted()
		case <-exited:
			return interrupted()
		case <-early:
			early = nil
		case <-ticker.C:
			early = nil
			i++
		}
	}
	if err := interrupted(); err != nil {
		return err
	}
	return errPollTimeout
}

// WaitForSwayIPCSocket checks the exact managed runtime directory rather
// than globbing across its path components. File lookalikes and symlinks do
// not demonstrate that the compositor created an IPC socket.
func WaitForSwayIPCSocket(ctx context.Context, process *SessionProcess, dir string, attempts int, interval time.Duration) error {
	err := pollCondition(ctx, process, attempts, interval, func() bool { return swaySocketPath(ctx, dir, process) != "" })
	if errors.Is(err, errPollTimeout) {
		return fmt.Errorf("sway IPC socket in %s did not appear within %s", dir, time.Duration(attempts)*interval)
	}
	return err
}

// WaitForSocket requires a listening Unix socket at the managed runtime path.
func WaitForSocket(ctx context.Context, process *SessionProcess, path string, attempts int, interval time.Duration) error {
	err := pollCondition(ctx, process, attempts, interval, func() bool { return listeningUnixSocket(ctx, path, process) })
	if errors.Is(err, errPollTimeout) {
		return fmt.Errorf("socket %s did not appear within %s", path, time.Duration(attempts)*interval)
	}
	return err
}

// SwaySocketPath finds a listening IPC socket in the managed runtime directory.
func SwaySocketPath(dir string, process *SessionProcess) string {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	return swaySocketPath(ctx, dir, process)
}

func swaySocketPath(ctx context.Context, dir string, process *SessionProcess) string {
	// xdgDir is a literal managed path. A glob would interpret brackets and
	// wildcards in its ancestors and could select another session's socket.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "sway-ipc.") || !strings.HasSuffix(name, ".sock") || len(name) <= len("sway-ipc..sock") {
			continue
		}
		// Never follow a symlink into another desktop or select a regular
		// file that merely resembles a managed Sway IPC socket.
		path := filepath.Join(dir, name)
		if entry.Type()&os.ModeSocket != 0 && listeningUnixSocket(ctx, path, process) {
			return path
		}
	}
	return ""
}

func listeningUnixSocket(ctx context.Context, path string, process *SessionProcess) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	dialer := net.Dialer{Timeout: 50 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return false
	}
	defer conn.Close()
	if process == nil {
		return true
	}
	socket, ok := conn.(*net.UnixConn)
	if !ok || !managedSocketPeerMatches(socket, process.PID()) {
		return false
	}
	select {
	case <-process.waitDone:
		return false
	default:
		return true
	}
}

func managedSocketPeerMatches(socket *net.UnixConn, pid int) bool {
	raw, err := socket.SyscallConn()
	if err != nil {
		return false
	}
	var peer *unix.Ucred
	var peerErr error
	err = raw.Control(func(fd uintptr) {
		peer, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	return err == nil && peerErr == nil && peer != nil && int(peer.Pid) == pid
}
