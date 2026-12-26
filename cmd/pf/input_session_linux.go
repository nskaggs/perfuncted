//go:build linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

const (
	inputSessionMaxLine    = 64 * 1024
	inputSessionMaxPending = 16
	inputSessionIOTimeout  = 2 * time.Second
	inputSessionMaxDetail  = 1024 // At most six encoded bytes per input byte.
)

type inputSessionRequest struct {
	ID         uint64 `json:"id"`
	Op         string `json:"op"`
	Target     uint64 `json:"target,omitempty"`
	Text       string `json:"text,omitempty"`
	Key        string `json:"key,omitempty"`
	Button     int    `json:"button,omitempty"`
	X          *int   `json:"x,omitempty"`
	Y          *int   `json:"y,omitempty"`
	ToX        *int   `json:"toX,omitempty"`
	ToY        *int   `json:"toY,omitempty"`
	DurationMS int    `json:"durationMs,omitempty"`
	Direction  string `json:"direction,omitempty"`
	Taps       int    `json:"taps,omitempty"`
}

type inputSessionReceipt struct {
	ID      uint64 `json:"id"`
	State   string `json:"state"`
	Error   string `json:"error,omitempty"`
	Cleanup string `json:"cleanupError,omitempty"`
}

type admittedInputRequest struct {
	request  inputSessionRequest
	receipt  inputSessionReceipt
	canceled bool
	cancel   context.CancelFunc
}

func inputSessionCmd(open sessionOpener) *cobra.Command {
	return &cobra.Command{
		Use: "session", Short: "Run a cancellable input session over standard input and output",
		Long: `Keep one input backend open and exchange one JSON object per line.
Request IDs are positive, increasing integers. Receipts are written in request
order. A completed backend operation does not establish application delivery.
An uncertain receipt means input might have reached the desktop. A missing
receipt also leaves delivery unknown. Do not automatically retry either.

Operations are type (text), keydown and keyup (key), move (x, y), click
(x, y, button), mousedown and mouseup (button), drag (x, y, toX, toY, button,
optional durationMs), and scroll (direction, taps). Text uses literal input.
Coordinates use the selected input backend's desktop units. A cancel request
(target) records cancellation of a pending or running request. Its target's
receipt reports the operation result and any error releasing session holds.
Shutdown drains earlier requests and releases holds before replying. EOF
cancels unfinished requests. Clients must read receipts as they send requests.
At most 16 requests may be outstanding, including controls and unwritten
receipts. Each line is limited to 64 KiB. Invalid framing or overflow ends the
session with an error.

Example input:
  {"id":1,"op":"type","text":"Status: {ready}"}
  {"id":2,"op":"shutdown"}`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (err error) {
			stdin, err := inputSessionFile(cmd.InOrStdin(), unix.O_RDONLY)
			if err != nil {
				return err
			}
			defer stdin.Close()
			stdout, err := inputSessionFile(cmd.OutOrStdout(), unix.O_WRONLY)
			if err != nil {
				return err
			}
			defer stdout.Close()
			ctx := contextutil.WithPersistentInput(cmd.Context())
			pf, err := open(ctx)
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, pf.Close()) }()
			bundle := pf.Input()
			release := func(ctx context.Context) error {
				return bundle.WithContext(contextutil.WithPersistentInput(ctx)).ReleaseHeldInput() //nolint:contextcheck // The cleanup context is bound to the input bundle.
			}
			if err := release(ctx); err != nil {
				return fmt.Errorf("input session requires backend-owned hold cleanup: %w", err)
			}
			return runInputSession(ctx, stdin, stdout, func(ctx context.Context, req inputSessionRequest) error {
				return dispatchInputSession(bundle.WithContext(contextutil.WithPersistentInput(ctx)), req) //nolint:contextcheck // Bind each request's cancellation context to the input bundle.
			}, release)
		},
	}
}

// A new nonblocking description makes the inherited pipe independently
// interruptible. Its readiness flags and deadlines belong to this command.
func inputSessionFile(stream any, access int) (*os.File, error) {
	original, ok := stream.(*os.File)
	if !ok {
		return nil, errors.New("input session requires file descriptors for stdin and stdout")
	}
	info, err := original.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeNamedPipe != 0 {
		return reopenPipe(original, access)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("input session requires pipes or regular files for stdin and stdout")
	}
	fd, err := unix.FcntlInt(original.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), original.Name()), nil
}

type inputSessionRead struct {
	request inputSessionRequest
	err     error
}

func readInputSession(ctx context.Context, file *os.File, out chan<- inputSessionRead) {
	defer close(out)
	defer context.AfterFunc(ctx, func() { _ = file.SetReadDeadline(time.Now()) })()
	send := func(message inputSessionRead) bool {
		select {
		case <-ctx.Done():
			return false
		case out <- message:
			return true
		}
	}
	in := bufio.NewReaderSize(file, inputSessionMaxLine)
	var lastID uint64
	for {
		line, err := in.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) != 0 {
				err = errors.New("unterminated input session request")
			}
			send(inputSessionRead{err: err})
			return
		}
		var req inputSessionRequest
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		if !utf8.Valid(line) || decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
			send(inputSessionRead{err: errors.New("invalid input session JSON frame")})
			return
		}
		if req.ID <= lastID {
			send(inputSessionRead{err: errors.New("input session request IDs must be positive and strictly increasing")})
			return
		}
		lastID = req.ID
		if !send(inputSessionRead{request: req}) {
			return
		}
	}
}

func writeInputSessionReceipt(ctx context.Context, file *os.File, receipt inputSessionReceipt) error {
	if err := file.SetWriteDeadline(time.Now().Add(inputSessionIOTimeout)); err != nil && !errors.Is(err, os.ErrNoDeadline) {
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = file.SetWriteDeadline(time.Now()); close(done) })
	defer func() {
		if !stop() {
			<-done
		}
	}()
	receipt.Error = boundInputSessionDetail(receipt.Error)
	receipt.Cleanup = boundInputSessionDetail(receipt.Cleanup)
	return newCLIJSONEncoder(file).Encode(receipt)
}

func boundInputSessionDetail(detail string) string {
	if len(detail) <= inputSessionMaxDetail {
		return detail
	}
	end := inputSessionMaxDetail - len("…")
	for end > 0 && !utf8.RuneStart(detail[end]) {
		end--
	}
	return detail[:end] + "…"
}

func inputSessionCleanup(ctx context.Context, release func(context.Context) error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), inputSessionIOTimeout)
	defer cancel()
	return release(cleanup)
}

// watchInputSessionOutput waits for the pipe's error/hangup event even
// when the session has no receipt to write. The eventfd wakes the waiter
// during ordinary shutdown. Regular files have no connected reader.
func watchInputSessionOutput(file *os.File) (<-chan error, func(), error) {
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return nil, func() {}, nil
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return nil, nil, err
	}
	var pipeFD int32
	if controlErr := raw.Control(func(fd uintptr) { pipeFD = int32(fd) }); controlErr != nil {
		return nil, nil, controlErr
	}
	wake, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return nil, nil, err
	}
	result, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		fds := []unix.PollFd{{Fd: pipeFD}, {Fd: int32(wake), Events: unix.POLLIN}}
		for {
			if _, err := unix.Poll(fds, -1); errors.Is(err, unix.EINTR) {
				continue
			} else if err != nil {
				result <- err
			} else if fds[0].Revents != 0 && fds[1].Revents == 0 {
				result <- unix.EPIPE
			}
			return
		}
	}()
	return result, func() {
		var signal [8]byte
		binary.NativeEndian.PutUint64(signal[:], 1)
		for {
			if _, err := unix.Write(wake, signal[:]); !errors.Is(err, unix.EINTR) {
				break
			}
		}
		<-done
		_ = unix.Close(wake)
	}, nil
}

func runInputSession(ctx context.Context, stdin, stdout *os.File, dispatch func(context.Context, inputSessionRequest) error, release func(context.Context) error) (err error) { //nolint:gocyclo // The single scheduler orders admissions, dispatch and receipts, and independently services cancellation.
	outputLost, stopOutputWatch, err := watchInputSessionOutput(stdout)
	if err != nil {
		return err
	}
	defer stopOutputWatch()
	streamCtx, stop := context.WithCancel(ctx)
	readCtx, stopRead := context.WithCancel(streamCtx)
	requests := make(chan inputSessionRead)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		readInputSession(readCtx, stdin, requests)
	}()
	in := requests
	work := make(chan inputSessionReceipt, 1)
	written := make(chan error, 1)
	pending := make([]*admittedInputRequest, 0, inputSessionMaxPending)
	var running *admittedInputRequest
	var writing bool
	var terminalErr error
	defer func() {
		stop()
		stopRead()
		<-readerDone
		if running != nil {
			running.cancel()
			<-work
		}
		if writing {
			err = errors.Join(err, <-written)
		}
		err = errors.Join(err, inputSessionCleanup(ctx, release))
	}()
	for {
		if len(pending) == 0 && in == nil {
			return terminalErr
		}
		if len(pending) != 0 && running == nil && !writing {
			item := pending[0]
			if item.receipt.State != "" {
				writing = true
				receipt := item.receipt
				go func() { written <- writeInputSessionReceipt(streamCtx, stdout, receipt) }()
			} else {
				running = item
				actionCtx, cancel := context.WithCancel(streamCtx)
				item.cancel = cancel
				req, canceled := item.request, item.canceled
				go func() { work <- executeInputSessionRequest(actionCtx, req, canceled, dispatch) }()
			}
		}
		reading := in
		if writing && len(pending) == inputSessionMaxPending {
			// The receipt may already be visible to the client. Retire
			// its slot before judging the replacement request.
			reading = nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case outputErr := <-outputLost:
			return fmt.Errorf("input session lost receipt reader: %w", outputErr)
		case result := <-work:
			completeInputSessionRequest(ctx, running, result, release)
			result = running.receipt
			running = nil
			if result.Cleanup != "" {
				terminalErr = fmt.Errorf("input session cleanup failed: %s", result.Cleanup)
				for _, item := range pending[1:] {
					if item.receipt.State == "" {
						item.receipt = inputSessionRejected(item.request.ID, "input session cleanup failed")
					}
				}
				in = nil
				stopRead()
			}
		case writeErr := <-written:
			writing = false
			if writeErr != nil {
				return fmt.Errorf("write input session receipt: %w", writeErr)
			}
			pending[0] = nil
			pending = pending[1:]
		case message, ok := <-reading:
			if !ok || message.err != nil {
				if ok && !errors.Is(message.err, io.EOF) {
					return fmt.Errorf("read input session request: %w", message.err)
				}
				in = nil
				for _, item := range pending {
					cancelInputSessionRequest(item)
				}
				continue
			}
			if len(pending) == inputSessionMaxPending {
				return fmt.Errorf("input session admission limit of %d exceeded", inputSessionMaxPending)
			}
			entry := admitInputSessionRequest(message.request, pending)
			pending = append(pending, entry)
			if message.request.Op == "shutdown" {
				in = nil
				stopRead()
			}
		}
	}
}

func admitInputSessionRequest(req inputSessionRequest, pending []*admittedInputRequest) *admittedInputRequest {
	entry := &admittedInputRequest{request: req}
	if req.Op != "cancel" {
		return entry
	}
	for _, item := range pending {
		if item.request.ID == req.Target && cancelInputSessionRequest(item) {
			entry.receipt = inputSessionReceipt{ID: req.ID, State: "completed"}
			return entry
		}
	}
	entry.receipt = inputSessionRejected(req.ID, "target is not a pending or running input request")
	return entry
}

func cancelInputSessionRequest(item *admittedInputRequest) bool {
	if item.receipt.State != "" || item.canceled || item.request.Op == "shutdown" {
		return false
	}
	item.canceled = true
	if item.cancel != nil {
		item.cancel()
	}
	return true
}

func inputSessionRejected(id uint64, reason string) inputSessionReceipt {
	return inputSessionReceipt{ID: id, State: "not_dispatched", Error: reason}
}

func executeInputSessionRequest(ctx context.Context, req inputSessionRequest, canceled bool, dispatch func(context.Context, inputSessionRequest) error) (receipt inputSessionReceipt) {
	receipt = inputSessionReceipt{ID: req.ID, State: "completed"}
	var dispatchErr error
	switch {
	case canceled || ctx.Err() != nil:
		receipt = inputSessionRejected(req.ID, "input request canceled before dispatch")
	case req.Op != "shutdown":
		if err := req.validate(); err != nil {
			return inputSessionRejected(req.ID, err.Error())
		}
		dispatchErr = errors.Join(dispatch(ctx, req), ctx.Err())
		if errors.Is(dispatchErr, contextutil.ErrInputNotDispatched) && !errors.Is(dispatchErr, contextutil.ErrInputEffectsPossible) {
			return inputSessionRejected(req.ID, dispatchErr.Error())
		}
		if dispatchErr != nil {
			receipt.State, receipt.Error = "uncertain", dispatchErr.Error()
		}
	}
	return receipt
}

func completeInputSessionRequest(ctx context.Context, item *admittedInputRequest, receipt inputSessionReceipt, release func(context.Context) error) {
	item.cancel()
	// The scheduler may accept a cancel after dispatch returned and before
	// it consumes the worker result. Consult its own cancellation state.
	if item.request.Op == "shutdown" || item.canceled || receipt.State == "uncertain" {
		if err := inputSessionCleanup(ctx, release); err != nil {
			receipt.Cleanup = err.Error()
			if item.request.Op == "shutdown" {
				receipt.State = "uncertain"
			}
		}
	}
	item.receipt = receipt
}

func (req inputSessionRequest) validate() error { //nolint:gocyclo // Each wire operation specifies its required payload.
	switch req.Op {
	case "type":
		return nil
	case "keydown", "keyup":
		if req.Key != "" && len(req.Key) <= 64 {
			return nil
		}
	case "move":
		if req.X != nil && req.Y != nil {
			return nil
		}
	case "click", "drag", "mousedown", "mouseup":
		if req.Button < 1 || req.Button > 3 {
			break
		}
		switch req.Op {
		case "mousedown", "mouseup":
			return nil
		case "click":
			if req.X != nil && req.Y != nil {
				return nil
			}
		case "drag":
			if req.X != nil && req.Y != nil && req.ToX != nil && req.ToY != nil && req.DurationMS >= 0 && req.DurationMS <= 10000 {
				return nil
			}
		}
	case "scroll":
		if req.Taps > 0 && req.Taps <= 1000 {
			switch req.Direction {
			case "up", "down", "left", "right":
				return nil
			}
		}
	}
	return fmt.Errorf("invalid input session operation or payload %q", req.Op)
}

func dispatchInputSession(bundle perfuncted.InputBundle, req inputSessionRequest) error { //nolint:gocyclo // All validated operations dispatch through the same scoped input bundle.
	switch req.Op {
	case "type":
		return bundle.Type(req.Text)
	case "keydown":
		return bundle.KeyDown(req.Key)
	case "keyup":
		return bundle.KeyUp(req.Key)
	case "move":
		return bundle.MouseMove(*req.X, *req.Y)
	case "click":
		return bundle.Click(*req.X, *req.Y, req.Button)
	case "mousedown":
		return bundle.MouseDown(req.Button)
	case "mouseup":
		return bundle.MouseUp(req.Button)
	case "drag":
		return bundle.DragAndDropWithButton(image.Pt(*req.X, *req.Y), image.Pt(*req.ToX, *req.ToY), req.Button,
			input.MotionOptions{Duration: time.Duration(req.DurationMS) * time.Millisecond})
	case "scroll":
		switch req.Direction {
		case "up":
			return bundle.ScrollUp(req.Taps)
		case "down":
			return bundle.ScrollDown(req.Taps)
		case "left":
			return bundle.ScrollLeft(req.Taps)
		case "right":
			return bundle.ScrollRight(req.Taps)
		}
	}
	return fmt.Errorf("invalid input session operation %q", req.Op)
}

func reopenPipe(original *os.File, access int) (*os.File, error) {
	// File.Fd switches Go-managed pipes back to blocking mode. Keep the
	// caller's flags intact and the descriptor live throughout the open.
	raw, err := original.SyscallConn()
	if err != nil {
		return nil, err
	}
	var fd int
	var openErr error
	if controlErr := raw.Control(func(n uintptr) {
		flags, flagErr := unix.FcntlInt(n, unix.F_GETFL, 0)
		if flagErr != nil {
			openErr = flagErr
			return
		}
		// Opening the proc link must not grant access the caller lacks.
		mode := flags & unix.O_ACCMODE
		if flags&unix.O_PATH != 0 || (mode != access && mode != unix.O_RDWR) {
			openErr = unix.EBADF
			return
		}
		fd, openErr = unix.Open(fmt.Sprintf("/proc/self/fd/%d", n), access|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		// Reopening a packet pipe otherwise turns it into a byte stream.
		if openErr == nil && flags&unix.O_DIRECT != 0 {
			_, openErr = unix.FcntlInt(uintptr(fd), unix.F_SETFL, unix.O_NONBLOCK|unix.O_DIRECT)
			if openErr != nil {
				_ = unix.Close(fd)
			}
		}
	}); controlErr != nil {
		return nil, controlErr
	}
	if openErr != nil {
		return nil, openErr
	}
	return os.NewFile(uintptr(fd), original.Name()), nil
}
