package xproto

import "github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"

// PropertyReadBatchLimit bounds the number of pending property replies.
const PropertyReadBatchLimit = 64

type PropertyRead struct {
	Window         Window
	Property, Type Atom
	Length         uint32
}

// GetPropertyBatch issues a bounded batch of checked reads from offset zero.
func GetPropertyBatch(c *xgb.Conn, reads []PropertyRead, dst []GetPropertyCookie) {
	if len(reads) == 0 {
		return
	}
	var storage [PropertyReadBatchLimit]*xgb.Cookie
	wire := make([]byte, len(reads)*getPropertyRequestSize)
	cookies := storage[:len(reads)]
	c.NewCheckedReplyBatch(cookies)
	for i, read := range reads {
		encodeGetPropertyRequest(wire[i*getPropertyRequestSize:], false, read.Window, read.Property, read.Type, 0, read.Length)
		dst[i] = GetPropertyCookie{cookies[i]}
	}
	c.NewRequestBatch(wire, cookies)
}

// InternAtomBatch issues checked intern requests together, creating missing
// atoms in the caller's order.
func InternAtomBatch(c *xgb.Conn, names []string, dst []InternAtomCookie) {
	if len(names) == 0 {
		return
	}
	size := 0
	for _, name := range names {
		size += 8 + xgb.Pad(len(name))
	}
	wire := make([]byte, size)
	var storage [32]*xgb.Cookie
	cookies := storage[:len(names)]
	remaining := wire
	for i, name := range names {
		n := encodeInternAtomRequest(remaining, false, uint16(len(name)), name)
		remaining = remaining[n:]
		cookies[i] = c.NewCookie(true, true)
		dst[i] = InternAtomCookie{cookies[i]}
	}
	c.NewRequestBatch(wire, cookies)
}
