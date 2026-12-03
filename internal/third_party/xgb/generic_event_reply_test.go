package xgb

import (
	"net"
	"strings"
	"testing"
	"time"
)

func TestGenericEventThenReplyKeepsCookieAligned(t *testing.T) {
	old, had := NewEventFuncs[35]
	NewEventFuncs[35] = func(data []byte) Event { return testGenericEvent(data) }
	defer func() {
		if had {
			NewEventFuncs[35] = old
		} else {
			delete(NewEventFuncs, 35)
		}
	}()
	left, right := net.Pipe()
	cookie := &Cookie{Sequence: 1, replyChan: make(chan []byte, 1), errorChan: make(chan error, 1)}
	cookies := make(chan *Cookie, 1)
	cookies <- cookie
	conn := &Conn{conn: left, eventChan: make(chan eventOrError, 4), cookieChan: cookies, doneSend: make(chan struct{}), doneRead: make(chan struct{})}
	go conn.readResponses()
	reply := make([]byte, 32)
	reply[0] = 1
	Put16(reply[2:4], 1)
	Put32(reply[4:8], 1)
	reply = append(reply, 5, 6, 7, 8)
	header := genericHeader(1, false)
	go func() {
		_, _ = right.Write(append(append(header, 1, 2, 3, 4), reply...))
		_ = right.Close()
	}()
	select {
	case ev := <-conn.eventChan:
		if _, ok := ev.(testGenericEvent); !ok {
			t.Fatalf("expected GenericEvent, got %T", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("event timeout")
	}
	select {
	case got := <-cookie.replyChan:
		if len(got) != 36 || got[0] != 1 || Get16(got[2:4]) != 1 || Get32(got[32:36]) != 0x08070605 {
			t.Fatalf("reply misaligned: %x", got)
		}
	case <-time.After(time.Second):
		t.Fatal("reply timeout")
	}
}

func TestReplyReadStopsAtOversizedHeader(t *testing.T) {
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	if err := right.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	conn := &Conn{
		conn: left, eventChan: make(chan eventOrError, 1),
		doneSend: make(chan struct{}), doneRead: make(chan struct{}),
	}
	go conn.readResponses()
	header := make([]byte, 32)
	header[0] = 1
	Put32(header[4:8], maxReplyPayload/4+1)
	if _, err := right.Write(header); err != nil {
		t.Fatal(err)
	}
	select {
	case <-conn.doneRead:
		if err, ok := (<-conn.eventChan).(error); !ok || !strings.Contains(err.Error(), "reply payload") {
			t.Fatalf("unexpected fatal frame error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("oversized header waited for a payload")
	}
}
