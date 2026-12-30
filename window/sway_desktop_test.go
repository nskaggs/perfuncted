package window

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/swayipc"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

func TestDecodeSwayDesktops(t *testing.T) {
	reply := `[
		{"id":7,"num":2,"name":"2: Notes","visible":true,"focused":false},
		{"id":9,"num":4,"name":"4: Terminal","visible":true,"focused":true}
	]`
	desktops, err := decodeSwayDesktops([]byte(reply), "first")
	if err != nil {
		t.Fatal(err)
	}
	if len(desktops) != 2 {
		t.Fatalf("got %d workspaces, want 2", len(desktops))
	}
	notes, terminal := desktops[0], desktops[1]
	if !strings.HasPrefix(notes.ID, "sway:") || !strings.HasSuffix(notes.ID, "/7") ||
		notes.Name != "2: Notes" || notes.Current || notes.Position != 1 ||
		terminal.Name != "4: Terminal" || !terminal.Current || terminal.Position != 2 {
		t.Fatalf("unexpected workspace inventory: %+v", desktops)
	}
	renamed, err := decodeSwayDesktops([]byte(`[{"id":7,"name":"3: Project","focused":true}]`), "first")
	if err != nil || renamed[0].ID != notes.ID || renamed[0].Name == notes.Name {
		t.Fatalf("renamed workspace = %+v, %v", renamed, err)
	}
	restarted, err := decodeSwayDesktops([]byte(reply), "second")
	if err != nil || restarted[0].ID == notes.ID {
		t.Fatalf("new compositor workspace = %+v, %v", restarted, err)
	}
	empty, err := decodeSwayDesktops([]byte(`[]`), "first")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty compositor inventory = %+v, %v", empty, err)
	}
	for _, invalid := range []string{
		`null`,
		`{"success":false}`,
		`[{"name":"Workspace"}]`,
		`[{"id":7}]`,
		`[{"id":7,"name":"Workspace"},{"id":7,"name":"Another workspace"}]`,
	} {
		if got, err := decodeSwayDesktops([]byte(invalid), "first"); err == nil {
			t.Errorf("decoded invalid reply %s as %+v", invalid, got)
		}
	}
}

func TestSwayWorkspaceHandleSelection(t *testing.T) {
	inventory := swayWorkspaceInventory{}
	target := &swayWorkspaceHandle{inventory: &inventory}
	duplicate := &swayWorkspaceHandle{inventory: &inventory}
	inventory.handles = []*swayWorkspaceHandle{target, duplicate}
	var name [12]byte
	wl.PutUint32(name[:], 6)
	copy(name[4:], "Notes")
	var capabilities [4]byte
	wl.PutUint32(capabilities[:], 1)
	target.Dispatch(1, -1, name[:])
	target.Dispatch(4, -1, capabilities[:])
	if inventory.selectName("Notes") != nil {
		t.Fatal("selected workspace before done")
	}
	inventory.Dispatch(2, -1, nil)
	if inventory.selectName("Notes") != target || !target.canActivate {
		t.Fatal("did not select the unique activation handle")
	}
	revision := inventory.revision
	duplicate.Dispatch(1, -1, name[:])
	duplicate.Dispatch(4, -1, capabilities[:])
	inventory.Dispatch(2, -1, nil)
	if inventory.selectName("Notes") != nil || inventory.revision == revision {
		t.Fatal("duplicate workspace name left selection valid")
	}
	duplicate.Dispatch(5, -1, nil)
	inventory.Dispatch(2, -1, nil)
	if inventory.selectName("Notes") != target {
		t.Fatal("removed handle interfered with selection")
	}
	inventory.Dispatch(3, -1, nil)
	if inventory.selectName("Notes") != nil {
		t.Fatal("selected workspace after manager finished")
	}
}

func TestSwaySwitchDesktopRequiresObservedFocus(t *testing.T) {
	for _, outcome := range []string{"removed", "ignored", "focused"} {
		t.Run(outcome, func(t *testing.T) {
			var committed atomic.Bool
			ipc, finishIPC := serveSwayDesktopTestSocket(t, "ipc", func(conn *net.UnixConn) error {
				const before = `[{"id":7,"name":"Notes"},{"id":9,"name":"Terminal","focused":true}]`
				after := before
				switch outcome {
				case "removed":
					after = `[{"id":9,"name":"Terminal","focused":true}]`
				case "focused":
					after = `[{"id":7,"name":"Notes","focused":true},{"id":9,"name":"Terminal"}]`
				}
				for {
					msg, payload, err := readSwayMessage(conn)
					if err != nil {
						if errors.Is(err, io.EOF) {
							return nil
						}
						return err
					}
					if msg != swayMsgWorkspaces || len(payload) != 0 {
						return fmt.Errorf("unexpected IPC request %d %q", msg, payload)
					}
					reply := before
					if committed.Load() {
						reply = after
					}
					if err := writeSwayMessage(conn, msg, reply); err != nil {
						return err
					}
				}
			})
			display, finishDisplay := serveSwayDesktopTestSocket(t, "wayland", func(conn *net.UnixConn) error {
				return serveSwayDesktopWayland(conn, outcome == "removed", &committed)
			})
			peer := unix.Ucred{Pid: int32(os.Getpid()), Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
			manager := &SwayManager{sock: ipc, displaySocket: display, peer: peer}
			defer manager.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			ctx, observed := contextutil.WithDesktopSwitchObservation(ctx)
			err := manager.SwitchDesktop(ctx, swayDesktopPrefix(swayipc.SessionID(uint32(peer.Pid)))+"7")
			if !committed.Load() {
				t.Errorf("switch did not reach commit: %v", err)
			}
			switch outcome {
			case "removed":
				if !errors.Is(err, ErrDesktopNotFound) || observed() {
					t.Errorf("removed workspace switch = %v, observed=%t", err, observed())
				}
			case "ignored":
				if err == nil || !strings.Contains(err.Error(), "compositor did not select desktop") || observed() {
					t.Errorf("ignored workspace switch = %v, observed=%t", err, observed())
				}
			case "focused":
				if err != nil || !observed() {
					t.Errorf("confirmed workspace switch = %v, observed=%t", err, observed())
				}
			}
			_ = manager.Close()
			finishIPC()
			finishDisplay()
		})
	}
}

func serveSwayDesktopTestSocket(t *testing.T, name string, serve func(*net.UnixConn) error) (string, func()) {
	t.Helper()
	socket := testutil.ShortSocketPath(t, name)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	done := make(chan error, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
			err = serve(conn)
		}
		done <- err
	}()
	return socket, func() {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(4 * time.Second):
			t.Error("synthetic compositor did not finish")
		}
	}
}

func serveSwayDesktopWayland(conn *net.UnixConn, remove bool, committed *atomic.Bool) error {
	const handle = 0xff000000
	var registry, manager uint32
	var activated bool
	for {
		var header [8]byte
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		object, args := wl.Uint32(header[:4]), wl.Uint32(header[4:])
		body := make([]byte, int(args>>16)-8)
		if _, err := io.ReadFull(conn, body); err != nil {
			return err
		}
		switch op := args & 0xffff; {
		case object == 1 && op == 1:
			registry = wl.Uint32(body)
			if err := wireWindowEvent(conn, registry, 0, wireWindowGlobal(42, swayWorkspaceInterface, 1)); err != nil {
				return err
			}
		case object == 1 && op == 0:
			if err := wireWindowEvent(conn, wl.Uint32(body), 0, wireWindowWords(0)); err != nil {
				return err
			}
		case object == registry && op == 0:
			manager = wl.Uint32(body[len(body)-4:])
			if err := wireWindowEvent(conn, manager, 1, wireWindowWords(handle)); err != nil {
				return err
			}
			if err := wireWindowEvent(conn, handle, 1, wireWindowString("Notes")); err != nil {
				return err
			}
			if err := wireWindowEvent(conn, handle, 4, wireWindowWords(1)); err != nil {
				return err
			}
			if err := wireWindowEvent(conn, manager, 2, nil); err != nil {
				return err
			}
		case object == handle && op == 1 && !activated:
			activated = true
			if remove {
				if err := wireWindowEvent(conn, handle, 5, nil); err != nil {
					return err
				}
			}
		case object == manager && op == 0 && activated && !committed.Load():
			committed.Store(true)
		default:
			return fmt.Errorf("unexpected Wayland request for object %d, opcode %d", object, op)
		}
	}
}
