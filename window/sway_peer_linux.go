package window

import (
	"context"
	"net"

	"github.com/nskaggs/perfuncted/v2/internal/swayipc"
	"golang.org/x/sys/unix"
)

// The display connection authenticates the compositor without any protocol
// traffic. Hold it through the peer comparison. If a local connection is not
// immediately available, leave discovery to the ordinary registry path.
func openDisplayPeer(ctx context.Context, path string) (int, unix.Ucred, bool) {
	if ctx.Err() != nil {
		return -1, unix.Ucred{}, false
	}
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return -1, unix.Ucred{}, false
	}
	if unix.Connect(fd, &unix.SockaddrUnix{Name: path}) == nil {
		if peer, ok := socketPeer(fd); ok && ctx.Err() == nil {
			return fd, peer, true
		}
	}
	_ = unix.Close(fd)
	return -1, unix.Ucred{}, false
}

func socketPeer(fd int) (unix.Ucred, bool) {
	peer, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil || peer == nil || peer.Pid <= 0 {
		return unix.Ucred{}, false
	}
	return *peer, true
}

// probeSwayOnWaylandPeer accepts an explicit IPC socket only when the
// kernel identifies its server as the same process as the Wayland server.
// A valid tree then provides both Sway identification and the startup snapshot.
func probeSwayOnWaylandPeer(ctx context.Context, ipc, wayland string, keepConnection bool) *SwayManager {
	if ipc == "" || wayland == "" || ipc == wayland {
		return nil
	}
	displayFD, displayPeer, ok := openDisplayPeer(ctx, wayland)
	if !ok {
		return nil
	}
	defer func() { _ = unix.Close(displayFD) }()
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
	tree, err := initialSwayTree(body)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	manager := &SwayManager{sock: ipc}
	tree.sessionID = manager.connectionSessionID(conn)
	manager.initialTree.Store(tree)
	if keepConnection {
		manager.conn = conn
		conn = nil
	} else {
		manager.sessionID = ""
	}
	return manager
}

// An IPC session ID comes from the kernel peer and its process start time.
// Read it once per connection, never from the pathname used to dial.
func (m *SwayManager) connectionSessionID(conn net.Conn) string {
	if m.sessionID == "" {
		if peer, ok := swaySocketPeer(conn); ok {
			m.sessionID = swayipc.SessionID(uint32(peer.Pid))
		}
	}
	return m.sessionID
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
	var peer unix.Ucred
	err = raw.Control(func(fd uintptr) { peer, ok = socketPeer(int(fd)) })
	return peer, err == nil && ok
}
