package contextutil

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestDefaultPreservesCallerContextAndFallsBackOnNil(t *testing.T) {
	if Default(nil) == nil {
		t.Fatal("nil context fallback")
	}
	key := struct{}{}
	parent := context.WithValue(context.Background(), key, "present")
	if got := Default(parent).Value(key); got != "present" {
		t.Fatalf("parent value lost: %v", got)
	}
}

func TestWithTimeoutFallbackPreservesCallerDeadlineAndCancellation(t *testing.T) {
	deadline := time.Now().Add(time.Hour)
	parent, stop := context.WithDeadline(context.Background(), deadline)
	defer stop()
	derived, cancel := WithTimeoutFallback(parent, time.Nanosecond)
	defer cancel()
	actual, ok := derived.Deadline()
	if !ok || !actual.Equal(deadline) {
		t.Fatalf("caller deadline overridden: %v, %v", actual, ok)
	}
	if err := derived.Err(); err != nil {
		t.Fatalf("premature cancellation: %v", err)
	}
	cancel() // fallback cancel must not cancel caller-owned context
	if err := parent.Err(); err != nil {
		t.Fatalf("parent canceled: %v", err)
	}
	stop()
	if !errors.Is(derived.Err(), context.Canceled) {
		t.Fatalf("caller cancellation not propagated: %v", derived.Err())
	}
}

func TestWithTimeoutFallbackCreatesBoundedContextWithNilParent(t *testing.T) {
	ctx, cancel := WithTimeoutFallback(nil, time.Hour)
	defer cancel()
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("missing fallback deadline")
	}
	cancel()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("cancel not propagated: %v", ctx.Err())
	}
}

func TestWithTimeoutFallbackPreservesAlreadyCanceledParent(t *testing.T) {
	parent, stop := context.WithCancel(context.Background())
	stop()
	ctx, cancel := WithTimeoutFallback(parent, time.Hour)
	defer cancel()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("cancellation lost: %v", ctx.Err())
	}
}

func TestDefault(t *testing.T) {
	var nilCtx context.Context
	if got := Default(nilCtx); got == nil {
		t.Fatal("Default(nil) = nil, want background context")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if got := Default(ctx); got != ctx {
		t.Fatalf("Default(ctx) = %v, want %v", got, ctx)
	}
}

func TestWithTimeoutFallbackUsesCallerDeadline(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	bounded, boundedCancel := WithTimeoutFallback(ctx, time.Second)
	defer boundedCancel()
	got, ok := bounded.Deadline()
	if !ok || !got.Equal(deadline) {
		t.Fatalf("deadline = %v, present=%v, want caller deadline %v", got, ok, deadline)
	}
}

func TestWithTimeoutFallbackBoundsContextWithoutDeadline(t *testing.T) {
	bounded, cancel := WithTimeoutFallback(context.Background(), time.Minute)
	defer cancel()

	deadline, ok := bounded.Deadline()
	remaining := time.Until(deadline)
	if !ok || remaining <= 0 || remaining > time.Minute {
		t.Fatalf("fallback deadline remaining = %v, present=%v, want positive and <= 1m", remaining, ok)
	}
}

func TestWithTimeoutFallbackPreservesCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	bounded, boundedCancel := WithTimeoutFallback(ctx, time.Minute)
	defer boundedCancel()

	cancel()
	if err := bounded.Err(); err != context.Canceled {
		t.Fatalf("bounded context error = %v, want context.Canceled", err)
	}
}

func TestNoninteractiveStartupRestrictionSurvivesDerivedContext(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	if NoninteractiveStartup(parent) || NoninteractiveStartup(nil) {
		t.Fatal("ordinary callers were restricted")
	}
	restricted := WithNoninteractiveStartup(parent)
	derived, stop := context.WithTimeout(restricted, time.Second)
	defer stop()
	if !NoninteractiveStartup(derived) || NoninteractiveStartup(parent) {
		t.Fatal("restriction was lost or leaked to parent")
	}
	cancel()
	if !errors.Is(derived.Err(), context.Canceled) {
		t.Fatal("restriction severed parent cancellation")
	}
}

func TestErrorWithCausePreservesWrappedCancellation(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cause := fmt.Errorf("capture stopped: %w", context.Canceled)
	cancel(cause)
	if got := ErrorWithCause(ctx); !errors.Is(got, cause) || !errors.Is(got, context.Canceled) {
		t.Fatalf("cancellation cause lost: %v", got)
	}
}

func TestKeyboardPacingAllowance(t *testing.T) {
	if got := KeyboardPacingAllowance(0, "hello"); got != 0 {
		t.Fatalf("default allowance %v", got)
	}
	if got := KeyboardPacingAllowance(300*time.Millisecond, "abcdefghijkl"); got != 7200*time.Millisecond {
		t.Fatalf("allowance %v", got)
	}
	if got := KeyboardPacingAllowance(-time.Second, "hello"); got != 0 {
		t.Fatalf("invalid allowance %v", got)
	}
	const maxDuration = time.Duration(1<<63 - 1)
	if got := AddTimeoutAllowance(maxDuration-time.Second, 2*time.Second); got != maxDuration {
		t.Fatalf("overflow allowance %v", got)
	}
}

func TestSerialOperationFinishPreservesClosureAndBackendError(t *testing.T) {
	owner, closeOwner := context.WithCancel(t.Context())
	defer closeOwner()
	original, release := WithSerialOperationDeadlines(t.Context())
	defer release()
	closed := errors.New("session closed")
	decorate := func(ctx context.Context) context.Context { return ctx }
	if _, ok := RepeatedOperationParent(original, owner, closed, decorate); !ok {
		t.Fatal("missing session binding")
	}
	first, op, ok := StartSerialOperationDeadline(original, time.Hour)
	if !ok {
		t.Fatal("missing initial deadline")
	}
	op.Finish(nil)
	if _, armed := first.Deadline(); armed || first.Err() != nil {
		t.Fatal("finished operation left its deadline armed or revoked the batch")
	}
	second, op, ok := StartSerialOperationDeadline(original, time.Hour)
	if !ok {
		t.Fatal("missing next deadline")
	}
	closeOwner()
	select {
	case <-second.Done():
	case <-time.After(time.Second):
		t.Fatal("owner cancellation did not interrupt the operation")
	}
	backend := errors.New("backend failure")
	result := backend
	op.Finish(&result)
	if !errors.Is(result, backend) || !errors.Is(result, closed) || !errors.Is(result, context.Canceled) {
		t.Fatalf("incomplete operation error: %v", result)
	}
}

func TestSerialReleaseUnlinksStandaloneDeadline(t *testing.T) {
	batch, release := WithSerialOperationDeadlines(t.Context())
	defer release()
	ctx, op, ok := StartSerialOperationDeadline(batch, time.Hour)
	if !ok {
		t.Fatal("missing standalone deadline")
	}
	op.Finish(nil)
	release()
	if !errors.Is(ctx.Err(), context.Canceled) || t.Context().Err() != nil {
		t.Fatal("release must cancel only the private lifetime")
	}
}

type serialTransport struct{ aborted bool }

func (s *serialTransport) Abort() { s.aborted = true }

func TestSerialCancellationInterruptsOnlyCurrentTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		batch, release := WithSerialOperationDeadlines(parent)
		defer release()
		ctx, op, _ := StartSerialOperationDeadline(batch, time.Hour)
		var transport serialTransport
		var previous, current bool
		if BindSerialTransfer(ctx, func() {}) {
			t.Fatal("no transport to interrupt")
		}
		if !BindSerialOperationAbort(ctx, &transport) || !BindSerialTransfer(ctx, func() { previous = true }) {
			t.Fatal("missing initial binding")
		}
		op.Finish(nil)
		ctx, op, _ = StartSerialOperationDeadline(batch, time.Hour)
		defer op.Finish(nil)
		if !BindSerialTransfer(ctx, func() { current = true }) || BindSerialTransfer(ctx, func() {}) {
			t.Fatal("expected exactly one active transfer")
		}
		cancel()
		synctest.Wait()
		if !transport.aborted || previous || !current {
			t.Fatalf("aborted=%t previous=%t current=%t", transport.aborted, previous, current)
		}
	})
}

func TestSerialExpiryInterruptsTransportOnce(t *testing.T) {
	for _, late := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			batch, release := WithSerialOperationDeadlines(parent)
			defer release()
			ctx, op, _ := StartSerialOperationDeadline(batch, time.Second)
			defer op.Finish(nil)
			if late {
				<-ctx.Done()
			}
			var transport serialTransport
			if !BindSerialOperationAbort(ctx, &transport) {
				t.Fatal("missing transport binding")
			}
			<-ctx.Done()
			synctest.Wait()
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) || !transport.aborted || parent.Err() != nil {
				t.Fatalf("late binding %v: operation %v, aborted %v, parent %v", late, ctx.Err(), transport.aborted, parent.Err())
			}
			transport.aborted = false
			cancel()
			synctest.Wait()
			if transport.aborted {
				t.Fatal("parent repeated the deadline interrupt")
			}
		})
	}
}

func TestX11LookupScopesRemainAdditive(t *testing.T) {
	base := t.Context()
	activation := WithX11ActivationLookup(base)
	change := WithX11GeometryChange(base)
	script := WithX11GeometryScript(base)
	if X11ActivationLookup(base) || X11GeometryChange(activation) || X11GeometryScript(activation) {
		t.Fatal("activation must not imply geometry changes")
	}
	if !X11ActivationLookup(change) || !X11ActivationLookup(script) || X11GeometryChange(script) || X11GeometryScript(change) {
		t.Fatal("geometry scopes imply activation independently")
	}
	for _, ctx := range []context.Context{WithX11GeometryScript(change), WithX11GeometryChange(script)} {
		nested := WithX11ActivationLookup(ctx)
		if !X11ActivationLookup(nested) || !X11GeometryChange(nested) || !X11GeometryScript(nested) {
			t.Fatal("nested scope lost a lookup requirement")
		}
	}
}
