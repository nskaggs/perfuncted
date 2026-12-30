package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

const (
	waylandClipboardUTF8       = "text/plain;charset=utf-8"
	waylandClipboardPlain      = "text/plain"
	waylandClipboardSmall      = 8 << 10
	waylandClipboardMedium     = 64 << 10
	waylandClipboardSendBuffer = 1 << 20
)

type waylandClipboard struct {
	session atomic.Pointer[wl.Session]
	seat    wl.GlobalEvent
	manager wl.GlobalEvent
	socket  *wl.SocketIdentity
}

// newWaylandClipboard takes ownership only when the discovered data-control
// interface and seat can serve the one-shot command. Both protocols use the same
// wire layout for these requests and events.
func newWaylandClipboard(session *wl.Session) *waylandClipboard {

	var registry [8]wl.GlobalEvent
	return initWaylandClipboard(session, session.AppendGlobalsSnapshot(registry[:0]))
}

func initWaylandClipboard(session *wl.Session, globals []wl.GlobalEvent) *waylandClipboard {
	var seat, ext, wlr wl.GlobalEvent
	for _, global := range globals {
		switch global.Interface {
		case "wl_seat":
			if seat.Interface != "" {
				return nil
			}
			seat = global
		case "ext_data_control_manager_v1":
			if global.Version >= 1 {
				ext = global
				ext.Version = 1
			}
		case "zwlr_data_control_manager_v1":
			if global.Version >= 2 {
				wlr = global
				wlr.Version = 2
			}
		}
	}
	manager := ext
	if manager.Interface == "" {
		manager = wlr
	}
	if seat.Version == 0 || manager.Interface == "" {
		return nil
	}
	c := &waylandClipboard{seat: seat, manager: manager}
	c.session.Store(session)
	return c
}

type waylandClipboardOffer struct {
	device        *waylandClipboardDevice
	wireID        uint32
	utf8          bool
	plain         bool
	otherType     bool
	alternateType bool
	superseded    bool
}

// Offers belong to a device, which owns their context and unregisters them.
func (o *waylandClipboardOffer) ID() uint32      { return o.wireID }
func (o *waylandClipboardOffer) SetID(id uint32) { o.wireID = id }
func (*waylandClipboardOffer) SetCtx(wl.Ctx)     {}

func (o *waylandClipboardOffer) Dispatch(opcode uint32, _ int, data []byte) {
	if opcode != 0 || !o.recordType(data) {
		o.device.invalid = true
	}
}

func (o *waylandClipboardOffer) recordType(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	n := wl.Uint32(data)
	if n < 2 || n > uint32(len(data)-4) || len(data)-4 != (int(n)+3)&^3 || data[3+n] != 0 {
		return false
	}
	switch string(data[4 : 3+n]) {
	case waylandClipboardUTF8:
		o.utf8 = true
	case waylandClipboardPlain:
		o.plain = true
	case "UTF8_STRING", "STRING", "TEXT", "COMPOUND_TEXT", "SAVE_TARGETS":
		// X11 text aliases and the clipboard manager's marker add no format to restore.
	case "text/html", "text/html;charset=utf-8", "text/html;charset=UTF-8",
		"text/markdown", "text/csv", "text/tab-separated-values", "text/rtf", "application/rtf",
		"image/png", "image/jpeg", "image/bmp",
		"text/uri-list", "x-special/gnome-copied-files", "application/x-kde-cutselection", "application/x-qt-image":
		o.alternateType = true
	default:
		o.otherType = true
	}
	return true
}

// Keep transfer hints with their offer, separately for regular and primary.
type selectionHistory struct {
	id uint32
	// Both lengths are bounded by the 16 MiB clipboard read limit.
	lastSize, largeSize uint32
	changes             uint8
	repeatedLarge       bool
	sawIntermediate     bool
	cleared             bool
}

// Four alternating replies establish two short/large pairs. The next
// transfer needs room for a large write but may return only a few bytes.
const alternatingChanges = 3

// Probe up to twice the medium size before reserving a larger result.
// Keep the scratch buffer small enough for a single stack allocation.
const alternatingPrefix = 2 * waylandClipboardMedium

// predictedLarge returns a size estimate and whether the reader should
// confirm it with a bounded prefix before allocating the result.
func (h selectionHistory) predictedLarge(n, pending int) (size int, probe bool) {
	// Reserve more than one send buffer only if the last two large
	// replies agreed.
	if h.changes != alternatingChanges || h.largeSize > waylandClipboardSendBuffer && !h.repeatedLarge {
		return 0, false
	}
	if pending > waylandClipboardMedium-n {
		// A large reply is already queued. Avoid staging it unless
		// this sequence has also included intermediate replies.
		return int(h.largeSize), h.sawIntermediate && h.largeSize > alternatingPrefix && pending <= alternatingPrefix-n
	}
	// The queue may hold only the first write. After a short reply,
	// check for another large one before giving up the estimate.
	if h.lastSize <= waylandClipboardMedium && h.largeSize > alternatingPrefix {
		return int(h.largeSize), true
	}
	return 0, false
}

func (h *selectionHistory) recordSize(n int) {
	if h.lastSize != 0 && (h.lastSize > waylandClipboardMedium) != (n > waylandClipboardMedium) {
		h.changes = min(h.changes+1, alternatingChanges)
	} else {
		h.changes = 0
		h.sawIntermediate = false
	}
	h.lastSize = uint32(n)
	if n <= waylandClipboardMedium {
		return
	}
	if n < alternatingPrefix {
		h.sawIntermediate = true
		// Keep a repeated prediction for one more transfer when a
		// single intermediate reply interrupts an alternating pair.
		if h.changes == alternatingChanges && h.repeatedLarge &&
			h.largeSize > alternatingPrefix && h.largeSize <= waylandClipboardSendBuffer {
			h.repeatedLarge = false
			return
		}
	}
	h.repeatedLarge = h.largeSize == uint32(n)
	h.largeSize = uint32(n)
}

type waylandClipboardDevice struct {
	wl.BaseProxy
	firstOffers    [2]*waylandClipboardOffer
	offers         []*waylandClipboardOffer
	active, other  selectionHistory
	updates        uint64
	initial        [2]waylandClipboardOffer
	selectionEvent uint32
	finished       bool
	invalid        bool
}

func (d *waylandClipboardDevice) Dispatch(opcode uint32, _ int, data []byte) {
	if opcode == 2 { // finished
		d.finished = true
		return
	}
	if len(data) != 4 {
		d.invalid = true
		return
	}
	id := wl.Uint32(data)
	switch opcode {
	case 0: // data_offer
		// A one-shot read cannot use a valid offer if the compositor keeps
		// changing the selection faster than we can finish discovery.
		if id < 0xff000000 || len(d.offers) >= 32 {
			d.invalid = true
			return
		}
		offer := d.newOffer()
		d.Ctx().SetProxy(id, offer)
		if offer.ID() != id {
			d.invalid = true
			return
		}
		d.offers = append(d.offers, offer)
	case 1, 3: // selection, primary_selection
		previous := d.other.id
		if opcode == d.selectionEvent {
			previous = d.active.id
		}
		if previous != 0 && previous != id {
			for i := len(d.offers) - 1; i >= 0; i-- {
				if d.offers[i].ID() == previous {
					d.offers[i].superseded = true
					break
				}
			}
		}
		if opcode == d.selectionEvent {
			d.active = selectionHistory{id: id, cleared: id == 0}
			d.updates++
		} else {
			d.other = selectionHistory{id: id, cleared: id == 0}
		}
	default:
		d.invalid = true
	}
}

// The private device has one reader. Slots beyond the live list are either
// unused or unregistered by refresh. Reset all MIME and selection state
// before assigning a new wire ID, including one reused by the server.
func (d *waylandClipboardDevice) newOffer() *waylandClipboardOffer {
	if n := len(d.offers); n < cap(d.offers) {
		if offer := d.offers[:n+1][n]; offer != nil {
			*offer = waylandClipboardOffer{device: d}
			return offer
		}
	}
	return &waylandClipboardOffer{device: d}
}

// Retire superseded server offers with the next refresh fence. Leave both
// selections, and any offers awaiting a selection event, on the device.
// A failed refresh always discards the entire private connection.
func (d *waylandClipboardDevice) refresh(ctx context.Context, s *wl.Session) error {
	if len(d.offers) < 6 {
		return s.RoundTripUnpublished(ctx, nil, nil)
	}
	var storage [16*8 + 12]byte
	requests := storage[:0]
	live := 0
	for i, offer := range d.offers {
		id := offer.ID()
		if !offer.superseded || id == d.active.id || id == d.other.id {
			d.offers[live], d.offers[i] = offer, d.offers[live]
			live++
			continue
		}
		var destroy [8]byte
		wl.PutUint32(destroy[:4], id)
		wl.PutUint32(destroy[4:], 8<<16|1)
		requests = append(requests, destroy[:]...)
		wl.Unregister(d.Ctx(), offer)
	}
	d.offers = d.offers[:live]
	return s.RoundTripUnpublished(ctx, requests, nil)
}

// An idle data device has seen offers for both selections. Keep their
// IDs and transfer hints separate. Only the current selection advances
// the change counter used to validate an in-flight transfer.
func (d *waylandClipboardDevice) selectPrimary(primary bool) {
	event := uint32(1)
	if primary {
		event = 3
	}
	if d.selectionEvent != event {
		d.selectionEvent = event
		d.active, d.other = d.other, d.active
	}
}

// The device is bound before its private session can be returned or
// cached. A canceled bind always retires the connection.
func (c *waylandClipboard) openDevice(ctx context.Context, s *wl.Session, primary bool) (*waylandClipboardDevice, error) {
	device := &waylandClipboardDevice{}
	for i := range device.initial {
		device.firstOffers[i] = &device.initial[i]
	}
	device.offers = device.firstOffers[:0]
	device.selectPrimary(primary)
	var storage [128]byte
	requests, _, err := c.appendDeviceRequests(storage[:0], s, device)
	if err != nil {
		return nil, err
	}
	if err := s.RoundTripUnpublished(ctx, requests, nil); err != nil {
		return nil, err
	}
	return device, nil
}

func (c *waylandClipboard) appendDeviceRequests(requests []byte, s *wl.Session, device wl.Proxy, observers ...wl.Proxy) ([]byte, *wl.RawProxy, error) {
	seat := &wl.RawProxy{}
	manager := &wl.RawProxy{}
	s.Ctx.Register(seat)
	s.Ctx.Register(manager)
	s.Ctx.Register(device)
	requests, err := s.Registry.AppendBindRequest(requests, c.seat.Name, c.seat.Interface, 1, seat.ID())
	if err != nil {
		return nil, nil, err
	}
	requests, err = s.Registry.AppendBindRequest(requests, c.manager.Name, c.manager.Interface, c.manager.Version, manager.ID())
	if err != nil {
		return nil, nil, err
	}
	var request [16]byte
	wl.PutUint32(request[:4], manager.ID())
	wl.PutUint32(request[4:8], 16<<16|1) // get_data_device
	wl.PutUint32(request[8:12], device.ID())
	wl.PutUint32(request[12:], seat.ID())
	requests = append(requests, request[:]...)
	for _, observer := range observers {
		s.Ctx.Register(observer)
		wl.PutUint32(request[8:12], observer.ID())
		requests = append(requests, request[:]...)
	}
	return requests, manager, nil
}

//nolint:contextcheck // BeginUnpublished wraps the caller's timeout context for exclusive I/O.
func (c *waylandClipboard) read(ctx context.Context, primary bool, transfer *waylandRead) (string, bool, error) {
	s := c.session.Swap(nil)
	if s == nil {
		return "", false, nil
	}
	defer s.Close()
	ctx, cancel := contextutil.WithTimeoutFallback(ctx, 10*time.Second)
	defer cancel()
	if !contextutil.ReusesSerialOperationDeadline(ctx) {
		op := wl.BeginUnpublished(ctx)
		defer op.Stop()
		ctx = op
	}
	// The private read binds a seat, manager and device, then fences
	// the offer and the transfer separately.
	s.Ctx.ReserveClientObjects(5)
	device, err := c.openDevice(ctx, s, primary)
	if err != nil {
		return "", false, err
	}
	if device.invalid {
		return "", true, errors.New("clipboard get: invalid Wayland data offer")
	}
	if device.selectionUnset() {
		if c.socket != nil && c.socket.Matches(s.Sock) {
			return "", true, ErrSelectionUnset
		}
		// An old connection can stay alive after its socket is replaced.
		return "", false, nil
	}

	offer := device.selectedOffer()
	mime := offer.readMIME()
	if mime == "" {
		return "", false, nil
	}
	value, err := transfer.readOffer(ctx, receiveClipboardOffer(s), offer.ID(), mime)
	return value, true, err
}

func (t *waylandRead) readOffer(ctx context.Context, receive clipboardReceiver, id uint32, mime string) (string, error) {
	var value string
	open := openClipboardStream
	if t.observer != nil && t.observer.device.active.changes < alternatingChanges {
		size := int(t.observer.device.active.lastSize)
		open = clipboardTransfer(size)
		if size == 0 || size > waylandClipboardSmall && size <= waylandClipboardMedium {
			open = openMediumClipboardStream
		}
		if size < 4096 {
			v, err := t.readShortOffer(ctx, receive, id, mime, open)
			if err != nil {
				return "", fmt.Errorf("clipboard get: %w", err)
			}
			return v, nil
		}
	}
	err := receiveClipboardRequest(ctx, receive, id, mime, open, nil, nil, func(reader *os.File, _ int) error {
		var readErr error
		value, readErr = t.readText(reader)
		return readErr
	})
	if err != nil {
		return "", fmt.Errorf("clipboard get: %w", err)
	}
	return value, nil
}

func (t *waylandRead) readShortOffer(ctx context.Context, receive clipboardReceiver, id uint32, mime string, open clipboardOpener) (string, error) {
	var first [waylandClipboardSmall + 1]byte
	var value string
	err := receiveClipboardRequest(ctx, receive, id, mime, open, nil, first[:], func(reader *os.File, n int) error {
		if reader == nil {
			value = string(first[:n])
			return nil
		}
		var readErr error
		value, readErr = t.readInitial(reader, first[:], n)
		return readErr
	})
	return value, err
}

// A null selection event confirms absence while the device remains valid.
func (d *waylandClipboardDevice) selectionUnset() bool {
	return d.active.cleared && !d.finished && !d.invalid
}

func (d *waylandClipboardDevice) plainTextOrUnset() bool {
	if d.selectionUnset() {
		return true
	}
	offer := d.selectedOffer()
	return offer != nil && !offer.alternateType && offer.readMIME() != ""
}

func (d *waylandClipboardDevice) selectedOffer() *waylandClipboardOffer {
	if d.finished || d.invalid || d.active.id == 0 {
		return nil
	}
	for i := len(d.offers) - 1; i >= 0; i-- {
		offer := d.offers[i]
		if offer.ID() == d.active.id {
			if offer.otherType {
				return nil
			}
			return offer
		}
	}
	return nil
}

// readMIME follows wl-paste's text precedence for a pipe. Unknown MIME
// types and hints are excluded by selectedOffer.
func (o *waylandClipboardOffer) readMIME() string {
	if o == nil {
		return ""
	}
	if o.utf8 {
		return waylandClipboardUTF8
	}
	if o.plain {
		return waylandClipboardPlain
	}
	return ""
}

func (d *waylandClipboardDevice) waitForWrite(ctx context.Context, session *wl.Session, initial uint64, want string) bool {
	// The observer has exclusive use of this connection until the write is verified.
	if err := session.Ctx.DispatchUntilContext(ctx, func() bool {
		return d.updates != initial || d.finished || d.invalid
	}); err != nil {
		return false
	}
	offer := d.selectedOffer()
	if offer == nil || !offer.utf8 || offer.alternateType {
		return false
	}
	updates := d.updates
	return matchClipboardOffer(ctx, session, offer.ID(), clipboardTransfer(len(want)), nil, want) && d.updates == updates && !d.finished && !d.invalid
}

func matchClipboardOffer[T string | []byte](ctx context.Context, session *wl.Session, id uint32, open clipboardOpener, bind func(int) error, want T) bool {
	var first [4097]byte
	var prefix []byte
	if len(want) < len(first) {
		prefix = first[:len(want)+1]
	}
	var matched bool
	err := receiveClipboardRequest(ctx, receiveClipboardOffer(session), id, waylandClipboardUTF8, open, bind, prefix, func(reader *os.File, n int) error {
		if n > len(want) || string(first[:n]) != string(want[:n]) {
			return nil
		}
		if reader == nil {
			matched = n == len(want)
		} else {
			matched = waylandClipboardMatches(reader, want[n:])
		}
		return nil
	})
	return err == nil && matched
}

func waylandClipboardMatches[T string | []byte](reader *os.File, want T) bool {
	if len(want) > waylandClipboardMedium {
		return matchLargeClipboardStream(reader, want)
	}
	var chunk [waylandClipboardSmall]byte
	return matchClipboardStream(reader, want, chunk[:])
}

// Keep the larger stack frame off the common small-selection path.
//
//go:noinline
func matchLargeClipboardStream[T string | []byte](reader *os.File, want T) bool {
	var chunk [waylandClipboardMedium]byte
	return matchClipboardStream(reader, want, chunk[:])
}

func matchClipboardStream[T string | []byte](reader *os.File, want T, chunk []byte) bool {
	for {
		n, err := reader.Read(chunk)
		if n > len(want) || string(chunk[:n]) != string(want[:n]) {
			return false
		}
		want = want[n:]
		if err != nil {
			return err == io.EOF && len(want) == 0
		}
	}
}

// Pass a blocking write descriptor to the producer via SCM_RIGHTS.
// Only the reader needs Go's poller for cancellation while waiting for EOF.
func openClipboardPipe() (int, int, error) {
	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_CLOEXEC); err != nil {
		return -1, -1, os.NewSyscallError("pipe2", err)
	}
	if err := unix.SetNonblock(fds[0], true); err != nil {
		_ = unix.Close(fds[0])
		_ = unix.Close(fds[1])
		return -1, -1, os.NewSyscallError("fcntl", err)
	}
	return fds[0], fds[1], nil
}

// A known or previously observed large transfer benefits from the socket
// send buffer. The reader must still verify the entire stream through EOF.
func clipboardTransfer(size int) clipboardOpener {
	if size > waylandClipboardMedium {
		return openClipboardStream
	}
	return openClipboardPipe
}

// Give a blocking producer room to run ahead even when the per-user pipe
// budget is tight. The sender only needs a blocking write end.
func openClipboardStream() (int, int, error) {
	return openClipboardSocket(false)
}

// On new and medium offers the default socket buffer lets the writer
// run ahead. Keep the reader pollable while waiting for the final EOF.
func openMediumClipboardStream() (int, int, error) {
	return openClipboardSocket(true)
}

func openClipboardSocket(pollable bool) (int, int, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return openClipboardPipe()
	}
	if !pollable && unix.SetsockoptInt(fds[1], unix.SOL_SOCKET, unix.SO_SNDBUF, waylandClipboardSendBuffer) != nil ||
		unix.Shutdown(fds[0], unix.SHUT_WR) != nil ||
		pollable && unix.SetNonblock(fds[0], true) != nil {
		_ = unix.Close(fds[0])
		_ = unix.Close(fds[1])
		return openClipboardPipe()
	}
	return fds[0], fds[1], nil
}

type clipboardReceiver func(ctx context.Context, id uint32, mime string, writer int) error

func receiveClipboardOffer(session *wl.Session) clipboardReceiver {
	return func(ctx context.Context, id uint32, mime string, writer int) error {
		var request clipboardRequest
		frame, rights := request.encode(id, mime, writer)
		return session.RoundTripUnpublished(ctx, frame, rights)
	}
}

// Start each stack-local control message from the native one-descriptor layout.
var clipboardRights = syscall.UnixRights(0)

// One fresh request per transfer keeps both slices local to the synchronous
// round trip. Reserve the longest offered text MIME plus a display sync.
type clipboardRequest struct {
	control [unix.SizeofCmsghdr + 8]byte
	frame   [12 + (len(waylandClipboardUTF8)+4)&^3 + 12]byte
}

type clipboardOpener func() (int, int, error)

// A producer may have completed a short transfer before the compositor's
// reply. Only nonblocking readers can take this path. Return the consumed
// length and require EOF before treating the prefix as the whole selection.
func readAvailableClipboard(ctx context.Context, fd int, buf []byte) (int, error) {
	n := 0
	for n < len(buf) && ctx.Err() == nil {
		count, err := unix.Read(fd, buf[n:])
		switch err {
		case unix.EINTR:
			continue
		case unix.EAGAIN:
			return n, nil
		case nil:
			if count == 0 {
				return n, io.EOF
			}
			n += count
		default:
			return n, os.NewSyscallError("read", err)
		}
	}
	return n, ctx.Err()
}

// read gets a nil file only after EOF. If a producer is still writing,
// attach the usual cancellation handler before reading the remaining bytes.
func receiveClipboardRequest(ctx context.Context, receive clipboardReceiver, id uint32, mime string, open clipboardOpener, bindWriter func(int) error, prefix []byte, read func(*os.File, int) error) error {
	fd, writer, err := open()
	if err != nil {
		return err
	}
	// Until the pollable file takes ownership, also close the read end if
	// dispatch unwinds while delivering the checked reply.
	defer func() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}()
	if sendErr := sendClipboardRequest(ctx, receive, id, mime, writer, bindWriter); sendErr != nil {
		return sendErr
	}
	var n int
	if len(prefix) != 0 {
		n, err = readAvailableClipboard(ctx, fd, prefix)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = read(nil, n)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
	}
	reader := os.NewFile(uintptr(fd), "clipboard reader")
	fd = -1
	defer reader.Close()
	return readClipboardTail(ctx, reader, n, read)
}

func readClipboardTail(ctx context.Context, reader *os.File, n int, read func(*os.File, int) error) error {
	interrupt := func() {
		// A blocking socket read needs shutdown to wake up. Closing the
		// reader interrupts a pollable pipe, for which shutdown is a no-op.
		if raw, connErr := reader.SyscallConn(); connErr == nil {
			_ = raw.Control(func(fd uintptr) { _ = unix.Shutdown(int(fd), unix.SHUT_RD) })
		}
		_ = reader.Close()
	}
	if op, ok := ctx.(*wl.UnpublishedOperation); ok && op.InterruptTransfer(interrupt) || contextutil.BindSerialTransfer(ctx, interrupt) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
	} else {
		stop := context.AfterFunc(ctx, interrupt)
		defer stop()
	}
	err := read(reader, n)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Release the local write descriptor exactly once before attempting any
// read, including when verification or the checked transfer request fails.
func sendClipboardRequest(ctx context.Context, receive clipboardReceiver, id uint32, mime string, writer int, bindWriter func(int) error) error {
	defer func() { _ = unix.Close(writer) }()
	if bindWriter != nil {
		if bindErr := bindWriter(writer); bindErr != nil {
			return bindErr
		}
	}

	return receive(ctx, id, mime, writer)
}

func (r *clipboardRequest) encode(id uint32, mime string, writer int) ([]byte, []byte) {
	mimeSize := len(mime) + 1
	size := 12 + (mimeSize+3)&^3
	request := r.frame[:size]
	wl.PutUint32(request[:4], id)
	wl.PutUint32(request[4:8], uint32(size)<<16) // receive
	wl.PutUint32(request[8:12], uint32(mimeSize))
	copy(request[12:], mime)
	rights := r.control[:len(clipboardRights)]
	copy(rights, clipboardRights)
	binary.NativeEndian.PutUint32(rights[syscall.CmsgLen(0):], uint32(writer))
	return request, rights
}

// The same source may serve different contents on each request. Allocate
// once for the predicted size, but require EOF before publishing any bytes.
func readSizedWaylandClipboardText(reader *os.File, size int, prefix []byte) (string, error) {
	// Reserve a trailing byte for edits on medium selections. Round up
	// within this tier, keeping larger aligned requests at their size.
	block := 512
	if size > waylandClipboardMedium {
		block = 4096
		coalesceClipboardReads(reader)
	} else if size > waylandClipboardMedium/2 && size < waylandClipboardMedium {
		size++
	}
	size = min((size+block-1)&^(block-1), maxExternalClipboardBytes)
	data := make([]byte, size)
	first := 4096
	if size > waylandClipboardSmall {
		first = size
	}
	offset := len(prefix)
	if offset > 0 {
		copy(data, prefix)
	}
	n, err := io.ReadFull(reader, data[offset:first])
	n += offset
	if err == nil && n < len(data) {
		more, e := io.ReadFull(reader, data[n:])
		n += more
		err = e
	}
	if err == nil {
		var next [1]byte
		_, err = io.ReadFull(reader, next[:])
		if err == nil {
			if n >= maxExternalClipboardBytes {
				return "", executil.ErrOutputLimit
			}
			return readMappedWaylandClipboardText(reader, data, next[:])
		}
	}
	if err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	if n < len(data)/2 {
		return string(data[:n]), nil
	}
	// The result owns this buffer. No later transfer writes into it.
	return unsafe.String(unsafe.SliceData(data), n), nil
}

func (t *waylandRead) readText(reader *os.File) (string, error) {
	// A previous length can size the owned result, never delimit the transfer.
	if t.observer != nil {
		size := int(t.observer.device.active.lastSize)
		if size < 4096 || t.observer.device.active.changes == alternatingChanges {
			return t.readNewSelection(reader)
		}
		return readSizedWaylandClipboardText(reader, size, nil)
	}
	if t.prefix != nil {
		return t.readPrefix(reader, t.prefix, 0, 0)
	}
	return t.readPrefix(reader, make([]byte, 4096), 0, 0)
}

func (t *waylandRead) readNewSelection(reader *os.File) (string, error) {
	// Keep a small selection on the stack until EOF confirms its size.
	var first [waylandClipboardSmall + 1]byte
	return t.readInitial(reader, first[:], 0)
}

func (t *waylandRead) readInitial(reader *os.File, first []byte, n int) (string, error) {
	if n == 0 {
		var err error
		n, err = reader.Read(first)
		if errors.Is(err, io.EOF) {
			return string(first[:n]), nil
		}
		if err != nil {
			return "", err
		}
	}
	if n == len(first) {
		hint := t.observer.device.active
		// When the expected large reply fits the prefix budget, size
		// the result directly even if only the first write has arrived.
		if hint.changes == alternatingChanges && hint.lastSize <= waylandClipboardMedium && hint.largeSize <= alternatingPrefix {
			return readSizedWaylandClipboardText(reader, int(hint.largeSize), first)
		}
		pending := queuedClipboardBytes(reader)
		if size, probe := hint.predictedLarge(n, pending); size != 0 {
			if probe {
				return t.readAlternating(reader, first, size)
			}
			return readSizedWaylandClipboardText(reader, size, first)
		}
		if pending > waylandClipboardMedium-n {
			return t.readLarge(reader, first)
		}
		if pending >= 0 && pending <= waylandClipboardMedium/2-n {
			return t.readSelectionTail(reader, first)
		}
	}
	return t.readPrefix(reader, first, n, 0)
}

// A queue snapshot need not include the entire selection. Keep the next
// block on the stack so a slow writer can't cause a second allocation.
func (t *waylandRead) readSelectionTail(reader *os.File, first []byte) (string, error) {
	var prefix [waylandClipboardMedium/2 + 1]byte
	return t.readPrefix(reader, prefix[:], copy(prefix[:], first), 0)
}

// A shorter reply can cross the medium boundary too. Keep it on the
// stack until EOF or until we know a larger allocation is warranted.
func (t *waylandRead) readAlternating(reader *os.File, first []byte, size int) (string, error) {
	var prefix [alternatingPrefix]byte
	return t.readPrefix(reader, prefix[:], copy(prefix[:], first), size)
}

// readClipboardBlock fills dst across fragmented writes. Only the source
// closing its descriptor establishes the end of the selection.
func readClipboardBlock(reader *os.File, dst []byte) (int, error) {
	n := 0
	for n < len(dst) {
		count, err := reader.Read(dst[n:])
		n += count
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (t *waylandRead) readPrefix(reader *os.File, first []byte, n, prediction int) (string, error) {
	m, err := readClipboardBlock(reader, first[n:])
	n += m
	if errors.Is(err, io.EOF) {
		if t.prefix != nil {
			t.size = n
			return "", nil
		}
		return string(first[:n]), nil
	}
	if err != nil {
		return "", err
	}
	if prediction > 0 {
		return readSizedWaylandClipboardText(reader, prediction, first)
	}
	const limit = waylandClipboardMedium + 1
	size := limit
	if t.observer == nil {
		// A fresh stream has no previous length. Use the queue as a size
		// hint, with one extra byte to distinguish a full read from EOF.
		pending := queuedClipboardBytes(reader)
		if pending > waylandClipboardMedium-n {
			return t.readLarge(reader, first)
		}
		if pending >= 0 {
			size = n + pending + 1
		}
	}
	for {
		value := make([]byte, size)
		prefixLen := copy(value, first)
		count, err := io.ReadFull(reader, value[prefixLen:])
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return unsafe.String(unsafe.SliceData(value), prefixLen+count), nil
		}
		if err != nil {
			return "", err
		}
		if size == limit {
			return t.readLarge(reader, value)
		}
		// More data arrived. Grow once to the regular medium buffer.
		first, size = value, limit
	}
}

func queuedClipboardBytes(reader *os.File) int {
	raw, err := reader.SyscallConn()
	if err != nil {
		return -1
	}
	var pending int
	controlErr := raw.Control(func(fd uintptr) {
		pending, err = unix.IoctlGetInt(int(fd), unix.TIOCINQ)
	})
	if controlErr != nil || err != nil {
		return -1
	}
	return pending
}

func coalesceClipboardReads(reader *os.File) {
	// Past the medium tier, let the kernel combine short writes into
	// larger reads. Pipes use extra capacity instead when available.
	if raw, connErr := reader.SyscallConn(); connErr == nil {
		_ = raw.Control(func(fd uintptr) {
			if unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVLOWAT, maxExternalClipboardBytes) == nil {
				return
			}
			_, _ = unix.FcntlInt(fd, unix.F_SETPIPE_SZ, 1<<20)
		})
	}
}

func (t *waylandRead) readLarge(reader *os.File, value []byte) (string, error) {
	coalesceClipboardReads(reader)
	if t.observer != nil {
		return readMappedWaylandClipboardText(reader, value)
	}
	if t.out != nil && t.mapCommandResult(reader) {
		return "", t.fill(reader, value)
	}
	return readLargeWaylandClipboardText(reader, value)
}

func readLargeWaylandClipboardText(reader *os.File, parts ...[]byte) (string, error) {
	transfer := waylandRead{pages: make([]byte, maxExternalClipboardBytes)}
	if err := transfer.fill(reader, parts...); err != nil {
		return "", err
	}
	// This function owns the buffer exclusively and never writes to it again.
	return unsafe.String(unsafe.SliceData(transfer.pages), transfer.size), nil
}

// readMappedWaylandClipboardText reserves bounded staging space without
// charging the full selection limit to the heap of a resident library caller.
// The returned string owns a copy of just the bytes that arrived.
func readMappedWaylandClipboardText(reader *os.File, parts ...[]byte) (text string, resultErr error) {
	var transfer waylandRead
	if !transfer.mapPages(nil) {
		return readLargeWaylandClipboardText(reader, parts...)
	}
	defer func() {
		if unmapErr := unix.Munmap(transfer.pages); unmapErr != nil {
			text = ""
			resultErr = errors.Join(resultErr, unmapErr)
		}
	}()
	if err := transfer.fill(reader, parts...); err != nil {
		return "", err
	}
	return string(transfer.pages[:transfer.size]), nil
}

// Only the one-shot command may borrow a mapping. The public string API
// and resident observers always receive their own immutable result.
type waylandRead struct {
	prefix      []byte
	observer    *boundClipboardObserver
	out         *os.File
	pages       []byte
	size        int
	pipe        bool
	spliceFlags int
}

// WriteWaylandSelection keeps the checked receive and output errors distinct.
// An unhandled offer leaves normal clipboard fallback to the caller.
func (c *extCmdClipboard) WriteWaylandSelection(ctx context.Context, primary bool, out *os.File) (handled bool, readErr, writeErr error) {
	if !c.nativeWaylandReads || ctx.Err() != nil || primary && len(c.primaryCmd) == 0 {
		return false, nil, nil
	}
	device := c.wayland.Load()
	if device == nil {
		return false, nil, nil
	}
	// Stage short output here until the transfer and its cancellation check
	// have both succeeded. One extra byte distinguishes a full 4 KiB read.
	var prefix [4097]byte
	t := waylandRead{out: out, prefix: prefix[:]}
	defer func() {
		if t.pages != nil {
			_ = unix.Munmap(t.pages)
		}
	}()
	text, handled, err := device.read(ctx, primary, &t)
	if cause := contextutil.ErrorWithCause(ctx); cause != nil {
		return true, cause, nil
	}
	if !handled || err != nil {
		return handled, err, nil
	}
	if t.pages != nil || t.size > 0 {
		return true, nil, t.writeBuffered()
	}
	n, err := out.WriteString(text)
	if err == nil && n != len(text) {
		err = io.ErrShortWrite
	}
	return true, nil, err
}

func (t *waylandRead) mapCommandResult(reader *os.File) bool {
	raw, err := t.out.SyscallConn()
	if err != nil {
		return false
	}
	// Only ordinary write ends have the stream semantics we
	// need. Packet pipes must stay on File.Write.
	err = raw.Control(func(fd uintptr) {
		flags, flagErr := unix.FcntlInt(fd, unix.F_GETFL, 0)
		if flagErr != nil || flags&(unix.O_ACCMODE|unix.O_DIRECT) != unix.O_WRONLY {
			return
		}
		_, pipeErr := unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0)
		t.pipe = pipeErr == nil
		// vmsplice needs its own nonblocking flag to let RawConn.Write
		// wait for readiness and observe the file write deadline.
		if flags&unix.O_NONBLOCK != 0 {
			t.spliceFlags = unix.SPLICE_F_NONBLOCK
		}
	})
	if err != nil {
		return false
	}
	return t.mapPages(reader)
}

func (t *waylandRead) mapPages(reader *os.File) bool {
	// A power-of-two extent allows huge-page alignment.
	data, err := unix.Mmap(-1, 0, maxExternalClipboardBytes, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return false
	}
	// Leave the first 2 MiB on ordinary pages for small selections.
	// A command with at least 1.25 MiB queued can use the
	// same huge-page hint across the whole mapping, including its prefix.
	start := 2 << 20
	if reader != nil && queuedClipboardBytes(reader) >= 1280<<10 {
		start = 0
	}
	_ = unix.Madvise(data[start:], unix.MADV_HUGEPAGE)
	t.pages = data
	return true
}

func (t *waylandRead) fill(reader *os.File, parts ...[]byte) error {
	n := 0
	for _, part := range parts {
		if len(part) > len(t.pages)-n {
			return executil.ErrOutputLimit
		}
		n += copy(t.pages[n:], part)
	}
	m, err := readClipboardBlock(reader, t.pages[n:])
	if err == nil {
		// An exact fit is valid only once the source closes its descriptor.
		var extra [1]byte
		var count int
		if count, err = readClipboardBlock(reader, extra[:]); count != 0 {
			return executil.ErrOutputLimit
		}
	}
	if !errors.Is(err, io.EOF) {
		return err
	}
	t.size = n + m
	return nil
}

func (t *waylandRead) writeBuffered() error {
	remaining := t.pages
	if remaining == nil {
		remaining = t.prefix
	}
	remaining = remaining[:t.size]
	if t.pipe && t.size > 1<<20 {
		var err error
		remaining, err = spliceClipboardPages(t.out, remaining, t.spliceFlags)
		if err != nil {
			return err
		}
	}
	if len(remaining) == 0 {
		return nil
	}
	n, err := t.out.Write(remaining)
	if err == nil && n != len(remaining) {
		return io.ErrShortWrite
	}
	return err
}

// The pipe may retain references after the syscall returns. Never mutate
// or recycle these pages. The caller unmaps its view after writing.
// If the kernel disallows vmsplice, write only the unconsumed suffix.
func spliceClipboardPages(out *os.File, remaining []byte, flags int) ([]byte, error) {
	raw, err := out.SyscallConn()
	if err != nil {
		return nil, err
	}
	var failure error
	err = raw.Write(func(fd uintptr) bool {
		for len(remaining) > 0 {
			v := [1]unix.Iovec{{Base: &remaining[0]}}
			v[0].SetLen(len(remaining))
			n, e := unix.Vmsplice(int(fd), v[:], flags)
			switch e {
			case unix.EINTR:
				continue
			case unix.EAGAIN:
				return false
			case unix.ENOSYS, unix.EINVAL, unix.EPERM:
				return true
			case nil:
				if n == 0 {
					failure = io.ErrShortWrite
					return true
				}
				remaining = remaining[n:]
			default:
				failure = e
				return true
			}
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	return remaining, failure
}
