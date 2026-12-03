package executil

import (
	"bytes"
	"errors"
)

// ErrOutputLimit reports that a writer received more than its byte limit.
var ErrOutputLimit = errors.New("output byte limit exceeded")

// BoundedBuffer accepts at most Limit bytes. OnOverflow can cancel the producer.
// A buffer belongs to one writer until that writer has finished.
type BoundedBuffer struct {
	Limit      int
	OnOverflow func()
	data       bytes.Buffer
	overflow   bool
}

func (b *BoundedBuffer) Write(data []byte) (int, error) {
	remaining := max(0, b.Limit-b.data.Len())
	if len(data) <= remaining {
		return b.data.Write(data)
	}
	n, _ := b.data.Write(data[:remaining])
	if !b.overflow {
		b.overflow = true
		if b.OnOverflow != nil {
			b.OnOverflow()
		}
	}
	return n, ErrOutputLimit
}

func (b *BoundedBuffer) Bytes() []byte    { return b.data.Bytes() }
func (b *BoundedBuffer) Overflowed() bool { return b.overflow }
