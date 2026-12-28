// Package output lists display outputs exposed by X11 and Wayland sessions.
package output

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

// Geometry describes an output rectangle in compositor coordinates.
type Geometry struct {
	// X is the left coordinate in compositor space.
	X int `json:"x"`
	// Y is the top coordinate in compositor space.
	Y int `json:"y"`
	// W is the output width in compositor space.
	W int `json:"w"`
	// H is the output height in compositor space.
	H int `json:"h"`
}

// Info describes a read-only display output.
type Info struct {
	// Name is the compositor-provided output name, when available.
	Name string `json:"name,omitempty"`
	// Backend identifies the backend that reported the output.
	Backend string `json:"backend"`
	// Geometry is the output rectangle in compositor coordinates, after rotation and scaling.
	Geometry Geometry `json:"geometry"`
	// ResolutionW is the physical pixel width, when available. Wayland reports the native mode width before rotation.
	ResolutionW int `json:"resolution_w,omitempty"`
	// ResolutionH is the physical pixel height, when available. Wayland reports the native mode height before rotation.
	ResolutionH int `json:"resolution_h,omitempty"`
	// RefreshMilliHz is the nominal current mode refresh rate in millihertz,
	// or zero when unknown. It does not measure frame delivery or variable refresh.
	RefreshMilliHz int `json:"refresh_millihz,omitempty"`
	// SwapsAxes reports a compositor transform that exchanges native mode
	// width and height in the displayed image.
	SwapsAxes bool `json:"swaps_axes,omitempty"`
	// Scale is the compositor scale factor.
	// For fractional scales, Scale is zero and ScaleNumerator/ScaleDenominator
	// carry the exact ratio when the backend can determine it. All three
	// fields are zero when the scale is unknown.
	Scale int `json:"scale,omitempty"`
	// ScaleNumerator and ScaleDenominator represent the logical-to-physical
	// scale as a reduced positive rational number when available.
	ScaleNumerator   int `json:"scale_numerator,omitempty"`
	ScaleDenominator int `json:"scale_denominator,omitempty"`
	// PhysicalW is the physical width in millimeters, when available.
	PhysicalW int `json:"physical_w,omitempty"`
	// PhysicalH is the physical height in millimeters, when available.
	PhysicalH int `json:"physical_h,omitempty"`
	// Make is the output manufacturer, when available.
	Make string `json:"make,omitempty"`
	// Model is the output model, when available.
	Model string `json:"model,omitempty"`
	// Description is the compositor-provided output description.
	Description string `json:"description,omitempty"`
	// Primary reports whether the output is the primary display.
	Primary bool `json:"primary,omitempty"`
	// Available reports whether the backend has current geometry for the output.
	Available bool `json:"available,omitempty"`
	// Reason describes an unavailable output when applicable.
	Reason string `json:"reason,omitempty"`
}

// ScreenPixelSize returns the mode size in the displayed image's X and Y
// axes. ResolutionW and ResolutionH retain the original mode dimensions.
func (o Info) ScreenPixelSize() (width, height int) {
	if o.SwapsAxes {
		return o.ResolutionH, o.ResolutionW
	}
	return o.ResolutionW, o.ResolutionH
}

// Lister lists available outputs.
type Lister interface {
	// List returns the outputs visible to the backend.
	List(ctx context.Context) ([]Info, error)
	// Close releases backend resources.
	Close() error
}

// OpenRuntime returns the best available output lister for rt.
func OpenRuntime(rt env.Runtime) (Lister, error) {
	return OpenRuntimeContext(context.Background(), rt)
}

// OpenRuntimeContext opens the output backend for rt while honoring ctx during
// context-aware transport setup.
//
//nolint:gocyclo // Backend routing keeps explicit selection and fallback ordering together.
func OpenRuntimeContext(ctx context.Context, rt env.Runtime) (Lister, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	display := rt.Display()
	sock := rt.SocketPath()
	if display != "" && sock == "" {
		return openX11Lister(ctx, display)
	}
	if sock != "" {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		oneShot := contextutil.OutputListStartup(ctx) && rt.Get("WAYLAND_SOCKET") == ""
		if oneShot || wl.SocketReachable(sock) {
			lister, err := newWaylandListerContext(ctx, sock, oneShot)
			if err == nil {
				return lister, nil
			}
			// A connected Unix stream already proves the socket exists.
			// Check the path after a failed dial to preserve the X11 fallback
			// for absent/non-socket paths and errors for failed live sockets.
			var dialErr *net.OpError
			if !oneShot || !errors.As(err, &dialErr) || dialErr.Op != "dial" || wl.SocketReachable(sock) {
				return nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if display != "" {
			return openX11Lister(ctx, display)
		}
		return nil, fmt.Errorf("output: WAYLAND_DISPLAY=%q socket unreachable", sock)
	}
	return nil, fmt.Errorf("output: no display or Wayland socket available")
}

// openX11Lister avoids returning a typed-nil *X11Lister through the Lister
// interface when the X11 connection cannot be established.
func openX11Lister(ctx context.Context, display string) (Lister, error) {
	lister, err := NewX11ListerContext(ctx, display)
	if err != nil {
		return nil, err
	}
	return lister, nil
}

// ProbeRuntime reports how the output lister would be selected.
func ProbeRuntime(rt env.Runtime) []probe.Result {
	return ProbeRuntimeContext(context.Background(), rt)
}

// ProbeRuntimeContext bounds availability checks by ctx.
func ProbeRuntimeContext(ctx context.Context, rt env.Runtime) []probe.Result {
	if ctx.Err() != nil {
		return nil
	}
	display := rt.Display()
	sock := rt.SocketPath()
	if display != "" && sock == "" {
		return []probe.Result{{Name: "x11", Available: true, Selected: true, Reason: "DISPLAY set"}}
	}
	if sock != "" {
		if !wl.SocketReachable(sock) {
			if display != "" {
				return []probe.Result{{Name: "x11", Available: true, Selected: true, Reason: "WAYLAND socket missing"}}
			}
			return []probe.Result{{Name: "wayland", Available: false, Reason: fmt.Sprintf("WAYLAND_DISPLAY=%q socket unreachable", sock)}}
		}
		kind, registry, err := compositor.InspectRuntimeContext(ctx, rt)
		if err != nil {
			return nil
		}
		if registry == nil {
			return []probe.Result{{Name: "wayland", Reason: "Wayland registry unavailable"}}
		}
		defer registry.Close()
		if len(outputGlobals(registry.GlobalsSnapshot())) == 0 {
			return []probe.Result{{Name: "wayland", Reason: "no wl_output globals advertised"}}
		}
		return []probe.Result{{Name: "wayland", Available: true, Selected: true, Reason: kind.String()}}
	}
	return []probe.Result{{Name: "output", Available: false, Reason: "no output source available"}}
}

// SupportedOperations returns the operations supported by the X11 lister.
func (l *X11Lister) SupportedOperations() []string { return capability.Operations("outputs") }

// SupportedOperations returns the operations supported by the Wayland lister.
func (l *WaylandLister) SupportedOperations() []string { return capability.Operations("outputs") }

// inventoryRows gives public snapshots independent storage. A private serial
// script can reuse its previous inventory, including space for inactive heads.
func inventoryRows(buffer *[]Info, count int) []Info {
	if buffer == nil {
		return make([]Info, count)
	}
	rows := *buffer
	if rows == nil || cap(rows) < count {
		rows = make([]Info, count)
	} else {
		// A RandR reply can include disconnected outputs or be retried
		// after a topology change. Only active rows will be populated.
		clear(rows)
		rows = rows[:count]
	}
	*buffer = rows
	return rows
}
