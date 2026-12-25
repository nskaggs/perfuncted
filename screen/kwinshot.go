// KWin.ScreenShot2 backend for KDE Plasma Wayland.
//
// org.kde.KWin.ScreenShot2.CaptureArea writes raw pixel data to a Unix stream
// passed as an fd argument. No portal, no user-consent dialog — this is a
// trusted compositor API on KDE and the lowest available layer for screen
// capture (below KWin there is only DRM, which KWin owns).
//go:build linux
// +build linux

package screen

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/capturepng"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"github.com/nskaggs/perfuncted/v2/output"
	"golang.org/x/sys/unix"
)

var _ Screenshotter = (*KWinShotBackend)(nil)

const (
	kwinShotDest  = "org.kde.KWin"
	kwinShotPath  = "/org/kde/KWin/ScreenShot2"
	kwinShotIface = "org.kde.KWin.ScreenShot2"

	// kwinPipeDrainTimeout bounds direct captures that provide no deadline.
	kwinPipeDrainTimeout = 30 * time.Second
)

type kwinShotTransport interface {
	CaptureArea(context.Context, image.Rectangle) (image.Image, error)
	CaptureActiveScreen(context.Context) (image.Image, error)
}

// KWinShotBackend captures the screen via org.kde.KWin.ScreenShot2.
type KWinShotBackend struct {
	transport         kwinShotTransport
	owner             string
	socket            string
	firstHash         atomic.Pointer[kwinStartupHash]
	firstGrab         atomic.Pointer[kwinStartupGrab]
	firstVerifiedGrab atomic.Pointer[kwinVerifiedStartupGrab]
}

type kwinVerifiedStartupGrab struct {
	request *image.Rectangle
	frame   kwinVerifiedArea
}

type kwinStartupGrab struct {
	request *image.Rectangle
	frame   image.Image
}

type kwinStartupHash struct {
	request *image.Rectangle
	hash    uint32
}

// CanonicalHashing reports that KWin hashes are computed from Grab pixels.
func (b *KWinShotBackend) CanonicalHashing() bool { return true }

type kwinWindowTransport interface {
	CaptureWindow(context.Context, string, image.Rectangle) (image.Image, error)
}

// CaptureWindowFrame reads a KWin target frame in logical pixels. The caller
// must supply the unique owner from the authenticated scripting snapshot and
// resolve and revalidate the UUID and logical frame using that same owner.
func (b *KWinShotBackend) CaptureWindowFrame(ctx context.Context, owner, id string, frame image.Rectangle) (image.Image, error) {
	if b == nil || owner == "" || owner != b.owner {
		return nil, ErrKWinWindowFrameUnsupported
	}
	transport, ok := b.transport.(kwinWindowTransport)
	if !ok || !validKWinWindowUUID(id) {
		return nil, ErrKWinWindowFrameUnsupported
	}
	if err := validateKWinRect(frame); err != nil {
		return nil, errors.Join(ErrKWinWindowFrameUnsupported, err)
	}
	return transport.CaptureWindow(contextutil.Default(ctx), id, frame)
}

func validKWinWindowUUID(id string) bool {
	if len(id) == 38 && id[0] == '{' && id[37] == '}' {
		id = id[1:37]
	}
	if len(id) != 36 || id == "00000000-0000-0000-0000-000000000000" {
		return false
	}
	for i, c := range []byte(id) {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
	}
	return true
}

type kwinDBusTransport struct {
	conn          *dbus.Conn
	kwin          dbus.BusObject
	windowCapture dbus.BusObject
	startupArea   *kwinAreaCheck // only set until the constructor finishes
	waitArea      *kwinAreaCheck
	waitRequest   *image.Rectangle
}

// NewKWinShotBackendForBus opens a KWin screenshot backend on the session bus
// at addr and verifies that the caller is authorized to capture the screen.
func NewKWinShotBackendForBus(addr string) (*KWinShotBackend, error) {
	return NewKWinShotBackendForBusContext(context.Background(), addr)
}

// NewKWinShotBackendForBusContext verifies KWin screenshot authorization on
// the session bus while honoring ctx during connection and probe capture.
func NewKWinShotBackendForBusContext(ctx context.Context, addr string) (*KWinShotBackend, error) {
	return newKWinShotBackendContext(ctx, addr, "", nil, nil)
}

// newKWinShotBackendContext takes ownership of registry.
func newKWinShotBackendContext(ctx context.Context, addr, socket string, registry *wl.Session, pending <-chan *dbus.Conn) (*KWinShotBackend, error) {
	defer func() { _ = registry.Close() }()
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if addr == "" {
		return nil, fmt.Errorf("screen/kwin: D-Bus session unset")
	}
	grabRequest := contextutil.ScreenGrabStartup(ctx)
	hashRequest := contextutil.ScreenHashStartup(ctx)
	var verifiedRequest *image.Rectangle
	if socket != "" {
		verifiedRequest = contextutil.ScreenVerifiedGrabStartup(ctx)
	}
	areaRequest := kwinStartupArea(grabRequest, hashRequest)
	if verifiedRequest != nil {
		areaRequest = kwinStartupArea(verifiedRequest, nil)
	}
	if registry != nil && areaRequest != nil {
		monitorCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		topology := beginKWinAreaCheck(monitorCtx, registry, *areaRequest, verifiedRequest != nil)
		backend, err := finishKWinShotBackend(ctx, addr, socket, grabRequest, hashRequest, verifiedRequest, topology, pending)
		if err == nil {
			transport, ok := backend.transport.(*kwinDBusTransport)
			if ok && transport.waitArea != nil {
				registry = nil // The retained monitor now owns the connection.
			}
		}
		return backend, err
	}
	return finishKWinShotBackend(ctx, addr, socket, grabRequest, hashRequest, nil, nil, pending)
}

func kwinStartupArea(grabRequest, hashRequest *image.Rectangle) *image.Rectangle {
	request := grabRequest
	if request == nil {
		request = hashRequest
	}
	if request == nil || request.Empty() || validateKWinRect(*request) != nil {
		return nil
	}
	return request
}

// Open the bus transport alongside Wayland discovery. Resolve the current
// compositor owner after selecting the KWin backend.
func beginKWinShotConnection(ctx context.Context, addr string) (<-chan *dbus.Conn, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	ready := make(chan *dbus.Conn)
	go func() {
		conn, _ := dbusutil.SessionBusAddressContext(ctx, addr)
		select {
		case ready <- conn:
		case <-ctx.Done():
			if conn != nil {
				_ = conn.Close()
			}
		}
	}()
	return ready, cancel
}

func finishKWinShotBackend(ctx context.Context, addr, socket string, grabRequest, hashRequest, verifiedRequest *image.Rectangle, topology <-chan kwinAreaCheck, pending <-chan *dbus.Conn) (*KWinShotBackend, error) {
	conn, err := openKWinShotConnection(ctx, addr, pending)
	if err != nil {
		return nil, err
	}
	var owner string
	if err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, kwinShotDest).Store(&owner); err != nil {
		return nil, errors.Join(fmt.Errorf("screen/kwin: resolve compositor owner: %w", err), conn.Close())
	}
	transport := &kwinDBusTransport{
		conn: conn,
		kwin: conn.Object(kwinShotDest, kwinShotPath),
		// A target capture must stay bound to this compositor instance.
		windowCapture: conn.Object(owner, kwinShotPath),
	}
	b := &KWinShotBackend{owner: owner, socket: socket, transport: transport}
	if verifiedRequest != nil && topology != nil {
		// Recognition already validated its request. Reuse this capture as
		// the ScreenShot2 authorization probe only after geometry attestation.
		if check, ok := <-topology; ok {
			frame, err := transport.captureVerifiedArea(ctx, &check)
			_ = check.monitor.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
			if err == nil {
				b.firstVerifiedGrab.Store(&kwinVerifiedStartupGrab{request: verifiedRequest, frame: frame})
				return b, nil
			}
		}
		topology = nil
	}
	select {
	case check, ok := <-topology:
		if ok {
			transport.startupArea = &check
			defer func() { //nolint:contextcheck // Close the unused monitor even after discovery cancellation.
				transport.startupArea = nil
				if transport.waitArea == nil {
					_ = check.monitor.Close()
				}
			}()
		}
	default:
		// Optional topology discovery must not delay the workspace fallback.
	}
	// A successful requested capture also proves workspace authorization.
	// Keep the normal probe when the requested capture fails so a bad
	// region cannot change backend selection.
	if request := grabRequest; request != nil {
		if frame, err := b.Grab(ctx, *request); err == nil {
			b.firstGrab.Store(&kwinStartupGrab{request: request, frame: frame})
			return b, nil
		}
	}
	if request := hashRequest; request != nil {
		if hash, err := b.GrabRegionHash(ctx, *request); err == nil {
			b.firstHash.Store(&kwinStartupHash{request: request, hash: hash})
			return b, nil
		}
	}
	// The probe uses the same native workspace method as CaptureArea. Keep
	// just one decoded pixel on the raw path while validating the whole reply.
	if _, err := b.Grab(ctx, image.Rect(0, 0, 1, 1)); err != nil {
		return nil, errors.Join(
			fmt.Errorf("screen/kwin: authorization check failed: %w", err),
			conn.Close(),
		)
	}
	return b, nil
}

func openKWinShotConnection(ctx context.Context, addr string, pending <-chan *dbus.Conn) (*dbus.Conn, error) {
	conn, err := takeKWinShotConnection(ctx, pending)
	if err != nil || conn != nil {
		return conn, err
	}
	// Retry a failed speculative connection after classification.
	conn, err = dbusutil.SessionBusAddressContext(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("screen/kwin: D-Bus session: %w", err)
	}
	return conn, nil
}

func takeKWinShotConnection(ctx context.Context, pending <-chan *dbus.Conn) (*dbus.Conn, error) {
	if pending == nil {
		return nil, nil
	}
	select {
	case conn := <-pending:
		if err := ctx.Err(); err != nil {
			if conn != nil {
				_ = conn.Close()
			}
			return nil, err
		}
		return conn, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Grab captures a physical-pixel region. An empty rect requests the full
// workspace capture path. KWin writes pixel data to a Unix pipe; the D-Bus reply
// carries format metadata in an a{sv}. After receiving metadata, we close our
// write-end copy and read from the compositor's asynchronous writer.
func (b *KWinShotBackend) Grab(ctx context.Context, rect image.Rectangle) (image.Image, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rect != (image.Rectangle{}) && rect.Empty() {
		return nil, fmt.Errorf("screen/kwin: invalid empty capture region %v", rect)
	}
	if b == nil || b.transport == nil {
		return nil, fmt.Errorf("screen/kwin: backend not initialised")
	}
	if first := b.firstGrab.Load(); first != nil && rect == *first.request &&
		first.request == contextutil.ScreenGrabStartup(ctx) && b.firstGrab.CompareAndSwap(first, nil) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return first.frame, nil
	}
	var img image.Image
	var err error
	if rect.Empty() {
		img, err = b.transport.CaptureActiveScreen(ctx)
	} else {
		img, err = b.transport.CaptureArea(ctx, rect)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return requireCapturedImage("screen/kwin", img)
}

// GrabFullHash returns a pixel hash of the native workspace.
func (b *KWinShotBackend) GrabFullHash(ctx context.Context) (uint32, error) {
	return b.GrabRegionHash(ctx, image.Rectangle{})
}

// GrabRegionHash computes the canonical CRC32 fingerprint of captured pixels.
//
//nolint:gocyclo // One capture operation owns the fast hash and fallback paths.
func (b *KWinShotBackend) GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	if rect != (image.Rectangle{}) && rect.Empty() {
		return 0, fmt.Errorf("screen/kwin: invalid empty capture region %v", rect)
	}
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if b != nil {
		if first := b.firstHash.Load(); first != nil && first.request == contextutil.ScreenHashStartup(ctx) &&
			rect == *first.request && b.firstHash.CompareAndSwap(first, nil) {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			return first.hash, nil
		}
		if t, ok := b.transport.(*kwinDBusTransport); ok && t.waitArea != nil &&
			t.waitRequest == contextutil.ScreenHashStartup(ctx) && rect == t.waitArea.rect {
			if frame := t.captureWaitArea(ctx); frame != nil {
				return capturedPixelHash(ctx, frame)
			}
		}
	}
	img, err := b.Grab(ctx, rect)
	if err != nil {
		return 0, err
	}
	return capturedPixelHash(ctx, img)
}

func (t *kwinDBusTransport) CaptureArea(ctx context.Context, rect image.Rectangle) (image.Image, error) {
	if rect.Empty() {
		return nil, fmt.Errorf("screen/kwin: empty rectangle")
	}
	if err := validateKWinRect(rect); err != nil {
		return nil, err
	}
	if check := t.startupArea; check != nil && check.rect == rect {
		t.startupArea = nil
		captureCtx, cancel := context.WithTimeout(contextutil.Default(ctx), kwinPipeDrainTimeout)
		defer cancel()
		if img := t.captureAlignedArea(captureCtx, check); img != nil {
			if request := contextutil.ScreenHashStartup(ctx); contextutil.ScreenHashWaitStartup(ctx) &&
				request != nil && *request == rect {
				t.waitArea, t.waitRequest = check, request
			}
			return img, nil
		}
		ctx = captureCtx
	}
	// Carry the ROI into the workspace decoder to preserve clipping and
	// avoid decoding pixels outside the requested crop.
	return t.capturePixels(ctx, kwinShotIface+".CaptureWorkspace", image.Rectangle{}, rect)
}

func (t *kwinDBusTransport) captureWaitArea(ctx context.Context) image.Image {
	ctx, cancel := context.WithTimeout(ctx, kwinPipeDrainTimeout)
	defer cancel()
	check := *t.waitArea
	current, err := check.monitor.Snapshot(ctx)
	if err != nil || current != check.initial {
		return nil
	}
	return t.captureAlignedArea(ctx, &check)
}

type kwinAreaCheck struct {
	monitor     *output.WaylandCaptureMonitor
	initial     output.WaylandCaptureGeometry
	rect        image.Rectangle
	desktopRect image.Rectangle
	aligned     image.Rectangle
	peerChecked bool
}

func beginKWinAreaCheck(ctx context.Context, registry *wl.Session, rect image.Rectangle, verified bool) <-chan kwinAreaCheck {
	result := make(chan kwinAreaCheck)
	go func() {
		defer close(result)
		monitor, err := output.NewWaylandCaptureMonitor(ctx, registry)
		if err != nil {
			return
		}
		check, err := prepareKWinArea(ctx, monitor, rect, verified)
		if err == nil {
			select {
			case result <- check:
				return
			case <-ctx.Done():
			}
		}
		_ = monitor.Close() //nolint:contextcheck // The monitor must be closed even when its caller has canceled.
	}()
	return result
}

func prepareKWinArea(ctx context.Context, monitor *output.WaylandCaptureMonitor, rect image.Rectangle, verified bool) (kwinAreaCheck, error) {
	var requested image.Rectangle
	if verified {
		requested = rect
	}
	initial, err := monitor.SnapshotRegion(ctx, requested)
	if err != nil {
		return kwinAreaCheck{}, err
	}
	var desktopRect image.Rectangle
	grid := int64(2)
	if verified {
		scale := initial.IntegerScale
		if scale < 1 || !rect.In(image.Rectangle{Min: initial.Bounds.Min.Div(scale), Max: initial.Bounds.Max.Div(scale)}) {
			return kwinAreaCheck{}, fmt.Errorf("screen/kwin: cannot attest complete integer-scale region %v", rect)
		}
		desktopRect = rect
		rect = image.Rectangle{Min: rect.Min.Mul(scale), Max: rect.Max.Mul(scale)}
		grid *= int64(scale)
	} else if initial.IntegerScale > 1 {
		return kwinAreaCheck{}, fmt.Errorf("screen/kwin: unsupported scale for physical crop")
	}
	// KWin rasterizes some odd-origin viewports differently from the
	// workspace. Expand the viewport to even edges before cropping.
	if initial.Scale125 {
		// Ten physical pixels map to eight logical pixels, so both
		// viewport grids retain the workspace's sampling alignment.
		grid = 10
	}
	visible := rect.Intersect(initial.Bounds)
	aligned := image.Rect(kwinGridFloor(visible.Min.X, grid), kwinGridFloor(visible.Min.Y, grid),
		kwinGridCeil(visible.Max.X, grid), kwinGridCeil(visible.Max.Y, grid))
	if visible.Empty() || !aligned.In(initial.Bounds) {
		return kwinAreaCheck{}, fmt.Errorf("screen/kwin: cannot align capture %v within output %v", rect, initial.Bounds)
	}
	return kwinAreaCheck{monitor: monitor, initial: initial, rect: rect, desktopRect: desktopRect, aligned: aligned}, nil
}

func kwinGridFloor(value int, grid int64) int {
	n := int64(value)
	return int(n - (n%grid+grid)%grid)
}

func kwinGridCeil(value int, grid int64) int {
	n := int64(value)
	return int(n + (grid-n%grid)%grid)
}

//nolint:gocyclo // The aligned capture must preserve the topology, peer identity and capture validation sequence.
func (t *kwinDBusTransport) captureAlignedArea(ctx context.Context, check *kwinAreaCheck) image.Image {
	if !check.peerChecked {
		peer, err := check.monitor.PeerPID()
		if err != nil {
			return nil
		}
		var ownerPID uint32
		if err := t.conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetConnectionUnixProcessID", 0, t.windowCapture.Destination()).Store(&ownerPID); err != nil || ownerPID != peer {
			return nil
		}
		// This monitor keeps the same Wayland socket, and windowCapture
		// keeps the same unique D-Bus destination for the transport's life.
		check.peerChecked = true
	}
	var version dbus.Variant
	if err := t.windowCapture.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, kwinShotIface, "Version").Store(&version); err != nil || version.Value() != uint32(5) {
		return nil
	}
	frame := image.Rectangle{Max: check.aligned.Size()}
	region := check.rect.Sub(check.aligned.Min)
	viewport := check.aligned
	scale := float64(1)
	if check.initial.Scale125 {
		scale = 1.25
		viewport = image.Rect(viewport.Min.X/5*4, viewport.Min.Y/5*4, viewport.Max.X/5*4, viewport.Max.Y/5*4)
	} else if integerScale := check.initial.IntegerScale; integerScale > 1 {
		scale = float64(integerScale)
		viewport = image.Rectangle{Min: viewport.Min.Div(integerScale), Max: viewport.Max.Div(integerScale)}
	}
	if err := validateKWinRect(viewport); err != nil {
		return nil
	}
	img, err := t.capturePipe(ctx, t.windowCapture, kwinShotIface+".CaptureArea",
		map[string]dbus.Variant{"native-resolution": dbus.MakeVariant(true)},
		func(ctx context.Context, r *os.File, results map[string]dbus.Variant) (image.Image, error) {
			if results["type"].Value() != "raw" || results["scale"].Value() != scale ||
				results["width"].Value() != uint32(frame.Dx()) || results["height"].Value() != uint32(frame.Dy()) {
				return nil, fmt.Errorf("screen/kwin: incompatible native area frame")
			}
			readCtx, release, err := prepareKWinPipeRead(ctx, r)
			if err != nil {
				return nil, err
			}
			defer release()
			return decodeKWinRawPixelsStream(readCtx, bufio.NewReader(r), frame, results, region)
		}, int32(viewport.Min.X), int32(viewport.Min.Y), uint32(viewport.Dx()), uint32(viewport.Dy()))
	if err != nil {
		return nil
	}
	final, err := check.monitor.SnapshotRegion(ctx, check.desktopRect)
	if err != nil || check.initial != final || ctx.Err() != nil {
		return nil
	}
	if check.rect.In(check.initial.Bounds) {
		// An aligned in-bounds crop has the same pixels as the workspace
		// crop. Keep its workspace coordinates when used as a stream frame.
		crop, ok := img.(*image.NRGBA)
		if !ok || crop.Bounds().Size() != check.rect.Size() {
			return nil
		}
		crop.Rect = check.rect
	}
	return img
}

func validateKWinRect(rect image.Rectangle) error {
	if rect.Min.X < -1<<31 || rect.Min.X > 1<<31-1 {
		return fmt.Errorf("screen/kwin: rectangle x origin %d does not fit int32", rect.Min.X)
	}
	if rect.Min.Y < -1<<31 || rect.Min.Y > 1<<31-1 {
		return fmt.Errorf("screen/kwin: rectangle y origin %d does not fit int32", rect.Min.Y)
	}
	if rect.Max.X <= rect.Min.X || int64(rect.Max.X) > int64(rect.Min.X)+int64(^uint32(0)) {
		return fmt.Errorf("screen/kwin: rectangle width does not fit uint32")
	}
	if rect.Max.Y <= rect.Min.Y || int64(rect.Max.Y) > int64(rect.Min.Y)+int64(^uint32(0)) {
		return fmt.Errorf("screen/kwin: rectangle height does not fit uint32")
	}
	return nil
}

func (t *kwinDBusTransport) CaptureActiveScreen(ctx context.Context) (image.Image, error) {
	return t.capture(ctx, kwinShotIface+".CaptureWorkspace", image.Rectangle{})
}

func (t *kwinDBusTransport) capture(ctx context.Context, method string, rect image.Rectangle, args ...any) (image.Image, error) {
	return t.capturePixels(ctx, method, rect, image.Rectangle{}, args...)
}

func (t *kwinDBusTransport) capturePixels(ctx context.Context, method string, rect, region image.Rectangle, args ...any) (image.Image, error) {
	return t.capturePipe(ctx, t.kwin, method, map[string]dbus.Variant{"native-resolution": dbus.MakeVariant(true)},
		func(ctx context.Context, r *os.File, results map[string]dbus.Variant) (image.Image, error) {
			return decodeKWinPipeImage(ctx, r, rect, results, region)
		}, args...)
}

func (t *kwinDBusTransport) CaptureWindow(ctx context.Context, id string, frame image.Rectangle) (image.Image, error) {
	options := map[string]dbus.Variant{
		"include-decoration": dbus.MakeVariant(true),
		"include-shadow":     dbus.MakeVariant(false),
		"include-cursor":     dbus.MakeVariant(false),
		"native-resolution":  dbus.MakeVariant(false),
	}
	img, err := t.capturePipe(ctx, t.windowCapture, kwinShotIface+".CaptureWindow", options,
		func(ctx context.Context, r *os.File, results map[string]dbus.Variant) (image.Image, error) {
			return decodeKWinWindowFrame(ctx, r, results, frame.Size())
		}, id)
	var reply dbus.Error
	if errors.As(err, &reply) {
		switch reply.Name {
		case kwinShotIface + ".Error.NoAuthorized", "org.freedesktop.DBus.Error.AccessDenied":
			return nil, errors.Join(os.ErrPermission, err)
		case kwinShotIface + ".Error.InvalidWindow":
			return nil, errors.Join(ErrWindowCaptureUnmapped, err)
		case "org.freedesktop.DBus.Error.UnknownMethod", "org.freedesktop.DBus.Error.NameHasNoOwner", "org.freedesktop.DBus.Error.ServiceUnknown":
			return nil, errors.Join(ErrKWinWindowFrameUnsupported, err)
		}
	}
	return img, err
}

func decodeKWinWindowFrame(ctx context.Context, r *os.File, results map[string]dbus.Variant, size image.Point) (image.Image, error) {
	// ScreenShot2 reports the actual scale. Recent KWin versions use the
	// target scale even when native-resolution is explicitly disabled.
	if results["type"].Value() != "raw" || results["scale"].Value() != float64(1) {
		return nil, fmt.Errorf("screen/kwin: expected raw scale-1 window frame: %w", ErrKWinWindowFrameUnsupported)
	}
	width, ok := results["width"].Value().(uint32)
	if !ok {
		return nil, errors.New("screen/kwin: missing or invalid window frame width")
	}
	height, ok := results["height"].Value().(uint32)
	if !ok {
		return nil, errors.New("screen/kwin: missing or invalid window frame height")
	}
	for _, key := range []string{"stride", "format"} {
		if _, ok := results[key].Value().(uint32); !ok {
			return nil, fmt.Errorf("screen/kwin: missing or invalid window frame %s", key)
		}
	}
	if int64(width) != int64(size.X) || int64(height) != int64(size.Y) {
		return nil, fmt.Errorf("screen/kwin: frame size does not match logical window geometry: %w", ErrKWinWindowFrameUnsupported)
	}
	readCtx, release, err := prepareKWinPipeRead(ctx, r)
	if err != nil {
		return nil, err
	}
	defer release()
	return decodeKWinRawPixelsStream(readCtx, bufio.NewReader(r), image.Rectangle{}, results, image.Rectangle{})
}

func (t *kwinDBusTransport) capturePipe(ctx context.Context, obj dbus.BusObject, method string, options map[string]dbus.Variant,
	decode func(context.Context, *os.File, map[string]dbus.Variant) (image.Image, error), args ...any) (image.Image, error) {
	ctx, cancel := context.WithTimeout(contextutil.Default(ctx), kwinPipeDrainTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("screen/kwin: capture canceled: %w", err)
	}
	r, w, err := newKWinCaptureStream()
	if err != nil {
		return nil, fmt.Errorf("screen/kwin: capture stream: %w", err)
	}
	defer r.Close()

	callArgs := append(append(make([]any, 0, len(args)+2), args...), options, dbus.UnixFD(w.Fd()))
	var results map[string]dbus.Variant
	call := obj.CallWithContext(ctx, method, 0, callArgs...)
	// KWin owns a separate descriptor and can stream the pixels after replying.
	closeErr := w.Close()

	if call.Err != nil {
		return nil, errors.Join(fmt.Errorf("screen/kwin: %s: %w", method, call.Err), closeErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("screen/kwin: close capture pipe: %w", closeErr)
	}
	if storeErr := call.Store(&results); storeErr != nil {
		return nil, fmt.Errorf("screen/kwin: store results: %w", storeErr)
	}

	return decode(ctx, r, results)
}

// KWin 6.6's buffered QFile writer can lose its final buffered bytes
// when a small Linux pipe fills. A Unix stream socket preserves EOF and
// deadline semantics, but POLLOUT leaves space for its final buffered write.
// Keep exact frame-length and trailing-byte validation for every capture.
func newKWinCaptureStream() (*os.File, *os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	if err := unix.SetsockoptInt(fds[1], unix.SOL_SOCKET, unix.SO_SNDBUF, 128<<10); err != nil {
		_ = unix.Close(fds[0])
		_ = unix.Close(fds[1])
		return nil, nil, err
	}
	return os.NewFile(uintptr(fds[0]), "kwin-capture-read"), os.NewFile(uintptr(fds[1]), "kwin-capture-write"), nil
}

func kwinPipeDrainContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return contextutil.WithTimeoutFallback(ctx, kwinPipeDrainTimeout)
}

func prepareKWinPipeRead(ctx context.Context, r *os.File) (context.Context, func(), error) {
	drainCtx, cancel := kwinPipeDrainContext(ctx)
	deadline, _ := drainCtx.Deadline()
	if err := r.SetReadDeadline(deadline); err != nil {
		cancel()
		return nil, nil, fmt.Errorf("pipe deadline: %w", err)
	}

	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(drainCtx, func() {
		_ = r.SetReadDeadline(time.Now())
		close(cancelDone)
	})
	release := func() {
		if !stopCancel() {
			<-cancelDone
		}
		cancel()
	}
	return drainCtx, release, nil
}

func decodeKWinPipeImage(ctx context.Context, r *os.File, rect image.Rectangle, results map[string]dbus.Variant, region image.Rectangle) (image.Image, error) {
	readCtx, release, err := prepareKWinPipeRead(ctx, r)
	if err != nil {
		return nil, err
	}
	defer release()
	img, err := decodeKWinPixelsStream(readCtx, r, rect, results, region)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("screen/kwin: read pipe: %w", err)
	}
	return img, err
}

func decodeKWinPixelsStream(ctx context.Context, source io.Reader, rect image.Rectangle, results map[string]dbus.Variant, region image.Rectangle) (image.Image, error) {
	reader := bufio.NewReader(source)
	isPNG, err := isKWinPNG(ctx, reader)
	if err != nil {
		return nil, err
	}
	if isPNG {
		img, err := decodeKWinPNGCrop(ctx, reader, region)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return img, err
	}
	return decodeKWinRawPixelsStream(ctx, reader, rect, results, region)
}

func isKWinPNG(ctx context.Context, reader *bufio.Reader) (bool, error) {
	header, err := reader.Peek(len(capturePNGSignature))
	if err == nil {
		return string(header) == capturePNGSignature, nil
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil
	}
	return false, kwinPipeReadError(ctx, err)
}

type kwinRawPixelLayout struct {
	width         int
	height        int
	stride        int
	required      uint64
	isRGBA        bool
	premultiplied bool
}

// QImage uses native ARGB byte order for format 6 and byte-ordered RGBA
// for formats 17 and 18. KWin ships either premultiplied layout.
const (
	kwinRGB32                 = 4
	kwinARGB32                = 5
	kwinARGB32Premultiplied   = 6
	kwinRGBX8888              = 16
	kwinRGBA8888              = 17
	kwinRGBA8888Premultiplied = 18
)

func parseKWinRawPixelLayout(rect image.Rectangle, results map[string]dbus.Variant) (kwinRawPixelLayout, error) {
	w, err := kwinRawMetadata(results, "width", rect.Dx())
	if err != nil {
		return kwinRawPixelLayout{}, err
	}
	h, err := kwinRawMetadata(results, "height", rect.Dy())
	if err != nil {
		return kwinRawPixelLayout{}, err
	}
	if !validCaptureDimensions(uint64(w), uint64(h)) {
		return kwinRawPixelLayout{}, fmt.Errorf("screen/kwin: invalid pixel dimensions %dx%d", w, h)
	}
	stride, err := kwinRawMetadata(results, "stride", w*4)
	if err != nil {
		return kwinRawPixelLayout{}, err
	}
	rowBytes := uint64(w) * 4
	if stride <= 0 || uint64(stride) < rowBytes {
		return kwinRawPixelLayout{}, fmt.Errorf("screen/kwin: invalid pixel stride %d for width %d", stride, w)
	}
	required := uint64(h) * uint64(stride)
	if required > maxRawCaptureBytes {
		return kwinRawPixelLayout{}, fmt.Errorf("screen/kwin: raw frame size %d exceeds %d bytes", required, maxRawCaptureBytes)
	}
	format, err := kwinRawMetadata(results, "format", kwinARGB32)
	if err != nil {
		return kwinRawPixelLayout{}, err
	}
	switch format {
	case kwinRGB32, kwinARGB32, kwinARGB32Premultiplied, kwinRGBX8888, kwinRGBA8888, kwinRGBA8888Premultiplied:
	default:
		return kwinRawPixelLayout{}, fmt.Errorf("screen/kwin: unsupported raw pixel format %d", format)
	}
	return kwinRawPixelLayout{
		width: w, height: h, stride: stride, required: required,
		isRGBA:        format == kwinRGBX8888 || format == kwinRGBA8888 || format == kwinRGBA8888Premultiplied,
		premultiplied: format == kwinARGB32Premultiplied || format == kwinRGBA8888Premultiplied,
	}, nil
}

func decodeKWinRawPixelsStream(ctx context.Context, reader io.Reader, rect image.Rectangle, results map[string]dbus.Variant, region image.Rectangle) (image.Image, error) {
	layout, err := parseKWinRawPixelLayout(rect, results)
	if err != nil {
		return nil, err
	}
	full := image.Rect(0, 0, layout.width, layout.height)
	decoded, err := kwinRawDecodeBounds(full, region)
	if err != nil {
		return nil, err
	}
	img := image.NewNRGBA(decoded)
	var consumed uint64
	if decoded == full && layout.stride == img.Stride {
		if err := readKWinPixelsExact(ctx, reader, img.Pix, &consumed, layout.required, layout.stride); err != nil {
			return nil, err
		}
		if !layout.isRGBA || layout.premultiplied {
			for row := range layout.height {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				offset := row * layout.stride
				normalizeKWinPixelRow(img.Pix[offset:offset+layout.stride], layout)
			}
		}
	} else if err := readKWinPixelRows(ctx, reader, img, decoded, layout, &consumed); err != nil {
		return nil, err
	}
	var trailing [1]byte
	if _, err := io.ReadFull(reader, trailing[:]); err == nil {
		return nil, fmt.Errorf("screen/kwin: trailing bytes after raw frame")
	} else if !errors.Is(err, io.EOF) {
		return nil, kwinPipeReadError(ctx, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	cropped, cropErr := cropKWinPixels(img, region)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return cropped, cropErr
}

func kwinRawDecodeBounds(full, region image.Rectangle) (image.Rectangle, error) {
	switch {
	case region.Empty():
		return full, nil
	case region.In(full):
		return region, nil
	case !region.Overlaps(full):
		return image.Rectangle{}, fmt.Errorf("screen/kwin: region outside captured workspace")
	}
	if _, _, ok := captureCropDimensions(region); !ok {
		return image.Rectangle{}, fmt.Errorf("screen/kwin: crop dimensions exceed screenshot limits")
	}
	return region.Intersect(full), nil
}

func readKWinPixelRows(ctx context.Context, reader io.Reader, img *image.NRGBA, decoded image.Rectangle, layout kwinRawPixelLayout, consumed *uint64) error {
	leftBytes := uint64(decoded.Min.X) * 4
	tailBytes := uint64(layout.stride) - uint64(decoded.Max.X)*4
	var discardBuffer []byte
	if decoded.Min.Y > 0 || decoded.Max.Y < layout.height || leftBytes > 0 || tailBytes > 0 {
		discardBuffer = make([]byte, min(layout.stride, 32<<10))
	}
	if err := discardKWinPixelsExact(ctx, reader, uint64(decoded.Min.Y)*uint64(layout.stride), discardBuffer, consumed, layout.required, layout.stride); err != nil {
		return err
	}
	for y := decoded.Min.Y; y < decoded.Max.Y; y++ {
		if err := discardKWinPixelsExact(ctx, reader, leftBytes, discardBuffer, consumed, layout.required, layout.stride); err != nil {
			return err
		}
		dstStart := img.PixOffset(decoded.Min.X, y)
		dst := img.Pix[dstStart : dstStart+decoded.Dx()*4]
		if err := readKWinPixelsExact(ctx, reader, dst, consumed, layout.required, layout.stride); err != nil {
			return err
		}
		normalizeKWinPixelRow(dst, layout)
		if err := discardKWinPixelsExact(ctx, reader, tailBytes, discardBuffer, consumed, layout.required, layout.stride); err != nil {
			return err
		}
	}
	return discardKWinPixelsExact(ctx, reader, uint64(layout.height-decoded.Max.Y)*uint64(layout.stride), discardBuffer, consumed, layout.required, layout.stride)
}

func normalizeKWinPixelRow(dst []byte, layout kwinRawPixelLayout) {
	if !layout.isRGBA {
		for x := 0; x < len(dst); x += 4 {
			dst[x], dst[x+2] = dst[x+2], dst[x]
		}
	}
	if layout.premultiplied {
		for i := 0; i < len(dst); i += 4 {
			alpha := uint16(dst[i+3])
			if alpha == 255 {
				continue
			}
			for channel := range 3 {
				dst[i+channel] = unpremultiplyKWinChannel(dst[i+channel], alpha)
			}
		}
	}
}

func unpremultiplyKWinChannel(channel byte, alpha uint16) byte {
	if alpha == 0 {
		return 0
	}
	return byte(min(255, (uint16(channel)*255+alpha/2)/alpha))
}

func readKWinPixelsExact(ctx context.Context, reader io.Reader, dst []byte, consumed *uint64, required uint64, stride int) error {
	n, err := io.ReadFull(reader, dst)
	*consumed += uint64(n)
	if err != nil {
		return kwinPixelReadError(ctx, err, *consumed, required, stride)
	}
	return nil
}

func discardKWinPixelsExact(ctx context.Context, reader io.Reader, count uint64, buffer []byte, consumed *uint64, required uint64, stride int) error {
	for count > 0 {
		n := min(uint64(len(buffer)), count)
		if err := readKWinPixelsExact(ctx, reader, buffer[:int(n)], consumed, required, stride); err != nil {
			return err
		}
		count -= n
	}
	return nil
}

func kwinPixelReadError(ctx context.Context, err error, consumed, required uint64, stride int) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("screen/kwin: short pixel buffer: got %d bytes, want %d (stride=%d)", consumed, required, stride)
	}
	return kwinPipeReadError(ctx, err)
}

func kwinPipeReadError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return fmt.Errorf("screen/kwin: read pipe: %w", err)
}

func decodeKWinPNGCrop(ctx context.Context, source io.Reader, region image.Rectangle) (image.Image, error) {
	img, err := capturepng.Decode(ctx, source)
	if err != nil {
		return nil, fmt.Errorf("screen/kwin: decode PNG: %w", err)
	}
	return cropKWinPixels(img, region)
}

func cropKWinPixels(img image.Image, region image.Rectangle) (image.Image, error) {
	if region.Empty() {
		return img, nil
	}
	if region.Intersect(img.Bounds()).Empty() {
		return nil, fmt.Errorf("screen/kwin: region outside captured workspace")
	}
	if region == img.Bounds() {
		return requireCapturedImage("screen/kwin", img)
	}
	return requireCapturedImage("screen/kwin", cropImage(img, region))
}

func kwinRawMetadata(results map[string]dbus.Variant, key string, fallback int) (int, error) {
	field, present := results[key]
	if !present {
		return fallback, nil
	}
	value, ok := field.Value().(uint32)
	if !ok {
		return 0, fmt.Errorf("screen/kwin: raw pixel %s must be an unsigned 32-bit integer", key)
	}
	return int(value), nil
}

// Resolution returns the native workspace dimensions.
func (b *KWinShotBackend) Resolution() (int, int, error) {
	img, err := b.Grab(context.Background(), image.Rectangle{})
	if err != nil {
		return 0, 0, err
	}
	bounds := img.Bounds()
	return bounds.Dx(), bounds.Dy(), nil
}

// Close releases the backend's D-Bus connection and any retained output monitor.
func (b *KWinShotBackend) Close() error {
	if b == nil || b.transport == nil {
		return nil
	}
	b.firstHash.Store(nil)
	b.firstGrab.Store(nil)
	b.firstVerifiedGrab.Store(nil)
	if t, ok := b.transport.(*kwinDBusTransport); ok && t.conn != nil {
		if t.waitArea != nil {
			return errors.Join(t.waitArea.monitor.Close(), t.conn.Close())
		}
		return t.conn.Close()
	}
	return nil
}
