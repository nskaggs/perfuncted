package x11

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// GuardedServerSection bounds grab acquisition, observations, dispatch and
// release together. The callback can only use this connection and must not
// wait for another X11 client. A stalled section closes the connection so the
// server can release the grab. Callers must provide a dedicated connection.
func (c *XgbConnection) GuardedServerSection(ctx context.Context, run func(context.Context) error) error {
	return guardedServerSection(ctx, c.conn, c.Abort, run)
}

// GuardedServerSection applies the same bounded grab to a dedicated wire connection.
func GuardedServerSection(ctx context.Context, conn *xgb.Conn, run func(context.Context) error) error {
	return guardedServerSection(ctx, conn, conn.Abort, run)
}

func guardedServerSection(ctx context.Context, conn *xgb.Conn, abort func(), run func(context.Context) error) (result error) {
	const maxSection = 75 * time.Millisecond
	ctx, cancel := context.WithTimeout(ctx, maxSection)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		abort()
		close(interrupted)
	})
	defer func() {
		if !stop() {
			<-interrupted
			result = errors.Join(result, context.Cause(ctx))
		}
	}()
	if err := xproto.GrabServerChecked(conn).Check(); err != nil {
		abort()
		return fmt.Errorf("X11 guarded dispatch could not acquire the server grab: %w", err)
	}
	defer func() {
		if err := xproto.UngrabServerChecked(conn).Check(); err != nil {
			abort()
			result = errors.Join(result, fmt.Errorf("X11 guarded dispatch could not confirm grab release: %w", err))
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	return run(ctx)
}

// InputFocus reads the core X11 focus on the dispatch connection.
func (c *XgbConnection) InputFocus() (xproto.Window, error) {
	reply, err := xproto.GetInputFocus(c.conn).Reply()
	if err != nil {
		return 0, err
	}
	if reply == nil {
		return 0, errors.New("X11 input focus reply is missing")
	}
	return reply.Focus, nil
}

// CheckPointerGrab detects an existing active core pointer grab. It probes
// and immediately releases its own grab within the guarded server section.
// Passive grabs and other devices can still affect delivery.
func (c *XgbConnection) CheckPointerGrab(root xproto.Window) error {
	state, err := c.QueryPointer(root).Reply()
	const buttons = xproto.KeyButMaskButton1 | xproto.KeyButMaskButton2 | xproto.KeyButMaskButton3 | xproto.KeyButMaskButton4 | xproto.KeyButMaskButton5
	if err != nil || state == nil || !state.SameScreen || state.Mask&buttons != 0 {
		return errors.Join(errors.New("X11 core pointer has a button down or is unavailable"), err)
	}
	reply, err := xproto.GrabPointer(c.conn, false, root, 0, xproto.GrabModeAsync, xproto.GrabModeAsync, 0, 0, xproto.TimeCurrentTime).Reply()
	if err != nil {
		return err
	}
	if reply == nil || reply.Status != xproto.GrabStatusSuccess {
		return errors.New("X11 core pointer is already grabbed or unavailable")
	}
	if err := xproto.UngrabPointerChecked(c.conn, xproto.TimeCurrentTime).Check(); err != nil {
		c.Abort()
		return err
	}
	return nil
}
