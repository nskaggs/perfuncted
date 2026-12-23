package screen

import (
	"context"
	"errors"
	"image"
	"sync/atomic"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

type nativeOutput = capture.OutputOpener[Capture]

// swaySource binds a single fixed, untransformed Sway output for image copy.
type swaySource struct {
	backend         *ExtCaptureBackend
	monitor         *wl.Session
	monitorRevision uint64
	ipc             string
	output          swayCaptureOutput
	revision        uint64
	name            string
	bound           bool
	changed         atomic.Bool
}

// openSwaySource requires the selected output to be the only advertised output.
func (w *WlrScreencopyBackend) openSwaySource(ctx context.Context, name string) (capture.OutputSource[Capture], error) {
	if w.closed.Load() || w.sock == "" || name == "" {
		return nil, errCaptureMapping
	}
	session, err := captureGlobals.OpenContext(ctx, w.sock)
	if err != nil {
		return nil, err
	}
	outputs, rev := session.AppendGlobalsSnapshotWithRevision(nil, "wl_output")
	s := &swaySource{ipc: w.swayCaptureSocket(session.Ctx), revision: rev}
	b, err := bindExtCaptureBackend(ctx, session, s)
	if err != nil {
		return nil, err
	}
	s.backend = b
	if syncErr := session.SyncContext(ctx); syncErr != nil {
		_ = b.Close()
		return nil, syncErr
	}
	s.bound = true
	layout, err := readSwayOutputs(ctx, b.session.Ctx, s.ipc)
	if err != nil || s.name != name || len(outputs) != 1 || len(layout) != 1 || layout[0].Name != name || layout[0].Transform != "normal" || layout[0].Scale != 1 {
		_ = b.Close()
		return nil, errors.Join(errors.New("screen: expected one normal unit-scale Sway output"), err)
	}
	s.output = layout[0]
	if watchErr := s.watchOutput(ctx, w.sock, outputs[0]); watchErr != nil {
		_ = s.Close()
		return nil, watchErr
	}
	return s, nil
}

// checkLayout rejects a changed target before handoff.
func (s *swaySource) checkLayout(ctx context.Context) error {
	layout, err := readSwayOutputs(ctx, s.backend.session.Ctx, s.ipc)
	if err != nil {
		return err
	}
	if s.invalid() || len(layout) != 1 || layout[0] != s.output {
		return errors.New("screen: Sway output changed")
	}
	return nil
}

// Capture waits for a complete image, including the compositor's damage wait.
func (s *swaySource) Capture(ctx context.Context) (Capture, error) {
	if err := s.checkLayout(ctx); err != nil {
		return Capture{}, err
	}
	o := s.output
	rect := o.desktopRect()
	var img image.Image
	err := s.backend.grabInternal(ctx, true, func(pixels []byte, w, h, stride int) error {
		if s.backend.outputScale != 1 || image.Pt(w, h) != rect.Size() {
			return errCaptureMapping
		}
		img = decodeBGRA(pixels, w, h, stride)
		return nil
	})
	if err != nil {
		return Capture{}, err
	}
	if err := s.checkLayout(ctx); err != nil {
		return Capture{}, err
	}
	return captureWithProvenance(img, CaptureProvenance{
		DesktopRect: rect, CoordinateSpace: "wayland-logical", SessionID: o.SessionID, OutputID: o.Name, Generation: 1, FrameID: captureFrameSequence.Add(1), OutputTransform: o.Transform, SourceDesktop: rect, SourceFrame: img.Bounds(), SourcePixels: img.Bounds(), SourceScaleX: 1, SourceScaleY: 1,
	})
}

// Close releases the dedicated connection and buffer.
func (s *swaySource) Close() error { return errors.Join(s.monitor.Close(), s.backend.Close()) }

func (s *swaySource) observe(op uint32, data []byte) {
	if s.bound {
		s.changed.Store(true)
		return
	}
	if op == 4 {
		s.name = wlrOutputName(data)
	}
}

func (s *swaySource) invalid() bool {
	return s.changed.Load() || s.backend.session.GlobalsRevision() != s.revision
}

// The capture connection may be blocked waiting for damage. Use an independent
// output subscription so a reader can flush all mapping events even then.
func (s *swaySource) watchOutput(ctx context.Context, sock string, output wl.GlobalEvent) error {
	m, err := captureGlobals.OpenContext(ctx, sock)
	if err != nil {
		return err
	}
	s.monitor = m
	globals, rev := m.AppendGlobalsSnapshotWithRevision(nil, "wl_output")
	if len(globals) != 1 || globals[0].Name != output.Name {
		return errCaptureMapping
	}
	s.monitorRevision = rev
	pid, err := m.Ctx.PeerPID()
	if err != nil {
		return err
	}
	peer, err := s.backend.session.Ctx.PeerPID()
	if err != nil || peer != pid {
		return errCaptureMapping
	}
	proxy := &wlRawProxy{}
	m.Ctx.Register(proxy)
	if bindErr := m.Registry.BindContext(ctx, output.Name, "wl_output", 4, proxy.ID()); bindErr != nil {
		return bindErr
	}
	if syncErr := m.SyncContext(ctx); syncErr != nil {
		return syncErr
	}
	proxy.dispatchFn = func(uint32, int, []byte) { s.changed.Store(true) }
	return nil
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
