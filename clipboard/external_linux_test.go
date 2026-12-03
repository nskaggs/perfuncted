//go:build linux

package clipboard

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestExternalClipboardCommandsPreferCallerCancellationAfterStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(context.Context, string) error
	}{
		{"get", func(ctx context.Context, command string) error {
			backend := &extCmdClipboard{getCmd: []string{"sh", "-c", command}}
			_, err := backend.Get(ctx)
			return err
		}},
		{"set", func(ctx context.Context, command string) error {
			backend := &extCmdClipboard{setCmd: []string{"sh", "-c", command}}
			return backend.Set(ctx, "private selection")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fifo := filepath.Join(t.TempDir(), "hold-command")
			if err := unix.Mkfifo(fifo, 0600); err != nil {
				t.Fatal(err)
			}
			command := "kill -USR1 \"$PPID\"; exec cat -- " + shellQuoteClipboardPath(fifo)
			started := make(chan os.Signal, 1)
			signal.Notify(started, syscall.SIGUSR1)
			defer signal.Stop(started)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- tc.call(ctx, command) }()
			select {
			case <-started:
				cancel()
			case <-time.After(3 * time.Second):
				cancel()
				t.Fatal("external clipboard command did not announce startup")
			}
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "signal: killed") {
					t.Fatalf("%s cancellation returned %v, want caller cancellation", tc.name, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("external clipboard command remained after cancellation")
			}
		})
	}
}

func shellQuoteClipboardPath(path string) string {
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}

func TestClipboardExternalReadRejectsUnfinishedHelperOutput(t *testing.T) {
	backend := &extCmdClipboard{getCmd: []string{"sh", "-c", "sleep 1 & printf complete"}}
	ctx := context.Background()
	t.Run("get", func(t *testing.T) {
		got, err := backend.Get(ctx)
		if got != "" || !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("Get returned %q, %v from a helper with stdout still open", got, err)
		}
	})
	t.Run("readiness", func(t *testing.T) {
		if backend.waylandContentMatches(ctx, "complete") {
			t.Fatal("readiness accepted bytes from a helper with stdout still open")
		}
	})
}

func TestClipboardExternalReadRejectsOversizedSelectionWithoutPartialOutput(t *testing.T) {
	const maxSelection = 16 << 20
	head, err := exec.LookPath("head")
	if err != nil {
		t.Skip("head unavailable")
	}
	backend := &extCmdClipboard{getCmd: []string{head, "-c", strconv.Itoa(maxSelection + 1), "/dev/zero"}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := backend.Get(ctx)
	if len(got) != 0 || err == nil || !strings.Contains(err.Error(), "clipboard selection exceeds") {
		t.Fatalf("oversized selection returned %d bytes, error=%v", len(got), err)
	}
	backend.getCmd[2] = strconv.Itoa(maxSelection)
	got, err = backend.Get(ctx)
	if len(got) != maxSelection || err != nil {
		t.Fatalf("selection at the limit returned %d bytes, error=%v", len(got), err)
	}
}

func TestClipboardExternalWriteRejectsOversizedSelectionBeforeStartingOwner(t *testing.T) {
	text := strings.Repeat("x", (16<<20)+1)
	for _, helper := range []string{"xclip", "wl-copy"} {
		t.Run(helper, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "started")
			executable := filepath.Join(dir, helper)
			script := "#!/bin/sh\nprintf started > \"$1\"\nexec /bin/cat >/dev/null\n"
			if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			backend := &extCmdClipboard{setCmd: []string{executable, marker}, getCmd: []string{"/bin/false"}}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := backend.Set(ctx, text); err == nil || !strings.Contains(err.Error(), "clipboard selection exceeds") {
				t.Errorf("oversized clipboard write returned %v", err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("oversized clipboard write started an external owner: %v", err)
			}
		})
	}
}
