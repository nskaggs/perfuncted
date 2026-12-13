package xgb

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

func TestMixedWritesPreserveSequenceAndCloseFence(t *testing.T) {
	t.Run("queued", func(t *testing.T) { testMixedWritesPreserveSequenceAndCloseFence(t, false, false) })
	t.Run("inline", func(t *testing.T) { testMixedWritesPreserveSequenceAndCloseFence(t, true, false) })
	t.Run("batch", func(t *testing.T) { testMixedWritesPreserveSequenceAndCloseFence(t, false, true) })
}

func testMixedWritesPreserveSequenceAndCloseFence(t *testing.T, inline, batch bool) {
	t.Helper()
	client, server := net.Pipe()
	defer server.Close()
	if err := server.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := postNewConn(&Conn{conn: client, replyOnly: inline, inlineResponses: inline, setupResourceIdMask: 0x3ffff})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Abort()
	serverResult := make(chan error, 1)
	go func() {
		for index, opcode := range []byte{43, 38, 38, 43, 43} {
			var request [4]byte
			if _, err := io.ReadFull(server, request[:]); err != nil {
				serverResult <- err
				return
			}
			if request[0] != opcode {
				serverResult <- errors.New("request arrived out of order")
				return
			}
			if opcode == 38 {
				var root [4]byte
				if _, err := io.ReadFull(server, root[:]); err != nil {
					serverResult <- err
					return
				}
			}
			var reply [32]byte
			reply[0] = 1
			if opcode == 38 {
				reply[1] = 1
			}
			Put16(reply[2:], uint16(index+1))
			if _, err := server.Write(reply[:]); err != nil {
				serverResult <- err
				return
			}
		}
		serverResult <- nil
	}()
	first := conn.NewCookie(true, true)
	conn.NewRequest([]byte{43, 0, 1, 0}, first)
	if reply, err := first.Reply(); err != nil || Get16(reply[2:]) != 1 {
		t.Fatalf("queued reply %v: %v", reply, err)
	}
	if batch {
		pair := conn.NewCheckedReplyBatch(2)
		conn.NewRequestBatch([]byte{38, 0, 2, 0, 0, 0, 0, 0, 38, 0, 2, 0, 0, 0, 0, 0}, pair)
		for i := 1; i >= 0; i-- {
			if reply, err := pair.Cookie(i).Reply(); err != nil || len(reply) < 4 || Get16(reply[2:]) != uint16(i+2) {
				t.Fatalf("batch reply %d: %v, %v", i, reply, err)
			}
		}
	} else {
		second := conn.NewCookie(true, true)
		conn.WriteCheckedRequest([]byte{38, 0, 2, 0, 0, 0, 0, 0}, second)
		if reply, err := second.Reply(); err != nil || Get16(reply[2:]) != 2 {
			t.Fatalf("activation reply %v: %v", reply, err)
		}
		third := conn.NewCookie(true, true)
		conn.WriteCheckedRequest([]byte{38, 0, 2, 0, 0, 0, 0, 0}, third)
		if reply, err := third.Reply(); err != nil || Get16(reply[2:]) != 3 {
			t.Fatalf("direct reply %v: %v", reply, err)
		}
	}
	fourth := conn.NewCookie(true, true)
	conn.NewRequest([]byte{43, 0, 1, 0}, fourth)
	if reply, err := fourth.Reply(); err != nil || Get16(reply[2:]) != 4 {
		t.Fatalf("queued reply after activation %v: %v", reply, err)
	}
	conn.Close()
	if err := <-serverResult; err != nil {
		t.Fatal(err)
	}
	waitAbortDone(t, conn)
	late := conn.NewCookie(true, true)
	conn.WriteCheckedRequest([]byte{38, 0, 2, 0, 0, 0, 0, 0}, late)
	if _, err := late.Reply(); !errors.Is(err, io.EOF) {
		t.Fatalf("request after close: %v", err)
	}
}

func TestReplyOnlyAbortReleasesIdleConnection(t *testing.T) {
	left, right := net.Pipe()
	defer right.Close()
	c, err := postNewConn(&Conn{conn: left, replyOnly: true, inlineResponses: true, setupResourceIdMask: 0x3ffff})
	if err != nil {
		t.Fatal(err)
	}
	c.Abort()
	waitAbortDone(t, c)
}

func TestReplyOnlyCloseReturnsWhileFencePending(t *testing.T) {
	left, right := net.Pipe()
	defer right.Close()
	if err := right.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	c, err := postNewConn(&Conn{conn: left, replyOnly: true, inlineResponses: true, setupResourceIdMask: 0x3ffff})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Abort()
	closed := make(chan struct{})
	go func() { c.Close(); close(closed) }()
	var fence [4]byte
	if _, err := io.ReadFull(right, fence[:]); err != nil || fence[0] != 43 {
		t.Fatalf("graceful close fence %v: %v", fence, err)
	}
	select {
	case <-closed:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Close blocked on the unfinished server reply")
	}
	var reply [32]byte
	reply[0] = 1
	Put16(reply[2:], 1)
	if _, err := right.Write(reply[:]); err != nil {
		t.Fatal(err)
	}
	waitAbortDone(t, c)
}

func TestReplyOnlyBoundAbortInterruptsStalledRead(t *testing.T) {
	left, right := net.Pipe()
	defer right.Close()
	if err := right.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	c, err := postNewConn(&Conn{conn: left, replyOnly: true, inlineResponses: true, setupResourceIdMask: 0x3ffff})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Abort()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.bindAbortContext(ctx)
	done := make(chan error, 1)
	go func() {
		cookie := c.NewCookie(true, true)
		c.NewRequest([]byte{43, 0, 1, 0}, cookie)
		_, err := cookie.Reply()
		done <- err
	}()
	var req [4]byte
	if _, err := io.ReadFull(right, req[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("pending reply returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt the reply")
	}
	waitAbortDone(t, c)
}

func TestInlineQueryPointerSequenceAndClosure(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		name := "wrap-with-generic-event"
		if malformed {
			name = "unexpected-sequence"
		}
		t.Run(name, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			if err := server.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			c, err := postNewConn(&Conn{conn: client, replyOnly: true, inlineResponses: true, setupResourceIdMask: 0x3ffff, sequence: 65535})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Abort()
			result := make(chan error, 1)
			go func() {
				var request [8]byte
				if _, err := io.ReadFull(server, request[:]); err != nil {
					result <- err
					return
				}
				if request[0] != 38 || Get16(request[2:]) != 2 || Get32(request[4:]) != 0x4321 {
					result <- errors.New("invalid QueryPointer request")
					return
				}
				var packet [72]byte
				packet[0] = 35 | 128
				Put32(packet[4:], 2)
				packet[40], packet[41] = 1, 1
				if malformed {
					Put16(packet[42:], 1)
				}
				negative := int16(-37)
				Put16(packet[56:], uint16(negative))
				Put16(packet[58:], 198)
				_, err := server.Write(packet[:])
				result <- err
			}()
			x, y, same, used, err := c.ReadInlinePointer(t.Context(), 0x4321)
			if !used {
				t.Fatal("qualified serial path refused")
			}
			if malformed {
				if err == nil || x != 0 || y != 0 || same {
					t.Fatalf("unexpected reply produced a position: (%d,%d), same %t, %v", x, y, same, err)
				}
				waitAbortDone(t, c)
			} else if err != nil || x != -37 || y != 198 || !same {
				t.Fatalf("wrong position (%d,%d), same %t, %v", x, y, same, err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckedPropertyNotifications(t *testing.T) {
	c := &Conn{replyOnly: true, doneRead: make(chan struct{})}
	changes := c.NotifyProperty(7, 9)
	if changes == nil || c.NotifyProperty(7, 10) != nil {
		t.Fatal("expected one exclusive notification channel")
	}
	notify := func(window, atom uint32) {
		header := [32]byte{28}
		Put32(header[4:], window)
		Put32(header[8:], atom)
		c.observePropertyChange(header[:])
	}
	notify(6, 9)
	notify(7, 10)
	select {
	case <-changes:
		t.Fatal("unrelated property invalidated focus")
	default:
	}
	notify(7, 9)
	notify(7, 9)
	select {
	case <-changes:
	default:
		t.Fatal("missing focus notification")
	}
	close(c.doneRead)
	c.closeEvents()
	select {
	case _, ok := <-changes:
		if ok {
			t.Fatal("duplicate notification")
		}
	default:
		t.Fatal("reader left notification channel open")
	}
	closed := &Conn{replyOnly: true, doneRead: make(chan struct{})}
	close(closed.doneRead)
	closed.closeEvents()
	if closed.NotifyProperty(7, 9) != nil {
		t.Fatal("registered after reader exit")
	}
}

func TestInlineWideBatchPreservesPendingVoid(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	if err := server.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	c, err := postNewConn(&Conn{conn: client, inlineResponses: true, replyOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Abort()

	// The pending void and batch still fit without a synchronization request.
	const count = 62
	go func() {
		var wire [(count + 1) * 4]byte
		if _, err := io.ReadFull(server, wire[:]); err != nil || wire[0] != 127 {
			server.Close()
			return
		}
		for i := range count {
			var reply [32]byte
			reply[0] = 1
			Put16(reply[2:], uint16(i+2))
			if _, err := server.Write(reply[:]); err != nil {
				return
			}
		}
	}()
	pending := c.NewCookie(true, false)
	c.NewRequest([]byte{127, 0, 1, 0}, pending)
	var requests [count * 4]byte
	for i := range count {
		copy(requests[i*4:], []byte{43, 0, 1, 0})
	}
	batch := c.NewCheckedReplyBatch(count)
	c.NewRequestBatch(requests[:], batch)
	for i := count - 1; i >= 0; i-- {
		reply, err := batch.Cookie(i).Reply()
		if err != nil || len(reply) != 32 || Get16(reply[2:]) != uint16(i+2) {
			t.Fatalf("batch reply %d: %v, %v", i, reply, err)
		}
	}
	if err := pending.Check(); err != nil {
		t.Fatalf("pending void: %v", err)
	}
}

func TestInlineVoidAcrossSequenceWrap(t *testing.T) {
	for _, mode := range []string{"complete", "missing", "partial", "unexpected-void-reply"} {
		t.Run(mode, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			if err := server.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			c, err := postNewConn(&Conn{conn: client, inlineResponses: true, replyOnly: true, sequence: 65534})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Abort()
			version := c.TrackProperties(42, 88)
			go func() {
				defer server.Close()
				var request [12]byte
				if _, err := io.ReadFull(server, request[:]); err != nil {
					return
				}
				// A property change may arrive between the void and its fence.
				var packet [96]byte
				packet[0] = 28
				Put32(packet[4:], 42)
				Put32(packet[8:], 88)
				packet[32], packet[64] = 1, 1
				Put16(packet[66:], 1)
				wire := packet[:]
				switch mode {
				case "missing":
					wire = append(packet[:32], packet[64:]...)
				case "partial":
					wire = packet[:95]
				case "unexpected-void-reply":
					Put16(packet[34:], 65535)
				}
				_, _ = server.Write(wire)
			}()
			var results [3]InlineReply
			if !c.ReadInlineBatchAfterVoid([]byte{127, 0, 1, 0, 43, 0, 1, 0, 43, 0, 1, 0}, results[:]) || version.Current() != 1 {
				t.Fatal("missing checked batch or property change")
			}
			for i, result := range results {
				if mode != "complete" {
					if !errors.Is(result.Err, io.EOF) {
						t.Fatalf("partial result at %d, error %v", i, result.Err)
					}
					continue
				}
				if result.Err != nil || i > 0 && (result.Header[0] != 1 || Get16(result.Header[2:]) != uint16(i-1)) {
					t.Fatalf("reply %d = %+v", i, result)
				}
			}
		})
	}
}

func TestInlineVoidPairSequence(t *testing.T) {
	for mask := 0; mask < 4; mask++ {
		var results [3]InlineReply
		batch := inlineReadBatch{next: 65535, voids: 2, replies: results[:]}
		for i, seq := range []uint16{65535, 0} {
			if mask&(1<<i) != 0 && batch.take(seq, true) != &results[i] {
				t.Fatalf("error mask %d assigned to wrong request at %d", mask, i)
			}
		}
		if batch.take(1, false) != &results[2] || len(batch.replies) != 0 {
			t.Fatalf("fence lost after error mask %d", mask)
		}
	}
	for _, seq := range []uint16{65534, 65535, 0, 2} {
		var results [3]InlineReply
		batch := inlineReadBatch{next: 65535, voids: 2, replies: results[:]}
		if batch.take(seq, false) != nil {
			t.Fatalf("accepted invalid fence at %d", seq)
		}
	}
}

func TestInlineVoidPairNeedsCompleteFence(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	if err := server.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	c, err := postNewConn(&Conn{conn: client, inlineResponses: true, replyOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Abort()
	go func() {
		defer server.Close()
		var requests [12]byte
		if _, err := io.ReadFull(server, requests[:]); err != nil {
			return
		}
		var reply [31]byte
		reply[0] = 1
		Put16(reply[2:], 3)
		_, _ = server.Write(reply[:])
	}()
	first, second, used := c.TryCheckVoidPair([]byte{127, 0, 1, 0, 127, 0, 1, 0})
	if !used || !errors.Is(first, io.EOF) || !errors.Is(second, io.EOF) {
		t.Fatalf("partial fence: used %v errors %v and %v", used, first, second)
	}
}

func TestCheckedBatchReadersAtDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Conn{doneRead: make(chan struct{})}
		batch := c.NewCheckedReplyBatch(2)
		partial := c.NewCheckedReplyBatch(2)
		rejected := errors.New("rejected")
		batch.slots[0].complete([]byte{42}, nil)
		partial.slots[0].complete([]byte{42}, nil)
		verify := func() {
			if data, err := batch.Cookie(0).Reply(); err != nil || len(data) != 1 || data[0] != 42 {
				t.Errorf("completed reply: %v, %v", data, err)
			}
			if data, err := batch.Cookie(1).Reply(); !errors.Is(err, rejected) || data != nil {
				t.Errorf("checked error: %v, %v", data, err)
			}
			if data, err := partial.Cookie(0).Reply(); !errors.Is(err, io.EOF) || data != nil {
				t.Errorf("incomplete group: %v, %v", data, err)
			}
		}
		done := make(chan struct{}, 2)
		for range 2 {
			go func() { verify(); done <- struct{}{} }()
		}
		synctest.Wait()
		batch.slots[1].complete(nil, rejected)
		close(c.doneRead)
		<-done
		<-done
		verify()
	})
}
