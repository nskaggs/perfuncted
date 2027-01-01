package input

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	eiHeaderSize     = 16
	eiMaximumMessage = 1 << 20
	eiServerIDFloor  = uint64(0xff00000000000000)
	eiUnknownGroup   = ^uint32(0)
)

type eiMessage struct {
	object uint64
	opcode uint32
	body   []byte
	keymap []byte
}

type eiClient struct {
	conn      *net.UnixConn
	messages  chan eiMessage
	done      chan struct{}
	stop      chan struct{}
	closeOnce sync.Once
	closeErr  error
	// A whole EI request batch must remain contiguous on the byte stream.
	writeMu    sync.Mutex
	errorMu    sync.RWMutex
	readErr    error
	serial     atomic.Uint32
	clientID   atomic.Uint64
	connection atomic.Uint64
}

func newEIClient(conn *net.UnixConn) *eiClient {
	c := &eiClient{conn: conn, messages: make(chan eiMessage, 128), done: make(chan struct{}), stop: make(chan struct{})}
	c.clientID.Store(1)
	go c.readLoop()
	return c
}

//nolint:gocyclo // Framing, ancillary ownership and terminal errors share one read loop.
func (c *eiClient) readLoop() {
	defer close(c.done)
	raw, err := c.conn.SyscallConn()
	if err != nil {
		c.setReadError(err)
		return
	}
	keyboards := make(map[uint64]bool)
	var fds []int
	defer func() { closeEIFDs(fds) }()
	buffer := make([]byte, 0, 64*1024)
	data := make([]byte, 64*1024)
	oob := make([]byte, 4096)
	for {
		n, oobn, flags, err := readEIMessage(raw, data, oob)
		fds = append(fds, receivedEIFDs(oob[:oobn])...)
		if err != nil {
			c.setReadError(err)
			return
		}
		if n == 0 {
			c.setReadError(fmt.Errorf("input/eis: peer closed the EIS stream: %w", io.EOF))
			return
		}
		if flags&unix.MSG_CTRUNC != 0 || len(fds) > 32 {
			c.setReadError(errors.New("input/eis: too many pending descriptors"))
			return
		}
		buffer = append(buffer, data[:n]...)
		consumed := 0
		for len(buffer)-consumed >= eiHeaderSize {
			pending := buffer[consumed:]
			size := int(binary.NativeEndian.Uint32(pending[8:12]))
			if size < eiHeaderSize || size > eiMaximumMessage || size%4 != 0 {
				c.setReadError(fmt.Errorf("input/eis: invalid message size %d", size))
				return
			}
			if len(pending) < size {
				break
			}
			message := eiMessage{
				object: binary.NativeEndian.Uint64(pending[:8]),
				opcode: binary.NativeEndian.Uint32(pending[12:16]),
				body:   append([]byte(nil), pending[16:size]...),
			}
			consumed += size
			if err := message.readKeymap(keyboards, &fds); err != nil {
				c.setReadError(err)
				return
			}
			if len(keyboards) == 0 && consumed == len(buffer) {
				closeEIFDs(fds)
				fds = fds[:0]
			}
			if err := c.handleProtocolMessage(message); err != nil {
				c.setReadError(err)
				return
			}
			select {
			case c.messages <- message:
			case <-c.stop:
				return
			}
		}
		if consumed != 0 {
			// Keep the receive buffer's capacity across reads. Only an
			// incomplete trailing message needs to move back to the front.
			buffer = buffer[:copy(buffer, buffer[consumed:])]
		}
	}
}

func readEIMessage(raw syscall.RawConn, data, oob []byte) (n, oobn, flags int, err error) {
	var receiveErr error
	err = raw.Read(func(fd uintptr) bool {
		for {
			n, oobn, flags, _, receiveErr = unix.Recvmsg(int(fd), data, oob, unix.MSG_DONTWAIT|unix.MSG_CMSG_CLOEXEC)
			if receiveErr != unix.EINTR {
				return receiveErr != unix.EAGAIN
			}
		}
	})
	if err == nil {
		err = receiveErr
	}
	return max(n, 0), max(oobn, 0), flags, err
}

func (m *eiMessage) readKeymap(keyboards map[uint64]bool, pending *[]int) error {
	// ei_device.interface announces the keyboard object before it sends
	// events. The FD arguments are queued in wire order, independent of
	// how recvmsg splits or combines protocol messages.
	if m.object >= eiServerIDFloor && m.opcode == 5 {
		id, idErr := eiReadU64(m.body, 0)
		name, nameErr := eiReadString(m.body, 8)
		if idErr == nil && nameErr == nil && id >= eiServerIDFloor && name == "ei_keyboard" {
			keyboards[id] = true
		}
	}
	if !keyboards[m.object] {
		return nil
	}
	if m.opcode == 0 {
		delete(keyboards, m.object)
	}
	if m.opcode != 1 {
		return nil
	}
	if len(*pending) == 0 || len(m.body) != 8 {
		return errors.New("input/eis: malformed keyboard keymap event")
	}
	fd := (*pending)[0]
	*pending = (*pending)[1:]
	defer func() { _ = unix.Close(fd) }()
	kind := binary.NativeEndian.Uint32(m.body[:4])
	size := binary.NativeEndian.Uint32(m.body[4:])
	if kind != 1 || size == 0 || size > eiMaximumMessage {
		return nil
	}
	m.keymap = readXKBKeymapFile(fd, size)
	return nil
}

func readXKBKeymapFile(fd int, size uint32) []byte {
	// Keymaps are regular files (usually memfds). Read at offset zero
	// without sharing the producer's offset or mapping a truncatable file.
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Size < int64(size) {
		return nil
	}
	keymap := make([]byte, size)
	for offset := 0; offset < len(keymap); {
		n, err := unix.Pread(fd, keymap[offset:], int64(offset))
		if err == unix.EINTR {
			continue
		}
		if err != nil || n == 0 {
			return nil
		}
		offset += n
	}
	return keymap
}

func (c *eiClient) handleProtocolMessage(message eiMessage) error {
	if message.object == 0 && message.opcode == 2 {
		return c.captureConnection(message)
	}
	if message.object != 0 && message.object == c.connection.Load() && message.opcode == 3 {
		return c.answerPing(message)
	}
	return nil
}

func (c *eiClient) captureConnection(message eiMessage) error {
	if len(message.body) != 16 {
		return fmt.Errorf("input/eis: invalid handshake connection event size %d", len(message.body))
	}
	connection := binary.NativeEndian.Uint64(message.body[4:12])
	version := binary.NativeEndian.Uint32(message.body[12:16])
	if connection < eiServerIDFloor || version != 1 {
		// Server-owned protocol objects must not alias the client-owned
		// object IDs used for callbacks and outgoing requests.
		return fmt.Errorf("input/eis: unsupported handshake connection object %d version %d", connection, version)
	}
	// The server assigns exactly one connection object during handshake.
	// A second announcement cannot replace the identity used to authorize
	// pings and device lifecycle events after setup has begun.
	if !c.connection.CompareAndSwap(0, connection) {
		return errors.New("input/eis: duplicate handshake connection event")
	}
	// Publish the connection before its event so this reader can answer a following ping.
	return nil
}

func (c *eiClient) answerPing(message eiMessage) error {
	if len(message.body) != 12 {
		return fmt.Errorf("input/eis: invalid connection ping size %d", len(message.body))
	}
	ping := binary.NativeEndian.Uint64(message.body[:8])
	version := binary.NativeEndian.Uint32(message.body[8:12])
	if ping < eiServerIDFloor || ping == c.connection.Load() || version != 1 {
		// Pingpong objects are server-owned and distinct from the
		// connection. Otherwise the reply targets an unrelated object.
		return fmt.Errorf("input/eis: unsupported connection ping object %d version %d", ping, version)
	}
	if err := c.writeMessages(eiRequest(ping, 0, eiU64(0))); err != nil {
		return fmt.Errorf("input/eis: answer connection ping: %w", err)
	}
	return nil
}

func closeEIFDs(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}

func receivedEIFDs(control []byte) []int {
	messages, err := unix.ParseSocketControlMessage(control)
	if err != nil {
		return nil
	}
	var received []int
	for _, message := range messages {
		if message.Header.Level != unix.SOL_SOCKET || message.Header.Type != unix.SCM_RIGHTS {
			continue
		}
		// ParseUnixRights assumes a complete native-int payload and panics on
		// malformed partial SCM_RIGHTS records. Never decode or close an
		// untrusted truncated descriptor.
		if len(message.Data) == 0 || len(message.Data)%4 != 0 {
			continue
		}
		fds, err := unix.ParseUnixRights(&message)
		if err != nil {
			continue
		}
		received = append(received, fds...)
	}
	return received
}

func (c *eiClient) setReadError(err error) {
	c.errorMu.Lock()
	c.readErr = err
	c.errorMu.Unlock()
}

func (c *eiClient) readError() error {
	c.errorMu.RLock()
	err := c.readErr
	c.errorMu.RUnlock()
	return err
}

func (c *eiClient) next(ctx context.Context) (eiMessage, error) {
	if ctx == nil {
		return eiMessage{}, errors.New("input/eis: nil context")
	}
	// A ready inbound event must not win a random select over a cancellation
	// that was already requested. Treat caller cancellation as authoritative
	// before dequeuing protocol state or advancing its serial.
	if err := ctx.Err(); err != nil {
		return eiMessage{}, err
	}
	if ended, err := c.terminalError(); ended {
		return eiMessage{}, err
	}
	select {
	case message, ok := <-c.messages:
		if err := ctx.Err(); err != nil {
			return eiMessage{}, err
		}
		// A socket failure can race with a queued event. Do not advance the
		// negotiated serial using an event from a revoked connection.
		if ended, err := c.terminalError(); ended {
			return eiMessage{}, err
		}
		if !ok {
			return eiMessage{}, errors.New("input/eis: EIS event stream closed")
		}
		c.updateSerial(message)
		return message, nil
	case <-c.done:
		_, err := c.terminalError()
		return eiMessage{}, err
	case <-ctx.Done():
		return eiMessage{}, ctx.Err()
	}
}

func (c *eiClient) terminalError() (bool, error) {
	select {
	case <-c.done:
		if err := c.readError(); err != nil {
			return true, err
		}
		return true, errors.New("input/eis: EIS stream closed")
	default:
		return false, nil
	}
}

//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (c *eiClient) updateSerial(message eiMessage) {
	// ei_connection.disconnect carries a reason, not a serial. Avoid
	// interpreting that reason as authorization for subsequent operations.
	if message.object != 0 && message.object == c.connection.Load() && message.opcode == 0 {
		return
	}
	if len(message.body) < 4 {
		return
	}
	var hasSerial bool
	switch {
	case message.object == 0 && message.opcode == 2:
		hasSerial = true
	case message.opcode == 0 && message.object >= eiServerIDFloor:
		hasSerial = true
	case message.object >= eiServerIDFloor && message.opcode == 7:
		hasSerial = true
	case message.object >= eiServerIDFloor && message.opcode == 8:
		hasSerial = true
	}
	if hasSerial {
		c.serial.Store(binary.NativeEndian.Uint32(message.body[:4]))
	}
}

func (c *eiClient) writeMessages(messages ...[]byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	for _, message := range messages {
		for len(message) > 0 {
			n, err := c.conn.Write(message)
			if err != nil {
				return err
			}
			if n == 0 {
				return errors.New("input/eis: zero-length socket write")
			}
			message = message[n:]
		}
	}
	return nil
}

func (c *eiClient) close() error {
	c.closeOnce.Do(func() {
		close(c.stop)
		c.closeErr = c.conn.Close()
	})
	return c.closeErr
}

type eiRegion struct {
	x      uint32
	y      uint32
	width  uint32
	height uint32
	scale  float32
}

type eiPointerDevice struct {
	device  uint64
	pointer uint64
	regions []eiRegion
}

type eiDevice struct {
	id         uint64
	version    uint32
	interfaces map[string]uint64
	regions    []eiRegion
	done       bool
	resumed    bool
	keymap     []byte
	modifiers  *eiKeyboardModifiers
}

type eiSender struct {
	client       *eiClient
	clockGettime func(int32, *unix.Timespec) error
	connection   uint64
	seat         uint64
	keyboard     uint64
	text         uint64
	pointer      uint64
	button       uint64
	scroll       uint64
	scrollDev    uint64
	pointerDev   uint64
	buttonDev    uint64
	keyboardDev  uint64
	textDev      uint64
	regions      []eiRegion
	pointers     []eiPointerDevice
	devices      map[uint64]*eiDevice
	layout       *eiKeyboardLayout
	modifiers    atomic.Pointer[eiKeyboardModifiers]
}

func setupEISender(ctx context.Context, conn *net.UnixConn) (*eiSender, error) { //nolint:gocyclo // handshake, capability binding, and resumed-device readiness form one bounded protocol state machine.
	client := newEIClient(conn)
	sender := &eiSender{client: client, devices: make(map[uint64]*eiDevice)}
	failed := true
	defer func() {
		if failed {
			_ = client.close()
		}
	}()
	first, err := client.next(ctx)
	if err != nil {
		return nil, fmt.Errorf("input/eis: handshake event: %w", err)
	}
	if first.object != 0 || first.opcode != 0 || len(first.body) < 4 {
		return nil, errors.New("input/eis: missing handshake version event")
	}
	handshakeVersion := binary.NativeEndian.Uint32(first.body[:4])
	if handshakeVersion == 0 {
		return nil, errors.New("input/eis: server advertised handshake version zero")
	}
	if err := client.writeMessages(
		eiRequest(0, 0, eiU32(min(handshakeVersion, uint32(1)))),
		eiRequest(0, 2, eiU32(2)),
		eiRequest(0, 3, eiString("Perfuncted")),
	); err != nil {
		return nil, fmt.Errorf("input/eis: configure sender: %w", err)
	}
	for _, name := range []string{"ei_connection", "ei_callback", "ei_pingpong", "ei_seat", "ei_device", "ei_pointer_absolute", "ei_button", "ei_keyboard", "ei_scroll", "ei_text"} {
		if err := client.writeMessages(eiRequest(0, 4, append(eiString(name), eiU32(1)...))); err != nil {
			return nil, fmt.Errorf("input/eis: announce %s: %w", name, err)
		}
	}
	if err := client.writeMessages(eiRequest(0, 1, nil)); err != nil {
		return nil, fmt.Errorf("input/eis: finish handshake: %w", err)
	}
	for {
		message, err := client.next(ctx)
		if err != nil {
			return nil, fmt.Errorf("input/eis: await connection: %w", err)
		}
		if message.object == 0 && message.opcode == 2 {
			serial, err := eiReadU32(message.body, 0)
			if err != nil {
				return nil, err
			}
			connection, err := eiReadU64(message.body, 4)
			if err != nil {
				return nil, err
			}
			sender.connection = connection
			client.serial.Store(serial)
			break
		}
	}
	for {
		message, err := client.next(ctx)
		if err != nil {
			return nil, fmt.Errorf("input/eis: await seat: %w", err)
		}
		if message.object == sender.connection && message.opcode == 1 {
			seat, err := eiReadU64(message.body, 0)
			if err != nil {
				return nil, err
			}
			if seat < eiServerIDFloor || seat == sender.connection {
				// A server-owned seat must not alias client callbacks or the
				// already authoritative connection object.
				return nil, errors.New("input/eis: invalid seat identity collides with client namespace or connection")
			}
			sender.seat = seat
			break
		}
		if isEISDisconnected(message, sender.connection) {
			return nil, ErrRemoteDesktopRevoked
		}
	}
	capabilityMasks := make(map[string]uint64)
	for {
		message, err := client.next(ctx)
		if err != nil {
			return nil, fmt.Errorf("input/eis: read seat capabilities: %w", err)
		}
		if message.object != sender.seat {
			if isEISDisconnected(message, sender.connection) {
				return nil, ErrRemoteDesktopRevoked
			}
			continue
		}
		// A destroyed seat is no longer an authority source. Do not wait
		// for capabilities from, or bind input to, a removed seat.
		if message.opcode == 0 {
			return nil, ErrRemoteDesktopRevoked
		}
		switch message.opcode {
		case 2:
			mask, err := eiReadU64(message.body, 0)
			if err != nil {
				return nil, err
			}
			name, err := eiReadString(message.body, 8)
			if err != nil {
				return nil, err
			}
			capabilityMasks[name] |= mask
		case 3:
			// ei_seat.done has no arguments. Do not treat a malformed
			// completion event as authority to bind input capabilities.
			if len(message.body) != 0 {
				return nil, errors.New("input/eis: invalid seat capability completion")
			}
			goto seatComplete
		}
	}
seatComplete:
	var bindMask uint64
	for _, name := range []string{"ei_pointer_absolute", "ei_button", "ei_keyboard", "ei_scroll", "ei_text"} {
		if name == "ei_scroll" || name == "ei_text" {
			bindMask |= capabilityMasks[name]
			continue
		}
		mask := capabilityMasks[name]
		if mask == 0 {
			return nil, fmt.Errorf("input/eis: EIS seat does not offer %s", name)
		}
		bindMask |= mask
	}
	if err := client.writeMessages(eiRequest(sender.seat, 1, eiU64(bindMask))); err != nil {
		return nil, fmt.Errorf("input/eis: bind seat: %w", err)
	}
	callbackID := client.nextClientObjectID()
	if callbackID == 0 {
		return nil, errors.New("input/eis: client callback object namespace exhausted")
	}
	if err := client.writeMessages(eiRequest(sender.connection, 0, append(eiU64(callbackID), eiU32(1)...))); err != nil {
		return nil, fmt.Errorf("input/eis: synchronize device setup: %w", err)
	}
	for {
		message, err := client.next(ctx)
		if err != nil {
			return nil, fmt.Errorf("input/eis: enumerate input devices: %w", err)
		}
		if message.object == callbackID {
			// ei_callback.done is the only event on the client-owned
			// callback. Reject unexpected opcodes and extended frames.
			if !validEISSyncDone(message) {
				return nil, errors.New("input/eis: invalid device setup callback")
			}
			break
		}
		if isEISDisconnected(message, sender.connection) || (message.object == sender.seat && message.opcode == 0) {
			return nil, ErrRemoteDesktopRevoked
		}
		if err := sender.consumeSetupEvent(message); err != nil {
			return nil, err
		}
	}
	for !sender.devicesReady() {
		message, err := client.next(ctx)
		if err != nil {
			return nil, fmt.Errorf("input/eis: await resumed input devices: %w", err)
		}
		if isEISDisconnected(message, sender.connection) || (message.object == sender.seat && message.opcode == 0) {
			return nil, ErrRemoteDesktopRevoked
		}
		if err := sender.consumeSetupEvent(message); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := sender.selectDevices(ctx); err != nil {
		return nil, err
	}
	keyboard := sender.devices[sender.keyboardDev]
	sender.layout = newEIKeyboardLayout(ctx, keyboard.keymap)
	sender.modifiers.Store(keyboard.modifiers)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	failed = false
	return sender, nil
}

func (s *eiSender) consumeSetupEvent(message eiMessage) error { //nolint:gocyclo // the protocol event opcodes update distinct device setup fields.
	if message.object == s.seat && message.opcode == 4 {
		id, err := eiReadU64(message.body, 0)
		if err != nil {
			return err
		}
		version, err := eiReadU32(message.body, 8)
		if err != nil {
			return err
		}
		if _, exists := s.devices[id]; exists {
			return fmt.Errorf("input/eis: duplicate device announcement for object %d", id)
		}
		if id < eiServerIDFloor || version != 1 {
			// Device objects are server-owned and must not alias the
			// client callback and request object namespace. The client
			// announces support only for ei_device protocol version 1.
			return fmt.Errorf("input/eis: invalid device object %d version %d", id, version)
		}
		if s.isReservedEISObject(id) {
			return fmt.Errorf("input/eis: invalid device object %d collides with existing protocol identity", id)
		}
		s.devices[id] = &eiDevice{id: id, version: version, interfaces: make(map[string]uint64)}
		return nil
	}
	device, ok := s.devices[message.object]
	if !ok {
		for _, candidate := range s.devices {
			if candidate.interfaces["ei_keyboard"] != message.object {
				continue
			}
			switch message.opcode {
			case 1:
				if candidate.done || candidate.keymap != nil {
					return errors.New("input/eis: unexpected keyboard keymap")
				}
				candidate.keymap = message.keymap
			case 3:
				state, err := decodeEIKeyboardModifiers(message, candidate.modifiers)
				if err != nil {
					return err
				}
				s.client.serial.Store(binary.NativeEndian.Uint32(message.body))
				candidate.modifiers = state
			}
			break
		}
		return nil
	}
	// A destroyed device cannot authorize input, even if its setup
	// previously completed and it was reported resumed.
	if message.opcode == 0 {
		return ErrRemoteDesktopRevoked
	}
	// Device enumeration is sealed by ei_device.done. A late region or
	// interface cannot silently expand authority after selection.
	if device.done && (message.opcode == 4 || message.opcode == 5) {
		return fmt.Errorf("input/eis: completed device %d cannot add capabilities", device.id)
	}
	switch message.opcode {
	case 4:
		x, err := eiReadU32(message.body, 0)
		if err != nil {
			return err
		}
		y, err := eiReadU32(message.body, 4)
		if err != nil {
			return err
		}
		width, err := eiReadU32(message.body, 8)
		if err != nil {
			return err
		}
		height, err := eiReadU32(message.body, 12)
		if err != nil {
			return err
		}
		scaleBits, err := eiReadU32(message.body, 16)
		if err != nil {
			return err
		}
		scale := math.Float32frombits(scaleBits)
		if width == 0 || height == 0 || uint64(x)+uint64(width) > uint64(math.MaxUint32)+1 || uint64(y)+uint64(height) > uint64(math.MaxUint32)+1 || math.IsNaN(float64(scale)) || math.IsInf(float64(scale), 0) || scale <= 0 {
			return errors.New("input/eis: EIS advertised invalid absolute region geometry or scale")
		}
		device.regions = append(device.regions, eiRegion{x: x, y: y, width: width, height: height, scale: scale})
	case 5:
		object, err := eiReadU64(message.body, 0)
		if err != nil {
			return err
		}
		name, err := eiReadString(message.body, 8)
		if err != nil {
			return err
		}
		if object < eiServerIDFloor || name == "" {
			// Interfaces are server-owned and cannot alias client callback
			// objects used during setup and subsequent requests.
			return fmt.Errorf("input/eis: invalid interface object for %q", name)
		}
		if _, exists := device.interfaces[name]; exists {
			return fmt.Errorf("input/eis: duplicate interface announcement for %q", name)
		}
		for _, existingDevice := range s.devices {
			for existingName, existingObject := range existingDevice.interfaces {
				if existingObject == object {
					return fmt.Errorf("input/eis: duplicate interface object %d for %q and %q", object, existingName, name)
				}
			}
		}
		if s.isReservedEISObject(object) {
			return fmt.Errorf("input/eis: invalid interface object for %q", name)
		}
		device.interfaces[name] = object
	case 6:
		device.done = true
	case 7:
		device.resumed = true
	case 8:
		device.resumed = false
	}
	return nil
}

type eiKeyboardModifiers struct {
	depressed, locked, latched uint32
	group                      uint32
	layoutEpoch                uint64
}

func (state *eiKeyboardModifiers) neutral() bool {
	return state != nil && state.depressed|state.locked|state.latched == 0
}

func (s *eiSender) keyboardGroup() uint32 {
	if state := s.modifiers.Load(); state != nil {
		return state.group
	}
	return eiUnknownGroup
}

func decodeEIKeyboardModifiers(message eiMessage, previous *eiKeyboardModifiers) (*eiKeyboardModifiers, error) {
	if len(message.body) != 20 {
		return nil, errors.New("input/eis: malformed keyboard modifiers event")
	}
	state := &eiKeyboardModifiers{
		depressed: binary.NativeEndian.Uint32(message.body[4:]),
		locked:    binary.NativeEndian.Uint32(message.body[8:]),
		latched:   binary.NativeEndian.Uint32(message.body[12:]),
		group:     binary.NativeEndian.Uint32(message.body[16:]),
	}
	if previous != nil {
		state.layoutEpoch = previous.layoutEpoch
		if state.group != previous.group || state.locked != previous.locked || state.latched != previous.latched {
			state.layoutEpoch++
		}
	}
	return state, nil
}

// EIS protocol object identities are connection-wide, not scoped to devices.
// A collision could route an input request to an unrelated protocol object.
func (s *eiSender) isReservedEISObject(id uint64) bool {
	if id != 0 && (id == s.connection || id == s.seat) {
		return true
	}
	for deviceID, device := range s.devices {
		if id == deviceID {
			return true
		}
		for _, existingObject := range device.interfaces {
			if id == existingObject {
				return true
			}
		}
	}
	return false
}

func (s *eiSender) devicesReady() bool { //nolint:gocyclo // readiness requires deterministic device selection across all advertised capabilities.
	s.pointers = s.pointers[:0]
	s.regions = s.regions[:0]
	s.keyboardDev, s.keyboard = 0, 0
	s.pointerDev, s.pointer = 0, 0
	s.buttonDev, s.button = 0, 0
	s.scrollDev, s.scroll = 0, 0
	s.textDev, s.text = 0, 0
	deviceIDs := make([]uint64, 0, len(s.devices))
	for id := range s.devices {
		deviceIDs = append(deviceIDs, id)
	}
	sort.Slice(deviceIDs, func(i, j int) bool { return deviceIDs[i] < deviceIDs[j] })
	for _, id := range deviceIDs {
		device := s.devices[id]
		// A resumed device is not yet usable until its enumeration is
		// complete. Otherwise a partial interface or region advertisement
		// can be treated as an authoritative input grant.
		if !device.resumed || !device.done {
			continue
		}
		if s.keyboardDev == 0 && device.interfaces["ei_keyboard"] != 0 {
			s.keyboardDev = device.id
			s.keyboard = device.interfaces["ei_keyboard"]
		}
		if pointer := device.interfaces["ei_pointer_absolute"]; pointer != 0 && len(device.regions) > 0 {
			s.pointers = append(s.pointers, eiPointerDevice{device: device.id, pointer: pointer, regions: append([]eiRegion(nil), device.regions...)})
			s.regions = append(s.regions, device.regions...)
			if s.pointerDev == 0 {
				s.pointerDev, s.pointer = device.id, pointer
			}
		}
		if s.buttonDev == 0 && device.interfaces["ei_button"] != 0 {
			s.buttonDev = device.id
			s.button = device.interfaces["ei_button"]
		}
		if s.scroll == 0 && device.interfaces["ei_scroll"] != 0 {
			s.scroll = device.interfaces["ei_scroll"]
			s.scrollDev = device.id
		}
		if s.textDev == 0 && device.interfaces["ei_text"] != 0 {
			s.textDev = device.id
			s.text = device.interfaces["ei_text"]
		}
	}
	sort.Slice(s.pointers, func(i, j int) bool { return s.pointers[i].device < s.pointers[j].device })
	return s.keyboardDev != 0 && len(s.pointers) > 0 && s.buttonDev != 0 && len(s.regions) > 0
}

func (s *eiSender) selectDevices(ctx context.Context) error {
	devices := make([]uint64, 0, 4+len(s.pointers))
	devices = append(devices, s.keyboardDev, s.buttonDev, s.scrollDev, s.textDev)
	for _, pointer := range s.pointers {
		devices = append(devices, pointer.device)
	}
	started := make(map[uint64]struct{}, len(devices))
	for _, id := range devices {
		if id == 0 {
			continue
		}
		if _, ok := started[id]; ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		started[id] = struct{}{}
		sequence := uint32(1)
		if err := s.client.writeMessages(eiRequest(id, 1, append(eiU32(s.client.serial.Load()), eiU32(sequence)...))); err != nil {
			return fmt.Errorf("input/eis: start device emulation: %w", err)
		}
	}
	return nil
}

func isEISDisconnected(message eiMessage, connection uint64) bool {
	return message.object == connection && message.opcode == 0
}

// hasAuthorizedPointer reports whether at least one absolute pointer device
// and region were actually bound by the compositor. A placeholder object ID
// cannot authorize pointer injection or the corresponding coordinate space.
func (s *eiSender) hasAuthorizedPointer() bool {
	if s == nil {
		return false
	}
	for _, pointer := range s.pointers {
		if pointer.pointer == 0 || pointer.device == 0 {
			continue
		}
		for _, region := range pointer.regions {
			if region.width > 0 && region.height > 0 {
				return true
			}
		}
	}
	return false
}

func (s *eiSender) validatePoint(x, y int) bool {
	_, ok := s.pointerForPoint(x, y)
	return ok
}

func (s *eiSender) pointerForPoint(x, y int) (eiPointerDevice, bool) {
	var selected eiPointerDevice
	found := false
	for _, pointer := range s.pointers {
		// Inactive or unbound devices do not own any part of the absolute
		// coordinate space. A stale region must neither grant authorization
		// nor mask an overlapping region from a live device.
		if pointer.device == 0 || pointer.pointer == 0 {
			continue
		}
		for _, region := range pointer.regions {
			if uint64(x) >= uint64(region.x) && uint64(y) >= uint64(region.y) && uint64(x) < uint64(region.x)+uint64(region.width) && uint64(y) < uint64(region.y)+uint64(region.height) {
				if found && selected.device != pointer.device {
					return eiPointerDevice{}, false
				}
				selected = pointer
				found = true
				break
			}
		}
	}
	return selected, found
}

func eiRequest(object uint64, opcode uint32, body []byte) []byte {
	size := (eiHeaderSize + len(body) + 3) &^ 3
	message := make([]byte, 0, size)
	message = appendEIHeader(message, object, opcode, uint32(size))[:size]
	copy(message[eiHeaderSize:], body)
	return message
}

func appendEIHeader(message []byte, object uint64, opcode, size uint32) []byte {
	message = binary.NativeEndian.AppendUint64(message, object)
	message = binary.NativeEndian.AppendUint32(message, size)
	return binary.NativeEndian.AppendUint32(message, opcode)
}

func eiU32(value uint32) []byte {
	buf := make([]byte, 4)
	binary.NativeEndian.PutUint32(buf, value)
	return buf
}

func eiU64(value uint64) []byte {
	buf := make([]byte, 8)
	binary.NativeEndian.PutUint64(buf, value)
	return buf
}

func eiString(value string) []byte {
	raw := append([]byte(value), 0)
	body := eiU32(uint32(len(raw)))
	body = append(body, raw...)
	for len(body)%4 != 0 {
		body = append(body, 0)
	}
	return body
}

func eiReadU32(body []byte, offset int) (uint32, error) {
	if offset < 0 || len(body)-offset < 4 {
		return 0, errors.New("input/eis: truncated uint32 argument")
	}
	return binary.NativeEndian.Uint32(body[offset : offset+4]), nil
}

func eiReadU64(body []byte, offset int) (uint64, error) {
	if offset < 0 || len(body)-offset < 8 {
		return 0, errors.New("input/eis: truncated uint64 argument")
	}
	return binary.NativeEndian.Uint64(body[offset : offset+8]), nil
}

func eiReadString(body []byte, offset int) (string, error) {
	length, err := eiReadU32(body, offset)
	if err != nil {
		return "", err
	}
	if length == 0 {
		return "", nil
	}
	start := offset + 4
	end := start + int(length)
	if end > len(body) || body[end-1] != 0 {
		return "", errors.New("input/eis: invalid string argument")
	}
	value := body[start : end-1]
	if bytes.IndexByte(value, 0) >= 0 {
		return "", errors.New("input/eis: embedded NUL in string argument")
	}
	if !utf8.Valid(value) {
		return "", errors.New("input/eis: invalid UTF-8 string argument")
	}
	return string(value), nil
}

func (c *eiClient) nextClientObjectID() uint64 {
	for {
		id := c.clientID.Load()
		if id == 0 || id >= eiServerIDFloor {
			return 0 // Exhaustion must never allocate in the server namespace.
		}
		if c.clientID.CompareAndSwap(id, id+1) {
			return id
		}
	}
}

func validEISSyncDone(message eiMessage) bool {
	return message.opcode == 0 && len(message.body) == 8 && binary.NativeEndian.Uint64(message.body) == 0
}

func monotonicMicroseconds(clockGettime func(int32, *unix.Timespec) error) (uint64, error) {
	if clockGettime == nil {
		clockGettime = unix.ClockGettime
	}
	var ts unix.Timespec
	if err := clockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, err
	}
	return uint64(ts.Sec)*1_000_000 + uint64(ts.Nsec)/1_000, nil
}

const eiFrameSize = eiHeaderSize + 12

func appendEIFrame(message []byte, sender *eiSender, device uint64, serial uint32) ([]byte, error) {
	timestamp, err := monotonicMicroseconds(sender.clockGettime)
	if err != nil {
		return nil, fmt.Errorf("input/eis: read monotonic clock: %w", err)
	}
	message = appendEIHeader(message, device, 3, eiFrameSize)
	message = binary.NativeEndian.AppendUint32(message, serial)
	return binary.NativeEndian.AppendUint64(message, timestamp), nil
}

// Each fixed-size input request and its device frame travel in one batch.
func eiInputFrame(sender *eiSender, device, object uint64, opcode, first, second uint32) ([]byte, error) {
	const requestSize = eiHeaderSize + 8
	message := make([]byte, 0, requestSize+eiFrameSize)
	message = appendEIHeader(message, object, opcode, requestSize)
	message = binary.NativeEndian.AppendUint32(message, first)
	message = binary.NativeEndian.AppendUint32(message, second)
	return appendEIFrame(message, sender, device, sender.client.serial.Load())
}

func eiTextFrames(sender *eiSender, text string) ([][]byte, error) {
	if !utf8.ValidString(text) {
		return nil, errors.New("input: text must be valid UTF-8")
	}
	if strings.IndexByte(text, 0) >= 0 {
		return nil, errors.New("input/eis: text contains embedded NUL byte")
	}
	if text == "" {
		return nil, nil
	}
	if sender == nil || sender.client == nil || sender.text == 0 || sender.textDev == 0 {
		return nil, unsupportedError("remote-desktop", "text input")
	}
	chunks := splitUTF8(text, 254)
	frames := make([][]byte, 0, len(chunks))
	for _, chunk := range chunks {
		request := eiRequest(sender.text, 2, eiString(chunk))
		frame, err := appendEIFrame(request, sender, sender.textDev, sender.client.serial.Load())
		if err != nil {
			return nil, err
		}
		frames = append(frames, frame)
	}
	return frames, nil
}

func splitUTF8(value string, maximum int) []string {
	if len(value) <= maximum {
		return []string{value}
	}
	chunks := make([]string, 0, (len(value)+maximum-1)/maximum)
	for len(value) > 0 {
		end := maximum
		if end >= len(value) {
			end = len(value)
		} else {
			for end > 0 && !utf8.RuneStart(value[end]) {
				end--
			}
		}
		chunks = append(chunks, value[:end])
		value = value[end:]
	}
	return chunks
}

func eiKeyFrame(sender *eiSender, key uint32, pressed bool) ([]byte, error) {
	if sender == nil || sender.client == nil || sender.keyboard == 0 || sender.keyboardDev == 0 {
		return nil, unsupportedError("remote-desktop", "keyboard input")
	}
	state := uint32(0)
	if pressed {
		state = 1
	}
	return eiInputFrame(sender, sender.keyboardDev, sender.keyboard, 1, key, state)
}

func eiButtonFrame(sender *eiSender, button uint32, pressed bool) ([]byte, error) {
	if sender == nil || sender.client == nil || sender.button == 0 || sender.buttonDev == 0 {
		return nil, unsupportedError("remote-desktop", "button input")
	}
	state := uint32(0)
	if pressed {
		state = 1
	}
	return eiInputFrame(sender, sender.buttonDev, sender.button, 1, button, state)
}

func eiPointerFrame(sender *eiSender, x, y int) ([]byte, error) {
	if sender == nil || sender.client == nil {
		return nil, unsupportedError("remote-desktop", "absolute pointer input")
	}
	pointer, ok := sender.pointerForPoint(x, y)
	if !ok {
		return nil, fmt.Errorf("input/eis: (%d,%d) is outside the available absolute pointer regions", x, y)
	}
	floatX, floatY, err := eiPointerCoordinates(x, y)
	if err != nil {
		return nil, err
	}
	return eiInputFrame(sender, pointer.device, pointer.pointer, 1, math.Float32bits(floatX), math.Float32bits(floatY))
}

func eiPointerCoordinates(x, y int) (float32, float32, error) {
	floatX, floatY := float32(x), float32(y)
	if float64(floatX) != float64(x) || float64(floatY) != float64(y) {
		return 0, 0, errors.New("input/eis: pointer coordinate cannot be represented exactly by the protocol")
	}
	return floatX, floatY, nil
}

func eiScrollFrame(sender *eiSender, x, y int32) ([]byte, error) {
	if sender == nil || sender.client == nil || sender.scroll == 0 || sender.scrollDev == 0 {
		return nil, unsupportedError("remote-desktop", "scroll input")
	}
	return eiInputFrame(sender, sender.scrollDev, sender.scroll, 2, uint32(x), uint32(y))
}
