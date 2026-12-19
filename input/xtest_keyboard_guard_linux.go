package input

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
	"github.com/nskaggs/perfuncted/v2/window"
)

// withExpectedKeyboardRecipient orders other X11 clients' focus changes
// around core focus validation and one key unit. The isolated wire connection
// can be aborted without closing the normal input backend. Server-local focus
// changes and keyboard grabs can still affect recipient delivery.
func (b *XTestBackend) withExpectedKeyboardRecipient(ctx context.Context, text string, dispatch func(*XTestBackend, context.Context, string) error) error {
	target := contextutil.ExpectedKeyboardRecipient(ctx)
	if target.NativeID == "" {
		return dispatch(b, ctx, text)
	}
	if target.Backend != "x11" || b.display == "" {
		return errors.Join(contextutil.ErrKeyboardRecipientUnverified, unsupportedError("xtest", "expected focus is not from the X11 session"))
	}
	var verifier *window.X11RecipientVerifier
	conn, err := b.openGuardedConnection(ctx, func(conn *x11.XgbConnection) error {
		var setupErr error
		verifier, setupErr = window.NewX11RecipientVerifier(conn, b.root)
		return setupErr
	})
	if err != nil {
		return err
	}
	defer conn.Abort()
	// Re-observe through the window manager before acquiring the server grab.
	// The callback may query a different connection and must run outside it.
	if err := contextutil.KeyboardDispatchGuard(ctx)(ctx); err != nil {
		return err
	}
	wire := &XTestBackend{conn: conn, root: b.root, display: b.display, heldKeys: maps.Clone(b.heldKeys)}
	b.heldMu.Lock()
	wire.heldMods = maps.Clone(b.heldMods)
	b.heldMu.Unlock()
	wire.persistent.active = true
	identity := window.Info{NativeID: target.NativeID, AppID: target.AppID, Class: target.Class, PID: target.PID}
	sectionErr := conn.GuardedServerSection(ctx, func(section context.Context) error {
		if err := verifier.CheckKeyboard(section, identity); err != nil {
			return errors.Join(contextutil.ErrKeyboardRecipientUnverified, err)
		}
		checked := contextutil.WithKeyboardDispatchGuard(section, contextutil.ErrorWithCause)
		return dispatch(wire, checked, text)
	})
	if wire.persistent.keys != [256]bool{} {
		conn.Abort()
		return errors.Join(sectionErr, wire.releaseGuardedKeyboardHolds(ctx))
	}
	if sectionErr != nil {
		return sectionErr
	}
	// Pacing is between resolved units so a sleeping caller does not hold the
	// server grab. The unguarded backend retains its configured tap pacing.
	return sleepContext(ctx, b.delay)
}

// Release only the operation's recorded keys on a new connection. The
// dispatch connection may have been aborted to bound the server grab.
func (b *XTestBackend) releaseGuardedKeyboardHolds(parent context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 100*time.Millisecond)
	defer cancel()
	conn, err := b.openGuardedConnection(ctx, func(*x11.XgbConnection) error { return nil })
	if err != nil {
		return fmt.Errorf("input/xtest: open guarded keyboard cleanup connection: %w", err)
	}
	defer conn.Abort()
	stop := context.AfterFunc(ctx, conn.Abort)
	defer stop()
	b.conn = conn
	return b.releasePersistentHolds(ctx)
}
