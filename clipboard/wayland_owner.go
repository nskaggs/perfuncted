package clipboard

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

// WaylandOwnerCommand is the CLI's private subprocess operation.
const WaylandOwnerCommand = "__wayland-clipboard-owner"

var clipboardTextTypes = []string{waylandClipboardUTF8, "text/plain", "UTF8_STRING", "STRING", "TEXT"}

// ServeWaylandOwner owns the selection until the compositor cancels it. The
// parent passes private, seekable input and a separate readiness pipe.
func ServeWaylandOwner(ctx context.Context, socket string, input, ready *os.File) error {
	if info, err := ready.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("clipboard owner: readiness pipe required")
	}
	defer ready.Close()
	if info, err := input.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > maxExternalClipboardBytes {
		return errors.New("clipboard owner: invalid input file")
	}
	data, err := io.ReadAll(io.LimitReader(input, maxExternalClipboardBytes+1))
	_ = input.Close()
	if err != nil || len(data) > maxExternalClipboardBytes || !utf8.Valid(data) {
		return errors.New("clipboard owner: invalid UTF-8 input")
	}
	setup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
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
	manager, err := clipboard.bindDevice(setup, s, &device.RawProxy)
	if err != nil {
		return err
	}
	source := &clipboardOwnerSource{data: data, transfers: make(chan struct{}, 32)}
	source.OnEvent = source.onEvent
	s.Ctx.Register(source)
	var storage [192]byte
	requests := appendClipboardRequest(storage[:0], manager.ID(), 0, source.ID()) // create_data_source
	for _, mime := range clipboardTextTypes {
		size := (len(mime) + 4) &^ 3
		requests = appendClipboardRequest(requests, source.ID(), 0, uint32(len(mime)+1)) // offer
		wl.PutUint32(requests[len(requests)-8:], uint32(12+size)<<16)
		start := len(requests)
		requests = append(requests, make([]byte, size)...)
		copy(requests[start:], mime)
	}
	requests = appendClipboardRequest(requests, device.ID(), 0, source.ID()) // set_selection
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

func appendClipboardRequest(dst []byte, object, opcode, value uint32) []byte {
	var request [12]byte
	wl.PutUint32(request[:4], object)
	wl.PutUint32(request[4:8], 12<<16|opcode)
	wl.PutUint32(request[8:], value)
	return append(dst, request[:]...)
}

type clipboardOwnerDevice struct {
	wl.RawProxy
	context   context.Context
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
	canceled  bool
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
		go func() {
			defer func() { <-s.transfers }()
			out := os.NewFile(uintptr(fd), "clipboard-request")
			defer out.Close()
			_ = out.SetWriteDeadline(time.Now().Add(5 * time.Second))
			_, _ = out.Write(s.data)
		}()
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
