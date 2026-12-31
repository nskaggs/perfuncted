package clipboard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

func TestWaylandClipboardWithoutToolsReportsOnlyAvailableOperations(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	socket := testutil.ShortSocketPath(t, "wayland")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ownerCtx := contextutil.WithClipboardOwnerExecutable(t.Context(), "/unused-owner")
	ctx, cancel := context.WithTimeout(ownerCtx, 3*time.Second)
	defer cancel()
	server := make(chan error, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			err = serveClipboardSelection(conn, 0)
		}
		server <- err
	}()
	rt := env.FromEnviron([]string{"WAYLAND_DISPLAY=" + socket})
	clip, err := OpenRuntimeContext(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	defer clip.Close()
	cb, ok := clip.(*extCmdClipboard)
	if !ok || !slices.Equal(cb.SupportedOperations(), []string{"get", "get-primary"}) {
		t.Fatalf("unclassified compositor should provide native reads only, got %T with operations %v", clip, cb.SupportedOperations())
	}
	if err := cb.Set(ctx, "unclassified compositor"); !errors.Is(err, capability.ErrUnsupported) {
		t.Fatalf("no-tool Set error = %v", err)
	}
	if got, err := cb.Get(ctx); got != "" || !errors.Is(err, ErrSelectionUnset) {
		t.Fatalf("native read = %q, %v, want unset", got, err)
	}
	if err := <-server; err != nil {
		t.Fatal(err)
	}
}

func TestNativeWaylandClipboardWithoutToolsRefusesTemporaryOwners(t *testing.T) {
	cb := &extCmdClipboard{
		nativeOwnerExecutable: "/unused-owner",
		observerSocketInfo:    &wl.SocketIdentity{},
	}
	cb.wayland.Store(&waylandClipboard{})
	if !slices.Equal(cb.SupportedOperations(), []string{"get", "get-primary", "set"}) || cb.SupportsClipboardOwnerRelease() {
		t.Fatal("ordinary write and temporary release capabilities differ")
	}
	ctx := t.Context()
	register := func(func()) { t.Error("temporary clipboard owner unexpectedly started") }
	for _, guarded := range []context.Context{
		contextutil.WithClipboardOwnerRelease(ctx, register),
		contextutil.WithTemporaryClipboardOwnerForUnsetSelection(ctx, register),
		contextutil.WithClipboardPlainTextWrite(ctx),
	} {
		if err := cb.Set(guarded, "must not publish"); !errors.Is(err, capability.ErrUnsupported) {
			t.Errorf("guarded native Set error = %v", err)
		}
	}
}

func TestBoundClipboardObserverRejectsReplacedSocket(t *testing.T) {
	dir := testutil.ShortSocketDir(t)
	path := filepath.Join(dir, "wayland-test")
	listen := func() *net.UnixListener {
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		return listener
	}
	old := listen()
	old.SetUnlinkOnClose(false)
	identity := wl.IdentifySocket(path)
	observer := boundClipboardObserver{
		session: &wl.Session{Sock: path},
		device:  &waylandClipboardDevice{},
		socket:  identity,
	}
	if !observer.valid() {
		t.Fatal("observer rejected its original socket")
	}
	if err := os.Rename(path, filepath.Join(dir, "retired")); err != nil {
		t.Fatal(err)
	}
	listen()
	if observer.valid() {
		t.Fatal("observer accepted the replacement socket")
	}
}

func TestOneShotClipboardReadFallsBackAfterSocketReplacement(t *testing.T) {
	socket := testutil.ShortSocketPath(t, "wayland")
	addr := &net.UnixAddr{Name: socket, Net: "unix"}
	old, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	old.SetUnlinkOnClose(false)
	deadline := time.Now().Add(5 * time.Second)
	if err := old.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	peerDone := make(chan error, 1)
	go func() {
		peer, err := old.AcceptUnix()
		if err != nil {
			peerDone <- err
			return
		}
		defer peer.Close()
		if err := peer.SetDeadline(deadline); err != nil {
			peerDone <- err
			return
		}
		peerDone <- serveClipboardSelection(peer, 0)
	}()

	tools := t.TempDir()
	for name, script := range map[string]string{
		"wl-copy":  "#!/bin/sh\nexit 1\n",
		"wl-paste": "#!/bin/sh\n[ -S \"$WAYLAND_DISPLAY\" ] || exit 1\nprintf 'replacement selection'\n",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	rt := env.FromEnviron([]string{"WAYLAND_DISPLAY=" + socket, "SWAYSOCK=/unused"})
	cb, err := OpenRuntimeContext(contextutil.WithClipboardCommandStartup(ctx), rt)
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()

	if err := os.Rename(socket, filepath.Join(filepath.Dir(socket), "retired")); err != nil {
		t.Fatal(err)
	}
	replacement, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	value, readErr := cb.Get(ctx)
	if err := <-peerDone; err != nil {
		t.Fatal(err)
	}
	if readErr != nil || value != "replacement selection" {
		t.Fatalf("Get after socket replacement = %q, %v", value, readErr)
	}
}

func TestWaylandTemporaryOwnerRefusesSelectionThatAppearedAfterUnsetRead(t *testing.T) {
	socket := testutil.ShortSocketPath(t, "wayland")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 2)
	go func() {
		for _, selection := range []uint32{0, 0xff000001} {
			peer, err := listener.AcceptUnix()
			if err != nil {
				served <- err
				return
			}
			if err = peer.SetDeadline(deadline); err == nil {
				err = serveClipboardSelection(peer, selection)
			}
			_ = peer.Close()
			served <- err
		}
	}()
	tools := t.TempDir()
	t.Setenv("PATH", tools)
	marker := filepath.Join(tools, "owner-started")
	for name, script := range map[string]string{
		"wl-copy":  "#!/bin/sh\n: > \"$MARKER\"\nexit 1\n",
		"wl-paste": "#!/bin/sh\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rt := env.FromEnviron([]string{"WAYLAND_DISPLAY=" + socket, "SWAYSOCK=/unused", "MARKER=" + marker})
	cb, err := OpenRuntimeContext(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()
	if _, err := cb.Get(ctx); !errors.Is(err, ErrSelectionUnset) {
		t.Fatalf("initial clipboard error = %v, want ErrSelectionUnset", err)
	}
	registered := false
	stage := contextutil.WithTemporaryClipboardOwnerForUnsetSelection(ctx, func(release func()) {
		registered = true
		t.Cleanup(release)
	})
	if err := cb.Set(stage, "staged path"); err == nil || !strings.Contains(err.Error(), "no longer unset") {
		t.Errorf("Set error = %v, want refusal of the newly selected offer", err)
	}
	if _, err := os.Stat(marker); registered || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temporary owner started: release registered=%t marker error=%v", registered, err)
	}
	for range 2 {
		if err := <-served; err != nil {
			t.Fatal(err)
		}
	}
}

func TestWaylandTemporaryOwnerChecksSelectionFormatsBeforeStartingOwner(t *testing.T) {
	for _, tc := range []struct {
		name    string
		other   []string
		blocked bool
	}{
		{"GTK plain text", nil, false},
		{"HTML", []string{"text/html"}, true},
		{"GTK rich text", []string{"application/x-gtk-text-buffer-rich-text"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			formats := append([]string{waylandClipboardUTF8, "UTF8_STRING", "COMPOUND_TEXT", "SAVE_TARGETS"}, tc.other...)
			checkWaylandTemporaryClipboardOffer(t, formats, tc.blocked)
		})
	}
}

func checkWaylandTemporaryClipboardOffer(t *testing.T, formats []string, blocked bool) {
	t.Helper()
	socket := testutil.ShortSocketPath(t, "wayland")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		peer, err := listener.AcceptUnix()
		if err == nil {
			defer peer.Close()
			if err = peer.SetDeadline(deadline); err == nil {
				err = serveClipboardSelection(peer, 0xff000001, formats...)
			}
		}
		served <- err
	}()
	tools := t.TempDir()
	t.Setenv("PATH", tools)
	marker := filepath.Join(tools, "owner-started")
	for name, script := range map[string]string{
		"wl-copy":  "#!/bin/sh\n: > \"$MARKER\"\nexec /bin/sleep 30\n",
		"wl-paste": "#!/bin/sh\n[ -f \"$MARKER\" ] || exit 1\nprintf 'staged path'\n",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rt := env.FromEnviron([]string{"WAYLAND_DISPLAY=" + socket, "SWAYSOCK=/unused", "MARKER=" + marker})
	cb, err := OpenRuntimeContext(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()
	var release func()
	stage := contextutil.WithClipboardOwnerRelease(contextutil.WithClipboardPlainTextWrite(ctx), func(stop func()) {
		release = stop
	})
	err = cb.Set(stage, "staged path")
	if release != nil {
		defer release()
	}
	_, markerErr := os.Stat(marker)
	if blocked {
		if err == nil || !strings.Contains(err.Error(), "requires a verified plain-text or unset selection") || release != nil || !errors.Is(markerErr, os.ErrNotExist) {
			t.Errorf("rich selection: set error=%v, owner started=%t, marker error=%v", err, release != nil, markerErr)
		}
	} else if err != nil || release == nil || markerErr != nil {
		t.Errorf("plain selection: set error=%v, owner started=%t, marker error=%v", err, release != nil, markerErr)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

func serveClipboardSelection(peer *net.UnixConn, selection uint32, formats ...string) error {
	var startup [24]byte // wl_display.get_registry, then wl_display.sync
	if _, err := io.ReadFull(peer, startup[:]); err != nil {
		return err
	}
	event := func(id, opcode uint32, body []byte) error {
		data := make([]byte, 8+len(body))
		wl.PutUint32(data[:4], id)
		wl.PutUint32(data[4:8], uint32(len(data))<<16|opcode)
		copy(data[8:], body)
		_, err := peer.Write(data)
		return err
	}
	registry := wl.Uint32(startup[8:12])
	for name, iface := range []string{"wl_seat", "ext_data_control_manager_v1"} {
		size := (len(iface) + 4) &^ 3
		body := make([]byte, 12+size)
		wl.PutUint32(body[:4], uint32(name+1))
		wl.PutUint32(body[4:8], uint32(len(iface)+1))
		copy(body[8:], iface)
		wl.PutUint32(body[8+size:], 1)
		if err := event(registry, 0, body); err != nil {
			return err
		}
	}
	var null [4]byte
	if err := event(wl.Uint32(startup[20:]), 0, null[:]); err != nil {
		return err
	}
	var device uint32
	for {
		var header [8]byte
		if _, err := io.ReadFull(peer, header[:]); err != nil {
			return err
		}
		sender, word := wl.Uint32(header[:4]), wl.Uint32(header[4:])
		if word>>16 < 12 {
			return fmt.Errorf("invalid fixture request header %x", header)
		}
		body := make([]byte, int(word>>16)-8)
		if _, err := io.ReadFull(peer, body); err != nil {
			return err
		}
		if sender == registry { // bind requests
			continue
		}
		if sender != 1 && word&0xffff == 1 { // get_data_device
			device = wl.Uint32(body)
			continue
		}
		if sender != 1 || word&0xffff != 0 || device == 0 {
			return fmt.Errorf("unexpected fixture request header %x", header)
		}
		var active [4]byte
		wl.PutUint32(active[:], selection)
		if selection != 0 {
			if err := event(device, 0, active[:]); err != nil {
				return err
			}
			for _, mime := range formats {
				body := make([]byte, 4+((len(mime)+4)&^3))
				wl.PutUint32(body[:4], uint32(len(mime)+1))
				copy(body[4:], mime)
				if err := event(selection, 0, body); err != nil {
					return err
				}
			}
		}
		if err := event(device, 1, active[:]); err != nil {
			return err
		}
		return event(wl.Uint32(body), 0, null[:])
	}
}

func TestWaylandReadinessContextHonorsCallerDeadline(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	readyCtx, readyCancel := waylandReadinessContext(ctx)
	defer readyCancel()
	got, ok := readyCtx.Deadline()
	if !ok || !got.Equal(deadline) {
		t.Fatalf("readiness deadline = %v, present=%v, want caller policy deadline %v", got, ok, deadline)
	}
}

func TestWaylandReadinessContextKeepsDirectCallerFallback(t *testing.T) {
	readyCtx, cancel := waylandReadinessContext(context.Background())
	defer cancel()

	deadline, ok := readyCtx.Deadline()
	remaining := time.Until(deadline)
	if !ok || remaining <= 0 || remaining > time.Second {
		t.Fatalf("readiness deadline remaining = %v, present=%v, want positive and <= 1s", remaining, ok)
	}
}

// A real wl-copy holds the selection open until the clipboard is replaced, so
// the owner outlives the Set call that started it. Set must return on its own
// readiness rather than by waiting the owner out.
//
// The two outcomes are separated by orders of magnitude, not by a margin that a
// loaded machine can eat. Set spawns the owner and returns; its own work is one
// fork/exec, so it completes in about a millisecond. An implementation that
// waits instead blocks until the bounded owner lifetime elapses, which is
// capped at 5s, and then kills the owner before returning nil. The caller
// deadline is therefore 10s, well past that cap, so a waiting implementation is
// reported by the 2s bound instead of by a deadline error. The bound sits
// 2000x above the real cost and 2.5x below the failure it must catch.
func TestWaylandSetDoesNotWaitForPasteConsumer(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "clipboard.txt")
	holding := filepath.Join(dir, "holding")
	tool := filepath.Join(dir, "wl-copy")
	paste := filepath.Join(dir, "wl-paste")
	// Readiness must be observed from a separate paste command, not inferred
	// merely because the foreground clipboard owner has started.
	pasteScript := "#!/bin/sh\n[ -e \"$PF_TEST_CLIPBOARD_HOLDING\" ] || exit 1\ncat \"$PF_TEST_CLIPBOARD_OUTPUT\"\n"
	if err := os.WriteFile(paste, []byte(pasteScript), 0o700); err != nil {
		t.Fatalf("write fake wl-paste: %v", err)
	}
	// The owner consumes the clipboard content, announces that it is holding
	// the selection, and then stays alive well past any bound this test uses.
	script := "#!/bin/sh\ncat > \"$PF_TEST_CLIPBOARD_OUTPUT\"\n: > \"$PF_TEST_CLIPBOARD_HOLDING\"\nsleep 30\n"
	if err := os.WriteFile(tool, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake wl-copy: %v", err)
	}

	cb := &extCmdClipboard{
		setCmd: []string{tool, "--foreground"},
		getCmd: []string{paste, "--no-newline"},
		env:    append(os.Environ(), "PF_TEST_CLIPBOARD_OUTPUT="+output, "PF_TEST_CLIPBOARD_HOLDING="+holding),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	started := time.Now()
	if err := cb.Set(ctx, "browser console command"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	elapsed := time.Since(started)
	if elapsed >= 2*time.Second {
		t.Fatalf("Set took %s: it waited out the paste consumer instead of returning on readiness", elapsed)
	}

	// The owner must have received the clipboard content and reached the point
	// where it is holding the selection, all without Set having waited for it.
	var delivered, holdingNow bool
	deadline := time.Now().Add(5 * time.Second)
	for !delivered || !holdingNow {
		if data, err := os.ReadFile(output); err == nil {
			delivered = string(data) == "browser console command"
		} else if !os.IsNotExist(err) {
			t.Fatalf("read clipboard output: %v", err)
		}
		if _, err := os.Stat(holding); err == nil {
			holdingNow = true
		} else if !os.IsNotExist(err) {
			t.Fatalf("stat owner state: %v", err)
		}
		if delivered && holdingNow {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake wl-copy state: content delivered=%t holding selection=%t, want both", delivered, holdingNow)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Every read of the compositor's answer forks a process, so the interval at
// which readiness is observed is the fork rate. A compositor that never
// answers must cost a bounded number of forks inside the readiness budget
// rather than one per poll tick.
func TestWaylandContentReadinessBoundsProcessCreations(t *testing.T) {
	dir := t.TempDir()
	count := filepath.Join(dir, "paste-count")
	paste := filepath.Join(dir, "wl-paste")
	// The paste tool records each invocation and never reports the wanted text,
	// which is the compositor that never becomes ready.
	script := "#!/bin/sh\necho x >> \"$PF_TEST_PASTE_COUNT\"\nprintf 'not-the-wanted-text'\n"
	if err := os.WriteFile(paste, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake wl-paste: %v", err)
	}

	cb := &extCmdClipboard{
		getCmd: []string{paste, "--no-newline"},
		env:    append(os.Environ(), "PF_TEST_PASTE_COUNT="+count),
	}
	// The readiness window is long enough that a fixed short interval would
	// produce a count that is orders of magnitude above the bounded one.
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()

	if err := cb.waitWaylandContent(ctx, "wanted"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitWaylandContent error = %v, want context.DeadlineExceeded", err)
	}

	data, err := os.ReadFile(count)
	if err != nil {
		t.Fatalf("read paste count: %v", err)
	}
	calls := bytes.Count(data, []byte("x"))
	// A fixed 10ms interval over this window would fork roughly 60 times. The
	// backed-off schedule answers about seven times, so this bound separates the
	// two designs by a wide margin rather than by a timing threshold.
	if calls == 0 {
		t.Fatal("no paste attempt was made; readiness was never observed")
	}
	if calls > 12 {
		t.Fatalf("paste attempts = %d, want a bounded count well below one per 10ms tick", calls)
	}
}

// A compositor that answers must still be recognized on the first read, so the
// backing off schedule costs nothing on the ordinary path.
func TestWaylandContentReadinessAcceptsImmediateAnswer(t *testing.T) {
	dir := t.TempDir()
	paste := filepath.Join(dir, "wl-paste")
	if err := os.WriteFile(paste, []byte("#!/bin/sh\nprintf 'wanted'\n"), 0o700); err != nil {
		t.Fatalf("write fake wl-paste: %v", err)
	}

	cb := &extCmdClipboard{getCmd: []string{paste, "--no-newline"}}
	if err := cb.waitWaylandContent(context.Background(), "wanted"); err != nil {
		t.Fatalf("waitWaylandContent: %v", err)
	}
}

// A previously populated selection may already have the exact requested text.
// That must not make Set succeed if the foreground wl-copy owner died before
// it took ownership: no new selection was established by this invocation.
func TestWaylandSetDoesNotAcceptStaleMatchingSelectionAfterOwnerExit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	owner := filepath.Join(dir, "wl-copy")
	paste := filepath.Join(dir, "wl-paste")
	if err := os.WriteFile(owner, []byte("#!/bin/sh\nexit 23\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paste, []byte("#!/bin/sh\nsleep 0.15\nprintf 'old-selection'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cb := &extCmdClipboard{setCmd: []string{owner, "--foreground"}, getCmd: []string{paste, "--no-newline"}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := cb.Set(ctx, "old-selection"); err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatalf("Set falsely reported readiness from stale matching selection: %v", err)
	}
	for _, glob := range []string{"perfuncted-clipboard-input-*", "perfuncted-clipboard-stderr-*"} {
		files, err := filepath.Glob(filepath.Join(dir, glob))
		if err != nil || len(files) > 0 {
			t.Fatalf("temporary clipboard files leaked for %s: %v %v", glob, files, err)
		}
	}
}

// A still-living foreground owner with an observable selection must continue
// to satisfy the ordinary Set path, despite explicit liveness checking.
func TestWaylandSetAcceptsMatchingSelectionFromLiveOwner(t *testing.T) {
	dir := t.TempDir()
	owner := filepath.Join(dir, "wl-copy")
	paste := filepath.Join(dir, "wl-paste")
	if err := os.WriteFile(owner, []byte("#!/bin/sh\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paste, []byte("#!/bin/sh\nprintf 'new-selection'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cb := &extCmdClipboard{setCmd: []string{owner, "--foreground"}, getCmd: []string{paste, "--no-newline"}}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if err := cb.Set(ctx, "new-selection"); err != nil {
		t.Fatalf("live foreground owner rejected: %v", err)
	}
}

func TestWaylandOwnerExitInterruptsPendingPaste(t *testing.T) {
	dir := t.TempDir()
	owner := filepath.Join(dir, "wl-copy")
	paste := filepath.Join(dir, "wl-paste")
	started := filepath.Join(dir, "paste-started")
	// Hold the owner until the paste probe is running, then exit while that
	// probe is waiting. The caller deadline only bounds a broken implementation.
	if err := os.WriteFile(owner, []byte("#!/bin/sh\nwhile [ ! -f \"$PROBE_STARTED\" ]; do sleep 0.01; done\nexit 23\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paste, []byte("#!/bin/sh\n: > \"$PROBE_STARTED\"\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cb := &extCmdClipboard{setCmd: []string{owner}, getCmd: []string{paste}, env: append(os.Environ(), "PROBE_STARTED="+started)}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := cb.Set(ctx, "new selection")
	if err == nil || !strings.Contains(err.Error(), "owner exited") || ctx.Err() != nil {
		t.Fatalf("owner exit during paste: Set=%v, caller=%v", err, ctx.Err())
	}
}

func TestWaylandInputPreservesExactBytesAndRewinds(t *testing.T) {
	text := "first\x00line\nπ\n" + strings.Repeat("x", 128*1024)
	f, err := waylandInput(text)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := os.Lstat(f.Name()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clipboard bytes still reachable by filename: %v", err)
	}
	if !strings.HasPrefix(filepath.Base(f.Name()), "perfuncted-clipboard-input-") {
		t.Fatalf("unexpected temporary name: %q", f.Name())
	}
	if pos, err := f.Seek(0, 1); err != nil || pos != 0 {
		t.Fatalf("input not rewound: offset=%d err=%v", pos, err)
	}
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != text {
		t.Fatalf("clipboard input bytes differ: got %d bytes, want %d", len(got), len(text))
	}
}

func TestWaylandInputReturnsCreateFailureWithoutFile(t *testing.T) {
	root := t.TempDir()
	absent := filepath.Join(root, "no-such-directory")
	t.Setenv("TMPDIR", absent)
	f, err := waylandInput("secret")
	if f != nil || err == nil || !strings.Contains(err.Error(), "clipboard set: create input:") || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("create failure = (%v, %v)", f, err)
	}
}

// Clipboard contents must remain private even if the caller uses a permissive
// process umask. Each active owner also needs a distinct staging file.
func TestWaylandInputPrivateModeAndIndependentOwnership(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	previous := syscall.Umask(0)
	defer syscall.Umask(previous)

	first, err := waylandInput("first private selection")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := waylandInput("second private selection")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	for _, file := range []*os.File{first, second} {
		path := file.Name()
		if filepath.Dir(path) != root {
			t.Fatalf("staging path outside controlled directory: %q", path)
		}
		info, err := file.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0600 {
			t.Fatalf("staging file %q has mode %04o; want 0600", path, mode)
		}
	}
	firstBytes, err := io.ReadAll(first)
	if err != nil {
		t.Fatal(err)
	}
	secondBytes, err := io.ReadAll(second)
	if err != nil {
		t.Fatal(err)
	}
	if string(firstBytes) != "first private selection" || string(secondBytes) != "second private selection" {
		t.Fatal("clipboard staging files mixed owner contents")
	}
}

// A Wayland clipboard owner alone is not proof that the compositor accepted
// the new selection. Without a paste probe the result cannot be verified, and
// the owner must not be started for an incomplete backend.
func TestWaylandClipboardSetRejectsMissingReadinessCommandBeforeOwnerSpawn(t *testing.T) {
	dir := t.TempDir()
	owner := filepath.Join(dir, "wl-copy")
	marker := filepath.Join(dir, "launched")
	if err := os.WriteFile(owner, []byte("#!/bin/sh\nprintf started > \""+marker+"\"\nexec sleep 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	backend := &extCmdClipboard{setCmd: []string{owner, "--foreground"}}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	err := backend.Set(ctx, "private clipboard value")
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("Wayland clipboard accepted unobservable selection: %v", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("unverifiable clipboard owner was launched: %v", statErr)
	}
}

func TestWaylandOwnerCleanupReapsSyntheticSelectionOwner(t *testing.T) {
	for _, tc := range []struct {
		name        string
		alreadyDone bool
	}{
		{"stop active owner", false}, {"stop already reaped owner", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// A direct sleep process models a foreground wl-copy owner without touching
			// a real Wayland compositor or leaving a shell subprocess behind.
			executable, err := exec.LookPath("sleep")
			if err != nil {
				t.Skipf("sleep unavailable: %v", err)
			}
			cmd := exec.Command(executable, "30")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			if tc.alreadyDone {
				_ = cmd.Process.Kill()
				<-done
			}
			stopClipboardOwner(cmd.Process, done)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("clipboard process was not reaped")
			}
			if tc.alreadyDone && cmd.ProcessState == nil {
				t.Fatal("process did not finish")
			}
			if _, err := os.Stat(filepath.Join(dir, "clipboard-owned")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("synthetic cleanup mutated unrelated path: %v", err)
			}
		})
	}
	stopClipboardOwner(nil, nil)
}

func TestWaylandClipboardInputIsPrivateAndComplete(t *testing.T) {
	for _, content := range []string{"", "hello\n\n", "É😀\x00end"} {
		t.Run(content, func(t *testing.T) {
			file, err := waylandInput(content)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if info, lintShadow65 := file.Stat(); lintShadow65 != nil || info.Mode().Perm()&0077 != 0 {
				t.Fatalf("clipboard input is not private: %v %v", info, lintShadow65)
			}
			data, err := io.ReadAll(io.NewSectionReader(file, 0, int64(len(content))+1))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != content {
				t.Fatalf("input content changed: got %q want %q", data, content)
			}
			if offset, err := file.Seek(0, 1); err != nil || offset != 0 {
				t.Fatalf("input stream not rewound: %d %v", offset, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cb := &extCmdClipboard{setCmd: []string{"wl-copy"}}
	if err := cb.setWayland(ctx, "secret"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write launched clipboard owner: %v", err)
	}
}

// The public Set entry point, not merely the owner helper, must fail closed
// when a configured Wayland owner executable disappears after discovery.
func TestWaylandSetMissingOwnerLeavesNoPrivateArtifacts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	backend := &extCmdClipboard{setCmd: []string{filepath.Join(dir, "missing", "wl-copy"), "--foreground"}, getCmd: []string{"/bin/false"}}
	const payload = "private clipboard selection"
	err := backend.Set(context.Background(), payload)
	if !errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), payload) {
		t.Fatalf("missing owner returned unexpected error: %v", err)
	}
	for _, pattern := range []string{"perfuncted-clipboard-input-*", "perfuncted-clipboard-stderr-*"} {
		matches, globErr := filepath.Glob(filepath.Join(dir, pattern))
		if globErr != nil || len(matches) != 0 {
			t.Fatalf("staging leaked for %s: %v %v", pattern, matches, globErr)
		}
	}
}

// No clipboard command may run after cancellation, even if the caller invokes
// the readiness function directly with a previous read configuration.
func TestWaylandReadinessPreCanceledNeverObservesSelection(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	tool := filepath.Join(dir, "wl-paste")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nprintf 'ran' > '"+marker+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	backend := &extCmdClipboard{getCmd: []string{tool}}
	if err := backend.waitWaylandContent(ctx, "sensitive"); !errors.Is(err, context.Canceled) {
		t.Fatalf("readiness cancellation = %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled readiness executed paste: %v", err)
	}
}

// An external clipboard owner can fail to launch after staging its input.
// Neither the staged bytes nor its diagnostic capture may survive failure.
func TestWaylandOwnerStartFailureCleansPrivateStaging(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	backend := &extCmdClipboard{setCmd: []string{filepath.Join(dir, "missing-wl-copy")}}
	input, err := waylandInput("private clipboard bytes")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	owner, done, err := backend.startWaylandOwner(context.Background(), input, func() {}, "")
	if owner != nil || done != nil || err == nil || !strings.Contains(err.Error(), "clipboard set") {
		t.Fatalf("missing owner launched: owner=%v done=%v err=%v", owner, done, err)
	}
	captures, err := filepath.Glob(filepath.Join(dir, "perfuncted-clipboard-stderr-*"))
	if err != nil || len(captures) != 0 {
		t.Fatalf("failed owner leaked diagnostic files: %v %v", captures, err)
	}
	if content, err := io.ReadAll(input); err != nil || string(content) != "private clipboard bytes" {
		t.Fatalf("staged bytes changed after failed start: %q %v", content, err)
	}
}

func TestWaylandOwnerStartsWithoutStderrStaging(t *testing.T) {
	dir := t.TempDir()
	input, err := waylandInput("private")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	t.Setenv("TMPDIR", filepath.Join(dir, "does-not-exist"))
	backend := &extCmdClipboard{setCmd: []string{"/bin/true"}}
	owner, done, err := backend.startWaylandOwner(context.Background(), input, func() {}, "")
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if !owner.ProcessState.Success() {
		t.Fatalf("owner exited with %v", owner.ProcessState)
	}
}

func TestWaylandOwnerStartReapsExitedProcessAndDeletesDiagnosticFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	input, err := waylandInput("private")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	backend := &extCmdClipboard{setCmd: []string{"/bin/true"}}
	owner, done, err := backend.startWaylandOwner(context.Background(), input, func() {}, "")
	if err != nil || owner == nil || done == nil {
		t.Fatalf("expected synthetic owner: %v %v %v", owner, done, err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("finished owner not reaped")
	}
	if owner.ProcessState == nil {
		t.Fatal("owner exited but was not waited")
	}
	captures, err := filepath.Glob(filepath.Join(dir, "perfuncted-clipboard-stderr-*"))
	if err != nil || len(captures) != 0 {
		t.Fatalf("finished owner retained diagnostic files: %v %v", captures, err)
	}
}

// A compositor observation can race caller cancellation. A successful paste
// result from a subprocess that disregards its context must not authorize
// Set's success after its caller has already canceled.
func TestWaylandReadinessRejectsCanceledContextAfterMatchingPaste(t *testing.T) {
	original := executil.CommandContext
	t.Cleanup(func() { executil.CommandContext = original })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executil.CommandContext = func(context.Context, string, ...string) *exec.Cmd {
		cancel()
		return exec.Command("sh", "-c", "printf 'synthetic-selection'")
	}
	cb := &extCmdClipboard{getCmd: []string{"wl-paste"}}
	if err := cb.waitWaylandContent(ctx, "synthetic-selection"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled compositor observation reported selection ready: %v", err)
	}
}

// The private foreground owner must be reaped if the read that proved
// clipboard readiness was concurrently canceled. Otherwise a canceled
// clipboard request can retain the selection for the full owner timeout.
func TestWaylandSetLateCancellationReapsForegroundOwner(t *testing.T) {
	original := executil.CommandContext
	t.Cleanup(func() { executil.CommandContext = original })
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var owner *exec.Cmd
	executil.CommandContext = func(_ context.Context, name string, _ ...string) *exec.Cmd {
		if name == "wl-copy" {
			owner = exec.Command("sleep", "30")
			return owner
		}
		cancel()
		return exec.Command("sh", "-c", "printf 'synthetic-selection'")
	}
	cb := &extCmdClipboard{setCmd: []string{"wl-copy", "--foreground"}, getCmd: []string{"wl-paste", "--no-newline"}}
	if err := cb.Set(ctx, "synthetic-selection"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Set reported success: %v", err)
	}
	if owner == nil || owner.ProcessState == nil {
		// A reaped process killed by a signal reports Exited() == false;
		// ProcessState publication by Wait is the relevant lifecycle proof.
		t.Fatalf("canceled Set did not reap foreground owner: %+v", owner)
	}
	for _, pattern := range []string{"perfuncted-clipboard-input-*", "perfuncted-clipboard-stderr-*"} {
		found, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil || len(found) != 0 {
			t.Fatalf("clipboard tmpfiles leaked (%s): %v %v", pattern, found, err)
		}
	}
}

func TestWaylandTemporaryClipboardOwnerOutlivesSetDeadlineUntilReleased(t *testing.T) {
	original := executil.CommandContext
	t.Cleanup(func() { executil.CommandContext = original })
	var owner *exec.Cmd
	executil.CommandContext = func(_ context.Context, name string, _ ...string) *exec.Cmd {
		if name == "wl-copy" {
			owner = exec.Command("sleep", "30")
			return owner
		}
		return exec.Command("sh", "-c", "printf 'temporary-selection'")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var release func()
	ctx = contextutil.WithClipboardOwnerRelease(ctx, func(stop func()) { release = stop })
	cb := &extCmdClipboard{setCmd: []string{"wl-copy", "--foreground"}, getCmd: []string{"wl-paste"}}
	if err := cb.Set(ctx, "temporary-selection"); err != nil {
		t.Fatal(err)
	}
	if release == nil {
		t.Fatal("temporary owner was not assigned to its caller")
	}
	defer release()
	if group, err := syscall.Getpgid(owner.Process.Pid); err != nil || group != owner.Process.Pid {
		t.Fatalf("owner shares the caller's process group: group=%d err=%v", group, err)
	}
	<-ctx.Done()
	if err := owner.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("clipboard owner exited before independent cleanup: %v", err)
	}
	release()
	if err := owner.Process.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("clipboard owner remained after release: %v", err)
	}
}

func TestWaylandTemporaryClipboardOwnerIsHandedOffBeforeReadinessFailure(t *testing.T) {
	original := executil.CommandContext
	t.Cleanup(func() { executil.CommandContext = original })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var owner *exec.Cmd
	var release func()
	executil.CommandContext = func(_ context.Context, name string, _ ...string) *exec.Cmd {
		if name == "wl-copy" {
			owner = exec.Command("sleep", "30")
			return owner
		}
		if release == nil {
			t.Error("clipboard readiness began before the caller could arrange cleanup")
		}
		cancel()
		return exec.Command("sh", "-c", "printf 'temporary-selection'")
	}
	ctx = contextutil.WithClipboardOwnerRelease(ctx, func(stop func()) { release = stop })
	cb := &extCmdClipboard{setCmd: []string{"wl-copy", "--foreground"}, getCmd: []string{"wl-paste"}}
	if err := cb.Set(ctx, "temporary-selection"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled readiness: %v", err)
	}
	if release == nil {
		t.Fatal("temporary owner was not assigned to its caller")
	}
	if err := owner.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("clipboard owner exited before independent cleanup: %v", err)
	}
	release()
	if err := owner.Process.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("clipboard owner remained after release: %v", err)
	}
}

// An absent reader cannot establish that the compositor serves the selection.
// Readiness is a positive protocol observation, not merely absence of failure.
func TestWaylandReadinessRefusesMissingReader(t *testing.T) {
	for _, command := range [][]string{nil, {}, {""}} {
		backend := &extCmdClipboard{getCmd: command}
		err := backend.waitWaylandContent(context.Background(), "private clipboard selection")
		if err == nil || !strings.Contains(err.Error(), "readiness") {
			t.Fatalf("missing reader %q accepted as ready: %v", command, err)
		}
	}
}

// A foreground owner can remain alive without the compositor serving the
// requested selection. A successful launch is not a successful clipboard
// write: readiness mismatch must revoke and reap that owner.
func TestWaylandSetLiveOwnerWithUnmatchedSelectionFailsAndReaps(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	owner := filepath.Join(dir, "wl-copy")
	paste := filepath.Join(dir, "wl-paste")
	if err := os.WriteFile(owner, []byte("#!/bin/sh\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paste, []byte("#!/bin/sh\nprintf 'stale-selection'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cb := &extCmdClipboard{setCmd: []string{owner, "--foreground"}, getCmd: []string{paste, "--no-newline"}}
	err := cb.Set(context.Background(), "private-new-selection")
	if err == nil || !strings.Contains(err.Error(), "clipboard set") {
		t.Fatalf("unverified selection accepted: %v", err)
	}
	for _, pattern := range []string{"perfuncted-clipboard-input-*", "perfuncted-clipboard-stderr-*"} {
		matches, globErr := filepath.Glob(filepath.Join(dir, pattern))
		if globErr != nil || len(matches) != 0 {
			t.Fatalf("unverified owner leaked %s: %v %v", pattern, matches, globErr)
		}
	}
}

// A previous selection can be arbitrarily larger than the requested text.
// The readiness comparison must not buffer it in memory merely to reject it.
func TestWaylandReadinessStreamingComparisonBoundsUnrelatedSelections(t *testing.T) {
	const secret = "synthetic-private-selection-value"
	for _, tc := range []struct {
		name, output, expected string
		match                  bool
	}{
		{"matching", secret, secret, true},
		{"mismatching", "different", secret, false},
		{"extra bytes", secret + "-suffix", secret, false},
		{"truncated", secret[:10], secret, false},
		{"large unrelated", strings.Repeat("x", 4<<20), secret, false},
		{"empty", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			content := filepath.Join(dir, "selection")
			if err := os.WriteFile(content, []byte(tc.output), 0600); err != nil {
				t.Fatal(err)
			}
			backend := &extCmdClipboard{getCmd: []string{"cat", content}}
			if got := backend.waylandContentMatches(context.Background(), tc.expected); got != tc.match {
				t.Fatalf("comparison=%v, want %v", got, tc.match)
			}
			// The streaming comparator must retain only constant-size state,
			// independent of the prior clipboard selection length.
			comparator := &clipboardContentMatcher{want: tc.expected}
			for offset := 0; offset < len(tc.output); offset += 8192 {
				end := offset + 8192
				if end > len(tc.output) {
					end = len(tc.output)
				}
				if _, err := comparator.Write([]byte(tc.output[offset:end])); err != nil {
					t.Fatal(err)
				}
			}
			if got := comparator.matches(); got != tc.match {
				t.Fatalf("streaming match=%v want=%v", got, tc.match)
			}
		})
	}
}

func BenchmarkWaylandClipboardReadinessComparison(b *testing.B) {
	const chunkSize = 32 << 10
	selection := strings.Repeat("selection-bytes\n", 1<<16)
	data := bytes.Repeat([]byte("selection-bytes\n"), 1<<16)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		matcher := clipboardContentMatcher{want: selection}
		for start := 0; start < len(data); start += chunkSize {
			end := min(start+chunkSize, len(data))
			if _, err := matcher.Write(data[start:end]); err != nil {
				b.Fatal(err)
			}
		}
		if !matcher.matches() {
			b.Fatal("complete clipboard selection did not match")
		}
	}
}

func TestWaylandReadinessRetriesAfterStreamingWrongSelection(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "first probe")
	backend := &extCmdClipboard{getCmd: []string{"/bin/sh", "-c", `
if [ ! -e "$1" ]; then
    : > "$1"
    printf 'previous selection'
    exec /bin/sleep 4
fi
printf 'requested selection'
`, "clipboard-fixture", marker}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := backend.waitWaylandContent(ctx, "requested selection"); err != nil {
		t.Fatalf("the wrong selection kept the readiness probe blocked: %v", err)
	}
}

func TestWaylandObserverTracksSelectionsIndependently(t *testing.T) {
	d := &waylandClipboardDevice{}
	d.selectPrimary(false)
	if d.selectionUnset() {
		t.Fatal("an unannounced selection cannot be reported unset")
	}
	announce := func(event, id uint32) {
		var data [4]byte
		wl.PutUint32(data[:], id)
		d.Dispatch(event, -1, data[:])
	}
	const regular, primary, next = 0xff000010, 0xff000011, 0xff000012
	announce(1, regular)
	for _, n := range []int{96 << 10, 128, 96 << 10, 64} {
		d.active.recordSize(n)
	}
	want := selectionHistory{id: regular, lastSize: 64, largeSize: 96 << 10, changes: alternatingChanges, repeatedLarge: true, sawIntermediate: true}
	if d.active != want {
		t.Fatalf("clipboard history before primary announcement = %+v, want %+v", d.active, want)
	}
	updates := d.updates
	announce(3, primary)
	if d.active != want || d.updates != updates {
		t.Fatal("primary offer disrupted the active clipboard transfer")
	}

	d.selectPrimary(true)
	if d.active != (selectionHistory{id: primary}) {
		t.Fatal("primary inherited clipboard state")
	}
	for _, n := range []int{1, 96 << 10, 8192} {
		d.active.recordSize(n)
	}
	d.selectPrimary(false)
	if d.active != want {
		t.Fatal("unchanged clipboard lost its offer or size hint")
	}

	announce(3, next)
	d.selectPrimary(true)
	if d.active != (selectionHistory{id: next}) {
		t.Fatal("replacement primary offer inherited a stale size hint")
	}
	announce(1, 0)
	if d.active.id != next || d.selectionUnset() {
		t.Fatal("clearing the clipboard cleared the primary selection")
	}
	d.selectPrimary(false)
	if d.active != (selectionHistory{cleared: true}) || !d.selectionUnset() {
		t.Fatal("clipboard removal was lost while reading the primary selection")
	}
	announce(1, regular)
	if d.selectionUnset() {
		t.Fatal("a new selection still reports unset")
	}
	announce(1, 0)
	d.Dispatch(2, -1, nil) // finished
	if d.selectionUnset() {
		t.Fatal("a finished device cannot confirm selection state")
	}
}

func TestWaylandRepeatReadUsesLengthOnlyAsHint(t *testing.T) {
	device := &waylandClipboardDevice{selectionEvent: 1}
	observer := &boundClipboardObserver{device: device}
	read := func(text string) string {
		t.Helper()
		f, err := waylandInput(text)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		transfer := waylandRead{observer: observer}
		got, err := transfer.readText(f)
		if err != nil || got != text {
			t.Fatalf("last size %d, want %d bytes, got %d: %v", device.active.lastSize, len(text), len(got), err)
		}
		device.active.recordSize(len(got))
		return got
	}
	initial := read("retained π")
	// Grow both within a block and across its boundary. The first byte
	// past the prediction and any following bytes belong to this read.
	for _, size := range []int{8192, 48 << 10, 64 << 10, 96 << 10} {
		before := strings.Repeat("A", size)
		kept := read(before)
		read(before + "!")
		read(before + "two")
		read(before + strings.Repeat("b", 4096) + "π\n")
		if kept != before {
			t.Fatal("a later transfer overwrote a retained selection")
		}
	}
	for _, n := range []int{4095, 4096, 4096, 17, 4097, 3, 8192, 1, 8193, 0, 32767, 0, 32768, 0, 32769, 32 << 10, 64 << 10, 64<<10 + 1, 65535, 8192, 0, 17} {
		read(strings.Repeat("x", n))
	}
	for _, n := range []int{128, 1 << 20, 53, 96 << 10, 17, 96 << 10, 96 << 10} {
		read(strings.Repeat("z", n))
	}
	if device.active.changes != 0 {
		t.Fatal("a repeated large reply did not break alternation")
	}
	// An occasional smaller reply can still exceed the medium buffer.
	// Read through EOF on both sides of the alternating prefix boundary.
	for _, size := range []int{alternatingPrefix - 1, alternatingPrefix, alternatingPrefix + 1} {
		for _, n := range []int{7, 1 << 20, 27, 1 << 20, 4095, size, 9, 1 << 20} {
			read(strings.Repeat("b", n))
		}
	}
	if initial != "retained π" {
		t.Fatal("returned text changed after a later read")
	}
	device.Dispatch(1, -1, make([]byte, 4))
	if device.active != (selectionHistory{cleared: true}) {
		t.Fatal("size hint survived selection removal")
	}
}

func TestWaylandClipboardStreamRequiresEOF(t *testing.T) {
	for _, test := range []struct {
		previous int // -1 for a one-shot read, 0 for a new observed offer
		cancel   bool
	}{{-1, false}, {-1, true}, {0, false}, {0, true}, {1, false}, {4095, true}, {48 << 10, false}, {48 << 10, true}, {96 << 10, false}, {96 << 10, true}, {64<<10 + 1, false}} {
		cancelRead := test.cancel
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		done := make(chan error, 1)
		want := strings.Repeat("x", 65535) + "π\n"
		receive := func(_ context.Context, id uint32, mime string, writer int) error {
			var request clipboardRequest
			frame, rights := request.encode(id, mime, writer)
			if wl.Uint32(frame) != 42 || wl.Uint32(frame[4:]) != uint32(len(frame))<<16 || wl.Uint32(frame[8:]) != uint32(len(waylandClipboardUTF8)+1) || !bytes.HasPrefix(frame[12:], []byte(waylandClipboardUTF8+"\x00")) {
				t.Fatalf("unexpected receive request %x", frame)
			}
			if !bytes.Equal(rights, syscall.UnixRights(writer)) {
				t.Fatalf("unexpected control message %x", rights)
			}
			msgs, err := syscall.ParseSocketControlMessage(rights)
			if err != nil {
				return err
			}
			fds, err := syscall.ParseUnixRights(&msgs[0])
			if err != nil {
				return err
			}
			// The receiver closes its copy after the protocol fence.
			fd, err := unix.FcntlInt(uintptr(fds[0]), unix.F_DUPFD_CLOEXEC, 0)
			if err != nil {
				return err
			}
			go func() {
				writer := os.NewFile(uintptr(fd), "offer")
				defer writer.Close()
				for _, part := range []string{want[:1], want[1:4096], want[4096:65536], want[65536:]} {
					if _, err := writer.WriteString(part); err != nil {
						done <- err
						return
					}
				}
				if cancelRead {
					cancel()
				}
				done <- nil
			}()
			return nil
		}
		var transfer waylandRead
		if test.previous >= 0 {
			transfer.observer = &boundClipboardObserver{device: &waylandClipboardDevice{active: selectionHistory{lastSize: uint32(test.previous)}}}
		}
		got, err := transfer.readOffer(ctx, receive, 42, waylandClipboardUTF8)
		cancel()
		if cancelRead {
			if got != "" || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled read after %d bytes returned %d bytes, error %v", test.previous, len(got), err)
			}
		} else if err != nil || got != want {
			t.Fatalf("fragmented read after %d bytes returned %d bytes, error %v", test.previous, len(got), err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestWaylandCommandPipeKeepsPagesAfterUnmap(t *testing.T) {
	t.Run("inherited", func(t *testing.T) { checkWaylandPipe(t, true) })
	t.Run("pollable", func(t *testing.T) { checkWaylandPipe(t, false) })
}

func checkWaylandPipe(t *testing.T, blocking bool) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	// Match the blocking descriptor inherited by a pipeline command.
	if blocking {
		_ = writer.Fd()
	}
	transfer := waylandRead{out: writer}
	if !transfer.mapCommandResult(nil) || !transfer.pipe {
		t.Fatal("output pipe did not get a private mapping")
	}
	want := strings.Repeat("buffered line π\n", 80000) + "last\n"
	transfer.size = copy(transfer.pages, want)
	done := make(chan error, 1)
	go func() {
		writeErr := transfer.writeBuffered()
		unmapErr := unix.Munmap(transfer.pages)
		done <- errors.Join(writeErr, unmapErr, writer.Close())
	}()
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("changed output across pipe transfers, got %d bytes", len(got))
	}
}

func TestWaylandCommandPagesRejectOverflow(t *testing.T) {
	prefix := []byte("first")
	for _, suffix := range []string{"last", "last!"} {
		input, err := waylandInput(suffix)
		if err != nil {
			t.Fatal(err)
		}
		transfer := waylandRead{pages: make([]byte, len("firstlast"))}
		err = transfer.fill(input, prefix)
		input.Close()
		if suffix == "last" {
			if err != nil || transfer.size != len(transfer.pages) || string(transfer.pages) != "firstlast" {
				t.Fatalf("exact fit: %d bytes, %v", transfer.size, err)
			}
		} else if !errors.Is(err, executil.ErrOutputLimit) || transfer.size != 0 {
			t.Fatalf("overflow: %d bytes, %v", transfer.size, err)
		}
	}
}

func TestWaylandCommandRedirectedSelection(t *testing.T) {
	for _, size := range []int{1, 4095, 4096, 4097, 8192, 48 << 10, 64 << 10, 64<<10 + 1, 1<<20 + 7} {
		want := strings.Repeat("a", size-1) + "\n"
		in, err := waylandInput(want)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "selection")
		out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			in.Close()
			t.Fatal(err)
		}
		if _, err := out.WriteString("prefix"); err != nil {
			in.Close()
			out.Close()
			t.Fatal(err)
		}
		var prefix [4097]byte
		transfer := waylandRead{out: out, prefix: prefix[:]}
		text, err := transfer.readText(in)
		if size < len(prefix) && (text != "" || transfer.size != size) {
			t.Errorf("short selection was not retained in the command buffer: size %d, staged %d", size, transfer.size)
		}
		if transfer.pipe || (transfer.pages != nil) != (size > 64<<10) {
			t.Errorf("unexpected output storage for %d bytes", size)
		}
		in.Close()
		if err == nil {
			if transfer.pages != nil || transfer.size > 0 {
				err = transfer.writeBuffered()
			} else {
				_, err = out.WriteString(text)
			}
		}
		if transfer.pages != nil {
			err = errors.Join(err, unix.Munmap(transfer.pages))
		}
		if err := errors.Join(err, out.Close()); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "prefix"+want {
			t.Fatalf("redirected %d bytes: got %d, %v", size, len(got), err)
		}
	}
}

func TestWaylandTextAlongsideAlternateFormats(t *testing.T) {
	for _, alt := range []string{
		"text/markdown", "text/html;charset=utf-8", "text/html;charset=UTF-8",
		"text/csv", "text/tab-separated-values", "image/jpeg", "image/bmp",
	} {
		t.Run(alt, func(t *testing.T) {
			d := &waylandClipboardDevice{active: selectionHistory{id: 0xff000001}}
			offer := &waylandClipboardOffer{device: d}
			offer.SetID(d.active.id)
			d.offers = append(d.offers, offer)
			add := func(mime string) {
				t.Helper()
				data := make([]byte, 4+(len(mime)+4)&^3)
				wl.PutUint32(data, uint32(len(mime)+1))
				copy(data[4:], mime)
				offer.Dispatch(0, -1, data)
				if d.invalid {
					t.Fatal("valid offer marked invalid")
				}
			}
			add(alt)
			if !offer.alternateType || d.selectedOffer().readMIME() != "" {
				t.Fatal("alternate alone cannot provide plain text")
			}
			add(waylandClipboardPlain)
			if d.selectedOffer().readMIME() != waylandClipboardPlain {
				t.Fatal("plain text was ignored")
			}
			add(waylandClipboardUTF8)
			if d.selectedOffer().readMIME() != waylandClipboardUTF8 || !offer.alternateType {
				t.Fatal("expected UTF-8 text and a mixed offer")
			}
			add("x-kde-passwordManagerHint")
			if d.selectedOffer() != nil {
				t.Fatal("sensitive hint must retain helper handling")
			}
		})
	}
}

func TestSupersededWaylandClipboardOffers(t *testing.T) {
	d := &waylandClipboardDevice{selectionEvent: 1}
	d.SetCtx(&wl.Context{})
	d.offers = d.firstOffers[:0]
	event := func(opcode, id uint32) {
		t.Helper()
		var data [4]byte
		wl.PutUint32(data[:], id)
		d.Dispatch(opcode, -1, data[:])
		if d.invalid {
			t.Fatalf("rejected opcode %d for offer %#x", opcode, id)
		}
	}
	const old = 0xff000000
	event(0, old)
	event(1, old)
	event(0, old+1)
	event(3, old+1)
	event(0, old+2)
	event(1, old+2)
	event(0, old+3) // No selection event yet.
	event(1, old+2) // Repeating the same selection keeps that offer live.
	if !d.offers[0].superseded || d.offers[1].superseded || d.offers[2].superseded || d.offers[3].superseded {
		t.Fatal("incorrect superseded offers after regular selection changed")
	}
	d.selectPrimary(true)
	event(3, old+3)
	if !d.offers[1].superseded || d.offers[2].superseded || d.offers[3].superseded {
		t.Fatal("incorrect superseded offers after primary selection changed")
	}
	if offer := d.selectedOffer(); offer == nil || offer.ID() != old+3 {
		t.Fatal("new primary offer lost")
	}
	event(1, 0)
	if !d.offers[2].superseded || d.offers[3].superseded {
		t.Fatal("clearing regular affected primary")
	}
}

// A fragmented short offer must retain the prefix until the producer
// closes its copy of the descriptor, even at the previous selection size.
func TestClipboardPrefixNeedsEOF(t *testing.T) {
	for name, open := range map[string]clipboardOpener{"pipe": openClipboardPipe, "socket": openMediumClipboardStream} {
		t.Run(name, func(t *testing.T) {
			reader, writer, err := open()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(reader) }()
			producer := os.NewFile(uintptr(writer), "producer")
			defer producer.Close()
			if _, err := producer.WriteString("a"); err != nil {
				t.Fatal(err)
			}
			var first [2]byte
			n, err := readAvailableClipboard(t.Context(), reader, first[:])
			if err != nil || n != 1 || first[0] != 'a' {
				t.Fatalf("prefix = %q, %d, %v", first, n, err)
			}
			if _, err := producer.WriteString("b"); err != nil {
				t.Fatal(err)
			}
			if err := producer.Close(); err != nil {
				t.Fatal(err)
			}
			n, err = readAvailableClipboard(t.Context(), reader, first[n:])
			if err != nil || n != 1 || string(first[:]) != "ab" {
				t.Fatalf("full buffer = %q, %d, %v", first, n, err)
			}
			if n, err = readAvailableClipboard(t.Context(), reader, first[:]); !errors.Is(err, io.EOF) || n != 0 {
				t.Fatalf("after close = %d, %v", n, err)
			}
		})
	}
}

func TestWaylandClipboardOfferReuseClearsPriorSelection(t *testing.T) {
	d := &waylandClipboardDevice{selectionEvent: 1}
	d.SetCtx(&wl.Context{})
	const id = 0xff000000
	var data [4]byte
	wl.PutUint32(data[:], id)
	// Start with a slot left by a successful destroy and unregister.
	old := &waylandClipboardOffer{device: d, utf8: true, plain: true, otherType: true, alternateType: true, superseded: true}
	d.Ctx().SetProxy(id, old)
	wl.Unregister(d.Ctx(), old)
	d.firstOffers[0] = old
	d.offers = d.firstOffers[:0]
	d.Dispatch(0, -1, data[:])
	d.Dispatch(1, -1, data[:])
	offer := d.selectedOffer()
	if d.invalid || offer != old || offer.device != d || offer.superseded || offer.alternateType || offer.readMIME() != "" {
		t.Fatal("reissued offer retained MIME or selection state")
	}
	// An in-use ID cannot be issued again, even if storage is available.
	d.Dispatch(0, -1, data[:])
	if !d.invalid || len(d.offers) != 1 || d.offers[0] != offer {
		t.Fatal("duplicate ID replaced the live offer")
	}
}

func TestWaylandCommandPipeDeadline(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	transfer := waylandRead{out: writer, size: 2 << 20}
	if !transfer.mapCommandResult(nil) {
		t.Fatal("missing output mapping")
	}
	defer func() {
		if err := unix.Munmap(transfer.pages); err != nil {
			t.Error(err)
		}
	}()
	if !transfer.pipe {
		t.Fatal("expected mapped pipe transfer")
	}
	// Leave the pipe undrained until the write deadline interrupts vmsplice.
	guard := time.AfterFunc(3*time.Second, func() { _ = reader.Close() })
	defer guard.Stop()
	if err := writer.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := transfer.writeBuffered(); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("blocked transfer returned %v", err)
	}
}
