//go:build linux

package runtime

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// A failed pre-start child must not be registered for reaping or cause a
// shutdown to send signals to an unrelated PID or process group.
func TestManagedSessionProcessDoesNotOwnUnstartedCommand(t *testing.T) {
	if got := NewSessionProcess(nil); got != nil {
		t.Fatalf("nil command created a managed process: %+v", got)
	}
	if got := NewSessionProcess(exec.Command("true")); got != nil {
		t.Fatalf("unstarted command created a managed process: %+v", got)
	}
	var missing *SessionProcess
	missing.Stop(time.Millisecond)
	if err := missing.Wait(context.Background(), errInvalidArgument); err != nil {
		t.Fatalf("nil managed process wait must be complete: %v", err)
	}
}

// A session process with no child must not signal anything, and an
// uninitialized application process handle cannot claim an external group.
func TestUnownedManagedProcessStopHasNoSideEffects(t *testing.T) {
	process := &SessionProcess{}
	process.Stop(time.Millisecond)
	proc := &Group{}
	if err := proc.WaitGroup(context.Background(), errInvalidArgument); err != nil {
		t.Fatalf("unowned process has no group to wait for: %v", err)
	}
}

func TestGroupSignalRetiresMissingGroup(t *testing.T) {
	const missingPID = 1 << 30 // Larger than the Linux pid_max ceiling.
	if err := syscall.Kill(-missingPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Skipf("cannot establish missing pid: %v", err)
	}
	proc := &Group{pid: missingPID}
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if err := proc.Signal(signal); err != nil {
			t.Fatal(err)
		}
		if !proc.Retired() {
			t.Fatalf("missing group still owned after %v", signal)
		}
	}
}

// A process group that has already disappeared must not delay shutdown, and
// callers must supply a context before waiting on an owned process.
func TestManagedProcessWaitGroupMissingOwnerAndInvalidContext(t *testing.T) {
	const missingPID = 1 << 30 // Outside Linux's pid_max range.
	if err := syscall.Kill(-missingPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Skipf("unable to establish absent process group: %v", err)
	}

	p := &Group{pid: missingPID}
	if err := p.WaitGroup(nil, errInvalidArgument); !errors.Is(err, errInvalidArgument) {
		t.Fatalf("nil-context wait = %v, want invalid argument", err)
	}
	if err := p.WaitGroup(context.Background(), errInvalidArgument); err != nil {
		t.Fatalf("already exited group should not block cleanup: %v", err)
	}
	if !p.groupGone {
		t.Fatal("missing group was not retired after wait")
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("owner ended cleanup observation")
	cancel(cause)
	if err := p.WaitGroup(ctx, errInvalidArgument); !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Fatalf("retired group wait acknowledged revoked observation: %v", err)
	}
	if !p.waitGroupTimeout(0) {
		t.Fatal("retired group unexpectedly timed out")
	}
}

// Positive timeout waits for process-exit notification, while zero timeout
// performs a non-blocking inspection and does not consume its channel.
func TestManagedSessionWaitTimeoutZeroAndLateExit(t *testing.T) {
	var missing *SessionProcess
	if !missing.WaitTimeout(time.Second) {
		t.Fatal("missing managed process must be considered complete")
	}
	done := make(chan struct{})
	proc := &SessionProcess{waitDone: done}
	if proc.WaitTimeout(0) {
		t.Fatal("incomplete process treated as exited")
	}
	close(done)
	if !proc.WaitTimeout(0) || !proc.WaitTimeout(time.Second) {
		t.Fatal("completed process did not retain exit readiness")
	}
}
