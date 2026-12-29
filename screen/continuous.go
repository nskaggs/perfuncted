package screen

import (
	"context"
	"errors"
	"image"
	"slices"
	"sync/atomic"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

type nativeStream = capture.StreamOpener[Capture]

// swaySource binds a single fixed Sway output or window for image copy.
type swaySource struct {
	backend         *ExtCaptureBackend
	toplevel        string
	size            image.Point
	monitor         *wl.Session
	monitorRevision uint64
	ipc             string
	output          swayCaptureOutput
	layout          []swayCaptureOutput
	global          uint32
	revision        uint64
	name            string
	bound           bool
	changed         atomic.Bool
}

// openSwaySource binds only the selected output or toplevel.
func (w *WlrScreencopyBackend) openSwaySource(ctx context.Context, target capture.StreamTarget) (capture.StreamSource[Capture], error) {
	if target.Toplevel != "" {
		return w.openToplevel(ctx, target)
	}
	name := target.Output
	if w.closed.Load() || w.sock == "" || (name == "" && !target.FocusedOutput) {
		return nil, errCaptureMapping
	}
	session, err := captureGlobals.OpenContext(ctx, w.sock)
	if err != nil {
		return nil, err
	}
	s := &swaySource{ipc: w.swayCaptureSocket(session.Ctx), revision: session.GlobalsRevision()}
	if target.FocusedOutput {
		outputs, focusErr := readSwayOutputSnapshot(ctx, session.Ctx, s.ipc)
		if focusErr == nil {
			name, focusErr = focusedOutputName(outputs)
		}
		if focusErr != nil {
			_ = session.Close()
			return nil, focusErr
		}
	}
	if watchErr := s.watchOutputs(ctx, session, name); watchErr != nil {
		_ = session.Close()
		_ = s.monitor.Close()
		return nil, watchErr
	}
	b, err := bindExtCaptureBackend(ctx, session, s)
	if err != nil {
		_ = s.monitor.Close()
		return nil, err
	}
	s.backend = b
	if verifyErr := s.verifyOutput(ctx, name); verifyErr != nil {
		_ = s.Close()
		return nil, verifyErr
	}
	return s, nil
}

func focusedOutputName(outputs []swayCaptureOutput) (string, error) {
	var name string
	for _, output := range outputs {
		if output.Focused {
			if name != "" {
				return "", errors.New("screen: multiple focused Sway outputs")
			}
			name = output.Name
		}
	}
	if name == "" {
		return "", errors.New("screen: no focused Sway output")
	}
	return name, nil
}

func (s *swaySource) verifyOutput(ctx context.Context, name string) error {
	session := s.backend.session
	if err := session.SyncContext(ctx); err != nil {
		return err
	}
	s.bound = true
	if s.name != name {
		return errCaptureMapping
	}
	layout, err := readSwayOutputs(ctx, session.Ctx, s.ipc)
	if err != nil {
		return err
	}
	for _, o := range layout {
		rect := o.desktopRect()
		width, height := int(o.CurrentMode.Width), int(o.CurrentMode.Height)
		switch o.Transform {
		case "90", "270", "flipped-90", "flipped-270":
			width, height = height, width
		case "normal", "180", "flipped", "flipped-180":
		default:
			continue
		}
		if o.Name == name && validSourceAxis(rect.Dx(), width, o.Scale) &&
			validSourceAxis(rect.Dy(), height, o.Scale) {
			s.output, s.layout = o, layout
			return s.Check(ctx)
		}
	}
	return errCaptureMapping
}

// checkLayout rejects a changed target before handoff.
func (s *swaySource) checkLayout(ctx context.Context) error {
	layout, err := readSwayOutputs(ctx, s.backend.session.Ctx, s.ipc)
	if err != nil {
		return err
	}
	if s.invalid() || !slices.Equal(layout, s.layout) {
		return errors.New("screen: Sway capture source changed")
	}
	return nil
}

// Capture waits for a complete image, including the compositor's damage wait.
func (s *swaySource) Capture(ctx context.Context) (Capture, error) {
	if err := s.checkLayout(ctx); err != nil {
		return Capture{}, err
	}
	o := s.output
	var img image.Image
	err := s.backend.grabInternal(ctx, true, func(pixels []byte, w, h, stride int) error {
		if s.toplevel != "" {
			if image.Pt(w, h) != s.size {
				return errCaptureMapping
			}
			img = decodeWindow(pixels, s.backend.cachedBI)
			return nil
		}
		if w != int(o.CurrentMode.Width) || h != int(o.CurrentMode.Height) {
			return errCaptureMapping
		}
		var decodeErr error
		img, decodeErr = decodeSwayOutput(ctx, pixels, bufInfo{width: uint32(w), height: uint32(h), stride: uint32(stride)}, o.Transform, nil)
		return decodeErr
	})
	if err != nil {
		return Capture{}, err
	}
	if err := s.checkLayout(ctx); err != nil {
		return Capture{}, err
	}
	if s.toplevel != "" {
		return Capture{Image: img}, nil
	}
	return mappedSwayCapture(img, o, 1)
}

// Close releases the dedicated connection and buffer.
func (s *swaySource) Close() error { return errors.Join(s.monitor.Close(), s.backend.Close()) }

func (s *swaySource) observe(selected bool, op uint32, data []byte) {
	if s.bound {
		s.changed.Store(true)
		return
	}
	if selected && op == 4 {
		s.name = wlrOutputName(data)
	}
}

func (s *swaySource) invalid() bool {
	return s.changed.Load() || s.backend.session.GlobalsRevision() != s.revision
}

// Check includes changes that have already reverted by the time IPC replies.
func (s *swaySource) Check(ctx context.Context) error {
	bounded, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := s.checkLayout(bounded); err != nil {
		return err
	}
	if err := s.monitor.SyncContext(bounded); err != nil {
		return err
	}
	if s.invalid() || s.monitor.GlobalsRevision() != s.monitorRevision {
		return errCaptureMapping
	}
	return nil
}

// Resolve names before creating an image source. This second connection also
// flushes topology events at handoff while capture waits for damage.
func (s *swaySource) watchOutputs(ctx context.Context, session *wl.Session, name string) error {
	m, err := captureGlobals.OpenContext(ctx, session.Sock)
	if err != nil {
		return err
	}
	s.monitor = m
	pid, err := m.Ctx.PeerPID()
	if err != nil {
		return err
	}
	peer, err := session.Ctx.PeerPID()
	if err != nil || peer != pid {
		return errCaptureMapping
	}
	globals, rev := m.AppendGlobalsSnapshotWithRevision(nil, "wl_output")
	if len(globals) > 32 {
		return errCaptureMapping
	}
	s.monitorRevision = rev
	var matches int
	bound := false
	for _, output := range globals {
		if output.Version < 4 {
			return errCaptureMapping
		}
		proxy := &wlRawProxy{dispatchFn: func(op uint32, _ int, data []byte) {
			if bound {
				s.changed.Store(true)
				return
			}
			if op == 4 && wlrOutputName(data) == name {
				s.global = output.Name
				matches++
			}
		}}
		m.Ctx.Register(proxy)
		if bindErr := m.Registry.BindContext(ctx, output.Name, "wl_output", 4, proxy.ID()); bindErr != nil {
			return bindErr
		}
	}
	if syncErr := m.SyncContext(ctx); syncErr != nil {
		return syncErr
	}
	bound = true
	if matches != 1 || s.global == 0 {
		return errCaptureMapping
	}
	return nil
}

// Sway IPC names the inverse of the Wayland frame transform. Verified
// captures outside fixed streams still require a normal frame.
func (b *ExtCaptureBackend) matchesFrameTransform(data []byte) bool {
	want := "normal"
	if b.fixed != nil && b.fixed.toplevel == "" {
		want = b.fixed.output.Transform
	}
	transforms := [...]string{"normal", "270", "180", "90", "flipped", "flipped-270", "flipped-180", "flipped-90"}
	return len(data) == 4 && wl.Uint32(data) < uint32(len(transforms)) && transforms[wl.Uint32(data)] == want
}
