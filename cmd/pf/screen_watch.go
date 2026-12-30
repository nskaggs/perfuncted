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
	"os"
	"slices"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/screen"
)

var errScreenWatchDuration = fmt.Errorf("screen watch duration elapsed: %w", context.DeadlineExceeded)

type watchSampleWriter struct {
	io.Writer
	managedPipe   bool
	wroteSample   bool
	writeDeadline error
}

func (w *watchSampleWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.wroteSample = w.wroteSample || (len(p) > 0 && n == len(p) && err == nil)
	if w.managedPipe && errors.Is(err, os.ErrDeadlineExceeded) {
		w.writeDeadline = err
	}
	return n, err
}

func (w *watchSampleWriter) classifyDuration(durationCtx, streamCtx context.Context, result *error) {
	if w.wroteSample || !errors.Is(context.Cause(durationCtx), errScreenWatchDuration) {
		return
	}
	deadline := fmt.Errorf("screen watch did not deliver an initial sample before --duration elapsed: %w", context.DeadlineExceeded)
	if *result == nil {
		*result = deadline
	} else if w.writeDeadline != nil && errors.Is(*result, w.writeDeadline) &&
		errors.Is(context.Cause(streamCtx), errScreenWatchDuration) {
		*result = errors.Join(deadline, *result)
	}
}

func openWatchOutput(ctx context.Context, original io.Writer, samples *watchSampleWriter) (context.Context, func(*error), error) {
	streamCtx, stopReader, err := watchStreamReader(ctx, original)
	if err != nil {
		return nil, nil, err
	}
	// Establish why the stream stopped before waking any blocked write.
	out, closeOutput, err := cancellableOutput(streamCtx, original)
	if err != nil {
		stopReader(&err)
		return nil, nil, err
	}
	pipe, isFile := out.(*os.File)
	samples.Writer, samples.managedPipe = out, isFile && pipe != original
	return streamCtx, func(result *error) {
		closeOutput()
		stopReader(result)
	}, nil
}

type watchChangeFrame struct {
	FrameID         uint64                    `json:"frame_id"`
	GeometryVersion uint64                    `json:"geometry_version"`
	BaseFrameID     *uint64                   `json:"base_frame_id"`
	Timestamp       time.Time                 `json:"timestamp"`
	ScreenRect      image.Rectangle           `json:"screen_rect"`
	ImageBounds     image.Rectangle           `json:"image_bounds"`
	DirtyRects      []image.Rectangle         `json:"dirty_rects"`
	Pixels          []watchPixelPayload       `json:"pixels,omitempty"`
	FullFrame       bool                      `json:"full_frame"`
	StreamID        string                    `json:"stream_id,omitempty"`
	Provenance      *screen.CaptureProvenance `json:"provenance,omitempty"`
	CoordinateSpace string                    `json:"coordinate_space,omitempty"`
}

func watchScreenChanges(ctx context.Context, out io.Writer, rect image.Rectangle, poll time.Duration, capture func(context.Context, image.Rectangle) (screen.Capture, error), includePixels bool) error {
	enc := newCLIJSONEncoder(out)
	if includePixels {
		ctx = contextutil.WithBorrowedScreenWatchFrame(ctx)
	}
	err := screen.ObserveChanges(ctx, poll, includePixels, func(ctx context.Context) (screen.Capture, error) { return capture(ctx, rect) }, func(f screen.ChangeFrame) error {
		frame := watchChangeFrame{FrameID: f.FrameID, GeometryVersion: f.GeometryVersion, BaseFrameID: f.BaseFrameID, Timestamp: f.Timestamp, ScreenRect: f.ScreenRect, ImageBounds: f.ImageBounds, DirtyRects: f.DirtyRects, FullFrame: f.FullFrame}
		frame.StreamID, frame.Provenance, frame.CoordinateSpace = f.StreamID, f.Provenance, f.CoordinateSpace
		if !includePixels {
			return enc.Encode(frame)
		}
		return writeWatchPixelCrops(ctx, out, frame, f.Pixels, watchPixelFrameLimit)
	})
	return watchError(ctx, err)
}

// Reaching the watch duration or receiving a cancellation ends the stream normally.
func watchError(ctx context.Context, err error) error {
	if canceled := ctx.Err(); canceled != nil && onlyWatchCancellation(err, canceled) {
		return nil
	}
	return err
}

// Joined errors may report cancellation alongside an independent failure.
func onlyWatchCancellation(err, canceled error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !onlyWatchCancellation(cause, canceled) {
				return false
			}
		}
		return len(causes) > 0
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyWatchCancellation(cause, canceled)
	}
	return errors.Is(err, canceled)
}

const watchPixelFrameLimit = 16 << 20
const watchFastPNGMinPixels = 1 << 18

var errWatchPixelFrameLimit = errors.New("screen: pixel frame exceeds size limit")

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
	buf   bytes.Buffer
	limit int
}

func (w *watchPNGWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.buf.Len() {
		return 0, errWatchPixelFrameLimit
	}
	return w.buf.Write(p)
}

type watchPNGBufferPool struct {
	buffer *png.EncoderBuffer
}

func (p *watchPNGBufferPool) Get() *png.EncoderBuffer       { return p.buffer }
func (p *watchPNGBufferPool) Put(buffer *png.EncoderBuffer) { p.buffer = buffer }

func writeWatchPixelCrops(ctx context.Context, out io.Writer, frame watchChangeFrame, crops []image.Image, limit int) error {
	data, usedFast, err := encodeWatchPixelCrops(ctx, frame, crops, limit, true)
	// Try the original compression when the faster encoding cannot fit.
	if usedFast && errors.Is(err, errWatchPixelFrameLimit) {
		data, _, err = encodeWatchPixelCrops(ctx, frame, crops, limit, false)
	}
	if err != nil {
		return err
	}
	if cancelErr := ctx.Err(); cancelErr != nil {
		return cancelErr
	}
	_, err = (completeCLIWriter{out}).Write(append(data, '\n'))
	return err
}

func encodeWatchPixelCrops(ctx context.Context, frame watchChangeFrame, crops []image.Image, limit int, allowFast bool) ([]byte, bool, error) {
	bounds := frame.ImageBounds
	pixelScale := float64(bounds.Dx()) / float64(frame.ScreenRect.Dx())
	if frame.Provenance != nil && frame.Provenance.SourcePixels.Size() == bounds.Size() {
		pixelScale = frame.Provenance.SourceScaleX
	}
	remaining := limit
	usedFast := false
	// Reuse compression workspace across crops within one record.
	// The workspace can retain a crop, so let it go between records.
	encoder := png.Encoder{BufferPool: &watchPNGBufferPool{}}
	frame.Pixels = slices.Grow(frame.Pixels, len(crops))
	for _, crop := range crops {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return nil, usedFast, cancelErr
		}
		r := crop.Bounds()
		encoder.CompressionLevel = png.DefaultCompression
		pixels := r.Dx() * r.Dy()
		if allowFast && pixels >= watchFastPNGMinPixels {
			encoder.CompressionLevel = png.BestSpeed
			usedFast = true
		}
		w := watchPNGWriter{limit: remaining / 4 * 3}
		dst := contextutil.Writer(ctx, &w)
		handled := false
		if allowFast && pixels >= watchFastPNGMinPixels {
			var err error
			handled, err = capture.TryEncodeFastPNG(ctx, dst, crop)
			if err != nil {
				return nil, usedFast, err
			}
		}
		if !handled {
			if err := encoder.Encode(dst, crop); err != nil {
				return nil, usedFast, err
			}
		}
		remaining -= base64.StdEncoding.EncodedLen(w.buf.Len())
		frame.Pixels = append(frame.Pixels, watchPixelPayload{
			Encoding: "png+base64", ImageBounds: r, Width: r.Dx(), Height: r.Dy(),
			PixelScale:      pixelScale,
			GeometryVersion: frame.GeometryVersion, Data: w.buf.Bytes(),
		})
	}
	// Payload bytes are already bounded cumulatively. Metadata has bounded
	// rectangle count; marshal once and check the exact wire length.
	data, err := json.Marshal(frame)
	if err != nil {
		return nil, usedFast, err
	}
	if len(data) >= limit {
		return nil, usedFast, errWatchPixelFrameLimit
	}
	return data, usedFast, nil
}

// An idle stream can go indefinitely without a write. Cancel even a
// pending chooser when its reader leaves, and preserve any cleanup error.
func watchStreamReader(ctx context.Context, out io.Writer) (context.Context, func(*error), error) {
	file, ok := out.(*os.File)
	if !ok {
		return ctx, func(*error) {}, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	var lost error
	stop, err := watchOutputPipe(file, func(err error) {
		lost = err
		cancel()
	})
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, func(result *error) {
		stop() // Join the callback before reading lost or closing the pipe.
		cancel()
		if lost != nil && !errors.Is(*result, lost) {
			*result = errors.Join(*result, lost)
		}
	}, nil
}

// Let a slow reader apply backpressure until cancellation. Use an independent
// pipe handle so waking a blocked write never changes the caller's deadline.
func cancellableOutput(ctx context.Context, out io.Writer) (io.Writer, func(), error) {
	pipe, err := openOutputPipe(out)
	if err != nil {
		return nil, nil, err
	}
	if pipe == nil {
		return out, func() {}, nil
	}
	stop := context.AfterFunc(ctx, func() { _ = pipe.SetWriteDeadline(time.Now()) })
	return pipe, func() { stop(); _ = pipe.Close() }, nil
}
