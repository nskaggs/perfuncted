package xgb

import "errors"

// Sync sends a round trip request and waits for the response.
// This forces all pending cookies to be dealt with.
// You actually shouldn't need to use this like you might with Xlib. Namely,
// buffers are automatically flushed using Go's channels and round trip requests
// are forced where appropriate automatically.
func (c *Conn) Sync() {
	cookie := c.NewCookie(true, true)
	c.NewRequest(c.getInputFocusRequest(), cookie)
	cookie.Reply() // wait for the buffer to clear
}

// CheckVoidRequest sends a void request followed by its GetInputFocus fence
// in the same write, then returns the checked request or fence error.
func (c *Conn) CheckVoidRequest(buf []byte) error {
	// Inline clients reuse the wire buffer for both requests.
	// The last reply fences the preceding void request.
	var replies [2]InlineReply
	wire := append(buf, c.getInputFocusRequest()...)
	if c.ReadInlineBatchAfterVoid(wire, replies[:]) {
		if replies[0].Err != nil {
			return replies[0].Err
		}
		return replies[1].Err
	}
	batch := c.NewCheckedReplyBatch(2)
	batch.Cookie(0).expectsReply = false
	c.NewRequestBatch(wire, batch)
	if _, err := batch.Cookie(0).Reply(); err != nil {
		return err
	}
	_, err := batch.Cookie(1).Reply()
	return err
}

// getInputFocusRequest writes the raw bytes to a buffer.
// It is duplicated from xproto/xproto.go.
func (c *Conn) getInputFocusRequest() []byte {
	size := 4
	b := 0
	buf := make([]byte, size)

	buf[b] = 43 // request opcode
	b += 1

	b += 1                         // padding
	Put16(buf[b:], uint16(size/4)) // write request size in 4-byte units
	b += 2

	return buf
}

// TryCheckVoidPair fences two adjacent checked requests in one write. A false
// result leaves both requests unsubmitted for the ordinary cookie dispatcher.
func (c *Conn) TryCheckVoidPair(buf []byte) (first, second error, used bool) {
	var replies [3]InlineReply
	if !c.readInlineBatch(append(buf, c.getInputFocusRequest()...), replies[:], 2) {
		return nil, nil, false
	}
	second = replies[1].Err
	if err := replies[2].Err; err != nil {
		second = errors.Join(second, err)
	}
	return replies[0].Err, second, true
}
