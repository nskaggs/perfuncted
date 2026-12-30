package sessioninput

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/motion"
	"github.com/nskaggs/perfuncted/v2/internal/util"
	"github.com/nskaggs/perfuncted/v2/output"
)

// InputBundle exposes input operations through a capability-safe facade.
type state struct {
	backend       input.Inputter
	keyboardDelay time.Duration
	receiptMu     sync.Mutex
	receiptSeq    uint64
	receiptTrail  []input.ActionReceipt
	gate          Admission
}

// KeyboardPacing is immutable after capability startup.
func (b *state) KeyboardPacing() time.Duration {
	if b == nil {
		return 0
	}
	return b.keyboardDelay
}

func (b *state) checkAvailable(operation string) error {
	if b == nil || b.gate == nil {
		return capability.ErrNilSession
	}
	return b.gate.CheckBackend(operation, b.backend)
}

func (b *state) admitInput(ctx context.Context, operation string) error {
	if err := b.checkAvailable(operation); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return nil
}

func (b *state) close() error {
	if b == nil {
		return nil
	}
	if util.IsNil(b.backend) {
		return nil
	}
	return b.backend.Close()
}

func (b *state) operationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return b.gate.InputContext(ctx, 0)
}

// singleInputAction enforces request and session authority before injecting
// one input action and again before acknowledging its backend receipt. A
// backend may ignore cancellation while an event is in flight, so a late
// success cannot certify authorized completion.
func (b *state) singleInputAction(ctx context.Context, operation, capability string, started time.Time, run func() error) error {
	if err := ctx.Err(); err != nil {
		return b.recordInputReceipt(operation, started, err)
	}
	err := b.gate.OperationError(capability, run())
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = errors.Join(ctxErr, err)
	} else if openErr := b.gate.EnsureOpen(); openErr != nil {
		err = errors.Join(openErr, err)
	}
	return b.recordInputReceipt(operation, started, err)
}

// KeyDown presses and holds key.
func (b *state) KeyDown(ctx context.Context, key string) error {
	if err := b.admitInput(ctx, "keyboard"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	b.gate.Tracef(ctx, "input", "key-down %s", key)
	started := time.Now()
	return b.singleInputAction(ctx, "key-down", "keyboard", started, func() error {
		return b.backend.KeyDown(ctx, key)
	})
}

// KeyUp releases key.
func (b *state) KeyUp(ctx context.Context, key string) error {
	if err := b.admitInput(ctx, "keyboard"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	b.gate.Tracef(ctx, "input", "key-up %s", key)
	started := time.Now()
	return b.singleInputAction(ctx, "key-up", "keyboard", started, func() error {
		return b.backend.KeyUp(ctx, key)
	})
}

// Type sends text using the input backend's key syntax.
func (b *state) Type(ctx context.Context, text string) error {
	return b.typeContext(ctx, text)
}

func (b *state) typeContext(ctx context.Context, text string) error {
	if err := b.admitInput(ctx, "keyboard"); err != nil {
		return err
	}
	ctx, cancel := b.gate.InputContext(ctx, contextutil.KeyboardPacingAllowance(b.KeyboardPacing(), text))
	defer cancel()
	b.gate.Tracef(ctx, "input", "type")
	started := time.Now()
	return b.singleInputAction(ctx, "type", "keyboard", started, func() error {
		return b.backend.Type(ctx, text)
	})
}

// LiteralOperation preserves the keyboard admission for empty, no-op text.
func LiteralOperation(text string) string {
	if text == "" {
		return "keyboard"
	}
	return "type-literal"
}

// TypeLiteral sends text as-is without interpreting key syntax, so arbitrary
// text (including braces and modifier characters) round-trips unchanged.
func (b *state) TypeLiteral(ctx context.Context, text string) error {
	operation := LiteralOperation(text)
	if err := b.admitInput(ctx, operation); err != nil {
		return err
	}
	ctx, cancel := b.gate.InputContext(ctx, contextutil.KeyboardPacingAllowance(b.KeyboardPacing(), text))
	defer cancel()
	b.gate.Tracef(ctx, "input", "type-literal")
	started := time.Now()
	return b.singleInputAction(ctx, "type-literal", operation, started, func() error {
		return b.backend.TypeLiteral(ctx, text)
	})
}

// PreflightLiteral checks the complete literal before independently guarded
// units are dispatched through the same keyboard backend.
func (b *state) PreflightLiteral(ctx context.Context, text string) error {
	operation := LiteralOperation(text)
	if err := b.admitInput(ctx, operation); err != nil {
		return err
	}
	if backend, ok := b.backend.(input.LiteralPreflighter); ok {
		operationCtx, cancel := b.operationContext(ctx)
		defer cancel()
		return b.gate.OperationError(operation, backend.PreflightLiteral(operationCtx, text))
	}
	return b.gate.OperationError(operation, capability.ErrUnsupported)
}

// GuardedType runs the final observation after input tracing and session
// admission. The boolean records that backend dispatch was attempted.
func (b *state) GuardedType(ctx context.Context, text string, literal bool, guard func(context.Context) error) (bool, error) {
	action, operation := "type", "keyboard"
	if literal {
		action, operation = "type-literal", LiteralOperation(text)
	}
	if err := b.admitInput(ctx, operation); err != nil {
		return false, err
	}
	dispatch := b.backend.Type
	if literal {
		dispatch = b.backend.TypeLiteral
	}
	ctx, cancel := b.gate.InputContext(ctx, contextutil.KeyboardPacingAllowance(b.KeyboardPacing(), text))
	defer cancel()
	b.gate.Tracef(ctx, "input", "%s", action)
	started := time.Now()
	var attempted atomic.Bool
	err := b.singleInputAction(ctx, action, operation, started, func() error {
		check := func(dispatchCtx context.Context) error {
			if err := guard(dispatchCtx); err != nil {
				return err
			}
			if err := dispatchCtx.Err(); err != nil {
				return err
			}
			if err := b.gate.EnsureOpen(); err != nil {
				return err
			}
			return nil
		}
		guarded := contextutil.WithKeyboardDispatchGuard(ctx, check)
		guarded = contextutil.WithKeyboardDispatchAttempt(guarded, func() { attempted.Store(true) })
		switch b.backend.(type) {
		case *input.XTestBackend, *input.WlVirtualBackend, *input.UinputBackend, *input.GnomeNativeBackend, *input.RemoteDesktopBackend:
			return dispatch(guarded, text)
		default:
			if err := contextutil.CheckKeyboardDispatch(guarded); err != nil {
				return err
			}
			return dispatch(ctx, text)
		}
	})
	return attempted.Load(), err
}

// MouseMove moves the pointer to screen coordinates x and y.
func (b *state) MouseMove(
	ctx context.Context,
	x int,
	y int,
) error {
	if err := b.admitInput(ctx, "pointer"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	b.gate.Tracef(ctx, "input", "mouse-move %d,%d", x, y)
	started := time.Now()
	return b.singleInputAction(ctx, "mouse-move", "pointer", started, func() error {
		if flusher, ok := b.backend.(interface {
			MouseMoveAndFlush(context.Context, int, int) error
		}); ok {
			return flusher.MouseMoveAndFlush(ctx, x, y)
		}
		if err := b.backend.MouseMove(ctx, x, y); err != nil {
			return err
		}
		return b.flushMotionRequests(ctx)
	})
}

// MouseMoveBy sends native relative motion when supported by the backend.
func (b *state) MouseMoveBy(ctx context.Context, dx, dy int) error {
	if err := b.admitInput(ctx, "pointer"); err != nil {
		return err
	}
	mover, ok := b.backend.(interface {
		MouseMoveBy(context.Context, int, int) error
	})
	if !ok {
		return b.gate.OperationError("pointer", input.ErrNotSupported)
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	b.gate.Tracef(ctx, "input", "mouse-move-relative %d,%d", dx, dy)
	return b.singleInputAction(ctx, "mouse-move-relative", "pointer", time.Now(), func() error {
		return mover.MouseMoveBy(ctx, dx, dy)
	})
}

// MouseClickCurrent clicks without moving the pointer.
func (b *state) MouseClickCurrent(ctx context.Context, button int) error {
	if err := b.admitInput(ctx, "click"); err != nil {
		return err
	}
	clicker, ok := b.backend.(interface {
		MouseClickCurrent(context.Context, int) error
	})
	if !ok {
		return b.gate.OperationError("click", input.ErrNotSupported)
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	b.gate.Tracef(ctx, "input", "mouse-click-current %d", button)
	return b.singleInputAction(ctx, "mouse-click-current", "click", time.Now(), func() error {
		return clicker.MouseClickCurrent(ctx, button)
	})
}

// MouseClick moves to x and y and clicks button.
func (b *state) MouseClick(
	ctx context.Context,
	x int,
	y int,
	button int,
) error {
	if checkErr := b.admitInput(ctx, "click"); checkErr != nil {
		return checkErr
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	b.gate.Tracef(ctx, "input", "mouse-click %d,%d,%d", x, y, button)
	started := time.Now()
	return b.singleInputAction(ctx, "mouse-click", "click", started, func() error {
		return b.backend.MouseClick(ctx, x, y, button)
	})
}

// MouseClickWindow dispatches through a backend that can check destination
// ownership at the press boundary.
func (o *Owner) MouseClickWindow(ctx context.Context, id string, point image.Point, button int, check func(context.Context) error) error {
	if o == nil || o.state == nil {
		return capability.ErrNilSession
	}
	if err := o.admitInput(ctx, "click"); err != nil {
		return err
	}
	backend, ok := o.backend.(*input.XTestBackend)
	if !ok {
		return o.gate.OperationError("click", input.ErrNotSupported)
	}
	ctx, cancel := o.operationContext(ctx)
	defer cancel()
	o.gate.Tracef(ctx, "input", "capture-click %s %d,%d,%d", id, point.X, point.Y, button)
	return o.singleInputAction(ctx, "capture-click", "click", time.Now(), func() error {
		return backend.MouseClickWindow(ctx, id, point.X, point.Y, button, check)
	})
}

func (b *state) DispatchOutput(ctx context.Context, target output.X11Target, gesture input.X11OutputGesture) (progress input.XTestDispatchProgress, err error) {
	if checkErr := b.admitInput(ctx, "pointer"); checkErr != nil {
		return progress, checkErr
	}
	backend, ok := b.backend.(*input.XTestBackend)
	if !ok {
		return progress, b.gate.OperationError("output gesture", input.ErrNotSupported)
	}
	err = b.singleInputAction(ctx, gesture.Action, "output gesture", time.Now(), func() error {
		var dispatchErr error
		progress, dispatchErr = backend.DispatchOutput(ctx, target, gesture)
		return dispatchErr
	})
	return progress, err
}

// ClickCenter clicks the center of rect with the primary button.
func (b *state) ClickCenter(
	ctx context.Context,
	rect image.Rectangle,
) error {
	return b.MouseClick(
		ctx,
		rect.Min.X+rect.Dx()/2,
		rect.Min.Y+rect.Dy()/2,
		1,
	)
}

// DoubleClick performs two primary-button clicks at x and y.
func (b *state) DoubleClick(
	ctx context.Context,
	x int,
	y int,
) (err error) {
	ctx = contextutil.Default(ctx)
	if checkErr := b.admitInput(ctx, "click"); checkErr != nil {
		return checkErr
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	started := time.Now()
	defer func() { err = b.recordInputReceipt("double-click", started, err) }()
	releaseNeeded := false
	defer func() {
		if releaseNeeded {
			cleanupErr := b.releaseButton(ctx, 1)
			if cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
	}()
	checkAuthority := func() error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return b.gate.EnsureOpen()
	}
	for click := range 2 {
		if checkErr := checkAuthority(); checkErr != nil {
			return checkErr
		}
		if click > 0 {
			// Wait out the gesture interval before a second press, then
			// recheck authority in case cancellation won during the wait.
			timer := time.NewTimer(20 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			if checkErr := checkAuthority(); checkErr != nil {
				return checkErr
			}
		}
		var start *motionPoint
		if click == 0 {
			start = &motionPoint{X: x, Y: y}
		}
		releaseNeeded, err = b.beginGesturePress(ctx, start, 1)
		if err != nil {
			return err
		}
		if err := b.gate.OperationError("click", b.backend.MouseUp(ctx, 1)); err != nil {
			return err
		}
		releaseNeeded = false
	}
	return checkAuthority()
}

func (b *state) beginGesturePress(ctx context.Context, start *motionPoint, button int) (bool, error) {
	if native, ok := b.backend.(interface {
		MouseDownAt(context.Context, int, int, int) error
	}); ok {
		// These backends own uncertain press cleanup themselves. A refusal
		// or cancellation while queued does not acquire a button.
		var err error
		if start == nil {
			err = b.backend.MouseDown(ctx, button)
		} else {
			err = native.MouseDownAt(ctx, start.X, start.Y, button)
		}
		return err == nil, b.gate.OperationError("click", err)
	}
	if start != nil {
		if err := b.gate.OperationError("pointer", b.backend.MouseMove(ctx, start.X, start.Y)); err != nil {
			return false, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := b.gate.EnsureOpen(); err != nil {
			return false, err
		}
	}
	err := b.backend.MouseDown(ctx, button)
	ownsRelease := !errors.Is(err, input.ErrButtonAlreadyHeld) && !errors.Is(err, contextutil.ErrInputNotDispatched)
	if start != nil && errors.Is(err, contextutil.ErrInputNotDispatched) {
		err = errors.Join(contextutil.ErrInputEffectsPossible, err)
	}
	return ownsRelease, b.gate.OperationError("click", err)
}

// MouseDown presses button without releasing it.
func (b *state) MouseDown(ctx context.Context, button int) error {
	if err := b.admitInput(ctx, "click"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	b.gate.Tracef(ctx, "input", "mouse-down %d", button)
	started := time.Now()
	return b.singleInputAction(ctx, "mouse-down", "click", started, func() error {
		return b.backend.MouseDown(ctx, button)
	})
}

// MouseUp releases button.
func (b *state) MouseUp(ctx context.Context, button int) error {
	if err := b.admitInput(ctx, "click"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	b.gate.Tracef(ctx, "input", "mouse-up %d", button)
	started := time.Now()
	return b.singleInputAction(ctx, "mouse-up", "click", started, func() error {
		return b.backend.MouseUp(ctx, button)
	})
}

// ScrollUp scrolls upward by clicks.
func (b *state) ScrollUp(ctx context.Context, clicks int) error {
	if err := b.admitInput(ctx, "scroll"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	started := time.Now()
	return b.singleInputAction(ctx, "scroll-up", "scroll", started, func() error {
		return b.backend.ScrollUp(ctx, clicks)
	})
}

// ScrollDown scrolls downward by clicks.
func (b *state) ScrollDown(ctx context.Context, clicks int) error {
	if err := b.admitInput(ctx, "scroll"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	started := time.Now()
	return b.singleInputAction(ctx, "scroll-down", "scroll", started, func() error {
		return b.backend.ScrollDown(ctx, clicks)
	})
}

// ScrollLeft scrolls left by clicks.
func (b *state) ScrollLeft(ctx context.Context, clicks int) error {
	if err := b.admitInput(ctx, "scroll"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	started := time.Now()
	return b.singleInputAction(ctx, "scroll-left", "scroll", started, func() error {
		return b.backend.ScrollLeft(ctx, clicks)
	})
}

// ScrollRight scrolls right by clicks.
func (b *state) ScrollRight(ctx context.Context, clicks int) error {
	if err := b.admitInput(ctx, "scroll"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	started := time.Now()
	return b.singleInputAction(ctx, "scroll-right", "scroll", started, func() error {
		return b.backend.ScrollRight(ctx, clicks)
	})
}

// PointerLocation returns the current pointer coordinates.
func (b *state) PointerLocation(ctx context.Context) (int, int, error) {
	if err := b.admitInput(ctx, "pointer-location"); err != nil {
		return 0, 0, err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	x, y, err := b.backend.PointerLocation(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, 0, errors.Join(ctxErr, b.gate.OperationError("pointer-location", err))
	}
	if openErr := b.gate.EnsureOpen(); openErr != nil {
		return 0, 0, errors.Join(openErr, b.gate.OperationError("pointer-location", err))
	}
	return x, y, b.gate.OperationError("pointer-location", err)
}

// PointerCoordinateSpace reports the absolute coordinate space accepted by
// the active input backend. It is optional: backends without authoritative
// scale/provenance metadata return capability.ErrUnsupported so callers cannot mistake a
// browser CSS coordinate for a physical pointer coordinate.
func (b *state) PointerCoordinateSpace(ctx context.Context) (input.CoordinateSpaceInfo, error) {
	return observeInput(ctx, b, "pointer-coordinate-space", func(ctx context.Context) (input.CoordinateSpaceInfo, error) {
		reporter, ok := b.backend.(input.PointerCoordinateSpaceReporter)
		if !ok {
			return input.CoordinateSpaceInfo{}, input.ErrNotSupported
		}
		return reporter.PointerCoordinateSpace(ctx)
	})
}

// Sync flushes pending input when the backend supports synchronization.
func (b *state) Sync(ctx context.Context) error {
	if err := b.admitInput(ctx, "sync"); err != nil {
		return err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if backend, ok := b.backend.(input.Syncer); ok {
		err := b.gate.OperationError("sync", backend.Sync(ctx))
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(ctxErr, err)
		}
		if openErr := b.gate.EnsureOpen(); openErr != nil {
			return errors.Join(openErr, err)
		}
		return err
	}
	return b.gate.OperationError("sync", capability.ErrUnsupported)
}

func (b *state) releaseButton(ctx context.Context, button int) error {
	// A press can be dispatched before an error reaches the caller. Give its
	// release a short independent deadline, even after caller cancellation.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	return b.gate.OperationError("click", b.backend.MouseUp(cleanupCtx, button))
}

// DragAndDrop drags the primary button from (x1, y1) to (x2, y2).
func (b *state) DragAndDrop(ctx context.Context, x1, y1, x2, y2 int) error {
	return b.dragPoints(ctx, []motionPoint{{X: x1, Y: y1}, {X: x2, Y: y2}}, 0, 1)
}

//nolint:gocyclo // Keep explicit authority and owned-button cleanup checks.
func (b *state) dragPoints(ctx context.Context, points []motionPoint, duration time.Duration, button int) (err error) {
	ctx = contextutil.Default(ctx)
	if checkErr := b.admitInput(ctx, "drag"); checkErr != nil {
		return checkErr
	}
	ctx, cancel := b.motionContext(ctx, duration)
	defer cancel()
	started := time.Now()
	defer func() { err = b.recordInputReceipt("drag-and-drop", started, err) }()
	if duration > 0 {
		if checkErr := b.validateMotionSpace(ctx); checkErr != nil {
			return checkErr
		}
	}
	if checkErr := b.validateMotionPoints(ctx, points); checkErr != nil {
		return checkErr
	}
	if checkErr := ctx.Err(); checkErr != nil {
		return checkErr
	}
	if checkErr := b.gate.EnsureOpen(); checkErr != nil {
		return checkErr
	}
	releaseNeeded, pressErr := b.beginGesturePress(ctx, &points[0], button)
	defer func() {
		if releaseNeeded {
			if cleanupErr := b.releaseButton(ctx, button); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
		if (pressErr == nil || releaseNeeded) && errors.Is(err, contextutil.ErrInputNotDispatched) {
			err = errors.Join(contextutil.ErrInputEffectsPossible, err)
		}
	}()
	if pressErr != nil {
		return pressErr
	}
	if checkErr := ctx.Err(); checkErr != nil {
		return checkErr
	}
	if checkErr := b.gate.EnsureOpen(); checkErr != nil {
		return checkErr
	}
	if checkErr := b.sendMotion(ctx, points, duration, 1); checkErr != nil {
		return checkErr
	}
	if checkErr := b.gate.OperationError("click", b.backend.MouseUp(ctx, button)); checkErr != nil {
		return checkErr
	}
	releaseNeeded = false
	if checkErr := b.flushMotionRequests(ctx); checkErr != nil {
		return checkErr
	}
	if checkErr := ctx.Err(); checkErr != nil {
		return checkErr
	}
	if checkErr := b.gate.EnsureOpen(); checkErr != nil {
		return checkErr
	}
	return nil
}

// observeInput preserves cancellation and session authority around native observations.
func observeInput[T interface{ Validate() error }](ctx context.Context, b *state, operation string, observe func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := b.admitInput(ctx, operation); err != nil {
		return zero, err
	}
	ctx, cancel := b.operationContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	result, err := observe(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return zero, errors.Join(ctxErr, b.gate.OperationError(operation, err))
	}
	if openErr := b.gate.EnsureOpen(); openErr != nil {
		return zero, errors.Join(openErr, b.gate.OperationError(operation, err))
	}
	if err != nil {
		return zero, b.gate.OperationError(operation, err)
	}
	if err := result.Validate(); err != nil {
		return zero, b.gate.OperationError(operation, err)
	}
	return result, nil
}

// ObservePointer returns an authoritative position and its provider-native units.
// It never falls back to another capability or to remembered injection targets.
func (b *state) ObservePointer(ctx context.Context) (input.PointerObservation, error) {
	return observeInput(ctx, b, "pointer-location", func(ctx context.Context) (input.PointerObservation, error) {
		observer, ok := b.backend.(input.PointerObserver)
		if !ok {
			return input.PointerObservation{}, input.ErrNotSupported
		}
		return observer.ObservePointer(ctx)
	})
}

type motionPoint = motion.Point

// validateMotionSpace uses the existing Session-authorized coordinate
// provenance reader. Smooth operations never guess whether coordinates are
// logical or physical; the caller supplies units in this proven backend space.
func (b *state) validateMotionSpace(ctx context.Context) error {
	if backend, ok := b.backend.(*input.XTestBackend); ok && contextutil.PersistentInput(ctx) {
		// XTEST on this connection observes and sends in the same root pixels.
		observation, err := backend.ObservePointer(ctx)
		if err != nil {
			return err
		}
		if observation.CoordinateSpace.Kind != input.PointerCoordinateSpaceRootPixels {
			return input.ErrNotSupported
		}
		return nil
	}
	_, err := b.PointerCoordinateSpace(ctx)
	return err
}

func (b *state) validateMotionPoints(ctx context.Context, points []motionPoint) error {
	if v, ok := b.backend.(input.PointerTargetValidator); ok {
		for _, p := range points {
			if err := v.ValidatePointerTarget(ctx, p.X, p.Y); err != nil {
				return contextutil.InputNotDispatched(ctx, b.gate.OperationError("pointer", err))
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := b.gate.EnsureOpen(); err != nil {
				return err
			}
		}
	}
	return nil
}
func (b *state) motionContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return b.gate.InputContext(ctx, d)
}

//nolint:gocyclo // Per-frame timing, cancellation and session authority are explicit.
func (b *state) sendMotion(ctx context.Context, points []motionPoint, d time.Duration, first int) error {
	started := time.Now()
	last := len(points) - 1
	for i := first; i <= last; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := b.gate.EnsureOpen(); err != nil {
			return err
		}
		if d > 0 && i > 0 {
			due := started.Add(time.Duration(i) * d / time.Duration(last))
			if i < last && time.Now().After(due.Add(d/time.Duration(last))) {
				continue
			}
			if wait := time.Until(due); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := b.gate.EnsureOpen(); err != nil {
			return err
		}
		if err := b.gate.OperationError("pointer", b.backend.MouseMove(ctx, points[i].X, points[i].Y)); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := b.gate.EnsureOpen(); err != nil {
			return err
		}
	}
	return b.flushMotionRequests(ctx)
}

// flushMotionRequests is a backend-specific protocol delivery barrier. It
// deliberately does not imply that any target application consumed the input.
func (b *state) flushMotionRequests(ctx context.Context) error {
	flusher, ok := b.backend.(interface{ FlushMotionRequests(context.Context) error })
	if !ok {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.gate.EnsureOpen(); err != nil {
		return err
	}
	if err := b.gate.OperationError("pointer", flusher.FlushMotionRequests(ctx)); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.gate.EnsureOpen()
}

// MouseMoveSmooth moves from an explicit start, or the reported pointer position.
// Unknown pointer origins fail rather than using a guessed location.
func (b *state) MouseMoveSmooth(ctx context.Context, start *image.Point, end image.Point, o input.MotionOptions) (err error) {
	if checkErr := input.ValidateMotionOptions(o); checkErr != nil {
		return checkErr
	}
	if o.Duration == 0 {
		return b.MouseMove(ctx, end.X, end.Y)
	}
	if checkErr := b.admitInput(ctx, "pointer"); checkErr != nil {
		return checkErr
	}
	ctx = contextutil.Default(ctx)
	ctx, cancel := b.motionContext(ctx, o.Duration)
	defer cancel()
	begun := time.Now()
	defer func() { err = b.recordInputReceipt("mouse-move-smooth", begun, err) }()
	if checkErr := ctx.Err(); checkErr != nil {
		return checkErr
	}
	if checkErr := b.validateMotionSpace(ctx); checkErr != nil {
		return checkErr
	}
	if start == nil {
		if checkErr := b.admitInput(ctx, "pointer-location"); checkErr != nil {
			return checkErr
		}
		var x, y int
		x, y, err = b.backend.PointerLocation(ctx)
		if err != nil {
			return b.gate.OperationError("pointer-location", err)
		}
		if checkErr := ctx.Err(); checkErr != nil {
			return checkErr
		}
		if checkErr := b.gate.EnsureOpen(); checkErr != nil {
			return checkErr
		}
		start = &image.Point{X: x, Y: y}
	}
	points := motion.Samples(motionPoint{X: start.X, Y: start.Y}, motionPoint{X: end.X, Y: end.Y}, o)
	if checkErr := b.validateMotionPoints(ctx, points); checkErr != nil {
		return checkErr
	}
	if checkErr := ctx.Err(); checkErr != nil {
		return checkErr
	}
	if checkErr := b.gate.EnsureOpen(); checkErr != nil {
		return checkErr
	}
	if points[0] == points[len(points)-1] {
		return nil
	}
	return b.sendMotion(ctx, points, o.Duration, 0)
}

// DragAndDropSmooth shares the direct drag's button ownership and cleanup.
func (b *state) DragAndDropSmooth(ctx context.Context, start, end image.Point, o input.MotionOptions) error {
	return b.DragAndDropWithButton(ctx, start, end, 1, o)
}

// DragAndDropWithButton performs a direct or timed drag with the chosen button.
func (b *state) DragAndDropWithButton(ctx context.Context, start, end image.Point, button int, o input.MotionOptions) error {
	if button < 1 || button > 3 {
		return fmt.Errorf("drag button must be 1 (left), 2 (middle), or 3 (right)")
	}
	if checkErr := input.ValidateMotionOptions(o); checkErr != nil {
		return checkErr
	}
	// An identical-origin drag is an immediate press/release gesture,
	// regardless of the requested duration. It owns no timed movement.
	if o.Duration == 0 {
		return b.dragPoints(ctx, []motionPoint{{X: start.X, Y: start.Y}, {X: end.X, Y: end.Y}}, 0, button)
	}
	if start == end {
		return b.dragPoints(ctx, []motionPoint{{X: start.X, Y: start.Y}}, 0, button)
	}
	points := motion.Samples(motionPoint{X: start.X, Y: start.Y}, motionPoint{X: end.X, Y: end.Y}, o)
	return b.dragPoints(ctx, points, o.Duration, button)
}

const inputReceiptHistoryLimit = 32

func (b *state) recordInputReceipt(operation string, started time.Time, err error) error {
	if b == nil {
		return err
	}
	receipt := input.ActionReceipt{
		Operation:   operation,
		Dispatch:    inputDispatchResult(err),
		StartedAt:   started.UTC(),
		CompletedAt: time.Now().UTC(),
	}
	// The input backend is fixed for the life of the session. Resolving its
	// metadata on every key, click, scroll, and type action is unnecessary:
	// only diagnostic snapshots consume the mechanism field.
	if err != nil {
		receipt.FailureClass = inputFailureClass(err)
	}

	b.receiptMu.Lock()
	b.receiptSeq++
	receipt.Sequence = b.receiptSeq
	if len(b.receiptTrail) == inputReceiptHistoryLimit {
		index := (b.receiptSeq - 1) % inputReceiptHistoryLimit
		b.receiptTrail[index] = receipt
	} else {
		b.receiptTrail = append(b.receiptTrail, receipt)
	}
	b.receiptMu.Unlock()
	return err
}

func (b *state) recentInputReceipts() []input.ActionReceipt {
	if b == nil {
		return nil
	}
	b.receiptMu.Lock()
	var receipts []input.ActionReceipt
	if len(b.receiptTrail) == inputReceiptHistoryLimit {
		oldest := b.receiptSeq % inputReceiptHistoryLimit
		receipts = make([]input.ActionReceipt, 0, inputReceiptHistoryLimit)
		receipts = append(receipts, b.receiptTrail[oldest:]...)
		receipts = append(receipts, b.receiptTrail[:oldest]...)
	} else {
		receipts = append(receipts, b.receiptTrail...)
	}
	b.receiptMu.Unlock()

	if len(receipts) > 0 && b.gate != nil {
		mechanism := b.gate.Mechanism()
		for i := range receipts {
			receipts[i].Mechanism = mechanism
		}
	}
	return receipts
}

func inputDispatchResult(err error) string {
	switch {
	case err == nil:
		return "accepted"
	case errors.Is(err, capability.ErrInvalidArgument), errors.Is(err, capability.ErrUnsupported), errors.Is(err, input.ErrNotSupported):
		return "not-sent"
	default:
		return "unknown"
	}
}

func inputFailureClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline-exceeded"
	case errors.Is(err, capability.ErrInvalidArgument), errors.Is(err, capability.ErrUnsupported), errors.Is(err, input.ErrNotSupported):
		return "rejected-before-dispatch"
	default:
		return "operation-failed"
	}
}

// Admission is the injection-specific session boundary. It cannot obtain
// other backends or alter session ownership.
type Admission interface {
	capability.BackendAuthority
	InputContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	Tracef(ctx context.Context, component, format string, args ...any)
	Mechanism() string
}

// Owner holds the session-owned state; only the composition boundary receives it.
type Owner struct{ *state }

// Handle references private state, and does not expose Owner's lifecycle methods.
type Handle struct{ *state }

func New(gate Admission, backend input.Inputter) *Owner {
	return &Owner{&state{gate: gate, backend: backend, keyboardDelay: input.KeyboardPacing(backend)}}
}
func (o *Owner) Handle() Handle {
	if o == nil {
		return Handle{}
	}
	return Handle{o.state}
}
func (o *Owner) Install(backend input.Inputter) {
	o.backend = backend
	o.keyboardDelay = input.KeyboardPacing(backend)
}
func (o *Owner) Close() error {
	if o == nil {
		return nil
	}
	return o.close()
}
func (o *Owner) CheckAvailable(operation string) error {
	if o == nil {
		return capability.ErrNilSession
	}
	return o.checkAvailable(operation)
}
func (o *Owner) RecentInputReceipts() []input.ActionReceipt {
	if o == nil {
		return nil
	}
	return o.recentInputReceipts()
}
func (o *Owner) RecordInputReceipt(operation string, started time.Time, err error) error {
	if o == nil {
		return err
	}
	return o.recordInputReceipt(operation, started, err)
}
func (o *Owner) SendMotion(ctx context.Context, points []motion.Point, d time.Duration, first int) error {
	return o.sendMotion(ctx, points, d, first)
}
func (o *Owner) DragPoints(ctx context.Context, points []motion.Point, d time.Duration) error {
	return o.dragPoints(ctx, points, d, 1)
}

const ReceiptHistoryLimit = inputReceiptHistoryLimit
