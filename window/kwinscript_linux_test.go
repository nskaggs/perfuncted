//go:build linux

package window

import (
	"context"
	"errors"
	"flag"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
)

func BenchmarkKWinMoveAction(b *testing.B) {
	for b.Loop() {
		_ = kwinMoveAction(100, 200)
	}
}

func TestKWinStartupPinsCompositorOwner(t *testing.T) {
	_, provider := newSyntheticKWinManager(t)
	path := filepath.Join(testutil.ShortSocketDir(t), "wayland")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	ctx := context.Background()
	foreignSocket := strings.TrimPrefix(provider.busAddress, "unix:path=")
	if manager := openKWinPeer(ctx, provider.busAddress, foreignSocket); manager != nil {
		_ = manager.Close()
		t.Fatal("accepted a socket owned by the D-Bus daemon instead of the compositor")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if manager := openKWinPeer(canceled, provider.busAddress, path); manager != nil {
		_ = manager.Close()
		t.Fatal("canceled probe authenticated a compositor owner")
	}

	startup, stopStartup := context.WithTimeout(ctx, time.Second)
	defer stopStartup()
	backend, err := OpenRuntimeContext(contextutil.WithKWinWindowReadStartup(startup), env.FromEnviron([]string{
		"WAYLAND_DISPLAY=" + path,
		"XDG_CURRENT_DESKTOP=KDE",
		"DBUS_SESSION_BUS_ADDRESS=" + provider.busAddress,
	}))
	if err != nil {
		t.Fatalf("open KWin inventory backend: %v", err)
	}
	defer backend.Close()
	manager, ok := backend.(*KWinScriptManager)
	if !ok {
		t.Fatalf("inventory backend = %T, want *KWinScriptManager", backend)
	}
	if want := provider.conn.Names()[0]; manager.serviceDestination() != want {
		t.Fatalf("desktop destination = %q, want %q", manager.serviceDestination(), want)
	}
	if reply, err := provider.conn.ReleaseName(kwinScriptSvc); err != nil || reply != dbus.ReleaseNameReplyReleased {
		t.Fatalf("release compositor well-known name: %v, %v", reply, err)
	}
	if err := manager.Sync(ctx); err != nil {
		t.Fatalf("legacy introspection lost the authenticated unique owner: %v", err)
	}
	const id = "{79b0315b-113d-4666-91cb-416fcaac5c9c}"
	const incomplete = "{79b0315b-113d-4666-91cb-416fcaac5c9d}"
	err = provider.conn.ExportMethodTable(map[string]any{
		"getWindowInfo": func(requested string) (map[string]dbus.Variant, *dbus.Error) {
			if requested != id && requested != incomplete {
				return nil, dbus.MakeFailedError(errors.New("unexpected window ID"))
			}
			fields := map[string]dbus.Variant{
				"uuid": dbus.MakeVariant(requested), "caption": dbus.MakeVariant("Authenticated"),
				"type": dbus.MakeVariant(int32(0)), "x": dbus.MakeVariant(-2.75),
				"y": dbus.MakeVariant(int32(3)), "width": dbus.MakeVariant(int32(30)),
				"height": dbus.MakeVariant(int32(40)),
				"pid":    dbus.MakeVariant(int32(42)), "resourceName": dbus.MakeVariant("editor"),
			}
			if requested == id {
				fields["resourceClass"] = dbus.MakeVariant("Editor")
			}
			return fields, nil
		},
	}, "/KWin", kwinScriptSvc)
	if err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	provider.listOverride = `[{"id":"` + id + `","title":"Script caption","x":-2.75,"y":3,"width":30,"height":40,"client_geometry":[-2.75,5.5,30,37.5]}]`
	provider.mu.Unlock()
	info, err := manager.GeometryInfoByID(ctx, id)
	if err != nil || info.NativeID != id || info.Title != "Authenticated" ||
		info.X != -2 || info.Y != 3 || info.W != 30 || info.H != 40 ||
		info.FrameGeometry != (Geometry{X: -2.75, Y: 3, W: 30, H: 40}) ||
		info.ClientGeometry != (Geometry{X: -2.75, Y: 5.5, W: 30, H: 37.5}) || info.CoordinateUnits != "logical" {
		t.Fatalf("authenticated geometry = %+v, %v", info, err)
	}
	provider.mu.Lock()
	provider.listOverride = `[{"id":"` + id + `","x":-2.25,"y":3,"width":30,"height":40,"client_geometry":[-2.25,5.5,30,37.5]}]`
	provider.mu.Unlock()
	info, err = manager.GeometryInfoByID(ctx, id)
	if err != nil || info.X != -2 || info.FrameGeometry.X != -2.75 || info.ClientGeometry.Available() {
		t.Fatalf("moved window mixed observations: %+v, %v", info, err)
	}
	provider.mu.Lock()
	provider.noCallback = true
	provider.mu.Unlock()
	bounded, stop := context.WithTimeout(ctx, time.Second)
	info, err = manager.GeometryInfoByID(bounded, id)
	stop()
	if err != nil || info.X != -2 || info.FrameGeometry.X != -2.75 || info.ClientGeometry.Available() {
		t.Fatalf("stalled script discarded native geometry: %+v, %v", info, err)
	}
	cancelable, cancelRead := context.WithCancel(ctx)
	provider.mu.Lock()
	provider.noCallback = false
	provider.afterLoad = cancelRead
	provider.mu.Unlock()
	info, err = manager.GeometryInfoByID(cancelable, id)
	cancelRead()
	provider.mu.Lock()
	provider.afterLoad = nil
	provider.mu.Unlock()
	if !errors.Is(err, context.Canceled) || info != (Info{}) {
		t.Fatalf("canceled read returned geometry: %+v, %v", info, err)
	}
	owner := provider.conn.Names()[0]
	info, err = manager.GeometryMutationInfoByID(ctx, id)
	if err != nil || info.NativeID != id || info.PID != 42 || info.AppID != "editor" ||
		info.Class != "Editor" || info.KWinOwner != owner {
		t.Fatalf("authenticated mutation identity = %+v, %v", info, err)
	}
	provider.mu.Lock()
	provider.listOverride = `[{"id":"` + incomplete + `","title":"Script snapshot","app_id":"other","class":"Other","pid":50}]`
	provider.mu.Unlock()
	info, err = manager.GeometryMutationInfoByID(ctx, incomplete)
	if err != nil || info.NativeID != incomplete || info.PID != 50 || info.AppID != "other" ||
		info.Class != "Other" || info.KWinOwner != owner {
		t.Fatalf("script fallback identity = %+v, %v", info, err)
	}
	if _, err := manager.GeometryMutationInfoByID(canceled, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled mutation identity lookup returned %v", err)
	}
}

// A service registered under KWin's bus name may deny introspection or
// disappear before a client creates its manager. Neither case grants
// authority to execute desktop automation scripts.
func TestKWinManagerConstructorRejectsDeniedOrRevokedPrivateService(t *testing.T) {
	_, provider := newSyntheticKWinManager(t)
	if err := provider.conn.Export(deniedKWinIntrospection{}, kwinScriptPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		t.Fatal(err)
	}
	manager, err := NewKWinScriptManagerForBusContext(context.Background(), provider.busAddress)
	if manager != nil {
		_ = manager.Close()
		t.Fatal("denied private introspection created KWin manager")
	}
	if err == nil || !strings.Contains(err.Error(), "synthetic private scripting introspection denied") {
		t.Fatalf("introspection failure lost or authorized: %v", err)
	}
	reply, err := provider.conn.ReleaseName(kwinScriptSvc)
	if err != nil || reply != dbus.ReleaseNameReplyReleased {
		t.Fatalf("release KWin service: %v %v", reply, err)
	}
	manager, err = NewKWinScriptManagerForBusContext(context.Background(), provider.busAddress)
	if manager != nil {
		_ = manager.Close()
		t.Fatal("revoked KWin service created manager")
	}
	if err == nil || !strings.Contains(err.Error(), "KWin Scripting not on session bus") {
		t.Fatalf("revoked scripting service not rejected: %v", err)
	}
}

func TestKWinScriptStagingFailureRemovesPrivateFile(t *testing.T) {
	const childEnv = "PF_TEST_KWIN_FILE_SIZE_LIMIT"
	if os.Getenv(childEnv) == "1" {
		signal.Ignore(syscall.SIGXFSZ)
		var original syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &original); err != nil {
			t.Fatal(err)
		}
		limited := original
		limited.Cur = 0
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limited); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &original); err != nil {
				t.Errorf("restore file size limit: %v", err)
			}
		}()
		path, err := writeKWinScript(func(f *os.File) (int, error) {
			return f.WriteString("callDBus('org.kde.private', '/', 'org.kde.private', 'ReportWindows', 'private');")
		})
		if path != "" || !errors.Is(err, syscall.EFBIG) || !strings.Contains(err.Error(), "write temp file") {
			t.Fatalf("quota failure returned path %q, err %v", path, err)
		}
		entries, err := os.ReadDir(os.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("failed script staging retained private artifacts: %v", entries)
		}
		return
	}

	dir := t.TempDir()
	args := []string{"-test.run=^TestKWinScriptStagingFailureRemovesPrivateFile$"}
	if coverageDir := flag.Lookup("test.gocoverdir"); coverageDir != nil && coverageDir.Value.String() != "" {
		args = append(args, "-test.gocoverdir="+coverageDir.Value.String())
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), childEnv+"=1", "TMPDIR="+dir)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated quota test failed: %v\n%s", err, output)
	}
}

// A KWin script can invoke the one-shot callback more than once. The callback
// handler must not block the D-Bus dispatch thread or replace the first result
// with a later, potentially unrelated window observation.
func TestKWinScriptReceiverIgnoresDuplicateCallbacksWithoutBlocking(t *testing.T) {
	receiver := &pfReceiver{ch: make(chan string, 1), owner: ":1.10"}
	if err := receiver.ReportWindows(":1.11", `{"id":"untrusted"}`); err == nil {
		t.Fatal("accepted callback from a different D-Bus peer")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := receiver.ReportWindows(":1.10", `{"id":"first"}`); err != nil {
			t.Errorf("first report returned D-Bus error: %v", err)
		}
		if err := receiver.ReportWindows(":1.10", `{"id":"second"}`); err != nil {
			t.Errorf("duplicate report returned D-Bus error: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("duplicate callback blocked the D-Bus dispatch path")
	}
	select {
	case got := <-receiver.ch:
		if got != `{"id":"first"}` {
			t.Fatalf("duplicate overwrote first response: %q", got)
		}
		if receiver.owner != ":1.10" {
			t.Fatalf("duplicate overwrote first sender: %q", receiver.owner)
		}
	default:
		t.Fatal("first callback was dropped")
	}
	select {
	case got := <-receiver.ch:
		t.Fatalf("duplicate enqueued extra callback: %q", got)
	default:
	}
}

func TestKWinRunScriptReportsTemporaryScriptCleanupFailure(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	manager, provider := newSyntheticKWinManager(t)
	provider.mu.Lock()
	provider.replaceLoadedScriptPath = true
	provider.mu.Unlock()

	result, err := manager.ActiveTitle(context.Background())
	if result != "Editor" {
		t.Fatalf("script result = %q, want callback result despite cleanup failure", result)
	}
	if !errors.Is(err, syscall.ENOTEMPTY) || !strings.Contains(err.Error(), "remove temp script") {
		t.Fatalf("script error = %v, want surfaced temp-script cleanup failure", err)
	}
}

func TestKWinRunScriptJoinsCleanupErrorsAfterBusDisconnect(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	provider.mu.Lock()
	provider.closeClientConnOnStart = manager.conn
	provider.mu.Unlock()

	result, err := manager.ActiveTitle(context.Background())
	if result != "" {
		t.Fatalf("script result = %q, want no result after D-Bus disconnect", result)
	}
	if err == nil || !strings.Contains(err.Error(), "unloadScript") {
		t.Fatalf("script error = %v, want start and cleanup failures joined", err)
	}
}

// Failed startup releases the operation's callback and script registration
// and leaves the connection usable.
func TestKWinFailedScriptStartupUnloadsAndAllowsRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		configure                          func(*syntheticKWinScriptService)
		want                               string
		wantLoads, wantStarts, wantUnloads int
	}{
		{"load rejected", func(s *syntheticKWinScriptService) { s.failLoad = true }, "loadScript", 0, 0, 0},
		{"start rejected", func(s *syntheticKWinScriptService) { s.failStart = true }, "start", 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, provider := newSyntheticKWinManager(t)
			provider.mu.Lock()
			tc.configure(provider)
			provider.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			title, err := manager.ActiveTitle(ctx)
			if title != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("failed script returned window title %q error %v", title, err)
			}
			provider.mu.Lock()
			loads, starts, unloads, path := provider.loadCount, provider.startCount, provider.unloadCount, provider.loadedPath
			provider.failLoad = false
			provider.failStart = false
			provider.mu.Unlock()
			if loads != tc.wantLoads || starts != tc.wantStarts || unloads != tc.wantUnloads {
				t.Fatalf("failed script resource lifecycle loads=%d starts=%d unloads=%d, want %d,%d,%d", loads, starts, unloads, tc.wantLoads, tc.wantStarts, tc.wantUnloads)
			}
			if path != "" {
				if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("failed script left temporary JS file at %q: %v", path, statErr)
				}
			}
			recovered, err := manager.ActiveTitle(ctx)
			if err != nil || recovered != "Editor" {
				t.Fatalf("failed start poisoned subsequent authorized query: %q %v", recovered, err)
			}
			provider.mu.Lock()
			finalLoads, finalUnloads := provider.loadCount, provider.unloadCount
			provider.mu.Unlock()
			if finalLoads != tc.wantLoads+1 || finalUnloads != tc.wantUnloads+1 {
				t.Fatalf("successful retry leaked scripts: loads=%d unloads=%d", finalLoads, finalUnloads)
			}
		})
	}
}

func TestKWinCanceledLoadReplyUnloadsPossiblyRegisteredScript(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	registered, releaseReply := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(releaseReply) })
	provider.mu.Lock()
	provider.afterLoad = func() {
		close(registered)
		<-releaseReply
	}
	provider.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := manager.ActiveTitle(ctx)
		result <- err
	}()
	select {
	case <-registered:
	case <-time.After(3 * time.Second):
		t.Fatal("provider did not register the script")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled script load returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("script load stayed blocked on provider reply")
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.startCount != 0 || provider.unloadCount != 1 || provider.unloadedPlugin != provider.plugin {
		t.Fatalf("registration was not retired: starts=%d unloads=%d loaded=%q unloaded=%q",
			provider.startCount, provider.unloadCount, provider.plugin, provider.unloadedPlugin)
	}
}

func TestKWinScriptTemporaryDirectoryFailureAllowsRecovery(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	original := os.Getenv("TMPDIR")
	t.Cleanup(func() {
		if original == "" {
			_ = os.Unsetenv("TMPDIR")
		} else {
			_ = os.Setenv("TMPDIR", original)
		}
	})
	blocker := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(blocker, []byte("must remain untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", filepath.Join(blocker, "bad-temporary-scripts"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if title, err := manager.ActiveTitle(ctx); title != "" || err == nil || !strings.Contains(err.Error(), "temp file") {
		t.Fatalf("inaccessible script temporary directory granted window metadata: %q %v", title, err)
	}
	if data, err := os.ReadFile(blocker); err != nil || string(data) != "must remain untouched" {
		t.Fatalf("failed script modified foreign path: %q %v", data, err)
	}
	provider.mu.Lock()
	loads, starts := provider.loadCount, provider.startCount
	provider.mu.Unlock()
	if loads != 0 || starts != 0 {
		t.Fatalf("script executed without safely staged file: loads=%d starts=%d", loads, starts)
	}
	if err := os.Setenv("TMPDIR", original); err != nil {
		t.Fatal(err)
	}
	recovered, err := manager.ActiveTitle(ctx)
	if err != nil || recovered != "Editor" {
		t.Fatalf("failed staging leaked D-Bus registration: %q %v", recovered, err)
	}
}

func TestKWinScriptingConstructorRejectsUntrustedIntrospection(t *testing.T) {
	_, provider := newSyntheticKWinManager(t)
	if err := provider.conn.Export(syntheticAbsentKWinIntrospection{}, kwinScriptPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		t.Fatal(err)
	}
	manager, err := NewKWinScriptManagerForBusContext(context.Background(), provider.busAddress)
	if manager != nil || err == nil || !strings.Contains(err.Error(), "interface absent") {
		if manager != nil {
			_ = manager.Close()
		}
		t.Fatalf("untrusted service introspection was accepted: %v, %v", manager, err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	manager, err = NewKWinScriptManagerForBusContext(canceled, provider.busAddress)
	if manager != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled constructor reached session bus: %v %v", manager, err)
	}
}
