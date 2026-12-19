package input

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// The journal covers both explicit holds and transient input whose release
// acknowledgement may have been lost. The operation gate owns the journal.
type xTestPersistentState struct {
	active  bool
	retired atomic.Bool
	keys    [256]bool
	buttons [8]bool
}

func (s *xTestPersistentState) begin(ctx context.Context, connection x11.Connection) func() {
	s.active = true
	conn, ok := connection.(*x11.XgbConnection)
	if !ok || s.retired.Load() {
		return func() { s.active = false }
	}
	finished, interrupted := make(chan struct{}), make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		grace := time.NewTimer(150 * time.Millisecond)
		defer grace.Stop()
		select {
		case <-finished:
		case <-grace.C:
			s.retired.Store(true)
			conn.Abort()
		}
	})
	return func() {
		close(finished)
		if !stop() {
			<-interrupted
		}
		s.active = false
	}
}

func (s *xTestPersistentState) record(event, detail byte, confirmed bool) {
	switch event {
	case xproto.KeyPress:
		s.keys[detail] = true
	case xproto.KeyRelease:
		if confirmed {
			s.keys[detail] = false
		}
	case xproto.ButtonPress, xproto.ButtonRelease:
		if int(detail) < len(s.buttons) && (event == xproto.ButtonPress || confirmed) {
			s.buttons[detail] = event == xproto.ButtonPress
		}
	}
}

func (b *XTestBackend) releasePersistentHolds(ctx context.Context) error {
	if b.persistent.retired.Load() {
		return errors.Join(errXTestBackendClosed, errors.New("input/xtest: original input connection retired; cannot confirm outstanding releases"))
	}
	b.heldMu.Lock()
	defer b.heldMu.Unlock()
	var result error
	for _, modifier := range []bool{false, true} {
		for code, held := range b.persistent.keys {
			if err := ctx.Err(); err != nil {
				return errors.Join(result, err)
			}
			key := xproto.Keycode(code)
			if !held || b.modCodes[key] != modifier {
				continue
			}
			if err := b.keyUpKC(key); err != nil {
				result = errors.Join(result, err)
				continue
			}
			b.persistent.keys[code] = false
			delete(b.heldKeys, key)
			delete(b.heldMods, key)
		}
	}
	for button, held := range b.persistent.buttons {
		if err := ctx.Err(); err != nil {
			return errors.Join(result, err)
		}
		if !held {
			continue
		}
		if err := b.dispatchMouseButton(xproto.ButtonRelease, button); err != nil {
			result = errors.Join(result, err)
			continue
		}
		b.persistent.buttons[button] = false
		b.heldButtons &^= 1 << button
	}
	return result
}
