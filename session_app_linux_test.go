//go:build linux

package perfuncted

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	sessionruntime "github.com/nskaggs/perfuncted/v2/internal/runtime"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestApplicationWaitForWindowAfterLauncherExit(t *testing.T) {
	pgid, err := syscall.Getpgid(0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	for _, tc := range []struct {
		name    string
		pid     int32
		failure error
		wantErr error
	}{
		{name: "verified member", pid: int32(os.Getpid())},
		{name: "missing PID", wantErr: context.DeadlineExceeded},
		{name: "unowned PID", pid: 1 << 30, wantErr: context.DeadlineExceeded},
		{name: "failed launcher", pid: int32(os.Getpid()), failure: errors.New("launcher failed"), wantErr: ErrApplicationExited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newHandleWindowManager(window.Info{NativeID: "editor", Title: "Editor", PID: tc.pid})
			session := newSessionForTesting(nil, nil, manager, nil, nil)
			t.Cleanup(func() { _ = session.Close() })
			// Keep this process group out of the session's lifecycle management.
			app := &applicationState{session: session, proc: sessionruntime.NewGroup(nil, pgid), done: done, err: tc.failure}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			found, err := app.WaitForWindow(ctx, window.Match{TitleExact: "Editor"})
			if tc.wantErr != nil {
				if found != nil || !errors.Is(err, tc.wantErr) {
					t.Fatalf("WaitForWindow = %v, %v, want no window and %v", found, err, tc.wantErr)
				}
				return
			}
			if err != nil || found == nil || found.ID().String() != "editor" {
				t.Fatalf("WaitForWindow = %v, %v, want editor window", found, err)
			}
		})
	}
}

// A stale application handle must treat an already vanished owned process
// group as stopped and must never claim to own a subsequent process.
func TestApplicationControlTreatsMissingOwnedProcessGroupAsStopped(t *testing.T) {
	const absentPGID = 1 << 30 // Above the Linux pid_max limit.
	if err := syscall.Kill(-absentPGID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Skipf("cannot establish absent process group: %v", err)
	}
	app := &applicationState{proc: sessionruntime.NewGroup(nil, absentPGID)}
	if err := app.Stop(context.Background()); err != nil {
		t.Fatalf("stopping a vanished owned group must be idempotent: %v", err)
	}
	if err := app.Kill(); err != nil {
		t.Fatalf("killing a vanished owned group must be idempotent: %v", err)
	}
	if !app.proc.Retired() {
		t.Fatal("vanished group not retired from managed process state")
	}
	if app.proc.ContainsPID(int32(absentPGID)) {
		t.Fatal("missing process group claimed PID ownership")
	}
}

func TestSessionStopApplicationNilAndLogPathOwnership(t *testing.T) {
	session := &sessionCore{}
	if err := session.stopApplication(nil); err != nil {
		t.Fatalf("stopping absent application = %v", err)
	}
	if path := session.LogPath(); path != "" {
		t.Fatalf("uninitialized session exposed log path %q", path)
	}
	const owned = "/private/owned-session-logs"
	session.infra = &sessionInfra{logDir: owned}
	if path := session.LogPath(); path != owned {
		t.Fatalf("session log path = %q, want %q", path, owned)
	}
}
