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

const waylandClipboardUTF8 = "text/plain;charset=utf-8"

type waylandClipboard struct {
	session atomic.Pointer[wl.Session]
	seat    wl.GlobalEvent
	manager wl.GlobalEvent
}

// newWaylandClipboard takes ownership only when the discovered data-control
// interface and seat can serve the one-shot command. Both protocols use the same
// wire layout for these requests and events.
func newWaylandClipboard(session *wl.Session) *waylandClipboard {
	var seat, ext, wlr wl.GlobalEvent
	for _, global := range session.GlobalsSnapshot() {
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
	wl.RawProxy
	utf8      bool
	otherType bool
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
	case "text/plain", "UTF8_STRING", "STRING", "TEXT":
	default:
		o.otherType = true
	}
	return true
}

type waylandClipboardDevice struct {
	wl.RawProxy
	offers         map[uint32]*waylandClipboardOffer
	selectionEvent uint32
	selected       uint32
	updates        uint64
	finished       bool
	invalid        bool
}

func (d *waylandClipboardDevice) onEvent(opcode uint32, _ int, data []byte) {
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
		offer := &waylandClipboardOffer{}
		offer.OnEvent = func(opcode uint32, _ int, data []byte) {
			if opcode != 0 || !offer.recordType(data) {
				d.invalid = true
			}
		}
		d.Ctx().SetProxy(id, offer)
		if offer.ID() != id {
			d.invalid = true
			return
		}
		d.offers[id] = offer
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
	device := &waylandClipboardDevice{offers: make(map[uint32]*waylandClipboardOffer), selectionEvent: 1}
	if primary {
		device.selectionEvent = 3
	}
	device.OnEvent = device.onEvent
	var storage [128]byte
	requests, _, err := c.appendDeviceRequests(storage[:0], s, &device.RawProxy)
	if err != nil {
		return nil, err
	}
	if err := s.Display.RoundTripAfter(ctx, requests, nil); err != nil {
		return nil, err
	}
	return device, nil
}

func (c *waylandClipboard) appendDeviceRequests(requests []byte, s *wl.Session, device *wl.RawProxy) ([]byte, *wl.RawProxy, error) {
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
	return append(requests, request[:]...), manager, nil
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

	offer := device.textOffer()
	if offer == nil {
		return "", false, nil
	}
	// Only the canonical UTF-8 representation and its text aliases take the
	// direct path. Let the helper handle other MIME formats and hints.
	value, err := readWaylandClipboardOffer(ctx, s, offer.ID(), readLargeWaylandClipboardText)
	return value, true, err
}

func readWaylandClipboardOffer(ctx context.Context, s *wl.Session, id uint32, readLarge func(*os.File, []byte) (string, error)) (string, error) {
	var value string
	err := receiveWaylandClipboard(ctx, s, id, func(reader *os.File) error {
		var readErr error
		value, readErr = readWaylandClipboardText(reader, readLarge)
		return readErr
	})
	if err != nil {
		return "", fmt.Errorf("clipboard get: %w", err)
	}
	return value, nil
}

func (d *waylandClipboardDevice) textOffer() *waylandClipboardOffer {
	offer := d.offers[d.selected]
	if d.finished || d.invalid || offer == nil || !offer.utf8 || offer.otherType {
		return nil
	}
	return offer
}

func (d *waylandClipboardDevice) waitForWrite(ctx context.Context, session *wl.Session, initial uint64, want string) bool {
	for d.updates == initial && !d.finished && !d.invalid {
		if err := session.Ctx.DispatchContext(ctx); err != nil {
			return false
		}
	}
	offer := d.textOffer()
	if offer == nil {
		return false
	}
	updates := d.updates
	var match bool
	err := receiveWaylandClipboard(ctx, session, offer.ID(), func(reader *os.File) error {
		match = waylandClipboardMatches(reader, want)
		return nil
	})
	return err == nil && match && d.updates == updates && !d.finished && !d.invalid
}

func waylandClipboardMatches(reader io.Reader, want string) bool {
	var chunk [8192]byte
	for {
		n, err := reader.Read(chunk[:])
		if n > len(want) || string(chunk[:n]) != want[:n] {
			return false
		}
		want = want[n:]
		if err != nil {
			return err == io.EOF && want == ""
		}
	}
}

func receiveWaylandClipboard(ctx context.Context, s *wl.Session, id uint32, read func(*os.File) error) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()

	const mimeSize = len(waylandClipboardUTF8) + 1
	const size = 12 + (mimeSize+3)&^3
	var request [size + 12]byte // room for the appended display sync request
	wl.PutUint32(request[:4], id)
	wl.PutUint32(request[4:8], uint32(size)<<16) // receive
	wl.PutUint32(request[8:12], uint32(mimeSize))
	copy(request[12:], waylandClipboardUTF8)
	if tripErr := s.Display.RoundTripAfter(ctx, request[:size], syscall.UnixRights(int(writer.Fd()))); tripErr != nil {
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
func readMappedWaylandClipboardText(reader *os.File, prefix []byte) (string, error) {
	data, err := unix.Mmap(-1, 0, maxExternalClipboardBytes+1, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return readLargeWaylandClipboardText(reader, prefix)
	}
	defer unix.Munmap(data)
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
