//go:build linux

package input

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// Only the hold connection decodes XI2 GenericEvents. The ordinary input
// connection has no keyboard event subscription.
type xiHoldEvent []byte

func (ev xiHoldEvent) Bytes() []byte  { return ev }
func (ev xiHoldEvent) String() string { return "XInput2 hold event" }

var xiHoldExtension = xgb.Extension{
	Name: "XInputExtension",
	Events: []xgb.EventDecoder{{Offset: 0, New: func(data []byte) xgb.Event {
		return xiHoldEvent(data)
	}}},
}

const (
	xiQueryDeviceState = 30
	xiGetClientPointer = 45
	xiSelectEvents     = 46
	xiQueryVersion     = 47
	xiQueryDevice      = 48

	xiAllDevices       = 0
	xiSlaveKeyboard    = 4
	xiHierarchyChanged = 11
	xiRawKeyPress      = 13
	xiRawKeyRelease    = 14
	xiKeyRepeat        = 1 << 16
)

type xiHoldConnection struct {
	conn              *xgb.Conn
	root, window      xproto.Window
	selection         xproto.Atom
	opcode            byte
	master, synthetic uint16
	slaves            []uint16
}

func openXIHoldConnection(ctx context.Context, display string, sym xproto.Keysym, observe bool) (*xiHoldConnection, error) {
	conn, err := xgb.NewConnDisplayInlineEventContext(ctx, display)
	if err != nil {
		return nil, err
	}
	root, ok := x11.DefaultRootGeometry(conn)
	if !ok {
		conn.Abort()
		return nil, errors.New("missing X11 root")
	}
	h := &xiHoldConnection{conn: conn, root: root.Root}
	if err := h.setup(sym, observe); err != nil {
		conn.Abort()
		return nil, err
	}
	return h, nil
}

func (h *xiHoldConnection) setup(sym xproto.Keysym, observe bool) error {
	if err := h.resolveMaster(); err != nil {
		return err
	}
	name := fmt.Sprintf("_PERFUNCTED_XTEST_KEYSYM_HOLD_%d_%d", h.master, sym)
	atom, err := xproto.InternAtom(h.conn, !observe, uint16(len(name)), name).Reply()
	if err != nil || atom == nil {
		return errors.Join(errors.New("resolve X11 hold selection"), err)
	}
	h.selection = atom.Atom
	if h.selection == xproto.AtomNone {
		return detachedKeyNotHeld(sym)
	}
	h.window, err = xproto.NewWindowId(h.conn)
	if err != nil {
		return err
	}
	if err := xproto.CreateWindowChecked(h.conn, 0, h.window, h.root, 0, 0, 1, 1, 0, xproto.WindowClassInputOnly, 0, 0, nil).Check(); err != nil {
		return err
	}
	if !observe {
		return nil
	}
	return h.selectHoldEvents()
}

func (h *xiHoldConnection) negotiateXI() error {
	ext, err := xproto.QueryExtension(h.conn, 15, "XInputExtension").Reply()
	if err != nil || ext == nil || !ext.Present {
		return errors.Join(errors.New("XInput2 required for detached key holds"), err)
	}
	h.opcode = ext.MajorOpcode
	version, err := h.query(xiQueryVersion, 2, 1)
	if err != nil {
		return err
	}
	if xgb.Get16(version[8:]) != 2 || xgb.Get16(version[10:]) < 1 {
		return errors.New("XInput 2.1 required for raw key provenance")
	}
	return nil
}

func (h *xiHoldConnection) resolveMaster() error {
	if err := h.negotiateXI(); err != nil {
		return err
	}
	if reply, pointerErr := xproto.QueryPointer(h.conn, h.root).Reply(); pointerErr != nil || reply == nil {
		return errors.Join(errors.New("resolve X11 client pointer"), pointerErr)
	}
	pointer, err := h.query(xiGetClientPointer, 0, 0)
	if err != nil || pointer[8] != 1 {
		return errors.Join(errors.New("X11 client pointer unavailable"), err)
	}
	masterPointer := xgb.Get16(pointer[10:])
	device, err := h.query(xiQueryDevice, masterPointer, 0)
	if err != nil {
		return err
	}
	if len(device) < 44 || xgb.Get16(device[8:]) != 1 || xgb.Get16(device[32:]) != masterPointer ||
		xgb.Get16(device[34:]) != 1 || xgb.Get16(device[36:]) <= 1 {
		return errors.New("X11 master keyboard unavailable")
	}
	h.master = xgb.Get16(device[36:])
	return nil
}

func (h *xiHoldConnection) selectHoldEvents() error {
	h.conn.RegisterExtension(&xiHoldExtension, h.opcode, 35, 0)
	// Select raw keys only on the normal master. Hierarchy changes can
	// invalidate the device IDs even when no key event was generated.
	var request [28]byte
	request[0], request[1] = h.opcode, xiSelectEvents
	xgb.Put16(request[2:], uint16(len(request)/4))
	xgb.Put32(request[4:], uint32(h.root))
	xgb.Put16(request[8:], 2)
	xgb.Put16(request[12:], xiAllDevices)
	xgb.Put16(request[14:], 1)
	xgb.Put32(request[16:], 1<<xiHierarchyChanged)
	xgb.Put16(request[20:], h.master)
	xgb.Put16(request[22:], 1)
	xgb.Put32(request[24:], 1<<xiRawKeyPress|1<<xiRawKeyRelease)
	cookie := h.conn.NewCookie(true, false)
	h.conn.NewRequest(request[:], cookie)
	return cookie.Check()
}

func (h *xiHoldConnection) query(op byte, first, second uint16) ([]byte, error) {
	var request [8]byte
	request[0], request[1], request[2] = h.opcode, op, 2
	xgb.Put16(request[4:], first)
	xgb.Put16(request[6:], second)
	cookie := h.conn.NewCookie(true, true)
	h.conn.NewRequest(request[:], cookie)
	reply, err := cookie.Reply()
	if err != nil {
		return nil, err
	}
	if len(reply) < 32 {
		return nil, fmt.Errorf("short XInput reply for request %d", op)
	}
	return reply, nil
}

// The hierarchy is read with the server grabbed after subscription. Examine
// slave state as well as the core bitmap, which can lose an overlapping key
// when another slave releases it.
func (h *xiHoldConnection) keyboardSlaves() error {
	reply, err := h.query(xiQueryDevice, xiAllDevices, 0)
	if err != nil {
		return err
	}
	h.synthetic = 0
	h.slaves = h.slaves[:0]
	data := reply[32:]
	for range xgb.Get16(reply[8:]) {
		device, rest, parseErr := takeXIHoldDevice(data)
		if parseErr != nil {
			return parseErr
		}
		data = rest
		if xgb.Get16(device[2:]) == xiSlaveKeyboard && xgb.Get16(device[4:]) == h.master && device[10] == 1 {
			id := xgb.Get16(device)
			if id == 0 || id >= 128 {
				return errors.New("keyboard slave ID outside the XI device-state range")
			}
			h.slaves = append(h.slaves, id)
			if strings.HasSuffix(string(device[12:]), " XTEST keyboard") {
				if h.synthetic != 0 {
					return errors.New("ambiguous XTEST keyboard")
				}
				h.synthetic = id
			}
		}
	}
	if h.synthetic == 0 {
		return errors.New("XTEST slave keyboard unavailable")
	}
	return nil
}

func takeXIHoldDevice(data []byte) (device, rest []byte, err error) {
	if len(data) < 12 {
		return nil, nil, errors.New("short XInput device header")
	}
	classes, nameLen := xgb.Get16(data[6:]), int(xgb.Get16(data[8:]))
	if len(data) < 12+xgb.Pad(nameLen) {
		return nil, nil, errors.New("short XInput device name")
	}
	device, rest = data[:12+nameLen], data[12+xgb.Pad(nameLen):]
	for range classes {
		if len(rest) < 4 {
			return nil, nil, errors.New("short XInput device class")
		}
		n := 4 * int(xgb.Get16(rest[2:]))
		if n < 4 || len(rest) < n {
			return nil, nil, errors.New("invalid XInput device class length")
		}
		rest = rest[n:]
	}
	return device, rest, nil
}

func (h *xiHoldConnection) keyState(device uint16, key xproto.Keycode) (bool, error) {
	reply, err := h.query(xiQueryDeviceState, device, 0)
	if err != nil {
		return false, err
	}
	data := reply[32:]
	for range int(reply[8]) {
		if len(data) < 2 || data[1] < 2 || len(data) < int(data[1]) {
			break
		}
		n := int(data[1])
		if data[0] == 0 && n == 36 {
			return data[4+int(key)/8]&(1<<(key%8)) != 0, nil
		}
		data = data[n:]
	}
	return false, errors.New("XInput keyboard state missing")
}
