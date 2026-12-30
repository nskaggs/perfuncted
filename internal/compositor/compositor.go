// Package compositor detects which Wayland compositor (or X11 session) is
// running so that screen and window backends can select the right implementation
// without trial-and-error probing.
//go:build linux
// +build linux

package compositor

import (
	"context"
	"strings"
	"sync"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

// Session describes the detected runtime session environment.
type Session int

const (
	X11      Session = iota // no WAYLAND_DISPLAY; pure X11 or XWayland outer session
	KDE                     // KDE Plasma Wayland — use KWin D-Bus APIs
	Wlroots                 // wlroots compositor: sway, Hyprland, river, Wayfire
	GNOME                   // GNOME Wayland — most automation APIs unavailable
	Unknown                 // Wayland session, compositor unrecognised
	Cinnamon                // Cinnamon Wayland (Muffin)
)

func (s Session) String() string {
	switch s {
	case X11:
		return "X11"
	case KDE:
		return "KDE Plasma Wayland"
	case Wlroots:
		return "wlroots Wayland"
	case GNOME:
		return "GNOME Wayland"
	case Cinnamon:
		return "Cinnamon Wayland"
	default:
		return "unknown Wayland"
	}
}

// DirectX11Display returns the display used without a Wayland backend fallback.
func (s Session) DirectX11Display(rt env.Runtime) string {
	if s == X11 || rt.SocketPath() == "" {
		return rt.Display()
	}
	return ""
}

// DetectRuntime identifies the compositor represented by rt.
func DetectRuntime(rt env.Runtime) Session {
	found, _ := DetectRuntimeContext(context.Background(), rt)
	return found
}

// DetectRuntimeContext bounds Wayland protocol discovery by the requesting
// operation's deadline. A reachable but unresponsive compositor must not
// block authorization or backend selection after the caller cancels.
func DetectRuntimeContext(ctx context.Context, rt env.Runtime) (Session, error) {
	kind, registry, err := InspectRuntimeContext(ctx, rt)
	if registry != nil {
		_ = registry.Close()
	}
	return kind, err
}

// InspectRuntimeContext identifies the compositor and transfers an optional
// registry session so follow-up probes can reuse the same connection.
func InspectRuntimeContext(ctx context.Context, rt env.Runtime) (Session, *wl.Session, error) {
	return inspectRuntimeContext(ctx, rt, probeGlobalsContext)
}

// InspectOwnedRuntimeContext provides an independent registry connection for
// backends that release their own compositor objects by disconnecting.
func InspectOwnedRuntimeContext(ctx context.Context, rt env.Runtime) (Session, *wl.Session, error) {
	return inspectRuntimeContext(ctx, rt, func(ctx context.Context, rt env.Runtime) (Session, *wl.Session) {
		return probeGlobals(ctx, rt, wl.NewOwnedSessionContext)
	})
}

// RegistryFilter retains the interface names needed for compositor identification
// and a backend's own globals. The names are shared by independent sessions.
// Set Additional before first use and leave its contents unchanged.
type RegistryFilter struct {
	Additional []string
	once       sync.Once
	filter     wl.RegistryFilter
}

// Globals returns the private filter including compositor identification.
func (f *RegistryFilter) Globals() *wl.RegistryFilter {
	f.once.Do(func() {
		names := make([]string, 0, len(compositorInterfaces)+len(f.Additional))
		for _, entry := range compositorInterfaces {
			names = append(names, entry.name)
		}
		names = append(names, f.Additional...)
		f.filter.Interfaces = names
	})
	return &f.filter
}

// InspectOwnedRuntimeContext identifies the compositor on a private filtered connection.
func (f *RegistryFilter) InspectOwnedRuntimeContext(ctx context.Context, rt env.Runtime) (Session, *wl.Session, error) {
	return inspectRuntimeContext(ctx, rt, func(ctx context.Context, rt env.Runtime) (Session, *wl.Session) {
		return probeGlobals(ctx, rt, func(ctx context.Context, sock string) (*wl.Session, error) {
			return f.Globals().OpenContext(ctx, sock)
		})
	})
}

var detectionFilter RegistryFilter

// DetectOwnedRuntimeContext uses a private registry that keeps only the
// interfaces needed for compositor identification.
func DetectOwnedRuntimeContext(ctx context.Context, rt env.Runtime) (Session, error) {
	kind, registry, err := detectionFilter.InspectOwnedRuntimeContext(ctx, rt)
	if registry != nil {
		_ = registry.Close()
	}
	return kind, err
}

func inspectRuntimeContext(ctx context.Context, rt env.Runtime, probe func(context.Context, env.Runtime) (Session, *wl.Session)) (Session, *wl.Session, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return Unknown, nil, err
	}
	if rt.Get("WAYLAND_DISPLAY") == "" {
		return X11, nil, nil
	}

	// Probe the real compositor socket first. Flatpak may filter wlroots-
	// specific privileged protocol globals while leaving shared decoration
	// protocols. When no compositor-specific protocol is visible, preserve
	// an explicit Sway/wlroots session hint rather than mislabeling the socket.
	if s, registry := probe(ctx, rt); registry != nil {
		return registrySession(rt, s), registry, nil
	}
	if err := ctx.Err(); err != nil {
		return Unknown, nil, err
	}

	// Env-var fallbacks (fast but unreliable for nested sessions).
	if rt.Get("SWAYSOCK") != "" || rt.Get("HYPRLAND_INSTANCE_SIGNATURE") != "" {
		return Wlroots, nil, nil
	}
	desktop := strings.ToUpper(rt.Get("XDG_CURRENT_DESKTOP"))
	switch {
	case cinnamonDesktop(rt):
		return Cinnamon, nil, nil
	case desktopHasID(desktop, "KDE"):
		return KDE, nil, nil
	case desktopHasID(desktop, "GNOME"):
		return GNOME, nil, nil
	case desktopHasID(desktop, "SWAY"),
		desktopHasID(desktop, "HYPRLAND"),
		desktopHasID(desktop, "RIVER"),
		desktopHasID(desktop, "WAYFIRE"):
		return Wlroots, nil, nil
	}
	kwin := kwinOnBus(ctx, rt.Get("DBUS_SESSION_BUS_ADDRESS"))
	if err := ctx.Err(); err != nil {
		return Unknown, nil, err
	}
	if kwin {
		return KDE, nil, nil
	}
	return Unknown, nil, nil
}

func registrySession(rt env.Runtime, s Session) Session {
	// Muffin shares gtk_shell1 with Mutter. A desktop hint only selects
	// the candidate. Window control verifies the actual D-Bus owner.
	if (s == GNOME || s == Unknown) && cinnamonDesktop(rt) {
		return Cinnamon
	}
	if s != Unknown {
		return s
	}
	if wlrootsSessionHint(rt) {
		return Wlroots
	}
	return Unknown
}

func cinnamonDesktop(rt env.Runtime) bool {
	desktop := strings.ToUpper(rt.Get("XDG_CURRENT_DESKTOP"))
	return desktopHasID(desktop, "X-CINNAMON") || desktopHasID(desktop, "CINNAMON")
}

// wlrootsSessionHint is only used when the compositor registry is
// inconclusive. A strong KDE/GNOME registry signature still wins, so a
// nested compositor does not inherit a stale host desktop identity.
func wlrootsSessionHint(rt env.Runtime) bool {
	if rt.Get("SWAYSOCK") != "" || rt.Get("HYPRLAND_INSTANCE_SIGNATURE") != "" {
		return true
	}
	desktop := strings.ToUpper(rt.Get("XDG_CURRENT_DESKTOP"))
	return desktopHasID(desktop, "SWAY") ||
		desktopHasID(desktop, "HYPRLAND") ||
		desktopHasID(desktop, "RIVER") ||
		desktopHasID(desktop, "WAYFIRE")
}

// XDG_CURRENT_DESKTOP is a colon-separated list of desktop IDs, not a
// free-text description. Accept a genuine ID or its named variant (e.g.
// GNOME-Classic), but not vendor names that merely contain that string.
func desktopHasID(desktops, name string) bool {
	for _, desktop := range strings.Split(desktops, ":") {
		desktop = strings.TrimSpace(desktop)
		if desktop == name || strings.HasPrefix(desktop, name+"-") {
			return true
		}
	}
	return false
}

// probeGlobals connects to WAYLAND_DISPLAY and inspects the advertised
// interface names to determine the compositor family.
// Wlroots protocols seen on the actual socket take priority over KDE D-Bus
// presence, so nested sway/Hyprland sessions inside a KDE desktop are
// correctly identified as wlroots.
func probeGlobalsContext(ctx context.Context, rt env.Runtime) (Session, *wl.Session) {
	return probeGlobals(ctx, rt, wl.NewSessionContext)
}

func probeGlobals(ctx context.Context, rt env.Runtime, open func(context.Context, string) (*wl.Session, error)) (Session, *wl.Session) {
	sock := rt.SocketPath()
	if sock == "" {
		return 0, nil
	}
	// Use the Session helper to connect and synchronously collect globals.
	s, err := open(ctx, sock)
	if err != nil {
		return 0, nil
	}
	return ClassifyRegistry(s), s
}

// ClassifyRegistry identifies the compositor from the connected registry.
func ClassifyRegistry(s *wl.Session) Session {
	kind := Unknown
	s.VisitGlobals(func(ev wl.GlobalEvent) bool {
		switch compositorInterface(ev.Interface) {
		case Wlroots:
			kind = Wlroots
			return false
		case KDE:
			kind = KDE
		case GNOME:
			if kind == Unknown {
				kind = GNOME
			}
		}
		return true
	})
	return kind
}

var compositorInterfaces = [...]struct {
	name string
	kind Session
}{
	{"zwlr_screencopy_manager_v1", Wlroots},
	{"zwlr_foreign_toplevel_manager_v1", Wlroots},
	{"zwlr_virtual_keyboard_manager_v1", Wlroots},
	{"zwlr_virtual_pointer_manager_v1", Wlroots},
	// The KDE decoration interfaces that Sway also advertises do not identify KWin.
	{"org_kde_plasma_shell", KDE},
	{"kde_plasma_shell", KDE},
	{"gtk_shell1", GNOME},
	{"gtk_surface1", GNOME},
}

func compositorInterface(iface string) Session {
	for _, entry := range compositorInterfaces {
		if iface == entry.name {
			return entry.kind
		}
	}
	return Unknown
}

func kwinOnBus(ctx context.Context, addr string) bool {
	if addr == "" {
		return false
	}
	// Synchronous discovery also needs a ceiling when called without a deadline.
	probeCtx, cancel := dbusutil.ProbeContext(ctx)
	defer cancel()
	conn, err := dbusutil.SessionBusAddressContext(probeCtx, addr)
	if err != nil {
		return false
	}
	defer conn.Close()
	present, err := dbusutil.HasServiceContext(probeCtx, conn, "org.kde.KWin")
	return err == nil && present
}
