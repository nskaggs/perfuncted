package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"time"

	"github.com/nskaggs/perfuncted/v2/screen"
)

type watchChangeFrame struct {
	FrameID         uint64              `json:"frame_id"`
	GeometryVersion uint64              `json:"geometry_version"`
	BaseFrameID     *uint64             `json:"base_frame_id"`
	Timestamp       time.Time           `json:"timestamp"`
	ScreenRect      image.Rectangle     `json:"screen_rect"`
	ImageBounds     image.Rectangle     `json:"image_bounds"`
	DirtyRects      []image.Rectangle   `json:"dirty_rects"`
	Pixels          []watchPixelPayload `json:"pixels,omitempty"`
	FullFrame       bool                `json:"full_frame"`
}

// A truncated record cannot serve as the base for the next watch update.
type watchRecordWriter struct{ io.Writer }

func (w watchRecordWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	if err == nil && n != len(data) {
		return n, io.ErrShortWrite
	}
	return n, err
}

func watchScreenChanges(ctx context.Context, out io.Writer, rect image.Rectangle, poll time.Duration, capture func(context.Context, image.Rectangle) (screen.Capture, error), includePixels bool) error {
	enc := json.NewEncoder(watchRecordWriter{out})
	err := screen.ObserveChanges(ctx, poll, includePixels, func(ctx context.Context) (screen.Capture, error) { return capture(ctx, rect) }, func(f screen.ChangeFrame) error {
		frame := watchChangeFrame{FrameID: f.FrameID, GeometryVersion: f.GeometryVersion, BaseFrameID: f.BaseFrameID, Timestamp: f.Timestamp, ScreenRect: f.ScreenRect, ImageBounds: f.ImageBounds, DirtyRects: f.DirtyRects, FullFrame: f.FullFrame}
		if !includePixels {
			return enc.Encode(frame)
		}
		return writeWatchPixelCrops(ctx, out, frame, f.Pixels, watchPixelFrameLimit)
	})
	return watchError(ctx, err)
}

// Reaching the watch duration or receiving a cancellation ends the stream normally.
func watchError(ctx context.Context, err error) error {
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return err
}

const watchPixelFrameLimit = 16 << 20

type watchPixelPayload struct {
	Encoding        string          `json:"encoding"`
	ImageBounds     image.Rectangle `json:"image_bounds"`
	Width           int             `json:"width"`
	Height          int             `json:"height"`
	PixelScale      float64         `json:"pixel_scale"`
	GeometryVersion uint64          `json:"geometry_version"`
	Data            []byte          `json:"data"`
}

// The writer bounds accumulated PNG bytes; bytes.Buffer capacity is bounded by its growth policy.
// PNG's own row workspace is bounded by the axis limit.
type watchPNGWriter struct {
	checkCanceled func() error
	buf           bytes.Buffer
	limit         int
}

func (w *watchPNGWriter) Write(p []byte) (int, error) {
	if err := w.checkCanceled(); err != nil {
		return 0, err
	}
	if len(p) > w.limit-w.buf.Len() {
		return 0, fmt.Errorf("screen watch: pixel frame exceeds size limit")
	}
	return w.buf.Write(p)
}

type watchPNGBufferPool struct {
	buffer *png.EncoderBuffer
}

func (p *watchPNGBufferPool) Get() *png.EncoderBuffer       { return p.buffer }
func (p *watchPNGBufferPool) Put(buffer *png.EncoderBuffer) { p.buffer = buffer }

func writeWatchPixelCrops(ctx context.Context, out io.Writer, frame watchChangeFrame, crops []image.Image, limit int) error {
	bounds := frame.ImageBounds
	remaining := limit
	// Reuse compression workspace across crops within one record.
	// The workspace can retain a crop, so let it go between records.
	encoder := png.Encoder{BufferPool: &watchPNGBufferPool{}}
	for _, crop := range crops {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		r := crop.Bounds()
		w := watchPNGWriter{checkCanceled: ctx.Err, limit: remaining / 4 * 3}
		if err := encoder.Encode(&w, crop); err != nil {
			return err
		}
		remaining -= base64.StdEncoding.EncodedLen(w.buf.Len())
		frame.Pixels = append(frame.Pixels, watchPixelPayload{
			Encoding: "png+base64", ImageBounds: r, Width: r.Dx(), Height: r.Dy(),
			PixelScale:      float64(bounds.Dx()) / float64(frame.ScreenRect.Dx()),
			GeometryVersion: frame.GeometryVersion, Data: w.buf.Bytes(),
		})
	}
	// Payload bytes are already bounded cumulatively. Metadata has bounded
	// rectangle count; marshal once and check the exact wire length.
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	if len(data) >= limit {
		return fmt.Errorf("screen watch: pixel frame exceeds size limit")
	}
	if cancelErr := ctx.Err(); cancelErr != nil {
		return cancelErr
	}
	data = append(data, '\n')
	_, err = (watchRecordWriter{out}).Write(data)
	return err
}
