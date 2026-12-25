package perfuncted

import (
	"context"
	"image"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/latest"
	"github.com/nskaggs/perfuncted/v2/screen"
)

// LatestFrame owns the complete image. Captured is local completion time.
// Sequence starts at one. Skipped counts accepted images since the last read.
type LatestFrame struct {
	screen.Capture
	// Window is present only for an isolated window. Its pixels have no
	// desktop mapping. StreamID and Sequence identify this frame.
	Window            *WindowFrameProvenance
	StreamID          string
	Sequence, Skipped uint64
	Captured          time.Time
	Backend, Mode     string
}

// WindowFrameProvenance identifies a window-local raster at capture time.
type WindowFrameProvenance struct {
	WindowID    string          `json:"window_id"`
	SessionID   string          `json:"session_id"`
	PixelBounds image.Rectangle `json:"pixel_bounds"`
}

// FrameStream delivers the newest complete image from one fixed source.
type FrameStream struct {
	windowID, sessionID string
	stream              *latest.Stream
	done                chan struct{}
	closeErr            error
}

// ErrFrameStreamClosed reports explicit stream closure to waiting readers.
var ErrFrameStreamClosed = latest.ErrClosed

// Latest starts native image copy on a named Sway output.
// Frames retain native pixels at fractional scales. A mapping change ends
// the stream without falling back to desktop capture or polling. Close the
// stream when finished.
func (h ScreenBundle) Latest(output string) (*FrameStream, error) {
	if output == "" {
		return nil, ErrInvalidArgument
	}
	return h.latest(output, nil)
}

// LatestWindow streams the selected Sway toplevel's own pixels without
// overlapping windows or compositor decorations. The raster has no desktop
// coordinates. Close the stream when finished.
func (h ScreenBundle) LatestWindow(target *Window) (*FrameStream, error) {
	if target.privateState() == nil {
		return nil, ErrInvalidArgument
	}
	return h.latest("", target.privateState())
}

func (h ScreenBundle) latest(output string, window *windowState) (*FrameStream, error) {
	parent, _, err := h.operationScope().begin(scopeStream, 0)
	if err != nil {
		return nil, err
	}
	if h.state == nil {
		return nil, ErrNilSession
	}
	if unavailable := h.state.checkAvailable("capture"); unavailable != nil {
		return nil, unavailable
	}
	open := capture.NativeStream[screen.Capture](h.state.backend())
	if open == nil {
		return nil, ErrUnsupported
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

	stop := context.AfterFunc(core.ctx, func() { cancel(ErrSessionClosed) })
	setup, finish := context.WithTimeout(ctx, h.operationScope().duration(scopeMedium, 0))
	target, err := h.streamTarget(setup, output, window)
	var source capture.StreamSource[screen.Capture]
	if err == nil {
		source, err = open(setup, target)
	}
	if setup.Err() != nil {
		if source != nil {
			_ = source.Close()
		}
		err = context.Cause(setup)
	}
	finish()
	if err != nil {
		stop()
		cancel(err)
		core.screenWatches.Done()
		return nil, context.Cause(ctx)
	}
	s := &FrameStream{stream: latest.Start(ctx, source.Capture, (time.Second+29)/30, source.Check), done: make(chan struct{})}
	if window != nil {
		s.windowID, s.sessionID = window.id.native, target.SessionID
	}
	go func() {
		defer core.screenWatches.Done()
		defer close(s.done)
		defer stop()
		defer cancel(ErrFrameStreamClosed)
		<-s.stream.Done()
		s.closeErr = source.Close()
	}()
	return s, nil
}

func (h ScreenBundle) streamTarget(ctx context.Context, output string, w *windowState) (capture.StreamTarget, error) {
	if w == nil {
		return capture.StreamTarget{Output: output}, nil
	}
	if err := h.state.validateWindowCaptureTarget(ctx, w, "latest window"); err != nil {
		return capture.StreamTarget{}, err
	}
	selected := w.InitialInfo()
	current, err := w.Info(ctx)
	if err != nil {
		return capture.StreamTarget{}, err
	}
	if current.Backend != "sway" || current.SwayToplevel == "" || current.SessionID == "" {
		return capture.StreamTarget{}, ErrUnsupported
	}
	if !sameWindowCaptureIdentity(selected, current) || selected.SwayToplevel != current.SwayToplevel {
		return capture.StreamTarget{}, ErrWindowIdentityChanged
	}
	return capture.StreamTarget{SessionID: current.SessionID, Toplevel: current.SwayToplevel}, nil
}

// Next waits for a new frame. Canceling ctx ends only this read.
func (s *FrameStream) Next(ctx context.Context) (LatestFrame, error) {
	f, err := s.stream.Next(ctx)
	if err != nil {
		return LatestFrame{}, err
	}
	frame := LatestFrame{Capture: f.Capture, StreamID: f.StreamID, Sequence: f.Sequence, Skipped: f.Skipped, Captured: f.Captured, Backend: "ext-image-copy", Mode: "native"}
	if s.windowID != "" {
		frame.Window = &WindowFrameProvenance{WindowID: s.windowID, SessionID: s.sessionID, PixelBounds: f.Image.Bounds()}
	}
	return frame, nil
}

// Close stops acquisition and waits for backend cleanup. It is safe to repeat.
func (s *FrameStream) Close() error {
	s.stream.Close()
	<-s.done
	return s.closeErr
}
