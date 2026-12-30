//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"golang.org/x/sys/unix"
)

func TestInputSessionPredispatchRejectionPreservesHolds(t *testing.T) {
	pipe := openInputSessionTestPipes(t)
	released, done := make(chan struct{}, 4), make(chan error, 1)
	go func() {
		done <- runInputSession(t.Context(), pipe.in, pipe.out, func(ctx context.Context, req inputSessionRequest) error {
			if req.Op == "type" {
				return contextutil.InputNotDispatched(contextutil.WithPersistentInput(ctx), errors.New("unsupported literal"))
			}
			return nil
		}, func(context.Context) error { released <- struct{}{}; return nil })
	}()
	pipe.send(t, inputSessionRequest{ID: 1, Op: "keydown", Key: "ctrl"},
		inputSessionRequest{ID: 2, Op: "type", Text: "é"})
	pipe.assertReceipts(t, "completed", "not_dispatched")
	if len(released) != 0 {
		t.Fatal("a request rejected before dispatch released prior holds")
	}
	pipe.send(t, inputSessionRequest{ID: 3, Op: "shutdown"})
	var receipt inputSessionReceipt
	if err := json.NewDecoder(pipe.read).Decode(&receipt); err != nil || receipt.ID != 3 || receipt.State != "completed" {
		t.Fatalf("shutdown receipt %+v: %v", receipt, err)
	}
	if err := <-done; err != nil || len(released) == 0 {
		t.Fatalf("shutdown cleanup count %d: %v", len(released), err)
	}
}

func TestInputSessionRejectsUnusedCoordinatesBeforeDispatch(t *testing.T) {
	for _, req := range []inputSessionRequest{
		{Op: "mousedown", Button: 1, X: new(520), Y: new(490)},
		{Op: "mouseup", Button: 1, Y: new(0)},
		{Op: "scroll", Direction: "down", Taps: 1, X: new(0)},
		{Op: "type", Text: "a", X: new(0), Y: new(0)},
		{Op: "click", Button: 1, X: new(10), Y: new(20), ToX: new(30)},
		{Op: "move", X: new(10), Y: new(20), ToY: new(30)},
	} {
		receipt := executeInputSessionRequest(t.Context(), req, false, func(context.Context, inputSessionRequest) error {
			t.Fatalf("dispatched %s with unused coordinates", req.Op)
			return nil
		})
		if receipt.State != "not_dispatched" || receipt.Error == "" {
			t.Errorf("%s receipt: %+v", req.Op, receipt)
		}
	}
}

func TestInputSessionPartialOperationOverridesPredispatchRejection(t *testing.T) {
	req := inputSessionRequest{ID: 1, Op: "type", Text: "test"}
	receipt := executeInputSessionRequest(t.Context(), req, false, func(ctx context.Context, _ inputSessionRequest) error {
		return errors.Join(contextutil.ErrInputEffectsPossible, contextutil.InputNotDispatched(contextutil.WithPersistentInput(ctx), errors.New("subsequent input refused")))
	})
	if receipt.State != "uncertain" {
		t.Fatalf("an earlier native effect was possible: %+v", receipt)
	}
}

func TestInputSessionReceiptBoundsEscapedDiagnostics(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "receipt-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	detail := strings.Repeat("\x00é", inputSessionMaxLine)
	receipt := inputSessionReceipt{ID: 1, State: "uncertain", Error: detail, Cleanup: detail}
	if err := writeInputSessionReceipt(t.Context(), file, receipt); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file.Name())
	if err != nil || len(data) >= inputSessionMaxLine {
		t.Fatalf("receipt contains %d bytes: %v", len(data), err)
	}
	var output inputSessionReceipt
	if err := json.Unmarshal(data, &output); err != nil || !strings.HasSuffix(output.Error, "…") ||
		output.Error != output.Cleanup || len(output.Error) > inputSessionMaxDetail {
		t.Fatalf("invalid bounded receipt: %v", err)
	}
}

type inputSessionTestPipes struct {
	in, out     *os.File
	read, write *os.File
}

func openInputSessionTestPipes(t *testing.T) inputSessionTestPipes {
	t.Helper()
	in, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	read, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	src, err := inputSessionFile(in, unix.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := inputSessionFile(out, unix.O_WRONLY)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, file := range []*os.File{in, out, read, write, src, dst} {
			_ = file.Close()
		}
	})
	_ = in.Close()
	_ = out.Close()
	if err := read.SetReadDeadline(time.Now().Add(6 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return inputSessionTestPipes{in: src, out: dst, read: read, write: write}
}

func (p inputSessionTestPipes) send(t *testing.T, requests ...inputSessionRequest) {
	t.Helper()
	encoder := json.NewEncoder(p.write)
	for _, request := range requests {
		if err := encoder.Encode(request); err != nil {
			t.Fatal(err)
		}
	}
}

func (p inputSessionTestPipes) assertReceipts(t *testing.T, states ...string) {
	t.Helper()
	decoder := json.NewDecoder(p.read)
	for i, state := range states {
		var receipt inputSessionReceipt
		if err := decoder.Decode(&receipt); err != nil {
			t.Fatalf("receipt %d: %v", i+1, err)
		}
		if receipt.ID != uint64(i+1) || receipt.State != state || receipt.Cleanup != "" {
			t.Fatalf("receipt %d = %+v, want %q", i+1, receipt, state)
		}
	}
}

func TestInputSessionCancellationKeepsReceiptOrder(t *testing.T) {
	for _, op := range []inputSessionRequest{
		{ID: 1, Op: "drag", X: new(int), Y: new(int), ToX: new(int), ToY: new(int), Button: 1},
		{ID: 1, Op: "scroll", Direction: "down", Taps: 5},
		{ID: 1, Op: "type", Text: "a{b}"},
	} {
		t.Run(op.Op, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			pipe := openInputSessionTestPipes(t)
			started, called := make(chan struct{}), make(chan uint64, 3)
			released := make(chan struct{}, 6)
			done := make(chan error, 1)
			go func() {
				done <- runInputSession(ctx, pipe.in, pipe.out, func(ctx context.Context, req inputSessionRequest) error {
					called <- req.ID
					if req.ID == 1 {
						close(started)
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				}, func(context.Context) error { released <- struct{}{}; return nil })
			}()
			pipe.send(t, op)
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("input did not start")
			}
			pipe.send(t, inputSessionRequest{ID: 2, Op: "type", Text: "queued"},
				inputSessionRequest{ID: 3, Op: "cancel", Target: 2},
				inputSessionRequest{ID: 4, Op: "cancel", Target: 1},
				inputSessionRequest{ID: 5, Op: "type", Text: "continued"},
				inputSessionRequest{ID: 6, Op: "shutdown"})
			pipe.assertReceipts(t, "uncertain", "not_dispatched", "completed", "completed", "completed", "completed")
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if len(called) != 2 || <-called != 1 || <-called != 5 || len(released) < 3 {
				t.Fatal("canceled command executed, following command missing, or holds not released")
			}
		})
	}
}

func TestInputSessionIdleAndEOFInterrupt(t *testing.T) {
	for _, eof := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		pipe := openInputSessionTestPipes(t)
		done := make(chan error, 1)
		cleaned := make(chan struct{}, 1)
		go func() {
			done <- runInputSession(ctx, pipe.in, pipe.out, func(context.Context, inputSessionRequest) error {
				return errors.New("unrequested dispatch")
			}, func(context.Context) error { cleaned <- struct{}{}; return nil })
		}()
		if eof {
			_ = pipe.write.Close()
		} else {
			cancel()
		}
		select {
		case err := <-done:
			if (eof && err != nil) || (!eof && !errors.Is(err, context.Canceled)) || len(cleaned) != 1 {
				t.Fatalf("eof=%t error=%v cleanup=%d", eof, err, len(cleaned))
			}
		case <-time.After(time.Second):
			t.Fatal("idle reader prevented termination")
		}
		cancel()
	}
}

func TestInputSessionBackpressureAndDisconnect(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		pipe := openInputSessionTestPipes(t)
		if disconnect {
			_ = pipe.read.Close()
		} else {
			raw, err := pipe.out.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			var fillErr error
			if err := raw.Write(func(fd uintptr) bool {
				var capacity int
				capacity, fillErr = unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0)
				if fillErr == nil {
					_, fillErr = unix.Write(int(fd), make([]byte, capacity))
				}
				return true
			}); err != nil || fillErr != nil {
				t.Fatal(errors.Join(err, fillErr))
			}
		}
		called := make(chan uint64, 32)
		cleaned := make(chan struct{}, 1)
		done := make(chan error, 1)
		go func() {
			done <- runInputSession(ctx, pipe.in, pipe.out, func(_ context.Context, req inputSessionRequest) error {
				called <- req.ID
				return nil
			}, func(context.Context) error { cleaned <- struct{}{}; return nil })
		}()
		pipe.send(t, inputSessionRequest{ID: 1, Op: "type", Text: "completed"})
		if !disconnect {
			for i := 2; i <= inputSessionMaxPending; i++ {
				pipe.send(t, inputSessionRequest{ID: uint64(i), Op: "type", Text: "waiting"})
			}
		}
		var err error
		select {
		case err = <-done:
		case <-ctx.Done():
			t.Fatalf("session failed to terminate with disconnect=%t", disconnect)
		}
		cancel()
		if err == nil || len(cleaned) != 1 {
			t.Fatalf("disconnect=%t err=%v cleaned=%d", disconnect, err, len(cleaned))
		}
		if disconnect && (len(called) > 1 || !errors.Is(err, unix.EPIPE)) {
			t.Fatalf("disconnect err=%v dispatched=%d", err, len(called))
		}
		if !disconnect && (len(called) > 1 || !strings.Contains(err.Error(), "write input session receipt")) {
			t.Fatalf("backpressure err=%v dispatched=%d", err, len(called))
		}
	}
}

func TestInputSessionCancelAfterWorkerCompletes(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	item := &admittedInputRequest{request: inputSessionRequest{ID: 1, Op: "keydown", Key: "a"}, cancel: cancel}
	held := false
	result := executeInputSessionRequest(ctx, item.request, false, func(context.Context, inputSessionRequest) error {
		held = true
		return nil
	})
	accepted := admitInputSessionRequest(inputSessionRequest{ID: 2, Op: "cancel", Target: 1}, []*admittedInputRequest{item})
	if accepted.receipt.State != "completed" {
		t.Fatalf("cancel not accepted: %+v", accepted.receipt)
	}
	completeInputSessionRequest(t.Context(), item, result, func(context.Context) error { held = false; return nil })
	if held || item.receipt.State != "completed" {
		t.Fatalf("accepted cancel left a hold or lost the operation result: %+v", item.receipt)
	}
}

func TestInputSessionOutputLossDuringHold(t *testing.T) {
	for _, active := range []bool{false, true} {
		name := "idle"
		if active {
			name = "active"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			pipe := openInputSessionTestPipes(t)
			started, released := make(chan struct{}), make(chan struct{}, 1)
			done := make(chan error, 1)
			go func() {
				done <- runInputSession(ctx, pipe.in, pipe.out, func(ctx context.Context, _ inputSessionRequest) error {
					close(started)
					if active {
						<-ctx.Done()
					}
					return ctx.Err()
				}, func(context.Context) error { released <- struct{}{}; return nil })
			}()
			pipe.send(t, inputSessionRequest{ID: 1, Op: "keydown", Key: "a"})
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("request did not start")
			}
			if !active {
				pipe.assertReceipts(t, "completed")
			}
			_ = pipe.read.Close()
			select {
			case err := <-done:
				if !errors.Is(err, unix.EPIPE) || len(released) != 1 {
					t.Fatalf("lost receipt reader: err=%v cleanup=%d", err, len(released))
				}
			case <-ctx.Done():
				t.Fatal("output disconnect waited for stdin or the backend")
			}
		})
	}
}

func TestInputSessionReplenishesFullWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pipe := openInputSessionTestPipes(t)
	done := make(chan error, 1)
	go func() {
		done <- runInputSession(ctx, pipe.in, pipe.out, func(context.Context, inputSessionRequest) error { return nil }, func(context.Context) error { return nil })
	}()
	const commands = 512
	for id := uint64(1); id <= inputSessionMaxPending; id++ {
		pipe.send(t, inputSessionRequest{ID: id, Op: "type"})
	}
	decoder := json.NewDecoder(pipe.read)
	for id := uint64(1); id <= commands+1; id++ {
		var receipt inputSessionReceipt
		if err := decoder.Decode(&receipt); err != nil || receipt.ID != id || receipt.State != "completed" {
			t.Fatalf("ordered receipt %d: %+v, %v", id, receipt, err)
		}
		switch next := id + inputSessionMaxPending; {
		case next <= commands:
			pipe.send(t, inputSessionRequest{ID: next, Op: "type"})
		case next == commands+1:
			pipe.send(t, inputSessionRequest{ID: next, Op: "shutdown"})
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type inputSessionDragFailedRelease struct {
	pftest.Inputter
	pressed, releaseTried bool
	motionErr, releaseErr error
}

func (b *inputSessionDragFailedRelease) MouseDownAt(context.Context, int, int, int) error {
	b.pressed = true
	return nil
}

func (b *inputSessionDragFailedRelease) MouseMove(context.Context, int, int) error {
	return b.motionErr
}

func (b *inputSessionDragFailedRelease) MouseUp(ctx context.Context, _ int) error {
	b.releaseTried = true
	return contextutil.InputNotDispatched(ctx, b.releaseErr)
}

func TestInputSessionDragReceiptPreservesEffectsAfterFailedCleanup(t *testing.T) {
	backend := &inputSessionDragFailedRelease{
		motionErr: errors.New("drag motion failed"), releaseErr: errors.New("cleanup release was rejected before dispatch"),
	}
	session := perfuncted.NewSessionForTesting(nil, backend, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	req := inputSessionRequest{ID: 1, Op: "drag", X: new(10), Y: new(10), ToX: new(20), ToY: new(20), Button: 1}
	receipt := executeInputSessionRequest(t.Context(), req, false, func(ctx context.Context, req inputSessionRequest) error {
		return dispatchInputSession(session.Input().WithContext(contextutil.WithPersistentInput(ctx)), req)
	})
	if !backend.pressed || !backend.releaseTried || receipt.State != "uncertain" ||
		!strings.Contains(receipt.Error, backend.motionErr.Error()) || !strings.Contains(receipt.Error, backend.releaseErr.Error()) {
		t.Fatalf("partial drag needs an uncertain receipt: %+v, press=%t cleanup=%t", receipt, backend.pressed, backend.releaseTried)
	}
}

type inputSessionKeyboardOnly struct {
	pftest.Inputter
}

func (*inputSessionKeyboardOnly) SupportedOperations() []string {
	return []string{"keyboard"}
}

func TestInputSessionCapabilityRejectionPreservesHold(t *testing.T) {
	backend := &inputSessionKeyboardOnly{}
	session := perfuncted.NewSessionForTesting(nil, backend, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	pipe := openInputSessionTestPipes(t)
	released, done := make(chan struct{}, 4), make(chan error, 1)
	go func() {
		done <- runInputSession(t.Context(), pipe.in, pipe.out, func(ctx context.Context, req inputSessionRequest) error {
			return dispatchInputSession(session.Input().WithContext(contextutil.WithPersistentInput(ctx)), req)
		}, func(context.Context) error { released <- struct{}{}; return nil })
	}()

	pipe.send(t, inputSessionRequest{ID: 1, Op: "keydown", Key: "f8"},
		inputSessionRequest{ID: 2, Op: "scroll", Direction: "up", Taps: 1},
		inputSessionRequest{ID: 3, Op: "type", Text: "draft"},
		inputSessionRequest{ID: 4, Op: "keyup", Key: "f8"})
	decoder := json.NewDecoder(pipe.read)
	for i, state := range []string{"completed", "not_dispatched", "not_dispatched", "completed"} {
		var receipt inputSessionReceipt
		if err := decoder.Decode(&receipt); err != nil {
			t.Fatal(err)
		}
		if receipt.ID != uint64(i+1) || receipt.State != state || receipt.Cleanup != "" ||
			strings.Contains(receipt.Error, "pf paste --help") != (i == 2) {
			t.Fatalf("receipt %d: %+v", i+1, receipt)
		}
	}
	if len(released) != 0 {
		t.Fatal("capability rejection ran held-input cleanup")
	}
	pipe.send(t, inputSessionRequest{ID: 5, Op: "shutdown"})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Join(backend.Calls, ",") != "down:f8,up:f8" {
		t.Fatalf("input calls %v, want exactly one F8 press and release", backend.Calls)
	}
}

func TestInputSessionCleanupFailureStopsDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pipe := openInputSessionTestPipes(t)
	started := make(chan struct{})
	called := make(chan uint64, 2)
	done := make(chan error, 1)
	cleanupErr := errors.New("failed to release held input")
	go func() {
		done <- runInputSession(ctx, pipe.in, pipe.out, func(ctx context.Context, req inputSessionRequest) error {
			called <- req.ID
			if req.ID == 1 {
				close(started)
				<-ctx.Done()
			}
			return ctx.Err()
		}, func(context.Context) error { return cleanupErr })
	}()
	pipe.send(t, inputSessionRequest{ID: 1, Op: "keydown", Key: "a"})
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("input did not start")
	}
	// The cancel is admitted after request 2, so request 2 is still queued
	// when cleanup of request 1 fails.
	pipe.send(t, inputSessionRequest{ID: 2, Op: "type", Text: "queued"},
		inputSessionRequest{ID: 3, Op: "cancel", Target: 1})
	type wireReceipt struct {
		ID      uint64 `json:"id"`
		State   string `json:"state"`
		Error   string `json:"error"`
		Cleanup string `json:"cleanupError"`
	}
	decoder := json.NewDecoder(pipe.read)
	for _, want := range []wireReceipt{
		{ID: 1, State: "uncertain", Cleanup: cleanupErr.Error()},
		{ID: 2, State: "not_dispatched", Error: "input session cleanup failed"},
		{ID: 3, State: "completed"},
	} {
		var got wireReceipt
		if err := decoder.Decode(&got); err != nil {
			t.Fatalf("receipt %d: %v", want.ID, err)
		}
		if got.ID != want.ID || got.State != want.State || got.Cleanup != want.Cleanup ||
			(want.Error != "" && got.Error != want.Error) {
			t.Fatalf("receipt = %+v, want %+v", got, want)
		}
	}
	select {
	case err := <-done:
		if !errors.Is(err, cleanupErr) || !strings.Contains(err.Error(), "input session cleanup failed") {
			t.Fatalf("session did not report cleanup failure: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("cleanup failure did not terminate the session")
	}
	if len(called) != 1 || <-called != 1 {
		t.Fatal("queued request was dispatched after failed cleanup")
	}
}
