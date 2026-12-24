package x11

import (
	"encoding/binary"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// ActiveWindowWords covers a single WINDOW and Xfwm4's trailing zero.
const ActiveWindowWords = 2

// ActiveWindow decodes a complete _NET_ACTIVE_WINDOW reply. A second
// nonzero ID makes focus ambiguous. A valid None means no active window.
func ActiveWindow(reply *xproto.GetPropertyReply) (xproto.Window, bool) {
	if reply == nil || reply.Type != xproto.AtomWindow || reply.Format != 32 || reply.BytesAfter != 0 {
		return 0, false
	}
	if len(reply.Value) != 4 && (len(reply.Value) != 8 || binary.LittleEndian.Uint32(reply.Value[4:]) != 0) {
		return 0, false
	}
	return xproto.Window(binary.LittleEndian.Uint32(reply.Value)), true
}
