package clipboard

import (
	"context"
	"errors"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"slices"
	"strings"
	"testing"
	"time"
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
	if got, err := cb.GetPrimary(ctx); got != "" || err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private") {
		t.Fatalf("failure=%q %v", got, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := cb.GetPrimary(canceled); got != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled=%q %v", got, err)
	}
}

func TestWaylandPrimaryProtocolVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version uint32
		want    bool
	}{
		{"zwlr_data_control_manager_v1", 1, false},
		{"zwlr_data_control_manager_v1", 2, true},
		{"zwp_primary_selection_device_manager_v1", 1, true},
		{"ext_data_control_manager_v1", 1, true},
		{"wl_data_device_manager", 3, false},
	} {
		if got := waylandPrimaryAdvertised([]wl.GlobalEvent{{Interface: tc.name, Version: tc.version}}); got != tc.want {
			t.Fatalf("%s version %d: %v", tc.name, tc.version, got)
		}
	}
	if waylandPrimaryAdvertised(nil) {
		t.Fatal("unknown compositor capability advertised")
	}
}
func TestPrimaryCancellationDuringRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	cb := &extCmdClipboard{primaryCmd: []string{"sh", "-c", "printf secret; exec sleep 5"}}
	started := time.Now()
	if got, err := cb.GetPrimary(ctx); got != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("late read=%q %v", got, err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("read ignored deadline")
	}
}
