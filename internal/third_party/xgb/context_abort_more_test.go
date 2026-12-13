package xgb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func fakeXServerSetup(peer net.Conn, status byte, extra []byte) error {
	header := make([]byte, 12)
	if _, err := io.ReadFull(peer, header); err != nil {
		return err
	}
	nameSize := Pad(int(Get16(header[6:8])))
	authSize := Pad(int(Get16(header[8:10])))
	if _, err := io.CopyN(io.Discard, peer, int64(nameSize+authSize)); err != nil {
		return err
	}
	setup := make([]byte, 32)
	setup[0] = status
	Put16(setup[2:4], 11)
	Put16(setup[4:6], 0)
	Put16(setup[6:8], 6)
	Put32(setup[12:16], 0x1000000)
	Put32(setup[16:20], 0x3ffff)
	if status == 0 {
		setup[1] = byte(len(extra))
		copy(setup[8:], extra)
	}
	_, err := peer.Write(setup)
	return err
}

func TestHandshakeContextSuccessAndAuthenticationFailure(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status byte
		want   string
	}{
		{"success", 1, ""}, {"auth-denied", 0, "authentication refused"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			left, right := net.Pipe()
			defer left.Close()
			defer right.Close()
			result := make(chan error, 1)
			go func() { result <- fakeXServerSetup(right, tt.status, []byte("not authorized")) }()
			conn := &Conn{conn: left}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := conn.handshakeContext(ctx, nil, nil)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if len(conn.SetupBytes) != 32 {
					t.Fatal("setup bytes missing")
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %s, got %v", tt.want, err)
			}
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("fake X server setup blocked")
			}
		})
	}
}

func TestContextConstructorOnIsolatedX11(t *testing.T) {
	if os.Getenv("PF_X11_OBSERVATION_INTEGRATION") != "1" {
		t.Skip("requires Xvfb")
	}
	ctx, cancel := context.WithCancel(context.Background())
	c, err := NewConnDisplayContext(ctx, os.Getenv("DISPLAY"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.SetupBytes) < 24 {
		t.Fatal("setup missing")
	}
	cancel()
	waitAbortDone(t, c)
	c.Abort()
}

func TestContextConstructorInvalidDisplay(t *testing.T) {
	if _, err := NewConnDisplayContext(context.Background(), "no-display"); err == nil {
		t.Fatal("accepted invalid display")
	}
	if _, err := NewConnDisplayContext(context.Background(), ":not-a-number"); err == nil {
		t.Fatal("accepted malformed display")
	}
}

func TestAbortNilAndUninitializedConnection(t *testing.T) {
	(*Conn)(nil).Abort()
	c := &Conn{}
	c.Abort()
	c.Abort()
	if c.stopAbort != nil {
		t.Fatal("unexpected cancellation registration")
	}
}

func TestHandshakeContextCanceledBeforeConnection(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &Conn{conn: a}
	if err := c.handshakeContext(ctx, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

type cancelAfterSetupRead struct {
	net.Conn
	cancel context.CancelFunc
	reads  int
}

func (c *cancelAfterSetupRead) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.reads++
	if c.reads == 2 && n > 0 {
		c.cancel()
	}
	return n, err
}
func TestHandshakeContextCancelImmediatelyAfterSetup(t *testing.T) {
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- fakeXServerSetup(right, 1, nil) }()
	wrapped := &cancelAfterSetupRead{Conn: left, cancel: cancel}
	c := &Conn{conn: wrapped}
	if err := c.handshakeContext(ctx, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("late setup cancellation: %v", err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("fake X server blocked")
	}
}

func TestInlineRootSetupDrainsOnlyDeclaredFrame(t *testing.T) {
	// Start at the fixed body following the eight-byte setup prefix.
	const first = 32 + 4 + 8
	const second = first + 40 + 8 + 2*24
	body := make([]byte, second+40+8192)
	Put32(body[4:], 0x1000000)
	Put32(body[8:], 0x3ffff)
	Put16(body[16:], 3)
	Put16(body[18:], 4095)
	body[20], body[21] = 2, 1
	body[26], body[27] = 8, 255
	body[first+39] = 1
	Put16(body[first+40+2:], 2)
	Put32(body[second:], 173)
	Put16(body[second+20:], 1280)
	Put16(body[second+22:], 960)
	body[second+38] = 24

	open := func(data []byte) *Conn {
		return &Conn{DefaultScreen: 1, RootHeader: new([40]byte),
			inlineReader: bufio.NewReaderSize(bytes.NewReader(data), 128)}
	}
	c := open(append(body, 89))
	if err := c.readRootSetup(len(body)); err != nil {
		t.Fatal(err)
	}
	if got := c.MaximumRequestLength(); got != 4095 {
		t.Fatalf("request limit overwritten by root header: %d", got)
	}
	if c.RootKeycodes != [2]byte{8, 255} {
		t.Fatalf("keycodes overwritten by root header: %v", c.RootKeycodes)
	}
	if !bytes.Equal(c.RootHeader[:], body[second:second+40]) ||
		c.setupResourceIdBase != 0x1000000 || c.setupResourceIdMask != 0x3ffff {
		t.Fatal("incorrect screen or resource IDs")
	}
	if next, err := c.inlineReader.ReadByte(); err != nil || next != 89 {
		t.Fatalf("following frame byte = %d, %v", next, err)
	}
	for _, size := range []int{31, first - 1, first + 39, first + 47, second - 1, second + 39} {
		if err := open(body).readRootSetup(size); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("declared length %d: %v", size, err)
		}
	}
	if err := open(body[:len(body)-1]).readRootSetup(len(body)); err == nil {
		t.Fatal("accepted truncated visual tail")
	}
}

func TestBufferedAuthorityRecords(t *testing.T) {
	path := t.TempDir() + "/Xauthority"
	t.Setenv("XAUTHORITY", path)
	record := func(family uint16, addr, display, protocol, cookie string) string {
		b := binary.BigEndian.AppendUint16(nil, family)
		for _, field := range []string{addr, display, protocol, cookie} {
			b = binary.BigEndian.AppendUint16(b, uint16(len(field)))
			b = append(b, field...)
		}
		return string(b)
	}
	read := func(records string) (string, []byte, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(records), 0600); err != nil {
			t.Fatal(err)
		}
		return readAuthority("host", "23", make([]byte, 0, 16))
	}
	full := strings.Repeat("x", 256)
	skip := record(256, full, "23", "other", "skip") + record(256, "host", "24", full, "skip") + record(0, "host", "23", "other", "skip")
	exact := record(256, "host", "23", "exact", "first")
	wild := record(65535, "elsewhere", "", "wild", full)
	// Put a record boundary one byte before a refill. Both a complete
	// family word and a truncated one must preserve their usual meaning.
	edge := record(0, full, full, full, full[:245])
	for _, tc := range []struct{ records, name, cookie string }{
		{skip + exact + wild, "exact", "first"},
		{edge + exact, "exact", "first"},
		{edge + wild, "wild", full},
		{skip + wild + exact, "wild", full},
		{record(256, "host", "", "local", "") + exact, "local", ""},
	} {
		name, data, err := read(tc.records)
		if err != nil || name != tc.name || string(data) != tc.cookie {
			t.Fatalf("want %q with %d bytes, got %q with %d bytes, err=%v", tc.name, len(tc.cookie), name, len(data), err)
		}
	}
	for _, tc := range []struct {
		records string
		want    error
	}{
		{skip, io.EOF},
		{skip + "\x01", io.ErrUnexpectedEOF},
		{edge + "\x01", io.ErrUnexpectedEOF},
		{exact[:len(exact)-1], io.ErrUnexpectedEOF},
	} {
		if _, _, err := read(tc.records); !errors.Is(err, tc.want) {
			t.Fatalf("read error %v, want %v", err, tc.want)
		}
	}
	if _, _, err := read(record(256, "other", "24", "other", full+"x") + exact); err == nil || err.Error() != "bytes too long for buffer" {
		t.Fatalf("oversize skipped field: %v", err)
	}
}

func TestInlineCloseBeforeEventDrain(t *testing.T) {
	socket, server := net.Pipe()
	defer socket.Close()
	if err := server.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	c, err := postNewConn(&Conn{conn: socket, inlineResponses: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Abort()

	// A caller draining after Close must not hold the writer lock while
	// waiting for the final checked request to be sent.
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		var request [4]byte
		if _, err := io.ReadFull(server, request[:]); err != nil {
			done <- err
			return
		}
		if request[0] != 43 || Get16(request[2:]) != 1 {
			done <- errors.New("expected final GetInputFocus")
			return
		}
		var reply [32]byte
		reply[0] = 1
		Put16(reply[2:], 1)
		_, err := server.Write(reply[:])
		done <- err
	}()

	c.Close()
	if event, xerr := c.WaitForEvent(); event != nil || xerr != nil {
		t.Fatalf("event after close = %v, %v", event, xerr)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewId(); !errors.Is(err, io.EOF) {
		t.Fatalf("NewId after close = %v", err)
	}
}

func TestSerialSetupReadAhead(t *testing.T) {
	checkSetupReadAhead(t, 80, false)
	checkSetupReadAhead(t, 80, true)
	checkSetupReadAhead(t, 80+24*512, false)
	checkSetupReadAhead(t, 80+24*512, true)
}

func checkSetupReadAhead(t *testing.T, setup int, inline bool) {
	t.Setenv("XAUTHORITY", os.DevNull)
	display := t.TempDir() + "/X:71"
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: display, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	deadline := time.Now().Add(2 * time.Second)
	if err := l.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		peer, err := l.AcceptUnix()
		if err != nil {
			result <- err
			return
		}
		defer peer.Close()
		err = sendSetupAndSplitEvent(peer, deadline, setup)
		if err == nil && !inline {
			// Cancel only after the next request arrives. Keep the peer open
			// so only the reader can end the blocked exchange.
			var request [4]byte
			if _, err = io.ReadFull(peer, request[:]); err == nil {
				cancel()
				if _, err = peer.Read(request[:]); err == io.EOF {
					err = nil
				} else if err == nil {
					err = errors.New("request after cancellation")
				}
			}
		}
		result <- err
	}()
	if inline {
		c, err := NewConnDisplayInlineRootContext(ctx, display, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Abort()
		stop := context.AfterFunc(ctx, c.Abort)
		defer stop()
		if root := Get32(c.RootHeader[:]); root != 173 {
			t.Fatalf("unexpected root %d", root)
		}
		var replies [1]InlineReply
		if !c.ReadInlineBatch([]byte{43, 0, 1, 0}, replies[:]) || replies[0].Err != nil || Get16(replies[0].Header[2:]) != 1 {
			t.Fatalf("unexpected inline reply %+v", replies[0])
		}
	} else {
		r, err := OpenSerialReader(ctx, display)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if r.RootWindow() != 173 {
			t.Fatalf("unexpected root %d", r.RootWindow())
		}
		reply, err := r.ReadReply(ctx, []byte{43, 0, 1, 0})
		if err != nil || len(reply) != 32 || Get16(reply[2:]) != 1 {
			t.Fatalf("unexpected reply %x, %v", reply, err)
		}
		if _, err := r.ReadReply(ctx, []byte{43, 0, 1, 0}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled serial reply returned %v", err)
		}
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func sendSetupAndSplitEvent(peer net.Conn, deadline time.Time, setup int) error {
	if err := peer.SetDeadline(deadline); err != nil {
		return err
	}
	var request [12]byte
	if _, err := io.ReadFull(peer, request[:]); err != nil {
		return err
	}
	wire := make([]byte, setup+32+32)
	wire[0], wire[2], wire[28] = 1, 11, 1
	Put16(wire[6:], uint16((setup-8)/4))
	Put32(wire[40:], 173)
	wire[setup] = 34 // MappingNotify
	wire[setup+32], wire[setup+34] = 1, 1
	if _, err := peer.Write(wire[:setup+5]); err != nil {
		return err
	}
	if _, err := io.ReadFull(peer, request[:4]); err != nil {
		return err
	}
	_, err := peer.Write(wire[setup+5:])
	return err
}

func TestInlineEventRetainsSetupReadAhead(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	defer client.Close()
	prefix := []byte{34, 0, 0, 0, 1} // first five bytes of MappingNotify
	reader := bufio.NewReader(bytes.NewReader(prefix))
	if _, err := reader.Peek(len(prefix)); err != nil {
		t.Fatal(err)
	}
	c, err := postNewConn(&Conn{conn: client, inlineResponses: true, inlineReader: reader})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Abort()
	if c.inlineReader.Buffered() != len(prefix) {
		t.Fatal("lost partial event buffered alongside setup")
	}
	if got, err := c.inlineReader.Peek(len(prefix)); err != nil || !bytes.Equal(got, prefix) {
		t.Fatalf("buffered event prefix = %x, %v", got, err)
	}
}

func TestHandshakeCancelDuringBackendInitialization(t *testing.T) {
	t.Run("local", func(t *testing.T) { checkInitCancellation(t, nil) })
	t.Run("declined", func(t *testing.T) { checkInitCancellation(t, func(context.Context, func()) bool { return false }) })
	t.Run("bound", func(t *testing.T) {
		registered := false
		checkInitCancellation(t, func(ctx context.Context, interrupt func()) bool {
			registered = true
			context.AfterFunc(ctx, interrupt)
			return true
		})
		if !registered {
			t.Fatal("backend interrupt was not registered")
		}
	})
}

func checkInitCancellation(t *testing.T, bind AbortBinder) {
	t.Helper()
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	result := make(chan error, 1)
	go func() { result <- fakeXServerSetup(right, 1, nil) }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c := &Conn{conn: left, inlineResponses: true, replyOnly: true}
	initialized := false
	err := c.handshakeContext(ctx, bind, func(conn *Conn) error {
		initialized = true
		cancel()
		select {
		case <-conn.doneRead:
		case <-time.After(time.Second):
			t.Fatal("setup cancellation did not abort the initialized connection")
		}
		return nil
	})
	if !initialized || !errors.Is(err, context.Canceled) {
		t.Fatalf("initialized=%v, err=%v", initialized, err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	waitAbortDone(t, c)
}

func TestInlineEventRejectsReplyWithoutCookie(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	var reply [32]byte
	reply[0] = 1
	Put16(reply[2:], 1)
	reader := bufio.NewReader(bytes.NewReader(reply[:]))
	c, err := postNewConn(&Conn{conn: client, inlineResponses: true, inlineReader: reader})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Abort()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if event, xerr := c.WaitForEvent(); event != nil || xerr != nil {
			t.Errorf("unexpected event or error: %v, %v", event, xerr)
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("inline reader waited for a cookie with no writer")
	}
	waitAbortDone(t, c)
}
