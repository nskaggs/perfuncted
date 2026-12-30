package x11

import (
	"errors"
	"fmt"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// KeyboardGroup describes the effective layout of the core X11 keyboard.
// A server without XKB has only its core keyboard map.
func (c *XgbConnection) KeyboardGroup() (int, int, error) {
	if !c.xkbChecked {
		if err := c.initXKB(); err != nil {
			return 0, 0, err
		}
	}
	if c.xkbOpcode == 0 {
		return 0, 1, nil
	}
	const coreKeyboard = 0x0100
	state, err := c.xkbReply(c.xkbOpcode, 4, coreKeyboard) // GetState
	if err != nil {
		return 0, 0, fmt.Errorf("read XKB keyboard state: %w", err)
	}
	control, err := c.xkbReply(c.xkbOpcode, 6, coreKeyboard) // GetControls
	if err != nil {
		return 0, 0, fmt.Errorf("read XKB keyboard controls: %w", err)
	}
	group, groups := int(state[12]), int(control[9])
	if groups < 1 || groups > 4 || group >= groups {
		return 0, 0, fmt.Errorf("invalid XKB keyboard group %d of %d", group, groups)
	}
	return group, groups, nil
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
	cookie := c.conn.NewCookie(true, true)
	c.conn.NewRequest(wire[:], cookie)
	reply, err := cookie.Reply()
	if err == nil && len(reply) < 32 {
		err = errors.New("short XKEYBOARD reply")
	}
	return reply, err
}
