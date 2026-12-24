//go:build linux

package window

import (
	"context"
	"fmt"

	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"golang.org/x/sys/unix"
)

// Muffin implements the Meta.Window API used by the shell evaluator.
type cinnamonManager struct{ *GnomeManager }

func openCinnamon(ctx context.Context, rt env.Runtime) (Manager, error) {
	addr := rt.Get("DBUS_SESSION_BUS_ADDRESS")
	if addr == "" || rt.Get("WAYLAND_SOCKET") != "" {
		return nil, fmt.Errorf("window/cinnamon: need a session bus and named Wayland display")
	}
	ctx, cancel := dbusutil.ProbeContext(ctx)
	defer cancel()
	fd, display, ok := openDisplayPeer(ctx, rt.SocketPath())
	if !ok {
		return nil, fmt.Errorf("window/cinnamon: cannot identify the Wayland compositor")
	}
	defer func() { _ = unix.Close(fd) }()
	conn, err := dbusutil.SessionBusAddressContext(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("window/cinnamon: session bus: %w", err)
	}
	owner := displayBusOwner(ctx, conn, "org.Cinnamon", display)
	if owner == "" {
		_ = conn.Close()
		return nil, fmt.Errorf("window/cinnamon: org.Cinnamon does not own this display")
	}
	manager := &cinnamonManager{&GnomeManager{conn: conn, cinnamonOwner: owner}}
	if err := manager.Sync(ctx); err != nil {
		_ = manager.Close()
		return nil, fmt.Errorf("window/cinnamon: org.Cinnamon.Eval unavailable: %w", err)
	}
	return manager, nil
}

func checkCinnamon(ctx context.Context, rt env.Runtime, kind compositor.Session) probe.Result {
	r := probe.Result{Name: "cinnamon-shell-eval"}
	if kind != compositor.Cinnamon {
		r.Reason = "not a Cinnamon Wayland session"
		return r
	}
	manager, err := openCinnamon(ctx, rt)
	if err != nil {
		r.Reason = err.Error()
		return r
	}
	_ = manager.Close()
	r.Available = true
	r.Reason = "org.Cinnamon.Eval on the active Wayland compositor"
	return r
}
