package output

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

type waylandGeometry struct{ X, Y, W, H int32 }

// Keep signed wire dimensions on the live proxy. Only a public snapshot
// needs the backend label and a reason for an unavailable mode.
type waylandInfo struct {
	Name, Make, Model, Description           string
	Geometry                                 waylandGeometry
	ResolutionW, ResolutionH, RefreshMilliHz int32
	PhysicalW, PhysicalH                     int32
	Scale, ScaleNumerator, ScaleDenominator  int32
	SwapsAxes, Available                     bool
}

func (w *waylandInfo) snapshot() Info {
	i := Info{
		Name: w.Name, Backend: "wayland", Geometry: Geometry{X: int(w.Geometry.X), Y: int(w.Geometry.Y), W: int(w.Geometry.W), H: int(w.Geometry.H)},
		ResolutionW: int(w.ResolutionW), ResolutionH: int(w.ResolutionH), RefreshMilliHz: int(w.RefreshMilliHz),
		SwapsAxes: w.SwapsAxes, Scale: int(w.Scale), ScaleNumerator: int(w.ScaleNumerator), ScaleDenominator: int(w.ScaleDenominator),
		PhysicalW: int(w.PhysicalW), PhysicalH: int(w.PhysicalH),
		Make: w.Make, Model: w.Model, Description: w.Description, Available: w.Available,
	}
	if !w.Available {
		i.Reason = "no current mode reported"
	}
	return i
}

func (w *waylandInfo) ScreenPixelSize() (int, int) {
	if w.SwapsAxes {
		return int(w.ResolutionH), int(w.ResolutionW)
	}
	return int(w.ResolutionW), int(w.ResolutionH)
}

type waylandOutput struct {
	info            waylandInfo
	revision        uint64
	wireID, xdgID   uint32
	mu              sync.Mutex
	globalID        uint32
	logicalGeometry uint8
	scaleInferred   bool
	normalTransform bool
	version         uint8
}

const (
	logicalPosition = 1 << iota
	logicalSize
	completeLogicalGeometry = logicalPosition | logicalSize
)

// WaylandLister lists outputs through the wl_output protocol.
type WaylandLister struct {
	session          *wl.Session
	ownsSocket       bool
	outputs          []*waylandOutput
	xdgManager       *wl.RawProxy
	topologyMu       sync.Mutex
	topologyRevision uint64
	topologyKnown    bool
	outputsMu        sync.RWMutex
	closed           atomic.Bool
	stopCtx          context.Context //nolint:containedctx // lister owns this lifecycle context.
	stopCancel       context.CancelFunc
	closeOnce        sync.Once
	closeErr         error
}

var inventoryFilter = wl.RegistryFilter{Interfaces: []string{"wl_output", "zxdg_output_manager_v1"}}

// NewWaylandLister connects to the Wayland socket and discovers outputs.
func NewWaylandLister(sock string) (*WaylandLister, error) {
	return NewWaylandListerContext(context.Background(), sock)
}

// NewWaylandListerContext connects to the Wayland socket and discovers
// outputs while honoring ctx during connection and protocol initialization.
func NewWaylandListerContext(ctx context.Context, sock string) (*WaylandLister, error) {
	return newWaylandListerContext(ctx, sock, false)
}

//nolint:gocyclo // Registry discovery and output binding share one Wayland session and failure cleanup boundary.
func newWaylandListerContext(ctx context.Context, sock string, oneShot bool) (*WaylandLister, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sock == "" {
		return nil, fmt.Errorf("output/wayland: WAYLAND_DISPLAY not set")
	}
	open := wl.NewSessionContext
	if oneShot {
		open = inventoryFilter.OpenContext
	}
	s, err := open(ctx, sock)
	if err != nil {
		return nil, fmt.Errorf("output/wayland: connect: %w", err)
	}
	return initWaylandLister(ctx, s, oneShot)
}

//nolint:gocyclo // Binding and initial synchronization share one checked protocol transaction.
func initWaylandLister(ctx context.Context, s *wl.Session, oneShot bool) (*WaylandLister, error) {
	l := &WaylandLister{session: s, ownsSocket: oneShot}
	if !oneShot || !s.OwnsConnection() {
		l.stopCtx, l.stopCancel = context.WithCancel(context.Background())
	}

	exclusive := oneShot && s.OwnsConnection() && contextutil.OutputListStartup(ctx)
	bind := func() error {
		var registry [16]wl.GlobalEvent
		globals, revision := s.AppendGlobalsSnapshotWithRevision(registry[:0], "wl_output", "zxdg_output_manager_v1")
		count, hasManager := outputBindingCounts(globals)
		if count > 0 {
			// Reserve one proxy per head, the initial sync, and, when
			// advertised, the manager and one xdg-output per head.
			objects := count + 1
			if hasManager {
				objects *= 2
			}
			if !exclusive {
				objects = 2*len(globals) + 2
			}
			s.Ctx.ReserveClientObjects(objects)
			l.outputs = make([]*waylandOutput, 0, count)
		}
		// One wl_output bind plus an optional xdg-output per head, and the manager.
		var storage [len(registry)*(outputBindSize+xdgRequestSize) + managerBindSize]byte
		var overflow *[]byte
		requests := storage[:0]
		if count > len(registry) {
			overflow = largeOutputBindings(count, hasManager)
			requests = *overflow
		}
		requests, err := l.bindInitialOutputs(ctx, globals, globals, requests)
		if err != nil {
			l.discardUnsentInitialBindings()
			return err
		}
		if exclusive {
			err = s.WriteUnpublished(ctx, requests)
		} else {
			err = s.Ctx.WriteMsgContext(ctx, requests, nil)
		}
		if err != nil {
			l.discardUnsentInitialBindings()
			return err
		}
		if overflow != nil && cap(*overflow) <= 4096 {
			idleOutputBindings.CompareAndSwap(nil, overflow)
		}
		l.topologyRevision, l.topologyKnown = revision, true
		if oneShot {
			// List synchronizes these bindings before returning output data.
			return nil
		}
		// The registry binds precede the xdg-output requests on this socket.
		// One sync receives both sets of initial events before returning.
		return s.Display.RoundTripContext(ctx)
	}
	var initErr error
	if exclusive {
		initErr = bind()
	} else {
		initErr = wl.WithOperationContext(ctx, s.Ctx, bind)
	}
	if initErr != nil {
		return nil, fmt.Errorf("output/wayland: initialize: %w", errors.Join(initErr, l.close(ctx)))
	}
	return l, nil
}

func (l *WaylandLister) discardUnsentInitialBindings() {
	// The lister is still private and a partial stream write closes its
	// transport. Drop registrations without sending destructors for them.
	for _, out := range l.outputs {
		unregisterOutputProxies(l.session.Ctx, out)
	}
	l.outputs = nil
	if l.xdgManager != nil {
		wl.Unregister(l.session.Ctx, l.xdgManager)
		l.xdgManager = nil
	}
}

// A larger inventory can reuse one heap buffer after its synchronous write.
// It contains only protocol names and IDs and always has zero length.
var idleOutputBindings atomic.Pointer[[]byte]

const (
	outputBindSize  = 24 + (len("wl_output")+4)&^3
	managerBindSize = 24 + (len("zxdg_output_manager_v1")+4)&^3
	xdgRequestSize  = 16
)

func outputBindingCounts(globals []wl.GlobalEvent) (int, bool) {
	var count int
	var hasManager bool
	for _, ev := range globals {
		if validOutputGlobal(ev) {
			count++
		}
		hasManager = hasManager || ev.Interface == "zxdg_output_manager_v1"
	}
	return count, hasManager
}

func largeOutputBindings(count int, hasManager bool) *[]byte {
	size := count * outputBindSize
	if hasManager && count != 0 {
		size += managerBindSize + count*xdgRequestSize
	}
	buffer := idleOutputBindings.Swap(nil)
	if buffer == nil {
		buffer = new([]byte)
	}
	if cap(*buffer) < size {
		*buffer = make([]byte, 0, size)
	}
	return buffer
}

func (l *WaylandLister) bindInitialOutputs(ctx context.Context, globals, uniqueOutputs []wl.GlobalEvent, batch []byte) ([]byte, error) {
	if batch == nil {
		batch = []byte{}
	}
	var err error
	for _, ev := range uniqueOutputs {
		if !validOutputGlobal(ev) {
			continue
		}
		out := newWaylandOutput(ev)
		if batch, err = l.bindOutputRequest(ctx, out, batch); err != nil {
			return nil, err
		}
		l.outputs = append(l.outputs, out)
	}
	if len(l.outputs) == 0 {
		return nil, capability.Unsupported("output", "wayland", "no wl_output globals advertised")
	}
	for _, ev := range globals {
		if ev.Interface != "zxdg_output_manager_v1" {
			continue
		}
		manager := &wl.RawProxy{}
		l.session.Ctx.Register(manager)
		if batch, err = l.bindGlobal(ctx, ev.Name, ev.Interface, min(ev.Version, 3), manager.ID(), batch); err != nil {
			wl.Unregister(l.session.Ctx, manager)
			return nil, fmt.Errorf("output/wayland: bind xdg-output manager: %w", err)
		}
		l.xdgManager = manager
		for _, out := range l.outputs {
			if batch, err = l.bindXDGOutputRequest(ctx, out, batch); err != nil {
				return nil, err
			}
		}
		break
	}
	return batch, nil
}

func newWaylandOutput(ev wl.GlobalEvent) *waylandOutput {
	return &waylandOutput{
		globalID: ev.Name,
		version:  uint8(min(ev.Version, 4)),
		info: waylandInfo{
			Scale:            1,
			ScaleNumerator:   1,
			ScaleDenominator: 1,
		},
	}
}

func (l *WaylandLister) bindOutputRequest(ctx context.Context, out *waylandOutput, batch []byte) ([]byte, error) {
	l.session.Ctx.Register(out)
	requests, err := l.bindGlobal(ctx, out.globalID, "wl_output", uint32(out.version), out.ID(), batch)
	if err != nil {
		wl.Unregister(l.session.Ctx, out)
		out.wireID = 0
		return batch, fmt.Errorf("output/wayland: bind wl_output: %w", err)
	}
	return requests, nil
}

// A nil batch means send immediately. Otherwise return the extended batch.
func (l *WaylandLister) bindGlobal(ctx context.Context, name uint32, iface string, version, id uint32, batch []byte) ([]byte, error) {
	if batch == nil {
		return nil, l.session.Registry.BindContext(ctx, name, iface, version, id)
	}
	return l.session.Registry.AppendBindRequest(batch, name, iface, version, id)
}

func (l *WaylandLister) bindXDGOutput(ctx context.Context, out *waylandOutput) error {
	_, err := l.bindXDGOutputRequest(ctx, out, nil)
	return err
}

func (l *WaylandLister) bindXDGOutputRequest(ctx context.Context, out *waylandOutput, batch []byte) ([]byte, error) {
	if l.xdgManager == nil || out == nil || out.wireID == 0 {
		return batch, nil
	}
	proxy := (*xdgOutput)(out)
	l.session.Ctx.Register(proxy)
	buf := make([]byte, 0, 16)
	buf = appendUint32(buf, l.xdgManager.ID())
	buf = appendUint32(buf, 16<<16|1) // zxdg_output_manager_v1.get_xdg_output
	buf = appendUint32(buf, proxy.ID())
	buf = appendUint32(buf, out.wireID)
	if batch != nil {
		batch = append(batch, buf...)
	} else if err := l.session.Ctx.WriteMsgContext(ctx, buf, nil); err != nil {
		wl.Unregister(l.session.Ctx, proxy)
		out.xdgID = 0
		return batch, fmt.Errorf("output/wayland: bind xdg output: %w", err)
	}
	return batch, nil
}

func appendUint32(buf []byte, value uint32) []byte {
	var data [4]byte
	wl.PutUint32(data[:], value)
	return append(buf, data[:]...)
}

// Both protocol objects live as long as the output. Register distinct
// views of the same state so each has its own ID and event decoder.
// Neither decoder sends requests or needs to retain the connection.
type xdgOutput waylandOutput

func (o *waylandOutput) ID() uint32      { return o.wireID }
func (o *waylandOutput) SetID(id uint32) { o.wireID = id }
func (*waylandOutput) SetCtx(wl.Ctx)     {}
func (x *xdgOutput) ID() uint32          { return x.xdgID }
func (x *xdgOutput) SetID(id uint32)     { x.xdgID = id }
func (*xdgOutput) SetCtx(wl.Ctx)         {}

func (o *waylandOutput) Dispatch(opcode uint32, _ int, data []byte) { //nolint:gocyclo
	o.mu.Lock()
	defer o.mu.Unlock()
	o.revision++

	switch opcode {
	case 0: // geometry
		if len(data) < 20 {
			return
		}
		if o.logicalGeometry&logicalPosition == 0 {
			o.info.Geometry.X = int32(wl.Uint32(data[0:4]))
			o.info.Geometry.Y = int32(wl.Uint32(data[4:8]))
		}
		// Negative physical dimensions are explicitly unspecified by the
		// protocol. Our public API represents unknown measurements as
		// zero, not as an impossible negative panel size.
		o.info.PhysicalW = max(0, int32(wl.Uint32(data[8:12])))
		o.info.PhysicalH = max(0, int32(wl.Uint32(data[12:16])))
		if make, model, next, ok := readWlStrings(data, 20); ok {
			o.info.Make = make
			o.info.Model = model
			if len(data)-next >= 4 {
				// Quarter turns (including flipped variants) exchange the mode axes.
				transform := wl.Uint32(data[next:])
				if transform <= 7 {
					o.normalTransform = transform == 0
					swapsAxes := transform%2 != 0
					if o.info.SwapsAxes != swapsAxes {
						o.invalidateInferredScaleLocked()
					}
					o.info.SwapsAxes = swapsAxes
					o.recomputeGeometryLocked()
				}
			}
		}
	case 1: // mode: flags, width, height, refresh
		// wl_output.mode width and height are signed protocol int32s.
		// Reject bogus zero/negative values before they replace the last
		// confirmed physical resolution or propagate into capture bounds.
		if mode, ok := wl.DecodeOutputMode(data); ok && mode.Flags&wl.OutputModeCurrent != 0 && int32(mode.Width) > 0 && int32(mode.Height) > 0 {
			width, height := int32(mode.Width), int32(mode.Height)
			if o.info.ResolutionW != width || o.info.ResolutionH != height {
				o.invalidateInferredScaleLocked()
			}
			o.info.ResolutionW = width
			o.info.ResolutionH = height
			o.info.RefreshMilliHz = max(0, int32(mode.Refresh))
			o.info.Available = true
			o.recomputeGeometryLocked()
		}
	case 3: // scale
		if len(data) >= 4 {
			// wl_output.scale is a signed 32-bit integer. Treat a
			// negative value as invalid rather than a huge scale that
			// collapses logical geometry to 1x1. Keep the last
			// confirmed scale when an event is malformed.
			scale := int32(wl.Uint32(data[0:4]))
			if scale <= 0 {
				return
			}
			o.scaleInferred = false
			o.info.Scale = scale
			o.info.ScaleNumerator = scale
			o.info.ScaleDenominator = 1
			o.recomputeGeometryLocked()
		}
	case 4: // name
		if name, _, ok := readWlStringReusing(data, 0, cmp.Or(o.info.Name, o.info.Description)); ok && name != "" {
			o.info.Name = name
		}
	case 5: // description
		if desc, _, ok := readWlStringReusing(data, 0, cmp.Or(o.info.Description, o.info.Name)); ok {
			o.info.Description = desc
		}
	}
}

func (x *xdgOutput) Dispatch(opcode uint32, _ int, data []byte) {
	o := (*waylandOutput)(x)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.revision++

	switch opcode {
	case 0: // logical_position
		if len(data) < 8 {
			return
		}
		o.info.Geometry.X = int32(wl.Uint32(data[0:4]))
		o.info.Geometry.Y = int32(wl.Uint32(data[4:8]))
		o.logicalGeometry |= logicalPosition
	case 1: // logical_size
		if len(data) < 8 {
			return
		}
		w := int32(wl.Uint32(data[0:4]))
		h := int32(wl.Uint32(data[4:8]))
		if w <= 0 || h <= 0 {
			return
		}
		o.info.Geometry.W = w
		o.info.Geometry.H = h
		o.logicalGeometry |= logicalSize
		o.recomputeGeometryLocked()
	case 3: // name
		if name, _, ok := readWlStringReusing(data, 0, cmp.Or(o.info.Name, o.info.Description)); ok && name != "" {
			o.info.Name = name
		}
	case 4: // description
		if desc, _, ok := readWlStringReusing(data, 0, cmp.Or(o.info.Description, o.info.Name)); ok {
			o.info.Description = desc
		}
	}
}

func (o *waylandOutput) recomputeGeometryLocked() {
	if o.logicalGeometry&logicalSize != 0 {
		o.updateLogicalScaleLocked()
		return
	}
	if o.info.ResolutionW == 0 || o.info.ResolutionH == 0 {
		return
	}
	scale := maxInt(1, int(o.info.Scale))
	w, h := o.info.ScreenPixelSize()
	o.info.Geometry.W = int32(ceilDiv(w, scale))
	o.info.Geometry.H = int32(ceilDiv(h, scale))
}

// Each reduced component is bounded by its positive int32 input. Keep
// the aspect-ratio products wide even for the largest wire dimensions.
func (o *waylandOutput) updateLogicalScaleLocked() {
	width, height := int(o.info.Geometry.W), int(o.info.Geometry.H)
	if o.logicalGeometry&logicalSize == 0 || width <= 0 || height <= 0 || o.info.ResolutionW <= 0 || o.info.ResolutionH <= 0 {
		return
	}
	physicalW, physicalH := o.info.ScreenPixelSize()
	if uint64(physicalW)*uint64(height) != uint64(physicalH)*uint64(width) {
		return
	}
	o.scaleInferred = true
	if physicalW%width != 0 || physicalH%height != 0 {
		numerator, denominator := reducedRatio(physicalW, width)
		o.info.Scale = 0
		o.info.ScaleNumerator = int32(numerator)
		o.info.ScaleDenominator = int32(denominator)
		return
	}
	scale := int32(physicalW / width)
	o.info.Scale = scale
	o.info.ScaleNumerator = scale
	o.info.ScaleDenominator = 1
}

func (o *waylandOutput) invalidateInferredScaleLocked() {
	if o.scaleInferred {
		o.scaleInferred = false
		o.info.Scale = 0
		o.info.ScaleNumerator = 0
		o.info.ScaleDenominator = 0
	}
}

func ceilDiv(value, divisor int) int {
	if value <= 0 || divisor <= 0 {
		return 0
	}
	return (value-1)/divisor + 1
}

func reducedRatio(numerator, denominator int) (int, int) {
	if numerator <= 0 || denominator <= 0 {
		return 0, 0
	}
	divisor := gcd(numerator, denominator)
	return numerator / divisor, denominator / divisor
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func outputGlobals(globals []wl.GlobalEvent) []wl.GlobalEvent {
	return appendOutputGlobals(nil, globals)
}

func validOutputGlobal(ev wl.GlobalEvent) bool {
	// A registry global ID and interface version must both be nonzero.
	return ev.Interface == "wl_output" && ev.Name != 0 && ev.Version != 0
}

func appendOutputGlobals(dst, globals []wl.GlobalEvent) []wl.GlobalEvent {
	seen := make(map[uint32]struct{})
	for _, ev := range globals {
		if !validOutputGlobal(ev) {
			continue
		}
		// A registry global names one output. Duplicate announcements must not
		// bind multiple proxies or expose duplicate screens to callers.
		if _, duplicate := seen[ev.Name]; duplicate {
			continue
		}
		seen[ev.Name] = struct{}{}
		dst = append(dst, ev)
	}
	return dst
}

func readWlStrings(data []byte, off int) (first, second string, end int, ok bool) {
	a, next, ok := readWlString(data, off)
	if !ok {
		return "", "", off, false
	}
	b, end, ok := readWlStringReusing(data, next, a)
	if !ok {
		return a, "", next, false
	}
	return a, b, end, true
}

func readWlString(data []byte, off int) (string, int, bool) {
	return readWlStringReusing(data, off, "")
}

// previous, when set, is an already validated string from this output.
func readWlStringReusing(data []byte, off int, previous string) (string, int, bool) {
	if off < 0 || off > len(data)-4 {
		return "", off, false
	}
	n := int(wl.Uint32(data[off : off+4]))
	off += 4
	remaining := len(data) - off
	if n <= 0 || n > remaining {
		return "", off, false
	}
	end := off + n - 1
	if data[end] != 0 {
		return "", off, false
	}
	extra := (4 - n%4) % 4
	if extra > remaining-n {
		return "", off, false
	}
	raw := data[off:end]
	if previous == string(raw) {
		return previous, off + n + extra, true
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return "", off, false
	}
	return string(raw), off + n + extra, true
}

// List returns the outputs discovered from the Wayland compositor.
func (l *WaylandLister) List(ctx context.Context) ([]Info, error) {
	var outputs []Info
	if err := l.withCurrentOutputs(ctx, func() {
		var buffer *contextutil.OutputRows[Info]
		if l.ownsSocket {
			buffer = contextutil.OutputListBuffer[Info](ctx)
		}
		outputs = l.snapshotOutputs(buffer)
	}); err != nil {
		return nil, err
	}
	return outputs, nil
}

func (l *WaylandLister) syncOutputs(ctx context.Context) error {
	// A standalone list or serial output script owns the connection
	// and aborts on the first error. Each inventory still has its own fence.
	if l.ownsSocket && l.session.OwnsConnection() && contextutil.OutputListStartup(ctx) {
		return l.session.RoundTripUnpublished(ctx, nil, nil)
	}
	return l.session.SyncContext(ctx)
}

// withCurrentOutputs fences pending events and checks lifecycle cancellation
// around the caller's snapshot of the synchronized state.
//
//nolint:gocyclo,contextcheck // This protocol boundary checks distinct errors; only a background/TODO caller can use the lister lifetime directly.
func (l *WaylandLister) withCurrentOutputs(ctx context.Context, snapshot func()) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("output/wayland: list canceled: %w", err)
	}
	if l == nil || l.session == nil {
		return capability.Unsupported("output", "wayland", "not available")
	}
	if l.closed.Load() {
		return fmt.Errorf("output/wayland: lister is closed: %w", net.ErrClosed)
	}
	if l.stopCtx != nil {
		// An already-stopped lifecycle must reject its old snapshot before
		// scheduling an asynchronous cancellation callback. AfterFunc does
		// not guarantee its callback has run when the next check executes.
		if err := l.stopCtx.Err(); err != nil {
			return fmt.Errorf("output/wayland: list canceled: %w", err)
		}
		// A caller without a deadline, values, or cancellation can use the
		// lister lifetime directly. Close still interrupts a blocked sync.
		if ctx == context.Background() || ctx == context.TODO() {
			ctx = l.stopCtx
		} else {
			operationCtx, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(l.stopCtx, cancel) //nolint:contextcheck // derived context is canceled by lister lifecycle.
			defer func() {
				stop()
				cancel()
			}()
			ctx = operationCtx
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("output/wayland: list canceled: %w", err)
		}
	}
	if err := l.syncOutputs(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("output/wayland: list canceled: %w", err)
	}
	if err := l.reconcileTopology(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("output/wayland: list canceled: %w", err)
	}
	if l.closed.Load() {
		return fmt.Errorf("output/wayland: lister is closed: %w", net.ErrClosed)
	}
	snapshot()
	if l.stopCtx != nil {
		if err := l.stopCtx.Err(); err != nil {
			return fmt.Errorf("output/wayland: list canceled: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("output/wayland: list canceled: %w", err)
	}
	if l.closed.Load() {
		return fmt.Errorf("output/wayland: lister is closed: %w", net.ErrClosed)
	}
	return nil
}

func (l *WaylandLister) reconcileTopology(ctx context.Context) error {
	l.topologyMu.Lock()
	defer l.topologyMu.Unlock()
	if l.closed.Load() {
		return fmt.Errorf("output/wayland: lister is closed: %w", net.ErrClosed)
	}
	if l.session.Ctx == nil || l.session.Registry == nil || l.session.Display == nil {
		// Hand-built listers used by unit tests may only provide the output
		// collection. There is no live registry to reconcile in that case.
		return nil
	}
	if l.topologyKnown && l.session.GlobalsRevision() == l.topologyRevision {
		return nil
	}
	var registry [16]wl.GlobalEvent
	globals, revision := l.session.AppendGlobalsSnapshotWithRevision(registry[:0], "wl_output")
	globals = slices.DeleteFunc(globals, func(ev wl.GlobalEvent) bool { return !validOutputGlobal(ev) })
	if l.matchesOutputTopology(globals) {
		l.topologyRevision, l.topologyKnown = revision, true
		return nil
	}
	var incoming, departing [8]*waylandOutput
	retained, added, removed := l.topologyChanges(globals, incoming[:0], departing[:0])
	if len(added) == 0 && len(removed) == 0 {
		l.topologyRevision, l.topologyKnown = revision, true
		return nil
	}
	err := wl.WithOperationContext(ctx, l.session.Ctx, func() error {
		// Keep removed proxies owned until the serialized operation is
		// admitted. Cancellation before this point leaves them for the retry.
		l.retainOutputs(retained)
		errs := l.releaseRemovedOutputs(ctx, removed)
		errs = append(errs, l.bindAddedOutputs(ctx, added)...)
		if len(added) > 0 {
			if err := l.session.Display.RoundTripContext(ctx); err != nil {
				errs = append(errs, fmt.Errorf("output/wayland: synchronize new output: %w", err))
			}
		}
		return errors.Join(errs...)
	})
	if err == nil {
		l.topologyRevision, l.topologyKnown = revision, true
	}
	return err
}

// Existing snapshots may keep reading the published slice after dropping
// outputsMu. Appending bindings only adds entries, but removal must build
// a new slice. Reserve space for the new bindings in the same revision.
func (l *WaylandLister) retainOutputs(retained []*waylandOutput) {
	l.outputsMu.Lock()
	defer l.outputsMu.Unlock()
	l.outputs = retained
}

func (l *WaylandLister) matchesOutputTopology(globals []wl.GlobalEvent) bool {
	l.outputsMu.RLock()
	defer l.outputsMu.RUnlock()
	if len(globals) != len(l.outputs) {
		return false
	}
	for i, out := range l.outputs {
		if out == nil || out.globalID != globals[i].Name {
			return false
		}
	}
	return true
}

// The session supplies a private snapshot ordered by registry name. Mark
// existing bindings in that scratch space, preserving the order and identity
// of the published proxies even when a new ID sorts ahead of an old one.
func (l *WaylandLister) topologyChanges(globals []wl.GlobalEvent, added, removed []*waylandOutput) ([]*waylandOutput, []*waylandOutput, []*waylandOutput) {
	globals = slices.CompactFunc(globals, func(a, b wl.GlobalEvent) bool { return a.Name == b.Name })
	retained := make([]*waylandOutput, 0, len(globals))
	l.outputsMu.RLock()
	defer l.outputsMu.RUnlock()
	for _, out := range l.outputs {
		if out == nil {
			continue
		}
		i, ok := slices.BinarySearchFunc(globals, out.globalID, func(ev wl.GlobalEvent, id uint32) int { return cmp.Compare(ev.Name, id) })
		if ok {
			retained = append(retained, out)
			globals[i].Version = 0
		} else {
			removed = append(removed, out)
		}
	}
	for _, ev := range globals {
		if ev.Version != 0 {
			added = append(added, newWaylandOutput(ev))
		}
	}
	return retained, added, removed
}

func (l *WaylandLister) bindAddedOutputs(ctx context.Context, added []*waylandOutput) []error {
	if len(added) > 1 {
		return l.bindAddedOutputBatch(ctx, added)
	}
	return l.bindAddedOutputsWith(ctx, added, l.bindXDGOutput)
}

func (l *WaylandLister) bindAddedOutputBatch(ctx context.Context, added []*waylandOutput) []error {
	var storage [384]byte
	var ready [8]*waylandOutput
	requests := storage[:0]
	bound := ready[:0]
	var errs []error
	for _, out := range added {
		start := len(requests)
		var err error
		if requests, err = l.bindOutputRequest(ctx, out, requests); err != nil {
			errs = append(errs, err)
			continue
		}
		if requests, err = l.bindXDGOutputRequest(ctx, out, requests); err != nil {
			requests = requests[:start]
			unregisterOutputProxies(l.session.Ctx, out)
			errs = append(errs, err)
			continue
		}
		bound = append(bound, out)
	}
	if len(bound) == 0 {
		return errs
	}
	// The transport closes on a partial write. A failed batch therefore
	// leaves no live binding to publish or destroy separately.
	if err := l.session.Ctx.WriteMsgContext(ctx, requests, nil); err != nil {
		for _, out := range bound {
			unregisterOutputProxies(l.session.Ctx, out)
		}
		return append(errs, err)
	}
	l.outputsMu.Lock()
	l.outputs = append(l.outputs, bound...)
	l.outputsMu.Unlock()
	return errs
}

func (l *WaylandLister) bindAddedOutputsWith(ctx context.Context, added []*waylandOutput, bindXDGOutput func(context.Context, *waylandOutput) error) []error {
	var errs []error
	for _, out := range added {
		if _, err := l.bindOutputRequest(ctx, out, nil); err != nil {
			errs = append(errs, err)
			continue
		}
		if l.xdgManager != nil {
			if err := bindXDGOutput(ctx, out); err != nil {
				errs = append(errs, err)
				// The wl_output bind already reached the compositor. Keep its
				// destructor independent of the canceled enrichment request so the
				// compositor does not retain an untracked output object.
				cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(contextutil.Default(ctx)), time.Second)
				cleanupErr := l.releaseOutput(cleanupCtx, out)
				cancelCleanup()
				if cleanupErr != nil && !errors.Is(cleanupErr, net.ErrClosed) {
					errs = append(errs, cleanupErr)
				}
				continue
			}
		}
		l.outputsMu.Lock()
		l.outputs = append(l.outputs, out)
		l.outputsMu.Unlock()
	}
	return errs
}

func (l *WaylandLister) releaseRemovedOutputs(ctx context.Context, removed []*waylandOutput) []error {
	if len(removed) == 0 {
		return nil
	}
	// Retirement already removed these objects from the lister. Finish
	// their destructors independently of the caller's canceled List.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if l.session != nil && l.session.Ctx != nil && len(removed) > 1 {
		if err := releaseWaylandOutputBatch(cleanupCtx, l.session.Ctx, removed, nil); err != nil {
			return []error{err}
		}
		return nil
	}
	var errs []error
	for _, out := range removed {
		if err := l.releaseOutput(cleanupCtx, out); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errs
}

func releaseWaylandOutputBatch(ctx context.Context, connection *wl.Context, removed []*waylandOutput, manager *wl.RawProxy) error {
	var storage [128]byte
	requests := storage[:0]
	for _, out := range removed {
		if out == nil {
			continue
		}
		requests = appendWaylandDestructor(requests, out.xdgID)
		if out.version >= 3 {
			requests = appendWaylandDestructor(requests, out.wireID)
		}
	}
	if manager != nil {
		requests = appendWaylandDestructor(requests, manager.ID())
	}
	var err error
	if len(requests) != 0 {
		err = connection.WriteMsgContext(ctx, requests, nil)
	}
	for _, out := range removed {
		unregisterOutputProxies(connection, out)
	}
	if manager != nil {
		wl.Unregister(connection, manager)
	}
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (l *WaylandLister) releaseOutput(ctx context.Context, out *waylandOutput) error {
	if out == nil || l.session == nil || l.session.Ctx == nil {
		return nil
	}
	defer unregisterOutputProxies(l.session.Ctx, out)
	var err error
	if out.xdgID != 0 {
		if releaseErr := sendWaylandDestructor(ctx, l.session.Ctx, out.xdgID); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}
	if out.wireID != 0 {
		if out.version >= 3 {
			if releaseErr := sendWaylandDestructor(ctx, l.session.Ctx, out.wireID); releaseErr != nil {
				err = errors.Join(err, releaseErr)
			}
		}
	}
	return err
}

func unregisterOutputProxies(connection wl.Ctx, out *waylandOutput) {
	if out == nil {
		return
	}
	if out.xdgID != 0 {
		wl.Unregister(connection, (*xdgOutput)(out))
	}
	if out.wireID != 0 {
		wl.Unregister(connection, out)
	}
}

func sendWaylandDestructor(ctx context.Context, connection wl.Ctx, id uint32) error {
	if id == 0 {
		return nil
	}
	var storage [8]byte
	buf := appendWaylandDestructor(storage[:0], id)
	return connection.WriteMsgContext(ctx, buf, nil)
}

func appendWaylandDestructor(requests []byte, id uint32) []byte {
	if id == 0 {
		return requests
	}
	requests = appendUint32(requests, id)
	return appendUint32(requests, 8<<16) // destructor request opcode 0
}

func (l *WaylandLister) snapshotOutputs(buffer *contextutil.OutputRows[Info]) []Info {
	l.outputsMu.RLock()
	outputs := l.outputs
	l.outputsMu.RUnlock()

	// Published pointers are immutable. Most registries already give us
	// global ID order, the lock order for copying live metadata.
	var inline [16]*waylandOutput
	for i, out := range outputs {
		if out == nil || (i > 0 && outputs[i-1].globalID > out.globalID) {
			outputs = append(inline[:0], outputs...)
			outputs = slices.DeleteFunc(outputs, func(out *waylandOutput) bool { return out == nil })
			slices.SortFunc(outputs, func(a, b *waylandOutput) int {
				return cmp.Compare(a.globalID, b.globalID)
			})
			break
		}
	}
	var infos []Info
	same := buffer != nil && len(buffer.Rows) == len(outputs) && buffer.Rows != nil
	switch {
	case same:
		infos = buffer.Rows
	case buffer != nil:
		infos = inventoryRows(&buffer.Rows, len(outputs))
	default:
		infos = make([]Info, len(outputs))
	}
	for _, output := range outputs {
		output.mu.Lock()
	}
	for i, output := range outputs {
		info := output.info.snapshot()
		if same && infos[i] == info {
			continue
		}
		same = false
		infos[i] = info
	}
	for i := len(outputs) - 1; i >= 0; i-- {
		outputs[i].mu.Unlock()
	}
	fillOutputNames(outputs, infos)
	if buffer != nil {
		buffer.Unchanged = same
	}
	return infos
}

func fillOutputNames(outputs []*waylandOutput, infos []Info) {
	for i, output := range outputs {
		if infos[i].Name == "" {
			name := fmt.Sprintf("wl-output-%d", output.globalID)
			infos[i].Name = name
			output.mu.Lock()
			if output.info.Name == "" {
				output.info.Name = name
			}
			output.mu.Unlock()
		}
	}
}

// Close releases the Wayland connection.
func (l *WaylandLister) Close() error {
	return l.close(context.Background())
}

func (l *WaylandLister) close(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.closeOnce.Do(func() {
		l.closed.Store(true)
		if l.stopCancel != nil {
			l.stopCancel()
		}

		if l.session == nil || l.session.Ctx == nil {
			return
		}

		private := l.ownsSocket && l.session.OwnsConnection()
		if private {
			// Closing the dedicated transport interrupts any in-flight List,
			// including reconciliation that currently holds topologyMu.
			l.closeErr = l.session.Close()
		}

		// Serialize collection changes with List, then release every protocol
		// object owned by this lister before releasing its session reference.
		l.topologyMu.Lock()
		l.outputsMu.Lock()
		outputs := l.outputs
		l.outputs = nil
		manager := l.xdgManager
		l.xdgManager = nil
		l.outputsMu.Unlock()
		l.topologyMu.Unlock()

		if private {
			return
		}
		if !l.ownsSocket {
			l.closeErr = l.releaseBindings(ctx, outputs, manager)
		}
		l.closeErr = errors.Join(l.closeErr, l.session.Close())
	})
	return l.closeErr
}

func (l *WaylandLister) releaseBindings(ctx context.Context, outputs []*waylandOutput, manager *wl.RawProxy) error {
	if len(outputs) == 0 && manager == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	admitted := false
	err := wl.WithOperationContext(cleanupCtx, l.session.Ctx, func() error {
		admitted = true
		var errs []error
		for _, out := range outputs {
			if err := l.releaseOutput(cleanupCtx, out); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, err)
			}
		}
		if manager != nil {
			if err := sendWaylandDestructor(cleanupCtx, l.session.Ctx, manager.ID()); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, err)
			}
			wl.Unregister(l.session.Ctx, manager)
		}
		return errors.Join(errs...)
	})
	if !admitted {
		// A sibling may still own the connection. Drop this lister's
		// local proxies even when their wire destructors could not run.
		for _, out := range outputs {
			unregisterOutputProxies(l.session.Ctx, out)
		}
		if manager != nil {
			wl.Unregister(l.session.Ctx, manager)
		}
	}
	return err
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
