package window

import (
	"context"
	"errors"
	"fmt"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// ErrX11RecipientIdentity reports a stale or unavailable window identity.
var (
	ErrX11RecipientIdentity = errors.New("window/x11: expected window identity changed")
)

// X11RecipientVerifier borrows the guarded input connection. Only that
// connection is used for the identity and focus checks.
type X11RecipientVerifier struct {
	state *X11Backend
	conn  *x11.XgbConnection
}

// NewX11RecipientVerifier prepares recipient checks on the supplied X11 connection.
func NewX11RecipientVerifier(conn *x11.XgbConnection, root xproto.Window) (*X11RecipientVerifier, error) {
	s := &X11Backend{conn: conn, root: root}
	for _, atom := range []struct {
		name string
		dest *xproto.Atom
	}{
		{"_NET_ACTIVE_WINDOW", &s.atomNetActiveWindow},
		{"_NET_WM_PID", &s.atomNetWMPID},
	} {
		reply, err := conn.InternAtom(true, uint16(len(atom.name)), atom.name).Reply()
		if err != nil || reply == nil {
			return nil, fmt.Errorf("window/x11: read %s: %w", atom.name, errors.Join(ErrNotSupported, err))
		}
		*atom.dest = reply.Atom
	}
	return &X11RecipientVerifier{state: s, conn: conn}, nil
}

// CheckKeyboard validates a mapped client's identity, the window manager's
// focus advertisement and native core focus on the sending connection.
func (v *X11RecipientVerifier) CheckKeyboard(ctx context.Context, expected Info) error {
	id, err := x11WindowID(expected.NativeID)
	if err != nil {
		return err
	}
	if err := v.state.checkX11RecipientIdentity(id, expected); err != nil {
		return err
	}
	return v.checkActive(ctx, id)
}

func (v *X11RecipientVerifier) checkActive(ctx context.Context, id xproto.Window) error {
	s := v.state
	active, err := readActiveWindow(s.requestActiveWindow())
	if err != nil || active != id {
		return fmt.Errorf("window/x11: expected window is not active: %w", errors.Join(ErrNotSupported, err))
	}
	return checkX11CoreFocus(ctx, v.conn, s.root, id)
}

func (s *X11Backend) checkX11RecipientIdentity(id xproto.Window, expected Info) error {
	attrs, err := s.conn.GetWindowAttributes(id).Reply()
	if err != nil || attrs == nil || attrs.MapState != xproto.MapStateViewable || attrs.Class != xproto.WindowClassInputOutput {
		return fmt.Errorf("window/x11: recipient is unavailable: %w", errors.Join(ErrX11RecipientIdentity, err))
	}
	actual := s.requestConfirmedWindowIdentity(id).read(id)
	if actual.PID != expected.PID || actual.AppID != expected.AppID || actual.Class != expected.Class ||
		(actual.PID == 0 && actual.AppID == "" && actual.Class == "") {
		return ErrX11RecipientIdentity
	}
	return nil
}

func checkX11CoreFocus(ctx context.Context, conn *x11.XgbConnection, root, id xproto.Window) error {
	focus, err := conn.InputFocus()
	for range 64 {
		if err != nil || focus == 0 || focus == root || ctx.Err() != nil {
			break
		}
		if focus == id {
			return nil
		}
		parents, queryErr := conn.QueryTree(focus).Reply()
		if queryErr != nil || parents == nil || parents.Parent == focus {
			break
		}
		focus = parents.Parent
	}
	return fmt.Errorf("window/x11: captured window no longer has core input focus: %w", errors.Join(ErrNotSupported, err, ctx.Err()))
}
