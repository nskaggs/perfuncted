package window

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/swayipc"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

const swayWorkspaceInterface = "ext_workspace_manager_v1"

var workspaceRegistry = compositor.RegistryFilter{Additional: []string{swayWorkspaceInterface}}

// ListDesktops uses the compositor's workspace IDs, scoped to this instance
// because Sway can reuse node IDs after a restart.
func (m *SwayManager) ListDesktops(ctx context.Context) ([]DesktopInfo, error) {
	var session string
	reply, err := m.exchange(ctx, func(ctx context.Context, conn net.Conn) ([]byte, error) {
		session = m.connectionSessionID(conn)
		if session == "" {
			return nil, fmt.Errorf("window/sway: cannot identify workspace session: %w", ErrNotSupported)
		}
		return swayQueryConnContext(ctx, conn, swayMsgWorkspaces, "")
	})
	if err != nil {
		return nil, err
	}
	return decodeSwayDesktops(reply, session)
}

func decodeSwayDesktops(reply []byte, session string) ([]DesktopInfo, error) {
	var rows []struct {
		ID      uint64 `json:"id"`
		Name    string `json:"name"`
		Focused bool   `json:"focused"`
	}
	if err := json.Unmarshal(reply, &rows); err != nil {
		return nil, fmt.Errorf("window/sway: decode workspaces: %w", err)
	}
	if rows == nil {
		return nil, fmt.Errorf("window/sway: expected workspace list")
	}
	desktops := make([]DesktopInfo, 0, len(rows))
	seen := make(map[uint64]struct{}, len(rows))
	prefix := swayDesktopPrefix(session)
	for i, row := range rows {
		if _, duplicate := seen[row.ID]; row.ID == 0 || row.Name == "" || duplicate {
			return nil, fmt.Errorf("window/sway: invalid workspace identity")
		}
		seen[row.ID] = struct{}{}
		id := prefix + strconv.FormatUint(row.ID, 10)
		desktops = append(desktops, DesktopInfo{ID: id, Name: row.Name, Position: i + 1, Current: row.Focused})
	}
	return desktops, nil
}

func swayDesktopPrefix(session string) string {
	digest := sha256.Sum256([]byte(session))
	return fmt.Sprintf("sway:%x/", digest[:16])
}

// SwitchDesktop activates an existing workspace handle. Sway's IPC workspace
// command can create a workspace if its name is no longer present.
func (m *SwayManager) SwitchDesktop(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	desktops, err := m.ListDesktops(ctx)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(desktops, func(d DesktopInfo) bool { return d.ID == id })
	if index < 0 {
		return ErrDesktopNotFound
	}
	target := desktops[index]
	if target.Current {
		contextutil.RecordDesktopSwitchObservation(ctx)
		return nil
	}
	if m.displaySocket == "" || m.peer.Pid <= 0 {
		return ErrNotSupported
	}
	session, err := workspaceRegistry.Globals().OpenContext(ctx, m.displaySocket)
	if err != nil {
		return err
	}
	defer session.Close() //nolint:contextcheck // Release workspace handles even after cancellation.
	pid, err := session.Ctx.PeerPID()
	if err != nil {
		return err
	}
	identity := swayipc.SessionID(pid)
	if pid != uint32(m.peer.Pid) || identity == "" || !strings.HasPrefix(id, swayDesktopPrefix(identity)) {
		return fmt.Errorf("window/sway: compositor session changed: %w", ErrDesktopNotFound)
	}
	if activationErr := m.activateSwayWorkspace(ctx, session, target); activationErr != nil {
		return activationErr
	}
	// A protocol sync acknowledges the request even when the compositor
	// ignored it. Confirm the target on the IPC default seat.
	desktops, err = m.ListDesktops(ctx)
	if err != nil {
		return err
	}
	index = slices.IndexFunc(desktops, func(d DesktopInfo) bool { return d.ID == id })
	if index < 0 {
		return ErrDesktopNotFound
	}
	if !desktops[index].Current {
		return fmt.Errorf("window/sway: compositor did not select desktop %q", id)
	}
	contextutil.RecordDesktopSwitchObservation(ctx)
	return nil
}

func (m *SwayManager) activateSwayWorkspace(ctx context.Context, session *wl.Session, target DesktopInfo) error {
	global := swayWorkspaceGlobal(session)
	if global == 0 {
		return ErrNotSupported
	}
	inventory := swayWorkspaceInventory{}
	session.Ctx.Register(&inventory)
	if err := session.Registry.BindContext(ctx, global, swayWorkspaceInterface, 1, inventory.ID()); err != nil {
		return err
	}
	if err := session.Ctx.DispatchUntilContext(ctx, func() bool { return inventory.ready || inventory.finished }); err != nil {
		return err
	}
	handle := inventory.selectName(target.Name)
	if handle == nil {
		return fmt.Errorf("window/sway: cannot identify workspace handle: %w", ErrDesktopNotFound)
	}
	revision := inventory.revision
	current, err := m.ListDesktops(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(current, func(d DesktopInfo) bool { return d.ID == target.ID && d.Name == target.Name }) {
		return ErrDesktopNotFound
	}
	// Process changes that followed initial enumeration. A removed workspace
	// handle is inert, so a later removal cannot make the request create one.
	if err := session.Ctx.RoundTripContext(ctx); err != nil {
		return err
	}
	if inventory.finished || inventory.revision != revision {
		return ErrDesktopNotFound
	}
	if !handle.canActivate {
		return ErrNotSupported
	}
	var requests [16]byte
	wl.PutUint32(requests[:], handle.ID())
	wl.PutUint32(requests[4:], 8<<16|1) // ext_workspace_handle_v1.activate
	wl.PutUint32(requests[8:], inventory.ID())
	wl.PutUint32(requests[12:], 8<<16) // ext_workspace_manager_v1.commit
	return session.Display.RoundTripAfter(ctx, requests[:], nil)
}

func swayWorkspaceGlobal(session *wl.Session) uint32 {
	for _, global := range session.GlobalsSnapshot() {
		if global.Interface == swayWorkspaceInterface && global.Version >= 1 {
			return global.Name
		}
	}
	return 0
}

type swayWorkspaceInventory struct {
	wl.BaseProxy
	handles  []*swayWorkspaceHandle
	revision uint64
	ready    bool
	finished bool
}

func (w *swayWorkspaceInventory) Dispatch(opcode uint32, _ int, data []byte) {
	switch opcode {
	case 1: // workspace
		ctx, ok := w.Ctx().(*wl.Context)
		if !ok || len(data) != 4 {
			return
		}
		id := wl.Uint32(data)
		handle := &swayWorkspaceHandle{inventory: w}
		ctx.SetProxy(id, handle)
		if handle.ID() != 0 {
			w.handles = append(w.handles, handle)
			w.changed()
		}
	case 2: // done
		w.ready = len(data) == 0
	case 3: // finished
		w.finished = true
	}
}

func (w *swayWorkspaceInventory) changed() {
	w.revision++
	w.ready = false
}

func (w *swayWorkspaceInventory) selectName(name string) *swayWorkspaceHandle {
	if !w.ready || w.finished {
		return nil
	}
	var selected *swayWorkspaceHandle
	for _, handle := range w.handles {
		if handle.removed || handle.name != name {
			continue
		}
		if selected != nil {
			return nil
		}
		selected = handle
	}
	return selected
}

type swayWorkspaceHandle struct {
	wl.BaseProxy
	inventory   *swayWorkspaceInventory
	name        string
	canActivate bool
	removed     bool
}

func (w *swayWorkspaceHandle) Dispatch(opcode uint32, _ int, data []byte) {
	switch opcode {
	case 1: // name
		w.name, _ = parseWaylandString(data)
		w.inventory.changed()
	case 4: // capabilities
		w.canActivate = len(data) == 4 && wl.Uint32(data)&1 != 0
		w.inventory.changed()
	case 5: // removed
		w.removed = true
		w.inventory.changed()
	}
}
