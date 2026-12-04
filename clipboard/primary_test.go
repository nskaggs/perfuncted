package clipboard

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestPrimarySelectionIndependent(t *testing.T) {
	ctx := context.Background()
	cb := &extCmdClipboard{getCmd: []string{"sh", "-c", "printf clipboard"}, primaryCmd: []string{"sh", "-c", "printf 'selected\\n'"}}
	if got, err := cb.GetPrimary(ctx); got != "selected\n" || err != nil {
		t.Fatalf("primary=%q err=%v", got, err)
	}
	if got, err := cb.Get(ctx); got != "clipboard" || err != nil {
		t.Fatalf("clipboard=%q err=%v", got, err)
	}
	if !slices.Contains(cb.SupportedOperations(), "get-primary") {
		t.Fatal("missing operation")
	}
	cb.primaryCmd = nil
	if got, err := cb.GetPrimary(ctx); got != "" || !errors.Is(err, ErrPrimaryUnsupported) {
		t.Fatalf("unsupported=%q %v", got, err)
	}
	if slices.Contains(cb.SupportedOperations(), "get-primary") {
		t.Fatal("advertised unsupported operation")
	}
}
func TestPrimarySelectionReadFailure(t *testing.T) {
	ctx := context.Background()
	cb := &extCmdClipboard{primaryCmd: []string{"sh", "-c", "printf secret; printf private >&2; exit 1"}}
	if got, err := cb.GetPrimary(ctx); got != "" || err == nil {
		t.Fatalf("failure=%q %v", got, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := cb.GetPrimary(canceled); got != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled=%q %v", got, err)
	}
}
