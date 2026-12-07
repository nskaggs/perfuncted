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

type clipboardStrictGnomeBridge struct {
	recordingGnomeBridge
	text, pasted []string
	cancel       context.CancelFunc
}

func (b *clipboardStrictGnomeBridge) Text(_ context.Context, s string) error {
	b.text = append(b.text, s)
	if b.cancel != nil {
		b.cancel()
	}
	return nil
}
func (b *clipboardStrictGnomeBridge) Paste(_ context.Context, s string) error {
	b.pasted = append(b.pasted, s)
	return nil
}
func TestPreserveClipboardGnomeDirectPath(t *testing.T) {
	bridge := &clipboardStrictGnomeBridge{}
	backend := &GnomeNativeBackend{bridge: bridge}
	defer backend.Close()
	if err := backend.TypeLiteral(context.Background(), "hello {ctrl+s}"); err != nil {
		t.Fatal(err)
	}
	if len(bridge.text) != 1 || bridge.text[0] != "hello {ctrl+s}" || len(bridge.pasted) != 0 {
		t.Fatal("literal path did not preserve clipboard")
	}
	for _, typeText := range []func(context.Context, string) error{backend.TypeLiteral, backend.TypeLiteralPreservingClipboard, backend.Type} {
		if err := typeText(context.Background(), "café"); !errors.Is(err, ErrNotSupported) || len(bridge.text) != 1 || len(bridge.pasted) != 0 {
			t.Fatalf("unsupported text dispatched: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridge.cancel = cancel
	if err := TypeLiteralPreservingClipboard(ctx, backend, "cancelled"); !errors.Is(err, context.Canceled) || len(bridge.pasted) != 0 {
		t.Fatalf("late cancellation: %v", err)
	}
}
