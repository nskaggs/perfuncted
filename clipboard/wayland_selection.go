package clipboard

import (
	"context"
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
	waylandClipboardUTF8   = "text/plain;charset=utf-8"
	waylandClipboardPlain  = "text/plain"
	waylandClipboardMedium = 64 << 10
)

type waylandClipboard struct {
	session atomic.Pointer[wl.Session]
	seat    wl.GlobalEvent
	manager wl.GlobalEvent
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
	wl.BaseProxy
	device        *waylandClipboardDevice
	utf8          bool
	plain         bool
	otherType     bool
	alternateType bool
}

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
	case "UTF8_STRING", "STRING", "TEXT":
	case "text/html", "text/rtf", "application/rtf", "image/png",
		"text/uri-list", "x-special/gnome-copied-files", "application/x-kde-cutselection", "application/x-qt-image":
		o.alternateType = true
	default:
		o.otherType = true
	}
	return true
}

type waylandClipboardDevice struct {
	wl.BaseProxy
	firstOffers    [2]*waylandClipboardOffer
	offers         []*waylandClipboardOffer
	selectionEvent uint32
	selected       uint32
	updates        uint64
	lastSize       int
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
		offer := &waylandClipboardOffer{device: d}
		d.Ctx().SetProxy(id, offer)
		if offer.ID() != id {
			d.invalid = true
			return
		}
		d.offers = append(d.offers, offer)
	case 1, 3: // selection, primary_selection
		if opcode == d.selectionEvent {
			d.selected = id
			d.updates++
			d.lastSize = 0
		}
	default:
		d.invalid = true
	}
}

func (c *waylandClipboard) openDevice(ctx context.Context, s *wl.Session, primary bool) (*waylandClipboardDevice, error) {
	device := &waylandClipboardDevice{selectionEvent: 1}
	device.offers = device.firstOffers[:0]
	if primary {
		device.selectionEvent = 3
	}
	var storage [128]byte
	requests, _, err := c.appendDeviceRequests(storage[:0], s, device)
	if err != nil {
		return nil, err
	}
	if err := s.Display.RoundTripAfter(ctx, requests, nil); err != nil {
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

func (c *waylandClipboard) read(ctx context.Context, primary bool, transfer *waylandRead) (string, bool, error) {
	s := c.session.Swap(nil)
	if s == nil {
		return "", false, nil
	}
	defer s.Close()
	ctx, cancel := contextutil.WithTimeoutFallback(ctx, 10*time.Second)
	defer cancel()
	device, err := c.openDevice(ctx, s, primary)
	if err != nil {
		return "", false, err
	}
	if device.invalid {
		return "", true, errors.New("clipboard get: invalid Wayland data offer")
	}

	offer := device.selectedOffer()
	mime := offer.readMIME()
	if mime == "" {
		return "", false, nil
	}
	value, err := transfer.readOffer(ctx, s.Display.RoundTripAfter, offer.ID(), mime)
	return value, true, err
}

func (t *waylandRead) readOffer(ctx context.Context, receive func(context.Context, []byte, []byte) error, id uint32, mime string) (string, error) {
	var value string
	open := openClipboardStream
	if t.observer != nil {
		open = clipboardTransfer(t.observer.device.lastSize)
	}
	err := receiveWaylandClipboardData(ctx, receive, id, mime, open, nil, func(reader *os.File) error {
		var readErr error
		value, readErr = t.readText(reader)
		return readErr
	})
	if err != nil {
		return "", fmt.Errorf("clipboard get: %w", err)
	}
	return value, nil
}

func (d *waylandClipboardDevice) selectedOffer() *waylandClipboardOffer {
	if d.finished || d.invalid || d.selected == 0 {
		return nil
	}
	for i := len(d.offers) - 1; i >= 0; i-- {
		offer := d.offers[i]
		if offer.ID() == d.selected {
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
	for d.updates == initial && !d.finished && !d.invalid {
		if err := session.Ctx.DispatchContext(ctx); err != nil {
			return false
		}
	}
	offer := d.selectedOffer()
	if offer == nil || !offer.utf8 || offer.alternateType {
		return false
	}
	updates := d.updates
	var match bool
	err := receiveWaylandClipboardData(ctx, session.Display.RoundTripAfter, offer.ID(), waylandClipboardUTF8, clipboardTransfer(len(want)), nil, func(reader *os.File) error {
		match = waylandClipboardMatches(reader, want)
		return nil
	})
	return err == nil && match && d.updates == updates && !d.finished && !d.invalid
}

func waylandClipboardMatches[T string | []byte](reader *os.File, want T) bool {
	var chunk [8192]byte
	for {
		n, err := reader.Read(chunk[:])
		if n > len(want) || string(chunk[:n]) != string(want[:n]) {
			return false
		}
		want = want[n:]
		if err != nil {
			return err == io.EOF && len(want) == 0
		}
	}
}

// A known or previously observed large transfer benefits from the socket
// send buffer. The reader must still verify the entire stream through EOF.
func clipboardTransfer(size int) func() (*os.File, *os.File, error) {
	if size > waylandClipboardMedium {
		return openClipboardStream
	}
	return os.Pipe
}

// Give a blocking producer room to run ahead even when the per-user pipe
// budget is tight. The sender only needs a blocking write end.
func openClipboardStream() (*os.File, *os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return os.Pipe()
	}
	if unix.SetsockoptInt(fds[1], unix.SOL_SOCKET, unix.SO_SNDBUF, 1<<20) != nil ||
		unix.Shutdown(fds[0], unix.SHUT_WR) != nil {
		_ = unix.Close(fds[0])
		_ = unix.Close(fds[1])
		return os.Pipe()
	}
	return os.NewFile(uintptr(fds[0]), "clipboard reader"), os.NewFile(uintptr(fds[1]), "clipboard writer"), nil
}

func receiveWaylandClipboardData(ctx context.Context, receive func(context.Context, []byte, []byte) error, id uint32, mime string, open func() (*os.File, *os.File, error), bindWriter func(*os.File) error, read func(*os.File) error) error {
	reader, writer, err := open()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()
	if bindWriter != nil {
		if bindErr := bindWriter(writer); bindErr != nil {
			return bindErr
		}
	}

	const maxRequest = 12 + (len(waylandClipboardUTF8)+4)&^3
	mimeSize := len(mime) + 1
	size := 12 + (mimeSize+3)&^3
	var request [maxRequest + 12]byte // room for the appended display sync request
	wl.PutUint32(request[:4], id)
	wl.PutUint32(request[4:8], uint32(size)<<16) // receive
	wl.PutUint32(request[8:12], uint32(mimeSize))
	copy(request[12:], mime)
	if tripErr := receive(ctx, request[:size], syscall.UnixRights(int(writer.Fd()))); tripErr != nil {
		return tripErr
	}
	_ = writer.Close()

	stop := context.AfterFunc(ctx, func() {
		// A blocking socket read needs shutdown to wake up. Closing the
		// reader interrupts a pollable pipe, for which shutdown is a no-op.
		if raw, connErr := reader.SyscallConn(); connErr == nil {
			_ = raw.Control(func(fd uintptr) { _ = unix.Shutdown(int(fd), unix.SHUT_RD) })
		}
		_ = reader.Close()
	})
	defer stop()
	err = read(reader)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// The same source may serve different contents on each request. Allocate
// once for the last size, but require EOF before publishing any bytes.
func readSizedWaylandClipboardText(reader *os.File, size int) (string, error) {
	// Leave room for small edits within the current block. Keep aligned
	// requests at their original size, including the exact transfer limit.
	block := 512
	if size > waylandClipboardMedium {
		block = 4096
		coalesceClipboardReads(reader)
	}
	size = min((size+block-1)&^(block-1), maxExternalClipboardBytes)
	data := make([]byte, size)
	first := 4096
	if size > waylandClipboardMedium {
		first = size
	}
	n, err := io.ReadFull(reader, data[:first])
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
	observer := t.observer
	const prefixSize = 4096
	// Keep the existing two-stage reads when the predicted size would
	// save less than half of the medium buffer. Larger selections would
	// otherwise need a separate mapping and a copy of the full result.
	if observer != nil {
		size := observer.device.lastSize
		if size >= prefixSize && (size <= waylandClipboardMedium/2 || size > waylandClipboardMedium) {
			return readSizedWaylandClipboardText(reader, size)
		}
	}
	var first []byte
	if observer == nil {
		first = make([]byte, prefixSize)
	} else {
		if observer.prefix == nil {
			observer.prefix = make([]byte, prefixSize)
		}
		first = observer.prefix
		defer clear(first)
	}
	// A concrete file read lets the one-shot prefix stay on the stack.
	// Treat a short read as data, including across fragmented writes.
	n := 0
	for n < len(first) {
		count, err := reader.Read(first[n:])
		n += count
		if err == io.EOF {
			return string(first[:n]), nil
		}
		if err != nil {
			return "", err
		}
	}
	value := make([]byte, waylandClipboardMedium+1)
	prefixLen := copy(value, first[:n])
	n, err := io.ReadFull(reader, value[prefixLen:])
	if err == nil {
		return t.readLarge(reader, value)
	}
	if err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	return unsafe.String(unsafe.SliceData(value), prefixLen+n), nil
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
	if t.out != nil && t.mapCommandResult() {
		return "", t.fill(reader, value)
	}
	return readLargeWaylandClipboardText(reader, value)
}

func readLargeWaylandClipboardText(reader *os.File, parts ...[]byte) (string, error) {
	// Read directly into the final buffer. The extra byte detects overflow
	// while still distinguishing a selection exactly at the limit from EOF.
	data := make([]byte, maxExternalClipboardBytes+1)
	n, err := fillWaylandClipboardBuffer(reader, data, parts...)
	if err != nil {
		return "", err
	}
	// This function owns data exclusively and never writes to it again.
	return unsafe.String(unsafe.SliceData(data), n), nil
}

// readMappedWaylandClipboardText reserves bounded staging space without
// charging the full selection limit to the heap of a resident library caller.
// The returned string owns a copy of just the bytes that arrived.
func readMappedWaylandClipboardText(reader *os.File, parts ...[]byte) (text string, resultErr error) {
	data, err := unix.Mmap(-1, 0, maxExternalClipboardBytes+1, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return readLargeWaylandClipboardText(reader, parts...)
	}
	defer func() {
		if unmapErr := unix.Munmap(data); unmapErr != nil {
			text = ""
			resultErr = errors.Join(resultErr, unmapErr)
		}
	}()
	n, err := fillWaylandClipboardBuffer(reader, data, parts...)
	if err != nil {
		return "", err
	}
	return string(data[:n]), nil
}

func fillWaylandClipboardBuffer(reader *os.File, data []byte, parts ...[]byte) (int, error) {
	prefixLen := 0
	for _, part := range parts {
		prefixLen += copy(data[prefixLen:], part)
	}
	n, err := io.ReadFull(reader, data[prefixLen:])
	if prefixLen+n > maxExternalClipboardBytes {
		return 0, executil.ErrOutputLimit
	}
	if err != io.EOF && err != io.ErrUnexpectedEOF {
		return 0, err
	}
	return prefixLen + n, nil
}

// Only the one-shot command may borrow a mapping. The public string API
// and resident observers always receive their own immutable result.
type waylandRead struct {
	observer *boundClipboardObserver
	out      *os.File
	pages    []byte
	size     int
	pipe     bool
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
	t := waylandRead{out: out}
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
	if t.pages != nil {
		return true, nil, t.writePages()
	}
	n, err := out.WriteString(text)
	if err == nil && n != len(text) {
		err = io.ErrShortWrite
	}
	return true, nil, err
}

func (t *waylandRead) mapCommandResult() bool {
	raw, err := t.out.SyscallConn()
	if err != nil {
		return false
	}
	// Only ordinary blocking write ends have the stream semantics we
	// need. Keep nonblocking descriptors and packet pipes on File.Write.
	err = raw.Control(func(fd uintptr) {
		flags, flagErr := unix.FcntlInt(fd, unix.F_GETFL, 0)
		if flagErr != nil || flags&(unix.O_ACCMODE|unix.O_DIRECT|unix.O_NONBLOCK) != unix.O_WRONLY {
			return
		}
		_, pipeErr := unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0)
		t.pipe = pipeErr == nil
	})
	if err != nil {
		return false
	}
	// A power-of-two extent allows huge-page alignment. Keep the prefix
	// on ordinary pages to avoid charging small selections for a full page.
	data, err := unix.Mmap(-1, 0, maxExternalClipboardBytes, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return false
	}
	_ = unix.Madvise(data[2<<20:], unix.MADV_HUGEPAGE)
	t.pages = data
	return true
}

func (t *waylandRead) fill(reader *os.File, prefix []byte) error {
	n := copy(t.pages, prefix)
	m, err := io.ReadFull(reader, t.pages[n:])
	if err == nil {
		// An exact fit is valid only once the source closes its descriptor.
		var extra [1]byte
		if _, err = io.ReadFull(reader, extra[:]); err == nil {
			return executil.ErrOutputLimit
		}
	}
	if err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}
	t.size = n + m
	return nil
}

func (t *waylandRead) writePages() error {
	remaining := t.pages[:t.size]
	if t.pipe && t.size > 1<<20 {
		var err error
		remaining, err = spliceClipboardPages(t.out, remaining)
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
func spliceClipboardPages(out *os.File, remaining []byte) ([]byte, error) {
	raw, err := out.SyscallConn()
	if err != nil {
		return nil, err
	}
	var failure error
	err = raw.Write(func(fd uintptr) bool {
		for len(remaining) > 0 {
			v := [1]unix.Iovec{{Base: &remaining[0]}}
			v[0].SetLen(len(remaining))
			n, e := unix.Vmsplice(int(fd), v[:], 0)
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
