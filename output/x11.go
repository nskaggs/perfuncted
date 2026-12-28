package output

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/randr"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// X11Lister lists active RandR outputs as display outputs.
type X11Lister struct {
	conn           x11.Connection
	randrAvailable bool
	oneShot        bool
	closed         atomic.Bool
}

// NewX11Lister connects to an X11 display.
func NewX11Lister(display string) (*X11Lister, error) {
	return NewX11ListerContext(context.Background(), display)
}

// NewX11ListerContext opens an X11 display and discovers its RandR support.
func NewX11ListerContext(ctx context.Context, display string) (*X11Lister, error) {
	resolutionOnly := contextutil.ScreenResolutionStartup(ctx)
	oneShot := resolutionOnly || contextutil.OutputListStartup(ctx)
	open := x11.OpenWithSetup
	if oneShot {
		open = x11.OpenInlineRootWithSetup
	}
	var randrAvailable bool
	conn, err := open(ctx, display, func(conn *x11.XgbConnection) error {
		if resolutionOnly {
			screen, ok := conn.DefaultRootGeometry()
			if !ok || screen.Root == 0 {
				return errors.New("missing default screen")
			}
		}
		randrAvailable = conn.InitRandR() == nil
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("output/x11: %w", err)
	}
	return &X11Lister{conn: conn, randrAvailable: randrAvailable, oneShot: oneShot}, nil
}

// RootResolution reads the current dimensions of the X11 root window.
func (l *X11Lister) RootResolution(ctx context.Context) (int, int, error) {
	if err := l.listStateError(ctx); err != nil {
		return 0, 0, err
	}
	screen, ok := l.defaultRootGeometry()
	if !ok || screen.Root == 0 {
		return 0, 0, errors.New("output/x11: missing default screen")
	}
	if conn, ok := l.conn.(*x11.XgbConnection); ok {
		stop := context.AfterFunc(ctx, conn.Abort)
		defer stop()
	}
	reply, err := l.conn.GetGeometry(xproto.Drawable(screen.Root)).Reply()
	if stateErr := l.listStateError(ctx); stateErr != nil {
		return 0, 0, stateErr
	}
	if err != nil {
		return 0, 0, err
	}
	if reply == nil || reply.Width == 0 || reply.Height == 0 {
		return 0, 0, errors.New("output/x11: invalid root geometry")
	}
	return int(reply.Width), int(reply.Height), nil
}

// List returns the active connected RandR outputs in deterministic order.
//
//nolint:gocyclo // Keep the checked root fallback, cancellation, and RandR snapshot sequence explicit.
func (l *X11Lister) List(ctx context.Context) ([]Info, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("output/x11: list canceled: %w", err)
	}
	if l == nil || l.conn == nil {
		return nil, fmt.Errorf("output/x11: lister is not initialised")
	}
	if err := l.listStateError(ctx); err != nil {
		return nil, err
	}
	screen, ok := l.defaultRootGeometry()
	if err := l.listStateError(ctx); err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("output/x11: no default screen")
	}
	// A zero-sized root is not a drawable screen. Do not claim an
	// available root fallback with impossible display geometry.
	if screen.Width == 0 || screen.Height == 0 {
		return nil, fmt.Errorf("output/x11: invalid root screen dimensions %dx%d", screen.Width, screen.Height)
	}
	if !l.randrAvailable {
		return []Info{rootOutput(screen)}, nil
	}
	// The private reader waits for replies on this goroutine. Interrupt a
	// blocked read on cancellation, sharing the binding across serial lists.
	if conn, ok := l.conn.(*x11.XgbConnection); ok && l.oneShot && !contextutil.BindSerialOperationAbort(ctx, conn) {
		stop := context.AfterFunc(ctx, conn.Abort)
		defer stop()
	}
	outputs, err := l.currentRandROutputs(ctx, screen.Root)
	if err != nil {
		return nil, err
	}
	if err := l.listStateError(ctx); err != nil {
		return nil, err
	}
	if len(outputs) == 0 {
		return []Info{rootOutput(screen)}, nil
	}
	return outputs, nil
}

func (l *X11Lister) defaultRootGeometry() (x11.RootGeometry, bool) {
	if conn, ok := l.conn.(*x11.XgbConnection); ok {
		return conn.DefaultRootGeometry()
	}
	screen := l.conn.DefaultScreen()
	if screen == nil {
		return x11.RootGeometry{}, false
	}
	return x11.RootGeometry{Root: screen.Root, Width: screen.WidthInPixels, Height: screen.HeightInPixels}, true
}

func (l *X11Lister) listStateError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("output/x11: list canceled: %w", err)
	}
	if l.closed.Load() {
		return fmt.Errorf("output/x11: lister is closed: %w", net.ErrClosed)
	}
	return nil
}

var errRandRTopologyChanged = errors.New("RandR output configuration changed")

// A hotplug can invalidate the configuration timestamp between the resources,
// output and CRTC requests. Restart the entire snapshot once with a fresh timestamp.
func (l *X11Lister) currentRandROutputs(ctx context.Context, root xproto.Window) ([]Info, error) {
	var err error
	for range 2 {
		if stateErr := l.listStateError(ctx); stateErr != nil {
			return nil, stateErr
		}
		resourceCookie, primaryCookie := l.randrRootSnapshot(ctx, root)
		if stateErr := l.listStateError(ctx); stateErr != nil {
			return nil, stateErr
		}
		if resourceCookie == nil {
			// The initial miss permits root fallback. A failed refresh keeps the stale-snapshot error.
			return nil, err
		}
		resources, resourceErr := resourceCookie.Reply()
		if stateErr := l.listStateError(ctx); stateErr != nil {
			return nil, stateErr
		}
		if resourceErr != nil || resources == nil {
			return nil, err
		}
		var outputs []Info
		outputs, err = l.listRandROutputs(ctx, primaryCookie, resources)
		if !errors.Is(err, errRandRTopologyChanged) {
			return outputs, err
		}
	}
	return nil, err
}

func (l *X11Lister) randrRootSnapshot(ctx context.Context, root xproto.Window) (x11.RandRScreenResourcesCookie, x11.RandROutputPrimaryCookie) {
	if conn, ok := l.conn.(*x11.XgbConnection); ok {
		return conn.GetRandRRootSnapshot(root)
	}
	resources := l.conn.GetScreenResourcesCurrent(root)
	if resources == nil || l.listStateError(ctx) != nil {
		return resources, nil
	}
	return resources, l.conn.GetOutputPrimary(root)
}

func randrStatusError(status byte) error {
	switch status {
	case randr.SetConfigSuccess:
		return nil
	case randr.SetConfigInvalidConfigTime, randr.SetConfigInvalidTime:
		return errRandRTopologyChanged
	default:
		return fmt.Errorf("RandR configuration status %d", status)
	}
}

func randrPrimary(cookie x11.RandROutputPrimaryCookie) randr.Output {
	if cookie != nil {
		if reply, err := cookie.Reply(); err == nil && reply != nil {
			return reply.Output
		}
	}
	return 0
}

func (l *X11Lister) listRandROutputs(ctx context.Context, primaryCookie x11.RandROutputPrimaryCookie, resources *x11.RandRResources) ([]Info, error) {
	primary := randrPrimary(primaryCookie)

	var buffer *[]Info
	if l.oneShot {
		if rows := contextutil.OutputListBuffer[Info](ctx); rows != nil {
			buffer = &rows.Rows
		}
	}
	outputs := inventoryRows(buffer, len(resources.Outputs))[:0]
	var seen map[randr.Output]struct{}
	controllers := make(map[randr.Crtc]*x11.RandRCrtcInfo)
	var details x11.RandRDetails
	if conn, ok := l.conn.(*x11.XgbConnection); ok && l.listStateError(ctx) == nil {
		conn.GetRandRDetails(resources, &details)
	}
	for index, id := range resources.Outputs {
		if err := l.listStateError(ctx); err != nil {
			return nil, err
		}
		var info Info
		var active bool
		var err error
		if cookie := details.Output(index); cookie != nil {
			info, active, err = l.readRandROutput(ctx, id, resources, primary, controllers, cookie, &details)
		} else {
			// RandR None (zero) is not an output object; malformed resource
			// lists must not trigger a request for this invalid identifier.
			if id == 0 {
				continue
			}
			// RandR output IDs identify physical output objects. A repeated ID
			// must not duplicate a monitor or trigger redundant round trips.
			if _, exists := seen[id]; exists {
				continue
			}
			if seen == nil {
				seen = make(map[randr.Output]struct{}, len(resources.Outputs))
			}
			seen[id] = struct{}{}
			info, active, err = l.randrOutput(ctx, id, resources, primary, controllers)
		}
		if stateErr := l.listStateError(ctx); stateErr != nil {
			return nil, stateErr
		}
		if err != nil {
			return nil, err
		}
		if !active {
			continue
		}
		outputs = append(outputs, info)
	}
	sortRandROutputs(outputs)
	return outputs, nil
}

func sortRandROutputs(outputs []Info) {
	slices.SortFunc(outputs, func(a, b Info) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Geometry.X, b.Geometry.X); c != 0 {
			return c
		}
		return cmp.Compare(a.Geometry.Y, b.Geometry.Y)
	})
}

func (l *X11Lister) randrOutput(ctx context.Context, id randr.Output, resources *x11.RandRResources, primary randr.Output, controllers map[randr.Crtc]*x11.RandRCrtcInfo) (Info, bool, error) {
	return l.readRandROutput(ctx, id, resources, primary, controllers, l.conn.GetOutputInfo(id, resources.ConfigTimestamp), nil)
}

func (l *X11Lister) readRandROutput(ctx context.Context, id randr.Output, resources *x11.RandRResources, primary randr.Output, controllers map[randr.Crtc]*x11.RandRCrtcInfo, cookie x11.RandROutputInfoCookie, prefetched *x11.RandRDetails) (Info, bool, error) {
	if cookie == nil {
		return Info{}, false, fmt.Errorf("output/x11: get output info for %d returned no cookie", id)
	}
	outputInfo, err := cookie.Reply()
	if err != nil {
		return Info{}, false, fmt.Errorf("output/x11: get output info for %d: %w", id, err)
	}
	if outputInfo == nil {
		return Info{}, false, fmt.Errorf("output/x11: get output info for %d returned no reply", id)
	}
	if stateErr := l.listStateError(ctx); stateErr != nil {
		return Info{}, false, stateErr
	}
	if statusErr := randrStatusError(outputInfo.Status); statusErr != nil {
		return Info{}, false, fmt.Errorf("output/x11: get output info for %d: %w", id, statusErr)
	}
	// A connected output without a CRTC is present but inactive, and cannot
	// currently be targeted as a monitor.
	if outputInfo.Connection != randr.ConnectionConnected || outputInfo.Crtc == 0 {
		return Info{}, false, nil
	}
	crtcInfo, err := l.randrController(outputInfo.Crtc, resources.ConfigTimestamp, controllers, prefetched.Controller(outputInfo.Crtc))
	if err != nil {
		return Info{}, false, err
	}
	if crtcInfo == nil || crtcInfo.Width == 0 || crtcInfo.Height == 0 {
		return Info{}, false, nil
	}
	name := trimX11Name(outputInfo.Name)
	if name == "" {
		name = fmt.Sprintf("x11-output-%d", id)
	}
	return Info{
		Name:             name,
		Backend:          "x11",
		Geometry:         Geometry{X: int(crtcInfo.X), Y: int(crtcInfo.Y), W: int(crtcInfo.Width), H: int(crtcInfo.Height)},
		ResolutionW:      int(crtcInfo.Width),
		ResolutionH:      int(crtcInfo.Height),
		RefreshMilliHz:   resources.RefreshMilliHz(crtcInfo.Mode),
		Scale:            1,
		ScaleNumerator:   1,
		ScaleDenominator: 1,
		PhysicalW:        int(outputInfo.MmWidth),
		PhysicalH:        int(outputInfo.MmHeight),
		Primary:          id == primary,
		Available:        true,
	}, true, nil
}

// Mirrored outputs can share a controller. Reuse its reply for one snapshot
// only, including when the controller currently supplies no drawable output.
func (l *X11Lister) randrController(id randr.Crtc, timestamp xproto.Timestamp, controllers map[randr.Crtc]*x11.RandRCrtcInfo, cookie x11.RandRCrtcInfoCookie) (*x11.RandRCrtcInfo, error) {
	if info, ok := controllers[id]; ok {
		return info, nil
	}
	if cookie == nil {
		cookie = l.conn.GetCrtcInfo(id, timestamp)
	}
	if cookie == nil {
		return nil, fmt.Errorf("output/x11: get CRTC info for %d returned no cookie", id)
	}
	info, err := cookie.Reply()
	if err != nil {
		return nil, fmt.Errorf("output/x11: get CRTC info for %d: %w", id, err)
	}
	if info != nil {
		if statusErr := randrStatusError(info.Status); statusErr != nil {
			return nil, fmt.Errorf("output/x11: get CRTC info for %d: %w", id, statusErr)
		}
	}
	controllers[id] = info
	return info, nil
}

// rootOutput preserves useful single-canvas behavior on X servers that do
// not expose a usable RandR 1.3+ output topology.
func rootOutput(screen x11.RootGeometry) Info {
	return Info{
		Name:             "x11-root",
		Backend:          "x11",
		Geometry:         Geometry{W: int(screen.Width), H: int(screen.Height)},
		ResolutionW:      int(screen.Width),
		ResolutionH:      int(screen.Height),
		Scale:            1,
		ScaleNumerator:   1,
		ScaleDenominator: 1,
		Primary:          true,
		Available:        true,
	}
}

func trimX11Name(raw []byte) string {
	for len(raw) > 0 && raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}
	// A RandR name is an external identifier. Embedded NUL and invalid
	// UTF-8 must not become ambiguous or lossy public output metadata.
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return ""
	}
	return string(raw)
}

// Close releases the X11 connection.
func (l *X11Lister) Close() error {
	if l == nil || l.closed.Swap(true) {
		return nil
	}
	if conn, ok := l.conn.(*x11.XgbConnection); ok && l.oneShot {
		// All observations use checked replies. Closing needs no flush or
		// extra server round trip to settle a mutation.
		conn.Abort()
		return nil
	}
	if l.conn != nil {
		l.conn.Close()
	}
	return nil
}
