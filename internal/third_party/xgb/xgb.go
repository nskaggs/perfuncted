package xgb

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// Where to log error-messages. Defaults to stderr.
	// To disable logging, just set this to log.New(ioutil.Discard, "", 0)
	Logger = log.New(os.Stderr, "XGB: ", log.Lshortfile)
)

const (
	// cookieBuffer represents the queue size of cookies existing at any
	// point in time. The size of the buffer is really only important when
	// there are many requests without replies made in sequence. Once the
	// buffer fills, a round trip request is made to clear the buffer.
	cookieBuffer = 1000

	// reqBuffer represents the queue size of the number of requests that
	// can be made until new ones block. This value seems OK.
	reqBuffer = 100

	// eventBuffer represents the queue size of the number of events or errors
	// that can be loaded off the wire and not grabbed with WaitForEvent
	// until reading an event blocks. This value should be big enough to handle
	// bursts of events.
	eventBuffer            = 5000
	maxGenericEventPayload = 1 << 20
	// Allow a packed 64-megapixel GetImage reply, the screen capture limit.
	maxReplyPayload = 256 << 20
)

// A Conn represents a connection to an X server.
type Conn struct {
	host          string
	conn          net.Conn
	display       string
	DisplayNumber int
	DefaultScreen int
	SetupBytes    []byte
	RootHeader    *[40]byte // Only for connections retaining the selected screen header.

	setupResourceIdBase uint32
	setupResourceIdMask uint32

	eventChan       chan eventOrError
	eventOnce       sync.Once
	propertyVersion atomic.Pointer[PropertyVersion]
	pendingPayloads atomic.Int32
	replyOnly       bool
	inlineResponses bool
	RootKeycodes    [2]byte // Min and max keycodes when RootHeader is retained.
	inlineReader    *bufio.Reader
	inlineEvents    []eventOrError   // protected by writerMu; used only by a serial event reader.
	inlineReads     *inlineReadBatch // protected by writerMu
	directWrites    atomic.Bool
	closeStarted    atomic.Bool
	writerMu        sync.Mutex
	writesDone      bool // protected by writerMu
	cookieChan      chan *Cookie
	xidMu           sync.Mutex
	xidLast         uint32
	xidMax          uint32
	// The writer goroutine and direct writes assign sequences in wire order.
	sequence uint16
	reqChan  chan *request
	doneSend chan struct{}
	doneRead chan struct{}
	// Only context-created observation connections use force-abort. Graceful
	// Close and all existing connection users keep their original behavior.
	abortOnce sync.Once
	abortMu   sync.Mutex
	aborted   chan struct{}
	stopAbort func() bool

	// ExtLock is a lock used whenever new extensions are initialized.
	// It should not be used. It is exported for use in the extension
	// sub-packages.
	ExtLock sync.RWMutex

	// Extensions is a map from extension name to major opcode. It should
	// not be used. It is exported for use in the extension sub-packages.
	Extensions map[string]byte

	extensionEvents map[int]NewEventFun
	extensionErrors map[int]NewErrorFun

	idRangeFuncMu sync.RWMutex
	idRangeFunc   func(*Conn) (uint32, uint32, error)
}

// PropertyVersion records server notifications in wire order, before the
// reader publishes any subsequent checked reply.
type PropertyVersion struct {
	window     uint32
	properties []uint32
	version    atomic.Uint64
	notify     chan struct{}
}

// Current returns the number of matching server events processed so far.
func (v *PropertyVersion) Current() uint64 {
	return v.version.Load()
}

// TrackProperties records notifications alongside normal event delivery.
// The connection owner establishes and checks the associated event selection.
func (c *Conn) TrackProperties(window uint32, properties ...uint32) *PropertyVersion {
	version := &PropertyVersion{window: window, properties: properties}
	c.propertyVersion.Store(version)
	return version
}

// NotifyProperty coalesces invalidations for one private checked connection.
// Install once before issuing the operation, in place of TrackProperties.
// The reader owns the channel and never waits for the consumer.
func (c *Conn) NotifyProperty(window, property uint32) <-chan struct{} {
	if !c.replyOnly || c.inlineResponses {
		return nil
	}
	changes := make(chan struct{}, 1)
	version := &PropertyVersion{window: window, properties: []uint32{property}, notify: changes}
	if !c.propertyVersion.CompareAndSwap(nil, version) {
		return nil
	}
	// The reader closes doneRead before loading the channel for shutdown.
	select {
	case <-c.doneRead:
		return nil
	default:
		return changes
	}
}

// NewConn creates a new connection instance. It initializes locks, data
// structures, and performs the initial handshake. (The code for the handshake
// has been relegated to conn.go.)
// It is up to user to close connection with Close() method to finish all unfinished requests and clean up spawned goroutines.
// If the connection unexpectedly closes itself and WaitForEvent() returns "nil, nil", everything is cleaned by that moment, but nothing bad happens if you call Close() after.
func NewConn() (*Conn, error) {
	return NewConnDisplay("")
}

// NewConnDisplay is just like NewConn (see closing instructions), but allows a specific DISPLAY
// string to be used.
// If 'display' is empty it will be taken from os.Getenv("DISPLAY").
//
// Examples:
//
//	NewConn(":1") -> net.Dial("unix", "", "/tmp/.X11-unix/X1")
//	NewConn("/tmp/launch-12/:0") -> net.Dial("unix", "", "/tmp/launch-12/:0")
//	NewConn("hostname:2.1") -> net.Dial("tcp", "", "hostname:6002")
//	NewConn("tcp/hostname:1.0") -> net.Dial("tcp", "", "hostname:6001")
func NewConnDisplay(display string) (*Conn, error) {
	c := &Conn{}

	// First connect. This reads authority, checks DISPLAY environment
	// variable, and loads the initial Setup info.
	err := c.connect(display)
	if err != nil {
		return nil, err
	}

	return postNewConn(c)
}

// NewConnDisplayContext creates an XGB connection with a cancellable setup
// handshake, bounded to five seconds, and ties its lifetime to ctx. The
// existing NewConnDisplay constructor remains unchanged.
func NewConnDisplayContext(ctx context.Context, display string) (*Conn, error) {
	conn, err := NewConnDisplaySetupContext(ctx, display)
	if err != nil {
		return nil, err
	}
	conn.bindAbortContext(ctx)
	return conn, nil
}

// NewConnDisplaySetupContext bounds the X11 dial and handshake with ctx.
// After setup, the caller owns the connection and its cancellation policy.
func NewConnDisplaySetupContext(ctx context.Context, display string) (*Conn, error) {
	return newConnDisplaySetupContext(ctx, display, &Conn{})
}

// NewConnDisplayReplyOnlyRootContext keeps only the selected screen header
// for checked connections that never use xproto.Setup.
func NewConnDisplayReplyOnlyRootContext(ctx context.Context, display string) (*Conn, error) {
	return newConnDisplaySetupContext(ctx, display, &Conn{replyOnly: true, RootHeader: new([40]byte)})
}

// NewConnDisplayInlineContext opens a private checked connection whose caller drains replies.
func NewConnDisplayInlineContext(ctx context.Context, display string) (*Conn, error) {
	return newConnDisplaySetupContext(ctx, display, &Conn{replyOnly: true, inlineResponses: true})
}

// NewConnDisplayInlineRootContext retains the default screen header and keycode bounds instead
// of SetupBytes. Only for private reply clients that never call xproto.Setup.
func NewConnDisplayInlineRootContext(ctx context.Context, display string) (*Conn, error) {
	return newConnDisplaySetupContext(ctx, display, &Conn{inlineResponses: true, replyOnly: true, RootHeader: new([40]byte)})
}

// NewConnDisplayInlineEventContext opens a private serial connection for
// a requestor which alternates checked replies and native events.
func NewConnDisplayInlineEventContext(ctx context.Context, display string) (*Conn, error) {
	conn, err := newConnDisplaySetupContext(ctx, display, &Conn{inlineResponses: true})
	if err != nil {
		return nil, err
	}
	conn.bindAbortContext(ctx)
	return conn, nil
}

func newConnDisplaySetupContext(ctx context.Context, display string, c *Conn) (*Conn, error) {
	if ctx == nil {
		return nil, errors.New("xgb: nil connection context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	setupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.connectContext(setupCtx, display); err != nil {
		return nil, err
	}
	// postNewConn only initializes internal channels and goroutines; its
	// current implementation cannot fail after successful setup.
	return postNewConn(c)
}

// bindAbortContext owns the cancellation registration until force-abort.
// A context already canceled at registration is handled without races.
func (c *Conn) bindAbortContext(ctx context.Context) {
	stop := context.AfterFunc(ctx, func() { c.Abort() })
	c.abortMu.Lock()
	select {
	case <-c.aborted:
		stop()
	default:
		c.stopAbort = stop
	}
	c.abortMu.Unlock()
}

// Abort immediately interrupts the underlying socket and any pending
// requests/events on a context-created connection. It is safe to call more
// than once. Unlike Close it does not wait for a server reply.
func (c *Conn) Abort() {
	if c == nil {
		return
	}
	c.abortOnce.Do(func() {
		c.abortMu.Lock()
		stop := c.stopAbort
		if c.aborted != nil {
			close(c.aborted)
		}
		c.abortMu.Unlock()
		if stop != nil {
			stop()
		}
		if c.conn != nil {
			_ = c.conn.Close()
		}
		if c.inlineReader != nil {
			go c.closeInline(false)
		}
	})
}

// NewConnNet is just like NewConn (see closing instructions), but allows a specific net.Conn
// to be used.
func NewConnNet(netConn net.Conn) (*Conn, error) {
	c := &Conn{}

	// First connect. This reads authority, checks DISPLAY environment
	// variable, and loads the initial Setup info.
	err := c.connectNet(netConn)

	if err != nil {
		return nil, err
	}

	return postNewConn(c)
}

// NewConnNetWithCookieHex is just like NewConnNet and
// creates a new X connection from an existing net.Conn using hex-encoded authentication.
// The cookieHex parameter should be a 32-character hex string representing MIT-MAGIC-COOKIE-1 authentication data.
// Returns a fully initialized Conn ready for use with X protocol operations.
func NewConnNetWithCookieHex(netConn net.Conn, cookieHex string) (*Conn, error) {
	c := &Conn{}

	// Connect using the provided network connection and hex-encoded authentication,
	// then load the initial Setup info.
	err := c.connectNetWithCookieHex(netConn, cookieHex)

	if err != nil {
		return nil, err
	}

	return postNewConn(c)
}

// RegisterExtension installs the server-assigned opcode and event/error bases
// on this connection. Other X servers can assign different bases.
func (c *Conn) RegisterExtension(name string, opcode, firstEvent, firstError byte) {
	c.ExtLock.Lock()
	defer c.ExtLock.Unlock()
	c.Extensions[name] = opcode
	events := NewExtEventFuncs[name]
	if len(events) != 0 && c.extensionEvents == nil {
		c.extensionEvents = make(map[int]NewEventFun, len(events))
	}
	for offset, constructor := range events {
		c.extensionEvents[int(firstEvent)+offset] = constructor
	}
	errs := NewExtErrorFuncs[name]
	if len(errs) != 0 && c.extensionErrors == nil {
		c.extensionErrors = make(map[int]NewErrorFun, len(errs))
	}
	for offset, constructor := range errs {
		c.extensionErrors[int(firstError)+offset] = constructor
	}
}

var (
	coreEvents []NewEventFun
	coreErrors []NewErrorFun
)

// RegisterCoreDecoders is called once by xproto during package initialization.
// The tables must remain immutable after registration.
func RegisterCoreDecoders(events []NewEventFun, errs []NewErrorFun) {
	coreEvents = events
	coreErrors = errs
}

func (c *Conn) errorDecoder(code int) NewErrorFun {
	c.ExtLock.RLock()
	constructor := c.extensionErrors[code]
	c.ExtLock.RUnlock()
	if constructor == nil {
		var override bool
		constructor, override = NewErrorFuncs[code]
		if !override && uint(code) < uint(len(coreErrors)) {
			constructor = coreErrors[code]
		}
	}
	return constructor
}

func (c *Conn) eventDecoder(code int) NewEventFun {
	c.ExtLock.RLock()
	constructor := c.extensionEvents[code]
	c.ExtLock.RUnlock()
	if constructor == nil {
		var override bool
		constructor, override = NewEventFuncs[code]
		if !override && uint(code) < uint(len(coreEvents)) {
			constructor = coreEvents[code]
		}
	}
	return constructor
}

func postNewConn(c *Conn) (*Conn, error) {
	c.Extensions = make(map[string]byte)

	cookieCapacity, requestCapacity := cookieBuffer, reqBuffer
	if c.replyOnly || c.inlineResponses {
		cookieCapacity, requestCapacity = 64, 1
	}
	c.cookieChan = make(chan *Cookie, cookieCapacity)
	c.xidMax = c.setupResourceIdMask
	c.reqChan = make(chan *request, requestCapacity)
	c.doneSend = make(chan struct{})
	c.doneRead = make(chan struct{})
	c.aborted = make(chan struct{})

	if c.inlineResponses {
		if !c.replyOnly {
			c.inlineReader = bufio.NewReaderSize(c.conn, 1024)
		} else if c.inlineReader == nil {
			c.inlineReader = bufio.NewReader(c.conn)
		}
		return c, nil
	}
	// Transfer the setup reader, including any buffered frames, before
	// publishing the connection to the request and response goroutines.
	reader := c.inlineReader
	c.inlineReader = nil
	go c.sendRequests()
	if reader != nil {
		go c.readResponsesFrom(reader)
	} else {
		go c.readResponses()
	}

	return c, nil
}

// Close gracefully closes the connection to the X server.
// When everything is cleaned up, the WaitForEvent method will return (nil, nil)
func (c *Conn) Close() {
	if c.inlineReader != nil {
		if c.closeStarted.Swap(true) {
			return
		}
	} else {
		c.closeStarted.Store(true)
	}
	// A graceful close owns connection shutdown from this point onward. Stop
	// the lifetime callback so a later context cancellation cannot abort an
	// already-closing connection and report an expected socket EOF as an error.
	c.abortMu.Lock()
	stopAbort := c.stopAbort
	c.stopAbort = nil
	c.abortMu.Unlock()
	if stopAbort != nil && !stopAbort() {
		c.Abort()
		return
	}
	if c.inlineReader != nil {
		go c.closeInline(true)
		return
	}
	select {
	case c.reqChan <- nil:
	case <-c.doneSend:
	}
}

// SetIDRangeFunc provides a function that allows re-use of IDs.
// Without this implemented an application will eventually run out of identifiers.
// An implementation of this is in the xgbutil repository, where the xgbutil.NewConnXgb will set up
// the re-use provider by calling this function for you.
func (c *Conn) SetIDRangeFunc(f func(*Conn) (uint32, uint32, error)) {
	c.idRangeFuncMu.Lock()
	c.idRangeFunc = f
	c.idRangeFuncMu.Unlock()
}

// Event is an interface that can contain any of the events returned by the
// server. Use a type assertion switch to extract the Event structs.
type Event interface {
	Bytes() []byte
	String() string
}

// NewEventFun is the type of function use to construct events from raw bytes.
// It should not be used. It is exported for use in the extension sub-packages.
type NewEventFun func(buf []byte) Event

// NewEventFuncs adds or overrides constructors by core event number.
var NewEventFuncs = make(map[int]NewEventFun)

// NewExtEventFuncs stores event constructors keyed by their extension and
// relative event number. Extension packages populate it during Go initialization.
var NewExtEventFuncs = make(map[string]map[int]NewEventFun)

// Error is an interface that can contain any of the errors returned by
// the server. Use a type assertion switch to extract the Error structs.
type Error interface {
	SequenceId() uint16
	BadId() uint32
	Error() string
}

// NewErrorFun is the type of function use to construct errors from raw bytes.
// It should not be used. It is exported for use in the extension sub-packages.
type NewErrorFun func(buf []byte) Error

// NewErrorFuncs adds or overrides constructors by core error number.
var NewErrorFuncs = make(map[int]NewErrorFun)

// NewExtErrorFuncs stores error constructors keyed by their extension and
// relative error number. Extension packages populate it during Go initialization.
var NewExtErrorFuncs = make(map[string]map[int]NewErrorFun)

// eventOrError corresponds to values that can be either an event or an
// error.
type eventOrError interface{}

// NewId generates a new unused ID for use with requests like CreateWindow.
// If no new ids can be generated, the id returned is 0 and error is non-nil.
// This shouldn't be used directly, and is exported for use in the extension
// sub-packages.
// If you need identifiers, use the appropriate constructor.
// e.g., For a window id, use xproto.NewWindowId. For
// a new pixmap id, use xproto.NewPixmapId. And so on.
// Returns (0, io.EOF) when the connection is closed.
func (c *Conn) NewId() (uint32, error) {
	c.xidMu.Lock()
	defer c.xidMu.Unlock()
	select {
	case <-c.doneSend:
		return 0, io.EOF
	default:
	}

	// This requires some explanation. From the horse's mouth:
	// "The resource-id-mask contains a single contiguous set of bits (at least
	// 18).  The client allocates resource IDs for types WINDOW, PIXMAP,
	// CURSOR, FONT, GCONTEXT, and COLORMAP by choosing a value with only some
	// subset of these bits set and ORing it with resource-id-base. Only values
	// constructed in this way can be used to name newly created resources over
	// this connection."
	// So for example (using 8 bit integers), the mask might look like:
	// 00111000
	// So that valid values would be 00101000, 00110000, 00001000, and so on.
	// Thus, the idea is to increment it by the place of the last least
	// significant '1'. In this case, that value would be 00001000. To get
	// that value, we can AND the original mask with its two's complement:
	// 00111000 & 11001000 = 00001000.
	// And we use that value to increment the last resource id to get a new one.
	// (And then, of course, we OR it with resource-id-base.)
	inc := c.setupResourceIdMask & -c.setupResourceIdMask
	if c.xidLast < c.xidMax-inc+1 {
		c.xidLast += inc
		return c.xidLast | c.setupResourceIdBase, nil
	}
	c.idRangeFuncMu.RLock()
	rangeFunc := c.idRangeFunc
	c.idRangeFuncMu.RUnlock()
	if rangeFunc == nil {
		return 0, errors.New("there are no more available resource identifiers, and no re-use configured")
	}
	start, count, err := rangeFunc(c)
	if count == 0 && err == nil {
		err = errors.New("error getting ID re-use, none returned")
	}
	if err != nil {
		return 0, fmt.Errorf("error getting ID re-use: %s", err)
	}
	c.xidLast = start
	c.xidMax = start + (count-1)*inc
	return start | c.setupResourceIdBase, nil
}

// newSequenceId assigns the next X11 sequence on the request writer.
// The 16-bit sequence wraps naturally as specified by the protocol.
func (c *Conn) newSequenceId() uint16 {
	c.sequence++
	return c.sequence
}

// request encapsulates a buffer of raw bytes (containing the request data)
// and a cookie, which when combined represents a single request.
// The cookie is used to match up the reply/error.
type request struct {
	buf    []byte
	cookie *Cookie
	batch  []checkedReplySlot

	// seq is closed when the request (cookie) has been sequenced by the Conn.
	seq chan struct{}
}

// NewRequest takes the bytes and a cookie of a particular request, constructs
// a request type, and sends it over the Conn.reqChan channel.
// Note that the sequence number is added to the cookie after it is sent
// over the request channel, but before it is sent to X.
//
// Note that you may safely use NewRequest to send arbitrary byte requests
// to X. The resulting cookie can be used just like any normal cookie and
// abides by the same rules, except that for replies, you'll get back the
// raw byte data. This may be useful for performance critical sections where
// every allocation counts, since all X requests in XGB allocate a new byte
// slice. In contrast, NewRequest allocates one small request struct and
// nothing else. (Except when the cookie buffer is full and has to be flushed.)
//
// If you're using NewRequest manually, you'll need to use NewCookie to create
// a new cookie.
//
// In all likelihood, you should be able to copy and paste with some minor
// edits the generated code for the request you want to issue.
func (c *Conn) NewRequest(buf []byte, cookie *Cookie) {
	c.submitRequest(&request{buf: buf, cookie: cookie})
}

// WriteCheckedRequest sends a checked request on the caller after its first
// use activates direct writes in queue order. The same response reader still
// matches the reply against the checked cookie. Callers serialize dependent
// requests as with NewRequest.
func (c *Conn) WriteCheckedRequest(buf []byte, cookie *Cookie) {
	c.writeChecked(buf, cookie, nil)
}

// The queue writer activates direct writes only after sending the first
// checked request or batch. All later writes share its sequencing lock.
func (c *Conn) writeChecked(buf []byte, cookie *Cookie, batch []checkedReplySlot) {
	if c.inlineReader != nil {
		c.submitInline(&request{buf: buf, cookie: cookie, batch: batch})
		return
	}
	if !c.directWrites.Load() {
		if cookie != nil {
			cookie.enableDirectWrites = true
		}
		c.submitRequest(&request{buf: buf, cookie: cookie, batch: batch})
		return
	}
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	if c.writesDone || c.closeStarted.Load() {
		return
	}
	select {
	case <-c.doneRead:
		return
	case <-c.aborted:
		return
	default:
	}
	if c.writeRequest(&request{buf: buf, cookie: cookie, batch: batch}) != nil {
		c.writesDone = true
		c.Abort()
	}
}

// NewRequestBatch sends contiguous requests in one write. Each request has
// its own cookie in wire order. Keep one queue slot free for synchronization.
func (c *Conn) NewRequestBatch(buf []byte, batch CheckedReplyBatch) {
	if len(batch.slots) == 0 || len(batch.slots) >= cap(c.cookieChan) {
		panic("xgb: invalid request batch size")
	}
	c.writeChecked(buf, nil, batch.slots)
}

// ReplyPayloadVisitor consumes a checked reply on the connection's reader.
// It must not use the connection or retain the header or payload reader.
type ReplyPayloadVisitor func(header []byte, payload io.Reader) error

// ReadReplyPayload sends a request and visits its checked reply. Large
// payloads are streamed, with unread bytes drained before the next frame.
func (c *Conn) ReadReplyPayload(request []byte, visit ReplyPayloadVisitor) error {
	if c.inlineReader == nil {
		c.pendingPayloads.Add(1)
		defer c.pendingPayloads.Add(-1)
	}
	cookie := c.NewCheckedReplyBatch(1).Cookie(0)
	cookie.visitPayload = visit
	c.NewRequest(request, cookie)
	_, err := cookie.Reply()
	return err
}

func (c *Conn) submitRequest(req *request) {
	if c.inlineReader != nil {
		c.submitInline(req)
		return
	}
	req.seq = make(chan struct{})
	select {
	case c.reqChan <- req:
		// request is in buffer
		// wait until request is processed or connection is closed
		select {
		case <-req.seq:
			// request was successfully sent to X server
		case <-c.doneSend:
			// c.sendRequests is down, your request was not handled
		}
	case <-c.doneSend:
		// c.sendRequests is down, nobody is listening to your requests
	}
}

func (c *Conn) finishSending() {
	if c.directWrites.Load() {
		c.writerMu.Lock()
		defer c.writerMu.Unlock()
		c.writesDone = true
	}
	close(c.doneSend)
	_ = c.conn.Close()
	close(c.cookieChan)
}

func (c *Conn) writeRequest(req *request) error {
	count := len(req.batch)
	if req.cookie != nil {
		count++
	}
	if len(c.cookieChan)+count >= cap(c.cookieChan) {
		if err := c.noop(); err != nil {
			return err
		}
	}
	if req.cookie != nil {
		req.cookie.Sequence = c.newSequenceId()
		c.cookieChan <- req.cookie
	}
	for i := range req.batch {
		cookie := &req.batch[i].cookie
		cookie.Sequence = c.newSequenceId()
		c.cookieChan <- cookie
	}
	return c.writeBuffer(req.buf)
}

func (c *Conn) sendRequests() {
	defer c.finishSending()
	for {
		select {
		case req := <-c.reqChan:
			direct := c.directWrites.Load()
			if direct {
				c.writerMu.Lock()
			}
			var err error
			if req == nil {
				err = c.noop()
			} else {
				err = c.writeRequest(req)
			}
			if direct {
				// Closing fences the last request once both writers are
				// excluded. Never admit another direct request after it.
				if req == nil || err != nil {
					c.writesDone = true
				}
				c.writerMu.Unlock()
			}
			if err != nil {
				_ = c.conn.Close()
				<-c.doneRead
				return
			}
			if req == nil {
				return
			}
			if !direct && (len(req.batch) != 0 || req.cookie != nil && req.cookie.enableDirectWrites) {
				// Only this goroutine can enable direct writes. Publish
				// after the request is fully queued and written.
				c.directWrites.Store(true)
			}
			close(req.seq)
		case <-c.doneRead:
			return
		}
	}
}

// noop circumvents the usual request sending goroutines and forces a round
// trip request manually.
func (c *Conn) noop() error {
	cookie := c.NewCookie(true, true)
	cookie.Sequence = c.newSequenceId()
	c.cookieChan <- cookie
	if err := c.writeBuffer(c.getInputFocusRequest()); err != nil {
		return err
	}
	if c.inlineReader != nil && !c.readUntil(c.inlineReader, cookie, false) {
		return io.ErrUnexpectedEOF
	}
	cookie.Reply() // wait for the buffer to clear
	return nil
}

// writeBuffer is a convenience function for writing a byte slice to the wire.
func (c *Conn) writeBuffer(buf []byte) error {
	n, err := c.conn.Write(buf)
	if err == nil && n != len(buf) {
		err = io.ErrShortWrite
	}
	if err != nil {
		Logger.Printf("A write error is unrecoverable: %s", err)
		return err
	}
	return nil
}

// sendReadEvent prevents an aborted connection from leaking its reader when
// its public event queue is full (the normal graceful dispatch is unchanged).
func (c *Conn) sendReadEvent(ev eventOrError) bool {
	if c.replyOnly {
		return true
	}
	if c.inlineReader != nil {
		// Inline requests may receive events before their replies. Preserve
		// their order until the serial caller next reads events.
		if len(c.inlineEvents) == eventBuffer {
			return false
		}
		c.inlineEvents = append(c.inlineEvents, ev)
		return true
	}
	select {
	case c.eventQueue() <- ev:
		return true
	case <-c.aborted:
		return false
	}
}

func (c *Conn) eventQueue() chan eventOrError {
	c.eventOnce.Do(func() {
		if c.eventChan == nil {
			capacity := eventBuffer
			if c.replyOnly {
				capacity = 0
			}
			c.eventChan = make(chan eventOrError, capacity)
		}
	})
	return c.eventChan
}

func (c *Conn) closeEvents() {
	if p := c.propertyVersion.Load(); p != nil && p.notify != nil {
		close(p.notify)
	}
	// Claim initialization on an unused queue without allocating it. Later
	// readers see nil, which represents a closed queue with no pending events.
	c.eventOnce.Do(func() {})
	if c.eventChan != nil {
		close(c.eventChan)
	}
}

// readResponses is a goroutine that reads events, errors and
// replies off the wire.
// When an event is read, it is always added to the event channel.
// When an error is read, if it corresponds to an existing checked cookie,
// it is sent to that cookie's error channel. Otherwise it is added to the
// event channel.
// When a reply is read, it is added to the corresponding cookie's reply
// channel. (It is an error if no such cookie exists in this case.)
// Finally, cookies that came "before" this reply are always cleaned up.
func (c *Conn) readResponses() {
	c.readResponsesFrom(bufio.NewReader(c.conn))
}

func (c *Conn) readResponsesFrom(reader *bufio.Reader) {
	defer c.closeEvents()
	defer c.conn.Close()
	defer close(c.doneRead)

	c.readUntil(reader, nil, false)
}

func (c *Conn) readUntil(reader *bufio.Reader, until *Cookie, untilEvent bool) bool {
	for {
		if untilEvent && len(c.inlineEvents) != 0 {
			return true
		}
		header, headerErr := reader.Peek(32)
		if headerErr != nil {
			if headerErr == io.EOF && len(header) != 0 {
				headerErr = io.ErrUnexpectedEOF
			}
			select {
			case <-c.doneSend:
				// gracefully closing
				return false
			case <-c.aborted:
				return false
			default:
			}
			Logger.Printf("A read error is unrecoverable: %s", headerErr)
			if !c.sendReadEvent(headerErr) {
				return false
			}
			return false
		}
		// The buffered header is only borrowed. Allocate the complete
		// frame once so reply/error/event consumers own it after this read.
		frameSize := 32
		kind := ""
		var maxPayload uint32
		wireType := header[0]
		switch {
		case wireType == 1:
			kind, maxPayload = "reply", maxReplyPayload
		case wireType&127 == 35:
			kind, maxPayload = "GenericEvent", maxGenericEventPayload
		case c.replyOnly && wireType > 1:
			// This fixed-size event is already buffered. Checked requests
			// only need to see native changes to the tracked properties.
			if wireType == 28 {
				c.observePropertyChange(header)
			}
			_, _ = reader.Discard(32)
			continue
		}
		if kind != "" {
			units, sizeErr := variableFrameUnits(header, maxPayload, kind)
			if sizeErr != nil {
				Logger.Printf("A read error is unrecoverable: %s", sizeErr)
				c.sendReadEvent(sizeErr)
				return false
			}
			frameSize += int(units) * 4
		}
		var err Error
		var seq uint16
		var replyBytes []byte
		// Resolve large replies before allocating the frame. On a private
		// reply-only connection we also know which smaller replies have
		// a consumer ready to read the payload from the socket buffer.
		stream := until != nil && until.visitPayload != nil && c.replyOnly && Get16(header[2:]) == until.Sequence
		// A shared reader identifies the actual consumer only after matching
		// the cookie. While a large payload is pending, defer frame allocation
		// until then. Other cookies still receive their full owned frame.
		shared := frameSize >= 128<<10 && c.pendingPayloads.Load() > 0
		deferredReply := header[0] == 1 && (frameSize >= 1<<20 || stream || shared)
		var buf []byte
		if deferredReply {
			seq = Get16(header[2:])
		} else {
			var readErr error
			buf, readErr = readResponseFrame(reader, frameSize)
			if readErr != nil {
				c.reportTruncatedFrame(kind, readErr)
				return false
			}
		}
		switch wireType {
		case 0: // This is an error
			// Use the constructor function for this error (that is auto
			// generated) by looking it up by the error number.
			newErrFun := c.errorDecoder(int(buf[1]))
			if newErrFun == nil {
				Logger.Printf("BUG: Could not find error constructor function "+
					"for error with number %d.", buf[1])
				continue
			}
			err = newErrFun(buf)
			seq = err.SequenceId()

			// This error is either sent to the event channel or a specific
			// cookie's error channel below.
		case 1: // This is a reply
			if !deferredReply {
				seq = Get16(buf[2:])
				replyBytes = buf
			}
		default: // This is an event
			if wireType == 28 {
				c.observePropertyChange(buf)
			}
			// Use the constructor function for this event (like for errors,
			// and is also auto generated) by looking it up by the event number.
			// Note that we AND the event number with 127 so that we ignore
			// the most significant bit (which is set when it was sent from
			// a SendEvent request).
			evNum := int(buf[0] & 127)
			newEventFun := c.eventDecoder(evNum)
			if newEventFun == nil {
				Logger.Printf("BUG: Could not find event construct function "+
					"for event with number %d.", evNum)
				continue
			}
			if !c.sendReadEvent(newEventFun(buf)) {
				return false
			}
			continue
		}

		// At this point, we have a sequence number and we're either
		// processing an error or a reply, which are both responses to
		// requests. So all we have to do is find the cookie corresponding
		// to this error/reply, and send the appropriate data to it.
		// In doing so, we make sure that any cookies that came before it
		// are marked as successful if they are void and checked.
		// If there's a cookie that requires a reply that is before this
		// reply, then something is wrong.
	cookieLoop:
		for {
			var cookie *Cookie
			select {
			case next, ok := <-c.cookieChan:
				if !ok {
					if deferredReply {
						return false
					}
					break cookieLoop
				}
				cookie = next
			case <-c.aborted:
				return false
			}
			// This is the cookie we're looking for. Process and break.
			if cookie.Sequence == seq {
				if cookie.visitPayload != nil && err == nil {
					visitErr, readErr := visitResponsePayload(reader, replyBytes, frameSize, cookie.visitPayload)
					cookie.batch.complete(nil, visitErr)
					if readErr != nil {
						c.reportTruncatedFrame("reply", readErr)
						return false
					}
					break
				}
				if deferredReply {
					var readErr error
					replyBytes, readErr = readResponseFrame(reader, frameSize)
					if readErr != nil {
						c.reportTruncatedFrame("reply", readErr)
						return false
					}
					deferredReply = false
				}
				if cookie.batch != nil {
					if err != nil {
						cookie.batch.complete(nil, err)
					} else {
						cookie.batch.complete(replyBytes, nil)
					}
					break
				}
				if err != nil { // this is an error to a request
					// synchronous processing
					if cookie.errorChan != nil {
						cookie.errorChan <- err
					} else { // asynchronous processing
						if !c.sendReadEvent(err) {
							return false
						}
						// if this is an unchecked reply, ping the cookie too
						if cookie.pingChan != nil {
							cookie.pingChan <- true
						}
					}
				} else { // this is a reply
					if cookie.replyChan == nil {
						Logger.Printf("Reply with sequence id %d does not "+
							"have a cookie with a valid reply channel.", seq)
						continue
					} else {
						cookie.replyChan <- replyBytes
					}
				}
				break
			}

			switch {
			case cookie.batch != nil && cookie.batch.void:
				cookie.batch.complete(nil, nil)
			// Checked requests with replies
			case cookie.batch != nil || (cookie.replyChan != nil && cookie.errorChan != nil):
				Logger.Printf("Found cookie with sequence id %d that is "+
					"expecting a reply but will never get it. Currently "+
					"on sequence number %d", cookie.Sequence, seq)
			// Unchecked requests with replies
			case cookie.replyChan != nil && cookie.pingChan != nil:
				Logger.Printf("Found cookie with sequence id %d that is "+
					"expecting a reply (and not an error) but will never "+
					"get it. Currently on sequence number %d",
					cookie.Sequence, seq)
			// Checked requests without replies
			case cookie.pingChan != nil && cookie.errorChan != nil:
				cookie.pingChan <- true
				// Unchecked requests without replies don't have any channels,
				// so we can't do anything with them except let them pass by.
			}
		}
		if until != nil && seq == until.Sequence {
			return true
		}
	}
}

func readResponseFrame(reader io.Reader, size int) ([]byte, error) {
	frame := make([]byte, size)
	_, err := io.ReadFull(reader, frame)
	return frame, err
}

func (c *Conn) observePropertyChange(header []byte) {
	tracked := c.propertyVersion.Load()
	if tracked == nil || Get32(header[4:]) != tracked.window {
		return
	}
	property := Get32(header[8:])
	for _, atom := range tracked.properties {
		if atom == property {
			tracked.version.Add(1)
			if tracked.notify != nil {
				select {
				case tracked.notify <- struct{}{}:
				default:
				}
			}
			return
		}
	}
}

func (c *Conn) reportTruncatedFrame(kind string, err error) {
	err = fmt.Errorf("xgb: truncated %s payload: %w", kind, err)
	Logger.Printf("A read error is unrecoverable: %s", err)
	c.sendReadEvent(err)
}

func visitResponsePayload(reader *bufio.Reader, frame []byte, frameSize int, visit ReplyPayloadVisitor) (resultErr, readErr error) {
	if frame != nil {
		return visit(frame[:32], bytes.NewReader(frame[32:])), nil
	}
	var header [32]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return err, err
	}
	payload := &io.LimitedReader{R: reader, N: int64(frameSize - len(header))}
	resultErr = visit(header[:], payload)
	if payload.N != 0 {
		// A rejected reply still occupies its declared space on the wire.
		_, readErr = io.CopyN(io.Discard, payload, payload.N)
		if resultErr == nil {
			resultErr = readErr
		}
	}
	return resultErr, readErr
}

// processEventOrError takes an eventOrError, type switches on it,
// and returns it in Go idiomatic style.
func processEventOrError(everr eventOrError) (Event, Error) {
	switch ee := everr.(type) {
	case Event:
		return ee, nil
	case Error:
		return nil, ee
	case error:
		// c.conn read error
	case nil:
		// c.eventChan is closed
	default:
		Logger.Printf("Invalid event/error type: %T", everr)
	}
	return nil, nil
}

// WaitForEvent returns the next event from the server.
// It will block until an event is available.
// WaitForEvent returns either an Event or an Error. (Returning both
// is a bug.) Note than an Error here is an X error and not an XGB error. That
// is, X errors are sometimes completely expected (and you may want to ignore
// them in some cases).
//
// If both the event and error are nil, then the connection has been closed.
func (c *Conn) WaitForEvent() (Event, Error) {
	if c.inlineReader != nil && !c.replyOnly {
		c.writerMu.Lock()
		defer c.writerMu.Unlock()
		if !c.writesDone && !c.readUntil(c.inlineReader, nil, true) {
			c.finishInline()
		}
		return c.takeInlineEvent()
	}
	queue := c.eventQueue()
	if queue == nil {
		return nil, nil
	}
	return processEventOrError(<-queue)
}

// PollForEvent returns the next event from the server if one is available in
// the internal queue without blocking. Note that unlike WaitForEvent, both
// Event and Error could be nil. Indeed, they are both nil when the event queue
// is empty.
func (c *Conn) PollForEvent() (Event, Error) {
	if c.inlineReader != nil && !c.replyOnly {
		if !c.writerMu.TryLock() {
			return nil, nil
		}
		defer c.writerMu.Unlock()
		return c.takeInlineEvent()
	}
	select {
	case everr := <-c.eventQueue():
		return processEventOrError(everr)
	default:
		return nil, nil
	}
}

func (c *Conn) takeInlineEvent() (Event, Error) {
	if len(c.inlineEvents) == 0 {
		return nil, nil
	}
	ev := c.inlineEvents[0]
	last := copy(c.inlineEvents, c.inlineEvents[1:])
	c.inlineEvents[last] = nil
	c.inlineEvents = c.inlineEvents[:last]
	return processEventOrError(ev)
}

// readGenericEvent consumes the entire GenericEvent frame. Invalid framing is
// fatal: the connection cannot safely resynchronize after a partial frame.
// Get32 follows this XGB connection's existing little-endian wire convention.
func readGenericEvent(r io.Reader, header []byte) ([]byte, error) {
	return readVariableFrame(r, header, maxGenericEventPayload, "GenericEvent")
}

func readVariableFrame(r io.Reader, header []byte, maxPayload uint32, kind string) ([]byte, error) {
	if len(header) != 32 {
		return nil, fmt.Errorf("xgb: invalid %s header size %d", kind, len(header))
	}
	units, err := variableFrameUnits(header, maxPayload, kind)
	if err != nil {
		return nil, err
	}
	if units == 0 {
		return header, nil
	}
	frame := make([]byte, 32+int(units)*4)
	copy(frame, header)
	if _, err := io.ReadFull(r, frame[32:]); err != nil {
		return nil, fmt.Errorf("xgb: truncated %s payload: %w", kind, err)
	}
	return frame, nil
}

func variableFrameUnits(header []byte, maxPayload uint32, kind string) (uint32, error) {
	units := Get32(header[4:8])
	if units > maxPayload/4 {
		return 0, fmt.Errorf("xgb: %s payload %d units exceeds %d-byte limit", kind, units, maxPayload)
	}
	return units, nil
}

// IsInline reports whether the submitting caller drains checked replies.
func (c *Conn) IsInline() bool { return c.inlineReader != nil }

func (c *Conn) submitInline(req *request) {
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	c.submitInlineLocked(req)
}

func (c *Conn) submitInlineLocked(req *request) {
	if c.writesDone || c.closeStarted.Load() {
		return
	}
	if err := c.writeRequest(req); err != nil {
		c.finishInline()
		return
	}
	last := req.cookie
	if len(req.batch) != 0 {
		last = &req.batch[len(req.batch)-1].cookie
	}
	if (last.replyChan != nil || last.batch != nil) && !c.readUntil(c.inlineReader, last, false) {
		c.finishInline()
	}
}

func (c *Conn) closeInline(graceful bool) {
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	if c.writesDone {
		return
	}
	if graceful {
		_ = c.noop()
	}
	c.finishInline()
}

func (c *Conn) finishInline() {
	c.writesDone = true
	c.Abort()
	close(c.doneRead)
	close(c.doneSend)
	c.closeEvents()
	close(c.cookieChan)
}

// ReadInlinePointer performs one core pointer query on an idle inline
// connection. Other requests retain the checked dispatcher.
func (c *Conn) ReadInlinePointer(ctx context.Context, root uint32) (x, y int, same, used bool, err error) {
	if c.inlineReader == nil {
		return 0, 0, false, false, nil
	}
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	if c.writesDone || c.closeStarted.Load() {
		return 0, 0, false, true, io.EOF
	}
	if len(c.cookieChan) != 0 {
		return 0, 0, false, false, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, false, true, err
	}
	// Cancellation during a checked frame leaves the stream
	// unsynchronized. Retire it rather than let the next request use it.
	stop := context.AfterFunc(ctx, c.Abort)
	defer func() {
		if !stop() {
			c.Abort()
		}
		if cause := context.Cause(ctx); cause != nil {
			x, y, same, err = 0, 0, false, cause
		}
	}()
	var request [8]byte
	request[0] = 38
	Put16(request[2:], 2)
	Put32(request[4:], root)
	sequence := c.newSequenceId()
	if err := c.writeBuffer(request[:]); err != nil {
		c.finishInline()
		return 0, 0, false, true, err
	}
	for {
		h, err := c.inlineReader.Peek(32)
		if err != nil {
			c.finishInline()
			return 0, 0, false, true, err
		}
		kind, seq := h[0], Get16(h[2:])
		switch kind {
		case 1:
			if seq != sequence || Get32(h[4:]) != 0 {
				c.finishInline()
				return 0, 0, false, true, fmt.Errorf("xgb: unexpected pointer reply")
			}
			x, y, same := int(int16(Get16(h[16:]))), int(int16(Get16(h[18:]))), h[1] == 1
			_, _ = c.inlineReader.Discard(32)
			return x, y, same, true, nil
		case 0:
			if seq != sequence || c.errorDecoder(int(h[1])) == nil {
				c.finishInline()
				return 0, 0, false, true, fmt.Errorf("xgb: unexpected pointer error")
			}
			err := c.errorDecoder(int(h[1]))(h)
			_, _ = c.inlineReader.Discard(32)
			return 0, 0, false, true, err
		default:
			size := 32
			if kind&127 == 35 {
				units, err := variableFrameUnits(h, maxGenericEventPayload, "GenericEvent")
				if err != nil {
					c.finishInline()
					return 0, 0, false, true, err
				}
				size += int(units) * 4
			}
			if _, err := c.inlineReader.Discard(size); err != nil {
				c.finishInline()
				return 0, 0, false, true, err
			}
		}
	}
}
