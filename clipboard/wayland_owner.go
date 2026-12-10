package clipboard

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

// WaylandOwnerCommand is the CLI's private subprocess operation.
const WaylandOwnerCommand = "__wayland-clipboard-owner"

const (
	clipboardOwnerPublish = 1
	clipboardOwnerConnect = 2
)

var clipboardTextTypes = []string{waylandClipboardUTF8, "text/plain", "UTF8_STRING", "STRING", "TEXT"}

// ServeWaylandOwner owns the selection until the compositor cancels it. The
// parent passes private, seekable input and a separate readiness descriptor.
func ServeWaylandOwner(ctx context.Context, socket string, input, ready *os.File) error {
	return serveWaylandOwner(ctx, socket, input, ready, false)
}

// ServePreparedWaylandOwner stages input, then awaits approval to connect.
func ServePreparedWaylandOwner(ctx context.Context, socket string, input, ready *os.File) error {
	return serveWaylandOwner(ctx, socket, input, ready, true)
}

//nolint:gocyclo // Owner handshake, input-file validation and selection publication share one connection lifetime.
func serveWaylandOwner(ctx context.Context, socket string, input, ready *os.File, prepare bool) error {
	status, err := ready.Stat()
	if err != nil || status.Mode()&(os.ModeNamedPipe|os.ModeSocket) == 0 {
		return errors.New("clipboard owner: readiness descriptor required")
	}
	defer ready.Close()
	info, err := input.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxExternalClipboardBytes {
		return errors.New("clipboard owner: invalid input file")
	}
	// The private file is complete before the owner starts. Reserve one extra
	// byte to detect growth without reallocating while reading the payload.
	data := make([]byte, int(info.Size())+1)
	n, err := io.ReadFull(input, data)
	_ = input.Close()
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New("clipboard owner: invalid input file")
	}
	data = data[:n]
	if !utf8.Valid(data) {
		return errors.New("clipboard owner: invalid UTF-8 input")
	}
	setup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if prepare {
		if status.Mode()&os.ModeSocket == 0 {
			return errors.New("clipboard owner: readiness socket required")
		}
		if err := waitForClipboardOwnerPermission(setup, ready, clipboardOwnerConnect); err != nil {
			return err
		}
	}
	s, err := wl.NewOwnedFDSessionContext(setup, socket)
	if err != nil {
		return err
	}
	defer s.Close()
	clipboard := newWaylandClipboard(s)
	if clipboard == nil {
		return errors.New("clipboard owner: unsupported seat or data control protocol")
	}
	device := &clipboardOwnerDevice{context: ctx}
	device.OnEvent = device.onEvent
	var storage [320]byte
	requests, manager, err := clipboard.appendDeviceRequests(storage[:0], s, &device.RawProxy)
	if err != nil {
		return err
	}
	source := &clipboardOwnerSource{data: data, transfers: make(chan struct{}, 32)}
	// The data requests carry independent file descriptors. Once the
	// compositor cancels the selection, stop dispatching but let accepted
	// requests finish before the owner process exits.
	defer source.drainTransfers()
	source.OnEvent = source.onEvent
	s.Ctx.Register(source)
	requests = appendClipboardRequest(requests, manager.ID(), 0, source.ID()) // create_data_source
	for _, mime := range clipboardTextTypes {
		size := (len(mime) + 4) &^ 3
		requests = appendClipboardRequest(requests, source.ID(), 0, uint32(len(mime)+1)) // offer
		wl.PutUint32(requests[len(requests)-8:], uint32(12+size)<<16)
		start := len(requests)
		requests = append(requests, make([]byte, size)...)
		copy(requests[start:], mime)
	}
	requests = appendClipboardRequest(requests, device.ID(), 0, source.ID()) // set_selection
	if status.Mode()&os.ModeSocket != 0 {
		if err := waitForClipboardOwnerPermission(setup, ready, clipboardOwnerPublish); err != nil {
			return err
		}
	}
	if err := s.Display.RoundTripAfter(setup, requests, nil); err != nil {
		return err
	}
	if device.err != nil {
		return device.err
	}
	if source.canceled {
		return errors.New("clipboard owner: selection was replaced during setup")
	}
	if _, err := ready.Write([]byte{1}); err != nil {
		return err
	}
	_ = ready.Close()
	cancel()
	for device.err == nil && !source.canceled {
		if err := s.Ctx.DispatchContext(ctx); err != nil {
			return err
		}
	}
	return device.err
}

func waitForClipboardOwnerPermission(ctx context.Context, ready *os.File, allow byte) error {
	deadline, _ := ctx.Deadline()
	if err := ready.SetReadDeadline(deadline); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = ready.Close() })
	defer stop()
	var received [1]byte
	if _, err := io.ReadFull(ready, received[:]); err != nil || received[0] != allow {
		return errors.New("clipboard owner: permission was canceled")
	}
	return ctx.Err()
}

func appendClipboardRequest(dst []byte, object, opcode, value uint32) []byte {
	var request [12]byte
	wl.PutUint32(request[:4], object)
	wl.PutUint32(request[4:8], 12<<16|opcode)
	wl.PutUint32(request[8:], value)
	return append(dst, request[:]...)
}

type clipboardOwnerDevice struct {
	wl.RawProxy
	context   context.Context //nolint:containedctx // Protocol event callbacks share the owner lifetime.
	announced uint32
	selected  [2]uint32
	err       error
}

func (d *clipboardOwnerDevice) onEvent(opcode uint32, _ int, data []byte) {
	if d.err != nil {
		return
	}
	if opcode == 2 || opcode > 3 || len(data) != 4 {
		d.err = errors.New("clipboard owner: data device finished or invalid")
		return
	}
	id := wl.Uint32(data)
	if opcode == 0 { // data_offer
		if id < 0xff000000 || d.announced != 0 || id == d.selected[0] || id == d.selected[1] {
			d.err = errors.New("clipboard owner: invalid offer identity")
			return
		}
		d.announced = id
		return
	}
	if id != d.announced {
		d.err = errors.New("clipboard owner: selection without matching offer")
		return
	}
	index := (opcode - 1) / 2 // selection or primary_selection
	if previous := d.selected[index]; previous != 0 {
		var request [8]byte
		wl.PutUint32(request[:4], previous)
		wl.PutUint32(request[4:], 8<<16|1) // destroy offer
		ctx, cancel := context.WithTimeout(d.context, time.Second)
		defer cancel()
		d.err = d.Ctx().WriteMsgContext(ctx, request[:], nil)
	}
	d.selected[index] = id
	d.announced = 0
}

type clipboardOwnerSource struct {
	wl.RawProxy
	data      []byte
	transfers chan struct{}
	active    sync.WaitGroup
	canceled  bool
}

// drainTransfers is called after the last dispatch (including setup errors).
// Each admitted write has its own bounded deadline.
func (s *clipboardOwnerSource) drainTransfers() {
	s.canceled = true
	s.active.Wait()
}

func (s *clipboardOwnerSource) EventHasFD(opcode uint32) bool { return opcode == 0 }

func (s *clipboardOwnerSource) onEvent(opcode uint32, fd int, data []byte) {
	if opcode != 0 { // cancelled or invalid source event
		s.canceled = true
		return
	}
	if s.canceled || !validClipboardRequestMIME(data) || unix.SetNonblock(fd, true) != nil {
		_ = unix.Close(fd)
		return
	}
	select {
	case s.transfers <- struct{}{}:
		s.active.Go(func() {
			defer func() { <-s.transfers }()
			out := os.NewFile(uintptr(fd), "clipboard-request")
			defer out.Close()
			// Refuse descriptors without deadline support: the owner must
			// be able to drain even when a reader stops consuming bytes.
			if err := out.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return
			}
			_, _ = out.Write(s.data)
		})
	default:
		_ = unix.Close(fd)
	}
}

func validClipboardRequestMIME(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	n := wl.Uint32(data)
	return n > 1 && n <= uint32(len(data)-4) && len(data)-4 == (int(n)+3)&^3 && data[3+n] == 0 &&
		slices.Contains(clipboardTextTypes, string(data[4:3+n]))
}
