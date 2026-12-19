package input

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math/bits"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
	"github.com/nskaggs/perfuncted/v2/output"
)

// X11OutputGesture requests a move, click, drag or scroll in native root
// pixels. A drag has two or more points. All other gestures have one point.
// Scroll uses X11 wheel details 4 through 7 and a positive Taps count.
type X11OutputGesture struct {
	Action   string
	Points   []image.Point
	Button   int
	Taps     int
	Interval time.Duration
}

func (g X11OutputGesture) validate(target output.X11Target) error {
	if len(g.Points) == 0 || len(g.Points) > 121 || g.Interval < 0 || g.Interval > time.Second {
		return fmt.Errorf("input/xtest: invalid guarded gesture duration or path")
	}
	for _, p := range g.Points {
		if err := validateXTestCoordinates(p.X, p.Y); err != nil || !p.In(target.Bounds) || !p.In(target.RootBounds) {
			return fmt.Errorf("input/xtest: invalid guarded gesture point %v: %w", p, errors.Join(output.ErrX11TargetChanged, err))
		}
	}
	return g.validateAction()
}

func (g X11OutputGesture) validateAction() error { //nolint:gocyclo // Validate the independent fields of each supported gesture together.
	switch g.Action {
	case "move":
		if len(g.Points) == 1 && g.Button == 0 && g.Taps == 0 && g.Interval == 0 {
			return nil
		}
	case "click":
		if len(g.Points) == 1 && g.Taps == 0 && g.Interval == 0 {
			return validateMouseButton("input/xtest", g.Button)
		}
	case "drag":
		if len(g.Points) >= 2 && g.Taps == 0 {
			return validateMouseButton("input/xtest", g.Button)
		}
	case "scroll":
		if len(g.Points) == 1 && g.Button >= 4 && g.Button <= 7 && g.Taps > 0 && g.Interval == 0 {
			return validateScrollClicks(g.Taps)
		}
	}
	return fmt.Errorf("input/xtest: invalid guarded %q gesture", g.Action)
}

// DispatchOutput revalidates the target and dispatches on one X11 connection
// per bounded server section. Long gestures release the server between
// batches. A partial result is returned alongside errors and is never retried.
// Physical pointer movement and server-internal changes are independent of the
// ordering of ordinary X11 requests. Application delivery is not guaranteed.
func (b *XTestBackend) DispatchOutput(ctx context.Context, target output.X11Target, g X11OutputGesture) (XTestDispatchProgress, error) {
	return b.dispatchOutput(ctx, target, g, nil)
}

func (b *XTestBackend) dispatchOutput(ctx context.Context, target output.X11Target, g X11OutputGesture, beforeInput func()) (XTestDispatchProgress, error) {
	var progress XTestDispatchProgress
	if err := g.validate(target); err != nil {
		return progress, err
	}
	if b == nil || b.display == "" || b.display != target.Display {
		return progress, output.ErrX11TargetChanged
	}
	dispatchErr := b.withOperation(ctx, func(ctx context.Context) error {
		if b.holdsButton(g.Button) {
			return ErrButtonAlreadyHeld
		}
		conn, err := b.openGuardedConnection(ctx, func(conn *x11.XgbConnection) error { return conn.InitRandR() })
		if err != nil {
			return err
		}
		defer conn.Abort()
		return b.runOutputGesture(ctx, conn, target, g, &progress, beforeInput)
	})
	return progress, dispatchErr
}

func (b *XTestBackend) runOutputGesture(ctx context.Context, conn *x11.XgbConnection, target output.X11Target, g X11OutputGesture, progress *XTestDispatchProgress, beforeInput func()) (result error) { //nolint:gocyclo // Keep each revalidation, move and button step visibly within the same server section.
	wire := &XTestBackend{conn: conn, root: b.root}
	var releaseNeeded bool
	var dragButtonMask uint16
	defer func() {
		if releaseNeeded {
			conn.Abort()
			result = errors.Join(result, b.releaseGuardButton(ctx, g.Button))
		}
	}()
	count := max(len(g.Points), g.Taps)
	for step := range count {
		if step != 0 && g.Interval != 0 {
			timer := time.NewTimer(g.Interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return contextutil.ErrorWithCause(ctx)
			case <-timer.C:
			}
		}
		point := g.Points[min(len(g.Points)-1, step)]
		err := conn.GuardedServerSection(ctx, func(ctx context.Context) error {
			current, inventoryErr := output.ReadX11Targets(ctx, conn, b.display)
			if inventoryErr != nil {
				return inventoryErr
			}
			points := g.Points
			if step != 0 {
				points = []image.Point{point}
			}
			if err := target.ValidatePoints(current, points...); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if g.Action != "drag" || step == 0 {
				if err := conn.CheckPointerGrab(b.root); err != nil {
					return err
				}
			} else {
				buttonMask, err := guardedDragButtonMask(conn, b.root)
				if err != nil {
					return err
				}
				if buttonMask&dragButtonMask == 0 {
					releaseNeeded = false
					return fmt.Errorf("input/xtest: expected drag button %d is no longer held", g.Button)
				}
			}
			if beforeInput != nil && step == 0 {
				beforeInput()
			}
			if g.Action != "scroll" || step == 0 {
				progress.Moved = true
				if err := wire.mouseMove(ctx, point.X, point.Y, false); err != nil {
					return err
				}
			}
			pointer, err := conn.QueryPointer(b.root).Reply()
			if err != nil || pointer == nil || !pointer.SameScreen || int(pointer.RootX) != point.X || int(pointer.RootY) != point.Y {
				return errors.Join(output.ErrX11TargetChanged, err)
			}
			if g.Action != "scroll" || step == 0 {
				progress.ConfirmedMoves++
			}
			if g.Action == "move" {
				return nil
			}
			if g.Action != "drag" || step != 0 {
				return guardedOutputButton(ctx, wire, g, step, count, progress, &releaseNeeded)
			}
			if pointer.Mask&xTestCoreButtons != 0 {
				return errors.New("input/xtest: pointer button state changed before drag press")
			}
			if err := guardedOutputButton(ctx, wire, g, step, count, progress, &releaseNeeded); err != nil {
				return err
			}
			// XTEST injects a physical button number. Observe the logical button
			// reported by the server before another client can change it.
			var maskErr error
			dragButtonMask, maskErr = guardedDragButtonMask(conn, b.root)
			if maskErr != nil || bits.OnesCount16(dragButtonMask) != 1 {
				return errors.Join(errors.New("input/xtest: cannot identify the drag logical core button"), maskErr)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

const xTestCoreButtons = xproto.KeyButMaskButton1 | xproto.KeyButMaskButton2 | xproto.KeyButMaskButton3 | xproto.KeyButMaskButton4 | xproto.KeyButMaskButton5

func guardedDragButtonMask(conn *x11.XgbConnection, root xproto.Window) (uint16, error) {
	pointer, err := conn.QueryPointer(root).Reply()
	if err != nil || pointer == nil || !pointer.SameScreen {
		return 0, errors.Join(errors.New("input/xtest: cannot verify drag button state"), err)
	}

	return pointer.Mask & xTestCoreButtons, nil
}

func guardedOutputButton(ctx context.Context, wire *XTestBackend, g X11OutputGesture, step, count int, progress *XTestDispatchProgress, releaseNeeded *bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case g.Action != "drag":
		progress.ButtonAttempt = true
		press, release := wire.checkedTap(wire.conn, xproto.ButtonPress, xproto.ButtonRelease, byte(g.Button))
		*releaseNeeded = release != nil
		if press == nil && release == nil {
			progress.CompletedTaps++
		}
		return errors.Join(press, release)
	case step == 0:
		progress.ButtonAttempt, *releaseNeeded = true, true
		return wire.mouseButton(ctx, xproto.ButtonPress, g.Button)
	case step == count-1:
		if err := wire.mouseButton(ctx, xproto.ButtonRelease, g.Button); err != nil {
			return err
		}
		*releaseNeeded = false
	}
	return nil
}
