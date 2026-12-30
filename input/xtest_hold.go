//go:build linux

package input

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xtest"
)

// XTestHoldCommand is the private subprocess entry point for X11 holds.
const XTestHoldCommand = "__xtest-hold"
const xTestHoldTimeout = 5 * time.Second

type detachedXTestHoldKey struct{}

// WithDetachedXTestHold opts real one-shot CLI key commands into a hold that
// can be released by another process. In-process input ownership is separate.
func WithDetachedXTestHold(ctx context.Context) context.Context {
	if !contextutil.ProcessExit(ctx) {
		return ctx
	}
	return context.WithValue(ctx, detachedXTestHoldKey{}, true)
}

func isDetachedXTestHold(ctx context.Context) bool {
	enabled, _ := ctx.Value(detachedXTestHoldKey{}).(bool)
	return enabled
}

func keyNotHeld(key xproto.Keycode) error {
	return fmt.Errorf("input/xtest: keycode %d not held by a detached Perfuncted input command", key)
}

func detachedKeyNotHeld(sym xproto.Keysym) error {
	return fmt.Errorf("input/xtest: keysym %#x not held by a detached Perfuncted input command", sym)
}

func startXTestHold(ctx context.Context, display string, sym xproto.Keysym, key xproto.Keycode) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(executable, XTestHoldCommand, display, strconv.FormatUint(uint64(sym), 10), strconv.Itoa(int(key)))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	gate, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer gate.Close()
	status, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer status.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	// Closing the gate before commitment asks the child to compensate
	// if it has already sent the press. Only the child can reconcile
	// an injection pending at the X server.
	defer func() { go func() { _ = cmd.Wait() }() }()
	ctx, cancel := context.WithTimeout(ctx, xTestHoldTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		_ = gate.Close()
		_ = status.Close()
	})
	defer stop()
	reader := bufio.NewReader(status)
	if err := readXTestHoldStatus(reader, "ready"); err != nil {
		return errors.Join(err, ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := io.WriteString(gate, "p"); err != nil {
		return errors.Join(err, ctx.Err())
	}
	if err := readXTestHoldStatus(reader, "pressed"); err != nil {
		return errors.Join(err, ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := io.WriteString(gate, "k"); err != nil {
		return errors.Join(err, ctx.Err())
	}
	return nil
}

func readXTestHoldStatus(r *bufio.Reader, want string) error {
	line, err := r.ReadSlice('\n')
	if err != nil {
		return fmt.Errorf("input/xtest: hold process did not acknowledge %s: %w", want, err)
	}
	if status := strings.TrimSuffix(string(line), "\n"); status != want {
		return fmt.Errorf("input/xtest: hold process: %s", status)
	}
	return nil
}

// ServeXTestHold owns one observed hold until it is released, replaced or
// disconnected. It uses an unmapped X selection owner as its rendezvous.
func ServeXTestHold(args []string, gate, status *os.File) (result error) {
	defer gate.Close()
	defer status.Close()
	if len(args) != 3 || !holdPipe(gate) || !holdPipe(status) {
		return errors.New("invalid XTEST hold invocation")
	}
	defer func() {
		if result != nil {
			_, _ = fmt.Fprintln(status, result)
		}
	}()
	sym, key, err := parseXTestHoldKey(args[1], args[2])
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(xTestHoldTimeout, cancel)
	defer timer.Stop()
	wire, err := openXIHoldConnection(ctx, args[0], sym, true)
	if err != nil {
		return err
	}
	defer wire.conn.Abort()
	if err := xtest.Init(wire.conn); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(status, "ready"); err != nil {
		return err
	}
	if err := readHoldGate(gate, 'p'); err != nil {
		return err
	}
	// The startup deadline can abort discovery, but closing the observed
	// connection after injection starts would lose ownership evidence.
	if !timer.Stop() {
		return context.DeadlineExceeded
	}
	hold := xTestHold{xiHoldConnection: wire, key: key}
	if err := hold.press(); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(status, "pressed"); err != nil {
		return errors.Join(err, hold.release(0))
	}
	if err := readHoldGate(gate, 'k'); err != nil {
		return errors.Join(err, hold.release(0))
	}
	_ = gate.Close()
	_ = status.Close()
	return hold.serve()
}

func holdPipe(f *os.File) bool {
	stat, err := f.Stat()
	return err == nil && stat.Mode()&os.ModeNamedPipe != 0
}

func parseXTestHoldKey(name, keycode string) (xproto.Keysym, xproto.Keycode, error) {
	sym, err := strconv.ParseUint(name, 10, 32)
	if err != nil || sym == 0 {
		return 0, 0, errors.New("invalid XTEST keysym")
	}
	code, err := strconv.ParseUint(keycode, 10, 8)
	if err != nil || code < 8 {
		return 0, 0, errors.New("invalid XTEST keycode")
	}
	return xproto.Keysym(sym), xproto.Keycode(code), nil
}

func readHoldGate(gate io.Reader, want byte) error {
	var value [1]byte
	if _, err := io.ReadFull(gate, value[:]); err != nil {
		return err
	}
	if value[0] != want {
		return errors.New("invalid XTEST hold permission")
	}
	return nil
}

type xTestHold struct {
	*xiHoldConnection
	key             xproto.Keycode
	invalid         bool
	refreshTopology bool
}

func (h *xTestHold) press() (result error) {
	if err := xproto.GrabServerChecked(h.conn).Check(); err != nil {
		return err
	}
	defer func() { result = errors.Join(result, xproto.UngrabServerChecked(h.conn).Check()) }()
	if err := h.keyboardSlaves(); err != nil {
		return err
	}
	owner, err := xproto.GetSelectionOwner(h.conn, h.selection).Reply()
	if err != nil || owner == nil || owner.Owner != xproto.WindowNone {
		return errors.Join(errors.New("an X11 hold already exists for this key"), err)
	}
	keys, err := xproto.QueryKeymap(h.conn).Reply()
	if err != nil || keys == nil || keys.Keys[h.key/8]&(1<<(h.key%8)) != 0 {
		return errors.Join(errors.New("X11 master key already held or unavailable"), err)
	}
	if err := h.checkSlaves(false); err != nil {
		return err
	}
	if err := xproto.SetSelectionOwnerChecked(h.conn, h.window, h.selection, xproto.TimeCurrentTime).Check(); err != nil {
		return err
	}
	if h.drain(0) || h.invalid {
		return keyNotHeld(h.key)
	}
	return h.inject(xproto.KeyPress, xiRawKeyPress)
}

func (h *xTestHold) checkSlaves(held bool) error {
	for _, device := range h.slaves {
		down, err := h.keyState(device, h.key)
		if err != nil {
			return err
		}
		if down != (device == h.synthetic && held) {
			return keyNotHeld(h.key)
		}
	}
	return nil
}

func (h *xTestHold) inject(event byte, expected uint16) error {
	if err := xtest.FakeInputChecked(h.conn, event, byte(h.key), 0, 0, 0, 0, 0).Check(); err != nil {
		return err
	}
	if !h.drain(expected) || h.invalid {
		return errors.New("XTEST did not confirm the expected native key transition")
	}
	return nil
}

// Reply processing on this serial connection queues earlier events before
// returning. A checked reply under GrabServer fences other clients' requests
// before the release can use the ownership observation.
func (h *xTestHold) drain(expected uint16) bool {
	seen := false
	for {
		event, err := h.conn.PollForEvent()
		if err != nil {
			h.invalid = true
		}
		if event == nil {
			return seen
		}
		if h.observe(event, expected) {
			seen = true
			expected = 0
		}
	}
}

func (h *xTestHold) observe(event xgb.Event, expected uint16) bool {
	switch event := event.(type) {
	case xproto.SelectionClearEvent:
		if event.Selection == h.selection {
			h.invalid = true
		}
	case xiHoldEvent:
		if len(event) < 32 || event[0] != 35 || event[1] != h.opcode {
			return false
		}
		kind := xgb.Get16(event[8:])
		if kind == xiHierarchyChanged {
			h.observeHierarchy(event)
			return false
		}
		return h.observeRawKey(event, kind, expected)
	}
	return false
}

func (h *xTestHold) observeHierarchy(event xiHoldEvent) {
	n := int(xgb.Get16(event[20:]))
	devices := event[32:]
	const infoSize = 12
	if len(devices) != n*infoSize {
		h.invalid = true
		return
	}
	for len(devices) != 0 {
		id, flags := xgb.Get16(devices), xgb.Get32(devices[8:])
		if flags != 0 && (id == h.master || id == h.synthetic) {
			h.invalid = true
		}
		// A slave can arrive already holding a key. Recheck the set
		// under the next grab before authorizing a release.
		if flags != 0 && (slices.Contains(h.slaves, id) ||
			devices[4] == xiSlaveKeyboard && xgb.Get16(devices[2:]) == h.master) {
			h.refreshTopology = true
		}
		devices = devices[infoSize:]
	}
}

func (h *xTestHold) observeRawKey(event xiHoldEvent, kind, expected uint16) bool {
	if (kind != xiRawKeyPress && kind != xiRawKeyRelease) || xgb.Get32(event[16:]) != uint32(h.key) ||
		xgb.Get16(event[10:]) != h.master {
		return false
	}
	source := xgb.Get16(event[20:])
	if source == h.synthetic {
		if kind == xiRawKeyPress && xgb.Get32(event[24:])&xiKeyRepeat != 0 {
			return false
		}
		if kind == expected {
			return true
		}
	}
	h.invalid = true
	return false
}

func (h *xTestHold) release(requestor xproto.Window) (result error) {
	if err := xproto.GrabServerChecked(h.conn).Check(); err != nil {
		return err
	}
	defer func() { result = errors.Join(result, xproto.UngrabServerChecked(h.conn).Check()) }()
	owner, err := xproto.GetSelectionOwner(h.conn, h.selection).Reply()
	if err != nil || owner == nil || owner.Owner != h.window {
		return errors.Join(keyNotHeld(h.key), err)
	}
	if requestor != 0 {
		reply, err := xproto.GetWindowAttributes(h.conn, requestor).Reply()
		if err != nil || reply == nil {
			return errXTestHoldRequestGone
		}
	}
	if err := h.verifyRelease(); err != nil {
		return err
	}
	return h.inject(xproto.KeyRelease, xiRawKeyRelease)
}

func (h *xTestHold) verifyRelease() error {
	h.drain(0)
	if h.invalid {
		return keyNotHeld(h.key)
	}
	if h.refreshTopology {
		synthetic := h.synthetic
		if err := h.keyboardSlaves(); err != nil {
			return err
		}
		if h.synthetic != synthetic {
			return keyNotHeld(h.key)
		}
		h.refreshTopology = false
	}
	if err := h.checkSlaves(true); err != nil {
		return err
	}
	h.drain(0)
	if h.invalid || h.refreshTopology {
		return keyNotHeld(h.key)
	}
	return nil
}

var errXTestHoldRequestGone = errors.New("XTEST hold requestor disappeared")

func (h *xTestHold) serve() error {
	for {
		event, err := h.conn.WaitForEvent()
		if err != nil || event == nil {
			return err
		}
		h.observe(event, 0)
		if h.invalid {
			return nil
		}
		request, ok := event.(xproto.SelectionRequestEvent)
		if !ok || request.Owner != h.window || request.Selection != h.selection ||
			request.Target != h.selection || request.Property != h.selection {
			continue
		}
		releaseErr := h.release(request.Requestor)
		if errors.Is(releaseErr, errXTestHoldRequestGone) {
			continue
		}
		notify := xproto.SelectionNotifyEvent{
			Time: request.Time, Requestor: request.Requestor, Selection: request.Selection, Target: request.Target,
		}
		if releaseErr == nil {
			notify.Property = request.Property
		}
		return xproto.SendEventChecked(h.conn, false, request.Requestor, 0, string(notify.Bytes())).Check()
	}
}

func releaseXTestHold(ctx context.Context, display string, sym xproto.Keysym) error {
	ctx, cancel := context.WithTimeout(ctx, xTestHoldTimeout)
	defer cancel()
	wire, err := openXIHoldConnection(ctx, display, sym, false)
	if err != nil {
		return err
	}
	defer wire.conn.Abort()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	owner, err := wire.requestRelease(sym)
	if err != nil {
		return err
	}
	for {
		event, err := wire.conn.WaitForEvent()
		if err != nil || event == nil {
			return errors.Join(errors.New("XTEST hold release lost its X11 connection"), err, ctx.Err())
		}
		if destroyed, ok := event.(xproto.DestroyNotifyEvent); ok && destroyed.Window == owner {
			return detachedKeyNotHeld(sym)
		}
		if notify, ok := event.(xproto.SelectionNotifyEvent); ok && notify.Selection == wire.selection &&
			notify.Requestor == wire.window && notify.Target == wire.selection {
			if notify.Property == wire.selection {
				return nil
			}
			return detachedKeyNotHeld(sym)
		}
	}
}

func (h *xiHoldConnection) requestRelease(sym xproto.Keysym) (owner xproto.Window, result error) {
	if err := xproto.GrabServerChecked(h.conn).Check(); err != nil {
		return 0, err
	}
	defer func() { result = errors.Join(result, xproto.UngrabServerChecked(h.conn).Check()) }()
	selection, err := xproto.GetSelectionOwner(h.conn, h.selection).Reply()
	if err != nil {
		return 0, err
	}
	if selection == nil || selection.Owner == xproto.WindowNone {
		return 0, detachedKeyNotHeld(sym)
	}
	// A concurrent release or raw transition can retire this owner before
	// it replies. Subscribe to destruction before asking it to release.
	if err := xproto.ChangeWindowAttributesChecked(h.conn, selection.Owner, xproto.CwEventMask,
		[]uint32{xproto.EventMaskStructureNotify}).Check(); err != nil {
		return 0, err
	}
	return selection.Owner, xproto.ConvertSelectionChecked(h.conn, h.window, h.selection, h.selection,
		h.selection, xproto.TimeCurrentTime).Check()
}
