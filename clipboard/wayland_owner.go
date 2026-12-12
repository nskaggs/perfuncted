package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

// WaylandOwnerCommand is the CLI's private subprocess operation.
const WaylandOwnerCommand = "__wayland-clipboard-owner"

const (
	clipboardOwnerPublish     = 1
	clipboardOwnerConnect     = 2
	clipboardOwnerUnsupported = 3
)

// A verified owner's connect frame carries the opcode and a little-endian length.
const verifiedOwnerInputHeaderSize = 1 + 4

var clipboardTextTypes = []string{waylandClipboardUTF8, "text/plain", "UTF8_STRING", "STRING", "TEXT"}

// ServeWaylandOwner owns the selection until the compositor cancels it. The
// parent passes private, seekable input and a separate readiness descriptor.
func ServeWaylandOwner(ctx context.Context, socket string, input, ready *os.File) error {
	return serveWaylandOwner(ctx, socket, input, ready, false, false)
}

// ServePreparedWaylandOwner stages input, then awaits approval to connect.
func ServePreparedWaylandOwner(ctx context.Context, socket string, input, ready *os.File) error {
	return serveWaylandOwner(ctx, socket, input, ready, true, false)
}

// ServeVerifiedWaylandOwner receives a bounded input over the private control
// socket and verifies its own clipboard transfer before acknowledging publication.
func ServeVerifiedWaylandOwner(ctx context.Context, socket string, ready *os.File) error {
	return serveWaylandOwner(ctx, socket, nil, ready, true, true)
}

//nolint:gocyclo // Owner handshake, input-file validation and selection publication share one connection lifetime.
func serveWaylandOwner(ctx context.Context, socket string, input, ready *os.File, prepare, verify bool) error {
	status, err := ready.Stat()
	if err != nil || status.Mode()&(os.ModeNamedPipe|os.ModeSocket) == 0 {
		return errors.New("clipboard owner: readiness descriptor required")
	}
	defer ready.Close()
	var data []byte
	if !verify {
		data, err = readWaylandOwnerFile(input)
		if err != nil {
			return err
		}
	}
	setup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var stopReady func() bool
	if status.Mode()&os.ModeSocket != 0 {
		deadline, _ := setup.Deadline()
		if deadlineErr := ready.SetReadDeadline(deadline); deadlineErr != nil {
			return deadlineErr
		}
		stopReady = context.AfterFunc(setup, func() { _ = ready.Close() })
		defer stopReady()
	}
	var afterRegistryRequest func() error
	if verify {
		if status.Mode()&os.ModeSocket == 0 {
			return errors.New("clipboard owner: readiness socket required")
		}
		size, sizeErr := readVerifiedOwnerInputSize(ready)
		if sizeErr != nil {
			return sizeErr
		}
		readBody := func() error {
			var bodyErr error
			data, bodyErr = readVerifiedOwnerBody(setup, ready, size)
			return bodyErr
		}
		// The connect header authorizes a registry query. For larger
		// transfers, let the compositor assemble its reply while the input
		// streams. Admission and publication still require the exact body.
		if size > 64<<10 {
			afterRegistryRequest = readBody
		} else if readErr := readBody(); readErr != nil {
			return readErr
		}
	} else if prepare {
		if status.Mode()&os.ModeSocket == 0 {
			return errors.New("clipboard owner: readiness socket required")
		}
		if connectErr := waitForClipboardOwnerPermission(setup, ready, clipboardOwnerConnect); connectErr != nil {
			return connectErr
		}
	}
	var s *wl.Session
	if verify {
		s, err = openVerifiedOwnerSession(setup, socket, afterRegistryRequest)
	} else {
		s, err = wl.NewOwnedFDSessionContext(setup, socket)
	}
	if err != nil {
		return err
	}
	defer s.Close()
	clipboard := newWaylandClipboard(s)
	if verify {
		kind := compositor.ClassifyRegistry(s)
		if clipboard == nil || (kind != compositor.KDE && kind != compositor.Wlroots) {
			_, err = ready.Write([]byte{clipboardOwnerUnsupported})
			return err
		}
		if _, writeErr := ready.Write([]byte{clipboardOwnerPublish}); writeErr != nil {
			return writeErr
		}
	}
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
	requests = appendClipboardPublish(requests, manager.ID(), device.ID(), source.ID())
	if status.Mode()&os.ModeSocket != 0 {
		if publishErr := waitForClipboardOwnerPermission(setup, ready, clipboardOwnerPublish); publishErr != nil {
			return publishErr
		}
	}
	if verify {
		// Setup still has exclusive ownership of this connection. A failed
		// fence must retire it before the owner can acknowledge publication.
		err = s.RoundTripUnpublished(setup, requests, nil)
	} else {
		err = s.Display.RoundTripAfter(setup, requests, nil)
	}
	if err != nil {
		return err
	}
	if device.err != nil {
		return device.err
	}
	if source.canceled {
		return errors.New("clipboard owner: selection was replaced during setup")
	}
	if verify {
		// Data control can report the published offer on this device.
		// Verification still proves the transfer came from this source.
		if err := verifyOwnerSelection(setup, s, device, device, source); err != nil {
			return err
		}
	}
	if _, err := ready.Write([]byte{1}); err != nil {
		return err
	}
	if stopReady != nil {
		stopReady()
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

func readVerifiedOwnerInputSize(ready *os.File) (uint32, error) {
	var header [verifiedOwnerInputHeaderSize]byte
	if _, err := io.ReadFull(ready, header[:]); err != nil || header[0] != clipboardOwnerConnect {
		return 0, errors.New("clipboard owner: connect permission was canceled")
	}
	size := binary.LittleEndian.Uint32(header[1:])
	if size > maxExternalClipboardBytes {
		return 0, errors.New("clipboard owner: invalid input length")
	}
	return size, nil
}

func readVerifiedOwnerBody(ctx context.Context, ready *os.File, size uint32) ([]byte, error) {
	data := make([]byte, size)
	if _, err := io.ReadFull(ready, data); err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, errors.New("clipboard owner: invalid UTF-8 input")
	}
	return data, ctx.Err()
}

func readWaylandOwnerFile(input *os.File) ([]byte, error) {
	info, err := input.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxExternalClipboardBytes {
		return nil, errors.New("clipboard owner: invalid input file")
	}
	// Reserve one extra byte to detect growth while reading the complete file.
	data := make([]byte, int(info.Size())+1)
	n, err := io.ReadFull(input, data)
	_ = input.Close()
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, errors.New("clipboard owner: invalid input file")
	}
	data = data[:n]
	if !utf8.Valid(data) {
		return nil, errors.New("clipboard owner: invalid UTF-8 input")
	}
	return data, nil
}

func openVerifiedOwnerSession(ctx context.Context, socket string, afterRegistryRequest func() error) (*wl.Session, error) {
	interfaces := compositor.RegistryInterfaces(clipboardRegistryInterfaces[:]...)
	return wl.NewOwnedFilteredFDSessionContext(ctx, socket, afterRegistryRequest, interfaces...)
}

func waitForClipboardOwnerPermission(ctx context.Context, ready *os.File, allow byte) error {
	var received [1]byte
	if _, err := io.ReadFull(ready, received[:]); err != nil || received[0] != allow {
		return errors.New("clipboard owner: permission was canceled")
	}
	return ctx.Err()
}

func appendClipboardRequest(dst []byte, object, value uint32) []byte {
	var request [12]byte
	wl.PutUint32(request[:4], object)
	wl.PutUint32(request[4:8], 12<<16)
	wl.PutUint32(request[8:], value)
	return append(dst, request[:]...)
}

func appendClipboardPublish(dst []byte, manager, device, source uint32) []byte {
	dst = appendClipboardRequest(dst, manager, source) // create_data_source
	for _, mime := range clipboardTextTypes {
		size := (len(mime) + 4) &^ 3
		dst = appendClipboardRequest(dst, source, uint32(len(mime)+1)) // offer
		wl.PutUint32(dst[len(dst)-8:], uint32(12+size)<<16)
		start := len(dst)
		dst = append(dst, make([]byte, size)...)
		copy(dst[start:], mime)
	}
	return appendClipboardRequest(dst, device, source) // set_selection
}

type clipboardOwnerDevice struct {
	wl.RawProxy
	context   context.Context //nolint:containedctx // Protocol event callbacks share the owner lifetime.
	announced uint32
	selected  [2]uint32
	revision  uint64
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
	if index == 0 {
		d.revision++
	}
	d.announced = 0
}

type clipboardOwnerSource struct {
	wl.RawProxy
	data          []byte
	transfers     chan struct{}
	active        sync.WaitGroup
	shared        *sync.WaitGroup
	canceled      bool
	probeIdentity atomic.Pointer[clipboardProbeIdentity]
	probeServed   bool
}

type clipboardProbeIdentity struct {
	device uint64
	inode  uint64
}

// drainTransfers is called after the last dispatch (including setup errors).
// Each admitted write has its own bounded deadline.
func (s *clipboardOwnerSource) drainTransfers() {
	s.canceled = true
	s.active.Wait()
}

func (s *clipboardOwnerSource) EventHasFD(opcode uint32) bool { return opcode == 0 }

// startProbe attempts one nonblocking write only for the verifier's own
// descriptor. Small pipe writes are atomic. A large stream can accept
// data while the verifier finishes dispatching the sync reply. A partial
// write leaves exactly the unwritten suffix for the bounded writer.
func (s *clipboardOwnerSource) startProbe(fd int) (remaining []byte, complete bool) {
	probe := s.probeIdentity.Load()
	if probe == nil {
		return s.data, false
	}
	var received unix.Stat_t
	if unix.Fstat(fd, &received) != nil || received.Ino != probe.inode || received.Dev != probe.device {
		return s.data, false
	}
	s.probeServed = true
	s.probeIdentity.Store(nil)
	n, err := unix.Write(fd, s.data)
	if n > 0 {
		return s.data[n:], n == len(s.data)
	}
	return s.data, err == nil && len(s.data) == 0
}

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
		payload, complete := s.startProbe(fd)
		if complete {
			_ = unix.Close(fd)
			<-s.transfers
			return
		}
		active := &s.active
		if s.shared != nil {
			active = s.shared
		}
		active.Go(func() {
			defer func() { <-s.transfers }()
			out := os.NewFile(uintptr(fd), "clipboard-request")
			defer out.Close()
			// Refuse descriptors without deadline support: the owner must
			// be able to drain even when a reader stops consuming bytes.
			if err := out.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return
			}
			_, _ = out.Write(payload)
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
