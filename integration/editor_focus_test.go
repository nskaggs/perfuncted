//go:build integration

package integration_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/window"
)

// The editor fixture needs observed focus, not just successful dispatch of
// an asynchronous window-manager request. Keep the production Activate
// contract unchanged and never retarget by a broad application title.
func focusEditorDocument(ctx context.Context, document *perfuncted.Window) (window.Info, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	scoped := document.WithContext(ctx)
	return awaitEditorFocus(ctx, scoped.Activate, scoped.Info, 250*time.Millisecond)
}

func awaitEditorFocus(ctx context.Context, activate func() error, observe func() (window.Info, error), interval time.Duration) (window.Info, error) {
	var last window.Info
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return last, fmt.Errorf("window %q (%s) remained unfocused: %w", last.Title, last.StableID(), err)
		}
		info, err := observe()
		if err != nil {
			return last, err
		}
		last = info
		if info.Active {
			return info, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return last, err
		}
		if err := activate(); err != nil {
			return last, err
		}
		ticker.Reset(interval)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func TestEditorFocusRetriesIgnoredActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	activations := 0
	info, err := awaitEditorFocus(ctx, func() error {
		activations++
		return nil
	}, func() (window.Info, error) {
		return window.Info{NativeID: "document", Active: activations == 2}, nil
	}, time.Millisecond)
	if err != nil || !info.Active || activations != 2 {
		t.Fatalf("expected verified focus after one ignored request, got %+v, %v, activations=%d", info, err, activations)
	}
}

func TestEditorFocusDoesNotActivateFocusedWindow(t *testing.T) {
	info, err := awaitEditorFocus(context.Background(), func() error {
		t.Fatal("already focused window was activated")
		return nil
	}, func() (window.Info, error) {
		return window.Info{NativeID: "document", Active: true}, nil
	}, time.Millisecond)
	if err != nil || !info.Active {
		t.Fatalf("expected active document: %+v, %v", info, err)
	}
}

func TestEditorFocusRequiresObservedFocus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activations := 0
	_, err := awaitEditorFocus(ctx, func() error {
		activations++
		cancel()
		return nil
	}, func() (window.Info, error) {
		return window.Info{NativeID: "document"}, nil
	}, time.Millisecond)
	if !errors.Is(err, context.Canceled) || activations != 1 {
		t.Fatalf("unfocused window must not count as success: %v, activations=%d", err, activations)
	}
}

func TestEditorFocusPreservesOperationError(t *testing.T) {
	failure := errors.New("activation failed")
	_, err := awaitEditorFocus(context.Background(), func() error {
		return failure
	}, func() (window.Info, error) {
		return window.Info{NativeID: "document"}, nil
	}, time.Millisecond)
	if !errors.Is(err, failure) {
		t.Fatalf("operation failure lost: %v", err)
	}
}
