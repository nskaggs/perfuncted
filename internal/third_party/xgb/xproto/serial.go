package xproto

import (
	"context"
	"fmt"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
)

// InternAtomsSerial interns names into caller-owned storage in one checked batch.
func InternAtomsSerial(ctx context.Context, reader *xgb.SerialReader, names []string, atoms []Atom) error {
	return reader.ReadFixedBatch(ctx, internAtomRequests(nil, names), len(names), func(i int, reply []byte) {
		atoms[i] = Atom(xgb.Get32(reply[8:]))
	})
}

// SerialPropertyRequest is reusable storage for one serialized GetProperty.
type SerialPropertyRequest [getPropertyRequestSize]byte

// Read reads a property with the same bounds as the request.
// The value borrows the private reader’s frame until its next request.
func (request *SerialPropertyRequest) Read(ctx context.Context, reader xgb.PayloadReader, win Window, property, atomType Atom, words uint16) (GetPropertyReply, error) {
	encodeGetPropertyRequest(request[:], false, win, property, atomType, 0, uint32(words))
	reply, err := reader.ReadPayloadReply(ctx, request[:], int(words)*4)
	if err != nil {
		return GetPropertyReply{}, err
	}
	var decoded GetPropertyReply
	if err := decodePropertyReply(reply, reply[32:], &decoded); err != nil {
		return GetPropertyReply{}, err
	}
	return decoded, nil
}

// InternAtomsInline uses the caller's checked results for short
// startup batches. False means no request was submitted.
func InternAtomsInline(c *xgb.Conn, names []string, atoms []Atom) (bool, error) {
	if !c.IsInline() || len(names) > xgb.InlineReadLimit {
		return false, nil
	}
	var replies [xgb.InlineReadLimit]xgb.InlineReply
	var storage [xgb.InlineReadLimit * 32]byte
	if !c.ReadInlineBatch(internAtomRequests(storage[:], names), replies[:len(names)]) {
		return false, nil
	}
	for i, name := range names {
		if err := replies[i].Err; err != nil {
			return true, fmt.Errorf("intern atom %q: %w", name, err)
		}
		atoms[i] = Atom(xgb.Get32(replies[i].Header[8:]))
	}
	return true, nil
}

func internAtomRequests(requests []byte, names []string) []byte {
	size := 0
	for _, name := range names {
		size += 8 + xgb.Pad(len(name))
	}
	if len(requests) < size {
		requests = make([]byte, size)
	} else {
		requests = requests[:size]
	}
	remaining := requests
	for _, name := range names {
		remaining = remaining[encodeInternAtomRequest(remaining, false, uint16(len(name)), name):]
	}
	return requests
}

// QueryExtensionPair checks both names on a fresh inline connection.
// If only the second query fails, preserve the first result so callers
// can apply the first protocol's policy before reporting that error.
func QueryExtensionPair(c *xgb.Conn, first, second string) (*QueryExtensionReply, *QueryExtensionReply, error) {
	wire := queryExtensionRequest(c, uint16(len(first)), first)
	wire = append(wire, queryExtensionRequest(c, uint16(len(second)), second)...)
	var replies [2]xgb.InlineReply
	if !c.ReadInlineBatch(wire, replies[:]) {
		return nil, nil, fmt.Errorf("xproto: extension pair requires an idle inline connection")
	}
	if err := replies[0].Err; err != nil {
		return nil, nil, err
	}
	info := queryExtensionReply(replies[0].Header[:])
	if err := replies[1].Err; err != nil {
		return info, nil, err
	}
	return info, queryExtensionReply(replies[1].Header[:]), nil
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

// CreatePropertyWindow creates a private input-only window with property
// notifications. On an idle inline connection the atom replies also fence
// creation. A retry that already has its atoms needs a standalone fence.
func CreatePropertyWindow(c *xgb.Conn, wid, parent Window, names []string, atoms []Atom) error {
	if len(names) >= xgb.InlineReadLimit || len(atoms) != len(names) {
		return fmt.Errorf("invalid property window atom batch")
	}
	wire := createWindowRequest(c, 0, wid, parent, 0, 0, 1, 1, 0, WindowClassInputOnly, 0, CwEventMask, []uint32{EventMaskPropertyChange})
	if len(names) == 0 {
		cookie := c.NewCookie(true, false)
		c.NewRequest(wire, cookie)
		return cookie.Check()
	}
	var storage [96]byte
	wire = append(wire, internAtomRequests(storage[:], names)...)
	var replies [xgb.InlineReadLimit]xgb.InlineReply
	if !c.ReadInlineBatchAfterVoid(wire, replies[:1+len(names)]) {
		return fmt.Errorf("property window requires an idle inline connection")
	}
	for i := range names {
		if err := replies[i+1].Err; err != nil {
			return err
		}
		atoms[i] = Atom(xgb.Get32(replies[i+1].Header[8:]))
	}
	return replies[0].Err
}
