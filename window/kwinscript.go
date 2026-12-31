// KWin scripting backend for KDE Plasma Wayland.
//
// On KDE Wayland, neither ext_foreign_toplevel_list_v1 nor
// zwlr_foreign_toplevel_manager_v1 is advertised. The compositor's scripting
// engine (org.kde.kwin.Scripting) is the only API that exposes the full
// internal window model, including native Wayland windows invisible to EWMH.
//
// Each operation:
//  1. Exports a temporary D-Bus callback for the script's result.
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
	"image"
	"iter"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/jsonutil"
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
	conn                *dbus.Conn
	deferScriptingCheck bool
	desktopOwner        string // Unique bus owner authenticated against the Wayland socket, when available.
}

// NewKWinScriptManagerForBus returns a KWinScriptManager for the session bus
// at addr if the KWin scripting interface is accessible.
func NewKWinScriptManagerForBus(addr string) (*KWinScriptManager, error) {
	return NewKWinScriptManagerForBusContext(context.Background(), addr)
}

// NewKWinScriptManagerForBusContext verifies the KWin scripting interface
// while honoring ctx during session-bus setup and introspection.
func NewKWinScriptManagerForBusContext(ctx context.Context, addr string) (*KWinScriptManager, error) {
	return openKWinScriptManager(ctx, addr, false)
}

func openKWinScriptManager(ctx context.Context, addr string, deferScriptingCheck bool) (*KWinScriptManager, error) {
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
	manager := &KWinScriptManager{conn: conn, deferScriptingCheck: deferScriptingCheck}
	if deferScriptingCheck {
		return manager, nil
	}
	if err := manager.Sync(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return manager, nil
}

type kwinOpenResult struct {
	manager *KWinScriptManager
	err     error
}

func beginKWinWindowOpen(ctx context.Context, addr string) (<-chan kwinOpenResult, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	result := make(chan kwinOpenResult)
	go func() {
		manager, err := openKWinScriptManager(ctx, addr, true)
		select {
		case result <- kwinOpenResult{manager: manager, err: err}:
		case <-ctx.Done():
			if manager != nil {
				_ = manager.Close()
			}
		}
	}()
	return result, cancel
}

func finishKWinWindowOpen(ctx context.Context, addr string, pending <-chan kwinOpenResult) (*KWinScriptManager, error) {
	if pending == nil {
		return openKWinScriptManager(ctx, addr, contextutil.VirtualDesktopStartup(ctx) || contextutil.KWinWindowCommandStartup(ctx))
	}
	select {
	case result := <-pending:
		if err := ctx.Err(); err != nil {
			if result.manager != nil {
				_ = result.manager.Close()
			}
			return nil, err
		}
		return result.manager, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// pfReceiver is the temporary D-Bus object that KWin scripts call back into.
type pfReceiver struct {
	ch        chan string
	once      sync.Once
	owner     string
	selection *kwinScriptSelection
	close     *kwinCloseObservation
	workflow  *kwinWorkflow
}

type kwinCloseObservation struct {
	id       string
	start    func() time.Time
	removed  chan struct{}
	verified bool
}

const kwinObservingClose = "__pf_observing_close__:"

func (r *pfReceiver) ReportWindowClosed(sender dbus.Sender, id string) *dbus.Error {
	if string(sender) != r.owner || r.close == nil || id != r.close.id {
		return dbus.NewError("org.freedesktop.DBus.Error.AccessDenied", []any{"unexpected KWin close report"})
	}
	select {
	case r.close.removed <- struct{}{}:
	default:
	}
	return nil
}

// The removal report remains authoritative within the original verification
// budget, including when it arrives during an independent liveness check.
func (o *kwinCloseObservation) waitRemoval(ctx context.Context, timer *time.Timer, deadline time.Time) bool {
	select {
	case <-ctx.Done():
		return true
	case <-timer.C:
		return false
	case <-o.removed:
		o.verified = ctx.Err() == nil && time.Now().Before(deadline)
		return true
	}
}

func (o *kwinCloseObservation) verify(ctx context.Context, k *KWinScriptManager, done chan *dbus.Call) {
	const grace = 50 * time.Millisecond
	deadline := o.start()
	start := time.Now()
	timer := time.NewTimer(min(deadline.Sub(start), grace))
	defer timer.Stop()
	if o.waitRemoval(ctx, timer, deadline) || k.desktopOwner == "" {
		return
	}
	// Keep listening only while the pinned compositor confirms the same
	// normal window. Leave time for independent verification on every exit.
	if outer, ok := ctx.Deadline(); ok && outer.Before(deadline) {
		deadline = outer
	}
	// Until the observation ends, each liveness query targets the same
	// compositor and UUID. Give every send its own serial and reply.
	query := dbus.Message{
		Type: dbus.TypeMethodCall,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldDestination: dbus.MakeVariant(k.desktopOwner),
			dbus.FieldPath:        dbus.MakeVariant(dbus.ObjectPath("/KWin")),
			dbus.FieldInterface:   dbus.MakeVariant("org.kde.KWin"),
			dbus.FieldMember:      dbus.MakeVariant("getWindowInfo"),
			dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf(o.id)),
		},
		Body: []any{o.id},
	}
	for ctx.Err() == nil && time.Until(deadline) > 2*grace {
		probe, cancel := context.WithTimeout(ctx, grace)
		msg := query
		reply := <-k.conn.SendWithContext(probe, &msg, done).Done
		fields, err := kwinWindowReply(probe, o.id, reply)
		cancel()
		if err != nil || fields == nil || time.Until(deadline) <= 2*grace {
			return
		}
		// A compositor can omit the signal. Limit the added delay to a
		// small fraction of elapsed time, capped at the initial grace period.
		timer.Reset(min(time.Since(start)/11, grace))
		if o.waitRemoval(ctx, timer, deadline) {
			return
		}
	}
}

type kwinScriptSelection struct {
	choose  func(owner, data string) (string, error)
	started atomic.Bool
	ready   atomic.Bool
	err     error
}

// SelectWindows returns the IDs chosen in Go from the first authentic snapshot.
// KWin's reply callback runs a second snapshot only after that selection.
func (r *pfReceiver) SelectWindows(sender dbus.Sender, data string) (string, *dbus.Error) {
	if string(sender) != r.owner {
		return "", dbus.NewError("org.freedesktop.DBus.Error.AccessDenied", []any{"unexpected KWin callback sender"})
	}
	selection := r.selection
	if selection == nil || !selection.started.CompareAndSwap(false, true) {
		return "", dbus.NewError("org.freedesktop.DBus.Error.Failed", []any{"unexpected KWin window discovery"})
	}
	ids, err := selection.choose(r.owner, data)
	selection.err = err
	selection.ready.Store(true)
	if err != nil {
		return "{}", nil
	}
	return ids, nil
}

// ReportWindows accepts the first callback from the compositor instance
// selected for this transaction. Other bus peers cannot forge snapshots.
func (r *pfReceiver) ReportWindows(sender dbus.Sender, data string) *dbus.Error {
	if string(sender) != r.owner {
		return dbus.NewError("org.freedesktop.DBus.Error.AccessDenied", []any{"unexpected KWin callback sender"})
	}
	if r.selection != nil && !r.selection.ready.Load() {
		return dbus.NewError("org.freedesktop.DBus.Error.Failed", []any{"KWin refresh preceded window discovery"})
	}
	r.once.Do(func() {
		select {
		case r.ch <- data:
		default:
		}
	})
	return nil
}

func writeKWinScript(writeJS func(*os.File) (int, error)) (string, error) {
	f, err := os.CreateTemp("", "pf-kwin-*.js")
	if err != nil {
		return "", fmt.Errorf("window/kwinscript: temp file: %w", err)
	}
	path := f.Name()
	if _, err := writeJS(f); err != nil {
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

// runScript exports a per-operation callback, loads a temporary script, and
// waits for KWin to report the result. The script and callback are removed
// before returning.
func (k *KWinScriptManager) runScript(ctx context.Context, buildJS func(destination, iface string) string) (string, error) {
	return k.runScriptWithOwner(ctx, nil, nil, buildJS)
}

func (k *KWinScriptManager) runScriptWithOwner(ctx context.Context, snapshotOwner, expectedOwner *string, buildJS func(destination, iface string) string) (string, error) {
	return k.runScriptTransaction(ctx, kwinScriptOptions{snapshotOwner: snapshotOwner, expectedOwner: expectedOwner}, func(f *os.File, destination, iface string) (int, error) {
		return f.WriteString(buildJS(destination, iface))
	})
}

type kwinScriptOptions struct {
	snapshotOwner    *string
	expectedOwner    *string
	selection        *kwinScriptSelection
	closeObservation *kwinCloseObservation
	workflow         *kwinWorkflow
}

//nolint:gocyclo // The script transaction owns load, start, replies, cancellation and bounded unload ordering.
func (k *KWinScriptManager) runScriptTransaction(ctx context.Context, options kwinScriptOptions, writeJS func(f *os.File, destination, iface string) (int, error)) (result string, resultErr error) {
	ctx = contextutil.Default(ctx)
	startup := ctx //nolint:contextcheck // The owning workflow supplies the startup context for this reusable script.
	if options.workflow != nil {
		startup = options.workflow.startup
	}
	if err := startup.Err(); err != nil {
		return "", err
	}
	if k == nil || k.conn == nil {
		return "", fmt.Errorf("window/kwinscript: backend not initialised")
	}
	if options.workflow == nil {
		if active, ok := ctx.Value(kwinWorkflowKey{}).(*kwinWorkflow); ok && active.actions && active.manager == k && active.startup != nil {
			// A scripted lookup, such as fallback after a missing native ID,
			// needs the compositor to finish the outstanding workflow callback.
			if err := active.finish(); err != nil {
				return "", err
			}
		}
	}
	var unload *dbus.Call
	var cancelUnload context.CancelFunc
	defer func() {
		if unload != nil {
			defer cancelUnload()
			if err := (<-unload.Done).Err; err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("window/kwinscript: unloadScript: %w", err))
			}
		}
	}()

	// D-Bus already assigned this connection a unique name. Give each
	// script a distinct interface so concurrent callbacks cannot collide.
	destination := k.conn.Names()[0]
	var id [48]byte
	suffix := strconv.AppendInt(id[:0], int64(os.Getpid()), 10)
	suffix = append(suffix, '_')
	suffix = strconv.AppendUint(suffix, atomic.AddUint64(&kwinScriptSequence, 1), 10)
	iface := "org.kde.pflist" + string(suffix)

	// A peer-authenticated manager already targets a unique bus name.
	// Keep every call and callback bound to that same connection.
	owner := k.desktopOwner
	if owner == "" {
		if err := k.conn.BusObject().CallWithContext(startup, "org.freedesktop.DBus.GetNameOwner", 0, kwinScriptSvc).Store(&owner); err != nil {
			return "", fmt.Errorf("window/kwinscript: resolve compositor owner: %w", err)
		}
	}
	// A handle must not mutate a replacement compositor, even if it reports
	// identical window metadata. All subsequent calls target this unique owner.
	if options.expectedOwner != nil && *options.expectedOwner != owner {
		return kwinScriptIdentityChangedResult, nil
	}
	recv := &pfReceiver{owner: owner, selection: options.selection, close: options.closeObservation, workflow: options.workflow}
	methods := make(map[string]any)
	if options.workflow == nil {
		recv.ch = make(chan string, 1)
		methods["ReportWindows"] = recv.ReportWindows
	}
	if options.selection != nil {
		methods["SelectWindows"] = recv.SelectWindows
	}
	if options.closeObservation != nil {
		methods["ReportWindowClosed"] = recv.ReportWindowClosed
	}
	if options.workflow != nil {
		method := "NextClose"
		if options.workflow.actions {
			method = "NextWindowAction"
		}
		methods[method] = recv.nextWindowAction
	}
	err := k.conn.ExportMethodTable(methods, "/", iface)
	if err != nil {
		return "", fmt.Errorf("window/kwinscript: Export: %w", err)
	}
	defer func() {
		if exportErr := k.conn.ExportMethodTable(nil, "/", iface); exportErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("window/kwinscript: unexport callback: %w", exportErr))
		}
	}()

	scriptPath, err := writeKWinScript(func(f *os.File) (int, error) { return writeJS(f, destination, iface) })
	if err != nil {
		return "", err
	}
	defer func() {
		if err := os.Remove(scriptPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, fmt.Errorf("window/kwinscript: remove temp script: %w", err))
		}
	}()

	scr := k.conn.Object(owner, kwinScriptPath)
	// loadScript registers the script inside KWin's scripting engine for the
	// rest of the compositor's lifetime; deleting the temp file does not
	// remove it. Use an explicit unique plugin name so the deferred
	// unloadScript below can find and remove it again — without this, every
	// operation leaks one loaded script (and polling callers accumulate
	// thousands of them).
	plugin := "pf_" + string(suffix)
	load := scr.CallWithContext(startup, kwinScriptIface+".loadScript", 0, scriptPath, plugin)
	defer func() {
		if unload == nil {
			if err := unloadKWinScript(ctx, scr, plugin, load.Err); err != nil {
				resultErr = errors.Join(resultErr, err)
			}
		}
	}()
	var scriptID int
	if err := load.Store(&scriptID); err != nil {
		return "", fmt.Errorf("window/kwinscript: loadScript: %w", err)
	}
	if err := k.startScript(startup, scr, scriptID); err != nil {
		return "", err
	}

	if options.workflow != nil {
		close(options.workflow.ready)
		select {
		case <-options.workflow.finished:
			resultErr = ctx.Err()
		case <-ctx.Done():
			resultErr = ctx.Err()
		case <-k.conn.Context().Done():
			resultErr = errors.New("window/kwinscript: bus connection closed during workflow")
		}
	} else {
		result, resultErr = waitForKWinResult(ctx, recv, scriptID)
	}
	if resultErr == nil {
		if options.closeObservation != nil {
			// CallWithContext has consumed the load reply. Liveness probes
			// and the final unload are sequential and use distinct serials.
			if snapshot, observing := strings.CutPrefix(result, kwinObservingClose); observing {
				result = snapshot
				options.closeObservation.verify(ctx, k, load.Done)
			}
		}
		if options.snapshotOwner != nil {
			*options.snapshotOwner = owner
		}
		// The callback confirms KWin has read the file and run the script.
		// Remove the local file and callback while the bus processes unload.
		unload, cancelUnload = startKWinScriptUnload(ctx, scr, plugin, load.Done)
		if options.selection != nil {
			resultErr = options.selection.err
		}
	}
	return result, resultErr
}

func (k *KWinScriptManager) startScript(ctx context.Context, scripting dbus.BusObject, id int) error {
	path := dbus.ObjectPath(fmt.Sprintf("/Scripting/Script%d", id))
	script := k.conn.Object(scripting.Destination(), path)
	err := script.CallWithContext(ctx, "org.kde.kwin.Script.run", 0).Err
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(ctxErr, err)
	}
	var replyErr dbus.Error
	if errors.As(err, &replyErr) {
		switch replyErr.Name {
		case "org.freedesktop.DBus.Error.UnknownObject", "org.freedesktop.DBus.Error.UnknownInterface",
			"org.freedesktop.DBus.Error.UnknownMethod":
			if startErr := scripting.CallWithContext(ctx, kwinScriptIface+".start", 0).Err; startErr != nil {
				return fmt.Errorf("window/kwinscript: start: %w", startErr)
			}
			return nil
		}
	}
	return fmt.Errorf("window/kwinscript: run script %d: %w", id, err)
}

// startKWinScriptUnload transfers ownership of cancellation to the caller,
// which waits for the asynchronous reply after removing local resources.
func startKWinScriptUnload(ctx context.Context, scripting dbus.BusObject, plugin string, replies chan *dbus.Call) (*dbus.Call, context.CancelFunc) {
	unloadCtx, cancel := kwinUnloadContext(ctx)
	return scripting.GoWithContext(unloadCtx, kwinScriptIface+".unloadScript", 0, replies, plugin), cancel
}

func unloadKWinScript(ctx context.Context, scripting dbus.BusObject, plugin string, loadErr error) error {
	// A canceled reply can leave a registered script. An explicit provider
	// rejection needs no unload.
	if loadErr != nil && !errors.Is(loadErr, context.Canceled) && !errors.Is(loadErr, context.DeadlineExceeded) {
		return nil
	}
	unloadCtx, cancel := kwinUnloadContext(ctx)
	defer cancel()
	if err := scripting.CallWithContext(unloadCtx, kwinScriptIface+".unloadScript", 0, plugin).Err; err != nil {
		return fmt.Errorf("window/kwinscript: unloadScript %s: %w", plugin, err)
	}
	return nil
}

type kwinUnloadBudgetKey struct{}

func kwinUnloadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := 2 * time.Second
	if limit, ok := ctx.Value(kwinUnloadBudgetKey{}).(time.Duration); ok {
		budget = limit
	}
	return context.WithTimeout(context.WithoutCancel(ctx), budget)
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
	ID                       string             `json:"id"`
	Title                    string             `json:"title"`
	AppID                    string             `json:"app_id"`
	Class                    string             `json:"class"`
	PID                      int32              `json:"pid"`
	X                        float64            `json:"x"`
	Y                        float64            `json:"y"`
	Width                    float64            `json:"width"`
	Height                   float64            `json:"height"`
	Client                   kwinClientGeometry `json:"client_geometry"`
	Active                   bool               `json:"active"`
	Minimized                bool               `json:"minimized"`
	Maximized                bool               `json:"maximized"`
	Fullscreen               bool               `json:"fullscreen"`
	KeepAbove                bool               `json:"keep_above"`
	KeepBelow                bool               `json:"keep_below"`
	Shaded                   bool               `json:"shaded"`
	Shadeable                bool               `json:"shadeable"`
	OnAllDesktops            bool               `json:"on_all_desktops"`
	DesktopIDs               string             `json:"desktop_ids"`
	Tiled                    bool               `json:"tiled"`
	Visibility               string             `json:"visibility"`
	KWinFrameCaptureEligible bool               `json:"frame_capture_eligible"`
	observedX, observedY     bool
}

func (row *kwinWindowRow) UnmarshalJSON(data []byte) error {
	type fields kwinWindowRow
	*row = kwinWindowRow{}
	wire := struct {
		*fields
		X *float64 `json:"x"`
		Y *float64 `json:"y"`
	}{fields: (*fields)(row)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.X != nil {
		row.X, row.observedX = *wire.X, true
	}
	if wire.Y != nil {
		row.Y, row.observedY = *wire.Y, true
	}
	return nil
}

func (row *kwinWindowRow) frameGeometry() Geometry {
	if !row.observedX || !row.observedY {
		return Geometry{}
	}
	return observedGeometry(row.X, row.Y, row.Width, row.Height)
}

type kwinClientGeometry [4]float64

func (g *kwinClientGeometry) UnmarshalJSON(data []byte) error {
	*g = kwinClientGeometry{}
	var values []*float64
	if json.Unmarshal(data, &values) == nil && len(values) == len(g) {
		for i, value := range values {
			if value == nil {
				*g = kwinClientGeometry{}
				break
			}
			g[i] = *value
		}
	}
	return nil
}

func parseKWinWindowList(data string) ([]Info, error) {
	return parseKWinWindowListInto(data, nil)
}

func parseKWinWindowListInto(data string, dst []Info) ([]Info, error) {
	// Bound the initial estimate even for full inventories with long captions.
	capacity := min(len(data)/240, 64)
	if len(data) <= kwinSnapshotViewLimit {
		return decodeKWinRows(data, capacity, dst)
	}
	return parseKWinJSON(data, make([]kwinWindowRow, 0, capacity))
}

func parseKWinJSON(data string, rows []kwinWindowRow) ([]Info, error) {
	encoded := []byte(data)
	if err := json.Unmarshal(encoded, &rows); err != nil {
		return nil, fmt.Errorf("window/kwinscript: parse window list: %w", err)
	}
	if rows == nil {
		return nil, fmt.Errorf("window/kwinscript: window list response must be a JSON array")
	}
	// JSON null decodes into scalar zero values, but KWin may emit null
	// for non-finite coordinates. Preserve omitted fields for legacy providers
	// while refusing explicit null instead of inventing ownership, focus,
	// geometry, or other compositor state.
	if containsJSONNull(data) {
		var rawRows []map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &rawRows); err != nil {
			return nil, fmt.Errorf("window/kwinscript: parse raw geometry: %w", err)
		}
		for i, fields := range rawRows {
			for _, name := range []string{"x", "y", "width", "height", "pid", "active", "minimized", "maximized", "fullscreen", "keep_above", "keep_below", "shaded", "shadeable", "on_all_desktops", "desktop_ids", "tiled", "visibility"} {
				if string(fields[name]) == "null" {
					return nil, fmt.Errorf("window/kwinscript: window %q has null state %s", rows[i].ID, name)
				}
			}
		}
	}
	return validateKWinWindowRows(rows, nil, nil)
}

func validateKWinWindowRows(rows []kwinWindowRow, seenIDs map[string]struct{}, dst []Info) ([]Info, error) {
	infos := dst[:0]
	if infos == nil || cap(infos) < len(rows) {
		infos = make([]Info, 0, len(rows))
	}
	if seenIDs == nil {
		seenIDs = make(map[string]struct{}, len(rows))
	}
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

// containsJSONNull distinguishes a null token from the same text inside a
// string. The caller has already validated the JSON with encoding/json.
func containsJSONNull(data string) bool {
	if !strings.Contains(data, "null") {
		return false
	}
	quoted := false
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '"':
			quoted = !quoted
		case '\\':
			if quoted {
				i++
			}
		case 'n':
			if !quoted && strings.HasPrefix(data[i:], "null") {
				return true
			}
		}
	}
	return false
}

func kwinCoordinateInexact(value float64, rounded int, observed bool) bool {
	return !observed || value != float64(rounded)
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
	switch row.Visibility {
	case "", "visible", "hidden":
	default:
		return Info{}, fmt.Errorf("window/kwinscript: window %q has invalid visibility %q", row.ID, row.Visibility)
	}
	info := Info{
		CoordinateUnits: "logical",
		FrameGeometry:   row.frameGeometry(),
		ClientGeometry:  observedGeometry(row.Client[0], row.Client[1], row.Client[2], row.Client[3]),
		NativeID:        row.ID,
		Title:           row.Title,
		AppID:           row.AppID,
		Class:           row.Class,
		PID:             row.PID,
		X:               x,
		Y:               y,
		W:               width,
		H:               height,
		Active:          row.Active,
		Minimized:       row.Minimized,
		Maximized:       row.Maximized,
		Fullscreen:      row.Fullscreen,
		KeepAbove:       row.KeepAbove,
		KeepBelow:       row.KeepBelow,
		Shaded:          row.Shaded,
		Shadeable:       row.Shadeable,
		OnAllDesktops:   row.OnAllDesktops,
		DesktopIDs:      row.DesktopIDs,
		Tiled:           row.Tiled,
		Visibility:      row.Visibility,

		inexactFrameX:    kwinCoordinateInexact(row.X, x, row.observedX),
		inexactFrameY:    kwinCoordinateInexact(row.Y, y, row.observedY),
		inexactFrameSize: row.Width != float64(width) || row.Height != float64(height),
	}
	info.KWinFrameCaptureEligible = row.KWinFrameCaptureEligible && !info.inexactFrameX && !info.inexactFrameY && !info.inexactFrameSize
	// KWin 6 uses braced UUIDs. Only legacy handles can be numeric.
	if !strings.HasPrefix(info.NativeID, "{") {
		if id, err := numericID(info.NativeID); err == nil {
			info.ID = id
		}
	}
	return info, nil
}

func (k *KWinScriptManager) nativeWindowInfo(ctx context.Context, id string) (map[string]dbus.Variant, error) {
	reply := k.conn.Object(k.serviceDestination(), "/KWin").CallWithContext(ctx, "org.kde.KWin.getWindowInfo", 0, id)
	return kwinWindowReply(ctx, id, reply)
}

func kwinWindowReply(ctx context.Context, id string, reply *dbus.Call) (map[string]dbus.Variant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := reply.Err; err != nil {
		var dbusErr dbus.Error
		if errors.As(err, &dbusErr) {
			switch dbusErr.Name {
			case "org.freedesktop.DBus.Error.UnknownObject", "org.freedesktop.DBus.Error.UnknownInterface",
				"org.freedesktop.DBus.Error.UnknownMethod":
				return nil, nil
			}
		}
		return nil, fmt.Errorf("window/kwinscript: get geometry: %w", err)
	}
	if len(reply.Body) != 1 {
		return nil, nil
	}
	fields, ok := reply.Body[0].(map[string]dbus.Variant)
	if !ok || fields["uuid"].Value() != id {
		return nil, nil
	}
	// The D-Bus "type" is the integer value of KWin's WindowType enum.
	if kind, ok := fields["type"].Value().(int32); !ok || kind != 0 { // Normal
		return nil, nil
	}
	return fields, nil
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
	return k.list(ctx, false)
}

// ListActive returns the focused normal window from a single compositor snapshot.
func (k *KWinScriptManager) ListActive(ctx context.Context) ([]Info, error) {
	return k.list(ctx, true)
}

func (k *KWinScriptManager) list(ctx context.Context, activeOnly bool) ([]Info, error) {
	ctx = contextutil.Default(ctx)
	infos, err := k.windowSnapshot(ctx, activeOnly, "", "")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(infos) == 0 {
		return nil, nil
	}
	return infos, nil
}

// ListByIDs reports the requested normal windows still present in a single
// compositor snapshot, in compositor order.
func (k *KWinScriptManager) ListByIDs(ctx context.Context, ids []string) ([]Info, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	selected := make(map[string]bool, len(ids))
	for _, id := range ids {
		// Prefix IDs so every key is an ordinary JavaScript object member.
		selected["#"+id] = true
	}
	infos, err := k.windowSnapshot(ctx, false, selected, "")
	if err != nil {
		return nil, err
	}
	for _, info := range infos {
		if !selected["#"+info.NativeID] {
			return nil, fmt.Errorf("window/kwinscript: unexpected window %q in selected snapshot", info.NativeID)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return infos, nil
}

// RefreshWindowSelection takes two separate snapshots in one script lifetime.
// selectIDs runs on the D-Bus callback and chooses which IDs to observe again.
// It must return promptly, including when the caller cancels ctx.
func (k *KWinScriptManager) RefreshWindowSelection(ctx context.Context, activeOnly bool, selectIDs func([]Info) ([]string, error)) ([]Info, error) {
	if selectIDs == nil {
		return nil, fmt.Errorf("window/kwinscript: nil window selector: %w", ErrInvalidArgument)
	}
	ctx, cancel := context.WithCancel(contextutil.Default(ctx))
	defer cancel()
	var selected map[string]bool
	selection := &kwinScriptSelection{choose: func(owner, data string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		infos, err := parseKWinWindowList(data)
		if err != nil {
			return "", err
		}
		if snapshotErr := k.completeWindowSnapshot(ctx, owner, infos); snapshotErr != nil {
			return "", snapshotErr
		}
		ids, err := selectIDs(infos)
		if err != nil {
			return "", err
		}
		if len(ids) != 0 {
			var currentOwner string
			if ownerErr := k.conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, kwinScriptSvc).Store(&currentOwner); ownerErr != nil {
				return "", fmt.Errorf("window/kwinscript: resolve compositor owner: %w", ownerErr)
			}
			if currentOwner != owner {
				return "", fmt.Errorf("window/kwinscript: compositor owner changed during discovery")
			}
		}
		selected = make(map[string]bool, len(ids))
		for _, id := range ids {
			selected["#"+id] = true
		}
		encoded, err := json.Marshal(selected)
		return string(encoded), err
	}}
	var owner string
	data, err := k.runScriptTransaction(ctx, kwinScriptOptions{snapshotOwner: &owner, selection: selection}, func(f *os.File, destination, iface string) (int, error) {
		return fmt.Fprintf(f, kwinWindowSelection, "activeOnly", "", destination, iface, activeOnly, destination, iface)
	})
	if err != nil {
		return nil, err
	}
	infos, err := parseKWinWindowList(data)
	if err != nil {
		return nil, err
	}
	for i := range infos {
		if !selected["#"+infos[i].NativeID] {
			return nil, fmt.Errorf("window/kwinscript: unexpected window %q in selected snapshot", infos[i].NativeID)
		}
	}
	if err := k.completeWindowSnapshot(ctx, owner, infos); err != nil {
		return nil, err
	}
	return infos, nil
}

// IterateWindows returns an iterator over all top-level windows.
func (k *KWinScriptManager) IterateWindows(ctx context.Context) iter.Seq2[Info, error] {
	return k.iterateWindows(ctx, false, "", false)
}

func (k *KWinScriptManager) windowSnapshot(ctx context.Context, activeOnly bool, selector any, activateID string) ([]Info, error) {
	var owner string
	data, err := k.runScriptWithOwner(ctx, &owner, nil, func(destination, iface string) string {
		if selector == "" && activateID == "" {
			return fmt.Sprintf(kwinInventory, strconv.FormatBool(activeOnly), "", destination, iface)
		}
		// JSON quoting is also valid JavaScript string syntax.
		target, _ := json.Marshal(selector)
		action, retainWindow := "", ""
		snapshot := kwinWindowSnapshot
		if activateID != "" {
			snapshot = kwinWindowActionSnapshot
			retainWindow = "selected = w;"
			action = fmt.Sprintf(kwinActivateSelectedWindow, strconv.IntSize-1, kwinActivateWindow, kwinScriptErrorPrefix)
		}
		return fmt.Sprintf(snapshot, target, strconv.FormatBool(activeOnly), retainWindow, action, destination, iface)
	})

	if err != nil {
		return nil, err
	}
	if activateID != "" && strings.HasPrefix(data, kwinScriptErrorPrefix) {
		return nil, kwinActionResultByID(activateID, data)
	}
	infos, err := parseKWinWindowList(data)
	if err != nil {
		return nil, err
	}
	if activateID != "" {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Return the action's own focus observation without a second IPC.
		for i := range infos {
			infos[i].KWinOwner = owner
		}
		return infos, nil
	}
	if err := k.completeWindowSnapshot(ctx, owner, infos); err != nil {
		return nil, err
	}
	return infos, nil
}

func (k *KWinScriptManager) completeWindowSnapshot(ctx context.Context, owner string, infos []Info) error {
	var checked, showDesktopOff, showingDesktop bool
	for i := range infos {
		info := &infos[i]
		info.KWinOwner = owner
		if info.Visibility == "hidden" {
			continue
		}
		if !checked {
			checked = true
			readCtx, cancel := kwinResultContext(ctx)
			var state dbus.Variant
			err := k.conn.Object(owner, "/KWin").CallWithContext(readCtx, "org.freedesktop.DBus.Properties.Get", 0, kwinScriptSvc, "showingDesktop").Store(&state)
			cancel()
			// The global mode does not identify which windows it hides.
			showDesktopOff = err == nil && state.Value() == false
			showingDesktop = err == nil && state.Value() == true
		}
		info.KWinShowingDesktop = showingDesktop
		if !showDesktopOff {
			info.Visibility = ""
		}
	}
	return ctx.Err()
}

func (k *KWinScriptManager) iterateWindows(ctx context.Context, activeOnly bool, nativeID string, activate bool) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		ctx = contextutil.Default(ctx)
		var activateID string
		if activate {
			activateID = nativeID
		}
		infos, err := k.windowSnapshot(ctx, activeOnly, nativeID, activateID)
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

const kwinWindowTarget = "var target = %s;\n"

const kwinWindowSnapshotReport = `
callDBus(%q, '/', %q, 'ReportWindows', result || JSON.stringify(rows));
`

const kwinWindowSnapshot = kwinWindowTarget + kwinWindowLoop + kwinWindowFilter + kwinWindowSnapshotDetails + "%s" + kwinWindowSnapshotReport
const kwinWindowActionSnapshot = kwinWindowTarget + kwinWindowSnapshotRows + "%s" + kwinWindowSnapshotReport

// A full inventory never needs the selector or the action dispatch.
const kwinInventory = kwinWindowLoop + kwinWindowSnapshotDetails + kwinWindowSnapshotReport
const kwinWindowSnapshotRows = kwinWindowLoop + kwinWindowFilter + kwinWindowDetails

const kwinWindowSelection = `
function snapshot(target, activeOnly) {
    ` + kwinWindowLoop + kwinWindowFilter + kwinWindowSnapshotDetails + `
    return JSON.stringify(rows);
}
callDBus(%q, '/', %q, 'SelectWindows', snapshot(null, %t), function(selection) {
    var target = JSON.parse(selection);
    callDBus(%q, '/', %q, 'ReportWindows', Object.keys(target).length ? snapshot(target, false) : '[]');
});
`

// False flags decode to their zero value. Omit them from the internal
// JSON reply without changing which compositor properties we inspect.
const kwinWindowLoop = `
var desktop = workspace.currentDesktop;
var activity = workspace.currentActivity;` + kwinWindowIteration

const kwinWindowIteration = `
var listFunc = (typeof workspace.windowList === "function") ? workspace.windowList : workspace.clientList;
var wins = listFunc();` + kwinIterateWindows

const kwinIterateWindows = `
var focus = (typeof workspace.activeWindow !== 'undefined') ? workspace.activeWindow : workspace.activeClient;
var focusID = focus ? String((typeof focus.internalId !== 'undefined') ? focus.internalId : focus.windowId) : null;
var rows = [];
var selected, result, omitted;
for (var i = 0; i < wins.length; i++) {
    var w = wins[i];
    if (w.normalWindow) {
        var id = String((typeof w.internalId !== 'undefined') ? w.internalId : w.windowId);
`

const kwinWindowFilter = `
        if (target && (typeof target === 'string' ? id !== target : !Object.prototype.hasOwnProperty.call(target, '#' + id))) continue;
`

const kwinWindowDetails = kwinWindowMatch + kwinWindowFields
const kwinWindowSnapshotDetails = kwinWindowMatch + kwinWindowMembership + kwinWindowVisibility +
	kwinWindowIdentity + ", visibility: visibility" + kwinWindowState + kwinWindowEnd

const kwinWindowMatch = `
        var active = id === focusID;
        if (%s && !active) continue;
        var g = w.frameGeometry;
        %s`

const kwinWindowFields = kwinWindowMembership + kwinWindowIdentity + kwinWindowState + kwinWindowEnd

const kwinWindowMembership = `
        var desktops = [], memberships = w.desktops;
        if (memberships) {
            for (var di = 0; di < memberships.length; di++) {
                desktops.push(String(memberships[di].id));
            }
        }
        var current = typeof workspace.currentDesktopForScreen === 'function' ?
            (w.output ? workspace.currentDesktopForScreen(w.output) : null) : desktop;
        var desktopKnown = !!current && typeof current.id !== 'undefined';
        var onDesktop = w.onAllDesktops || (desktopKnown && desktops.indexOf(String(current.id)) !== -1);
        var activities = w.activities;
        var onActivity = activities && (activities.length === 0 || activities.indexOf(activity) !== -1);`

// Visibility reflects compositor membership and mapped state, independent of
// stacking and capture permissions. Older scripting APIs may omit properties.
const kwinWindowVisibility = `
        var visibility = omitted;
        if (w.minimized === true || w.hidden === true || w.deleted === true ||
            (desktopKnown && memberships && w.onAllDesktops === false && !onDesktop) ||
            (activities && activity && !onActivity)) {
            visibility = 'hidden';
        } else if (w.managed === true && w.minimized === false && w.hidden === false && w.deleted === false &&
                   onDesktop && onActivity) {
            visibility = 'visible';
        }`

const kwinWindowIdentity = `
        var c = w.clientGeometry;
        var client = c && [c.x, c.y, c.width, c.height];
        if (client && !client.every(function (v) { return typeof v === "number" && isFinite(v); })) client = undefined;
        rows.push({id: id, title: String(w.caption || ''), app_id: String(w.resourceName || ''),
            class: String(w.resourceClass || ''), pid: Number(w.pid) || 0, active: active,
            x: Number(g.x), y: Number(g.y), width: Number(g.width), height: Number(g.height),
            client_geometry: client || undefined`

const kwinWindowState = `,
            minimized: !!w.minimized || omitted, maximized: Number(w.maximizeMode) === 3 || omitted, fullscreen: !!w.fullScreen || omitted,
            keep_above: !!w.keepAbove || omitted, keep_below: !!w.keepBelow || omitted, shaded: !!w.shade || omitted, shadeable: !!w.shadeable || omitted,
            on_all_desktops: !!w.onAllDesktops || omitted, desktop_ids: desktops.join(','), tiled: !!w.tile || omitted,
            frame_capture_eligible: w.managed === true && w.hidden === false &&
                w.deleted === false && w.shade !== true && !w.popupWindow &&
                w.excludeFromCapture !== true && desktopKnown && onDesktop && onActivity`

const kwinWindowEnd = `});
    }
}
`

const kwinScriptErrorPrefix = "__pf_error__:"

// kwinScriptFoundResult is what a handle-based script reports once it has
// located the window. Presence of the handle, not window data, decides whether
// the action ran.
const kwinScriptFoundResult = "__pf_found__"

const kwinActivateWindow = `w.minimized = false;
            (typeof workspace.activateWindow === "function") ? workspace.activateWindow(w) : workspace.activeWindow = w;`

// The checks before mutation mirror the PID and frame validation in
// parseKWinWindowList. The script must reject an invalid row before acting.
const kwinSelectedWindowGuard = kwinSelectedWindowLimit + kwinSelectedWindowChecks

const kwinSelectedWindowLimit = `
if (rows.length === 1) {
    var row = rows[0];
    var limit = Math.pow(2, %d);`

const kwinSelectedWindowChecks = `
    function validCoordinate(n) { return isFinite(n) && n >= -limit && n < limit; }
    if (Number.isInteger(row.pid) && row.pid >= 0 && row.pid <= 2147483647 &&
        validCoordinate(row.x) && validCoordinate(row.y) &&
        validCoordinate(row.width) && validCoordinate(row.height) &&
        Math.trunc(row.width) >= 0 && Math.trunc(row.height) >= 0) {
        try {
            var w = selected;
`

const kwinSelectedWindowResult = `
        } catch (e) {
            result = %q + String(e);
        }
    }
}
`

const kwinActivateSelectedWindow = kwinSelectedWindowGuard + `            %s
            var current = (typeof workspace.activeWindow !== 'undefined') ? workspace.activeWindow : workspace.activeClient;
            row.active = !!current && String((typeof current.internalId !== 'undefined') ? current.internalId : current.windowId) === row.id;
            row.minimized = !!selected.minimized;` + kwinSelectedWindowResult

const kwinCloseAction = `            w.closeWindow();`
const kwinCloseSelectedWindow = kwinSelectedWindowGuard + kwinCloseAction + kwinSelectedWindowResult

// ActiveTitle returns the caption of the currently focused window.
func (k *KWinScriptManager) ActiveTitle(ctx context.Context) (string, error) {
	return k.runScript(ctx, func(destination, iface string) string {
		return "\nvar w = (typeof workspace.activeWindow !== 'undefined') ? workspace.activeWindow : workspace.activeClient;\ncallDBus('" + destination + "', '/', '" + iface + "', 'ReportWindows', w ? w.caption : '');\n"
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
	obj := k.conn.Object(k.serviceDestination(), kwinScriptPath)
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
		"sync",
	}
}

// --- Handle-based operations ---

func kwinFindByIDScript(id, destination, iface, actionJS string) string {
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
`, strconv.Quote(id), kwinScriptFoundResult, actionJS, kwinScriptErrorPrefix, destination, iface)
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
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, kwinActivateWindow)
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

const kwinScriptIdentityChangedResult = "__pf_identity_changed__"

// ActivateMatchingWindow checks the original process and application
// identity in the same compositor script that requests focus. A false match
// with no error means the ID now belongs to a different window.
func (k *KWinScriptManager) ActivateMatchingWindow(ctx context.Context, expected Info) (bool, error) {
	const changed = kwinScriptIdentityChangedResult
	id := expected.StableID()
	appID, _ := json.Marshal(expected.AppID)
	class, _ := json.Marshal(expected.Class)
	result, err := k.runScriptWithOwner(ctx, nil, &expected.KWinOwner, func(destination, iface string) string {
		action := fmt.Sprintf(`
            if (!w.normalWindow) {
                found = '';
            } else if ((Number(w.pid) || 0) !== %d ||
                       String(w.resourceName || '') !== %s ||
                       String(w.resourceClass || '') !== %s) {
                found = %q;
            } else {
                %s
            }`, expected.PID, appID, class, changed, kwinActivateWindow)
		return kwinFindByIDScript(id, destination, iface, action)
	})
	if err != nil || result == changed {
		return false, err
	}
	err = kwinActionResultByID(id, result)
	return err == nil, err
}

// CloseMatchingWindow checks the original window identity inside the same
// compositor script that sends the graceful close request.
func (k *KWinScriptManager) CloseMatchingWindow(ctx context.Context, expected Info) (bool, error) {
	return k.runMatchingWindowAction(ctx, expected, "w.closeWindow();")
}

// MoveMatchingWindow validates a stable window handle inside the move script.
func (k *KWinScriptManager) MoveMatchingWindow(ctx context.Context, expected Info, x, y int) (bool, error) {
	if err := ValidatePosition(x, y); err != nil {
		return false, err
	}
	return k.runMatchingWindowAction(ctx, expected, kwinMoveAction(x, y))
}

// ResizeMatchingWindow validates a stable window handle inside the resize script.
func (k *KWinScriptManager) ResizeMatchingWindow(ctx context.Context, expected Info, width, height int) (bool, error) {
	if err := ValidateSize(width, height); err != nil {
		return false, err
	}
	return k.runMatchingWindowAction(ctx, expected, kwinResizeAction(width, height))
}

func (k *KWinScriptManager) runMatchingWindowAction(ctx context.Context, expected Info, action string) (bool, error) {
	const changed = kwinScriptIdentityChangedResult
	id := expected.StableID()
	ctx = contextutil.Default(ctx)
	if workflow, ok := ctx.Value(kwinWorkflowKey{}).(*kwinWorkflow); ok && workflow.actions && !workflow.stopped() {
		if action := workflowStateAction(action); action != 0 {
			result, err := workflow.changeState(ctx, k, expected, action)
			if err != nil || result == changed {
				return false, err
			}
			err = kwinActionResultByID(id, result)
			return err == nil, err
		}
	}
	selector, _ := json.Marshal(id)
	appID, _ := json.Marshal(expected.AppID)
	class, _ := json.Marshal(expected.Class)
	result, err := k.runScriptWithOwner(ctx, nil, &expected.KWinOwner, func(destination, iface string) string {
		return fmt.Sprintf(`
`+kwinFindUniqueNormalWindow+`
var found = '', target = %s;
try {
    var w = findWindow(target);
    if (w) {
        `+kwinCheckWindowGeometry+`
        if ((Number(w.pid) || 0) !== %d || String(w.resourceName || '') !== %s ||
            String(w.resourceClass || '') !== %s) {
            found = %q;
        } else {
            %s
            found = %q;
        }
    }
} catch (e) { found = %q + String(e); }
callDBus(%q, '/', %q, 'ReportWindows', found);
`, selector, strconv.IntSize-1, expected.PID, appID, class, changed, action, kwinScriptFoundResult,
			kwinScriptErrorPrefix, destination, iface)
	})
	if err != nil || result == changed {
		return false, err
	}
	err = kwinActionResultByID(id, result)
	return err == nil, err
}

const kwinFindUniqueNormalWindow = `
function findWindow(target) {
    var wins = (typeof workspace.windowList === 'function') ? workspace.windowList() : workspace.clientList();
    var w = null;
    for (var i = 0; i < wins.length; i++) {
        var candidate = wins[i];
        var id = (typeof candidate.internalId !== 'undefined') ? candidate.internalId : candidate.windowId;
        if (!candidate.normalWindow || String(id) !== target) continue;
        if (w) throw new Error('duplicate window identity');
        w = candidate;
    }
    return w;
}
`

const kwinCheckWindowGeometry = `
var g = w.frameGeometry, limit = Math.pow(2, %d);
function coordinate(n) { return isFinite(n) && n >= -limit && n < limit; }
if (!g || !coordinate(g.x) || !coordinate(g.y) || !coordinate(g.width) || !coordinate(g.height) ||
    Math.trunc(g.width) < 0 || Math.trunc(g.height) < 0) throw new Error('invalid window geometry');
`

// MoveByID positions the window identified by id.
func (k *KWinScriptManager) MoveByID(ctx context.Context, id string, x, y int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidatePosition(x, y); err != nil {
		return err
	}
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, kwinMoveAction(x, y))
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

func kwinMoveAction(x, y int) string {
	return "var g = w.frameGeometry;\n            w.frameGeometry = {x: " + strconv.Itoa(x) + ", y: " + strconv.Itoa(y) + ", width: g.width, height: g.height};"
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
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, kwinResizeAction(width, height))
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

func kwinResizeAction(width, height int) string {
	return "var g = w.frameGeometry;\n            w.frameGeometry = {x: g.x, y: g.y, width: " + strconv.Itoa(width) + ", height: " + strconv.Itoa(height) + "};"
}

// CloseWindowByID closes the window identified by id.
func (k *KWinScriptManager) CloseWindowByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, "w.closeWindow();")
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// MinimizeByID minimizes the window identified by id.
func (k *KWinScriptManager) MinimizeByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, kwinMinimizeAction)
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

const kwinMinimizeAction = "w.minimized = true;"

// MinimizeMatchingWindow validates the window identity in the mutation script.
func (k *KWinScriptManager) MinimizeMatchingWindow(ctx context.Context, expected Info) (bool, error) {
	return k.runMatchingWindowAction(ctx, expected, kwinMinimizeAction)
}

// MaximizeByID maximizes the window identified by id.
func (k *KWinScriptManager) MaximizeByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, kwinMaximizeAction)
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

const kwinMaximizeAction = "w.setMaximize(true, true);"

// MaximizeMatchingWindow validates the window identity in the mutation script.
func (k *KWinScriptManager) MaximizeMatchingWindow(ctx context.Context, expected Info) (bool, error) {
	return k.runMatchingWindowAction(ctx, expected, kwinMaximizeAction)
}

// FullscreenByID requests full screen on the exact KWin window ID.
// KWin may reject windows that are not fullscreenable; callers should
// re-query window.Info when they need confirmation.
func (k *KWinScriptManager) FullscreenByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, kwinFullscreenAction(true))
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

// UnfullscreenByID clears the full-screen state of the exact KWin window.
func (k *KWinScriptManager) UnfullscreenByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, kwinFullscreenAction(false))
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

func kwinFullscreenAction(enabled bool) string {
	if enabled {
		return "if (!w.fullScreenable) { throw new Error('window cannot be fullscreened'); } w.fullScreen = true;"
	}
	return "w.fullScreen = false;"
}

// SetMatchingWindowFullscreen validates the identity in the mutation script.
func (k *KWinScriptManager) SetMatchingWindowFullscreen(ctx context.Context, expected Info, enabled bool) (bool, error) {
	return k.runMatchingWindowAction(ctx, expected, kwinFullscreenAction(enabled))
}

// RestoreByID restores the window identified by id.
func (k *KWinScriptManager) RestoreByID(ctx context.Context, id string) error {
	result, err := k.runScript(ctx, func(destination, iface string) string {
		return kwinFindByIDScript(id, destination, iface, kwinRestoreAction)
	})
	if err != nil {
		return err
	}
	return kwinActionResultByID(id, result)
}

const kwinRestoreAction = "w.setMaximize(false, false); w.minimized = false;"

// RestoreMatchingWindow validates the window identity in the mutation script.
func (k *KWinScriptManager) RestoreMatchingWindow(ctx context.Context, expected Info) (bool, error) {
	return k.runMatchingWindowAction(ctx, expected, kwinRestoreAction)
}

// InfoByID returns fresh information for the window identified by id.
func (k *KWinScriptManager) InfoByID(ctx context.Context, id string) (Info, error) {
	return k.windowByID(ctx, id, false)
}

// CheckWindowID reports whether the native ID still identifies a normal window.
//
//nolint:gocyclo // Compositor-specific lookup and identity evidence checks must fail closed independently.
func (k *KWinScriptManager) CheckWindowID(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if k != nil && k.conn != nil && len(id) == 38 && id[0] == '{' && id[37] == '}' {
		reply := k.conn.Object(kwinScriptSvc, "/KWin").CallWithContext(ctx, "org.kde.KWin.getWindowInfo", 0, id)
		if err := ctx.Err(); err != nil {
			return err
		}
		if reply.Err == nil && len(reply.Body) == 1 {
			if fields, ok := reply.Body[0].(map[string]dbus.Variant); ok && fields != nil {
				// getWindowInfo returns an empty map when the native ID is gone.
				if len(fields) == 0 {
					return ErrWindowNotFound
				}
				if kind, ok := fields["type"].Value().(int32); ok && kind == 0 && fields["uuid"].Value() == id {
					return nil
				}
			}
		}
	}
	// Older KWin versions and ambiguous native replies still use scripting.
	_, err := k.InfoByID(ctx, id)
	return err
}

// ActivateWindowByID selects and activates an exact normal window, returning
// the compositor's focus observation immediately after the request.
func (k *KWinScriptManager) ActivateWindowByID(ctx context.Context, id string) (Info, error) {
	return k.windowByID(ctx, id, true)
}

// RequestCloseByID selects one normal window and requests a graceful close in
// the same script, returning its identity for subsequent verification.
func (k *KWinScriptManager) RequestCloseByID(ctx context.Context, id string) (Info, error) {
	ctx = contextutil.Default(ctx)
	if script, ok := ctx.Value(kwinWorkflowKey{}).(*kwinWorkflow); ok && !script.actions && k != nil && k.desktopOwner != "" {
		data, err := script.request(ctx, k, id)
		if err != nil {
			return Info{}, err
		}
		return parseKWinCloseSnapshot(ctx, id, k.desktopOwner, data)
	}
	info, _, err := k.requestClose(ctx, id, nil)
	return info, err
}

// RequestAndObserveCloseByID can observe removal when the caller supplied
// a verification budget to start after acknowledging the request.
func (k *KWinScriptManager) RequestAndObserveCloseByID(ctx context.Context, id string) (Info, bool, error) {
	start := contextutil.KWinCloseVerificationStart(ctx)
	if start == nil {
		return k.requestClose(ctx, id, nil)
	}
	return k.requestClose(ctx, id, &kwinCloseObservation{id: id, start: start, removed: make(chan struct{}, 1)})
}

const kwinObserveCloseSelectedWindow = `
            var watching = false;
            var watched = w, watchedID = row.id;
            try {
                workspace.windowRemoved.connect(function(removed) {
                    if (removed === watched) {
                        var remaining = listFunc();
                        for (var index = 0; index < remaining.length; ++index) {
                            var candidate = remaining[index];
                            var nativeID = typeof candidate.internalId !== "undefined" ? candidate.internalId : candidate.windowId;
                            if (String(nativeID) === watchedID) return;
                        }`

const kwinReportClose = `
                        callDBus(%q, '/', %q, 'ReportWindowClosed', watchedID);`

const kwinObserveResult = `
                    }
                });
                watching = true;
            } catch (e) {}
            w.closeWindow();
            if (watching) result = "` + kwinObservingClose + `" + JSON.stringify(rows);
`

func (k *KWinScriptManager) requestClose(ctx context.Context, id string, observation *kwinCloseObservation) (Info, bool, error) {
	if id == "" {
		return Info{}, false, ErrWindowNotFound
	}
	ctx = contextutil.Default(ctx)
	var owner string
	data, err := k.runScriptTransaction(ctx, kwinScriptOptions{snapshotOwner: &owner, closeObservation: observation}, func(f *os.File, destination, iface string) (int, error) {
		loop, fields := kwinWindowLoop, kwinWindowFields
		// The CLI uses the selected identity for any follow-up verification.
		// Keep the complete pre-close guards but skip desktop and state reads.
		if contextutil.ProcessExit(ctx) && (observation != nil || contextutil.KWinMutationIdentity(ctx)) {
			loop, fields = kwinWindowIteration, kwinWindowIdentity+kwinWindowEnd
		}
		// Stage the common case in a single buffer. Long selectors grow normally.
		var inline [4096]byte
		source := append(inline[:0], "\nvar target = "...)
		source = jsonutil.AppendString(source, id)
		source = append(source, ";\n"...)
		source = append(source, loop...)
		source = append(source, kwinWindowFilter...)
		source = fmt.Appendf(source, kwinWindowMatch, "false", "selected = w;")
		source = append(source, fields...)
		source = fmt.Appendf(source, "\n"+kwinSelectedWindowLimit, strconv.IntSize-1)
		source = append(source, kwinSelectedWindowChecks...)
		if observation != nil {
			source = append(source, kwinObserveCloseSelectedWindow...)
			source = fmt.Appendf(source, kwinReportClose, destination, iface)
			source = append(source, kwinObserveResult...)
		} else {
			source = append(source, kwinCloseAction...)
		}
		source = fmt.Appendf(source, kwinSelectedWindowResult, kwinScriptErrorPrefix)
		source = fmt.Appendf(source, kwinWindowSnapshotReport, destination, iface)
		return f.Write(source)
	})
	if err != nil {
		return Info{}, false, err
	}
	info, err := parseKWinCloseSnapshot(ctx, id, owner, data)
	return info, err == nil && observation != nil && observation.verified, err
}

func parseKWinCloseSnapshot(ctx context.Context, id, owner, data string) (Info, error) {
	if strings.HasPrefix(data, kwinScriptErrorPrefix) {
		return Info{}, kwinActionResultByID(id, data)
	}
	var row [1]Info
	infos, err := parseKWinWindowListInto(data, row[:0])
	if err != nil {
		return Info{}, err
	}
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	if len(infos) != 1 || infos[0].StableID() != id {
		return Info{}, ErrWindowNotFound
	}
	infos[0].KWinOwner = owner
	return infos[0], nil
}

func (k *KWinScriptManager) windowByID(ctx context.Context, id string, activate bool) (Info, error) {
	if id == "" {
		return Info{}, ErrWindowNotFound
	}
	for info, err := range k.iterateWindows(ctx, false, id, activate) {
		if err != nil {
			return Info{}, err
		}
		if info.StableID() == id {
			return info, nil
		}
	}
	return Info{}, ErrWindowNotFound
}

// GeometryByID reports KWin frame bounds and preserves the normal-window
// selection used by InfoByID.
func (k *KWinScriptManager) GeometryByID(ctx context.Context, id string) (image.Rectangle, error) {
	ctx = contextutil.Default(ctx)
	if k != nil && k.conn != nil && len(id) == 38 && id[0] == '{' && id[37] == '}' {
		info, handled, err := k.nativeGeometry(ctx, id, false, false)
		if err != nil {
			return image.Rectangle{}, err
		}
		if handled {
			return image.Rect(info.X, info.Y, info.X+info.W, info.Y+info.H), nil
		}
	}
	info, err := k.InfoByID(ctx, id)
	if err != nil {
		return image.Rectangle{}, err
	}
	return image.Rect(info.X, info.Y, info.X+info.W, info.Y+info.H), nil
}

// GeometryInfoByID reads an exact window's caption and geometry. The native
// interface supplies the legacy fields; scripting supplies the paired bounds.
func (k *KWinScriptManager) GeometryInfoByID(ctx context.Context, id string) (Info, error) {
	ctx = contextutil.Default(ctx)
	if k != nil && k.conn != nil && len(id) == 38 && id[0] == '{' && id[37] == '}' {
		info, handled, err := k.nativeGeometry(ctx, id, true, false)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Info{}, ctxErr
		}
		if handled && err == nil {
			return k.enrichNativeGeometry(ctx, id, info)
		}
	}
	return k.InfoByID(ctx, id)
}

func (k *KWinScriptManager) enrichNativeGeometry(ctx context.Context, id string, info Info) (Info, error) {
	// Preserve room for cleanup and the native result when scripting stalls.
	budget := 250 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/3)
	}
	if budget > 0 {
		query, cancel := context.WithTimeout(context.WithValue(ctx, kwinUnloadBudgetKey{}, budget), budget)
		snapshot, err := k.InfoByID(query, id)
		cancel()
		if err == nil && info.FrameGeometry.Available() && info.FrameGeometry == snapshot.FrameGeometry {
			info.ClientGeometry = snapshot.ClientGeometry
		}
	}
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	return info, nil
}

// GeometryMutationInfoByID obtains a stable identity for a checked geometry
// action. Only an authenticated compositor may supply that identity over D-Bus.
func (k *KWinScriptManager) GeometryMutationInfoByID(ctx context.Context, id string) (Info, error) {
	ctx = contextutil.Default(ctx)
	if k != nil && k.conn != nil && k.desktopOwner != "" && len(id) == 38 && id[0] == '{' && id[37] == '}' {
		info, handled, err := k.nativeGeometry(ctx, id, true, true)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Info{}, ctxErr
		}
		if handled && err == nil {
			return info, nil
		}
	}
	return k.InfoByID(ctx, id)
}

// StackingInfoByID reads fresh identity and stacking state from the authenticated compositor.
func (k *KWinScriptManager) StackingInfoByID(ctx context.Context, id string) (Info, error) {
	ctx = contextutil.Default(ctx)
	if k != nil && k.conn != nil && k.desktopOwner != "" && len(id) == 38 && id[0] == '{' && id[37] == '}' {
		fields, err := k.nativeWindowInfo(ctx, id)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Info{}, ctxErr
		}
		if err == nil && fields != nil {
			info, hasIdentity := k.nativeWindowIdentity(id, fields)
			above, hasAbove := fields["keepAbove"].Value().(bool)
			below, hasBelow := fields["keepBelow"].Value().(bool)
			if hasIdentity && hasAbove && hasBelow {
				info.KeepAbove, info.KeepBelow = above, below
				return info, nil
			}
		}
	}
	return k.InfoByID(ctx, id)
}

func (k *KWinScriptManager) nativeWindowIdentity(id string, fields map[string]dbus.Variant) (Info, bool) {
	pid, hasPID := fields["pid"].Value().(int32)
	app, hasApp := fields["resourceName"].Value().(string)
	class, hasClass := fields["resourceClass"].Value().(string)
	return Info{NativeID: id, PID: pid, AppID: app, Class: class, KWinOwner: k.desktopOwner}, hasPID && pid >= 0 && hasApp && hasClass
}

//nolint:gocyclo // Native geometry reply parsing and validity checks form one compositor observation.
func (k *KWinScriptManager) nativeGeometry(ctx context.Context, id string, requireCaption, requireIdentity bool) (Info, bool, error) {
	fields, err := k.nativeWindowInfo(ctx, id)
	if err != nil || fields == nil {
		return Info{}, err != nil, err
	}
	caption, hasCaption := fields["caption"].Value().(string)
	if requireCaption && !hasCaption {
		return Info{}, false, nil
	}
	var dimensions [4]int
	var bounds [4]float64
	var fractional [4]bool
	for i, name := range [...]string{"x", "y", "width", "height"} {
		switch value := fields[name].Value().(type) {
		case int32:
			dimensions[i] = int(value)
			bounds[i] = float64(value)
		case float64:
			n, err := kwinGeometryInt(value, name)
			if err != nil {
				return Info{}, false, nil
			}
			dimensions[i] = n
			bounds[i] = value
			fractional[i] = value != float64(n)
		default:
			return Info{}, false, nil
		}
	}
	x, y, width, height := dimensions[0], dimensions[1], dimensions[2], dimensions[3]
	if width < 0 || height < 0 || x > math.MaxInt-width || y > math.MaxInt-height {
		return Info{}, false, nil
	}
	info := Info{
		NativeID: id, Title: caption, X: x, Y: y, W: width, H: height,
		CoordinateUnits: "logical", FrameGeometry: observedGeometry(bounds[0], bounds[1], bounds[2], bounds[3]),
		inexactFrameX: fractional[0], inexactFrameY: fractional[1],
		inexactFrameSize: fractional[2] || fractional[3],
	}
	if requireIdentity {
		pid, hasPID := fields["pid"].Value().(int32)
		app, hasApp := fields["resourceName"].Value().(string)
		class, hasClass := fields["resourceClass"].Value().(string)
		if !hasPID || pid < 0 || !hasApp || !hasClass {
			return Info{}, false, nil
		}
		info.PID, info.AppID, info.Class, info.KWinOwner = pid, app, class, k.desktopOwner
	}
	return info, true, nil
}

// UnderPointer checks only the topmost compositor hit. Filtering the whole
// stack for normal windows could expose a client underneath a popup.
func (k *KWinScriptManager) UnderPointer(ctx context.Context) (Info, error) {
	var owner string
	data, err := k.runScriptWithOwner(ctx, &owner, nil, func(dest, iface string) string {
		return fmt.Sprintf(`
var pos = workspace.cursorPos;
var hits = typeof workspace.windowAt === "function" && pos ? workspace.windowAt(pos, 1) : null;
var desktop = workspace.currentDesktop;
var activity = workspace.currentActivity;
var wins = hits && hits.length === 1 && hits[0].managed && !hits[0].popupWindow && hits[0].internalId ? hits : [];
`+kwinIterateWindows+kwinWindowDetails+`
callDBus(%q, '/', %q, 'ReportWindows', hits ? JSON.stringify(rows) : 'unsupported');
`, "false", "", dest, iface)
	})
	if err != nil {
		return Info{}, err
	}
	if data == "unsupported" {
		return Info{}, fmt.Errorf("KWin pointer hit testing: %w", ErrNotSupported)
	}
	infos, err := parseKWinWindowList(data)
	if err != nil {
		return Info{}, err
	}
	if len(infos) != 1 {
		return Info{}, fmt.Errorf("no unique normal window under pointer: %w", ErrWindowNotFound)
	}
	infos[0].KWinOwner = owner
	return infos[0], nil
}
