package screen

import (
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"syscall"
	"time"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	oplife "github.com/nskaggs/perfuncted/v2/internal/operation"
	"github.com/nskaggs/perfuncted/v2/internal/shmutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

var _ Screenshotter = (*ExtCaptureBackend)(nil)
var captureGlobals = wl.RegistryFilter{Interfaces: grabFilter.Additional}

// CanonicalHashing reports that this backend's specialized hashes use the
// public find.PixelHash representation after format conversion.
func (b *ExtCaptureBackend) CanonicalHashing() bool { return true }

// ExtCaptureBackend captures the screen using ext_image_copy_capture_manager_v1.
// This protocol is detected by probing compositor globals at runtime; it is
// available where the compositor advertises ext_image_copy_capture_manager_v1.
// Do not assume specific compositor versions — rely solely on protocol presence.
// wlOutputScaleVersion is the first wl_output version that sends the scale
// event, and wlOutputScaleOpcode is that event's opcode from that version on.
const (
	wlOutputScaleVersion = 2
	wlOutputScaleOpcode  = 3
)

// wlOutputBindVersion returns the wl_output version to bind at. Version 2 is the
// minimum that delivers the scale event, so binding lower leaves the output
// scale unknown and every capture crops at scale one. Newer versions add events
// this backend does not read, so it never binds above 2.
func wlOutputBindVersion(advertised uint32) uint32 {
	return min(advertised, wlOutputScaleVersion)
}

// applyOutputEvent records the wl_output events this backend needs. The scale
// event is the only one, because it is what converts a requested region from
// logical coordinates into the output's pixel scale.
func (b *ExtCaptureBackend) applyOutputEvent(opcode uint32, data []byte) {
	if opcode != wlOutputScaleOpcode || len(data) < 4 {
		return
	}
	scale := int32(wl.Uint32(data[0:4]))
	if scale <= 0 || uint32(scale) == b.outputScale {
		return
	}
	b.outputScale = uint32(scale)
	b.scaleVersion++
}

// ExtCaptureBackend captures an output through the Wayland image-copy
// protocol. It owns the capture session and its shared-memory buffers.
type ExtCaptureBackend struct {
	// operations owns admission, active cancellation, and close results.
	// The owned Wayland connection serializes access to capture state.
	operations   oplife.Tracker
	fixed        *swaySource
	session      *wl.Session
	shm          *wl.Shm
	mgrID        uint32
	mgrVer       uint32
	sourceMgrID  uint32
	sourceMgrVer uint32
	targetProxy  *wlRawProxy
	targetOutput uint32
	outputScale  uint32
	scaleVersion uint64

	// cached proxies
	mgrProxy       *wlRawProxy
	sourceMgrProxy *wlRawProxy
	sourceProxy    *wlRawProxy
	sessProxy      *wlRawProxy
	constraints    extSessionConstraints
	frameRequested bool

	// pooled shared-memory mmap to avoid creating/munmapping on every capture
	cachedBuf   []byte
	cachedFd    *os.File
	cachedBI    bufInfo
	cachedProxy *wl.Buffer
}

type extSessionInfo struct {
	width, height, format uint32
	sizeReported          bool
	shmReported           bool
	malformed             bool
}

// Constraints belong to the capture session. The compositor sends an initial
// batch and sends subsequent batches when the constraints change.
type extSessionConstraints struct {
	current, pending extSessionInfo
	receiving        bool
	stopped          bool
}

func (s *extSessionConstraints) apply(opcode uint32, _ int, data []byte) {
	switch opcode {
	case 0: // buffer_size
		s.receiving = true
		if len(data) != 8 || s.pending.sizeReported {
			s.pending.malformed = true
			return
		}
		s.pending.width = wl.Uint32(data[:4])
		s.pending.height = wl.Uint32(data[4:])
		s.pending.sizeReported = true
	case 1: // shm_format
		s.receiving = true
		if len(data) != 4 {
			s.pending.malformed = true
			return
		}
		format := wl.Uint32(data)
		if !s.pending.shmReported && (format == 0 || format == 1) { // wl_shm ARGB8888 or XRGB8888
			s.pending.format = format
			s.pending.shmReported = true
		}
	case 2, 3: // dmabuf_device, dmabuf_format
		s.receiving = true
	case 4: // done
		s.pending.malformed = s.pending.malformed || len(data) != 0
		s.current = s.pending
		s.pending = extSessionInfo{}
		s.receiving = false
	case 5: // stopped
		s.stopped = true
	}
}

func (s *extSessionConstraints) bufferInfo() (extSessionInfo, error) {
	switch {
	case s.stopped:
		return extSessionInfo{}, fmt.Errorf("screen/ext: capture session stopped")
	case s.current.malformed || s.pending.malformed:
		return extSessionInfo{}, fmt.Errorf("screen/ext: compositor sent malformed session constraints")
	case s.receiving:
		return extSessionInfo{}, fmt.Errorf("screen/ext: compositor did not finish sending session constraints")
	case s.current.width == 0 || s.current.height == 0:
		return extSessionInfo{}, fmt.Errorf("screen/ext: session did not report buffer size")
	case !s.current.shmReported:
		return extSessionInfo{}, fmt.Errorf("screen/ext: session did not advertise a supported shared-memory format")
	default:
		return s.current, nil
	}
}

// NewExtCaptureBackendForSocket returns an ExtCaptureBackend for sock if the
// compositor advertises the full ext-image-copy stack needed for capture.
func NewExtCaptureBackendForSocket(sock string) (*ExtCaptureBackend, error) { //nolint:gocyclo
	return NewExtCaptureBackendForSocketContext(context.Background(), sock)
}

// NewExtCaptureBackendForSocketContext initializes the image-copy protocol
// while honoring ctx during connection and protocol setup.
func NewExtCaptureBackendForSocketContext(cancel context.Context, sock string) (*ExtCaptureBackend, error) {
	cancel = contextutil.Default(cancel)
	if err := cancel.Err(); err != nil {
		return nil, err
	}
	if sock == "" {
		return nil, fmt.Errorf("screen/ext: WAYLAND_DISPLAY not set")
	}
	s, err := captureGlobals.OpenContext(cancel, sock)
	if err != nil {
		return nil, fmt.Errorf("screen/ext: %w", err)
	}
	return newExtCaptureBackend(cancel, s)
}

func newExtCaptureBackend(cancel context.Context, s *wl.Session) (*ExtCaptureBackend, error) { //nolint:gocyclo
	return bindExtCaptureBackend(cancel, s, nil)
}

func bindExtCaptureBackend(cancel context.Context, s *wl.Session, fixed *swaySource) (*ExtCaptureBackend, error) { //nolint:gocyclo
	ctx := s.Ctx
	registry := s.Registry
	b := &ExtCaptureBackend{session: s, fixed: fixed}
	sourceInterface := "ext_output_image_capture_source_manager_v1"
	if fixed != nil && fixed.toplevel != "" {
		sourceInterface = toplevelSourceManager
	}
	var registryScratch [8]wl.GlobalEvent
	globals := s.AppendGlobalsSnapshot(registryScratch[:0])

	for _, ev := range globals {
		switch ev.Interface {
		case "ext_image_copy_capture_manager_v1":
			if b.mgrID == 0 {
				b.mgrID = ev.Name
				b.mgrVer = ev.Version
			}
		case sourceInterface:
			if b.sourceMgrID == 0 {
				b.sourceMgrID = ev.Name
				b.sourceMgrVer = ev.Version
			}
		}
	}
	initErr := wl.WithOperationContext(cancel, ctx, func() error {
		for _, ev := range globals {
			if ev.Interface != "wl_output" {
				continue
			}
			out := &wlRawProxy{}
			version := wlOutputBindVersion(ev.Version)
			if fixed != nil {
				if ev.Version < 4 {
					return errCaptureMapping
				}
				version = 4
			}
			ctx.Register(out)
			// wl_output gained the scale event in version 2. Bound at version 1
			// the compositor never sends it, so the output scale stayed unknown
			// and every capture cropped at scale one on a scaled output.
			err := registry.BindContext(
				cancel, ev.Name, ev.Interface,
				version,
				out.ID(),
			)
			if err != nil {
				return err
			}
			// Sibling metadata wakes a capture blocked on damage. Only the
			// selected output can supply scale or become the image source.
			selected := fixed == nil || ev.Name == fixed.global
			out.dispatchFn = func(op uint32, _ int, data []byte) {
				if selected {
					b.applyOutputEvent(op, data)
				}
				if fixed != nil {
					fixed.observe(selected, op, data)
				}
			}
			if selected {
				b.targetProxy = out
				b.targetOutput = ev.Name
			}
			if fixed == nil {
				break
			}
		}
		for _, ev := range globals {
			if ev.Interface != "wl_shm" {
				continue
			}
			shm := &wl.Shm{}
			ctx.Register(shm)
			if err := registry.BindContext(cancel, ev.Name, ev.Interface, 1, shm.ID()); err == nil {
				b.shm = shm
			}
			break
		}

		if b.mgrID == 0 {
			return fmt.Errorf("screen/ext: compositor does not advertise ext_image_copy_capture_manager_v1: %w", capability.ErrUnsupported)
		}
		if b.sourceMgrID == 0 {
			return fmt.Errorf("screen/ext: compositor does not advertise %s: %w", sourceInterface, capability.ErrUnsupported)
		}
		if fixed != nil && fixed.toplevel != "" {
			target, err := fixed.bindToplevel(cancel, s)
			if err != nil {
				return err
			}
			b.targetProxy = target
		}
		if b.targetProxy == nil {
			return fmt.Errorf("screen/ext: wl_output not advertised")
		}
		if b.shm == nil {
			return fmt.Errorf("screen/ext: wl_shm not advertised")
		}

		// Initialize persistent proxies.
		b.mgrProxy = &wlRawProxy{}
		ctx.Register(b.mgrProxy)
		if err := registry.BindContext(cancel, b.mgrID, "ext_image_copy_capture_manager_v1", min(b.mgrVer, 1), b.mgrProxy.ID()); err != nil {
			return fmt.Errorf("screen/ext: bind manager: %w", err)
		}

		b.sourceMgrProxy = &wlRawProxy{}
		ctx.Register(b.sourceMgrProxy)
		if err := registry.BindContext(cancel, b.sourceMgrID, sourceInterface, min(b.sourceMgrVer, 1), b.sourceMgrProxy.ID()); err != nil {
			return fmt.Errorf("screen/ext: bind source manager: %w", err)
		}

		b.sourceProxy = &wlRawProxy{}
		ctx.Register(b.sourceProxy)
		if err := sendExtCreateSource(cancel, ctx, b.sourceMgrProxy.ID(), b.sourceProxy.ID(), b.targetProxy.ID()); err != nil {
			return fmt.Errorf("screen/ext: create_source: %w", err)
		}

		return b.createSession(cancel, ctx)
	})
	if initErr != nil {
		_ = s.Close()
		return nil, initErr
	}
	return b, nil
}

// GrabFullHash returns a CRC32 checksum of the entire screen in the
// canonical find.PixelHash representation, so values are comparable with
// hashes taken from Grab images or other backends.
func (b *ExtCaptureBackend) GrabFullHash(ctx context.Context) (uint32, error) {
	var hash uint32
	if err := b.grabInternal(ctx, false, func(pixels []byte, w, h, stride int) error {
		var err error
		hash, err = find.PixelHashBGRA(pixels, w, h, stride, image.Rectangle{})
		return err
	}); err != nil {
		return 0, err
	}
	return hash, nil
}

// GrabRegionHash computes a canonical find.PixelHash fingerprint for rect.
// croppedHashRegion resolves the requested logical region to the physical pixels of
// a w x h capture, and refuses a region that covers none of them.
//
// Refusing matters because zero is a perfectly valid checksum for a real region: a
// settle loop polling a region that covers nothing would otherwise see a constant
// value and declare it stable. Every region-hash backend resolves its region here so
// that a region outside the frame is an error rather than a checksum that reads as
// stability.
func croppedHashRegion(rect image.Rectangle, scale, w, h int) (image.Rectangle, error) {
	if scale <= 0 {
		scale = 1
	}
	r := logicalRectToPhysical(rect, scale).Intersect(image.Rect(0, 0, w, h))
	if r.Empty() {
		return image.Rectangle{}, fmt.Errorf("screen: region %v covers no pixels of a %dx%d capture: %w", rect, w, h, find.ErrEmptyRegion)
	}
	return r, nil
}

// GrabRegionHash hashes the capture of rect, so callers that only compare regions
// do not have to retain the pixels.
func (b *ExtCaptureBackend) GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	if rect != (image.Rectangle{}) && rect.Empty() {
		return 0, fmt.Errorf("screen/ext: invalid empty capture region %v", rect)
	}
	if rect.Empty() {
		return b.GrabFullHash(ctx)
	}
	var hash uint32
	if err := b.grabInternal(ctx, false, func(pixels []byte, w, h, stride int) error {
		// Crop rect to the buffer bounds.
		scale := int(b.outputScale)
		if scale <= 0 {
			scale = 1
		}
		r, err := croppedHashRegion(rect, scale, w, h)
		if err != nil {
			return err
		}
		if r.Min.X < 0 || (r.Max.Y-1)*stride+r.Max.X*4 > len(pixels) {
			return fmt.Errorf("screen/ext: region out of bounds")
		}
		hash, err = find.PixelHashBGRA(pixels, w, h, stride, r)
		return err
	}); err != nil {
		return 0, err
	}
	return hash, nil
}

// Grab captures the full output then returns the cropped rect.
func (b *ExtCaptureBackend) Grab(ctx context.Context, rect image.Rectangle) (image.Image, error) {
	if rect != (image.Rectangle{}) && rect.Empty() {
		return nil, fmt.Errorf("screen/ext: invalid empty capture region %v", rect)
	}
	var outImg image.Image
	if err := b.grabInternal(ctx, false, func(pixels []byte, w, h, stride int) error {
		// Crop to requested rect. Convert logical rect -> physical using outputScale.
		if rect.Dx() <= 0 || rect.Dy() <= 0 {
			outImg = decodeBGRA(pixels, w, h, stride)
			return nil
		}
		scale := int(b.outputScale)
		if scale <= 0 {
			scale = 1
		}
		phys := logicalRectToPhysical(rect, scale)
		outImg = decodeBGRARect(pixels, w, h, stride, phys)
		return nil
	}); err != nil {
		return nil, err
	}
	return requireCapturedImage("extcapture", outImg)
}

// GrabVerified requires a normal frame transform, a stable output scale, and
// full coverage of the requested physical pixel rectangle.
func (b *ExtCaptureBackend) GrabVerified(ctx context.Context, rect image.Rectangle) (find.VerifiedTemplateCapture, error) {
	if b == nil || rect.Empty() {
		return find.VerifiedTemplateCapture{}, fmt.Errorf("%w: invalid ExtCapture backend or empty region", find.ErrUnverifiedCaptureGeometry)
	}
	var scale uint32
	var outImg image.Image
	if err := b.grabInternal(ctx, true, func(pixels []byte, width, height, stride int) error {
		// grabInternal serializes protocol state and dispatches output metadata
		// before invoking this callback, so scale belongs to this frame.
		scale = b.outputScale
		if scale == 0 {
			return fmt.Errorf("%w: ExtCapture output scale is unknown", find.ErrUnverifiedCaptureGeometry)
		}
		physical, err := verifiedPhysicalRect(rect, scale, width, height)
		if err != nil {
			return err
		}
		outImg = decodeBGRARect(pixels, width, height, stride, physical)
		if outImg.Bounds().Dx() != physical.Dx() || outImg.Bounds().Dy() != physical.Dy() {
			return fmt.Errorf("%w: ExtCapture pixel crop does not cover %v", find.ErrUnverifiedCaptureGeometry, physical)
		}
		return nil
	}); err != nil {
		return find.VerifiedTemplateCapture{}, err
	}
	img, err := requireCapturedImage("extcapture", outImg)
	if err != nil {
		return find.VerifiedTemplateCapture{}, err
	}
	return find.VerifiedTemplateCapture{Image: img, DesktopRect: rect, PixelScale: int(scale)}, nil
}

func (b *ExtCaptureBackend) grabInternal(ctx context.Context, verifyGeometry bool, fn func(pixels []byte, w, h, stride int) error) error { //nolint:gocyclo
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("screen/ext: capture canceled: %w", err)
	}
	captureCtx, finish, err := b.beginCapture(ctx)
	if err != nil {
		return err
	}
	defer finish()

	if err := captureCtx.Err(); err != nil {
		return fmt.Errorf("screen/ext: capture canceled: %w", err)
	}
	// The constructor publishes all protocol objects together. A partial or
	// disconnected backend must fail closed instead of dereferencing an absent
	// session, shared-memory manager, or capture session proxy.
	if b.session == nil || b.session.Ctx == nil || b.shm == nil {
		return fmt.Errorf("screen/ext: backend is not initialised")
	}

	wlctx := b.session.Ctx
	return wl.WithOperationContext(captureCtx, wlctx, func() error { //nolint:contextcheck // this helper serializes an existing operation context.
		var cleanupCtx context.Context
		var cleanupCancel context.CancelFunc
		cleanupContext := func() context.Context {
			if cleanupCtx == nil {
				// External capture cleanup is a bounded best-effort release after
				// the caller's operation has ended, not a second operation budget.
				cleanupCtx, cleanupCancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
			}
			return cleanupCtx
		}
		defer func() {
			if cleanupCancel != nil {
				cleanupCancel()
			}
		}()

		if err := b.prepareCaptureSession(captureCtx, wlctx); err != nil {
			return err
		}
		b.sessProxy.dispatchFn = b.applyConstraints
		if err := b.session.Display.RoundTripContext(captureCtx); err != nil {
			return fmt.Errorf("screen/ext: session round-trip: %w", err)
		}
		if b.constraints.stopped {
			return fmt.Errorf("screen/ext: capture session stopped")
		}
		if err := captureCtx.Err(); err != nil {
			return fmt.Errorf("screen/ext: capture canceled: %w", err)
		}
		wholeDesktop := b.fixed == nil && contextutil.ScreenWholeDesktop(captureCtx)
		var outputRevision uint64
		if wholeDesktop {
			var err error
			outputRevision, err = b.wholeDesktopOutput()
			if err != nil {
				return err
			}
		}
		si, constraintErr := b.constraints.bufferInfo()
		if constraintErr != nil {
			return constraintErr
		}
		scaleVersion := b.scaleVersion

		stride64 := uint64(si.width) * 4
		if stride64 > uint64(^uint32(0)) {
			return fmt.Errorf("screen/ext: capture width is too large")
		}
		stride := uint32(stride64)
		size, err := captureBufferSize(si.width, si.height, stride)
		if err != nil {
			return fmt.Errorf("screen/ext: invalid buffer geometry: %w", err)
		}

		// Reuse a pooled mmap if the buffer geometry hasn't changed.
		var pixels []byte
		wantedBI := bufInfo{format: si.format, width: si.width, height: si.height, stride: stride}
		if b.cachedBuf != nil && b.cachedBI == wantedBI && len(b.cachedBuf) >= size {
			pixels = b.cachedBuf[:size]
		} else {
			// Tear down any existing cached mapping.
			if b.cachedProxy != nil {
				if err := b.cachedProxy.DestroyContext(captureCtx); err != nil {
					return fmt.Errorf("screen/ext: retire buffer: %w", err)
				}
				b.cachedProxy = nil
			}
			b.releaseCaptureMapping()
			f, createErr := shmutil.CreateFile(int64(size))
			if createErr != nil {
				return fmt.Errorf("screen/ext: shm file: %w", createErr)
			}
			px, mmapErr := syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			if mmapErr != nil {
				f.Close()
				return fmt.Errorf("screen/ext: mmap: %w", mmapErr)
			}
			b.cachedFd = f
			b.cachedBuf = px
			b.cachedBI = wantedBI
			pixels = b.cachedBuf[:size]
		}

		// The protocol permits reuse only after ready; it does not send
		// wl_buffer.release. Keep sending full damage for every grab.
		if b.cachedProxy == nil {
			pool, err := b.shm.CreatePoolContext(captureCtx, int(b.cachedFd.Fd()), int32(size))
			if err != nil {
				return fmt.Errorf("screen/ext: create_pool: %w", err)
			}
			defer func() { //nolint:contextcheck // cleanup intentionally uses an independent bounded context.
				_ = pool.DestroyContext(cleanupContext())
				wl.Unregister(wlctx, pool)
			}()
			b.cachedProxy, err = pool.CreateBufferContext(captureCtx, 0, int32(si.width), int32(si.height), int32(stride), si.format)
			if err != nil {
				return fmt.Errorf("screen/ext: create_buffer: %w", err)
			}
		}
		var ready bool
		defer func() { //nolint:contextcheck // do not reuse storage still in flight.
			if !ready {
				_ = b.cachedProxy.DestroyContext(cleanupContext())
				wl.Unregister(wlctx, b.cachedProxy)
				b.cachedProxy = nil
				b.releaseCaptureMapping()
			}
		}()

		// create_frame(new_id) — session opcode 0.
		frameProxy := &wlRawProxy{}
		var frameSubmitted bool
		wlctx.Register(frameProxy)
		defer func() { //nolint:contextcheck // cleanup intentionally uses an independent bounded context.
			if frameSubmitted {
				_ = sendWaylandRequest(cleanupContext(), wlctx, frameProxy.ID(), 0, nil)
			}
			wl.Unregister(wlctx, frameProxy)
		}()
		var failed, matchesTransform bool
		var transformCount int
		frameProxy.dispatchFn = func(opcode uint32, _ int, data []byte) {
			switch opcode {
			case 0: // transform
				transformCount++
				matchesTransform = b.matchesFrameTransform(data)
			case 3: // ready
				ready = len(data) == 0
				failed = !ready
			case 4: // failed
				failed = true
			}
		}
		if err := sendExtFrame(captureCtx, wlctx, b.sessProxy.ID(), frameProxy.ID(), b.cachedProxy.ID(), si.width, si.height); err != nil {
			return fmt.Errorf("screen/ext: submit capture frame: %w", err)
		}

		frameSubmitted = true
		b.frameRequested = true
		if err := wlctx.DispatchUntilContext(captureCtx, func() bool {
			return ready || failed || b.constraints.stopped || (b.fixed != nil && b.fixed.invalid())
		}); err != nil {
			return fmt.Errorf("screen/ext: dispatch: %w", err)
		}
		if b.constraints.stopped {
			return fmt.Errorf("screen/ext: capture session stopped")
		}
		if b.fixed != nil && b.fixed.invalid() {
			return errCaptureMapping
		}
		if failed {
			return fmt.Errorf("screen/ext: compositor signalled frame failed")
		}

		if err := captureCtx.Err(); err != nil {
			return err
		}
		if wholeDesktop {
			if err := b.verifyWholeDesktopOutput(captureCtx, outputRevision); err != nil {
				return err
			}
			if b.constraints.stopped {
				return fmt.Errorf("screen/ext: capture session stopped")
			}
		}
		if verifyGeometry {
			if transformCount != 1 || !matchesTransform {
				return fmt.Errorf("%w: ext-image-copy frame did not report exactly one matching transform", find.ErrUnverifiedCaptureGeometry)
			}
			if b.scaleVersion != scaleVersion {
				return fmt.Errorf("%w: ext-image-copy output scale changed during capture", find.ErrUnverifiedCaptureGeometry)
			}
		}
		processErr := fn(pixels, int(si.width), int(si.height), int(stride))
		// Frame decoding and hashing can outlive a concurrent cancellation.
		// Never acknowledge or publish a result after its owning request ends.
		return errors.Join(processErr, captureCtx.Err())
	})
}

func (b *ExtCaptureBackend) prepareCaptureSession(ctx context.Context, wlctx wl.Ctx) error {
	if b.constraints.stopped {
		return fmt.Errorf("screen/ext: capture session stopped")
	}
	// Only the first frame is guaranteed without source damage. Independent
	// snapshots need that guarantee, while fixed streams wait for changes.
	if b.fixed == nil && b.frameRequested && b.sessProxy != nil {
		// Check for compositor stops before requesting retirement. wlroots
		// also sends stopped in response to the client's own destroy.
		if err := b.session.Display.RoundTripContext(ctx); err != nil {
			return fmt.Errorf("screen/ext: check capture session before retirement: %w", err)
		}
		if b.constraints.stopped {
			return fmt.Errorf("screen/ext: capture session stopped")
		}
		// ext_image_copy_capture_session_v1.destroy has opcode 1.
		if err := sendWaylandRequest(ctx, wlctx, b.sessProxy.ID(), 1, nil); err != nil {
			return fmt.Errorf("screen/ext: retire capture session: %w", err)
		}
		wl.Unregister(wlctx, b.sessProxy)
		b.sessProxy = nil
	}
	if b.sessProxy == nil {
		return b.createSession(ctx, wlctx)
	}
	return nil
}

func (b *ExtCaptureBackend) createSession(ctx context.Context, wlctx wl.Ctx) error {
	if b.mgrProxy == nil || b.sourceProxy == nil {
		return fmt.Errorf("screen/ext: backend is not initialised")
	}
	session := &wlRawProxy{dispatchFn: b.applyConstraints}
	wlctx.Register(session)
	if err := sendExtCreateSession(ctx, wlctx, b.mgrProxy.ID(), session.ID(), b.sourceProxy.ID()); err != nil {
		wl.Unregister(wlctx, session)
		return fmt.Errorf("screen/ext: create_session: %w", err)
	}
	b.sessProxy = session
	b.constraints = extSessionConstraints{}
	b.frameRequested = false
	return nil
}

func (b *ExtCaptureBackend) wholeDesktopOutput() (uint64, error) {
	var storage [4]wl.GlobalEvent
	outputs, revision := b.session.AppendGlobalsSnapshotWithRevision(storage[:0], "wl_output")
	if len(outputs) != 1 {
		return 0, fmt.Errorf("screen/ext: whole-desktop capture requires exactly one output: %w", capability.ErrUnsupported)
	}
	if outputs[0].Name != b.targetOutput {
		return 0, fmt.Errorf("screen/ext: selected output is no longer present: %w", capability.ErrUnsupported)
	}
	return revision, nil
}

func (b *ExtCaptureBackend) verifyWholeDesktopOutput(ctx context.Context, prior uint64) error {
	// Registry events ordered after frame.ready may still invalidate its
	// coverage. Synchronize before handing the pixels to the caller.
	if err := b.session.Display.RoundTripContext(ctx); err != nil {
		return fmt.Errorf("screen/ext: read desktop outputs: %w", err)
	}
	revision, err := b.wholeDesktopOutput()
	if err != nil {
		return err
	}
	if prior != revision {
		return fmt.Errorf("screen/ext: capture registry changed during whole-desktop capture: %w", capability.ErrUnsupported)
	}
	return nil
}

func (b *ExtCaptureBackend) releaseCaptureMapping() {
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

// beginCapture admits a capture and returns a context that Close can cancel.
// Admission is recorded before grabInternal takes mu, so Close cannot observe
// an operation as absent and then race with it acquiring the resource lock.
func (b *ExtCaptureBackend) beginCapture(ctx context.Context) (context.Context, func(), error) {
	if b == nil {
		return nil, nil, fmt.Errorf("screen/ext: backend is nil")
	}
	return b.operations.Begin(ctx, fmt.Errorf("screen/ext: backend is closed"))
}

// Close releases the ext-image-copy protocol resources.
func (b *ExtCaptureBackend) Close() error {
	if b == nil {
		return nil
	}
	return b.operations.Close(func() error {
		// Close runs this only after all admitted capture operations finish.
		b.cachedProxy = nil
		b.releaseCaptureMapping()
		if b.session != nil {
			return b.session.Close()
		}
		return nil
	})
}

func extCaptureAvailable(globals map[string]bool) (bool, string) {
	if globals == nil {
		return false, "no Wayland session"
	}
	if !globals["ext_image_copy_capture_manager_v1"] {
		return false, "ext_image_copy_capture_manager_v1 not advertised"
	}
	if !globals["ext_output_image_capture_source_manager_v1"] {
		return false, "ext_output_image_capture_source_manager_v1 not advertised"
	}
	return true, "ext_image_copy_capture_manager_v1 + ext_output_image_capture_source_manager_v1 advertised"
}

func sendExtCreateSource(cancel context.Context, ctx wl.Ctx, managerID, sourceID, targetID uint32) error {
	return sendWaylandRequest(cancel, ctx, managerID, 0, wlUint32Payload(sourceID, targetID))
}

func sendExtCreateSession(cancel context.Context, ctx wl.Ctx, managerID, sessionID, sourceID uint32) error {
	return sendWaylandRequest(cancel, ctx, managerID, 0, wlUint32Payload(sessionID, sourceID, 0))
}

// sendExtFrame creates and submits the frame in one ordered stream write.
func sendExtFrame(cancel context.Context, ctx wl.Ctx, sessionID, frameID, bufferID, width, height uint32) error {
	var buf [12 + 12 + 24 + 8]byte
	// session.create_frame(new_id)
	wl.PutUint32(buf[0:], sessionID)
	wl.PutUint32(buf[4:], 12<<16)
	wl.PutUint32(buf[8:], frameID)
	// frame.attach_buffer(buffer)
	wl.PutUint32(buf[12:], frameID)
	wl.PutUint32(buf[16:], 12<<16|1)
	wl.PutUint32(buf[20:], bufferID)
	// frame.damage_buffer(0, 0, width, height)
	wl.PutUint32(buf[24:], frameID)
	wl.PutUint32(buf[28:], 24<<16|2)
	wl.PutUint32(buf[40:], width)
	wl.PutUint32(buf[44:], height)
	// frame.capture()
	wl.PutUint32(buf[48:], frameID)
	wl.PutUint32(buf[52:], 8<<16|3)
	return ctx.WriteMsgContext(cancel, buf[:], nil)
}

func sendWaylandRequest(cancel context.Context, ctx wl.Ctx, senderID, opcode uint32, payload []byte) error {
	size := 8 + len(payload)
	buf := make([]byte, size)
	wl.PutUint32(buf[0:], senderID)
	wl.PutUint32(buf[4:], uint32(size)<<16|opcode)
	copy(buf[8:], payload)
	return ctx.WriteMsgContext(cancel, buf, nil)
}

func wlUint32Payload(values ...uint32) []byte {
	buf := make([]byte, 4*len(values))
	for i, value := range values {
		wl.PutUint32(buf[i*4:], value)
	}
	return buf
}
