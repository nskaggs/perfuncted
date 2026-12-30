package screen

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/shmutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

var _ Screenshotter = (*WlrScreencopyBackend)(nil)

// CanonicalHashing reports that this backend's specialized hashes use the
// public find.PixelHash representation after format conversion.
func (b *WlrScreencopyBackend) CanonicalHashing() bool { return true }

var (
	// Cache retention is an idle-resource policy, not a capture operation
	// deadline. Active captures remain governed by their caller context.
	defaultWlrCacheTTL = 5 * time.Minute
	errWlrClosed       = errors.New("screen/wlr: backend is closed")
	errWlrRegionFrame  = errors.New("screen/wlr: regional frame does not match stable output geometry")
	errWlrRegionSize   = errors.New("screen/wlr: scaled regional buffer has unexpected dimensions")
)

// bufInfo describes the raw buffer provided by the compositor (format, dims).
// It is used to detect when a pooled mmap + shm file must be reallocated.
type bufInfo struct{ format, width, height, stride uint32 }

// wlrCaptureLock serializes connection state while allowing queued callers to
// leave on cancellation or shutdown. Cleanup takes the lock without cancellation.
type wlrCaptureLock struct {
	once sync.Once
	slot chan struct{}
}

func (l *wlrCaptureLock) channel() chan struct{} {
	l.once.Do(func() { l.slot = make(chan struct{}, 1) })
	return l.slot
}

func (l *wlrCaptureLock) Lock() { l.channel() <- struct{}{} }

func (l *wlrCaptureLock) lockContext(ctx context.Context, closed <-chan struct{}) error {
	select {
	case l.channel() <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-closed:
		return errWlrClosed
	}
}

func (l *wlrCaptureLock) Unlock() { <-l.slot }

// WlrScreencopyBackend captures pixels through wlr-screencopy.
type WlrScreencopyBackend struct {
	nativeStream
	sock             string
	swaySocket       string
	windowCopySocket string
	// ctxMu protects the connection, lastUsed, and cached capture buffer.
	ctxMu        wlrCaptureLock
	ctx          *wl.Context
	lastUsed     time.Time
	connect      func(context.Context, string) (*wl.Context, error)
	ttl          time.Duration
	initJanitor  func()
	done         chan struct{}
	closeOnce    sync.Once
	closed       atomic.Bool
	activeMu     sync.Mutex
	activeCancel context.CancelFunc

	healthMu       sync.RWMutex
	lastFailure    string
	needsReconnect bool

	// Output dimensions and scale from the current connection. Zero is unknown.
	scale           uint32
	pW, pH          int // physical dimensions from mode event
	normalTransform bool

	// cached proxies
	shm            *wl.Shm
	output         *wlRawProxy
	mgrProxy       *wlRawProxy
	desktop        wlrDesktopGeometry
	swayLayout     []swayCaptureOutput
	swayGeneration uint64

	// Shared memory and its pool are reused while ctx and the frame layout
	// stay the same.
	cachedPool *wl.ShmPool
	cachedBuf  []byte
	cachedFd   *os.File
	cachedBI   bufInfo
}

// NewWlrScreencopyBackendWithConnector constructs a backend with an injectable
// connector and TTL (used by tests). Use NewWlrScreencopyBackend for normal use.
func NewWlrScreencopyBackendWithConnector(sock string, connect func(string) (*wl.Context, error), ttl time.Duration) *WlrScreencopyBackend {
	if connect == nil {
		return newWlrScreencopyBackendWithContextConnector(sock, wl.ConnectContext, ttl)
	}
	return newWlrScreencopyBackendWithContextConnector(sock, func(ctx context.Context, socket string) (*wl.Context, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return connect(socket)
	}, ttl)
}

func newWlrScreencopyBackendWithContextConnector(sock string, connect func(context.Context, string) (*wl.Context, error), ttl time.Duration) *WlrScreencopyBackend {
	if connect == nil {
		connect = wl.ConnectContext
	}
	if ttl <= 0 {
		ttl = defaultWlrCacheTTL
	}
	b := &WlrScreencopyBackend{sock: sock}
	b.nativeStream = b.openSwaySource
	b.connect = connect
	b.ttl = ttl
	b.done = make(chan struct{})
	b.initJanitor = sync.OnceFunc(func() {
		go func() {
			interval := b.ttl / 10
			if interval < time.Millisecond {
				interval = time.Millisecond
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					b.ctxMu.Lock()
					if time.Since(b.lastUsed) > b.ttl {
						if b.ctx != nil {
							b.retireConnection()
						}
						b.releaseCaptureBuffer()
					}
					b.ctxMu.Unlock()
				case <-b.done:
					return
				}
			}
		}()
	})
	return b
}

func (b *WlrScreencopyBackend) withWlrContext(fn func(ctx *wl.Context) error) error {
	return b.withWlrContextContext(context.Background(), func(ctx *wl.Context, _ context.Context) error {
		return fn(ctx)
	})
}

//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (b *WlrScreencopyBackend) withWlrContextContext(ctx context.Context, fn func(*wl.Context, context.Context) error) (result error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if b == nil {
		return fmt.Errorf("screen/wlr: backend is nil")
	}
	if b.closed.Load() {
		return errWlrClosed
	}
	// Only constructors install the connector and janitor lifecycle. A
	// zero-value or partially constructed backend cannot safely capture.
	if b.connect == nil || b.initJanitor == nil {
		return fmt.Errorf("screen/wlr: backend is uninitialized")
	}
	b.initJanitor()

	if lockErr := b.ctxMu.lockContext(ctx, b.done); lockErr != nil {
		return lockErr
	}
	defer b.ctxMu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	operationCtx, cancel := context.WithCancel(ctx)
	b.activeMu.Lock()
	if b.closed.Load() {
		b.activeMu.Unlock()
		cancel()
		return errWlrClosed
	}
	b.activeCancel = cancel
	b.activeMu.Unlock()
	defer func() {
		cancel()
		b.activeMu.Lock()
		b.activeCancel = nil
		b.activeMu.Unlock()
	}()
	// Only an admitted operation can update transport health. Publish it
	// before releasing the capture lock so a later recovery wins.
	defer func() {
		b.healthMu.Lock()
		defer b.healthMu.Unlock()
		if wlrCaptureSkipped(result) {
			return
		}
		b.needsReconnect = result != nil
		if result != nil {
			b.lastFailure = result.Error()
		}
	}()
	if b.ctx == nil {
		ctx, err := b.connect(operationCtx, b.sock)
		if err != nil {
			return fmt.Errorf("screen/wlr: connect: %w", err)
		}
		if ctx == nil {
			return fmt.Errorf("screen/wlr: connector returned nil connection")
		}
		b.ctx = ctx
	}
	b.lastUsed = time.Now()

	if b.mgrProxy == nil {
		if err := b.setupProxies(operationCtx, b.ctx); err != nil {
			b.retireConnection()
			return err
		}
	}

	fnErr := b.ctx.WithOperationContext(operationCtx, func() error {
		return fn(b.ctx, operationCtx)
	})
	// The caller may revoke a capture while its final pixel-processing
	// callback runs. A successful callback is not permission to publish
	// pixels after the operation context has been canceled.
	if fnErr == nil {
		fnErr = operationCtx.Err()
	}
	if wlrCaptureSkipped(fnErr) && operationCtx.Err() == nil {
		// Discovery made no capture requests and the cached connection can
		// serve an alternate capture immediately.
		b.lastUsed = time.Now()
		return fnErr
	}
	if fnErr != nil {
		b.retireConnection()
		// An interrupted copy can still be writing through the server's
		// descriptor. Do not give its storage to the next connection.
		b.releaseCaptureBuffer()
		return fnErr
	}
	b.lastUsed = time.Now()
	return nil
}

func wlrCaptureSkipped(err error) bool {
	return errors.Is(err, errNoSwayMapping) || errors.Is(err, errSwayRegionCoverage) || errors.Is(err, errWlrSingleOutput)
}

// Diagnostics reports the serialization and connection health guarantees of
// the screencopy backend without exposing backend internals to consumers.
func (b *WlrScreencopyBackend) Diagnostics() []string {
	if b == nil {
		return []string{"backend unavailable"}
	}
	b.healthMu.RLock()
	lastFailure, needsReconnect := b.lastFailure, b.needsReconnect
	b.healthMu.RUnlock()
	diagnostics := []string{
		"capture concurrency: serialized by the backend connection lock",
		"active cancellation: the current capture is canceled on Close",
	}
	switch {
	case b.closed.Load():
		diagnostics = append(diagnostics, "connection health: closed")
	case needsReconnect:
		diagnostics = append(diagnostics, "connection health: reconnect required after last failure")
	case lastFailure != "":
		diagnostics = append(diagnostics, "connection health: recovered after last failure")
	default:
		diagnostics = append(diagnostics, "connection health: no recorded failures")
	}
	if lastFailure != "" {
		diagnostics = append(diagnostics, "last failure: "+lastFailure)
	}
	return diagnostics
}

func (b *WlrScreencopyBackend) setupProxies(operationCtx context.Context, ctx *wl.Context) error { //nolint:gocyclo
	display := wl.NewDisplay(ctx)
	registry, err := display.GetRegistryContext(operationCtx)
	if err != nil {
		return fmt.Errorf("screen/wlr: get registry: %w", err)
	}

	var mgrName, mgrVer uint32
	var outID, outVer uint32
	b.desktop.registry = registry
	b.desktop.outputs = make(map[uint32]struct{})
	b.desktop.outputVersions = make(map[uint32]uint32)

	registry.SetGlobalHandler(func(ev wl.GlobalEvent) {
		switch ev.Interface {
		case "zwlr_screencopy_manager_v1":
			mgrName = ev.Name
			mgrVer = ev.Version
		case "wl_output":
			b.desktop.addOutput(ev.Name)
			b.desktop.outputVersions[ev.Name] = ev.Version
			if outID == 0 {
				outID = ev.Name
				outVer = ev.Version
			}
		case "zxdg_output_manager_v1":
			if ev.Version > 0 {
				b.desktop.manager = ev.Name
			}
		case "wl_shm":
			s := &wl.Shm{}
			ctx.Register(s)
			if err := registry.BindContext(operationCtx, ev.Name, ev.Interface, 1, s.ID()); err == nil {
				b.shm = s
			}
		}
	})
	registry.SetGlobalRemoveHandler(b.desktop.removeGlobal)

	if err := display.RoundTripContext(operationCtx); err != nil {
		return fmt.Errorf("screen/wlr: registry round-trip: %w", err)
	}
	// If no manager was discovered, allow nil/standalone test contexts to proceed.
	// Tests may construct zero-value *wl.Context objects that do not speak the
	// Wayland protocol; treat that as a harmless condition for the caching
	// logic exercised by those tests.
	if mgrName == 0 {
		return nil
	}
	if b.shm == nil || outID == 0 {
		return fmt.Errorf("screen/wlr: wl_shm or wl_output missing")
	}

	b.mgrProxy = &wlRawProxy{}
	ctx.Register(b.mgrProxy)
	if err := registry.BindContext(operationCtx, mgrName, "zwlr_screencopy_manager_v1", min(mgrVer, 3), b.mgrProxy.ID()); err != nil {
		return fmt.Errorf("screen/wlr: bind manager: %w", err)
	}

	b.output = &wlRawProxy{}
	b.desktop.selected = outID
	ctx.Register(b.output)
	if err := registry.BindContext(operationCtx, outID, "wl_output", min(outVer, 4), b.output.ID()); err != nil {
		return fmt.Errorf("screen/wlr: bind output: %w", err)
	}

	b.output.dispatchFn = func(opcode uint32, _ int, data []byte) {
		b.applyOutputEvent(opcode, data)
	}
	return display.RoundTripContext(operationCtx)
}

// applyOutputEvent updates the observed screencopy output geometry.
func (b *WlrScreencopyBackend) applyOutputEvent(opcode uint32, data []byte) {
	switch opcode {
	case 0: // geometry
		b.normalTransform = wlrNormalOutputTransform(data)
		b.desktop.version++
	case 1: // mode: flags, width, height, refresh
		// Mode advertisements include inactive resolutions. Only a current
		// mode with positive signed protocol dimensions can update the
		// authoritative capture geometry.
		if mode, ok := wl.DecodeOutputMode(data); ok && mode.Flags&wl.OutputModeCurrent != 0 && int32(mode.Width) > 0 && int32(mode.Height) > 0 {
			b.pW = int(mode.Width)
			b.pH = int(mode.Height)
			b.desktop.version++
		}
	case 2: // done: an output update may change its transform without changing its size
		b.desktop.version++
	case 3: // scale
		if len(data) >= 4 {
			scale := int32(wl.Uint32(data[0:4]))
			if scale > 0 {
				b.scale = uint32(scale)
				b.desktop.version++
			}
		}
	case 4: // name
		if name := wlrOutputName(data); name != "" && name != b.desktop.name {
			b.desktop.name = name
			b.desktop.version++
		}
	}
}

func wlrOutputName(data []byte) string {
	if len(data) >= 5 {
		n := uint64(wl.Uint32(data))
		if n > 1 && n <= uint64(len(data)-4) && data[3+n] == 0 {
			return string(data[4 : 3+n])
		}
	}
	return ""
}

// captureFrame handles the shared frame capture lifecycle: create frame proxy,
// capture output, set up SHM pool+buffer, wait for frame ready, and pass the
// raw pixel data to fn for processing. This eliminates ~100 lines of duplication
// between Grab, GrabFullHash, and GrabRegionHash.
func (b *WlrScreencopyBackend) captureFrame(ctx context.Context, fn func(pixels []byte, bi bufInfo) error) error {
	return b.captureOutput(ctx, nil, fn)
}

func (b *WlrScreencopyBackend) captureOutput(ctx context.Context, geometry *wlrCaptureGeometry, fn func(pixels []byte, bi bufInfo) error) error { //nolint:gocyclo
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("screen/wlr: capture canceled: %w", err)
	}
	return b.withWlrContextContext(ctx, func(wlctx *wl.Context, operationCtx context.Context) error { //nolint:contextcheck // the helper derives and owns operationCtx.
		var cleanupCtx context.Context
		var cleanupCancel context.CancelFunc
		cleanupContext := func() context.Context {
			if cleanupCtx == nil {
				// Frame/pool destruction is best-effort cleanup after the operation
				// context ends; it must not prolong the caller's capture deadline.
				cleanupCtx, cleanupCancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
			}
			return cleanupCtx
		}
		defer func() {
			if cleanupCancel != nil {
				cleanupCancel()
			}
		}()
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("screen/wlr: capture canceled: %w", err)
		}
		// The compositor may stop advertising screencopy between initial
		// capability discovery and a reconnect. Synthetic contexts used by
		// cache tests can also lack globals. Never dereference absent proxies.
		if b.mgrProxy == nil || b.output == nil || b.shm == nil {
			return fmt.Errorf("screen/wlr: required screencopy protocol proxies unavailable")
		}
		var geometryVersion uint64
		captureProxy, captureDesktop := b.output, &b.desktop
		region := image.Rectangle{}
		verifyDesktop := geometry != nil && geometry.region.Empty()
		requireWholeDesktop := geometry == nil && contextutil.ScreenWholeDesktop(ctx)
		var outputInventory uint64
		if requireWholeDesktop {
			if err := b.desktop.observeSingleOutput(operationCtx, wlctx); err != nil {
				return err
			}
			outputInventory = b.desktop.outputInventory
		}
		if geometry != nil && !verifyDesktop {
			var err error
			region, geometryVersion, err = b.prepareCaptureRegion(operationCtx, wlctx, geometry.region)
			if err != nil {
				return err
			}
			geometry.region = region
			geometry.regionScale = 1
		} else if verifyDesktop {
			if geometry.provenance {
				geometry.swaySocket = b.swayCaptureSocket(wlctx)
				if geometry.swaySocket == "" && !geometry.singleOutput {
					return errNoSwayMapping
				}
			}
			var err error
			geometryVersion, err = b.prepareOutputGeometry(operationCtx, wlctx, geometry.singleOutput)
			if err != nil {
				return err
			}
			if geometry.swaySocket != "" {
				geometry.outputVersion = b.desktop.outputInventory
				geometry.swayLayout, err = readSwayOutputs(operationCtx, wlctx, geometry.swaySocket)
				if err != nil {
					return err
				}
				geometry.swayOutput, err = geometry.selectSwayOutput()
				if err != nil {
					return err
				}
				if geometry.swayOutput.Name != b.desktop.name {
					var release func()
					captureProxy, captureDesktop, release, err = b.bindSwayCaptureOutput(operationCtx, wlctx, geometry.swayOutput.Name, cleanupContext)
					if err != nil {
						return err
					}
					defer release()
					geometryVersion = captureDesktop.version
				}
			}
			if !geometry.verifiedRegion.Empty() {
				if captureProxy != b.output {
					region, geometry.regionScale = directSwayRegion(geometry.verifiedRegion, captureDesktop, geometry.swayOutput)
				} else if geometry.swaySocket == "" || geometry.swayOutput.Transform == "normal" && geometry.swayOutput.Scale == float64(b.scale) {
					region, geometry.regionScale = b.directDesktopRegion(geometry.verifiedRegion)
				}
				geometry.region = region
			}
		}
		frameProxy := &wlRawProxy{}
		wlctx.Register(frameProxy)
		var frameCreated bool
		var buf *wl.Buffer
		defer func() { //nolint:contextcheck // cleanup intentionally uses an independent bounded context.
			if frameCreated {
				_ = wlSendFrameDestroy(cleanupContext(), wlctx, frameProxy.ID())
			}
			if buf != nil {
				_ = buf.DestroyContext(cleanupContext())
				wl.Unregister(wlctx, buf)
			}
			wl.Unregister(wlctx, frameProxy)
		}()

		var requestErr error
		if region.Empty() {
			requestErr = wlSendCaptureOutput(operationCtx, wlctx, b.mgrProxy.ID(), 1, captureProxy.ID(), frameProxy.ID())
		} else {
			requestErr = sendWaylandRequest(operationCtx, wlctx, b.mgrProxy.ID(), 1, wlUint32Payload(
				frameProxy.ID(), 1, captureProxy.ID(), uint32(region.Min.X), uint32(region.Min.Y),
				uint32(region.Dx()), uint32(region.Dy())))
		}
		if requestErr != nil {
			return fmt.Errorf("screen/wlr: capture_output: %w", requestErr)
		}
		frameCreated = true

		var bi bufInfo
		var ready, failed, bufDone, copyIssued, yInverted bool

		frameProxy.dispatchFn = func(opcode uint32, _ int, data []byte) {
			if opcode == 1 && len(data) >= 4 { // flags
				yInverted = wl.Uint32(data)&1 != 0
			}
			if opcode == 2 && !copyIssued {
				// No pixels can be ready before the copy request. Fail closed
				// rather than interpreting an early event as captured data.
				failed = true
				return
			}
			applyWlrFrameEvent(&bi, &ready, &failed, &bufDone, opcode, data)
		}

		for !bufDone && bi.width == 0 && !failed {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := wlctx.DispatchContext(operationCtx); err != nil {
				return fmt.Errorf("screen/wlr: dispatch: %w", err)
			}
		}
		if failed {
			return fmt.Errorf("screen/wlr: compositor signalled frame failed")
		}
		// A compositor can queue a forged frame.ready directly after its
		// frame.buffer event. Drain all pre-copy events with a display sync
		// before permitting ready to authorize the screenshot's pixels.
		if err := wl.NewDisplay(wlctx).RoundTripContext(operationCtx); err != nil {
			return fmt.Errorf("screen/wlr: pre-copy round-trip: %w", err)
		}
		if failed || ready {
			return fmt.Errorf("screen/wlr: compositor sent frame.ready before copy")
		}
		if !region.Empty() && (bi.width != uint32(region.Dx())*geometry.regionScale || bi.height != uint32(region.Dy())*geometry.regionScale) {
			if geometry.regionScale > 1 || geometry.swaySocket != "" {
				return errWlrRegionSize
			}
			return errWlrRegionFrame
		}

		size, err := captureBufferSize(bi.width, bi.height, bi.stride)
		if err != nil {
			return fmt.Errorf("screen/wlr: invalid buffer geometry: %w", err)
		}

		// Reuse a pooled mmap if the buffer geometry hasn't changed.
		var pixels []byte
		if b.cachedBuf != nil && b.cachedBI == bi && len(b.cachedBuf) >= size {
			pixels = b.cachedBuf[:size]
		} else {
			if b.cachedPool != nil {
				if err := b.cachedPool.DestroyContext(operationCtx); err != nil {
					return fmt.Errorf("screen/wlr: destroy previous pool: %w", err)
				}
				wl.Unregister(wlctx, b.cachedPool)
				b.cachedPool = nil
			}
			b.releaseCaptureBuffer()
			f, createErr := shmutil.CreateFile(int64(size))
			if createErr != nil {
				return fmt.Errorf("screen/wlr: shm file: %w", createErr)
			}
			px, mmapErr := syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			if mmapErr != nil {
				f.Close()
				return fmt.Errorf("screen/wlr: mmap: %w", mmapErr)
			}
			b.cachedFd = f
			b.cachedBuf = px
			b.cachedBI = bi
			pixels = b.cachedBuf[:size]
		}

		if b.cachedPool == nil {
			pool, err := b.shm.CreatePoolContext(operationCtx, int(b.cachedFd.Fd()), int32(size))
			if err != nil {
				return fmt.Errorf("screen/wlr: create_pool: %w", err)
			}
			b.cachedPool = pool
		}

		buf, createBufferErr := b.cachedPool.CreateBufferContext(operationCtx, 0, int32(bi.width), int32(bi.height), int32(bi.stride), bi.format)
		if createBufferErr != nil {
			return fmt.Errorf("screen/wlr: create_buffer: %w", createBufferErr)
		}

		copyIssued = true
		if err := wlSendFrameCopy(operationCtx, wlctx, frameProxy.ID(), buf.ID()); err != nil {
			return fmt.Errorf("screen/wlr: frame copy: %w", err)
		}

		for !ready && !failed {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := wlctx.DispatchContext(operationCtx); err != nil {
				return fmt.Errorf("screen/wlr: dispatch: %w", err)
			}
		}
		if failed {
			return fmt.Errorf("screen/wlr: compositor signalled frame failed after copy")
		}
		if requireWholeDesktop {
			if err := wlctx.RoundTripContext(operationCtx); err != nil {
				return fmt.Errorf("screen/wlr: verify desktop outputs: %w", err)
			}
			if outputInventory != b.desktop.outputInventory {
				return fmt.Errorf("screen/wlr: desktop outputs changed during capture: %w", find.ErrUnverifiedCaptureGeometry)
			}
		}
		if !region.Empty() || verifyDesktop {
			if err := wlctx.RoundTripContext(operationCtx); err != nil {
				return fmt.Errorf("screen/wlr: verify output geometry: %w", err)
			}
			if geometry.swaySocket != "" {
				return b.finishSwayCapture(operationCtx, wlctx, captureDesktop, geometry, geometryVersion, pixels, bi, yInverted, fn)
			}
			if !region.Empty() {
				if geometryVersion != b.desktop.version || yInverted {
					return errWlrRegionFrame
				}
			} else {
				rect, err := b.desktop.captureRectangle(geometryVersion, bi, yInverted)
				if err != nil {
					return err
				}
				geometry.outputRect = rect
			}
		}

		return fn(pixels, bi)
	})
}

// Grab captures rect, or the full output when rect is empty.
func (b *WlrScreencopyBackend) Grab(ctx context.Context, rect image.Rectangle) (image.Image, error) {
	if rect != (image.Rectangle{}) && rect.Empty() {
		return nil, fmt.Errorf("screen/wlr: invalid empty capture region %v", rect)
	}
	var outImg image.Image
	var geometry *wlrCaptureGeometry
	if !rect.Empty() {
		geometry = &wlrCaptureGeometry{region: rect}
	}
	buffer := contextutil.ScreenWatchCaptureBuffer(ctx)
	decode := func(pixels []byte, bi bufInfo) error {
		if geometry != nil && !geometry.region.Empty() {
			crop := decodeBGRAInto(pixels, int(bi.width), int(bi.height), int(bi.stride), buffer)
			crop.Rect = geometry.region
			outImg = crop
			return nil
		}
		if rect.Dx() <= 0 || rect.Dy() <= 0 {
			outImg = decodeBGRAInto(pixels, int(bi.width), int(bi.height), int(bi.stride), buffer)
			return nil
		}
		scale := int(b.scale)
		if scale <= 0 {
			scale = 1
		}
		phys := logicalRectToPhysical(rect, scale)
		outImg = decodeBGRARectInto(pixels, int(bi.width), int(bi.height), int(bi.stride), phys, buffer)
		return nil
	}
	err := b.captureOutput(ctx, geometry, decode)
	if errors.Is(err, errWlrSingleOutput) {
		frame, captureErr := b.captureSwayDesktop(ctx)
		return frame.Image, captureErr
	}
	if errors.Is(err, errWlrRegionFrame) {
		geometry = nil
		err = b.captureFrame(ctx, decode)
	}
	if err != nil {
		return nil, err
	}
	return requireCapturedImage("wlr", outImg)
}

// GrabVerified maps a desktop rectangle into the selected output's frame using
// stable compositor geometry. The frame must have exact integer pixel scale.
func (b *WlrScreencopyBackend) GrabVerified(ctx context.Context, rect image.Rectangle) (find.VerifiedTemplateCapture, error) {
	var scale uint32
	var outImg *image.RGBA
	var geometry wlrCaptureGeometry
	err := b.withVerifiedPixels(ctx, rect, &geometry, func(pixels []byte, bi bufInfo, physical image.Rectangle, pixelScale uint32) error {
		scale = pixelScale
		outImg = decodeBGRARect(pixels, int(bi.width), int(bi.height), int(bi.stride), physical)
		if outImg.Bounds().Size() != physical.Size() {
			return fmt.Errorf("%w: Wlr pixel crop does not cover %v", find.ErrUnverifiedCaptureGeometry, physical)
		}
		return nil
	})
	if err != nil {
		return find.VerifiedTemplateCapture{}, err
	}
	// Regional frames begin at zero. Preserve the output-local pixel bounds
	// that the same crop would have in a full output frame.
	if !geometry.region.Empty() {
		outImg.Rect = outImg.Rect.Add(geometry.region.Min.Mul(int(scale)))
	}
	img, err := requireCapturedImage("wlr", outImg)
	if err != nil {
		return find.VerifiedTemplateCapture{}, err
	}
	return find.VerifiedTemplateCapture{Image: img, DesktopRect: rect, PixelScale: int(scale)}, nil
}

// SampleVerifiedPixels reads desktop points in order. Points on separate Sway
// outputs are sampled from separate frames under the same verified layout.
func (b *WlrScreencopyBackend) SampleVerifiedPixels(ctx context.Context, rect image.Rectangle, points []image.Point) ([]color.RGBA, error) {
	ctx = contextutil.Default(ctx)
	var geometry wlrCaptureGeometry
	colors, err := b.sampleVerifiedPixels(ctx, rect, points, &geometry)
	if len(points) > 1 && errors.Is(err, errSwayRegionCoverage) {
		return sampleSwayOutputPoints(ctx, rect, points, geometry, b.sampleVerifiedPixels)
	}
	return colors, err
}

func (b *WlrScreencopyBackend) sampleVerifiedPixels(ctx context.Context, rect image.Rectangle, points []image.Point, geometry *wlrCaptureGeometry) ([]color.RGBA, error) {
	out := make([]color.RGBA, len(points))
	err := b.withVerifiedPixels(ctx, rect, geometry, func(pixels []byte, bi bufInfo, physical image.Rectangle, scale uint32) error {
		stride := int(bi.stride)
		for i, point := range points {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !point.In(rect) {
				return fmt.Errorf("%w: Wlr point %v is outside capture region %v", find.ErrUnverifiedCaptureGeometry, point, rect)
			}
			x := physical.Min.X + (point.X-rect.Min.X)*int(scale)
			y := physical.Min.Y + (point.Y-rect.Min.Y)*int(scale)
			offset := y*stride + x*4
			out[i] = color.RGBA{R: pixels[offset+2], G: pixels[offset+1], B: pixels[offset], A: 255}
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// FindExactColor searches the verified frame without converting or copying its pixels.
func (b *WlrScreencopyBackend) FindExactColor(ctx context.Context, rect image.Rectangle, target color.RGBA) (image.Point, bool, error) {
	ctx = contextutil.Default(ctx)
	var point image.Point
	var found bool
	want := uint32(target.R)<<16 | uint32(target.G)<<8 | uint32(target.B)
	err := b.withVerifiedPixels(ctx, rect, &wlrCaptureGeometry{}, func(pixels []byte, bi bufInfo, physical image.Rectangle, scale uint32) error {
		size, geometryErr := captureBufferSize(bi.width, bi.height, bi.stride)
		if geometryErr != nil || size != len(pixels) {
			return fmt.Errorf("%w: inconsistent Wlr buffer geometry", find.ErrInvalidFrame)
		}
		stride := int(bi.stride)
		for y := physical.Min.Y; y < physical.Max.Y; y++ {
			row := pixels[y*stride+physical.Min.X*4 : y*stride+physical.Max.X*4]
			const bytesPerCheck = 128 * 4
			for start := 0; start < len(row); start += bytesPerCheck {
				if err := ctx.Err(); err != nil {
					return err
				}
				chunk := row[start:min(start+bytesPerCheck, len(row))]
				for off := 0; off < len(chunk); off += 4 {
					if binary.LittleEndian.Uint32(chunk[off:off+4])&0xffffff == want {
						point = rect.Min.Add(image.Pt((start+off)/4/int(scale), (y-physical.Min.Y)/int(scale)))
						found = true
						return ctx.Err()
					}
				}
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return image.Point{}, false, err
	}
	return point, found, nil
}

// FindTolerantColor searches the verified frame for the first RGB match within tolerance.
func (b *WlrScreencopyBackend) FindTolerantColor(ctx context.Context, rect image.Rectangle, target color.RGBA, tolerance int) (image.Point, bool, error) {
	ctx = contextutil.Default(ctx)
	search, err := newBGRAColorRange(target, tolerance)
	if err != nil {
		return image.Point{}, false, err
	}
	var point image.Point
	var found bool
	err = b.withVerifiedPixels(ctx, rect, &wlrCaptureGeometry{}, func(pixels []byte, bi bufInfo, physical image.Rectangle, scale uint32) error {
		size, geometryErr := captureBufferSize(bi.width, bi.height, bi.stride)
		if geometryErr != nil || size != len(pixels) {
			return fmt.Errorf("%w: inconsistent Wlr buffer geometry", find.ErrInvalidFrame)
		}
		stride := int(bi.stride)
		for y := physical.Min.Y; y < physical.Max.Y; y++ {
			if cancelErr := ctx.Err(); cancelErr != nil {
				return cancelErr
			}
			row := pixels[y*stride+physical.Min.X*4 : y*stride+physical.Max.X*4]
			if offset := search.firstMatch(ctx, row); offset >= 0 {
				point = rect.Min.Add(image.Pt(offset/4/int(scale), (y-physical.Min.Y)/int(scale)))
				found = true
				return ctx.Err()
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return image.Point{}, false, err
	}
	return point, found, nil
}

func (b *WlrScreencopyBackend) withVerifiedPixels(ctx context.Context, rect image.Rectangle, geometry *wlrCaptureGeometry, use func([]byte, bufInfo, image.Rectangle, uint32) error) error {
	if b == nil || rect.Empty() {
		return fmt.Errorf("%w: empty Wlr capture region", find.ErrUnverifiedCaptureGeometry)
	}
	*geometry = wlrCaptureGeometry{provenance: true, requested: rect, verifiedRegion: rect, layoutTarget: geometry.layoutTarget}
	decode := func(pixels []byte, bi bufInfo) error {
		if !geometry.region.Empty() {
			return use(pixels, bi, image.Rect(0, 0, int(bi.width), int(bi.height)), geometry.regionScale)
		}
		if geometry.swaySocket != "" && geometry.swayOutput.Transform != "normal" {
			var err error
			pixels, bi, err = orientSwayPixels(contextutil.Default(ctx), pixels, bi, geometry.swayOutput.Transform, nil, false)
			if err != nil {
				return err
			}
		}
		physical, scale, err := geometry.verifiedPixelRegion(rect, bi)
		if err != nil {
			return err
		}
		return use(pixels, bi, physical, scale)
	}
	err := b.captureOutput(ctx, geometry, decode)
	if errors.Is(err, errNoSwayMapping) {
		if geometry.layoutTarget != nil {
			return fmt.Errorf("screen/wlr: Sway layout unavailable during point sampling: %w", find.ErrUnverifiedCaptureGeometry)
		}
		*geometry = wlrCaptureGeometry{verifiedRegion: rect}
		err = b.captureOutput(ctx, geometry, decode)
	}
	if errors.Is(err, errWlrRegionSize) {
		// No regional pixels were read. Verify a fresh full frame under the
		// same caller context on compositors that cannot provide this crop.
		*geometry = wlrCaptureGeometry{provenance: geometry.provenance, requested: rect, layoutTarget: geometry.layoutTarget}
		err = b.captureOutput(ctx, geometry, decode)
	}
	if errors.Is(err, errWlrRegionFrame) {
		return fmt.Errorf("%w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	return err
}

// GrabFullHash returns a canonical pixel hash of the full output. When the
// caller requires the whole desktop, Sway can combine compatible outputs.
func (b *WlrScreencopyBackend) GrabFullHash(ctx context.Context) (uint32, error) {
	var hash uint32
	captureErr := b.captureFrame(ctx, func(pixels []byte, bi bufInfo) error {
		var err error
		hash, err = find.PixelHashBGRA(pixels, int(bi.width), int(bi.height), int(bi.stride), image.Rectangle{})
		return err
	})
	if errors.Is(captureErr, errWlrSingleOutput) {
		frame, err := b.captureSwayDesktop(ctx)
		return hashWlrCapture(ctx, frame, err)
	}
	if captureErr != nil {
		return 0, captureErr
	}
	return hash, nil
}

// GrabRegionHash returns a pixel hash of rect in the canonical
// find.PixelHash representation.
func (b *WlrScreencopyBackend) GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	if rect != (image.Rectangle{}) && rect.Empty() {
		return 0, fmt.Errorf("screen/wlr: invalid empty capture region %v", rect)
	}
	if rect.Empty() {
		return b.GrabFullHash(ctx)
	}
	geometry := wlrCaptureGeometry{provenance: true, requested: rect, verifiedRegion: rect}
	var hash uint32
	captureErr := b.captureMappedPixels(ctx, &geometry, func(pixels []byte, bi bufInfo) error {
		if !geometry.region.Empty() {
			var err error
			hash, err = find.PixelHashBGRA(pixels, int(bi.width), int(bi.height), int(bi.stride), image.Rectangle{})
			return err
		}
		img, err := decodeSwayOutput(contextutil.Default(ctx), pixels, bi, geometry.swayOutput.Transform, contextutil.ScreenWatchCaptureBuffer(ctx))
		if err != nil {
			return err
		}
		frame, err := mappedSwayCapture(img, geometry.swayOutput, geometry.generation)
		if err != nil {
			return err
		}
		if frame.ScreenRect != rect {
			frame, err = frame.CropDesktop(rect)
			if err != nil {
				return err
			}
		}
		hash = find.PixelHash(frame.Image, nil)
		return nil
	})
	if errors.Is(captureErr, errNoSwayMapping) {
		return b.hashOutputRegion(ctx, rect)
	}
	if errors.Is(captureErr, errSwayRegionCoverage) {
		frame, err := b.captureSwayRegion(contextutil.Default(ctx), &geometry)
		return hashWlrCapture(ctx, frame, err)
	}
	if captureErr != nil {
		return 0, captureErr
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return 0, err
	}
	return hash, nil
}

func hashWlrCapture(ctx context.Context, frame Capture, err error) (uint32, error) {
	if err != nil {
		return 0, err
	}
	hash := find.PixelHash(frame.Image, nil)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return 0, err
	}
	return hash, nil
}

func (b *WlrScreencopyBackend) hashOutputRegion(ctx context.Context, rect image.Rectangle) (uint32, error) {
	var hash uint32
	geometry := &wlrCaptureGeometry{region: rect}
	hashFrame := func(pixels []byte, bi bufInfo) error {
		if geometry != nil && !geometry.region.Empty() {
			var err error
			hash, err = find.PixelHashBGRA(pixels, int(bi.width), int(bi.height), int(bi.stride), image.Rectangle{})
			return err
		}
		fullW := int(bi.width)
		fullH := int(bi.height)
		scale := int(b.scale)
		if scale <= 0 {
			scale = 1
		}
		r, err := croppedHashRegion(rect, scale, fullW, fullH)
		if err != nil {
			return err
		}
		if (r.Max.Y-1)*int(bi.stride)+r.Max.X*4 > len(pixels) {
			return fmt.Errorf("screen/wlr: invalid region bounds for hash: %v (buf %d)", r, len(pixels))
		}
		hash, err = find.PixelHashBGRA(pixels, fullW, fullH, int(bi.stride), r)
		return err
	}
	err := b.captureOutput(ctx, geometry, hashFrame)
	if errors.Is(err, errWlrRegionFrame) {
		geometry = nil
		err = b.captureFrame(ctx, hashFrame)
	}
	if err != nil {
		return 0, err
	}
	return hash, nil
}

// Resolution returns the cached output dimensions.
func (b *WlrScreencopyBackend) Resolution() (int, int, error) {
	return b.ResolutionWithContext(context.Background())
}

// ResolutionWithContext returns the current connection's cached mode, or
// obtains the dimensions from a full capture if no mode has been observed.
func (b *WlrScreencopyBackend) ResolutionWithContext(ctx context.Context) (int, int, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if b == nil {
		return 0, 0, fmt.Errorf("screen/wlr: backend is nil")
	}
	if b.closed.Load() {
		return 0, 0, errWlrClosed
	}
	if contextutil.ScreenWholeDesktop(ctx) {
		return b.desktopResolution(ctx)
	}
	if err := b.ctxMu.lockContext(ctx, b.done); err != nil {
		return 0, 0, err
	}
	pW, pH := b.pW, b.pH
	b.ctxMu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if b.closed.Load() {
		return 0, 0, errWlrClosed
	}

	if pW > 0 && pH > 0 {
		return pW, pH, nil
	}

	img, err := b.Grab(ctx, image.Rect(0, 0, 0, 0))
	if err != nil {
		return 0, 0, err
	}
	bounds := img.Bounds()
	return bounds.Dx(), bounds.Dy(), nil
}

func (b *WlrScreencopyBackend) desktopResolution(ctx context.Context) (int, int, error) {
	var width, height int
	err := b.withWlrContextContext(ctx, func(conn *wl.Context, operationCtx context.Context) error {
		if err := b.desktop.observeSingleOutput(operationCtx, conn); err != nil {
			return err
		}
		width, height = b.pW, b.pH
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if width > 0 && height > 0 {
		return width, height, nil
	}
	img, err := b.Grab(ctx, image.Rectangle{})
	if err != nil {
		return 0, 0, err
	}
	return img.Bounds().Dx(), img.Bounds().Dy(), nil
}

// Close releases the wlr-screencopy connection and cached resources.
func (b *WlrScreencopyBackend) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		b.closed.Store(true)
		if b.done != nil {
			close(b.done)
		}
		b.activeMu.Lock()
		if b.activeCancel != nil {
			b.activeCancel()
		}
		b.activeMu.Unlock()
		b.ctxMu.Lock()
		b.retireConnection()
		b.releaseCaptureBuffer()
		b.ctxMu.Unlock()
	})
	return nil
}

// retireConnection requires ctxMu and drops metadata tied to the old socket.
func (b *WlrScreencopyBackend) retireConnection() {
	if b.ctx != nil {
		_ = b.ctx.Close()
		b.ctx = nil
	}
	b.shm = nil
	b.cachedPool = nil
	b.output = nil
	b.mgrProxy = nil
	b.desktop = wlrDesktopGeometry{version: b.desktop.version + 1, outputInventory: b.desktop.outputInventory + 1}
	b.swayLayout = nil
	b.pW, b.pH, b.scale = 0, 0, 0
	b.normalTransform = false
}

// releaseCaptureBuffer requires ctxMu and retires the mmap and its descriptor.
func (b *WlrScreencopyBackend) releaseCaptureBuffer() {
	if b.cachedBuf != nil {
		_ = syscall.Munmap(b.cachedBuf)
		b.cachedBuf = nil
	}
	if b.cachedFd != nil {
		_ = b.cachedFd.Close()
		b.cachedFd = nil
	}
	b.cachedBI = bufInfo{}
}

// NewWlrScreencopyBackendForSocket connects to sock and creates a wlr backend.
func NewWlrScreencopyBackendForSocket(sock string) (*WlrScreencopyBackend, error) {
	return NewWlrScreencopyBackendForSocketContext(context.Background(), sock)
}

// NewWlrScreencopyBackendForSocketContext validates the compositor protocol
// while honoring ctx during connection setup.
func NewWlrScreencopyBackendForSocketContext(ctx context.Context, sock string) (*WlrScreencopyBackend, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sock == "" {
		return nil, fmt.Errorf("screen/wlr: WAYLAND_DISPLAY not set")
	}
	s, err := wl.NewSessionContext(ctx, sock)
	if err != nil {
		return nil, fmt.Errorf("screen/wlr: %w", err)
	}
	defer s.Close()
	return wlrScreencopyFromRegistry(sock, s)
}

func wlrScreencopyFromRegistry(sock string, s *wl.Session) (*WlrScreencopyBackend, error) {
	var hasScreencopy, shm, copyManager, source, oldOutput bool
	var lists int
	s.VisitGlobals(func(ev wl.GlobalEvent) bool {
		switch ev.Interface {
		case "zwlr_screencopy_manager_v1":
			hasScreencopy = true
		case "wl_shm":
			shm = true
		case "ext_image_copy_capture_manager_v1":
			copyManager = true
		case toplevelSourceManager:
			source = true
		case toplevelList:
			lists++
		case "wl_output":
			oldOutput = oldOutput || ev.Version < 4
		}
		return true
	})
	if !hasScreencopy {
		return nil, fmt.Errorf("screen/wlr: compositor does not advertise zwlr_screencopy_manager_v1")
	}
	b := newWlrScreencopyBackendWithContextConnector(sock, wl.ConnectContext, defaultWlrCacheTTL)
	if shm && copyManager && source && lists == 1 && !oldOutput {
		b.windowCopySocket = b.swayCaptureSocket(s.Ctx)
	}
	return b, nil
}

type wlRawProxy struct {
	wl.BaseProxy
	dispatchFn func(opcode uint32, fd int, data []byte)
}

func applyWlrFrameEvent(bi *bufInfo, ready, failed, bufDone *bool, opcode uint32, data []byte) {
	switch opcode {
	case 0: // buffer
		if len(data) < 16 {
			*failed = true
			return
		}
		bi.format = wl.Uint32(data[0:4])
		bi.width = wl.Uint32(data[4:8])
		bi.height = wl.Uint32(data[8:12])
		bi.stride = wl.Uint32(data[12:16])
	case 2: // ready
		*ready = true
	case 3: // failed
		*failed = true
	case 6: // buffer_done (protocol v2+)
		*bufDone = true
	}
}

func (p *wlRawProxy) Dispatch(opcode uint32, fd int, data []byte) {
	if p.dispatchFn != nil {
		p.dispatchFn(opcode, fd, data)
	}
}

func (p *wlRawProxy) ID() uint32      { return p.BaseProxy.ID() }
func (p *wlRawProxy) SetID(id uint32) { p.BaseProxy.SetID(id) }
func (p *wlRawProxy) SetCtx(c wl.Ctx) { p.BaseProxy.SetCtx(c) }
func (p *wlRawProxy) Ctx() wl.Ctx     { return p.BaseProxy.Ctx() }

func wlSendCaptureOutput(cancel context.Context, ctx *wl.Context, mgrID, overlayCursor, outputID, frameID uint32) error {
	const msgSize = 8 + 4 + 4 + 4
	var buf [msgSize]byte
	wl.PutUint32(buf[0:], mgrID)
	wl.PutUint32(buf[4:], uint32(msgSize<<16))
	wl.PutUint32(buf[8:], frameID)
	wl.PutUint32(buf[12:], overlayCursor)
	wl.PutUint32(buf[16:], outputID)
	return ctx.WriteMsgContext(cancel, buf[:], nil)
}

func wlSendFrameCopy(cancel context.Context, ctx *wl.Context, frameID, bufID uint32) error {
	const msgSize = 8 + 4
	var buf [msgSize]byte
	wl.PutUint32(buf[0:], frameID)
	wl.PutUint32(buf[4:], uint32(msgSize<<16))
	wl.PutUint32(buf[8:], bufID)
	return ctx.WriteMsgContext(cancel, buf[:], nil)
}

func wlSendFrameDestroy(cancel context.Context, ctx wl.Ctx, frameID uint32) error {
	const msgSize = 8
	var buf [msgSize]byte
	wl.PutUint32(buf[0:], frameID)
	wl.PutUint32(buf[4:], uint32(msgSize<<16|1))
	return ctx.WriteMsgContext(cancel, buf[:], nil)
}
