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
	waylandClipboardUTF8  = "text/plain;charset=utf-8"
	waylandClipboardPlain = "text/plain"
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
	case "text/html", "text/rtf", "application/rtf", "image/png":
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

func (c *waylandClipboard) read(ctx context.Context, primary bool) (string, bool, error) {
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
	value, err := readWaylandClipboardOffer(ctx, s.Display.RoundTripAfter, offer.ID(), mime, readLargeWaylandClipboardText)
	return value, true, err
}

func readWaylandClipboardOffer(ctx context.Context, receive func(context.Context, []byte, []byte) error, id uint32, mime string, readLarge func(*os.File, []byte) (string, error)) (string, error) {
	var value string
	err := receiveWaylandClipboardWithPipe(ctx, receive, id, mime, nil, func(reader *os.File) error {
		var readErr error
		value, readErr = readWaylandClipboardText(reader, readLarge)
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
	err := receiveWaylandClipboard(ctx, session, offer.ID(), waylandClipboardUTF8, func(reader *os.File) error {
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

func receiveWaylandClipboard(ctx context.Context, s *wl.Session, id uint32, mime string, read func(*os.File) error) error {
	return receiveWaylandClipboardWithPipe(ctx, s.Display.RoundTripAfter, id, mime, nil, read)
}

func receiveWaylandClipboardWithPipe(ctx context.Context, receive func(context.Context, []byte, []byte) error, id uint32, mime string, bindWriter func(*os.File) error, read func(*os.File) error) error {
	reader, writer, err := os.Pipe()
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

	stop := context.AfterFunc(ctx, func() { _ = reader.Close() })
	defer stop()
	err = read(reader)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func readWaylandClipboardText(reader *os.File, readLarge func(*os.File, []byte) (string, error)) (string, error) {
	var first [4096]byte
	n, err := io.ReadFull(reader, first[:])
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return string(first[:n]), nil
	}
	if err != nil {
		return "", err
	}
	// Look one byte past 64 KiB before committing to the maximum-sized
	// allocation. An offer of exactly 64 KiB stays in this buffer.
	const mediumCapacity = (64 << 10) + 1
	value := make([]byte, mediumCapacity)
	prefixLen := copy(value, first[:n])
	n, err = io.ReadFull(reader, value[prefixLen:])
	if err == nil {
		// Increase room for the producer only after the transfer reaches this
		// size. The kernel may decline the request under pipe memory limits.
		if raw, connErr := reader.SyscallConn(); connErr == nil {
			_ = raw.Control(func(fd uintptr) {
				_, _ = unix.FcntlInt(fd, unix.F_SETPIPE_SZ, 1<<20)
			})
		}
		return readLarge(reader, value)
	}
	if err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	return unsafe.String(unsafe.SliceData(value), prefixLen+n), nil
}

func readLargeWaylandClipboardText(reader *os.File, prefix []byte) (string, error) {
	// Read directly into the final buffer. The extra byte detects overflow
	// while still distinguishing a selection exactly at the limit from EOF.
	data := make([]byte, maxExternalClipboardBytes+1)
	n, err := fillWaylandClipboardBuffer(reader, data, prefix)
	if err != nil {
		return "", err
	}
	// This function owns data exclusively and never writes to it again.
	return unsafe.String(unsafe.SliceData(data), n), nil
}

// readMappedWaylandClipboardText reserves bounded staging space without
// charging the full selection limit to the heap of a resident library caller.
// The returned string owns a copy of just the bytes that arrived.
func readMappedWaylandClipboardText(reader *os.File, prefix []byte) (text string, resultErr error) {
	data, err := unix.Mmap(-1, 0, maxExternalClipboardBytes+1, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return readLargeWaylandClipboardText(reader, prefix)
	}
	defer func() {
		if unmapErr := unix.Munmap(data); unmapErr != nil {
			text = ""
			resultErr = errors.Join(resultErr, unmapErr)
		}
	}()
	n, err := fillWaylandClipboardBuffer(reader, data, prefix)
	if err != nil {
		return "", err
	}
	return string(data[:n]), nil
}

func fillWaylandClipboardBuffer(reader *os.File, data, prefix []byte) (int, error) {
	prefixLen := copy(data, prefix)
	n, err := io.ReadFull(reader, data[prefixLen:])
	if prefixLen+n > maxExternalClipboardBytes {
		return 0, executil.ErrOutputLimit
	}
	if err != io.EOF && err != io.ErrUnexpectedEOF {
		return 0, err
	}
	return prefixLen + n, nil
}
