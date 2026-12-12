package clipboard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

type reusableWaylandOwner struct {
	cmd     *exec.Cmd
	done    <-chan struct{}
	control *os.File

	mu    sync.Mutex
	lease time.Time
	timer *time.Timer
}

func (o *reusableWaylandOwner) extendLease(deadline time.Time) {
	o.lease = deadline
	if o.timer != nil {
		o.timer.Stop()
	}
	o.timer = time.AfterFunc(time.Until(deadline), func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.lease.Equal(deadline) {
			_ = o.control.Close()
			stopClipboardOwner(o.cmd, o.done)
		}
	})
}

//nolint:gocyclo // The publication transaction couples owner identity, observer proof, fallback verification and retirement.
func (c *extCmdClipboard) setWithReusableWaylandOwner(ctx context.Context, text string) (bool, error) {
	socket, err := os.Stat(c.waylandSocket)
	if err != nil || !os.SameFile(c.observerSocketInfo, socket) {
		return false, nil
	}
	ready, cancel := waylandReadinessContext(ctx)
	defer cancel()
	// The caller takes exclusive ownership of the control stream. Close
	// revokes the cached connection via the normal clipboard lifecycle.
	owner := c.reusableOwner.Swap(nil)
	if owner != nil {
		select {
		case <-owner.done:
			_ = owner.control.Close()
			owner = nil
		default:
		}
	}
	fresh := owner == nil
	if fresh {
		mode := "--reuse"
		if c.verifyReusableOwner {
			mode = "--reuse-verified"
		}
		cmd, done, control := c.startNativeWaylandOwner(ready, nil, cancel, mode)
		if control == nil {
			return false, nil
		}
		owner = &reusableWaylandOwner{cmd: cmd, done: done, control: control}
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if !fresh && !time.Now().Before(owner.lease) {
		_ = owner.control.Close()
		return false, nil
	}

	submitted, success := false, false
	defer func() {
		if !success {
			_ = owner.control.Close()
		}
		if (fresh || submitted) && !success {
			stopClipboardOwner(owner.cmd, owner.done)
		}
	}()

	var observer *boundClipboardObserver
	var initial uint64
	if !c.verifyReusableOwner {
		observer = c.openSelectionObserver(ready, c.retainWriteObserver, false)
		if observer == nil {
			return false, nil
		}
		defer func() {
			if success && observer.socket != nil {
				c.putBoundObserver(observer, false)
			} else {
				_ = observer.session.Close()
			}
		}()
		initial = observer.device.updates
	}
	if readyErr := ready.Err(); readyErr != nil {
		return true, fmt.Errorf("clipboard set: %w", readyErr)
	}
	submitted, err = owner.publish(ready, text)
	if err != nil {
		return true, fmt.Errorf("clipboard set: reusable native owner: %w", err)
	}
	if observer != nil && (!observer.device.waitForWrite(ready, observer.session, initial, text) ||
		(observer.socket != nil && !observer.valid())) {
		if verifyErr := c.waitWaylandContent(ready, text); verifyErr != nil {
			return true, fmt.Errorf("clipboard set: reusable native owner selection was not verified: %w", verifyErr)
		}
		// Helper verification cannot renew the failed native observer.
		observer.socket = nil
	}
	current, err := os.Stat(c.waylandSocket)
	if err != nil || !os.SameFile(socket, current) {
		return true, errors.New("clipboard set: Wayland compositor changed during publication")
	}
	select {
	case <-owner.done:
		return true, errors.New("clipboard set: reusable native owner exited before selection readiness")
	default:
	}
	if err := ctx.Err(); err != nil {
		return true, fmt.Errorf("clipboard set: %w", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	if !time.Now().Before(deadline) {
		return true, fmt.Errorf("clipboard set: %w", context.DeadlineExceeded)
	}
	owner.extendLease(deadline)
	success = true
	if c.wayland.Load() == nil || !c.reusableOwner.CompareAndSwap(nil, owner) {
		_ = owner.control.Close()
	} else if c.wayland.Load() == nil && c.reusableOwner.CompareAndSwap(owner, nil) {
		_ = owner.control.Close()
	}
	return true, nil
}

func (o *reusableWaylandOwner) publish(ctx context.Context, text string) (bool, error) {
	deadline, _ := ctx.Deadline()
	if err := o.control.SetDeadline(deadline); err != nil {
		return false, err
	}
	stop := context.AfterFunc(ctx, func() { _ = o.control.Close() })
	defer stop()
	var header [4]byte
	wl.PutUint32(header[:], uint32(len(text)))
	if _, err := o.control.Write(header[:]); err != nil {
		return false, err
	}
	if n, err := o.control.WriteString(text); err != nil {
		return n == len(text), err
	}
	var status [1]byte
	if _, err := io.ReadFull(o.control, status[:]); err != nil {
		return true, err
	}
	if status[0] != 1 {
		return true, errors.New("compositor did not confirm selection")
	}
	return true, ctx.Err()
}

type reusableOwnerWrite struct {
	ctx     context.Context //nolint:containedctx // A queued write retains its own publication deadline.
	payload []byte
	result  chan<- bool
}

type reusableOwnerServer struct {
	session  *wl.Session
	device   *clipboardOwnerDevice
	observer *clipboardOwnerDevice
	pending  *reusableOwnerWrite // Assigned by the protocol reader in a sync callback.
	manager  *wl.RawProxy
	topology *waylandClipboard
	revision uint64
	latest   *clipboardOwnerSource
	detached bool
	slots    chan struct{}
	active   sync.WaitGroup
	wireMu   sync.Mutex // Keeps control wakeups out of exclusive publication verification.
}

// ServeReusableWaylandOwner serves one script over its inherited private
// socket. Once detached, its final source stays available to readers.
func ServeReusableWaylandOwner(ctx context.Context, socket string, control *os.File) error {
	return serveReusableWaylandOwner(ctx, socket, control, false)
}

// ServeVerifiedReusableWaylandOwner acknowledges each write only after exact
// selection verification in the owner process.
func ServeVerifiedReusableWaylandOwner(ctx context.Context, socket string, control *os.File) error {
	return serveReusableWaylandOwner(ctx, socket, control, true)
}

//nolint:gocyclo // The protocol loop keeps admission, cancellation and publication ordering in one owner lifetime.
func serveReusableWaylandOwner(ctx context.Context, socket string, control *os.File, verify bool) error {
	defer control.Close()
	status, err := control.Stat()
	if err != nil || status.Mode()&os.ModeSocket == 0 {
		return errors.New("clipboard owner: reusable control socket required")
	}
	setup, stopSetup := context.WithTimeout(ctx, 2*time.Second)
	defer stopSetup()
	var session *wl.Session
	if verify {
		session, err = openVerifiedOwnerSession(setup, socket, nil)
	} else {
		session, err = wl.NewOwnedFDSessionContext(setup, socket)
	}
	if err != nil {
		return err
	}
	defer session.Close()
	selection := newWaylandClipboard(session)
	if selection == nil {
		return errors.New("clipboard owner: unsupported seat or data control protocol")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	device := &clipboardOwnerDevice{context: ctx}
	device.OnEvent = device.onEvent
	var observer *clipboardOwnerDevice
	var observers []wl.Proxy
	if verify {
		observer = &clipboardOwnerDevice{context: ctx}
		observer.OnEvent = observer.onEvent
		observers = append(observers, &observer.RawProxy)
	}
	prefix, manager, err := selection.appendDeviceRequests(nil, session, &device.RawProxy, observers...)
	if err != nil {
		return err
	}
	if err := session.Ctx.WriteMsgContext(setup, prefix, nil); err != nil {
		return err
	}
	stopSetup()
	server := &reusableOwnerServer{
		session: session, device: device, observer: observer, manager: manager, topology: selection,
		revision: session.GlobalsRevision(), slots: make(chan struct{}, 32),
	}
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		defer func() {
			deadline, stop := context.WithTimeout(ctx, time.Second)
			defer stop()
			if err := server.enqueue(deadline, nil, func() { server.detached = true }); err != nil {
				cancel()
			}
		}()
		server.readControl(ctx, control)
	}()
	defer func() {
		cancel()
		_ = control.Close()
		<-streamDone
		server.active.Wait()
	}()
	for device.err == nil && (!server.detached || server.latest != nil && !server.latest.canceled) {
		if err := session.Ctx.DispatchContext(ctx); err != nil {
			return err
		}
		if request := server.pending; request != nil {
			server.pending = nil
			// Verification dispatches source and observer events on this same
			// connection, so start it after the sync callback has returned.
			server.publish(request.ctx, request.payload, request.result) //nolint:contextcheck // The pending request carries its authenticated caller context; it must not inherit the reusable server lifetime.
		}
	}
	return device.err
}

// readControl hands publication to the protocol reader through a display
// callback. The reader owns all device and source state, including retirement.
func (o *reusableOwnerServer) readControl(ctx context.Context, control *os.File) {
	if err := control.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return
	}
	for {
		payload, err := readClipboardOwnerFrame(control, maxExternalClipboardBytes)
		if err != nil {
			return
		}
		if deadlineErr := control.SetReadDeadline(time.Time{}); deadlineErr != nil {
			return
		}
		result := make(chan bool, 1)
		send, stop := context.WithTimeout(ctx, time.Second)
		if o.observer == nil {
			err = o.enqueue(send, nil, func() { o.publish(send, payload, result) })
		} else {
			request := &reusableOwnerWrite{ctx: send, payload: payload, result: result}
			err = o.enqueue(send, nil, func() { o.pending = request })
		}
		if err != nil {
			stop()
			return
		}
		var published bool
		select {
		case published = <-result:
		case <-send.Done():
		}
		stop()
		if err := control.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			return
		}
		if !published {
			_, _ = control.Write([]byte{0})
			return
		}
		if _, err := control.Write([]byte{1}); err != nil {
			return
		}
	}
}

func readClipboardOwnerFrame(control io.Reader, limit uint32) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(control, header[:]); err != nil {
		return nil, err
	}
	length := wl.Uint32(header[:])
	if length > limit {
		return nil, errors.New("clipboard owner: payload too large")
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(control, payload); err != nil {
		return nil, err
	}
	if !utf8.Valid(payload) {
		return nil, errors.New("clipboard owner: invalid UTF-8 input")
	}
	return payload, nil
}

func (o *reusableOwnerServer) enqueue(ctx context.Context, requests []byte, done func()) error {
	if o.observer != nil {
		o.wireMu.Lock()
		defer o.wireMu.Unlock()
	}
	callback := &wl.Callback{}
	callback.SetDoneHandler(func() {
		o.session.Ctx.Unregister(callback)
		done()
	})
	o.session.Ctx.Register(callback)
	requests = appendClipboardRequest(requests, 1, callback.ID()) // wl_display.sync
	if err := o.session.Ctx.WriteMsgContext(ctx, requests, nil); err != nil {
		o.session.Ctx.Unregister(callback)
		return err
	}
	return nil
}

func (o *reusableOwnerServer) publish(ctx context.Context, payload []byte, result chan<- bool) {
	if o.device.err != nil || (o.observer != nil && o.observer.err != nil) || ctx.Err() != nil || !o.sameTopology() {
		result <- false
		return
	}
	source := &clipboardOwnerSource{data: payload, transfers: o.slots, shared: &o.active}
	source.OnEvent = func(opcode uint32, fd int, data []byte) { //nolint:contextcheck // A source-retirement event belongs to the device lifetime, not the already completed publication request.
		source.onEvent(opcode, fd, data)
		if source.canceled {
			var request [8]byte
			wl.PutUint32(request[:], source.ID())
			wl.PutUint32(request[4:], 8<<16|1) // destroy source
			destroy, stop := context.WithTimeout(o.device.context, time.Second)
			defer stop()
			if err := o.session.Ctx.WriteMsgContext(destroy, request[:], nil); err != nil {
				o.device.err = err
			}
			o.session.Ctx.Unregister(source)
		}
	}
	o.session.Ctx.Register(source)
	o.latest = source
	var storage [256]byte
	requests := appendClipboardPublish(storage[:0], o.manager.ID(), o.device.ID(), source.ID())
	if o.observer == nil {
		if err := o.enqueue(ctx, requests, func() {
			result <- !source.canceled && o.device.err == nil && o.sameTopology()
		}); err != nil {
			o.device.err = err
			result <- false
		}
		return
	}
	o.wireMu.Lock()
	defer o.wireMu.Unlock()
	if err := o.session.RoundTripUnpublished(ctx, requests, nil); err != nil {
		o.device.err = err
		result <- false
		return
	}
	if err := verifyOwnerSelection(ctx, o.session, o.device, o.observer, source); err != nil {
		o.device.err = err
		result <- false
		return
	}
	result <- o.sameTopology()
}

func (o *reusableOwnerServer) sameTopology() bool {
	revision := o.session.GlobalsRevision()
	if revision == o.revision {
		return true
	}
	selection := newWaylandClipboard(o.session)
	if selection == nil || selection.seat != o.topology.seat || selection.manager != o.topology.manager {
		return false
	}
	o.revision = revision
	return true
}
