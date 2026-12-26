package screen

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/capturepng"
)

type cancelingCapturePNGReader struct {
	io.Reader
	cancel func()
	reads  int
}

func (r *cancelingCapturePNGReader) Read(p []byte) (int, error) {
	r.reads++
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

func TestCapturePNGDecodeStopsAfterSourceCancels(t *testing.T) {
	var payload bytes.Buffer
	if err := png.Encode(&payload, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"valid", payload.Bytes()},
		{"EOF", nil},
		{"invalid header", make([]byte, 24)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			reason := errors.New("capture stopped after first PNG read")
			defer cancel(nil)
			source := &cancelingCapturePNGReader{Reader: bytes.NewReader(tc.data), cancel: func() { cancel(reason) }}
			frame, err := capturepng.Decode(ctx, source)
			if frame != nil || !errors.Is(err, context.Canceled) || !errors.Is(err, reason) || source.reads != 1 {
				t.Fatalf("canceled PNG decode returned frame=%t err=%v after %d reads", frame != nil, err, source.reads)
			}
		})
	}
}
