package x11

import (
	"errors"
	"fmt"

	xkb "github.com/unxed/xkb-go"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// KeyboardLayout describes the effective layout of the core X11 keyboard.
// A server without XKB has only its core keyboard map.
type KeyboardLayout struct {
	Group, Groups     int
	Depressed, Locked byte
	Map               *xkb.X11MapReply
	MapErr            error
}

// KeyboardLayout reads the current XKB group and modifier state, including
// the XKB map when there are multiple groups or Lock is active.
func (c *XgbConnection) KeyboardLayout() (KeyboardLayout, error) {
	if !c.xkbChecked {
		if err := c.initXKB(); err != nil {
			return KeyboardLayout{}, err
		}
	}
	if c.xkbOpcode == 0 {
		return KeyboardLayout{Groups: 1}, nil
	}
	const coreKeyboard = 0x0100
	state, err := c.xkbReply(c.xkbOpcode, 4, coreKeyboard) // GetState
	if err != nil {
		return KeyboardLayout{}, fmt.Errorf("read XKB keyboard state: %w", err)
	}
	control, err := c.xkbReply(c.xkbOpcode, 6, coreKeyboard) // GetControls
	if err != nil {
		return KeyboardLayout{}, fmt.Errorf("read XKB keyboard controls: %w", err)
	}
	group, groups := int(state[12]), int(control[9])
	if groups < 1 || groups > 4 || group >= groups {
		return KeyboardLayout{}, fmt.Errorf("invalid XKB keyboard group %d of %d", group, groups)
	}
	layout := KeyboardLayout{Group: group, Groups: groups, Depressed: state[9], Locked: state[11]}
	// The core map cannot distinguish higher levels across layout groups.
	if groups > 1 || layout.Locked&xproto.ModMaskLock != 0 {
		layout.Map, layout.MapErr = c.keyboardMap()
	}
	return layout, nil
}

func (c *XgbConnection) initXKB() error {
	reply, err := xproto.QueryExtension(c.conn, 9, "XKEYBOARD").Reply()
	if err != nil {
		return fmt.Errorf("query XKEYBOARD: %w", err)
	}
	if reply == nil {
		return errors.New("missing XKEYBOARD extension reply")
	}
	if reply.Present {
		use, err := c.xkbReply(reply.MajorOpcode, 0, 1) // UseExtension 1.0
		if err != nil {
			return fmt.Errorf("initialize XKEYBOARD: %w", err)
		}
		if use[1] == 0 {
			return errors.New("server refused XKEYBOARD 1.0")
		}
		c.xkbOpcode = reply.MajorOpcode
	}
	c.xkbChecked = true
	return nil
}

func (c *XgbConnection) xkbReply(opcode, request byte, first uint16) ([]byte, error) {
	var wire [8]byte
	wire[0], wire[1] = opcode, request
	xgb.Put16(wire[2:], uint16(len(wire)/4))
	xgb.Put16(wire[4:], first)
	return c.sendXKB(wire[:])
}

func (c *XgbConnection) keyboardMap() (*xkb.X11MapReply, error) {
	var wire [28]byte
	wire[0], wire[1] = c.xkbOpcode, 8 // GetMap
	xgb.Put16(wire[2:], uint16(len(wire)/4))
	xgb.Put16(wire[4:], 0x0100)
	xgb.Put16(wire[6:], xkb.X11GetMapWanted)
	reply, err := c.sendXKB(wire[:])
	if err != nil {
		return nil, err
	}
	return parseKeyboardMap(reply)
}

func parseKeyboardMap(reply []byte) (*xkb.X11MapReply, error) {
	if len(reply) < 40 {
		return nil, errors.New("short XKB GetMap reply")
	}
	// xkb-go v0.1.9 expects minKeyCode at byte 8, omitting the two
	// padding bytes of the 40-byte GetMap header. Move the header fields,
	// types, symbols and virtual modifiers together. Its decoder realigns
	// after virtual modifiers, so leave the final ModifierMap in place.
	mods := int(reply[33]) * 2
	start := len(reply) - ((mods + 3) &^ 3)
	if start < 40 {
		return nil, errors.New("invalid XKB GetMap modifier count")
	}
	copy(reply[8:start-2], reply[10:start])
	return xkb.ParseX11GetMapReply(reply)
}

func (c *XgbConnection) sendXKB(wire []byte) ([]byte, error) {
	cookie := c.conn.NewCookie(true, true)
	c.conn.NewRequest(wire, cookie)
	reply, err := cookie.Reply()
	if err == nil && len(reply) < 32 {
		err = errors.New("short XKEYBOARD reply")
	}
	return reply, err
}
