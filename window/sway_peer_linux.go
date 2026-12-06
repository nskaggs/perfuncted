package window

import (
	"context"
	"net"

	"golang.org/x/sys/unix"
)

// probeSwayOnWaylandPeer accepts an explicit IPC socket only when the
// kernel identifies its server as the same process as the Wayland server.
// A valid tree then provides both Sway identification and the startup snapshot.
func probeSwayOnWaylandPeer(ctx context.Context, ipc, wayland string, keepConnection bool) *SwayManager {
	if ipc == "" || wayland == "" || ipc == wayland {
		return nil
	}
	display, err := swayDialContext(ctx, "unix", wayland)
	if err != nil {
		return nil
	}
	defer display.Close()
	displayPeer, ok := swaySocketPeer(display)
	if !ok {
		return nil
	}
	conn, err := swayDialContext(ctx, "unix", ipc)
	if err != nil {
		return nil
	}
	defer func() {
		if conn != nil {
			_ = conn.Close()
		}
	}()
	if peer, ok := swaySocketPeer(conn); !ok || peer != displayPeer {
		return nil
	}
	body, err := swayQueryConnContext(ctx, conn, swayMsgGetTree, "")
	if err != nil {
		return nil
	}
	tree, err := parseSwayTree(body)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	manager := &SwayManager{sock: ipc}
	manager.initialTree.Store(tree)
	if keepConnection {
		manager.conn = conn
		conn = nil
	}
	return manager
}

func swaySocketPeer(conn net.Conn) (unix.Ucred, bool) {
	socket, ok := conn.(*net.UnixConn)
	if !ok {
		return unix.Ucred{}, false
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return unix.Ucred{}, false
	}
	var peer *unix.Ucred
	var peerErr error
	err = raw.Control(func(fd uintptr) {
		peer, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil || peerErr != nil || peer == nil || peer.Pid <= 0 {
		return unix.Ucred{}, false
	}
	return *peer, true
}
