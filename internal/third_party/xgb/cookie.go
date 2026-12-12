package xgb

import (
	"errors"
	"io"
)

// Cookie is the internal representation of a cookie, where one is generated
// for *every* request sent by XGB.
// 'cookie' is most frequently used by embedding it into a more specific
// kind of cookie, i.e., 'GetInputFocusCookie'.
type Cookie struct {
	conn               *Conn
	batch              *checkedReplySlot
	visitPayload       ReplyPayloadVisitor
	Sequence           uint16
	enableDirectWrites bool
	replyChan          chan []byte
	errorChan          chan error
	pingChan           chan bool
}

// NewCookie creates a new cookie with the correct channels initialized
// depending upon the values of 'checked' and 'reply'. Together, there are
// four different kinds of cookies. (See more detailed comments in the
// function for more info on those.)
// Note that a sequence number is not set until just before the request
// corresponding to this cookie is sent over the wire.
//
// Unless you're building requests from bytes by hand, this method should
// not be used.
func (c *Conn) NewCookie(checked, reply bool) *Cookie {
	cookie := &Cookie{
		conn:      c,
		Sequence:  0, // we add the sequence id just before sending a request
		replyChan: nil,
		errorChan: nil,
		pingChan:  nil,
	}

	// There are four different kinds of cookies:
	// Checked requests with replies get a reply channel and an error channel.
	// Unchecked requests with replies get a reply channel and a ping channel.
	// Checked requests w/o replies get a ping channel and an error channel.
	// Unchecked requests w/o replies get no channels.
	// The reply channel is used to send reply data.
	// The error channel is used to send error data.
	// The ping channel is used when one of the 'reply' or 'error' channels
	// is missing but the other is present. The ping channel is way to force
	// the blocking to stop and basically say "the error has been received
	// in the main event loop" (when the ping channel is coupled with a reply
	// channel) or "the request you made that has no reply was successful"
	// (when the ping channel is coupled with an error channel).
	if checked {
		cookie.errorChan = make(chan error, 1)
		if !reply {
			cookie.pingChan = make(chan bool, 1)
		}
	}
	if reply {
		cookie.replyChan = make(chan []byte, 1)
		if !checked {
			cookie.pingChan = make(chan bool, 1)
		}
	}

	return cookie
}

type checkedReplyGroup struct {
	done      chan struct{}
	remaining int // owned by the response reader after the batch is submitted
}

type checkedReplySlot struct {
	cookie Cookie
	group  *checkedReplyGroup
	void   bool
	reply  []byte
	err    error
}

// CheckedReplyBatch owns one slot per request. Queue the embedded cookies
// directly so the writer needs no duplicate slice of pointers.
type CheckedReplyBatch struct {
	slots []checkedReplySlot
}

// Cookie returns the checked cookie at the given wire position.
func (b CheckedReplyBatch) Cookie(i int) *Cookie {
	return &b.slots[i].cookie
}

// NewCheckedReplyBatch prepares cookies with a shared completion signal.
// Replies and protocol errors still belong to each cookie.
func (c *Conn) NewCheckedReplyBatch(count int) CheckedReplyBatch {
	group := &checkedReplyGroup{done: make(chan struct{}), remaining: count}
	slots := make([]checkedReplySlot, count)
	for i := range slots {
		slot := &slots[i]
		slot.group = group
		slot.cookie = Cookie{conn: c, batch: slot}
	}
	return CheckedReplyBatch{slots: slots}
}

// InlineReply is a completed checked reply with an owned wire frame.
type InlineReply struct {
	Frame []byte
	Err   error
}

// InlineReadLimit bounds the connection-owned slots for a short checked batch.
const InlineReadLimit = 6

type inlineReadBatch struct {
	wire  [128]byte
	group checkedReplyGroup
	slots [InlineReadLimit]checkedReplySlot
}

// ReadInlineBatch runs a checked batch using connection-owned completion
// slots. Responses are drained and transferred before releasing the writer.
func (c *Conn) ReadInlineBatch(wire []byte, replies []InlineReply) bool {
	return c.readInlineBatch(wire, replies, false)
}

// ReadInlineBatchAfterVoid uses the checked reads to fence the first request.
// The first completion belongs to the void and can carry its own error.
func (c *Conn) ReadInlineBatchAfterVoid(wire []byte, replies []InlineReply) bool {
	return len(replies) > 1 && c.readInlineBatch(wire, replies, true)
}

func (c *Conn) readInlineBatch(wire []byte, replies []InlineReply, firstVoid bool) bool {
	if !c.IsInline() || len(replies) == 0 || len(replies) > InlineReadLimit {
		return false
	}
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	if c.inlineReads == nil {
		batch := new(inlineReadBatch)
		for i := range batch.slots {
			slot := &batch.slots[i]
			slot.group = &batch.group
			slot.cookie = Cookie{conn: c, batch: slot}
		}
		c.inlineReads = batch
	}
	batch := c.inlineReads
	batch.slots[0].void = firstVoid
	batch.group.remaining = len(replies)
	// Keep transient request builders off the heap when the socket writes.
	// The writer lock owns the buffer until the checked exchange finishes.
	requestBytes := append(batch.wire[:0], wire...)
	c.submitInlineLocked(&request{buf: requestBytes, batch: batch.slots[:len(replies)]})
	complete := batch.group.remaining == 0
	if !complete && !c.writesDone && !c.closeStarted.Load() {
		c.finishInline()
	}
	for i := range replies {
		slot := &batch.slots[i]
		if complete {
			replies[i] = InlineReply{Frame: slot.reply, Err: slot.err}
		} else {
			replies[i] = InlineReply{Err: io.EOF}
		}
		slot.reply, slot.err = nil, nil
	}
	return true
}

// complete runs on the connection's response reader.
func (s *checkedReplySlot) complete(reply []byte, err error) {
	s.reply, s.err = reply, err
	s.group.remaining--
	if s.group.remaining == 0 && s.group.done != nil {
		close(s.group.done)
	}
}

// Reply detects whether this is a checked or unchecked cookie, and calls
// 'replyChecked' or 'replyUnchecked' appropriately.
//
// Unless you're building requests from bytes by hand, this method should
// not be used.
func (c Cookie) Reply() ([]byte, error) {
	if c.batch != nil {
		select {
		case <-c.batch.group.done:
			return c.batch.reply, c.batch.err
		case <-c.conn.doneRead:
			return nil, io.EOF
		}
	}
	// checked
	if c.errorChan != nil {
		return c.replyChecked()
	}
	return c.replyUnchecked()
}

// replyChecked waits for a response on either the replyChan or errorChan
// channels. If the former arrives, the bytes are returned with a nil error.
// If the latter arrives, no bytes are returned (nil) and the error received
// is returned.
// Returns (nil, io.EOF) when the connection is closed.
//
// Unless you're building requests from bytes by hand, this method should
// not be used.
func (c Cookie) replyChecked() ([]byte, error) {
	if c.replyChan == nil {
		return nil, errors.New("Cannot call 'replyChecked' on a cookie that " +
			"is not expecting a *reply* or an error.")
	}
	if c.errorChan == nil {
		return nil, errors.New("Cannot call 'replyChecked' on a cookie that " +
			"is not expecting a reply or an *error*.")
	}

	select {
	case reply := <-c.replyChan:
		return reply, nil
	case err := <-c.errorChan:
		return nil, err
	case <-c.conn.doneRead:
		// c.conn.readResponses is no more, there will be no replys or errors
		return nil, io.EOF
	}
}

// replyUnchecked waits for a response on either the replyChan or pingChan
// channels. If the former arrives, the bytes are returned with a nil error.
// If the latter arrives, no bytes are returned (nil) and a nil error
// is returned. (In the latter case, the corresponding error can be retrieved
// from (Wait|Poll)ForEvent asynchronously.)
// Returns (nil, io.EOF) when the connection is closed.
// In all honesty, you *probably* don't want to use this method.
//
// Unless you're building requests from bytes by hand, this method should
// not be used.
func (c Cookie) replyUnchecked() ([]byte, error) {
	if c.replyChan == nil {
		return nil, errors.New("Cannot call 'replyUnchecked' on a cookie " +
			"that is not expecting a *reply*.")
	}

	select {
	case reply := <-c.replyChan:
		return reply, nil
	case <-c.pingChan:
		return nil, nil
	case <-c.conn.doneRead:
		// c.conn.readResponses is no more, there will be no replys or pings
		return nil, io.EOF
	}
}

// Check is used for checked requests that have no replies. It is a mechanism
// by which to report "success" or "error" in a synchronous fashion. (Therefore,
// unchecked requests without replies cannot use this method.)
// If the request causes an error, it is sent to this cookie's errorChan.
// If the request was successful, there is no response from the server.
// Thus, pingChan is sent a value when the *next* reply is read.
// If no more replies are being processed, we force a round trip request with
// GetInputFocus.
// Returns io.EOF error when the connection is closed.
//
// Unless you're building requests from bytes by hand, this method should
// not be used.
func (c Cookie) Check() error {
	if c.replyChan != nil || c.batch != nil {
		return errors.New("Cannot call 'Check' on a cookie that is " +
			"expecting a *reply*. Use 'Reply' instead.")
	}
	if c.errorChan == nil {
		return errors.New("Cannot call 'Check' on a cookie that is " +
			"not expecting a possible *error*.")
	}

	// First do a quick non-blocking check to see if we've been pinged.
	select {
	case err := <-c.errorChan:
		return err
	case <-c.pingChan:
		return nil
	default:
	}

	// Now force a round trip and try again, but block this time.
	c.conn.Sync()
	select {
	case err := <-c.errorChan:
		return err
	case <-c.pingChan:
		return nil
	case <-c.conn.doneRead:
		// c.conn.readResponses is no more, there will be no errors or pings
		return io.EOF
	}
}
