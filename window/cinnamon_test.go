//go:build linux

package window

import (
	"net"
	"os"
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestCinnamonDisplayOwner(t *testing.T) {
	ctx, addr, _ := startSyntheticGNOMEEvalBus(t)
	socket := testutil.ShortSocketPath(t, "display")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	rt := env.FromEnviron([]string{"DBUS_SESSION_BUS_ADDRESS=" + addr, "WAYLAND_DISPLAY=" + socket})
	if m, err := openCinnamon(ctx, rt); err == nil || m != nil {
		t.Fatal("opened a non-Cinnamon bus")
	}
	serve := func(provider *syntheticShellEval) *dbus.Conn {
		conn, err := dbusutil.ConnectContext(ctx, addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.Export(provider, "/org/Cinnamon", "org.Cinnamon"); err != nil {
			t.Fatal(err)
		}
		if reply, err := conn.RequestName("org.Cinnamon", dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
			t.Fatalf("Cinnamon service: %v %v", reply, err)
		}
		return conn
	}
	server := serve(&syntheticShellEval{success: true, result: `"ok"`})
	for _, cred := range []unix.Ucred{
		{Pid: int32(os.Getpid() + 1), Uid: uint32(os.Getuid())},
		{Pid: int32(os.Getpid()), Uid: uint32(os.Getuid() + 1)},
	} {
		if displayBusOwner(ctx, server, "org.Cinnamon", cred) != "" {
			t.Fatal("accepted another compositor's bus owner")
		}
	}
	if m, err := openCinnamon(ctx, rt.With("WAYLAND_SOCKET", "3")); err == nil || m != nil {
		t.Fatal("accepted unverified inherited display")
	}
	m, err := openCinnamon(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	replacement := &syntheticShellEval{success: true, result: `"ok"`}
	serve(replacement)
	if _, err := m.List(ctx); err == nil {
		t.Fatal("followed a replacement shell")
	}
	replacement.mu.Lock()
	defer replacement.mu.Unlock()
	if len(replacement.scripts) != 0 {
		t.Fatal("sent an operation to the wrong desktop")
	}
}
