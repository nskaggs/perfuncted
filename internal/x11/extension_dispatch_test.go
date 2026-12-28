package x11

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/randr"
)

func TestX11RandRDispatchIsConnectionLocal(t *testing.T) {
	t.Setenv("XAUTHORITY", filepath.Join(t.TempDir(), "unused"))
	const eventNumber = 80
	const errorNumber = 150
	first, firstPeer := openSyntheticRandR(t, eventNumber)
	second, secondPeer := openSyntheticRandR(t, eventNumber-1)

	firstEvent := sendSyntheticRandREvent(t, first, firstPeer, eventNumber)
	if _, ok := firstEvent.(randr.ScreenChangeNotifyEvent); !ok {
		t.Errorf("first server's screen change decoded as %T", firstEvent)
	}
	secondEvent := sendSyntheticRandREvent(t, second, secondPeer, eventNumber)
	if _, ok := secondEvent.(randr.NotifyEvent); !ok {
		t.Errorf("second server's notify event decoded as %T", secondEvent)
	}
	var outputErr randr.BadOutputError
	if err := sendSyntheticRandRError(t, first, firstPeer, errorNumber); !errors.As(err, &outputErr) {
		t.Errorf("first server's output error decoded as %T", err)
	}
	var crtcErr randr.BadCrtcError
	if err := sendSyntheticRandRError(t, second, secondPeer, errorNumber); !errors.As(err, &crtcErr) {
		t.Errorf("second server's CRTC error decoded as %T", err)
	}
}

func TestX11SyncJoinsAbortWhenReplyArrivesDuringCancellation(t *testing.T) {
	t.Setenv("XAUTHORITY", filepath.Join(t.TempDir(), "unused"))
	synctest.Test(t, func(t *testing.T) {
		conn, peer := openSyntheticRandR(t, 80)
		started, release := make(chan struct{}), make(chan struct{})
		c := XgbConnection{conn: conn, interrupt: func() {
			close(started)
			<-release
			conn.Abort()
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.SyncContext(ctx) }()
		var request [4]byte
		if _, err := io.ReadFull(peer, request[:]); err != nil || request[0] != 43 {
			t.Fatalf("expected GetInputFocus, got %v, err=%v", request, err)
		}
		cancel()
		<-started
		// Reply to the request after RandR discovery while Abort is blocked.
		reply := [32]byte{1, 0, 2, 0}
		if _, err := peer.Write(reply[:]); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(done) != 0 {
			t.Error("sync returned before its abort finished")
		}
		close(release)
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("sync = %v, want canceled", err)
		}
	})
}

func openSyntheticRandR(t *testing.T, firstEvent byte) (*xgb.Conn, net.Conn) {
	t.Helper()
	client, peer := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = peer.Close() })
	if err := peer.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- answerRandRDiscovery(peer, firstEvent)
	}()
	conn, err := xgb.NewConnNet(client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Abort)
	if err := randr.Init(conn); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	return conn, peer
}

func answerRandRDiscovery(peer net.Conn, firstEvent byte) error {
	var handshake [12]byte
	if _, err := io.ReadFull(peer, handshake[:]); err != nil {
		_ = peer.Close()
		return err
	}
	setup := [40]byte{1, 0, 11, 0, 0, 0, 8, 0}
	xgb.Put32(setup[16:20], 0x3ffff)
	if _, err := peer.Write(setup[:]); err != nil {
		_ = peer.Close()
		return err
	}
	var query [16]byte
	if _, err := io.ReadFull(peer, query[:]); err != nil {
		_ = peer.Close()
		return fmt.Errorf("read RandR query: %w", err)
	}
	if query[0] != 98 || string(query[8:13]) != "RANDR" {
		_ = peer.Close()
		return fmt.Errorf("unexpected RandR query %v", query)
	}
	reply := [32]byte{1, 0, 1, 0, 0, 0, 0, 0, 1, 140, firstEvent, firstEvent + 70}
	_, err := peer.Write(reply[:])
	return err
}

func sendSyntheticRandREvent(t *testing.T, conn *xgb.Conn, peer net.Conn, code byte) xgb.Event {
	t.Helper()
	if err := peer.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	packet := [32]byte{code}
	if _, err := peer.Write(packet[:]); err != nil {
		t.Fatal(err)
	}
	received := make(chan xgb.Event, 1)
	go func() {
		event, _ := conn.WaitForEvent()
		received <- event
	}()
	select {
	case event := <-received:
		return event
	case <-time.After(time.Second):
		t.Fatal("RandR event was not delivered")
		return nil
	}
}

func sendSyntheticRandRError(t *testing.T, conn *xgb.Conn, peer net.Conn, code byte) error {
	t.Helper()
	if err := peer.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	received := make(chan error, 1)
	go func() {
		_, err := randr.GetOutputInfo(conn, 34, 0).Reply()
		received <- err
	}()
	var request [12]byte
	if _, err := io.ReadFull(peer, request[:]); err != nil || request[0] != 140 || request[1] != 9 {
		t.Fatalf("expected RandR GetOutputInfo, got %v, err=%v", request, err)
	}
	packet := [32]byte{0, code, 2, 0}
	if _, err := peer.Write(packet[:]); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-received:
		return err
	case <-time.After(time.Second):
		t.Fatal("RandR error was not matched to its request")
		return nil
	}
}

func TestRandRCurrentModeRefresh(t *testing.T) {
	header := make([]byte, 32)
	xgb.Put16(header[18:], 1)
	xgb.Put16(header[20:], 2)
	for _, tc := range []struct {
		flags uint32
		want  int
	}{{0, 59940}, {randr.ModeFlagInterlace, 119880}, {randr.ModeFlagDoubleScan, 29970}} {
		mode := randr.ModeInfo{Id: 7, DotClock: 148351648, Htotal: 2200, Vtotal: 1125, ModeFlags: tc.flags}
		payload := append(make([]byte, 4+32), mode.Bytes()...)
		r, err := decodeRandRResources(header, payload, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.RefreshMilliHz(7); got != tc.want || r.RefreshMilliHz(8) != 0 {
			t.Fatalf("flags %d: got %d, want %d", tc.flags, got, tc.want)
		}
	}
}
