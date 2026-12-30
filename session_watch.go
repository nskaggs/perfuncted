package perfuncted

import (
	"context"
	"errors"
	"image"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/screen"
)

// ScreenWatchOptions selects a desktop, explicit region, or bound window.
// A zero value watches the desktop every 100 ms without exporting pixels.
// Window and Region are mutually exclusive. Window capture is a visible crop.
// With KWin ScreenShot2, Region selects physical workspace pixels and
// frames identify this coordinate space explicitly.
type ScreenWatchOptions struct {
	Region        image.Rectangle
	Window        *Window
	Poll          time.Duration
	IncludePixels bool
}

// ScreenWatch is one independently owned observation stream. Sampling pauses
// when its consumer is not receiving, so delivered deltas never lose a base.
type ScreenWatch struct {
	frames <-chan screen.ChangeFrame
	done   <-chan struct{}
	cancel context.CancelCauseFunc
	err    error // written by the producer before closing done
}

var errScreenWatchClosed = errors.New("perfuncted: screen watch closed")

// Frames receives independent full frames or deltas in delivery order.
func (w *ScreenWatch) Frames() <-chan screen.ChangeFrame { return w.frames }

// Err returns the terminal error once Frames closes, or nil while running.
// Explicit Close is not an error; caller or session cancellation is reported.
func (w *ScreenWatch) Err() error {
	select {
	case <-w.done:
		return w.err
	default:
		return nil
	}
}

// Close cancels the stream and waits for its producer to release its resources.
func (w *ScreenWatch) Close() error {
	w.cancel(errScreenWatchClosed)
	<-w.done
	return w.err
}

// Watch starts a scoped desktop observation. Caller and session cancellation
// revoke the stream; an operation timeout bounds individual captures, never
// the established stream lifetime. Capture failures are reported through Err.
func (h ScreenBundle) Watch(options ...ScreenWatchOptions) (*ScreenWatch, error) { //nolint:gocyclo // Admission, cancellation ownership, and producer shutdown form one lifecycle.
	if len(options) > 1 {
		return nil, ErrInvalidArgument
	}
	var opts ScreenWatchOptions
	if len(options) == 1 {
		opts = options[0]
	}
	if opts.Poll < 0 || (opts.Region != (image.Rectangle{}) && opts.Region.Empty()) ||
		(opts.Window != nil && opts.Region != (image.Rectangle{})) {
		return nil, ErrInvalidArgument
	}
	if opts.Poll == 0 {
		opts.Poll = 100 * time.Millisecond
	}
	parent, _, err := h.operationScope().begin(scopeStream, 0)
	if err != nil {
		return nil, err
	}
	if h.state == nil {
		return nil, ErrNilSession
	}
	if err := h.state.checkAvailable("capture"); err != nil {
		return nil, err
	}
	if opts.Window != nil {
		if err := h.state.validateWindowCaptureTarget(parent, opts.Window.privateState(), "watch"); err != nil {
			return nil, err
		}
	}
	core := h.state.session
	core.lifecycleMu.Lock()
	if core.closed {
		core.lifecycleMu.Unlock()
		return nil, ErrSessionClosed
	}
	core.screenWatches.Add(1)
	core.lifecycleMu.Unlock()
	ctx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(h.state.session.ctx, func() { cancel(ErrSessionClosed) })
	if h.state.session.ctx.Err() != nil {
		cancel(ErrSessionClosed)
	}
	frames := make(chan screen.ChangeFrame)
	done := make(chan struct{})
	w := &ScreenWatch{frames: frames, done: done, cancel: cancel}
	go func() {
		defer core.screenWatches.Done()
		defer close(frames)
		defer close(done)
		defer stop()
		defer cancel(errScreenWatchClosed)
		w.err = screen.ObserveChanges(ctx, opts.Poll, opts.IncludePixels, func(ctx context.Context) (screen.Capture, error) {
			scoped := h.WithContext(ctx)
			if opts.Window != nil {
				frame, err := scoped.WithContext(contextutil.WithScreenWatchTarget(ctx, contextutil.ScreenWatchWindow)).CaptureWindow(opts.Window) //nolint:contextcheck // Bound by WithContext.
				return frame.Capture, err
			}
			if opts.Region != (image.Rectangle{}) {
				return scoped.WithContext(contextutil.WithScreenWatchTarget(ctx, contextutil.ScreenWatchRegion)).Capture(opts.Region) //nolint:contextcheck // Bound by WithContext.
			}
			return scoped.Capture() //nolint:contextcheck // Bound by WithContext.
		}, func(frame screen.ChangeFrame) error {
			select {
			case <-ctx.Done():
				return contextutil.ErrorWithCause(ctx)
			case frames <- frame:
				return nil
			}
		})
		if ctx.Err() != nil && errors.Is(w.err, ctx.Err()) {
			w.err = contextutil.ErrorWithCause(ctx)
			if errors.Is(context.Cause(ctx), errScreenWatchClosed) {
				w.err = nil
			}
		}
	}()
	return w, nil
}
