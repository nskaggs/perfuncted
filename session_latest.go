package perfuncted

import (
	"context"
	"errors"
	"image"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/latest"
	"github.com/nskaggs/perfuncted/v2/internal/portalcast"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

// LatestFrame owns the complete image. Captured is local completion time.
// Sequence starts at one. Skipped counts accepted images since the last read.
type LatestFrame struct {
	screen.Capture
	// Window is present only for an isolated window. Its pixels have no
	// desktop mapping. StreamID and Sequence identify this frame.
	Window *WindowFrameProvenance
	// Portal identifies a chooser-selected raster with no desktop mapping.
	Portal            *PortalFrameProvenance
	StreamID          string
	Sequence, Skipped uint64
	Captured          time.Time
	Backend, Mode     string
}

// PortalFrameProvenance describes the confirmed source type and delivered
// pixels. It carries no preselected identity or guarded input authority.
type PortalFrameProvenance struct {
	SourceType  string          `json:"source_type"`
	PixelBounds image.Rectangle `json:"pixel_bounds"`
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
	portal              string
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
	return h.latest(output, nil, "")
}

// LatestFocusedOutput starts native image copy on the Sway output focused
// at startup. Later focus changes do not retarget the stream. Close the
// stream when finished.
func (h ScreenBundle) LatestFocusedOutput() (*FrameStream, error) {
	return h.latest("", nil, "")
}

// LatestWindow streams the selected Sway toplevel's own pixels without
// overlapping windows or compositor decorations. The raster has no desktop
// coordinates. Close the stream when finished.
func (h ScreenBundle) LatestWindow(target *Window) (*FrameStream, error) {
	if target.privateState() == nil {
		return nil, ErrInvalidArgument
	}
	return h.latest("", target.privateState(), "")
}

// LatestPortal asks the desktop chooser for one "monitor" or "window".
// The returned pixels have no verified desktop coordinates or native ID.
// Close the stream when finished. Each call requests fresh consent.
func (h ScreenBundle) LatestPortal(sourceType string) (*FrameStream, error) {
	if sourceType != "monitor" && sourceType != "window" {
		return nil, ErrInvalidArgument
	}
	return h.latest("", nil, sourceType)
}

func (h ScreenBundle) latest(output string, window *windowState, portal string) (*FrameStream, error) {
	parent, _, err := h.operationScope().begin(scopeStream, 0)
	if err != nil {
		return nil, err
	}
	if h.state == nil {
		return nil, ErrNilSession
	}
	core := h.state.session
	// A portal grant does not require an available screenshot backend.
	if portal != "" {
		if !core.Capability(CapabilityScreen).Requested {
			return nil, h.state.unavailable("portal preview")
		}
	} else if unavailable := h.state.checkAvailable("capture"); unavailable != nil {
		return nil, unavailable
	}
	core.lifecycleMu.Lock()
	if core.closed {
		core.lifecycleMu.Unlock()
		return nil, ErrSessionClosed
	}
	core.screenWatches.Add(1)
	core.lifecycleMu.Unlock()
	ctx, cancel := context.WithCancelCause(parent)

	stop := context.AfterFunc(core.ctx, func() { cancel(ErrSessionClosed) })
	source, err := h.openLatest(ctx, cancel, output, window, portal)
	if err != nil {
		stop()
		cancel(err)
		core.screenWatches.Done()
		return nil, err
	}
	s := &FrameStream{portal: portal, stream: latest.Start(ctx, source.Capture, (time.Second+29)/30, source.Check), done: make(chan struct{})}
	if window != nil {
		s.windowID, s.sessionID = window.id.native, window.InitialInfo().SessionID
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
		return capture.StreamTarget{Output: output, FocusedOutput: output == ""}, nil
	}
	if err := h.state.validateWindowCaptureTarget(ctx, w, "latest window"); err != nil {
		return capture.StreamTarget{}, err
	}
	current, err := w.Info(ctx)
	if err != nil {
		return capture.StreamTarget{}, err
	}
	return swayWindowTarget(w.InitialInfo(), current)
}

func swayWindowTarget(selected, current window.Info) (capture.StreamTarget, error) {
	if current.Backend != "sway" || current.SwayToplevel == "" || current.SessionID == "" {
		return capture.StreamTarget{}, ErrUnsupported
	}
	if !sameWindowCaptureIdentity(selected, current) || selected.SwayToplevel != current.SwayToplevel {
		return capture.StreamTarget{}, ErrWindowIdentityChanged
	}
	return capture.StreamTarget{SessionID: current.SessionID, Toplevel: current.SwayToplevel}, nil
}

// Next waits for a new frame. Canceling ctx ends only this read. A nil
// context returns ErrInvalidArgument. An uninitialized stream is closed.
func (s *FrameStream) Next(ctx context.Context) (LatestFrame, error) {
	if s == nil || s.stream == nil {
		return LatestFrame{}, ErrFrameStreamClosed
	}
	if ctx == nil {
		return LatestFrame{}, ErrInvalidArgument
	}
	f, err := s.stream.Next(ctx)
	if err != nil {
		return LatestFrame{}, err
	}
	frame := LatestFrame{Capture: f.Capture, StreamID: f.StreamID, Sequence: f.Sequence, Skipped: f.Skipped, Captured: f.Captured, Backend: "ext-image-copy", Mode: "native"}
	if s.portal != "" {
		frame.Backend = "portal-pipewire"
		frame.Portal = &PortalFrameProvenance{SourceType: s.portal, PixelBounds: f.Image.Bounds()}
	}
	if s.windowID != "" {
		frame.Window = &WindowFrameProvenance{WindowID: s.windowID, SessionID: s.sessionID, PixelBounds: f.Image.Bounds()}
	}
	return frame, nil
}

// Close stops acquisition and waits for backend cleanup. It is safe to repeat.
func (s *FrameStream) Close() error {
	if s == nil || s.stream == nil {
		return nil
	}
	s.stream.Close()
	<-s.done
	return s.closeErr
}

func (h ScreenBundle) openLatest(ctx context.Context, cancel context.CancelCauseFunc, output string, w *windowState, portal string) (capture.StreamSource[screen.Capture], error) {
	class := scopeMedium
	if portal != "" {
		class = scopeLong
	}
	setup, finish := context.WithTimeout(ctx, h.operationScope().duration(class, 0))
	defer finish()
	var source capture.StreamSource[screen.Capture]
	var err error
	if portal != "" {
		source, err = portalcast.Open(setup, h.state.session.env, portal, cancel)
	} else {
		open := capture.NativeStream[screen.Capture](h.state.backend())
		if open == nil {
			return nil, ErrUnsupported
		}
		var target capture.StreamTarget
		target, err = h.streamTarget(setup, output, w)
		if err == nil {
			source, err = open(setup, target)
		}
	}
	if cause := context.Cause(setup); cause != nil {
		if err == nil {
			err = source.Close()
		}
		if !errors.Is(err, cause) {
			err = errors.Join(cause, err)
		}
		return nil, err
	}
	return source, err
}
