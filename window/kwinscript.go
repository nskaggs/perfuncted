// KWin scripting backend for KDE Plasma Wayland.
//
// On KDE Wayland, neither ext_foreign_toplevel_list_v1 nor
// zwlr_foreign_toplevel_manager_v1 is advertised. The compositor's scripting
// engine (org.kde.kwin.Scripting) is the only API that exposes the full
// internal window model, including native Wayland windows invisible to EWMH.
//
// Each operation:
//  1. Registers a PID-scoped temporary D-Bus name so the script can call back.
//  2. Writes a small JS snippet to a temp file.
//  3. Calls org.kde.kwin.Scripting.loadScript — KWin runs it inside the compositor.
//  4. The script delivers data via callDBus to our registered ReportWindows method.
//  5. We parse, unregister, and delete the temp file.
//
// KWin scripts run inside the compositor process with no user consent dialog.
// This is KDE's official, intended automation interface.
//go:build linux
// +build linux

package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
)

var _ Manager = (*KWinScriptManager)(nil)

const (
	kwinScriptSvc   = "org.kde.KWin"
	kwinScriptPath  = dbus.ObjectPath("/Scripting")
	kwinScriptIface = "org.kde.kwin.Scripting"

	kwinResultFallbackTimeout = 5 * time.Second
)

var kwinScriptSequence uint64

// KWinScriptManager implements Manager for KDE Plasma Wayland.
type KWinScriptManager struct {
	conn *dbus.Conn
}

// NewKWinScriptManagerForBus returns a KWinScriptManager for the session bus
// at addr if the KWin scripting interface is accessible.
func NewKWinScriptManagerForBus(addr string) (*KWinScriptManager, error) {
	return NewKWinScriptManagerForBusContext(context.Background(), addr)
}

// NewKWinScriptManagerForBusContext verifies the KWin scripting interface
// while honoring ctx during session-bus setup and introspection.
func NewKWinScriptManagerForBusContext(ctx context.Context, addr string) (*KWinScriptManager, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if addr == "" {
		return nil, fmt.Errorf("window/kwinscript: D-Bus session unset")
	}
	conn, err := dbusutil.SessionBusAddressContext(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("window/kwinscript: D-Bus: %w", err)
	}
	manager := &KWinScriptManager{conn: conn}
	if err := manager.Sync(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return manager, nil
}

// pfReceiver is the temporary D-Bus object that KWin scripts call back into.
type pfReceiver struct{ ch chan string }

func (r *pfReceiver) ReportWindows(data string) *dbus.Error {
	select {
	case r.ch <- data:
	default:
	}
	return nil
}

func writeKWinScript(buildJS func(svc string) string, svc string) (string, error) {
	f, err := os.CreateTemp("", "pf-kwin-*.js")
	if err != nil {
		return "", fmt.Errorf("window/kwinscript: temp file: %w", err)
	}
	path := f.Name()
	if _, err := f.WriteString(buildJS(svc)); err != nil {
		return "", errors.Join(
			fmt.Errorf("window/kwinscript: write temp file: %w", err),
			f.Close(),
			os.Remove(path),
		)
	}
	if err := f.Close(); err != nil {
		return "", errors.Join(fmt.Errorf("window/kwinscript: close temp file: %w", err), os.Remove(path))
	}
	return path, nil
}

// runScript registers a temporary D-Bus name, writes js to a temp file, loads
// it into KWin, waits for the script to call ReportWindows, and returns the
// delivered string. Cleans up the name and file on return.
//
// The JS snippet must contain exactly one callDBus call:
//
//	callDBus(svc, '/', svc, 'ReportWindows', <result string>);
//
// where svc is the value passed to buildJS.
func (k *KWinScriptManager) runScript(ctx context.Context, buildJS func(svc string) string) (result string, resultErr error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if k == nil || k.conn == nil {
		return "", fmt.Errorf("window/kwinscript: backend not initialised")
	}

	svc := fmt.Sprintf("org.kde.pflist%d_%d", os.Getpid(), atomic.AddUint64(&kwinScriptSequence, 1))

	if err := requestKWinName(ctx, k.conn, svc); err != nil {
		return "", err
	}
	defer func() {
		if _, err := k.conn.ReleaseName(svc); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("window/kwinscript: release D-Bus name: %w", err))
		}
	}()

	recv := &pfReceiver{ch: make(chan string, 1)}
	err := k.conn.Export(recv, "/", svc)
	if err != nil {
		return "", fmt.Errorf("window/kwinscript: Export: %w", err)
	}
	defer func() {
		if exportErr := k.conn.Export(nil, "/", svc); exportErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("window/kwinscript: unexport callback: %w", exportErr))
		}
	}()

	scriptPath, err := writeKWinScript(buildJS, svc)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := os.Remove(scriptPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, fmt.Errorf("window/kwinscript: remove temp script: %w", err))
		}
	}()

	scr := k.conn.Object(kwinScriptSvc, kwinScriptPath)
	// loadScript registers the script inside KWin's scripting engine for the
	// rest of the compositor's lifetime; deleting the temp file does not
	// remove it. Use an explicit unique plugin name so the deferred
	// unloadScript below can find and remove it again — without this, every
	// operation leaks one loaded script (and polling callers accumulate
	// thousands of them).
	plugin := fmt.Sprintf("pf_%d_%d", os.Getpid(), atomic.AddUint64(&kwinScriptSequence, 1))
	load := scr.CallWithContext(ctx, kwinScriptIface+".loadScript", 0, scriptPath, plugin)
	defer func() {
		if err := unloadKWinScript(ctx, scr, plugin, load.Err); err != nil {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	var scriptID int
	if err := load.Store(&scriptID); err != nil {
		return "", fmt.Errorf("window/kwinscript: loadScript: %w", err)
	}
	// start() triggers the scripting engine to execute loaded scripts.
	// Without this call the script is registered but never runs.
	if err := scr.CallWithContext(ctx, kwinScriptIface+".start", 0).Err; err != nil {
		return "", fmt.Errorf("window/kwinscript: start: %w", err)
	}

	return waitForKWinResult(ctx, recv, scriptID)
}

func unloadKWinScript(ctx context.Context, scripting dbus.BusObject, plugin string, loadErr error) error {
	// A canceled reply can leave a registered script. An explicit provider
	// rejection needs no unload.
	if loadErr != nil && !errors.Is(loadErr, context.Canceled) && !errors.Is(loadErr, context.DeadlineExceeded) {
		return nil
	}
	unloadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := scripting.CallWithContext(unloadCtx, kwinScriptIface+".unloadScript", 0, plugin).Err; err != nil {
		return fmt.Errorf("window/kwinscript: unloadScript %s: %w", plugin, err)
	}
	return nil
}

func requestKWinName(ctx context.Context, conn *dbus.Conn, svc string) error {
	var rawReply uint32
	if err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.RequestName", 0, svc, dbus.NameFlagDoNotQueue).Store(&rawReply); err != nil {
		return fmt.Errorf("window/kwinscript: RequestName: %w", err)
	}
	if dbus.RequestNameReply(rawReply) != dbus.RequestNameReplyPrimaryOwner {
		return fmt.Errorf("window/kwinscript: D-Bus name %s already taken", svc)
	}
	return nil
}

func waitForKWinResult(ctx context.Context, recv *pfReceiver, scriptID int) (string, error) {
	ctx = contextutil.Default(ctx)
	// A callback ready at the same time as cancellation must never win a
	// select race and be reported as an authoritative desktop observation.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	waitCtx, cancel := kwinResultContext(ctx)
	defer cancel()
	select {
	case <-waitCtx.Done():
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return "", fmt.Errorf("window/kwinscript: timeout — script %d did not call back (is KWin scripting enabled?)", scriptID)
	case data := <-recv.ch:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return data, nil
	}
}

func kwinResultContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return contextutil.WithTimeoutFallback(ctx, kwinResultFallbackTimeout)
}

type kwinWindowRow struct {
	ID            string  `json:"id"`
	Title         string  `json:"title"`
	AppID         string  `json:"app_id"`
	Class         string  `json:"class"`
	PID           int32   `json:"pid"`
	X             float64 `json:"x"`
	Y             float64 `json:"y"`
	Width         float64 `json:"width"`
	Height        float64 `json:"height"`
	Active        bool    `json:"active"`
	Minimized     bool    `json:"minimized"`
	Maximized     bool    `json:"maximized"`
	Fullscreen    bool    `json:"fullscreen"`
	KeepAbove     bool    `json:"keep_above"`
	KeepBelow     bool    `json:"keep_below"`
	Shaded        bool    `json:"shaded"`
	Shadeable     bool    `json:"shadeable"`
	OnAllDesktops bool    `json:"on_all_desktops"`
	DesktopIDs    string  `json:"desktop_ids"`
	Tiled         bool    `json:"tiled"`
}

func parseKWinWindowList(data string) ([]Info, error) {
	var rows []kwinWindowRow
	if err := json.Unmarshal([]byte(data), &rows); err != nil {
		return nil, fmt.Errorf("window/kwinscript: parse window list: %w", err)
	}
	if rows == nil {
		return nil, fmt.Errorf("window/kwinscript: window list response must be a JSON array")
	}
	// JSON null decodes into scalar zero values, but KWin may emit null
	// for non-finite coordinates. Preserve omitted fields for legacy providers
	// while refusing explicit null instead of inventing ownership, focus,
	// geometry, or other compositor state.
	var rawRows []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &rawRows); err != nil {
		return nil, fmt.Errorf("window/kwinscript: parse raw geometry: %w", err)
	}
	for i, fields := range rawRows {
		for _, name := range []string{"x", "y", "width", "height", "pid", "active", "minimized", "maximized", "fullscreen", "keep_above", "keep_below", "shaded", "shadeable", "on_all_desktops", "desktop_ids", "tiled"} {
			if string(fields[name]) == "null" {
				return nil, fmt.Errorf("window/kwinscript: window %q has null state %s", rows[i].ID, name)
			}
		}
	}
	infos := make([]Info, 0, len(rows))
	seenIDs := make(map[string]struct{}, len(rows))
	activeCount := 0
	for _, row := range rows {
		if row.PID < 0 {
			return nil, fmt.Errorf("window/kwinscript: window %q has negative process ID %d", row.ID, row.PID)
		}
		if row.Active {
			activeCount++
			if activeCount > 1 {
				return nil, fmt.Errorf("window/kwinscript: multiple windows reported active")
			}
		}
		if strings.TrimSpace(row.ID) == "" {
			return nil, fmt.Errorf("window/kwinscript: window list contains empty ID")
		}
		if _, exists := seenIDs[row.ID]; exists {
			return nil, fmt.Errorf("window/kwinscript: duplicate window identity %q", row.ID)
		}
		seenIDs[row.ID] = struct{}{}
		info, err := parseKWinWindowRow(row)
		if err != nil {
			return nil, err
		}
		infos = append(infos, info)
	}
	return infos, nil
}

func parseKWinWindowRow(row kwinWindowRow) (Info, error) {
	x, err := kwinGeometryInt(row.X, "x")
	if err != nil {
		return Info{}, fmt.Errorf("window/kwinscript: window %q: %w", row.ID, err)
	}
	y, err := kwinGeometryInt(row.Y, "y")
	if err != nil {
		return Info{}, fmt.Errorf("window/kwinscript: window %q: %w", row.ID, err)
	}
	width, err := kwinGeometryInt(row.Width, "width")
	if err != nil {
		return Info{}, fmt.Errorf("window/kwinscript: window %q: %w", row.ID, err)
	}
	height, err := kwinGeometryInt(row.Height, "height")
	if err != nil {
		return Info{}, fmt.Errorf("window/kwinscript: window %q: %w", row.ID, err)
	}
	if width < 0 || height < 0 {
		return Info{}, fmt.Errorf("window/kwinscript: window %q has negative dimensions %dx%d", row.ID, width, height)
	}
	info := Info{
		NativeID:      row.ID,
		Title:         row.Title,
		AppID:         row.AppID,
		Class:         row.Class,
		PID:           row.PID,
		X:             x,
		Y:             y,
		W:             width,
		H:             height,
		Active:        row.Active,
		Minimized:     row.Minimized,
		Maximized:     row.Maximized,
		Fullscreen:    row.Fullscreen,
		KeepAbove:     row.KeepAbove,
		KeepBelow:     row.KeepBelow,
		Shaded:        row.Shaded,
		Shadeable:     row.Shadeable,
		OnAllDesktops: row.OnAllDesktops,
		DesktopIDs:    row.DesktopIDs,
		Tiled:         row.Tiled,
	}
	if id, err := numericID(info.NativeID); err == nil {
		info.ID = id
	}
	return info, nil
}

func kwinGeometryInt(value float64, name string) (int, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("geometry %s is not finite", name)
	}
	maxInt := int(^uint(0) >> 1)
	minInt := -maxInt - 1
	if value < float64(minInt) || value >= float64(maxInt)+1 {
		return 0, fmt.Errorf("geometry %s %g exceeds int range", name, value)
	}
	return int(value), nil
}

// List returns windows reported by KWin scripting.
func (k *KWinScriptManager) List(ctx context.Context) ([]Info, error) {
	var out []Info
	for win, err := range k.IterateWindows(ctx) {
		if err != nil {
			return nil, err
		}
		out = append(out, win)
	}
	return out, nil
}

// IterateWindows returns an iterator over all top-level windows.
func (k *KWinScriptManager) IterateWindows(ctx context.Context) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		ctx = contextutil.Default(ctx)
		data, err := k.runScript(ctx, func(svc string) string {
			return fmt.Sprintf(`
var listFunc = (typeof workspace.windowList === "function") ? workspace.windowList : workspace.clientList;
var wins = listFunc();
var focus = (typeof workspace.activeWindow !== 'undefined') ? workspace.activeWindow : workspace.activeClient;
var focusID = focus ? String((typeof focus.internalId !== 'undefined') ? focus.internalId : focus.windowId) : null;
var rows = [];
for (var i = 0; i < wins.length; i++) {
    var w = wins[i];
    if (w.normalWindow) {
        var g = w.frameGeometry;
        var id = (typeof w.internalId !== 'undefined') ? w.internalId : w.windowId;
        var desktops = [];
        if (w.desktops) {
            for (var di = 0; di < w.desktops.length; di++) {
                desktops.push(String(w.desktops[di].id));
            }
        }
        rows.push({id: String(id), title: String(w.caption || ''), app_id: String(w.resourceName || ''),
            class: String(w.resourceClass || ''), pid: Number(w.pid) || 0, active: String(id) === focusID,
            x: Number(g.x), y: Number(g.y), width: Number(g.width), height: Number(g.height),
            minimized: !!w.minimized, maximized: Number(w.maximizeMode) === 3, fullscreen: !!w.fullScreen,
            keep_above: !!w.keepAbove, keep_below: !!w.keepBelow, shaded: !!w.shade, shadeable: !!w.shadeable,
            on_all_desktops: !!w.onAllDesktops, desktop_ids: desktops.join(','), tiled: !!w.tile});
    }
}
callDBus(%q, '/', %q, 'ReportWindows', JSON.stringify(rows));
`, svc, svc)
		})
		if err != nil {
			yield(Info{}, err)
			return
		}

		infos, err := parseKWinWindowList(data)
		if err != nil {
			yield(Info{}, err)
			return
		}
		for _, info := range infos {
			// KWin delivers all windows in one callback. The consumer can
			// revoke access while traversing that result; never expose any
			// subsequent window after the cancellation boundary.
			if err := ctx.Err(); err != nil {
				yield(Info{}, err)
				return
			}
			if !yield(info, nil) {
				return
			}
		}
	}
}

const kwinScriptErrorPrefix = "__pf_error__:"

// kwinScriptFoundResult is what a handle-based script reports once it has
// located the window. Presence of the handle, not window data, decides whether
// the action ran.
const kwinScriptFoundResult = "__pf_found__"

// ActiveTitle returns the caption of the currently focused window.
func (k *KWinScriptManager) ActiveTitle(ctx context.Context) (string, error) {
	return k.runScript(ctx, func(svc string) string {
		return "\nvar w = (typeof workspace.activeWindow !== 'undefined') ? workspace.activeWindow : workspace.activeClient;\ncallDBus('" + svc + "', '/', '" + svc + "', 'ReportWindows', w ? w.caption : '');\n"
	})
}

// Close closes the private D-Bus connection owned by the manager.
func (k *KWinScriptManager) Close() error {
	if k == nil || k.conn == nil {
		return nil
	}
	return k.conn.Close()
}

// Sync verifies that the KWin scripting connection is usable.
func (k *KWinScriptManager) Sync(ctx context.Context) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/kwinscript: sync canceled: %w", err)
	}
	if k == nil || k.conn == nil {
		return fmt.Errorf("window/kwinscript: backend not initialised")
	}
	var intro string
	obj := k.conn.Object(kwinScriptSvc, kwinScriptPath)
	if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Introspectable.Introspect", 0).Store(&intro); err != nil {
		return fmt.Errorf("window/kwinscript: KWin Scripting not on session bus: %w", err)
	}
	if !strings.Contains(intro, kwinScriptIface) {
		return fmt.Errorf("window/kwinscript: %s interface absent", kwinScriptIface)
	}
	return ctx.Err()
}

// SupportedOperations returns operations supported by KWin scripting.
func (k *KWinScriptManager) SupportedOperations() []string {
	return []string{
		"discover",
		"info",
		"active-title",
		"activate",
		"move",
		"resize",
		"close",
		"minimize",
		"maximize",
		"restore",
		"fullscreen",
		"unfullscreen",
		"list-desktops",
		"switch-desktop",
		"set-window-desktop",
		"keep-above",
		"keep-below",
		"shade-when-supported",
		"tile-window",
		"float-window",
		"cursor-position",
	}
}

// --- Handle-based operations ---

func kwinFindByIDScript(id, svc, actionJS string) string {
	return fmt.Sprintf(`
var listFunc = (typeof workspace.windowList === "function") ? workspace.windowList : workspace.clientList;
var wins = listFunc();
var found = '';
var targetId = %s;
try {
    for (var i = 0; i < wins.length; i++) {
        var w = wins[i];
        var wid = (typeof w.internalId !== 'undefined') ? w.internalId : w.windowId;
        if (String(wid) === targetId) {
            found = %q;
            %s
            break;
        }
    }
} catch(e) {
    found = %q + String(e);
}
callDBus('%s', '/', '%s', 'ReportWindows', found);
`, strconv.Quote(id), kwinScriptFoundResult, actionJS, kwinScriptErrorPrefix, svc, svc)
}

// kwinActionResultByID maps the script's outcome for a handle-based operation.
// The script reports whether it located the window separately from any window
// data, so an untitled window is never mistaken for a missing one.
func kwinActionResultByID(id, result string) error {
	if strings.HasPrefix(result, kwinScriptErrorPrefix) {
		return fmt.Errorf(
			"window/kwinscript: action on id=%q failed: %s",
			id,
			strings.TrimPrefix(result, kwinScriptErrorPrefix),
		)
	}
	switch result {
	case kwinScriptFoundResult:
		return nil
	case "":
		return ErrWindowNotFound
	default:
		return fmt.Errorf("window/kwinscript: unexpected action result for id=%q", id)
	}
}

// ActivateByID focuses the window identified by id.
func (k *KWinScriptManager) ActivateByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(svc string) string {
		return kwinFindByIDScript(id, svc,
			"w.minimized = false;\n            (typeof workspace.activateWindow === \"function\") ? workspace.activateWindow(w) : workspace.activeWindow = w;")
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// MoveByID positions the window identified by id.
func (k *KWinScriptManager) MoveByID(ctx context.Context, id string, x, y int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidatePosition(x, y); err != nil {
		return err
	}
	result, err := k.runScript(ctx, func(svc string) string {
		return kwinFindByIDScript(id, svc, kwinMoveAction(x, y))
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

func kwinMoveAction(x, y int) string {
	return "var g = w.frameGeometry;\n            w.frameGeometry = {x: " + strconv.Itoa(x) + ", y: " + strconv.Itoa(y) + ", width: Math.round(g.width), height: Math.round(g.height)};"
}

// ResizeByID resizes the window identified by id.
func (k *KWinScriptManager) ResizeByID(ctx context.Context, id string, width, height int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateSize(width, height); err != nil {
		return err
	}
	result, err := k.runScript(ctx, func(svc string) string {
		action := "var g = w.frameGeometry;\n            w.frameGeometry = {x: Math.round(g.x), y: Math.round(g.y), width: " + strconv.Itoa(width) + ", height: " + strconv.Itoa(height) + "};"
		return kwinFindByIDScript(id, svc, action)
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// CloseWindowByID closes the window identified by id.
func (k *KWinScriptManager) CloseWindowByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(svc string) string {
		return kwinFindByIDScript(id, svc, "w.closeWindow();")
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// MinimizeByID minimizes the window identified by id.
func (k *KWinScriptManager) MinimizeByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(svc string) string {
		return kwinFindByIDScript(id, svc, "w.minimized = true;")
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// MaximizeByID maximizes the window identified by id.
func (k *KWinScriptManager) MaximizeByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(svc string) string {
		return kwinFindByIDScript(id, svc, "w.setMaximize(true, true);")
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// FullscreenByID requests full screen on the exact KWin window ID.
// KWin may reject windows that are not fullscreenable; callers should
// re-query window.Info when they need confirmation.
func (k *KWinScriptManager) FullscreenByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(svc string) string {
		return kwinFindByIDScript(id, svc, "if (!w.fullScreenable) { throw new Error('window cannot be fullscreened'); } w.fullScreen = true;")
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// UnfullscreenByID clears the full-screen state of the exact KWin window.
func (k *KWinScriptManager) UnfullscreenByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(svc string) string {
		return kwinFindByIDScript(id, svc, "w.fullScreen = false;")
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// RestoreByID restores the window identified by id.
func (k *KWinScriptManager) RestoreByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(svc string) string {
		return kwinFindByIDScript(id, svc, "w.setMaximize(false, false); w.minimized = false;")
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// InfoByID returns fresh information for the window identified by id.
func (k *KWinScriptManager) InfoByID(ctx context.Context, id string) (Info, error) {
	for info, err := range k.IterateWindows(ctx) {
		if err != nil {
			return Info{}, err
		}
		if info.StableID() == id {
			return info, nil
		}
	}
	return Info{}, ErrWindowNotFound
}
