package diagnostic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

func TestDesktopProbesShareOneX11DisplayCheck(t *testing.T) {
	for _, tc := range []struct {
		name              string
		screenOverride    string
		cancelDuringSetup bool
		wantScreen        string
	}{
		{name: "shared", wantScreen: "x11"},
		{name: "explicit screen backend", screenOverride: "kwin-shot2", wantScreen: "kwin-shot2"},
		{name: "cancel during setup", cancelDuringSetup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var accepted atomic.Int32
			go func() {
				for {
					conn, err := listener.AcceptTCP()
					if err != nil {
						return
					}
					accepted.Add(1)
					if tc.cancelDuringSetup {
						cancel()
					}
					_ = conn.Close()
				}
			}()

			addr, ok := listener.Addr().(*net.TCPAddr)
			if !ok {
				t.Fatalf("expected an X11 fixture TCP address, got %v", listener.Addr())
			}
			display := fmt.Sprintf("127.0.0.1:%d", addr.Port-6000)
			runtime := env.FromEnviron([]string{"DISPLAY=" + display, "PF_SCREEN_BACKEND=" + tc.screenOverride})
			_, results, err := ProbeDesktop(ctx, runtime)
			if tc.cancelDuringSetup {
				if !errors.Is(err, context.Canceled) || accepted.Load() != 1 {
					t.Fatalf("cancelled X11 setup returned error=%v connections=%d", err, accepted.Load())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for surface, wantBackend := range map[string]string{"screen": tc.wantScreen, "window": "x11"} {
				got := results[surface]
				if len(got) != 1 || got[0].Name != wantBackend || got[0].Available || got[0].Selected {
					t.Errorf("%s did not report unavailable backend %q: %+v", surface, wantBackend, got)
				}
			}
			// Screen and window share a setup attempt. Input separately probes XTEST.
			if count := accepted.Load(); count != 2 {
				t.Fatalf("desktop diagnostics opened %d X11 connections, want two", count)
			}
		})
	}
}

func TestDesktopProbesReuseOneWaylandRegistryConnection(t *testing.T) {
	path := testutil.ShortSocketPath(t, "diag-wl")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			accepted.Add(1)
			go serveDiagnosticRegistry(conn)
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, results, err := ProbeDesktop(ctx, env.FromEnviron([]string{"WAYLAND_DISPLAY=" + path}))
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 4 || len(results["output"]) != 1 {
		t.Fatalf("private desktop probes did not finish: %v", results)
	}
	if result := results["output"][0]; result.Available || result.Selected || !strings.Contains(result.Reason, "no wl_output") {
		t.Fatalf("empty registry reported an available output: %+v", result)
	}
	if count := accepted.Load(); count != 1 {
		t.Fatalf("desktop diagnostics opened %d Wayland connections, want one", count)
	}
}

func serveDiagnosticRegistry(conn *net.UnixConn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	var request [12]byte
	for {
		if _, err := io.ReadFull(conn, request[:]); err != nil {
			return
		}
		if wl.Uint32(request[4:8])&0xffff != 0 {
			continue // GetRegistry. An empty registry is a valid response.
		}
		var done [12]byte
		wl.PutUint32(done[:4], wl.Uint32(request[8:]))
		wl.PutUint32(done[4:8], 12<<16)
		if _, err := conn.Write(done[:]); err != nil {
			return
		}
	}
}

func TestProbesRedactDecodedDBusSocketOutsideRuntimeDir(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "private dial endpoint")
	rt := env.FromEnviron([]string{
		"WAYLAND_DISPLAY=missing-pf-wayland",
		"XDG_RUNTIME_DIR=" + t.TempDir(),
		"XDG_SESSION_TYPE=wayland",
		"XDG_CURRENT_DESKTOP=GNOME",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + strings.ReplaceAll(socket, " ", "%20"),
	})
	_, results, err := ProbeDesktop(t.Context(), rt)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range results["screen"] {
		if result.Name == "gnome-native" {
			if !strings.Contains(result.Reason, "dial unix <set>") || strings.Contains(result.Reason, socket) {
				t.Fatalf("GNOME diagnostic exposed the D-Bus socket or lost dial evidence: %+v", result)
			}
			return
		}
	}
	t.Fatal("no GNOME screen probe")
}

func TestEnvironmentFiltersAndRedacts(t *testing.T) {
	t.Parallel()

	got := Environment([]string{
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=wayland-1",
		"XDG_CURRENT_DESKTOP=Sway",
		"XDG_SESSION_TYPE=wayland",
		"XDG_RUNTIME_DIR=/run/user/1000",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus;nonce=synthetic",
		"PF_AUDIT_SECRET=synthetic-secret",
	})

	want := map[string]string{
		"DISPLAY":                  ":0",
		"WAYLAND_DISPLAY":          "wayland-1",
		"XDG_CURRENT_DESKTOP":      "Sway",
		"XDG_SESSION_TYPE":         "wayland",
		"XDG_RUNTIME_DIR":          "<set>",
		"DBUS_SESSION_BUS_ADDRESS": "<set>",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Environment() = %v, want %v", got, want)
	}
}

func TestDiagnosticRedactsPrivateX11Routing(t *testing.T) {
	for _, tc := range []struct {
		display string
		reason  string
		private string
	}{
		{"/synthetic/private-x11:7.1", "cannot connect to /synthetic/private-x11:7.1: dial unix /synthetic/private-x11:7", "/synthetic/private-x11"},
		{"tcp/synthetic-private.example.test:7", "cannot connect to tcp/synthetic-private.example.test:7: dial tcp: lookup synthetic-private.example.test on 127.0.0.1: no such host", "synthetic-private.example.test"},
		{"192.0.2.21:7", "cannot connect to 192.0.2.21:7: dial tcp 192.0.2.21:6007: connection refused", "192.0.2.21"},
	} {
		t.Run(tc.display, func(t *testing.T) {
			environment := []string{"DISPLAY=" + tc.display}
			if got := Environment(environment)["DISPLAY"]; got != "<set>" {
				t.Errorf("display environment = %q, want presence only", got)
			}
			reason := RoutingRedactor(environment)(tc.reason)
			if strings.Contains(reason, tc.private) || !strings.Contains(reason, "cannot connect") {
				t.Errorf("dial reason exposed destination or lost failure category: %q", reason)
			}
		})
	}
}

func TestRedactProbeResultsCopiesAndRedacts(t *testing.T) {
	t.Parallel()

	results := []probe.Result{{
		Name:       "synthetic",
		Reason:     "connect unix:path=/run/user/1000/bus;nonce=secret in /run/user/1000",
		Limitation: "unavailable in /run/user/1000",
	}}
	got := RedactProbeResults(results, []string{
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus;nonce=secret",
		"XDG_RUNTIME_DIR=/run/user/1000",
	})

	if got[0].Reason != "connect <set> in <set>" {
		t.Fatalf("redacted reason = %q, want routing values replaced", got[0].Reason)
	}
	if got[0].Limitation != "unavailable in <set>" {
		t.Fatalf("redacted limitation = %q, want routing values replaced", got[0].Limitation)
	}
	if results[0].Reason == got[0].Reason || results[0].Limitation == got[0].Limitation {
		t.Fatal("RedactProbeResults mutated its input")
	}
}

func TestProbesOfflineEnvironmentRedactsRoutingAndEnumeratesSurfaces(t *testing.T) {
	const address = "unix:path=/unreachable-pf-dbus-bus-privacy-probe"
	// Joining the relative display cleans the directory before %q escapes it.
	const runtimeDir = `/unreachable-pf/"private-runtime"/.`
	rt := env.FromEnviron([]string{"WAYLAND_DISPLAY=missing-pf-wayland", "XDG_RUNTIME_DIR=" + runtimeDir, "DBUS_SESSION_BUS_ADDRESS=" + address, "XDG_CURRENT_DESKTOP=unknown"})
	_, results, err := ProbeDesktop(t.Context(), rt)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"screen", "input", "window", "output"} {
		list, ok := results[name]
		if !ok || len(list) == 0 {
			t.Fatalf("missing %s results: %v", name, results)
		}
		for _, result := range list {
			if strings.Contains(result.Reason, address) || strings.Contains(result.Reason, "private-runtime") {
				t.Fatalf("%s leaked routing value: %+v", name, result)
			}
		}
	}
	if !strings.Contains(results["output"][0].Reason, "socket unreachable") {
		t.Fatalf("lost output failure category: %v", results["output"])
	}
	if len(results) != 4 {
		t.Fatalf("unexpected diagnostic surface: %v", results)
	}
}

func TestRedactProbeResultsEmptyAndNoRoutingValues(t *testing.T) {
	if out := RedactProbeResults(nil, []string{"XDG_RUNTIME_DIR=/secret"}); out != nil {
		t.Fatalf("nil input = %v", out)
	}
	original := []probe.Result{{Name: "ok", Reason: "unrelated failure"}}
	out := RedactProbeResults(original, []string{"XDG_RUNTIME_DIR=", "DBUS_SESSION_BUS_ADDRESS="})
	if len(out) != 1 || out[0].Reason != "unrelated failure" {
		t.Fatalf("unexpected redaction: %v", out)
	}
	out[0].Reason = "changed"
	if original[0].Reason != "unrelated failure" {
		t.Fatal("caller result aliased source")
	}
}
