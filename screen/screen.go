// Package screen provides screen capture backends for X11 and Wayland.
package screen

import (
	"context"
	"errors"
	"fmt"
	"image"
	"strings"

	"github.com/godbus/dbus/v5"

	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/internal/util"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// Screenshotter captures a rectangular region of the screen.
type Screenshotter interface {
	// Grab captures rect, or the full screen when rect is empty.
	Grab(ctx context.Context, rect image.Rectangle) (image.Image, error)
	// GrabFullHash returns a fast pixel hash of the entire screen.
	// Backends that implement CanonicalHashing may optimize this to avoid
	// intermediate image allocations.
	GrabFullHash(ctx context.Context) (uint32, error)
	// GrabRegionHash returns a fast pixel hash for the specified rectangle.
	// Implementations may avoid allocating an image or doing BGRA->RGBA decoding
	// when possible, but find.GrabHash dispatches here only when the backend's
	// CanonicalHashing marker proves pixel equivalence.
	GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error)
	// Close releases capture resources.
	Close() error
}

// ResolutionWithContext returns the screen resolution of sc using the provided
// context. A context-aware resolver is preferred, then Resolver
// interface, and finally a full-output grab (zero rect) is tried with ctx.
func ResolutionWithContext(ctx context.Context, sc Screenshotter) (int, int, error) {
	if err := util.CheckAvailable("screen", sc); err != nil {
		return 0, 0, err
	}
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if r, ok := sc.(interface {
		ResolutionWithContext(context.Context) (width, height int, err error)
	}); ok {
		width, height, err := r.ResolutionWithContext(ctx)
		return validatedResolution(ctx, width, height, err)
	}
	if r, ok := sc.(Resolver); ok {
		width, height, err := r.Resolution()
		return validatedResolution(ctx, width, height, err)
	}
	return resolutionFromGrab(ctx, sc)
}

// validatedResolution preserves resolver errors, caller cancellation, and
// geometry validation equally for context-aware and legacy resolution APIs.
func validatedResolution(ctx context.Context, width, height int, err error) (int, int, error) {
	if err != nil {
		return 0, 0, errors.Join(ctx.Err(), err)
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if width <= 0 || height <= 0 {
		return 0, 0, fmt.Errorf("screen: resolver reported invalid resolution %dx%d", width, height)
	}
	return width, height, nil
}

// resolutionFromGrab is the conservative fallback when no authoritative
// output geometry interface is implemented by the screenshot backend.
func resolutionFromGrab(ctx context.Context, sc Screenshotter) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	img, err := sc.Grab(ctx, image.Rect(0, 0, 0, 0))
	if err != nil {
		return 0, 0, errors.Join(ctx.Err(), fmt.Errorf("screen: resolution probe: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if util.IsNil(img) {
		return 0, 0, fmt.Errorf("screen: resolution probe returned nil image")
	}
	bounds := img.Bounds()
	if bounds.Dx() <= 0 || bounds.Dy() <= 0 {
		return 0, 0, fmt.Errorf("screen: resolution probe returned invalid image bounds %v", bounds)
	}
	return bounds.Dx(), bounds.Dy(), nil
}

// Resolver reports the output resolution. Backends that track output geometry
// (e.g. via wl_output mode events) implement this directly. For backends that
// don't, Resolution() falls back to a full-screen grab.
type Resolver interface {
	Resolution() (width, height int, err error)
}

// OpenRuntime returns the best available Screenshotter for rt.
func OpenRuntime(rt env.Runtime) (Screenshotter, error) { //nolint:gocyclo
	return OpenRuntimeContext(context.Background(), rt)
}

var kwinAreaFilter = compositor.RegistryFilter{Additional: []string{"wl_output", "zxdg_output_manager_v1"}}
var grabFilter = compositor.RegistryFilter{Additional: []string{"wl_output", "wl_shm", "ext_image_copy_capture_manager_v1", "ext_output_image_capture_source_manager_v1", toplevelSourceManager, toplevelList}}

// OpenRuntimeContext opens the screenshot backend for rt while honoring ctx
// during context-aware transport setup.
//
//nolint:gocyclo // Backend routing and transfer of registry ownership must preserve the explicit fallback order.
func OpenRuntimeContext(ctx context.Context, rt env.Runtime) (Screenshotter, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	display, socket, selected := rt.Display(), rt.SocketPath(), rt.Get("PF_SCREEN_BACKEND")
	bus := rt.Get("DBUS_SESSION_BUS_ADDRESS")
	x11 := func() (Screenshotter, error) { return newX11BackendContext(ctx, display) }
	if display != "" && socket == "" && selected == "" {
		if contextutil.ScreenResolutionStartup(ctx) {
			return openX11Resolution(ctx, display)
		}
		if contextutil.ScreenPointsStartup(ctx) {
			x11 = func() (Screenshotter, error) { return openX11RootCapture(ctx, display) }
		}
		return openScreenBackends(ctx, nil, x11)
	}
	var kind compositor.Session
	var registry *wl.Session
	var err error
	grab := contextutil.ScreenGrabStartup(ctx)
	kwinArea := kwinStartupArea(grab, contextutil.ScreenHashStartup(ctx))
	if request := contextutil.ScreenVerifiedGrabStartup(ctx); request != nil && rt.Get("WAYLAND_SOCKET") == "" {
		kwinArea = kwinStartupArea(request, nil)
	}
	kwinDiscovery := kwinArea != nil &&
		(selected == "kwin-shot2" || selected == "" && strings.EqualFold(rt.Get("XDG_CURRENT_DESKTOP"), "KDE"))
	var kwinConnection <-chan *dbus.Conn
	if kwinDiscovery && bus != "" {
		var cancel context.CancelFunc
		kwinConnection, cancel = beginKWinShotConnection(ctx, bus)
		defer cancel()
	}
	switch {
	case kwinDiscovery:
		kind, registry, err = kwinAreaFilter.InspectOwnedRuntimeContext(ctx, rt)
	case selected == "" && socket != "" && rt.Get("WAYLAND_SOCKET") == "" && grab != nil:
		kind, registry, err = grabFilter.InspectOwnedRuntimeContext(ctx, rt)
		if kind != compositor.Wlroots && kind != compositor.Unknown && registry != nil {
			_ = registry.Close()
			registry = nil
		}
	default:
		kind, err = compositor.DetectRuntimeContext(ctx, rt)
	}
	defer func() {
		if registry != nil {
			_ = registry.Close()
		}
	}()
	if err != nil {
		return nil, err
	}
	kwin := func() (Screenshotter, error) {
		owned := registry
		registry = nil
		geometrySocket := socket
		if rt.Get("WAYLAND_SOCKET") != "" {
			geometrySocket = ""
		}
		return newKWinShotBackendContext(ctx, bus, geometrySocket, owned, kwinConnection)
	}
	if selected != "" {
		return openExplicitScreenBackend(ctx, selected, kind == compositor.KDE, kwin)
	}

	wlr := func() (Screenshotter, error) {
		var backend *WlrScreencopyBackend
		var err error
		if !kwinDiscovery && registry != nil {
			backend, err = wlrScreencopyFromRegistry(socket, registry)
		} else {
			backend, err = NewWlrScreencopyBackendForSocketContext(ctx, socket)
		}
		if err == nil {
			backend.swaySocket = rt.Get("SWAYSOCK")
		}
		return backend, err
	}
	ext := func() (Screenshotter, error) {
		if !kwinDiscovery && registry != nil {
			owned := registry
			registry = nil
			return newExtCaptureBackend(ctx, owned)
		}
		return NewExtCaptureBackendForSocketContext(ctx, socket)
	}
	portal := func() (Screenshotter, error) { return NewPortalDBusBackendForBusContext(ctx, bus) }
	switch kind {
	case compositor.KDE:
		return openScreenBackends(ctx, errors.New("screen: KDE requires KWin.ScreenShot2 auth or xdg-desktop-portal"), kwin, ext, portal)
	case compositor.Wlroots:
		return openScreenBackends(ctx, errors.New("screen: wlroots compositor but no screencopy protocol available"), wlr, ext)
	case compositor.GNOME:
		native := func() (Screenshotter, error) { return NewGnomeNativeScreenBackendForRuntimeContext(ctx, rt) }
		shell := func() (Screenshotter, error) { return NewGnomeShellScreenshotBackendForBusContext(ctx, bus) }
		return openScreenBackends(ctx, errors.New("screen: GNOME Wayland requires GNOME Shell unsafe mode or xdg-desktop-portal"), native, shell, portal)
	case compositor.X11:
		if display == "" {
			return nil, fmt.Errorf("screen: no display (set WAYLAND_DISPLAY or DISPLAY)")
		}
		return openScreenBackends(ctx, nil, x11)
	default:
		if display != "" {
			return openScreenBackends(ctx, nil, wlr, ext, portal, x11)
		}
		return openScreenBackends(ctx, errors.New("screen: unsupported Wayland compositor"), wlr, ext, portal)
	}
}

func openExplicitScreenBackend(ctx context.Context, selected string, kde bool, kwin func() (Screenshotter, error)) (Screenshotter, error) {
	if selected != "kwin-shot2" || !kde {
		return nil, fmt.Errorf("screen: unsupported explicit backend %q for this session", selected)
	}
	return openScreenBackends(ctx, nil, kwin)
}

// openScreenBackends owns acquisition until a usable backend can be returned.
// A nil fallback preserves the final constructor error.
func openScreenBackends(ctx context.Context, fallback error, candidates ...func() (Screenshotter, error)) (Screenshotter, error) {
	var lastErr error
	for _, open := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		backend, err := open()
		if !util.IsNil(backend) {
			if err == nil && ctx.Err() == nil {
				return backend, nil
			}
			err = errors.Join(err, backend.Close())
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errors.Join(ctxErr, err)
		}
		if errors.Is(err, gnomebridge.ErrSessionRestartRequired) {
			return nil, err
		}
		if err == nil {
			err = errors.New("screen: constructor returned no backend")
		}
		lastErr = err
	}
	if fallback != nil {
		return nil, fallback
	}
	return nil, lastErr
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
	if selected := rt.Get("PF_SCREEN_BACKEND"); selected != "" {
		if selected == "kwin-shot2" {
			return probe.SelectBest([]probe.Result{checkKWinShot(ctx, rt, kind)})
		}
		return []probe.Result{{Name: selected, Reason: "unsupported explicit backend"}}
	}
	if display := kind.DirectX11Display(rt); display != "" {
		return []probe.Result{x11.ProbeDisplay(ctx, display)}
	}
	var globals map[string]bool
	outputs := 0
	if registry != nil {
		globals = make(map[string]bool)
		registry.VisitGlobals(func(event wl.GlobalEvent) bool {
			globals[event.Interface] = true
			if event.Interface == "wl_output" {
				outputs++
			}
			return true
		})
	}
	wlrCapture, extCapture := checkWlrScreencopy(globals), checkExtCapture(globals)
	if outputs > 1 {
		const limitation = "Whole-desktop capture requires exactly one output."
		if wlrCapture.Available {
			wlrCapture.Limitation = limitation
			if rt.Get("SWAYSOCK") != "" || discoverSwaySocket(registry.Ctx, rt.SocketPath()) != "" {
				wlrCapture.Limitation = "Whole-desktop resolution requires exactly one output. On Sway, screenshots and hashes can combine outputs with complete, nonoverlapping coverage at one integer scale. Use pf output list to inspect the layout."
			}
		}
		if extCapture.Available {
			extCapture.Limitation = limitation
		}
	}

	return probe.SelectBest([]probe.Result{
		checkKWinShot(ctx, rt, kind),
		gnomebridge.ProbeCapabilityContext(ctx, rt, gnomebridge.CapabilityScreen),
		wlrCapture,
		extCapture,
		checkGnomeShellScreenshot(ctx, rt, kind),
		checkPortalDbus(ctx, rt),
	})
}

func checkKWinShot(ctx context.Context, rt env.Runtime, kind compositor.Session) probe.Result {
	r := probe.Result{Name: "kwin-shot2"}
	if kind != compositor.KDE {
		r.Reason = "not a KDE Plasma session"
		return r
	}
	// The native constructor verifies capture authorization as well as
	// D-Bus reachability.
	ctx, cancel := dbusutil.ProbeContext(ctx)
	defer cancel()
	b, err := NewKWinShotBackendForBusContext(ctx, rt.Get("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		r.Reason = "native capture probe failed: " + err.Error()
		return r
	}
	b.Close() //nolint:contextcheck // The probe owns the backend and must close it even after timeout.
	r.Available = true
	r.Reason = "org.kde.KWin on session bus"
	return r
}

func checkWlrScreencopy(globals map[string]bool) probe.Result {
	r := probe.Result{Name: "wlr-screencopy"}
	if globals == nil {
		r.Reason = "no Wayland session"
		return r
	}
	if globals["zwlr_screencopy_manager_v1"] {
		r.Available = true
		r.Reason = "zwlr_screencopy_manager_v1 advertised"
	} else {
		r.Reason = "zwlr_screencopy_manager_v1 not advertised"
	}
	return r
}

func checkExtCapture(globals map[string]bool) probe.Result {
	r := probe.Result{Name: "ext-image-copy-capture"}
	if ok, reason := extCaptureAvailable(globals); ok {
		r.Available = true
		r.Reason = reason
	} else {
		r.Reason = reason
	}
	return r
}

func checkPortalDbus(ctx context.Context, rt env.Runtime) probe.Result {
	r := probe.Result{Name: "portal"}
	if rt.Get("DBUS_SESSION_BUS_ADDRESS") == "" {
		r.Reason = "D-Bus session unavailable"
		return r
	}
	ctx, cancel := dbusutil.ProbeContext(ctx)
	defer cancel()
	conn, err := dbusutil.SessionBusAddressContext(ctx, rt.Get("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		r.Reason = "D-Bus session unavailable"
		return r
	}
	defer conn.Close()
	if err := checkScreenshotPortal(ctx, conn); err != nil {
		r.Reason = err.Error()
		return r
	}
	r.Available = true
	r.Reason = "Screenshot interface on session bus (capture may require consent)"
	return r
}

func checkGnomeShellScreenshot(ctx context.Context, rt env.Runtime, kind compositor.Session) probe.Result {
	r := probe.Result{Name: "gnome-shell-screenshot"}
	if kind != compositor.GNOME {
		r.Reason = "not a GNOME session"
		return r
	}
	ctx, cancel := dbusutil.ProbeContext(ctx)
	defer cancel()
	b, err := NewGnomeShellScreenshotBackendForBusContext(ctx, rt.Get("DBUS_SESSION_BUS_ADDRESS"))
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "not on session bus"):
			r.Reason = "org.gnome.Shell.Screenshot not on session bus"
		default:
			r.Reason = err.Error()
		}
		return r
	}
	b.Close()
	r.Available = true
	r.Reason = "org.gnome.Shell.Screenshot on session bus (unsafe mode)"
	return r
}
