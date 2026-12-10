package output

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

type waylandOutput struct {
	globalID       uint32
	version        uint32
	proxy          *wl.RawProxy
	xdgProxy       *wl.RawProxy
	baseX          int
	baseY          int
	logicalX       int
	logicalY       int
	logicalW       int
	logicalH       int
	hasLogicalPos  bool
	hasLogicalSize bool
	scaleInferred  bool
	mu             sync.RWMutex
	info           Info
	revision       uint64
	transform      uint32
	hasTransform   bool
}

// WaylandLister lists outputs through the wl_output protocol.
type WaylandLister struct {
	session    *wl.Session
	ownsSocket bool
	outputs    []*waylandOutput
	xdgManager *wl.RawProxy
	topologyMu sync.Mutex
	outputsMu  sync.RWMutex
	closed     atomic.Bool
	stopCtx    context.Context //nolint:containedctx // lister owns this lifecycle context.
	stopCancel context.CancelFunc
	closeOnce  sync.Once
	closeErr   error
}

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
		open = func(ctx context.Context, sock string) (*wl.Session, error) {
			return wl.NewOwnedFilteredSessionContext(ctx, sock, func(iface string) bool {
				return iface == "wl_output" || iface == "zxdg_output_manager_v1"
			})
		}
	}
	s, err := open(ctx, sock)
	if err != nil {
		return nil, fmt.Errorf("output/wayland: connect: %w", err)
	}
	return initWaylandLister(ctx, s, oneShot)
}

func initWaylandLister(ctx context.Context, s *wl.Session, oneShot bool) (*WaylandLister, error) {
	stopCtx, stopCancel := context.WithCancel(context.Background())
	l := &WaylandLister{session: s, ownsSocket: oneShot, stopCtx: stopCtx, stopCancel: stopCancel}

	initErr := wl.WithOperationContext(ctx, s.Ctx, func() error {
		var registry, selected [4]wl.GlobalEvent
		var storage [192]byte
		requests := storage[:0]
		var batch *[]byte
		if oneShot {
			batch = &requests
		}
		globals := s.AppendGlobalsSnapshot(registry[:0])
		if err := l.bindInitialOutputs(ctx, globals, selected[:0], batch); err != nil {
			return err
		}
		if oneShot {
			// List synchronizes these bindings before returning output data.
			return s.Ctx.WriteMsgContext(ctx, requests, nil)
		}
		// The registry binds precede the xdg-output requests on this socket.
		// One sync receives both sets of initial events before returning.
		return s.Display.RoundTripContext(ctx)
	})
	if initErr != nil {
		return nil, fmt.Errorf("output/wayland: initialize: %w", errors.Join(initErr, l.close(ctx)))
	}
	return l, nil
}

func (l *WaylandLister) bindInitialOutputs(ctx context.Context, globals, selected []wl.GlobalEvent, batch *[]byte) error {
	for _, ev := range appendOutputGlobals(selected, globals) {
		out := newWaylandOutput(ev)
		if err := l.bindOutputRequest(ctx, out, ev, batch); err != nil {
			return err
		}
		l.outputs = append(l.outputs, out)
	}
	if len(l.outputs) == 0 {
		return capability.Unsupported("output", "wayland", "no wl_output globals advertised")
	}
	for _, ev := range globals {
		if ev.Interface != "zxdg_output_manager_v1" {
			continue
		}
		manager := &wl.RawProxy{}
		l.session.Ctx.Register(manager)
		if err := l.bindGlobal(ctx, ev.Name, ev.Interface, minUint32(ev.Version, 3), manager.ID(), batch); err != nil {
			wl.Unregister(l.session.Ctx, manager)
			return fmt.Errorf("output/wayland: bind xdg-output manager: %w", err)
		}
		l.xdgManager = manager
		for _, out := range l.outputs {
			if err := l.bindXDGOutputRequest(ctx, out, batch); err != nil {
				return err
			}
		}
		break
	}
	return nil
}

func newWaylandOutput(ev wl.GlobalEvent) *waylandOutput {
	return &waylandOutput{
		globalID: ev.Name,
		version:  minUint32(ev.Version, 4),
		info: Info{
			Name:             fmt.Sprintf("wl-output-%d", ev.Name),
			Backend:          "wayland",
			Scale:            1,
			ScaleNumerator:   1,
			ScaleDenominator: 1,
			Reason:           "no current mode reported",
		},
	}
}

func (l *WaylandLister) bindOutput(ctx context.Context, out *waylandOutput, ev wl.GlobalEvent) error {
	return l.bindOutputRequest(ctx, out, ev, nil)
}

func (l *WaylandLister) bindOutputRequest(ctx context.Context, out *waylandOutput, ev wl.GlobalEvent, batch *[]byte) error {
	proxy := &wl.RawProxy{}
	l.session.Ctx.Register(proxy)
	version := minUint32(ev.Version, 4)
	if err := l.bindGlobal(ctx, ev.Name, "wl_output", version, proxy.ID(), batch); err != nil {
		wl.Unregister(l.session.Ctx, proxy)
		return fmt.Errorf("output/wayland: bind wl_output: %w", err)
	}
	out.version = version
	out.proxy = proxy
	out.updateProxy(proxy)
	return nil
}

func (l *WaylandLister) bindGlobal(ctx context.Context, name uint32, iface string, version, id uint32, batch *[]byte) error {
	if batch == nil {
		return l.session.Registry.BindContext(ctx, name, iface, version, id)
	}
	requests, err := l.session.Registry.AppendBindRequest(*batch, name, iface, version, id)
	if err == nil {
		*batch = requests
	}
	return err
}

func (l *WaylandLister) bindXDGOutput(ctx context.Context, out *waylandOutput) error {
	return l.bindXDGOutputRequest(ctx, out, nil)
}

func (l *WaylandLister) bindXDGOutputRequest(ctx context.Context, out *waylandOutput, batch *[]byte) error {
	if l.xdgManager == nil || out == nil || out.proxy == nil {
		return nil
	}
	proxy := &wl.RawProxy{}
	l.session.Ctx.Register(proxy)
	buf := make([]byte, 0, 16)
	buf = appendUint32(buf, l.xdgManager.ID())
	buf = appendUint32(buf, 16<<16|1) // zxdg_output_manager_v1.get_xdg_output
	buf = appendUint32(buf, proxy.ID())
	buf = appendUint32(buf, out.proxy.ID())
	if batch != nil {
		*batch = append(*batch, buf...)
	} else if err := l.session.Ctx.WriteMsgContext(ctx, buf, nil); err != nil {
		wl.Unregister(l.session.Ctx, proxy)
		return fmt.Errorf("output/wayland: bind xdg output: %w", err)
	}
	out.xdgProxy = proxy
	out.updateXDGProxy(proxy)
	return nil
}

func appendUint32(buf []byte, value uint32) []byte {
	var data [4]byte
	wl.PutUint32(data[:], value)
	return append(buf, data[:]...)
}

func (o *waylandOutput) updateProxy(proxy *wl.RawProxy) { //nolint:gocyclo
	proxy.OnEvent = func(opcode uint32, _ int, data []byte) {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.revision++

		switch opcode {
		case 0: // geometry
			if len(data) < 20 {
				return
			}
			o.baseX = int(int32(wl.Uint32(data[0:4])))
			o.baseY = int(int32(wl.Uint32(data[4:8])))
			if !o.hasLogicalPos {
				o.info.Geometry.X = o.baseX
				o.info.Geometry.Y = o.baseY
			}
			// Negative physical dimensions are explicitly unspecified by the
			// protocol. Our public API represents unknown measurements as
			// zero, not as an impossible negative panel size.
			o.info.PhysicalW = maxInt(0, int(int32(wl.Uint32(data[8:12]))))
			o.info.PhysicalH = maxInt(0, int(int32(wl.Uint32(data[12:16]))))
			if make, model, next, ok := readWlStrings(data, 20); ok {
				o.info.Make = make
				o.info.Model = model
				if len(data)-next >= 4 {
					// Quarter turns (including flipped variants) exchange the mode axes.
					transform := wl.Uint32(data[next:])
					if transform <= 7 {
						o.transform = transform
						o.hasTransform = true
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
				width, height := int(mode.Width), int(mode.Height)
				if o.info.ResolutionW != width || o.info.ResolutionH != height {
					o.invalidateInferredScaleLocked()
				}
				o.info.ResolutionW = width
				o.info.ResolutionH = height
				o.info.Available = true
				o.info.Reason = ""
				o.recomputeGeometryLocked()
			}
		case 3: // scale
			if len(data) >= 4 {
				// wl_output.scale is a signed 32-bit integer. Treat a
				// negative value as invalid rather than a huge scale that
				// collapses logical geometry to 1x1. Keep the last
				// confirmed scale when an event is malformed.
				scale := int(int32(wl.Uint32(data[0:4])))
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
			if name, _, ok := readWlString(data, 0); ok && name != "" {
				o.info.Name = name
			}
		case 5: // description
			if desc, _, ok := readWlString(data, 0); ok {
				o.info.Description = desc
			}
		}
	}
}

func (o *waylandOutput) updateXDGProxy(proxy *wl.RawProxy) {
	proxy.OnEvent = func(opcode uint32, _ int, data []byte) {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.revision++

		switch opcode {
		case 0: // logical_position
			if len(data) < 8 {
				return
			}
			o.logicalX = int(int32(wl.Uint32(data[0:4])))
			o.logicalY = int(int32(wl.Uint32(data[4:8])))
			o.hasLogicalPos = true
			o.recomputeGeometryLocked()
		case 1: // logical_size
			if len(data) < 8 {
				return
			}
			w := int(int32(wl.Uint32(data[0:4])))
			h := int(int32(wl.Uint32(data[4:8])))
			if w <= 0 || h <= 0 {
				return
			}
			o.logicalW = w
			o.logicalH = h
			o.hasLogicalSize = true
			o.recomputeGeometryLocked()
		case 3: // name
			if name, _, ok := readWlString(data, 0); ok && name != "" {
				o.info.Name = name
			}
		case 4: // description
			if desc, _, ok := readWlString(data, 0); ok {
				o.info.Description = desc
			}
		}
	}
}

func (o *waylandOutput) recomputeGeometryLocked() {
	if o.hasLogicalPos {
		o.info.Geometry.X = o.logicalX
		o.info.Geometry.Y = o.logicalY
	} else {
		o.info.Geometry.X = o.baseX
		o.info.Geometry.Y = o.baseY
	}
	if o.hasLogicalSize {
		o.info.Geometry.W = o.logicalW
		o.info.Geometry.H = o.logicalH
		o.updateLogicalScaleLocked()
		return
	}
	if o.info.ResolutionW == 0 || o.info.ResolutionH == 0 {
		return
	}
	scale := maxInt(1, o.info.Scale)
	w, h := o.info.ScreenPixelSize()
	o.info.Geometry.W = ceilDiv(w, scale)
	o.info.Geometry.H = ceilDiv(h, scale)
}

func (o *waylandOutput) updateLogicalScaleLocked() {
	if !o.hasLogicalSize || o.logicalW <= 0 || o.logicalH <= 0 || o.info.ResolutionW <= 0 || o.info.ResolutionH <= 0 {
		return
	}
	physicalW, physicalH := o.info.ScreenPixelSize()
	if uint64(physicalW)*uint64(o.logicalH) != uint64(physicalH)*uint64(o.logicalW) {
		return
	}
	o.scaleInferred = true
	if physicalW%o.logicalW != 0 || physicalH%o.logicalH != 0 {
		numerator, denominator := reducedRatio(physicalW, o.logicalW)
		o.info.Scale = 0
		o.info.ScaleNumerator = numerator
		o.info.ScaleDenominator = denominator
		return
	}
	scale := physicalW / o.logicalW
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

func appendOutputGlobals(dst, globals []wl.GlobalEvent) []wl.GlobalEvent {
	seen := make(map[uint32]struct{})
	for _, ev := range globals {
		// Registry global names and advertised interface versions must both
		// be nonzero. Binding ID zero or version zero cannot create a valid
		// wl_output; ignore malformed announcements before discovery.
		if ev.Interface != "wl_output" || ev.Name == 0 || ev.Version == 0 {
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
	b, end, ok := readWlString(data, next)
	if !ok {
		return a, "", next, false
	}
	return a, b, end, true
}

func readWlString(data []byte, off int) (string, int, bool) {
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
	raw := string(data[off:end])
	if strings.IndexByte(raw, 0) >= 0 || !utf8.ValidString(raw) {
		return "", off, false
	}
	extra := (4 - n%4) % 4
	if extra > remaining-n {
		return "", off, false
	}
	padded := n + extra
	return raw, off + padded, true
}

// List returns the outputs discovered from the Wayland compositor.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (l *WaylandLister) List(ctx context.Context) ([]Info, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("output/wayland: list canceled: %w", err)
	}
	if l == nil || l.session == nil {
		return nil, capability.Unsupported("output", "wayland", "not available")
	}
	if l.closed.Load() {
		return nil, fmt.Errorf("output/wayland: lister is closed: %w", net.ErrClosed)
	}
	if l.stopCtx != nil {
		// An already-stopped lifecycle must reject its old snapshot before
		// scheduling an asynchronous cancellation callback. AfterFunc does
		// not guarantee its callback has run when the next check executes.
		if err := l.stopCtx.Err(); err != nil {
			return nil, fmt.Errorf("output/wayland: list canceled: %w", err)
		}
		operationCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(l.stopCtx, cancel) //nolint:contextcheck // derived context is canceled by lister lifecycle.
		defer func() {
			stop()
			cancel()
		}()
		ctx = operationCtx
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("output/wayland: list canceled: %w", err)
		}
	}
	if err := l.session.SyncContext(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("output/wayland: list canceled: %w", err)
	}
	if err := l.reconcileTopology(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("output/wayland: list canceled: %w", err)
	}
	if l.closed.Load() {
		return nil, fmt.Errorf("output/wayland: lister is closed: %w", net.ErrClosed)
	}
	outputs := l.snapshotOutputs()
	if l.stopCtx != nil {
		if err := l.stopCtx.Err(); err != nil {
			return nil, fmt.Errorf("output/wayland: list canceled: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("output/wayland: list canceled: %w", err)
	}
	return outputs, nil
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
	var registry, selected [4]wl.GlobalEvent
	globals := appendOutputGlobals(selected[:0], l.session.AppendGlobalsSnapshot(registry[:0]))
	if l.matchesOutputTopology(globals) {
		return nil
	}
	desired, added, removed := l.topologyChanges(globals)
	if len(added) == 0 && len(removed) == 0 {
		return nil
	}
	return wl.WithOperationContext(ctx, l.session.Ctx, func() error {
		// Keep removed proxies owned until the serialized operation is
		// admitted. Cancellation before this point leaves them for the retry.
		l.outputsMu.Lock()
		l.outputs = slices.DeleteFunc(l.outputs, func(out *waylandOutput) bool {
			if out == nil {
				return true
			}
			_, keep := desired[out.globalID]
			return !keep
		})
		l.outputsMu.Unlock()
		errs := l.releaseRemovedOutputs(ctx, removed)
		errs = append(errs, l.bindAddedOutputs(ctx, added, desired)...)
		if len(added) > 0 {
			if err := l.session.Display.RoundTripContext(ctx); err != nil {
				errs = append(errs, fmt.Errorf("output/wayland: synchronize new output: %w", err))
			}
		}
		return errors.Join(errs...)
	})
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

func (l *WaylandLister) topologyChanges(globals []wl.GlobalEvent) (map[uint32]wl.GlobalEvent, []*waylandOutput, []*waylandOutput) {
	desired := make(map[uint32]wl.GlobalEvent, len(globals))
	for _, ev := range globals {
		if _, duplicate := desired[ev.Name]; !duplicate {
			desired[ev.Name] = ev
		}
	}

	l.outputsMu.RLock()
	defer l.outputsMu.RUnlock()
	current := make(map[uint32]struct{}, len(l.outputs))
	for _, out := range l.outputs {
		if out != nil {
			current[out.globalID] = struct{}{}
		}
	}
	added := make([]*waylandOutput, 0, len(globals))
	addedIDs := make(map[uint32]struct{}, len(globals))
	for _, ev := range globals {
		if _, alreadyPresent := current[ev.Name]; alreadyPresent {
			continue
		}
		if _, duplicate := addedIDs[ev.Name]; duplicate {
			continue
		}
		addedIDs[ev.Name] = struct{}{}
		added = append(added, newWaylandOutput(ev))
	}
	removed := make([]*waylandOutput, 0)
	for _, out := range l.outputs {
		if out == nil {
			continue
		}
		if _, ok := desired[out.globalID]; !ok {
			removed = append(removed, out)
		}
	}
	return desired, added, removed
}

func (l *WaylandLister) bindAddedOutputs(ctx context.Context, added []*waylandOutput, desired map[uint32]wl.GlobalEvent) []error {
	return l.bindAddedOutputsWith(ctx, added, desired, l.bindXDGOutput)
}

func (l *WaylandLister) bindAddedOutputsWith(ctx context.Context, added []*waylandOutput, desired map[uint32]wl.GlobalEvent, bindXDGOutput func(context.Context, *waylandOutput) error) []error {
	var errs []error
	for _, out := range added {
		if err := l.bindOutput(ctx, out, desired[out.globalID]); err != nil {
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
	var errs []error
	for _, out := range removed {
		if err := l.releaseOutput(cleanupCtx, out); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errs
}

func (l *WaylandLister) releaseOutput(ctx context.Context, out *waylandOutput) error {
	if out == nil || l.session == nil || l.session.Ctx == nil {
		return nil
	}
	defer unregisterOutputProxies(l.session.Ctx, out)
	var err error
	if out.xdgProxy != nil {
		if releaseErr := sendWaylandDestructor(ctx, l.session.Ctx, out.xdgProxy); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}
	if out.proxy != nil {
		if out.version >= 3 {
			if releaseErr := sendWaylandDestructor(ctx, l.session.Ctx, out.proxy); releaseErr != nil {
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
	if out.xdgProxy != nil {
		wl.Unregister(connection, out.xdgProxy)
	}
	if out.proxy != nil {
		wl.Unregister(connection, out.proxy)
	}
}

func sendWaylandDestructor(ctx context.Context, connection wl.Ctx, proxy *wl.RawProxy) error {
	if proxy == nil {
		return nil
	}
	buf := make([]byte, 8)
	wl.PutUint32(buf[0:4], proxy.ID())
	wl.PutUint32(buf[4:8], 8<<16) // destructor request opcode 0
	return connection.WriteMsgContext(ctx, buf, nil)
}

func (l *WaylandLister) snapshotOutputs() []Info {
	var inline [4]*waylandOutput
	l.outputsMu.RLock()
	outputs := append(inline[:0], l.outputs...)
	l.outputsMu.RUnlock()

	outputs = slices.DeleteFunc(outputs, func(output *waylandOutput) bool { return output == nil })
	// Global IDs are immutable. Sort before acquiring metadata locks so the
	// locks only cover the copy, and every snapshot acquires them in ID order.
	slices.SortFunc(outputs, func(a, b *waylandOutput) int {
		return cmp.Compare(a.globalID, b.globalID)
	})
	infos := make([]Info, len(outputs))
	for _, output := range outputs {
		output.mu.RLock()
	}
	for i, output := range outputs {
		infos[i] = output.info
	}
	for i := len(outputs) - 1; i >= 0; i-- {
		outputs[i].mu.RUnlock()
	}
	return infos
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

		if l.ownsSocket {
			// Disconnecting the private connection releases its bindings.
			l.closeErr = l.session.Close()
		} else {
			l.closeErr = errors.Join(l.releaseBindings(ctx, outputs, manager), l.session.Close())
		}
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
			if err := sendWaylandDestructor(cleanupCtx, l.session.Ctx, manager); err != nil && !errors.Is(err, net.ErrClosed) {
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

func minUint32(a, b uint32) uint32 {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
