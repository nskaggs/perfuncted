package gnomebridge

import (
	"context"
	"fmt"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// KeyboardLayout identifies one layout revision from a specific GNOME Shell
// process. The process ID ties the layout to that compositor's Wayland socket.
type KeyboardLayout struct {
	Name  string
	Epoch uint64
	PID   uint32
	owner string
}

// GetKeyboardLayout checks that the modifier state permits layout typing and
// pins the bridge owner for the subsequent dispatch.
func (c *Client) GetKeyboardLayout(ctx context.Context) (KeyboardLayout, error) {
	ctx, cancel := contextutil.WithTimeoutFallback(ctx, 5*time.Second)
	defer cancel()
	c.mu.Lock()
	conn, ok := c.conn.(*dbus.Conn)
	c.mu.Unlock()
	if !ok || !c.HasCapability(CapabilityLayoutText) {
		return KeyboardLayout{}, ErrUnavailable
	}
	if err := c.checkPersistentPeer(ctx); err != nil {
		return KeyboardLayout{}, err
	}
	bus := conn.BusObject()
	owner := c.peer
	if owner == "" {
		var err error
		owner, err = bridgeNameOwner(ctx, bus)
		if err != nil {
			return KeyboardLayout{}, translateDBusError(err)
		}
	}
	layout := KeyboardLayout{owner: owner}
	target := conn.Object(owner, dbus.ObjectPath(ObjectPath))
	if err := target.CallWithContext(ctx, InputInterface+".GetKeyboardLayout", dbus.FlagNoAutoStart).Store(&layout.Name, &layout.Epoch); err != nil {
		return KeyboardLayout{}, translateDBusError(err)
	}
	if err := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetConnectionUnixProcessID", 0, owner).Store(&layout.PID); err != nil {
		return KeyboardLayout{}, translateDBusError(err)
	}
	if layout.Name == "" || layout.Epoch == 0 || layout.PID == 0 {
		return KeyboardLayout{}, fmt.Errorf("%w: no active GNOME keyboard layout", ErrUnavailable)
	}
	return layout, nil
}

// TypeLayoutText sends precomputed evdev strokes only to the bridge that
// supplied the layout. The bridge checks the revision before typing.
func (c *Client) TypeLayoutText(ctx context.Context, layout KeyboardLayout, strokes [][]uint32) error {
	ctx, cancel := contextutil.WithTimeoutFallback(ctx, 5*time.Second)
	defer cancel()
	c.mu.Lock()
	conn, ok := c.conn.(*dbus.Conn)
	c.mu.Unlock()
	if !ok || layout.owner == "" {
		return contextutil.InputNotDispatched(ctx, ErrUnavailable)
	}
	if err := c.checkPersistentPeer(ctx); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	if err := contextutil.CheckKeyboardDispatch(ctx); err != nil {
		return err
	}
	target := conn.Object(layout.owner, dbus.ObjectPath(ObjectPath))
	return translateDBusError(target.CallWithContext(ctx, InputInterface+".TypeLayoutText", dbus.FlagNoAutoStart,
		layout.Name, layout.Epoch, strokes).Err)
}
