package input

import (
	"context"
	"errors"
	"testing"
)

func TestPreserveClipboardRejectsBeforeFallback(t *testing.T) {
	ctx := context.Background()
	// An uninitialised backend would panic if the fallback were dispatched.
	gnome := &GnomeNativeBackend{}
	for _, text := range []string{"café", "🌍", "a\x00b"} {
		if err := TypeLiteralPreservingClipboard(ctx, gnome, text); !errors.Is(err, ErrNotSupported) {
			t.Fatalf("unsafe text was not rejected: %v", err)
		}
	}
	if err := TypeLiteralPreservingClipboard(ctx, noopInputter{}, "text"); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("unknown backend: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := TypeLiteralPreservingClipboard(canceled, gnome, "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
}
