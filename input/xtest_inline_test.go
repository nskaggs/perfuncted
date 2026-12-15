package input

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

func TestXTestInlineCancel(t *testing.T) {
	t.Run("location", func(t *testing.T) {
		testXTestInlineCancel(t, func(ctx context.Context, backend *XTestBackend) error {
			x, y, err := backend.PointerLocation(ctx)
			if x != 0 || y != 0 {
				return errors.New("canceled request returned a pointer location")
			}
			return err
		})
	})
	t.Run("observation", func(t *testing.T) {
		testXTestInlineCancel(t, func(ctx context.Context, backend *XTestBackend) error {
			observation, err := backend.ObservePointer(ctx)
			if observation != (PointerObservation{}) {
				return errors.New("canceled request returned a pointer observation")
			}
			return err
		})
	})
}

func testXTestInlineCancel(t *testing.T, readPointer func(context.Context, *XTestBackend) error) {
	t.Helper()
	dir := testutil.ShortSocketDir(t)
	t.Setenv("XAUTHORITY", filepath.Join(dir, "unused"))
	display := filepath.Join(dir, "x:0")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: display, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	requestSeen := make(chan error, 1)
	stalled := make(chan struct{})
	defer close(stalled)
	go func() {
		peer, err := listener.AcceptUnix()
		if err != nil {
			requestSeen <- err
			return
		}
		defer peer.Close()
		if err := peer.SetDeadline(time.Now().Add(time.Second)); err != nil {
			requestSeen <- err
			return
		}
		var handshake [12]byte
		if _, err := io.ReadFull(peer, handshake[:]); err != nil {
			requestSeen <- err
			return
		}
		setup := [40]byte{1, 0, 11, 0, 0, 0, 8, 0}
		xgb.Put32(setup[16:], 0x3ffff)
		if _, err := peer.Write(setup[:]); err != nil {
			requestSeen <- err
			return
		}
		var request [8]byte
		_, err = io.ReadFull(peer, request[:])
		if err == nil && (request[0] != 38 || xgb.Get32(request[4:]) != 1) {
			err = errors.New("wrong checked pointer request")
		}
		requestSeen <- err
		<-stalled
	}()
	connection, err := x11.OpenInlineWithSetup(t.Context(), display, func(*x11.XgbConnection) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Abort()
	backend := &XTestBackend{conn: connection, root: 1}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- readPointer(ctx, backend)
	}()
	if err := <-requestSeen; err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not wake the stalled pointer read")
	}
}
