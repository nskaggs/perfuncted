// Package window provides window management backends for X11 and Wayland.
package window

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"strconv"
	"strings"

	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// ErrNotSupported is returned when the backend cannot perform an operation.
var ErrNotSupported = errors.New("window: operation not supported on this compositor")

// ErrWindowNotFound is returned when a window matching the requested title or
// criteria could not be located.
var ErrWindowNotFound = errors.New("window: not found")

// ErrWindowAmbiguous is returned when a match identifies multiple windows.
var ErrWindowAmbiguous = errors.New("window: ambiguous match")

// ErrInvalidArgument is returned when a caller supplies geometry the backends
// cannot represent, such as a non-positive window edge.
var ErrInvalidArgument = errors.New("window: invalid argument")

// ErrDesktopNotFound indicates that a compositor-native desktop ID does not exist.
var ErrDesktopNotFound = errors.New("window: virtual desktop not found")

// DesktopInfo is one compositor-owned virtual desktop. Position is one-based.
// IDs follow native workspaces where the compositor exposes persistent
// identity. X11 identifies numbered slots within an X11 window manager.
type DesktopInfo struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Position int    `json:"position"`
	Current  bool   `json:"current"`
}

// Geometry is a desktop-global rectangle in the units reported by Info.
// The zero value represents unavailable geometry.
type Geometry struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// Available reports whether the rectangle has finite coordinates and positive dimensions.
func (g Geometry) Available() bool {
	return g.W > 0 && g.H > 0 && geometryFinite(g.X) && geometryFinite(g.Y) &&
		geometryFinite(g.W) && geometryFinite(g.H)
}

func geometryFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func observedGeometry(x, y, w, h float64) Geometry {
	g := Geometry{X: x, Y: y, W: w, H: h}
	if !g.Available() {
		return Geometry{}
	}
	return g
}

// Info describes a managed window.
// Note: Geometry fields (X,Y,W,H) are best-effort. Wayland's foreign-toplevel
// protocols do not always provide bounds; backends may leave them zero. Do not
// rely on these fields being present for all compositors — treat them as
// advisory. For Wayland, clients requiring accurate geometry should use a
// compositor-specific protocol (xdg-output) when available.
type Info struct {
	// SwayToplevel identifies the ext-foreign-toplevel handle within SessionID.
	SwayToplevel string `json:"-"`
	// ID preserves the backend's numeric identifier when one exists.
	ID uint64
	// NativeID is the authoritative backend identifier. It may be numeric
	// text or an opaque string such as a KWin UUID. A wlr- identifier is
	// valid only for the lifetime of that foreign-toplevel handle.
	NativeID string
	// Backend names the window system that issued the identity, when reported.
	Backend string `json:",omitempty"`
	// SessionID identifies the compositor instance that issued NativeID.
	SessionID string `json:",omitempty"`
	// CoordinateUnits describes the units of window geometry, when known.
	// "logical" is compositor desktop units; "pixels" is X11 root pixels.
	CoordinateUnits string `json:",omitempty"`
	// Visibility is "visible" or "hidden" when reported by the window system.
	Visibility string `json:",omitempty"`
	// Title is the current window title.
	Title string
	// AppID is the application identifier when reported by the backend.
	AppID string
	// Class is the window class when reported by the backend.
	Class string
	// PID is the owning process ID when reported by the backend.
	PID int32
	// X and Y are best-effort window coordinates.
	X, Y int
	// W and H are best-effort window dimensions.
	W, H int
	// FrameGeometry includes compositor or window manager decorations.
	FrameGeometry Geometry `json:",omitzero"`
	// ClientGeometry is the area inside the compositor or window manager
	// decorations. Client-drawn decorations can be inside this area.
	ClientGeometry Geometry `json:",omitzero"`
	// Runtime state gathered from the foreign-toplevel protocol.
	// Active reports whether the window is focused.
	Active bool
	// Minimized reports whether the window is minimized.
	Minimized bool
	// Maximized reports whether the window is maximized.
	Maximized bool
	// Fullscreen reports whether the window is fullscreen.
	Fullscreen bool
	// KDE and compatible backends may expose these compositor-owned states.
	// False/empty on other backends does not prove the property was queried.
	KeepAbove bool
	KeepBelow bool
	Shaded    bool
	// Shadeable reports whether the compositor permits true titlebar shading.
	Shadeable     bool
	OnAllDesktops bool
	// DesktopIDs is a comma-separated list of opaque compositor desktop IDs.
	// Keeping Info comparable preserves existing window snapshot semantics.
	DesktopIDs string
	// Tiled reports whether KWin associates the window with a tiling area;
	// third-party tiling scripts may use a different notion of tiled.
	Tiled bool
	// KWinOwner is the unique D-Bus owner that supplied this snapshot.
	KWinOwner string `json:"-"`
	// KWinShowingDesktop reports an observed active Show Desktop mode.
	KWinShowingDesktop bool `json:"-"`
	// KWinFrameCaptureEligible reports that KWin confirmed a mapped,
	// current-desktop window with integral logical frame geometry.
	KWinFrameCaptureEligible bool `json:"-"`
	inexactFrameX            bool
	inexactFrameY            bool
	inexactFrameSize         bool
}

// ExactFramePosition returns the live observation's frame origin and whether
// each axis was observed without rounding or parent-relative fallback.
func (info Info) ExactFramePosition() (x, y int, exactX, exactY bool) {
	hasGeometry := info.W > 0 && info.H > 0
	return info.X, info.Y, hasGeometry && !info.inexactFrameX, hasGeometry && !info.inexactFrameY
}

// MatchesFrameSize checks the requested size against current frame geometry,
// excluding missing, rounded, and parent-relative observations.
func (info Info) MatchesFrameSize(width, height int) bool {
	return !info.inexactFrameSize && info.W > 0 && info.H > 0 && info.W == width && info.H == height
}

// EventKind identifies a window lifecycle or focus notification.
type EventKind string

const (
	// WindowAddedEvent reports a newly visible window.
	WindowAddedEvent EventKind = "window-added"
	// WindowRemovedEvent reports a window that is no longer managed.
	WindowRemovedEvent EventKind = "window-removed"
	// WindowChangedEvent reports changed window metadata or state.
	WindowChangedEvent EventKind = "window-changed"
	// FocusChangedEvent reports a changed focus target.
	FocusChangedEvent EventKind = "focus-changed"
)

// Event is a window lifecycle or focus notification. Added and changed events
// carry Window; removed and focus events identify the affected window by ID.
type Event struct {
	Kind   EventKind
	Window Info
	ID     string
}

// EventSource is implemented by managers that provide window notifications.
// The stream is bounded and lossy: a slow consumer may miss events, including
// lifecycle and focus events. Consumers should read it promptly and refresh
// authoritative state with List or Window.Info when an event is received.
type EventSource interface {
	WindowEvents() <-chan Event
}

// Manager discovers desktop windows.
type Manager interface {
	// List returns all visible top-level windows.
	List(ctx context.Context) ([]Info, error)
	// IterateWindows returns an iterator over all visible top-level windows.
	IterateWindows(ctx context.Context) iter.Seq2[Info, error]
	// ActiveTitle returns the title of the currently focused window.
	ActiveTitle(ctx context.Context) (string, error)
	// Close releases backend resources.
	Close() error
}

// IDManager controls windows by stable native ID. Runtime backends returned by
// OpenRuntime implement this interface; it is separate from Manager so
// discovery-only fakes and integrations do not need meaningless control
// methods.
type IDManager interface {
	Manager
	// Handle-based operations target windows by their stable ID rather than
	// title substring. These avoid ambiguity when multiple windows share a
	// title prefix. Backends that cannot resolve a window by ID should return
	// ErrWindowNotFound.
	ActivateByID(ctx context.Context, id string) error
	MoveByID(ctx context.Context, id string, x, y int) error
	ResizeByID(ctx context.Context, id string, w, h int) error
	CloseWindowByID(ctx context.Context, id string) error
	MinimizeByID(ctx context.Context, id string) error
	MaximizeByID(ctx context.Context, id string) error
	FullscreenByID(ctx context.Context, id string) error
	UnfullscreenByID(ctx context.Context, id string) error
	RestoreByID(ctx context.Context, id string) error
	// InfoByID returns fresh window info for the given ID.
	InfoByID(ctx context.Context, id string) (Info, error)
}

// StableID returns the backend identifier, or "" if none was reported.
func (info Info) StableID() string {
	if info.NativeID != "" || info.ID == 0 {
		return info.NativeID
	}
	return strconv.FormatUint(info.ID, 10)
}

func numericID(id string) (uint64, error) {
	// StableID formats numeric handles in decimal. In particular, an ID such
	// as "010" must not silently select window 8. Preserve explicitly prefixed
	// numeric notation (notably X11's 0x handles) for callers that use it.
	base := 10
	if len(id) >= 2 && id[0] == '0' && strings.ContainsRune("xXoObB", rune(id[1])) {
		base = 0
	}
	value, err := strconv.ParseUint(id, base, 64)
	if err != nil {
		return 0, fmt.Errorf("window: invalid numeric id %q: %w", id, err)
	}
	return value, nil
}

func signedNumericID(id string) (uint64, error) {
	value, err := numericID(id)
	if err != nil {
		return 0, err
	}
	if value > 1<<63-1 {
		return 0, fmt.Errorf("window: numeric id %q exceeds signed 64-bit range", id)
	}
	return value, nil
}

// OpenRuntime returns the best available Manager for rt.
func OpenRuntime(rt env.Runtime) (Manager, error) {
	return OpenRuntimeContext(context.Background(), rt)
}

// OpenRuntimeContext opens the window backend for rt while honoring ctx during
// context-aware transport setup.
func OpenRuntimeContext(ctx context.Context, rt env.Runtime) (Manager, error) { //nolint:gocyclo // Explicit backend priority and cancellation exits keep fallback behavior auditable.
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if display := rt.Display(); display != "" && rt.SocketPath() == "" {
		return openX11Runtime(ctx, display)
	}
	swayPeer := contextutil.SwayPeerStartup(ctx)
	if (swayPeer || contextutil.ActiveTitleStartup(ctx)) && rt.Get("WAYLAND_SOCKET") == "" {
		if manager := probeSwayOnWaylandPeer(ctx, rt.Get("SWAYSOCK"), rt.SocketPath(), swayPeer); manager != nil {
			return manager, nil
		}
	}
	if (contextutil.VirtualDesktopStartup(ctx) || contextutil.KWinWindowReadStartup(ctx)) &&
		rt.Get("WAYLAND_SOCKET") == "" && strings.EqualFold(rt.Get("XDG_CURRENT_DESKTOP"), "KDE") {
		if socket, addr := rt.SocketPath(), rt.Get("DBUS_SESSION_BUS_ADDRESS"); socket != "" && addr != "" {
			if manager := openKWinPeer(ctx, addr, socket); manager != nil {
				return manager, nil
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
	}
	// A KDE session hint can start a private bus handshake while Wayland
	// identifies the compositor. Only the registry-selected backend can
	// proceed with an operation, including in a nested Wayland session.
	var pendingKWin <-chan kwinOpenResult
	if (contextutil.KWinWindowCommandStartup(ctx) || contextutil.VirtualDesktopStartup(ctx)) &&
		strings.EqualFold(rt.Get("XDG_CURRENT_DESKTOP"), "KDE") &&
		rt.SocketPath() != "" && rt.Get("DBUS_SESSION_BUS_ADDRESS") != "" {
		var cancel context.CancelFunc
		pendingKWin, cancel = beginKWinWindowOpen(ctx, rt.Get("DBUS_SESSION_BUS_ADDRESS"))
		defer cancel()
	}
	compositorKind, workspaceActivation, detectErr := detectWindowCompositor(ctx, rt)
	if detectErr != nil {
		return nil, detectErr
	}
	switch compositorKind {
	case compositor.KDE:
		m, err := finishKWinWindowOpen(ctx, rt.Get("DBUS_SESSION_BUS_ADDRESS"), pendingKWin)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, fmt.Errorf("window: KDE detected but KWin scripting unavailable: %w", err)
		}
		return m, nil

	case compositor.Wlroots:
		if m, err := NewSwayManagerRuntimeContext(ctx, rt); err == nil {
			m.workspaceActivation = workspaceActivation && m.displaySocket != ""
			return m, nil
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		m, err := NewWaylandWindowManagerForSocketContext(ctx, rt.SocketPath())
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, fmt.Errorf("window: no window manager available on this wlroots compositor: %w", err)
		}
		return m, nil

	case compositor.Cinnamon:
		return openCinnamon(ctx, rt)

	case compositor.GNOME:
		return openGNOMERuntimeContext(ctx, rt)

	case compositor.Unknown:
		if m, err := NewWaylandWindowManagerForSocketContext(ctx, rt.SocketPath()); err == nil {
			return m, nil
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if display := rt.Display(); display != "" {
			return openX11Runtime(ctx, display)
		}
		return nil, fmt.Errorf("window: unsupported Wayland compositor")

	default: // X11 / XWayland
		d := rt.Display()
		if d == "" {
			return nil, fmt.Errorf("window: no display (set WAYLAND_DISPLAY or DISPLAY)")
		}
		return openX11Runtime(ctx, d)
	}
}

func openGNOMERuntimeContext(ctx context.Context, rt env.Runtime) (Manager, error) {
	if m, err := NewGnomeNativeManagerForRuntimeContext(ctx, rt); err == nil {
		return m, nil
	} else if errors.Is(err, gnomebridge.ErrSessionRestartRequired) {
		return nil, err
	} else if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	m, err := NewGnomeManagerForBusContext(ctx, rt.Get("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("window: GNOME Shell Eval unavailable (unsafe mode required): %w", err)
	}
	return m, nil
}

// openX11Runtime does not expose a typed-nil backend when the X11
// connection cannot be established.
func openX11Runtime(ctx context.Context, display string) (Manager, error) {
	backend, err := newX11BackendContext(ctx, display)
	if err != nil {
		return nil, err
	}
	return backend, nil
}

// One-shot Sway and KWin commands use IPC after compositor discovery. They
// can close a private registry as soon as its compositor markers are read.
func detectWindowCompositor(ctx context.Context, rt env.Runtime) (compositor.Session, bool, error) {
	if contextutil.WindowDiscoveryStartup(ctx) && rt.Get("SWAYSOCK") != "" {
		kind, err := compositor.DetectOwnedRuntimeContext(ctx, rt)
		return kind, false, err
	}
	if rt.Get("WAYLAND_SOCKET") == "" && contextutil.KWinWindowCommandStartup(ctx) {
		kind, err := compositor.DetectOwnedRuntimeContext(ctx, rt)
		return kind, false, err
	}
	inspect := compositor.InspectRuntimeContext
	if rt.Get("WAYLAND_SOCKET") == "" && contextutil.VirtualDesktopStartup(ctx) {
		inspect = workspaceRegistry.InspectOwnedRuntimeContext
	}
	kind, registry, err := inspect(ctx, rt)
	if registry == nil {
		return kind, false, err
	}
	defer registry.Close() //nolint:contextcheck // Close even after the discovery context expires.
	return kind, kind == compositor.Wlroots && swayWorkspaceGlobal(registry) != 0, err
}

// ProbeRuntime returns availability details for rt in backend priority order.
func ProbeRuntime(rt env.Runtime) []probe.Result {
	return ProbeRuntimeContext(context.Background(), rt)
}

// ProbeRuntimeContext bounds availability checks by ctx.
func ProbeRuntimeContext(ctx context.Context, rt env.Runtime) []probe.Result {
	ctx = contextutil.Default(ctx)
	kind, registry, err := compositor.InspectRuntimeContext(ctx, rt)
	if registry != nil {
		defer registry.Close()
	}
	if err != nil {
		return nil
	}
	if display := kind.DirectX11Display(rt); display != "" {
		return []probe.Result{x11.ProbeDisplay(ctx, display)}
	}
	globals := wl.ListGlobalsContext(ctx, rt.SocketPath())

	return probe.SelectBest([]probe.Result{
		checkKWinScript(ctx, rt, kind),
		checkCinnamon(ctx, rt, kind),
		gnomebridge.ProbeCapabilityContext(ctx, rt, gnomebridge.CapabilityWindows),
		checkGnomeShellEval(ctx, rt, kind),
		checkForeignToplevel(globals),
	})
}

func checkKWinScript(ctx context.Context, rt env.Runtime, kind compositor.Session) probe.Result {
	r := probe.Result{Name: "kwin-scripting"}
	if kind != compositor.KDE {
		r.Reason = "not a KDE Plasma session"
		return r
	}
	if rt.Get("DBUS_SESSION_BUS_ADDRESS") == "" {
		r.Reason = "D-Bus unavailable"
		return r
	}
	ctx, cancel := dbusutil.ProbeContext(ctx)
	defer cancel()
	conn, err := dbusutil.SessionBusAddressContext(ctx, rt.Get("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		r.Reason = fmt.Sprintf("D-Bus unavailable: %v", err)
		return r
	}
	defer conn.Close()
	var intro string
	obj := conn.Object("org.kde.KWin", "/Scripting")
	if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Introspectable.Introspect", 0).Store(&intro); err != nil {
		r.Reason = fmt.Sprintf("org.kde.kwin.Scripting not accessible: %v", err)
		return r
	}
	if strings.Contains(intro, "org.kde.kwin.Scripting") {
		r.Available = true
		r.Reason = "org.kde.kwin.Scripting accessible"
	} else {
		r.Reason = "org.kde.kwin.Scripting interface absent"
	}
	return r
}

func checkGnomeShellEval(ctx context.Context, rt env.Runtime, kind compositor.Session) probe.Result {
	r := probe.Result{Name: "gnome-shell-eval"}
	if kind != compositor.GNOME {
		r.Reason = "not a GNOME session"
		return r
	}
	ctx, cancel := dbusutil.ProbeContext(ctx)
	defer cancel()
	g, err := NewGnomeManagerForBusContext(ctx, rt.Get("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		r.Reason = err.Error()
		return r
	}
	g.Close()
	r.Available = true
	r.Reason = "org.gnome.Shell.Eval on session bus (unsafe mode)"
	return r
}

func checkForeignToplevel(globals map[string]bool) probe.Result {
	r := probe.Result{Name: "foreign-toplevel"}
	if globals == nil {
		r.Reason = "no Wayland session"
		return r
	}
	if globals["zwlr_foreign_toplevel_manager_v1"] {
		r.Available = true
		r.Reason = "zwlr_foreign_toplevel_manager_v1 advertised"
		return r
	}
	if globals["ext_foreign_toplevel_list_v1"] {
		r.Available = true
		r.Reason = "ext_foreign_toplevel_list_v1 advertised"
		return r
	}
	r.Reason = "no foreign-toplevel protocol advertised"
	return r
}

// OpenKWinGeometryRuntimeContext opens the backend for a one-shot KWin
// geometry query. Use the normal discovery path if the socket and D-Bus
// service cannot be authenticated as the same compositor.
func OpenKWinGeometryRuntimeContext(ctx context.Context, rt env.Runtime) (Manager, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rt.Get("WAYLAND_SOCKET") == "" && strings.EqualFold(rt.Get("XDG_CURRENT_DESKTOP"), "KDE") {
		if socket, addr := rt.SocketPath(), rt.Get("DBUS_SESSION_BUS_ADDRESS"); socket != "" && addr != "" {
			if manager := openKWinPeer(ctx, addr, socket); manager != nil {
				return manager, nil
			}
		}
	}
	return OpenRuntimeContext(contextutil.WithKWinWindowCommandStartup(ctx), rt)
}
