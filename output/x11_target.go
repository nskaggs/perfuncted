package output

import (
	"context"
	"errors"
	"fmt"
	"image"
	"slices"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/randr"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// X11Target is a RandR output observation in root framebuffer pixels.
// A point on a cloned or overlapping output cannot be targeted uniquely.
type X11Target struct {
	Display         string          `json:"display"`
	Name            string          `json:"name"`
	Root            uint32          `json:"root"`
	Output          uint32          `json:"output"`
	CRTC            uint32          `json:"crtc"`
	Mode            uint32          `json:"mode"`
	Rotation        uint16          `json:"rotation"`
	Bounds          image.Rectangle `json:"bounds"`
	RootBounds      image.Rectangle `json:"root_bounds"`
	Timestamp       uint32          `json:"timestamp"`
	ConfigTimestamp uint32          `json:"config_timestamp"`
}

// ErrX11TargetChanged reports a missing, ambiguous, or stale X11 output target.
var ErrX11TargetChanged = errors.New("output/x11: target is missing, ambiguous, or stale")

// ObserveX11Targets takes a fresh snapshot for a native X11 display.
func ObserveX11Targets(ctx context.Context, display string) ([]X11Target, error) {
	if display == "" {
		return nil, capability.ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(contextutil.Default(ctx), 500*time.Millisecond)
	defer cancel()
	conn, err := x11.OpenInlineRootWithSetup(ctx, display, func(conn *x11.XgbConnection) error { return conn.InitRandR() })
	if err != nil {
		return nil, err
	}
	defer conn.Abort()
	stop := context.AfterFunc(ctx, conn.Abort)
	defer stop()
	return ReadX11Targets(ctx, conn, display)
}

// ReadX11Targets uses only the supplied connection. Guarded dispatch calls
// this with the server grab held. Detached observation fences its reads with
// a second RandR configuration snapshot.
func ReadX11Targets(ctx context.Context, conn *x11.XgbConnection, display string) ([]X11Target, error) { //nolint:gocyclo // Keep the ordered snapshot, reply validation and final topology fence together.
	screen, ok := conn.DefaultRootGeometry()
	if !ok || screen.Root == 0 {
		return nil, ErrX11TargetChanged
	}
	resources, err := conn.GetScreenResourcesCurrent(screen.Root).Reply()
	if err != nil || resources == nil || len(resources.Outputs)+len(resources.Crtcs) > 64 {
		return nil, errors.Join(ErrX11TargetChanged, err)
	}
	geom, err := conn.GetGeometry(xproto.Drawable(screen.Root)).Reply()
	if err != nil || geom == nil || geom.Width == 0 || geom.Height == 0 {
		return nil, errors.Join(ErrX11TargetChanged, err)
	}
	var details x11.RandRDetails
	conn.GetRandRDetails(resources, &details)
	targets := make([]X11Target, 0, len(resources.Outputs))
	checkedCRTC := make(map[randr.Crtc]bool, len(resources.Crtcs))
	for index, id := range resources.Outputs {
		if canceled := ctx.Err(); canceled != nil {
			return nil, canceled
		}
		cookie := details.Output(index)
		if id == 0 || slices.Contains(resources.Outputs[:index], id) {
			return nil, ErrX11TargetChanged
		}
		if cookie == nil {
			cookie = conn.GetOutputInfo(id, resources.ConfigTimestamp)
		}
		wire, outputErr := cookie.Reply()
		if outputErr != nil || wire == nil || wire.Status != randr.SetConfigSuccess {
			return nil, errors.Join(ErrX11TargetChanged, outputErr)
		}
		if wire.Crtc == 0 {
			continue
		}
		if wire.Connection != randr.ConnectionConnected {
			return nil, fmt.Errorf("output/x11: active CRTC has unknown or disconnected output: %w", ErrX11TargetChanged)
		}
		crtc := details.Controller(wire.Crtc)
		if !slices.Contains(resources.Crtcs, wire.Crtc) {
			return nil, ErrX11TargetChanged
		}
		if crtc == nil {
			crtc = conn.GetCrtcInfo(wire.Crtc, resources.ConfigTimestamp)
		}
		current, crtcErr := crtc.Reply()
		name := trimX11Name(wire.Name)
		if crtcErr != nil || current == nil || current.Status != randr.SetConfigSuccess || current.Mode == 0 || name == "" || current.Width == 0 || current.Height == 0 {
			return nil, errors.Join(ErrX11TargetChanged, crtcErr)
		}
		if !checkedCRTC[wire.Crtc] {
			plain, viewportErr := conn.PlainRandRViewport(wire.Crtc)
			if viewportErr != nil || !plain {
				return nil, fmt.Errorf("output/x11: CRTC %d viewport cannot be verified: %w", wire.Crtc, errors.Join(ErrX11TargetChanged, viewportErr))
			}
			checkedCRTC[wire.Crtc] = true
		}
		x, y := int(current.X), int(current.Y)
		targets = append(targets, X11Target{Display: display, Name: name, Root: uint32(screen.Root), Output: uint32(id),
			CRTC: uint32(wire.Crtc), Mode: uint32(current.Mode), Rotation: current.Rotation,
			Bounds: image.Rect(x, y, x+int(current.Width), y+int(current.Height)), RootBounds: image.Rect(0, 0, int(geom.Width), int(geom.Height)),
			Timestamp: uint32(resources.Timestamp), ConfigTimestamp: uint32(resources.ConfigTimestamp)})
	}
	after, err := conn.GetScreenResourcesCurrent(screen.Root).Reply()
	if err != nil || after == nil || resources.ConfigTimestamp != after.ConfigTimestamp || resources.Timestamp != after.Timestamp ||
		!slices.Equal(resources.Crtcs, after.Crtcs) || !slices.Equal(resources.Outputs, after.Outputs) {
		return nil, fmt.Errorf("could not establish stable RandR topology: %w", errors.Join(ErrX11TargetChanged, err))
	}
	return targets, ctx.Err()
}

// ValidatePoints verifies an X11 target snapshot and that each point belongs
// solely to it. All coordinates are absolute root pixels.
func (target X11Target) ValidatePoints(current []X11Target, points ...image.Point) error {
	if !slices.Contains(current, target) {
		return ErrX11TargetChanged
	}
	for _, p := range points {
		if !p.In(target.Bounds) || !p.In(target.RootBounds) {
			return ErrX11TargetChanged
		}
		for _, other := range current {
			if other.Output != target.Output && p.In(other.Bounds) {
				return ErrX11TargetChanged
			}
		}
	}
	return nil
}
