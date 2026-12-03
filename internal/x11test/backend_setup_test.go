package x11test_test

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestX11BackendsCancelStalledSetup(t *testing.T) {
	t.Setenv("XAUTHORITY", filepath.Join(t.TempDir(), "unused"))
	for _, tc := range []struct {
		name string
		open func(context.Context, env.Runtime) (io.Closer, error)
	}{
		{"screen", func(ctx context.Context, rt env.Runtime) (io.Closer, error) {
			return screen.OpenRuntimeContext(ctx, rt)
		}},
		{"window", func(ctx context.Context, rt env.Runtime) (io.Closer, error) {
			return window.OpenRuntimeContext(ctx, rt)
		}},
		{"input", func(ctx context.Context, rt env.Runtime) (io.Closer, error) {
			return input.OpenRuntimeContext(ctx, rt, 0, 0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { checkCanceledBackendSetup(t, tc.open) })
	}
}

func TestX11BackendsRejectMissingScreenNumber(t *testing.T) {
	t.Setenv("XAUTHORITY", filepath.Join(t.TempDir(), "unused"))
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Skipf("isolated Xvfb unavailable: %v", err)
	}
	t.Cleanup(stop)
	rt := env.FromEnviron([]string{"DISPLAY=" + display + ".12"})
	if backend, err := screen.OpenRuntimeContext(t.Context(), rt); backend != nil || err == nil || !strings.Contains(err.Error(), "missing default screen") {
		t.Fatalf("missing X11 capture screen returned backend %T, err=%v", backend, err)
	}
	if backend, err := window.OpenRuntimeContext(t.Context(), rt); backend != nil || err == nil || !strings.Contains(err.Error(), "missing default screen") {
		t.Fatalf("missing X11 window screen returned backend %T, err=%v", backend, err)
	}
	if backend, err := input.NewXTestBackend(display + ".12"); backend != nil || err == nil || !strings.Contains(err.Error(), "missing default screen") {
		t.Fatalf("missing X11 input screen returned backend %T, err=%v", backend, err)
	}
}

func checkCanceledBackendSetup(t *testing.T, open func(context.Context, env.Runtime) (io.Closer, error)) {
	t.Helper()
	path := testutil.ShortSocketPath(t, "backend-x11") + ":0"
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type opened struct {
		backend io.Closer
		err     error
	}
	results := make(chan opened, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		backend, err := open(ctx, env.FromEnviron([]string{"DISPLAY=" + path}))
		results <- opened{backend, err}
	}()
	peer, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = peer.Close()
		<-done
	}()
	if err := peer.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var setup [12]byte
	if _, err := io.ReadFull(peer, setup[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case result := <-results:
		if result.backend != nil || !errors.Is(result.err, context.Canceled) {
			t.Fatalf("revoked X11 setup returned backend %T, err=%v", result.backend, result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled X11 setup is still waiting for a reply")
	}
	if _, err := io.Copy(io.Discard, peer); err != nil {
		t.Fatalf("canceled X11 setup left a live transport: %v", err)
	}
}
