package xgb

import "io"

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
	if c.inlineReader != nil {
		return c.checkInlineVoidRequest(buf)
	}
	var cookies [2]*Cookie
	c.NewCheckedReplyBatch(cookies[:])
	cookies[0].batch.void = true
	c.NewRequestBatch(append(buf, c.getInputFocusRequest()...), cookies[:])
	if _, err := cookies[0].Reply(); err != nil {
		return err
	}
	_, err := cookies[1].Reply()
	return err
}

// The inline reader drains the fence before returning. Keep the slots on
// the connection so successive checked mutations need no per-call channels.
type inlineVoidFence struct {
	group   checkedReplyGroup
	slots   [2]checkedReplySlot
	cookies [2]*Cookie
}

func (c *Conn) checkInlineVoidRequest(buf []byte) error {
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	if c.writesDone || c.closeStarted.Load() {
		return io.EOF
	}
	if c.inlineFence == nil {
		fence := new(inlineVoidFence)
		for i := range fence.slots {
			slot := &fence.slots[i]
			slot.group = &fence.group
			slot.cookie = Cookie{conn: c, batch: slot}
			fence.cookies[i] = &slot.cookie
		}
		fence.slots[0].void = true
		c.inlineFence = fence
	}
	fence := c.inlineFence
	fence.group.remaining = len(fence.slots)
	c.submitInlineLocked(&request{buf: append(buf, c.getInputFocusRequest()...), batch: fence.cookies[:]})
	if fence.group.remaining != 0 {
		return io.EOF
	}
	err := fence.slots[0].err
	if err == nil {
		err = fence.slots[1].err
	}
	for i := range fence.slots {
		fence.slots[i].reply, fence.slots[i].err = nil, nil
	}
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
