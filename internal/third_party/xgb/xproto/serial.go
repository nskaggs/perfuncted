package xproto

import (
	"context"
	"fmt"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
)

// InternAtomsSerial interns names into caller-owned storage in one checked batch.
func InternAtomsSerial(ctx context.Context, reader *xgb.SerialReader, names []string, atoms []Atom) error {
	return reader.ReadFixedBatch(ctx, internAtomRequests(names), len(names), func(i int, reply []byte) {
		atoms[i] = Atom(xgb.Get32(reply[8:]))
	})
}

// SerialPropertyRequest is reusable storage for one serialized GetProperty.
type SerialPropertyRequest [getPropertyRequestSize]byte

// Read reads a property with the same bounds as the request.
// The value borrows the private reader’s frame until its next request.
func (request *SerialPropertyRequest) Read(ctx context.Context, reader *xgb.SerialReader, win Window, property, atomType Atom, words uint16) (GetPropertyReply, error) {
	encodeGetPropertyRequest(request[:], false, win, property, atomType, 0, uint32(words))
	reply, err := reader.ReadPayloadReply(ctx, request[:], int(words)*4)
	if err != nil {
		return GetPropertyReply{}, err
	}
	var decoded GetPropertyReply
	if err := decodePropertyReply(reply, &decoded); err != nil {
		return GetPropertyReply{}, err
	}
	return decoded, nil
}

// InternAtomsInline uses the connection's checked reply slots for short
// startup batches. False means no request was submitted.
func InternAtomsInline(c *xgb.Conn, names []string, atoms []Atom) (bool, error) {
	if !c.IsInline() || len(names) > xgb.InlineReadLimit {
		return false, nil
	}
	var replies [xgb.InlineReadLimit]xgb.InlineReply
	if !c.ReadInlineBatch(internAtomRequests(names), replies[:len(names)]) {
		return false, nil
	}
	for i, name := range names {
		if err := replies[i].Err; err != nil {
			return true, fmt.Errorf("intern atom %q: %w", name, err)
		}
		atoms[i] = Atom(xgb.Get32(replies[i].Frame[8:]))
	}
	return true, nil
}

func internAtomRequests(names []string) []byte {
	size := 0
	for _, name := range names {
		size += 8 + xgb.Pad(len(name))
	}
	requests := make([]byte, size)
	remaining := requests
	for _, name := range names {
		remaining = remaining[encodeInternAtomRequest(remaining, false, uint16(len(name)), name):]
	}
	return requests
}

// QueryExtensionPair sends both checked queries in one exchange, even when
// the caller drains replies. Each result retains its own protocol error.
func QueryExtensionPair(c *xgb.Conn, first, second string) (QueryExtensionCookie, QueryExtensionCookie) {
	wire := queryExtensionRequest(c, uint16(len(first)), first)
	wire = append(wire, queryExtensionRequest(c, uint16(len(second)), second)...)
	replies := c.NewCheckedReplyBatch(2)
	c.NewRequestBatch(wire, replies)
	return QueryExtensionCookie{replies.Cookie(0)}, QueryExtensionCookie{replies.Cookie(1)}
}

// QueryKeyboardState reads the current mapping and key bitmap in wire order.
func QueryKeyboardState(c *xgb.Conn, first Keycode, count byte) (GetKeyboardMappingCookie, QueryKeymapCookie) {
	wire := append(getKeyboardMappingRequest(c, first, count), queryKeymapRequest(c)...)
	replies := c.NewCheckedReplyBatch(2)
	c.NewRequestBatch(wire, replies)
	return GetKeyboardMappingCookie{replies.Cookie(0)}, QueryKeymapCookie{replies.Cookie(1)}
}

// QueryLockState reads the keyboard and modifier mappings followed by the
// current modifier mask. Callers check each result in request order.
func QueryLockState(c *xgb.Conn, first Keycode, count byte, root Window) (GetKeyboardMappingCookie, GetModifierMappingCookie, QueryPointerCookie) {
	wire := append(getKeyboardMappingRequest(c, first, count), getModifierMappingRequest(c)...)
	wire = append(wire, queryPointerRequest(c, root)...)
	replies := c.NewCheckedReplyBatch(3)
	c.NewRequestBatch(wire, replies)
	return GetKeyboardMappingCookie{replies.Cookie(0)}, GetModifierMappingCookie{replies.Cookie(1)}, QueryPointerCookie{replies.Cookie(2)}
}
