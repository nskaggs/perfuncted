package xgb

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
)

// Cookie is the internal representation of a cookie, where one is generated
// for *every* request sent by XGB.
// 'cookie' is most frequently used by embedding it into a more specific
// kind of cookie, i.e., 'GetInputFocusCookie'.
type Cookie struct {
	conn               *Conn
	batch              *checkedReplySlot
	result             *cookieCompletion
	Sequence           uint16
	enableDirectWrites bool
	checked            bool
	expectsReply       bool
}

// A single request can complete with a reply, a checked error, or an
// acknowledgement. A buffered result lets the reader continue immediately.
type cookieResult struct {
	reply []byte
	err   error
}

// A reply often arrives before the caller asks for it. In that case the
// cookie stores the result directly and never needs a wakeup channel.
type cookieCompletion struct {
	cookie Cookie
	mu     sync.Mutex
	ready  bool
	wake   chan struct{}
	value  cookieResult
}

func (s *cookieCompletion) deliver(value cookieResult) {
	s.mu.Lock()
	s.value = value
	if s.wake == nil {
		s.ready = true
	} else {
		s.wake <- struct{}{}
	}
	s.mu.Unlock()
}

// Exactly one caller takes the value, either by clearing ready under mu
// or by receiving the single wake token. Release the payload and any
// protocol error even if the caller keeps the cookie.
func (s *cookieCompletion) consume() cookieResult {
	result := s.value
	s.value = cookieResult{}
	return result
}

func (s *cookieCompletion) take(done <-chan struct{}, wait bool) (cookieResult, bool) {
	s.mu.Lock()
	if s.ready {
		s.ready = false
		s.mu.Unlock()
		return s.consume(), true
	}
	if !wait {
		s.mu.Unlock()
		return cookieResult{}, false
	}
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	wake := s.wake
	s.mu.Unlock()
	select {
	case <-wake:
		return s.consume(), true
	case <-done:
		// A delivered reply takes precedence over subsequent shutdown.
		select {
		case <-wake:
			return s.consume(), true
		default:
		}
		return cookieResult{err: io.EOF}, true
	}
}

// NewCookie creates the completion state for one request. An unchecked
// request without a reply only reports errors on the event queue.
func (c *Conn) NewCookie(checked, reply bool) *Cookie {
	if !checked && !reply {
		return &Cookie{conn: c}
	}
	s := &cookieCompletion{}
	s.cookie = Cookie{conn: c, checked: checked, expectsReply: reply, result: s}
	return &s.cookie
}

type checkedReplyGroup struct {
	visitPayload ReplyPayloadVisitor // Only for a single streamed reply.
	signal       atomic.Pointer[batchSignal]
	remaining    int // owned by the response reader after the batch is submitted
}

type batchSignal struct{ done chan struct{} }

// The address marks a completed group. No channel is needed when the
// reply reader finishes before any caller waits.
var completedBatch batchSignal

func (g *checkedReplyGroup) completion() *batchSignal {
	if p := g.signal.Load(); p != nil {
		return p
	}
	p := &batchSignal{done: make(chan struct{})}
	if g.signal.CompareAndSwap(nil, p) {
		return p
	}
	return g.signal.Load()
}

type checkedReplySlot struct {
	cookie Cookie
	group  *checkedReplyGroup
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
	group := &checkedReplyGroup{remaining: count}
	slots := make([]checkedReplySlot, count)
	for i := range slots {
		slot := &slots[i]
		slot.group = group
		slot.cookie = Cookie{conn: c, batch: slot, checked: true, expectsReply: true}
	}
	return CheckedReplyBatch{slots: slots}
}

// InlineReply is a completed checked reply with an owned wire frame.
type InlineReply struct {
	Header  [32]byte
	Payload []byte
	Err     error
}

// InlineReadLimit bounds the number of replies for a short checked batch.
const InlineReadLimit = 6

// The inline writer exclusively owns the socket through the last reply.
// An idle connection needs only the next sequence and caller's results.
type inlineReadBatch struct {
	next    uint16
	voids   int
	replies []InlineReply
}

// A successful void emits no reply. The next checked response fences it.
// Only its own error can occupy its sequence number.
func (b *inlineReadBatch) take(seq uint16, isError bool) *InlineReply {
	for b.voids > 0 {
		b.voids--
		if seq == b.next {
			if !isError {
				return nil
			}
			break
		}
		b.replies[0] = InlineReply{}
		b.replies = b.replies[1:]
		b.next++
	}
	if seq != b.next {
		return nil
	}
	result := &b.replies[0]
	b.next++
	b.replies = b.replies[1:]
	return result
}

// ReadInlineBatch runs a checked batch on an idle inline connection.
// False leaves the requests unsubmitted for the regular dispatcher.
func (c *Conn) ReadInlineBatch(wire []byte, replies []InlineReply) bool {
	return c.readInlineBatch(wire, replies, 0)
}

// ReadInlineBatchAfterVoid uses the checked reads to fence the first request.
// The first completion belongs to the void and can carry its own error.
func (c *Conn) ReadInlineBatchAfterVoid(wire []byte, replies []InlineReply) bool {
	return len(replies) > 1 && c.readInlineBatch(wire, replies, 1)
}

func (c *Conn) readInlineBatch(wire []byte, replies []InlineReply, voids int) bool {
	if !c.IsInline() || len(replies) == 0 || len(replies) > InlineReadLimit {
		return false
	}
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	// Previously queued requests still need the cookie dispatcher.
	if len(c.cookieChan) != 0 {
		return false
	}
	clear(replies[:voids])
	if !c.writesDone && !c.closeStarted.Load() {
		if c.exchangeInline(wire, replies, voids) {
			return true
		}
		c.finishInline()
	}
	// Never expose partial success after a lost fence or broken stream.
	for i := range replies {
		if i < voids && replies[i].Err != nil {
			replies[i] = InlineReply{Err: errors.Join(replies[i].Err, io.EOF)}
			continue
		}
		replies[i] = InlineReply{Err: io.EOF}
	}
	return true
}

// complete runs on the connection's response reader.
func (s *checkedReplySlot) complete(reply []byte, err error) {
	s.reply, s.err = reply, err
	s.group.remaining--
	if s.group.remaining == 0 {
		if p := s.group.signal.Swap(&completedBatch); p != nil {
			close(p.done)
		}
	}
}

// Reply returns the checked result. An unchecked protocol error is delivered
// to the event queue first and leaves the caller with a nil reply and error.
func (c Cookie) Reply() ([]byte, error) {
	if c.batch != nil {
		p := c.batch.group.completion()
		if p == &completedBatch {
			return c.batch.reply, c.batch.err
		}
		select {
		case <-p.done:
			return c.batch.reply, c.batch.err
		case <-c.conn.doneRead:
			// Preserve a complete batch even if the reader closed immediately after it.
			if c.batch.group.signal.Load() != &completedBatch {
				return nil, io.EOF
			}
			return c.batch.reply, c.batch.err
		}
	}
	if !c.expectsReply {
		if c.checked {
			return nil, errors.New("Cannot call 'replyChecked' on a cookie that is not expecting a *reply* or an error.")
		}
		return nil, errors.New("Cannot call 'replyUnchecked' on a cookie that is not expecting a *reply*.")
	}
	result, _ := c.result.take(c.conn.doneRead, true)
	return result.reply, result.err
}

// Check waits for a checked void request. A subsequent response proves
// success. Force a round trip if no such response has been processed yet.
func (c Cookie) Check() error {
	if c.expectsReply || c.batch != nil {
		return errors.New("Cannot call 'Check' on a cookie that is expecting a *reply*. Use 'Reply' instead.")
	}
	if !c.checked {
		return errors.New("Cannot call 'Check' on a cookie that is not expecting a possible *error*.")
	}
	if result, ok := c.result.take(c.conn.doneRead, false); ok {
		return result.err
	}
	c.conn.Sync()
	result, _ := c.result.take(c.conn.doneRead, true)
	return result.err
}

// exchangeInline runs with the writer lock held and no queued cookies.
// Both a request batch and the final shutdown barrier use this path.
func (c *Conn) exchangeInline(wire []byte, replies []InlineReply, voids int) bool {
	batch := inlineReadBatch{next: c.sequence + 1, voids: voids, replies: replies}
	c.sequence += uint16(len(replies))
	return c.writeBuffer(wire) == nil && c.readUntil(c.inlineReader, nil, false, &batch)
}
