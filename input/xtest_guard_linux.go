package input

import (
	"context"
	"fmt"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// XTestDispatchProgress records the highest stage a guarded operation could
// have reached. A button request may have been processed when its reply fails.
type XTestDispatchProgress struct {
	Moved          bool `json:"moved"`
	ConfirmedMoves int  `json:"confirmed_moves"`
	ButtonAttempt  bool `json:"button_attempted"`
	CompletedTaps  int  `json:"completed_taps"`
}

func (b *XTestBackend) openGuardedConnection(ctx context.Context, setup func(*x11.XgbConnection) error) (*x11.XgbConnection, error) {
	bounded, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	return x11.OpenInlineRootWithSetup(bounded, b.display, func(conn *x11.XgbConnection) error {
		root, ok := conn.DefaultRootGeometry()
		if !ok || root.Root != b.root {
			return fmt.Errorf("input/xtest: X11 root changed: %w", ErrNotSupported)
		}
		if err := conn.InitXTest(); err != nil {
			return err
		}
		return setup(conn)
	})
}

// Cleanup may use a fresh connection after a timeout retired the dispatch
// connection. It can only release, and never repeats a possible press.
func (b *XTestBackend) releaseGuardButton(parent context.Context, button int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 100*time.Millisecond)
	defer cancel()
	conn, err := b.openGuardedConnection(ctx, func(*x11.XgbConnection) error { return nil })
	if err != nil {
		return fmt.Errorf("X11 could not confirm button release: %w", err)
	}
	defer conn.Abort()
	stop := context.AfterFunc(ctx, conn.Abort)
	defer stop()
	if err := conn.FakeInputChecked(xproto.ButtonRelease, byte(button), xproto.TimeCurrentTime, b.root, 0, 0, 0).Check(); err != nil {
		return fmt.Errorf("X11 could not confirm button release: %w", err)
	}
	return nil
}
