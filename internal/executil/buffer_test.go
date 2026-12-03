package executil

import (
	"errors"
	"testing"
)

func TestBoundedBufferStopsAtExactLimitAndSignalsOnce(t *testing.T) {
	overflows := 0
	b := BoundedBuffer{Limit: 3, OnOverflow: func() { overflows++ }}
	if n, err := b.Write([]byte("a")); n != 1 || err != nil || b.Overflowed() {
		t.Fatalf("initial write: n=%d err=%v overflow=%v", n, err, b.Overflowed())
	}
	if n, err := b.Write([]byte("bcd")); n != 2 || !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("overflowing write: n=%d err=%v", n, err)
	}
	if n, err := b.Write([]byte("e")); n != 0 || !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("write after overflow: n=%d err=%v", n, err)
	}
	if got := string(b.Bytes()); got != "abc" || !b.Overflowed() || overflows != 1 {
		t.Fatalf("contents=%q overflow=%v calls=%d", got, b.Overflowed(), overflows)
	}
}
