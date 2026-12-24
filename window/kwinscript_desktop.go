//go:build linux

package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"golang.org/x/sys/unix"
)

const (
	kwinDesktopPath  = "/VirtualDesktopManager"
	kwinDesktopIface = "org.kde.KWin.VirtualDesktopManager"
)

func parseKWinDesktops(data string) ([]DesktopInfo, error) {
	var desktops []DesktopInfo
	if err := json.Unmarshal([]byte(data), &desktops); err != nil {
		return nil, fmt.Errorf("window/kwinscript: parse desktops: %w", err)
	}
	if desktops == nil {
		return nil, fmt.Errorf("window/kwinscript: desktop response must be a JSON array")
	}
	// A JSON null current flag decodes into false, possibly fabricating
	// an unambiguous current desktop when the compositor actually supplied
	// an invalid state. Missing flags remain compatible with old providers.
	var rawDesktops []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &rawDesktops); err != nil {
		return nil, fmt.Errorf("window/kwinscript: parse desktop state: %w", err)
	}
	for i, row := range rawDesktops {
		if string(row["current"]) == "null" {
			return nil, fmt.Errorf("window/kwinscript: desktop %d has null current state", i)
		}
	}
	return validateKWinDesktops(desktops)
}

func validateKWinDesktops(desktops []DesktopInfo) ([]DesktopInfo, error) {
	seen := map[string]bool{}
	seenPositions := map[int]bool{}
	currentCount := 0
	for index, d := range desktops {
		if d.ID == "" || seen[d.ID] || d.Position != index+1 || seenPositions[d.Position] {
			return nil, fmt.Errorf("window/kwinscript: invalid or repeated desktop id/position")
		}
		seen[d.ID] = true
		seenPositions[d.Position] = true
		if d.Current {
			currentCount++
		}
	}
	if len(desktops) > 0 && currentCount != 1 {
		return nil, fmt.Errorf("window/kwinscript: expected one current virtual desktop, got %d", currentCount)
	}
	return desktops, nil
}

// ListDesktops reports KWin virtual desktops in their current order.
func (k *KWinScriptManager) ListDesktops(ctx context.Context) ([]DesktopInfo, error) {
	ctx = contextutil.Default(ctx)
	desktops, err := k.desktopProperties(ctx)
	if desktops != nil || err != nil {
		return desktops, err
	}
	if k.deferScriptingCheck {
		if syncErr := k.Sync(ctx); syncErr != nil {
			return nil, syncErr
		}
	}
	data, err := k.runScript(ctx, func(destination, iface string) string {
		return fmt.Sprintf(`
var ds=workspace.desktops || [];
var active=workspace.currentDesktop;
var activeId=active ? String(active.id) : null;
var items=[];
for(var i=0;i<ds.length;i++){
    var d=ds[i];
    items.push({id:String(d.id),name:String(d.name || ''),position:i+1,current:String(d.id)===activeId});
}
callDBus(%q,'/',%q,'ReportWindows',JSON.stringify(items));
`, destination, iface)
	})
	if err != nil {
		return nil, err
	}
	return parseKWinDesktops(data)
}

// desktopProperties reads the list and current ID together. A missing
// interface uses the scripting path for older KWin versions.
//
//nolint:gocyclo // D-Bus property reply decoding and validation retain one desktop inventory observation.
func (k *KWinScriptManager) desktopProperties(ctx context.Context) ([]DesktopInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if k == nil || k.conn == nil {
		return nil, fmt.Errorf("window/kwinscript: backend not initialised")
	}
	obj := k.conn.Object(k.serviceDestination(), kwinDesktopPath)
	reply := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.GetAll", 0,
		kwinDesktopIface)
	if canceled := ctx.Err(); canceled != nil {
		return nil, canceled
	}
	if err := reply.Err; err != nil {
		var replyErr dbus.Error
		if errors.As(err, &replyErr) {
			switch replyErr.Name {
			case "org.freedesktop.DBus.Error.UnknownObject",
				"org.freedesktop.DBus.Error.UnknownInterface",
				"org.freedesktop.DBus.Error.UnknownMethod":
				return nil, nil
			}
		}
		return nil, fmt.Errorf("window/kwinscript: desktop properties: %w", err)
	}
	// Call.Store reconstructs variants in maps, losing the wire signatures
	// of compound values such as the desktop array.
	if len(reply.Body) != 1 {
		return nil, fmt.Errorf("window/kwinscript: invalid desktop properties response")
	}
	props, ok := reply.Body[0].(map[string]dbus.Variant)
	if !ok {
		return nil, fmt.Errorf("window/kwinscript: invalid desktop properties response")
	}
	value, hasDesktops := props["desktops"]
	activeValue, hasCurrent := props["current"]
	if !hasDesktops || !hasCurrent {
		return nil, nil
	}
	activeID, ok := activeValue.Value().(string)
	if !ok {
		return nil, fmt.Errorf("window/kwinscript: invalid current desktop property")
	}
	var rows []struct {
		Position uint32
		ID       string
		Name     string
	}
	switch value.Signature().String() {
	case "a(uss)", "a(iss)":
		if err := value.Store(&rows); err != nil {
			return nil, fmt.Errorf("window/kwinscript: decode desktop properties: %w", err)
		}
	default:
		return nil, nil
	}
	result := make([]DesktopInfo, len(rows))
	for i, row := range rows {
		if uint64(row.Position) != uint64(i) {
			return nil, fmt.Errorf("window/kwinscript: invalid desktop property order")
		}
		result[i] = DesktopInfo{ID: row.ID, Name: row.Name, Position: i + 1, Current: row.ID == activeID}
	}
	return validateKWinDesktops(result)
}

// SwitchDesktop selects an existing KWin virtual desktop by stable ID.
func (k *KWinScriptManager) SwitchDesktop(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("window/kwinscript: empty desktop ID: %w", ErrInvalidArgument)
	}
	ctx = contextutil.Default(ctx)
	if handled, err := k.switchDesktopProperty(ctx, id); handled || err != nil {
		return err
	}
	if k.deferScriptingCheck {
		if err := k.Sync(ctx); err != nil {
			return err
		}
	}
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return fmt.Sprintf(`
var ds=workspace.desktops || [];
var targetId=%s;
var ok=false;
var failure='';
try{
    for(var i=0;i<ds.length;i++){
        if(String(ds[i].id)===targetId){
            workspace.currentDesktop=ds[i];
            ok=true;
            break;
        }
    }
}catch(e){failure=String(e)}
callDBus(%q,'/',%q,'ReportWindows',failure ? %q+failure : (ok ? %q : %q));
`, strconv.Quote(id), destination, iface, kwinScriptErrorPrefix, kwinScriptFoundResult, "__pf_desktop_missing__")
	})
	if err != nil {
		return err
	}
	if result == "__pf_desktop_missing__" {
		return ErrDesktopNotFound
	}
	return kwinActionResultByID(id, result)
}

//nolint:gocyclo // Desktop selection, property mutation and observation must preserve the transaction and reject mismatches.
func (k *KWinScriptManager) switchDesktopProperty(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if k == nil || k.conn == nil {
		return true, fmt.Errorf("window/kwinscript: backend not initialised")
	}
	verifySelection := contextutil.DesktopSwitchObservationRequested(ctx)
	if !verifySelection {
		desktops, err := k.desktopProperties(ctx)
		if desktops == nil || err != nil {
			return false, err
		}
		index := slices.IndexFunc(desktops, func(desktop DesktopInfo) bool { return desktop.ID == id })
		if index < 0 {
			return true, ErrDesktopNotFound
		}
		if desktops[index].Current {
			return true, ctx.Err()
		}
	}

	obj := k.conn.Object(k.serviceDestination(), kwinDesktopPath)
	set := obj.GoWithContext(ctx, "org.freedesktop.DBus.Properties.Set", 0, nil,
		kwinDesktopIface, "current", dbus.MakeVariant(id))
	var observation *dbus.Call
	if verifySelection {
		observation = obj.GoWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, nil,
			kwinDesktopIface, "current")
	}
	set = <-set.Done
	err := set.Err
	if canceled := ctx.Err(); canceled != nil {
		return true, errors.Join(canceled, err)
	}
	if err != nil {
		var replyErr dbus.Error
		if errors.As(err, &replyErr) {
			switch replyErr.Name {
			case "org.freedesktop.DBus.Error.PropertyReadOnly", "org.freedesktop.DBus.Error.UnknownProperty",
				"org.freedesktop.DBus.Error.UnknownObject", "org.freedesktop.DBus.Error.UnknownInterface",
				"org.freedesktop.DBus.Error.UnknownMethod":
				return false, nil
			}
		}
		return true, fmt.Errorf("window/kwinscript: set current desktop: %w", err)
	}

	// The setter can acknowledge an ID that disappeared after the inventory.
	// Read back the current desktop before reporting a completed switch.
	if observation != nil {
		observation = <-observation.Done
		if canceled := ctx.Err(); canceled != nil {
			return true, canceled
		}
		var current dbus.Variant
		if observation.ResponseSequence > set.ResponseSequence && observation.Store(&current) == nil {
			if activeID, ok := current.Value().(string); ok && activeID == id {
				contextutil.RecordDesktopSwitchObservation(ctx)
				return true, nil
			}
		}
	}
	var current dbus.Variant
	if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0,
		kwinDesktopIface, "current").Store(&current); err != nil {
		return true, fmt.Errorf("window/kwinscript: read current desktop: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if activeID, ok := current.Value().(string); !ok || activeID != id {
		if verifySelection && ok {
			// KWin can acknowledge an unknown ID without changing the desktop.
			// Read the inventory only when the requested desktop was not selected.
			desktops, err := k.desktopProperties(ctx)
			if err != nil {
				return true, err
			}
			if desktops != nil && !slices.ContainsFunc(desktops, func(desktop DesktopInfo) bool { return desktop.ID == id }) {
				return true, ErrDesktopNotFound
			}
		}
		return true, fmt.Errorf("window/kwinscript: compositor did not select desktop %q", id)
	}
	contextutil.RecordDesktopSwitchObservation(ctx)
	return true, nil
}

// DesktopAssignmentInfoByID reads the authenticated compositor's assigned desktops.
func (k *KWinScriptManager) DesktopAssignmentInfoByID(ctx context.Context, id string) (Info, error) {
	ctx = contextutil.Default(ctx)
	if k != nil && k.conn != nil && k.desktopOwner != "" && len(id) == 38 && id[0] == '{' && id[37] == '}' {
		fields, err := k.nativeWindowInfo(ctx, id)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Info{}, ctxErr
		}
		if err == nil && fields != nil {
			info, hasIdentity := k.nativeWindowIdentity(id, fields)
			desktops, hasDesktops := fields["desktops"].Value().([]string)
			if hasIdentity && hasDesktops && !slices.ContainsFunc(desktops, func(desktop string) bool {
				return desktop == "" || strings.ContainsRune(desktop, ',')
			}) {
				info.DesktopIDs = strings.Join(desktops, ",")
				return info, nil
			}
		}
	}
	return k.InfoByID(ctx, id)
}

// SetWindowDesktopByID places a window on exactly one existing virtual desktop.
func (k *KWinScriptManager) SetWindowDesktopByID(ctx context.Context, windowID, desktopID string) error {
	if strings.TrimSpace(windowID) == "" || strings.TrimSpace(desktopID) == "" {
		return fmt.Errorf("window/kwinscript: window and desktop IDs must be nonempty: %w", ErrInvalidArgument)
	}
	js := fmt.Sprintf(`
var ds=workspace.desktops || [];
var dest=null;
for(var i=0;i<ds.length;i++){
    if(String(ds[i].id)===%s){dest=ds[i];break}
}
if(!dest){throw new Error('virtual desktop not found')}
w.desktops=[dest];
`, strconv.Quote(desktopID))
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(windowID, destination, iface, js)
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(windowID, result)
}

// SetKeepAboveByID sets the KWin keep-above state for one exact window.
func (k *KWinScriptManager) SetKeepAboveByID(ctx context.Context, id string, on bool) error {
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, fmt.Sprintf("w.keepAbove = %t;", on))
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// SetKeepBelowByID sets the KWin keep-below state for one exact window.
func (k *KWinScriptManager) SetKeepBelowByID(ctx context.Context, id string, on bool) error {
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, fmt.Sprintf("w.keepBelow = %t;", on))
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// CursorPosition obtains the compositor's actual cursor position, which
// uinput and libei cannot read back from their injection device.
func (k *KWinScriptManager) CursorPosition(ctx context.Context) (int, int, error) {
	data, err := k.runScript(ctx, func(destination, iface string) string {
		return fmt.Sprintf(`
var p=workspace.cursorPos;
callDBus(%q,'/',%q,'ReportWindows',JSON.stringify({x:Number(p.x),y:Number(p.y)}));
`, destination, iface)
	})
	if err != nil {
		return 0, 0, err
	}
	var value struct{ X, Y *float64 }
	if decodeErr := json.Unmarshal([]byte(data), &value); decodeErr != nil {
		return 0, 0, fmt.Errorf("window/kwinscript: cursor position: %w", decodeErr)
	}
	if value.X == nil || value.Y == nil {
		return 0, 0, fmt.Errorf("window/kwinscript: cursor position requires numeric x and y")
	}
	if math.IsNaN(*value.X) || math.IsNaN(*value.Y) {
		return 0, 0, fmt.Errorf("window/kwinscript: invalid cursor coordinates")
	}
	x, err := kwinGeometryInt(*value.X, "cursor x")
	if err != nil {
		return 0, 0, err
	}
	y, err := kwinGeometryInt(*value.Y, "cursor y")
	if err != nil {
		return 0, 0, err
	}
	return x, y, nil
}

// SetShadeByID requests real KWin titlebar shading. A compositor that
// disallows shading for this window returns a clear capability error.
func (k *KWinScriptManager) SetShadeByID(ctx context.Context, id string, on bool) error {
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, fmt.Sprintf(
			"if (!w.shadeable) { throw new Error('window is not shadeable in this compositor'); } w.shade = %t;", on))
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// TileWindowByID places a single window into the compositor's existing custom
// tiling layout at a global logical point. It never creates a fake tile by
// resizing a floating window. If KWin has no concrete tile there, fail.
func (k *KWinScriptManager) TileWindowByID(ctx context.Context, id string, x, y int) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("window/kwinscript: empty window ID: %w", ErrInvalidArgument)
	}
	action := fmt.Sprintf(`
if (!w.output || typeof workspace.tilingForScreen !== 'function') {
    throw new Error('KWin does not expose native tiling for this output');
}
var mgr = workspace.tilingForScreen(w.output);
if (!mgr || typeof mgr.bestTileForPosition !== 'function') {
    throw new Error('KWin tiling manager unavailable');
}
var chosen = mgr.bestTileForPosition(%d, %d);
if (!chosen || chosen.isLayout) {
    throw new Error('no concrete KWin tile at requested position');
}
w.tile = chosen;
if (!w.tile) {
    throw new Error('KWin did not associate window with requested tile');
}
`, x, y)
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, action)
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// FloatWindowByID clears the compositor-owned tile assignment, restoring the
// window to floating placement. This is not a substitute for a third-party
// tiling script's own state or rules.
func (k *KWinScriptManager) FloatWindowByID(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("window/kwinscript: empty window ID: %w", ErrInvalidArgument)
	}
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, `w.tile = null;
if (w.tile) { throw new Error('KWin did not release the tile'); }`)
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// openKWinPeer identifies KWin without a registry exchange when the
// Wayland socket and D-Bus owner belong to the same process. The caller uses
// registry discovery when the bounded probe cannot establish that identity.
func openKWinPeer(ctx context.Context, addr, socket string) *KWinScriptManager {
	ctx, cancel := dbusutil.ProbeContext(ctx)
	defer cancel()

	displayFD, display, ok := openDisplayPeer(ctx, socket)
	if !ok {
		return nil
	}
	defer func() { _ = unix.Close(displayFD) }()

	manager, err := openKWinScriptManager(ctx, addr, true)
	if err != nil {
		return nil
	}
	keep := false
	defer func() {
		if !keep {
			_ = manager.Close()
		}
	}()
	owner := displayBusOwner(ctx, manager.conn, kwinScriptSvc, display)
	if owner == "" {
		return nil
	}
	manager.desktopOwner = owner
	keep = true
	return manager
}

// Pin shell commands to the owner of this display, even when a nested
// desktop shares its parent's session bus.
func displayBusOwner(ctx context.Context, conn *dbus.Conn, service string, display unix.Ucred) string {
	bus := conn.BusObject()
	ownerReply := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, service)
	if ownerReply.Err != nil || len(ownerReply.Body) != 1 {
		return ""
	}
	owner, ok := ownerReply.Body[0].(string)
	if !ok || !strings.HasPrefix(owner, ":") {
		return ""
	}
	reply := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetConnectionCredentials", 0, owner)
	if reply.Err != nil || len(reply.Body) != 1 {
		return ""
	}
	credentials, ok := reply.Body[0].(map[string]dbus.Variant)
	if !ok || credentials["ProcessID"].Value() != uint32(display.Pid) || credentials["UnixUserID"].Value() != display.Uid || ctx.Err() != nil {
		return ""
	}
	return owner
}

func (k *KWinScriptManager) serviceDestination() string {
	if k.desktopOwner != "" {
		return k.desktopOwner
	}
	return kwinScriptSvc
}
