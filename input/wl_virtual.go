//go:build linux
// +build linux

package input

// WlVirtualBackend injects input directly into a Wayland compositor using:
//   - zwlr_virtual_pointer_manager_v1 for absolute mouse movement and clicks
//   - zwp_virtual_keyboard_v1 for layout-independent keyboard (custom XKB keymap)
//
// This backend is preferred over uinput on wlroots compositors (sway, Hyprland)
// because it operates in the compositor's own coordinate space and does not
// require the outer compositor to relay events.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	oplife "github.com/nskaggs/perfuncted/v2/internal/operation"
	sessionruntime "github.com/nskaggs/perfuncted/v2/internal/runtime"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"github.com/nskaggs/perfuncted/v2/output"
)

var _ Inputter = (*WlVirtualBackend)(nil)

var errWlVirtualBackendClosed = errors.New("input/wl-virtual: backend is closed")

// Button codes (Linux input event codes)
const (
	btnLeft   = 0x110
	btnRight  = 0x111
	btnMiddle = 0x112
)

// WlVirtualBackend implements Inputter for wlroots Wayland compositors.
type WlVirtualBackend struct {
	// operations owns admission, active cancellation, and close results.
	operations    oplife.Tracker
	gateOnce      sync.Once
	operationGate chan struct{}
	heldButtons   uint8 // guarded by operationGate

	session      *wl.Session
	ptr          *wl.RawProxy // zwlr_virtual_pointer_v1
	kbd          *wlKeyboard
	pointerOnly  bool
	keyboardOnly bool
	layout       *output.WaylandPointerLayout
	// Set during private pointer setup, from the seat bind before the
	// virtual device can change its capabilities.
	addsSeatPointer bool
	pendingPointer  []byte

	// extentMu guards the output geometry below. The wl_output event handler
	// runs on the shared session's dispatch goroutine while input operations
	// run on their own, so these fields are written and read concurrently.
	extentMu sync.Mutex
	outW     uint32 // logical output width
	outH     uint32 // logical output height
	outPhysW uint32 // physical output width (pixels)
	outPhysH uint32 // physical output height (pixels)
	outScale uint32 // wl_output scale factor
}

// outputExtent returns the logical extent that motion_absolute events are
// measured against. Callers take one snapshot per operation so the extent used
// to validate a coordinate is the same extent encoded in the event carrying it:
// a mode or scale change between two reads would otherwise validate a
// coordinate against one space and send it in another.
func (b *WlVirtualBackend) outputExtent() (width, height uint32) {
	b.extentMu.Lock()
	defer b.extentMu.Unlock()
	return b.outW, b.outH
}

// wl_output delivers the scale event from version 2. motion_absolute is
// measured against the output's logical size, so without the scale the physical
// mode size is encoded as if it were logical and absolute pointer motion lands
// in the wrong place on a scaled output.
const (
	wlOutputScaleVersion = 2
	wlOutputScaleOpcode  = 3
)

// wlOutputBindVersion returns the wl_output version to bind at: high enough to
// deliver the scale event, never higher than the compositor advertises, and
// never above the version whose opcodes this backend reads.
func wlOutputBindVersion(advertised uint32) uint32 {
	return min(advertised, wlOutputScaleVersion)
}

// applyOutputMode and applyOutputScale are called from the wl_output event
// handler and recompute the logical extent from the physical size and scale.
func (b *WlVirtualBackend) applyOutputMode(physW, physH uint32) {
	// wl_output.mode encodes width and height as signed 32-bit values.
	// Invalid or unreported dimensions must not replace a previously
	// verified extent or authorize pointer motion outside the display.
	if int32(physW) <= 0 || int32(physH) <= 0 {
		return
	}
	b.extentMu.Lock()
	defer b.extentMu.Unlock()
	b.outPhysW = physW
	b.outPhysH = physH
	if b.outScale == 0 {
		b.outScale = 1
	}
	b.outW = b.outPhysW / b.outScale
	b.outH = b.outPhysH / b.outScale
}

func (b *WlVirtualBackend) applyOutputScale(scale uint32) {
	// wl_output.scale is a positive signed int32. Zero and negative
	// protocol values must not replace the last confirmed logical extent.
	if int32(scale) <= 0 {
		return
	}
	b.extentMu.Lock()
	defer b.extentMu.Unlock()
	b.outScale = scale
	if b.outScale == 0 {
		b.outScale = 1
	}
	if b.outPhysW != 0 {
		b.outW = b.outPhysW / b.outScale
	}
	if b.outPhysH != 0 {
		b.outH = b.outPhysH / b.outScale
	}
}

// NewWlVirtualBackend connects to sock and initialises virtual pointer and keyboard.
// Logical layout is used when the compositor exposes it.
func NewWlVirtualBackend(sock string) (*WlVirtualBackend, error) {
	return NewWlVirtualBackendContext(context.Background(), sock)
}

// NewWlVirtualBackendContext connects to sock and initializes virtual pointer
// and keyboard while honoring ctx during protocol setup.
func NewWlVirtualBackendContext(cancel context.Context, sock string) (*WlVirtualBackend, error) {
	return newWlVirtualForSocket(cancel, sock, false)
}

var virtualPointerGlobals = wl.RegistryFilter{Interfaces: []string{"zwlr_virtual_pointer_manager_v1", "wl_output", "zxdg_output_manager_v1", "wl_seat"}}

func newWlVirtualForSocket(cancel context.Context, sock string, pointerOnly bool) (*WlVirtualBackend, error) {
	cancel = contextutil.Default(cancel)
	if err := cancel.Err(); err != nil {
		return nil, err
	}
	// Disconnecting the device connection releases both virtual devices.
	open := wl.NewOwnedSessionContext
	if pointerOnly {
		open = virtualPointerGlobals.OpenContext
	}
	s, err := open(cancel, sock)
	if err != nil {
		return nil, fmt.Errorf("input/wl-virtual: %w", err)
	}
	return newWlVirtualFromSession(cancel, s, pointerOnly)
}

// newWlVirtualFromSession takes ownership of an independent connection.
func newWlVirtualFromSession(cancel context.Context, s *wl.Session, pointerOnly bool) (*WlVirtualBackend, error) { //nolint:gocyclo
	if err := cancel.Err(); err != nil {
		_ = s.Close()
		return nil, err
	}
	b := &WlVirtualBackend{session: s, pointerOnly: pointerOnly, keyboardOnly: !pointerOnly && contextutil.KeyboardCommandStartup(cancel)}

	var ptrMgrID, ptrMgrVer uint32
	var kbdMgrID, kbdMgrVer uint32
	var outID, outVer, seatID uint32
	var hasLogicalLayout bool
	var outputs, seats int

	globals := s.GlobalsSnapshot()
	for _, ev := range globals {
		switch ev.Interface {
		case "zwlr_virtual_pointer_manager_v1":
			if ptrMgrID == 0 {
				ptrMgrID = ev.Name
				ptrMgrVer = ev.Version
			}
		case "zwp_virtual_keyboard_manager_v1":
			if kbdMgrID == 0 {
				kbdMgrID = ev.Name
				kbdMgrVer = ev.Version
			}
		case "wl_seat":
			seats++
			if seatID == 0 {
				seatID = ev.Name
			}
		case "wl_output":
			outputs++
			if outID == 0 {
				outID = ev.Name
				outVer = ev.Version
			}
		case "zxdg_output_manager_v1":
			hasLogicalLayout = ev.Version > 0
		}
	}

	if !b.keyboardOnly && ptrMgrID == 0 {
		_ = s.Close()
		return nil, fmt.Errorf("input/wl-virtual: zwlr_virtual_pointer_manager_v1 not advertised")
	}
	if !pointerOnly && kbdMgrID == 0 {
		_ = s.Close()
		return nil, fmt.Errorf("input/wl-virtual: zwp_virtual_keyboard_v1 not advertised")
	}
	if !pointerOnly && seatID == 0 {
		_ = s.Close()
		return nil, fmt.Errorf("input/wl-virtual: no wl_seat advertised")
	}

	// Bind virtual pointer manager.
	registry := s.Registry
	wlctx := s.Ctx
	setup := func() error {
		if b.keyboardOnly {
			if err := b.initKeyboard(cancel, s, kbdMgrID, kbdMgrVer, seatID, false); err != nil {
				return err
			}
			// Keep device-creation errors in backend selection, where the
			// existing fallback policy can still handle them.
			if err := s.Display.RoundTripContext(cancel); err != nil {
				return fmt.Errorf("input/wl-virtual: keyboard round-trip: %w", err)
			}
			return nil
		}
		var setup [128]byte
		requests := setup[:0]
		bind := registry.BindContext
		if pointerOnly {
			bind = func(_ context.Context, name uint32, iface string, version, id uint32) error {
				var err error
				requests, err = registry.AppendBindRequest(requests, name, iface, version, id)
				return err
			}
		}
		mgrProxy := &wl.RawProxy{}
		wlctx.Register(mgrProxy)
		if bindErr := bind(cancel, ptrMgrID, "zwlr_virtual_pointer_manager_v1", min(ptrMgrVer, 2), mgrProxy.ID()); bindErr != nil {
			return fmt.Errorf("input/wl-virtual: bind virtual pointer manager: %w", bindErr)
		}
		if pointerOnly && seats == 1 && contextutil.StandalonePointerAction(cancel) {
			seat := &wl.RawProxy{}
			var initialCapabilities sync.Once
			seat.OnEvent = func(opcode uint32, _ int, data []byte) {
				const pointerCapability = 1
				if opcode == 0 && len(data) == 4 {
					initialCapabilities.Do(func() {
						b.addsSeatPointer = wl.Uint32(data)&pointerCapability == 0
					})
				}
			}
			wlctx.Register(seat)
			if err := bind(cancel, seatID, "wl_seat", 1, seat.ID()); err != nil {
				return fmt.Errorf("input/wl-virtual: bind pointer seat: %w", err)
			}
		}

		// Bind wl_output to read dimensions.
		outputBound := false
		if outputs > 0 && hasLogicalLayout {
			var err error
			requests, b.layout, err = output.AppendWaylandPointerLayout(cancel, s, globals, requests)
			if err != nil {
				return err
			}
			outputBound = true
		} else if outID != 0 {
			outProxy := &wl.RawProxy{}
			wlctx.Register(outProxy)
			if bindErr := bind(
				cancel, outID, "wl_output",
				wlOutputBindVersion(outVer),
				outProxy.ID(),
			); bindErr == nil {
				outputBound = true
				// Handle mode (physical size) and scale events and maintain logical dims.
				outProxy.OnEvent = func(opcode uint32, _ int, data []byte) {
					switch opcode {
					case 1: // mode: flags, width, height, refresh
						// Compositors announce available modes as well as the
						// active mode. Only the current mode authorizes the
						// absolute-pointer coordinate extent.
						if mode, ok := wl.DecodeOutputMode(data); ok && mode.Flags&wl.OutputModeCurrent != 0 {
							b.applyOutputMode(mode.Width, mode.Height)
						}
					case wlOutputScaleOpcode: // scale
						if len(data) >= 4 {
							b.applyOutputScale(wl.Uint32(data[0:4]))
						}
					}
				}
			}
		}

		// Learn the requested coordinate space before creating the first
		// pointer. This lets us send creation and positioning in one batch
		// so focus is established at the destination, even over empty space.
		if pointerOnly && seats == 1 && contextutil.StandalonePointerAction(cancel) && sessionruntime.ObservedSeat(s.Sock) {
			if err := s.RoundTripUnpublished(cancel, requests, nil); err != nil {
				return fmt.Errorf("input/wl-virtual: pointer setup: %w", err)
			}
			requests = nil
		}
		// Create virtual pointer: manager.create_virtual_pointer(seat=null, new_id)
		b.ptr = &wl.RawProxy{}
		wlctx.Register(b.ptr)
		var buf [16]byte
		wl.PutUint32(buf[0:], mgrProxy.ID())
		wl.PutUint32(buf[4:], 16<<16) // size=16, opcode=0 (create_virtual_pointer)
		wl.PutUint32(buf[8:], 0)      // seat = null
		wl.PutUint32(buf[12:], b.ptr.ID())
		if pointerOnly {
			if b.addsSeatPointer {
				b.pendingPointer = buf[:]
				return nil
			}
			// Receive the current mode and scale before authorizing a target.
			if err := s.RoundTripUnpublished(cancel, append(requests, buf[:]...), nil); err != nil {
				return fmt.Errorf("input/wl-virtual: output round-trip: %w", err)
			}
			return nil
		}
		if writeErr := wlctx.WriteMsgContext(cancel, append(requests, buf[:]...), nil); writeErr != nil {
			return fmt.Errorf("input/wl-virtual: create virtual pointer: %w", writeErr)
		}

		// The keyboard warmup round-trip also receives the output's initial
		// mode and scale. The output bind precedes it on this connection.
		return b.initKeyboard(cancel, s, kbdMgrID, kbdMgrVer, seatID, outputBound)
	}
	var initErr error
	if pointerOnly {
		// The private pointer connection is not published until setup succeeds.
		initErr = setup()
	} else {
		initErr = wl.WithOperationContext(cancel, wlctx, setup)
	}
	if initErr != nil {
		_ = s.Close()
		return nil, initErr
	}
	return b, nil
}

func (b *WlVirtualBackend) initKeyboard(ctx context.Context, s *wl.Session, manager, version, seat uint32, outputBound bool) error {
	kbd, err := newWlKeyboard(ctx, s.Ctx, s.Registry, manager, version, seat)
	if err != nil {
		if outputBound && errors.Is(err, errKeyboardWarmupSync) {
			return fmt.Errorf("input/wl-virtual: output round-trip: %w", err)
		}
		return fmt.Errorf("input/wl-virtual: %w", err)
	}
	b.kbd = kbd
	if b.keyboardOnly && sessionruntime.ObservedSeat(s.Sock) {
		kbd.waitEnter = func(op context.Context) error {
			return sessionruntime.WaitSeatEnter(op, s.Sock, s.RegistrySerial, "keyboard")
		}
	}
	if contextutil.GuardedKeyboardStartup(ctx) {
		if err := kbd.warmupContext(ctx); err != nil {
			return fmt.Errorf("input/wl-virtual: guarded keyboard readiness: %w", err)
		}
		kbd.warmupPending = false
	}
	return nil
}

func (b *WlVirtualBackend) now() uint32 {
	return uint32(time.Now().UnixMilli() & 0xffffffff)
}

func (b *WlVirtualBackend) operationGateChannel() chan struct{} {
	b.gateOnce.Do(func() {
		b.operationGate = make(chan struct{}, 1)
		b.operationGate <- struct{}{}
	})
	return b.operationGate
}

func (b *WlVirtualBackend) beginOperation(ctx context.Context) (context.Context, func(), error) {
	return b.operations.Begin(ctx, errWlVirtualBackendClosed)
}
func (b *WlVirtualBackend) withOperation(ctx context.Context, fn func(wl.Ctx, context.Context) error) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if b == nil || b.session == nil || b.session.Display == nil {
		return fmt.Errorf("input/wl-virtual: backend not initialised")
	}
	opCtx, finish, err := b.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer finish()

	gate := b.operationGateChannel()
	if err := contextutil.TakeGate(opCtx, gate); err != nil {
		return err
	}
	defer func() { gate <- struct{}{} }()
	if err := opCtx.Err(); err != nil {
		return err
	}

	wlctx := b.session.Display.Context()
	dispatch := func() error {
		// Close can release a gate holder before canceling every waiter.
		if err := b.checkOpen(); err != nil {
			return err
		}
		return fn(wlctx, opCtx)
	}
	if b.pointerOnly {
		// All activity on this private connection passes through the
		// backend's operation gate above.
		return dispatch()
	}
	return wl.WithOperationContext(opCtx, wlctx, dispatch)
}

func (b *WlVirtualBackend) ptrFrame(cancel context.Context, ctx wl.Ctx) error {
	if b.ptr == nil || b.ptr.ID() == 0 {
		return unsupportedError("input/wl-virtual", "virtual pointer device unavailable")
	}
	var buf [8]byte
	b.encodePointerFrame(buf[:])
	return ctx.WriteMsgContext(cancel, buf[:], nil)
}

func (b *WlVirtualBackend) encodePointerFrame(buf []byte) {
	wl.PutUint32(buf[0:], b.ptr.ID())
	wl.PutUint32(buf[4:], 8<<16|4) // size=8, opcode=4 (frame)
}

// ValidatePointerTarget checks an absolute pointer destination without
// sending pointer input. It may synchronize pending output updates.
func (b *WlVirtualBackend) ValidatePointerTarget(ctx context.Context, x, y int) error {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if b == nil || b.session == nil || b.session.Display == nil {
		return fmt.Errorf("input/wl-virtual: backend not initialised")
	}
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		_, _, _, _, err := b.pointerMotion(opCtx, x, y)
		return err
	})
}

func (b *WlVirtualBackend) pointerMotion(ctx context.Context, x, y int) (uint32, uint32, uint32, uint32, error) {
	if b.ptr == nil || b.ptr.ID() == 0 {
		return 0, 0, 0, 0, unsupportedError("input/wl-virtual", "virtual pointer device unavailable")
	}
	if b.session != nil && b.session.Registry != nil {
		if err := b.session.Ctx.SyncIfPending(ctx); err != nil {
			return 0, 0, 0, 0, err
		}
	}
	if b.layout != nil {
		return b.layout.Map(x, y)
	}
	if x < 0 || y < 0 {
		return 0, 0, 0, 0, fmt.Errorf("input/wl-virtual: absolute coordinates must be non-negative, got (%d,%d)", x, y)
	}
	if uint64(x) > uint64(^uint32(0)) || uint64(y) > uint64(^uint32(0)) {
		return 0, 0, 0, 0, fmt.Errorf("input/wl-virtual: absolute coordinates exceed uint32 range, got (%d,%d)", x, y)
	}
	outW, outH := b.outputExtent()
	// Absolute motion requires the compositor's real logical output extent.
	// Guessing a nominal desktop size silently sends the wrong coordinates.
	if outW == 0 || outH == 0 {
		return 0, 0, 0, 0, fmt.Errorf("input/wl-virtual: output extent unavailable: %w", ErrNotSupported)
	}
	if uint64(x) > uint64(outW) || uint64(y) > uint64(outH) {
		return 0, 0, 0, 0, fmt.Errorf("input/wl-virtual: absolute coordinates exceed output extent, got (%d,%d) for %dx%d", x, y, outW, outH)
	}
	return uint32(x), uint32(y), outW, outH, nil
}

func (b *WlVirtualBackend) mouseMoveEvent(cancel context.Context, ctx wl.Ctx, x, y int) error {
	var buf [36]byte
	if err := b.encodeAbsoluteMove(cancel, buf[:28], x, y); err != nil {
		return contextutil.InputNotDispatched(cancel, err)
	}
	if _, ok := ctx.(*wl.Context); ok {
		// Queue the motion and its frame together on the real transport. A
		// partial write retires the connection and its virtual device.
		b.encodePointerFrame(buf[28:])
		return ctx.WriteMsgContext(cancel, buf[:], nil)
	}
	if err := ctx.WriteMsgContext(cancel, buf[:28], nil); err != nil {
		return err
	}
	return b.ptrFrame(cancel, ctx)
}

func (b *WlVirtualBackend) encodeAbsoluteMove(ctx context.Context, buf []byte, x, y int) error {
	localX, localY, outW, outH, err := b.pointerMotion(ctx, x, y)
	if err != nil {
		return err
	}
	wl.PutUint32(buf[0:], b.ptr.ID())
	wl.PutUint32(buf[4:], 28<<16|1) // size=28, opcode=1 (motion_absolute)
	wl.PutUint32(buf[8:], b.now())
	// motion_absolute uses unsigned pixel coordinates, not wl_fixed_t.
	wl.PutUint32(buf[12:], localX)
	wl.PutUint32(buf[16:], localY)
	wl.PutUint32(buf[20:], outW)
	wl.PutUint32(buf[24:], outH)
	return nil
}

func (b *WlVirtualBackend) buttonEvent(cancel context.Context, ctx wl.Ctx, code, state uint32) error {
	if b.ptr == nil || b.ptr.ID() == 0 {
		return unsupportedError("input/wl-virtual", "virtual pointer device unavailable")
	}
	var buf [28]byte
	b.encodeButton(buf[:20], code, state)
	if _, ok := ctx.(*wl.Context); ok {
		// Keep the button and frame on the same write boundary. If only a
		// prefix is written, the transport retires the virtual device.
		b.encodePointerFrame(buf[20:])
		return ctx.WriteMsgContext(cancel, buf[:], nil)
	}
	if err := ctx.WriteMsgContext(cancel, buf[:20], nil); err != nil {
		return err
	}
	return b.ptrFrame(cancel, ctx)
}

func (b *WlVirtualBackend) encodeButton(buf []byte, code, state uint32) {
	wl.PutUint32(buf[0:], b.ptr.ID())
	wl.PutUint32(buf[4:], 20<<16|2) // size=20, opcode=2 (button)
	wl.PutUint32(buf[8:], b.now())
	wl.PutUint32(buf[12:], code)
	wl.PutUint32(buf[16:], state)
}

// MouseMove moves the pointer to absolute position (x, y) in the compositor's
// global logical output coordinate space. PointerCoordinateSpace reports this
// contract explicitly; physical output pixels are retained only as protocol
// metadata for the Wayland absolute-motion conversion.
func (b *WlVirtualBackend) MouseMove(ctx context.Context, x, y int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.withOperation(ctx, func(wlctx wl.Ctx, opCtx context.Context) error {
		return b.mouseMoveEvent(opCtx, wlctx, x, y)
	})
}

// MouseMoveAndFlush sends the move and its delivery barrier together, and
// waits for the compositor to acknowledge that it processed the requests.
func (b *WlVirtualBackend) MouseMoveAndFlush(ctx context.Context, x, y int) error {
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		var buf [48]byte
		if err := b.encodeAbsoluteMove(opCtx, buf[:28], x, y); err != nil {
			return contextutil.InputNotDispatched(opCtx, err)
		}
		b.encodePointerFrame(buf[28:36])
		return b.session.Display.RoundTripAfter(opCtx, buf[:36], nil)
	})
}

// PointerCoordinateSpace reports the logical compositor output coordinate
// space used by motion_absolute. The backend keeps physical output dimensions
// and scale internally, then sends logical output dimensions in each event.
func (b *WlVirtualBackend) PointerCoordinateSpace(ctx context.Context) (CoordinateSpaceInfo, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return CoordinateSpaceInfo{}, err
	}
	if b == nil {
		return CoordinateSpaceInfo{}, unsupportedError("input/wl-virtual", "pointer coordinate space")
	}
	if err := b.checkOpen(); err != nil {
		return CoordinateSpaceInfo{}, err
	}
	return CoordinateSpaceInfo{Kind: CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1}, nil
}

func (b *WlVirtualBackend) button(ctx context.Context, code, state uint32, move bool, x, y int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.withOperation(ctx, func(wlctx wl.Ctx, opCtx context.Context) error {
		mask := uint8(1 << (code - btnLeft))
		held := b.heldButtons&mask != 0
		if state == 1 && held {
			return contextutil.InputNotDispatched(opCtx, fmt.Errorf("input/wl-virtual: %w", ErrButtonAlreadyHeld))
		}
		if state == 0 && !held {
			return contextutil.InputNotDispatched(opCtx, errors.New("input/wl-virtual: button not held by this input session"))
		}
		if move {
			if err := b.mouseMoveEvent(opCtx, wlctx, x, y); err != nil {
				return err
			}
		}
		if err := b.buttonEvent(opCtx, wlctx, code, state); err != nil {
			if state == 1 && contextutil.PersistentInput(opCtx) {
				b.heldButtons |= mask
			}
			return err
		}
		b.heldButtons ^= mask
		return nil
	})
}

func btnCode(button int) (uint32, error) {
	if err := validateMouseButton("input/wl-virtual", button); err != nil {
		return 0, err
	}
	switch button {
	case 1:
		return btnLeft, nil
	case 2:
		return btnMiddle, nil
	case 3:
		return btnRight, nil
	default:
		return 0, validateMouseButton("input/wl-virtual", button)
	}
}

// MouseDown presses a mouse button.
func (b *WlVirtualBackend) MouseDown(ctx context.Context, button int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	code, err := btnCode(button)
	if err != nil {
		return err
	}
	return b.button(ctx, code, 1, false, 0, 0)
}

// MouseDownAt moves and presses within one operation. An existing hold
// prevents both the motion and the press.
func (b *WlVirtualBackend) MouseDownAt(ctx context.Context, x, y, button int) error {
	code, err := btnCode(button)
	if err != nil {
		return err
	}
	return b.button(ctx, code, 1, true, x, y)
}

// MouseUp releases a mouse button.
func (b *WlVirtualBackend) MouseUp(ctx context.Context, button int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	code, err := btnCode(button)
	if err != nil {
		return err
	}
	return b.button(ctx, code, 0, false, 0, 0)
}

// MouseClick moves to (x,y) then clicks the given button.
func (b *WlVirtualBackend) MouseClick(ctx context.Context, x, y, button int) error {
	return b.mouseClick(ctx, x, y, button, true)
}

// MouseClickCurrent clicks without sending a pointer motion event.
func (b *WlVirtualBackend) MouseClickCurrent(ctx context.Context, button int) error {
	return b.mouseClick(ctx, 0, 0, button, false)
}

func (b *WlVirtualBackend) mouseClick(ctx context.Context, x, y, button int, move bool) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	code, err := btnCode(button)
	if err != nil {
		return err
	}
	return b.withOperation(ctx, func(wlctx wl.Ctx, opCtx context.Context) error {
		if b.heldButtons&(1<<(code-btnLeft)) != 0 {
			return contextutil.InputNotDispatched(opCtx, fmt.Errorf("input/wl-virtual: %w", ErrButtonAlreadyHeld))
		}
		return b.mouseClickEvents(opCtx, wlctx, x, y, code, move)
	})
}

func (b *WlVirtualBackend) mouseClickEvents(ctx context.Context, wlctx wl.Ctx, x, y int, code uint32, move bool) error {
	var requests [104]byte
	motionSize := 0
	live := b.session != nil && b.session.Registry != nil
	if move && b.pointerOnly && live {
		if err := b.encodeAbsoluteMove(ctx, requests[:28], x, y); err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		b.encodePointerFrame(requests[28:36])
		motionSize = 36
	} else if move {
		if err := b.mouseMoveEvent(ctx, wlctx, x, y); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if live {
		if b.addsSeatPointer {
			if err := b.preparePointerAction(ctx, requests[:motionSize]); err != nil {
				return err
			}
			motionSize = 0
		}
		// Keep the press and release in distinct frames and send both with
		// the delivery barrier before disconnecting the virtual device.
		buttons := requests[motionSize:]
		b.encodeButton(buttons[:20], code, 1)
		b.encodePointerFrame(buttons[20:28])
		b.encodeButton(buttons[28:48], code, 0)
		b.encodePointerFrame(buttons[48:56])
		if err := b.session.Display.RoundTripAfter(ctx, requests[:motionSize+56], nil); err != nil {
			return errors.Join(err, ctx.Err(), b.cleanupButtonEvent(ctx, wlctx, code, 0))
		}
		return nil
	}
	return b.sendClickFrames(ctx, wlctx, code)
}

func (b *WlVirtualBackend) sendClickFrames(ctx context.Context, wlctx wl.Ctx, code uint32) error {
	if err := b.buttonEvent(ctx, wlctx, code, 1); err != nil {
		// The compositor may have received the button-down event even
		// when writing it (or its frame) reports a transport failure.
		// Attempt bounded cleanup independently of caller cancellation.
		return errors.Join(err, ctx.Err(), b.cleanupButtonEvent(ctx, wlctx, code, 0))
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, b.cleanupButtonEvent(ctx, wlctx, code, 0))
	}
	if err := b.buttonEvent(ctx, wlctx, code, 0); err != nil {
		return errors.Join(err, b.cleanupButtonEvent(ctx, wlctx, code, 0))
	}
	return nil
}

// cleanupButtonEvent releases a button with a bounded independent context.
// Cleanup must still be attempted when the operation context was canceled
// after the press was sent.
//
//nolint:unparam // Release state is explicit for protocol readability and future shared cleanup.
func (b *WlVirtualBackend) cleanupButtonEvent(ctx context.Context, wlctx wl.Ctx, code, state uint32) error {
	// Virtual-input release is best-effort cleanup after cancellation.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	return b.buttonEvent(cleanupCtx, wlctx, code, state)
}

// Type sends a string as keyboard events using key syntax.
// Literal text is typed as-is; {keyname} sends named keys; modifier+key combos
// and {keyname down/up} are supported.
func (b *WlVirtualBackend) Type(ctx context.Context, s string) error {
	return b.typeContext(ctx, s)
}

// TypeLiteral sends text literally, without interpreting key syntax.
func (b *WlVirtualBackend) TypeLiteral(ctx context.Context, s string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		if b.kbd == nil {
			return contextutil.InputNotDispatched(opCtx, unsupportedError("input/wl-virtual", "virtual keyboard device unavailable"))
		}
		// An empty keySend denotes a named key, not a literal text run.
		if s == "" {
			return nil
		}
		if err := b.kbd.sendkeys(opCtx, []keySend{{text: s}}); err != nil {
			return err
		}
		// Wait for queued keyboard requests to be processed before a
		// short-lived CLI tears down the virtual device. This is not
		// application acceptance and does not advertise public Sync.
		if b.session != nil {
			return b.session.Display.RoundTripContext(opCtx)
		}
		return nil
	})
}

// PreflightLiteral plans a virtual keyboard keymap without uploading it or
// sending keys.
func (b *WlVirtualBackend) PreflightLiteral(ctx context.Context, s string) error {
	if s == "" {
		return contextutil.Default(ctx).Err()
	}
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		if b.kbd == nil {
			return unsupportedError("input/wl-virtual", "virtual keyboard device unavailable")
		}
		return b.kbd.sendkeysMode(opCtx, []keySend{{text: s}}, true)
	})
}

func (b *WlVirtualBackend) typeContext(ctx context.Context, s string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		var inline [4]keySend
		actions, err := parseKeySendActions(opCtx, s, inline[:0], true)
		if err != nil {
			return err
		}
		if b.kbd == nil {
			return unsupportedError("input/wl-virtual", "virtual keyboard device unavailable")
		}
		if err := b.kbd.sendkeys(opCtx, actions); err != nil {
			return err
		}
		// Wait for queued keyboard requests to be processed before a
		// short-lived CLI tears down the virtual device. This is not
		// application acceptance and does not advertise public Sync.
		if b.session != nil {
			return b.session.Display.RoundTripContext(opCtx)
		}
		return nil
	})
}

// KeyDown presses and holds a key. Modifier keys update the compositor's
// modifier state; other keys are held until released with KeyUp.
func (b *WlVirtualBackend) KeyDown(ctx context.Context, key string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		if b.kbd == nil {
			return unsupportedError("input/wl-virtual", "virtual keyboard device unavailable")
		}
		return b.kbd.pressKey(opCtx, key)
	})
}

// KeyUp releases a previously held key.
func (b *WlVirtualBackend) KeyUp(ctx context.Context, key string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		if b.kbd == nil {
			return unsupportedError("input/wl-virtual", "virtual keyboard device unavailable")
		}
		return b.kbd.releaseKey(opCtx, key)
	})
}

// scroll sends an axis event for the given number of discrete scroll notches.
// axis 0 = vertical, axis 1 = horizontal. Positive values scroll down/right;
// negative values scroll up/left.
func (b *WlVirtualBackend) scroll(ctx context.Context, axis uint32, clicks int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if clicks < -maxScrollClicks || clicks > maxScrollClicks {
		return fmt.Errorf("input: scroll clicks must be at most %d in magnitude, got %d", maxScrollClicks, clicks)
	}
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		if b.ptr == nil || b.ptr.ID() == 0 {
			return unsupportedError("input/wl-virtual", "virtual pointer device unavailable")
		}
		if clicks == 0 {
			return contextutil.ErrorWithCause(opCtx)
		}
		if b.addsSeatPointer {
			if err := b.preparePointerAction(opCtx, nil); err != nil {
				return err
			}
		}
		// wl_pointer.axis: value in wl_fixed_t (24.8 fixed-point).
		// Convention: ~15 pixels per discrete scroll notch.
		value := int32(clicks * 15 * 256) // wl_fixed_t
		var buf [32]byte
		wl.PutUint32(buf[0:], b.ptr.ID())
		wl.PutUint32(buf[4:], 24<<16|7) // axis_discrete
		wl.PutUint32(buf[8:], b.now())
		wl.PutUint32(buf[12:], axis)          // 0=vertical, 1=horizontal
		wl.PutUint32(buf[16:], uint32(value)) // wl_fixed_t signed value
		wl.PutUint32(buf[20:], uint32(clicks))
		b.encodePointerFrame(buf[24:])
		// A one-shot client must keep its virtual pointer alive until the
		// compositor has processed both requests.
		return b.session.Display.RoundTripAfter(opCtx, buf[:], nil)
	})
}

// ScrollUp scrolls the mouse wheel up by the given number of notches.
func (b *WlVirtualBackend) ScrollUp(ctx context.Context, clicks int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return err
	}
	return b.scroll(ctx, 0, -clicks)
}

// ScrollDown scrolls the mouse wheel down by the given number of notches.
func (b *WlVirtualBackend) ScrollDown(ctx context.Context, clicks int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return err
	}
	return b.scroll(ctx, 0, clicks)
}

// ScrollLeft scrolls the mouse wheel left by the given number of notches.
func (b *WlVirtualBackend) ScrollLeft(ctx context.Context, clicks int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return err
	}
	return b.scroll(ctx, 1, -clicks)
}

// ScrollRight scrolls the mouse wheel right by the given number of notches.
func (b *WlVirtualBackend) ScrollRight(ctx context.Context, clicks int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return err
	}
	return b.scroll(ctx, 1, clicks)
}

// PointerLocation returns the compositor-reported pointer coordinates.
func (b *WlVirtualBackend) PointerLocation(ctx context.Context) (int, int, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if err := b.checkOpen(); err != nil {
		return 0, 0, err
	}
	return 0, 0, unsupportedError("input/wl-virtual", "pointer location")
}

// FlushMotionRequests waits until the compositor has processed requests
// queued on the virtual-input connection. This is a protocol delivery barrier,
// not an attestation that the target application consumed the input, so it
// does not advertise the public Sync capability.
func (b *WlVirtualBackend) FlushMotionRequests(ctx context.Context) error {
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		return b.session.Display.RoundTripContext(opCtx)
	})
}

func (b *WlVirtualBackend) checkOpen() error {
	if b == nil {
		return nil
	}
	if b.operations.Closed() {
		return errWlVirtualBackendClosed
	}
	return nil
}

// Close closes the Wayland connection. Safe to call multiple times and in any
// state (session may be nil if partially constructed).
func (b *WlVirtualBackend) Close() error {
	if b == nil {
		return nil
	}
	return b.operations.Close(func() error {
		if b.session == nil {
			return nil
		}
		if !b.hasHolds() || b.session.Display == nil {
			return b.session.Close()
		}
		wire := b.session.Display.Context()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err := wl.WithOperationContext(ctx, wire, func() error { return b.releaseHolds(ctx, wire) })
		return errors.Join(err, b.session.Close())
	})
}

// ReleaseHeldInput releases explicit holds without destroying the devices.
func (b *WlVirtualBackend) ReleaseHeldInput(ctx context.Context) error {
	return b.withOperation(ctx, func(wire wl.Ctx, operationCtx context.Context) error {
		return b.releaseHolds(operationCtx, wire)
	})
}

func (b *WlVirtualBackend) hasHolds() bool {
	return b.heldButtons != 0 || b.kbd != nil && (len(b.kbd.held) != 0 || b.kbd.mods != 0 || b.kbd.pendingUp != 0)
}

func (b *WlVirtualBackend) releaseHolds(ctx context.Context, wire wl.Ctx) error {
	if !b.hasHolds() {
		return nil
	}
	buttons := b.heldButtons
	var result error
	for code := uint32(btnLeft); code <= btnMiddle; code++ {
		mask := uint8(1 << (code - btnLeft))
		if b.heldButtons&mask != 0 {
			if err := b.buttonEvent(ctx, wire, code, 0); err != nil {
				result = errors.Join(result, err)
			} else {
				b.heldButtons &^= mask
			}
		}
	}
	var keyboardReleased bool
	if b.kbd != nil {
		keys, mods, pendingUp := len(b.kbd.held), b.kbd.mods, b.kbd.pendingUp
		result = errors.Join(result, b.kbd.releaseHolds(ctx))
		keyboardReleased = keys != len(b.kbd.held) || mods != b.kbd.mods || pendingUp != b.kbd.pendingUp
	}
	if keyboardReleased || buttons != b.heldButtons {
		result = errors.Join(result, b.session.Display.RoundTripContext(ctx))
	}
	return result
}

func (b *WlVirtualBackend) preparePointerAction(ctx context.Context, motion []byte) error {
	if b.pendingPointer != nil {
		create := b.pendingPointer
		b.pendingPointer = nil
		if err := b.session.Ctx.WriteMsgContext(ctx, append(create, motion...), nil); err != nil {
			return err
		}
	}
	// A sender sync cannot establish that another client has bound its pointer.
	if err := sessionruntime.WaitSeatEnter(ctx, b.session.Sock, b.session.RegistrySerial, "pointer"); err != nil {
		return fmt.Errorf("input/wl-virtual: standalone pointer action requires an existing seat pointer or recipient readiness: %w", err)
	}
	b.addsSeatPointer = false
	return nil
}

func (b *WlVirtualBackend) keyboardPacing() time.Duration {
	if b == nil || b.kbd == nil {
		return 0
	}
	return b.kbd.keyDelay
}

// MouseMoveBy submits a virtual pointer motion event in compositor logical units.
func (b *WlVirtualBackend) MouseMoveBy(ctx context.Context, dx, dy int) error {
	const scale = 256 // wl_fixed: 24 signed integer bits and 8 fractional bits.
	const limit = 1 << 23
	if dx < -limit || dx >= limit || dy < -limit || dy >= limit {
		return fmt.Errorf("input/wl-virtual: relative motion exceeds wl_fixed range")
	}
	return b.withOperation(ctx, func(_ wl.Ctx, opCtx context.Context) error {
		if b.ptr == nil || b.ptr.ID() == 0 {
			return unsupportedError("input/wl-virtual", "virtual pointer device unavailable")
		}
		var buf [28]byte
		wl.PutUint32(buf[0:], b.ptr.ID())
		wl.PutUint32(buf[4:], 20<<16) // size=20, opcode=0 (motion)
		wl.PutUint32(buf[8:], b.now())
		wl.PutUint32(buf[12:], uint32(int32(dx*scale)))
		wl.PutUint32(buf[16:], uint32(int32(dy*scale)))
		b.encodePointerFrame(buf[20:])
		return b.session.Display.RoundTripAfter(opCtx, buf[:], nil)
	})
}
