package screen

import (
	"context"
	"image"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/swayipc"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

const toplevelSourceManager = "ext_foreign_toplevel_image_capture_source_manager_v1"
const toplevelList = "ext_foreign_toplevel_list_v1"

var windowGlobals = wl.RegistryFilter{Interfaces: []string{"wl_output", "wl_shm", "ext_image_copy_capture_manager_v1", toplevelSourceManager, toplevelList}}

// The monitor owns a second constraint subscription on the same toplevel.
// It never requests pixels. It lets Next flush resize and close events even
// while the producer is waiting for damage on its own connection.
func (w *WlrScreencopyBackend) openToplevel(ctx context.Context, target capture.StreamTarget) (capture.StreamSource[Capture], error) {
	if w.closed.Load() || w.sock == "" || target.SessionID == "" || target.Output != "" {
		return nil, errCaptureMapping
	}
	s := &swaySource{toplevel: target.Toplevel}
	first, size, err := s.windowConnection(ctx, w.sock, target.SessionID)
	if err != nil {
		return nil, err
	}
	s.backend = first
	s.revision = first.session.GlobalsRevision()
	s.size = size
	s.ipc = w.swayCaptureSocket(first.session.Ctx)
	monitor, other, err := s.windowConnection(ctx, w.sock, target.SessionID)
	if err != nil {
		_ = first.Close()
		return nil, err
	}
	s.monitor = monitor.session
	s.monitorRevision = s.monitor.GlobalsRevision()
	s.bound = true
	if size != other {
		_ = s.Close()
		return nil, errCaptureMapping
	}
	s.layout, err = readSwayOutputs(ctx, first.session.Ctx, s.ipc)
	if err == nil {
		err = s.Check(ctx)
	}
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *swaySource) windowConnection(ctx context.Context, sock, identity string) (*ExtCaptureBackend, image.Point, error) {
	session, err := windowGlobals.OpenContext(ctx, sock)
	if err != nil {
		return nil, image.Point{}, err
	}
	pid, err := session.Ctx.PeerPID()
	if err != nil || swayipc.SessionID(pid) != identity {
		_ = session.Close()
		return nil, image.Point{}, errCaptureMapping
	}
	b, err := bindExtCaptureBackend(ctx, session, s)
	if err != nil {
		return nil, image.Point{}, err
	}
	if err = session.SyncContext(ctx); err != nil {
		_ = b.Close()
		return nil, image.Point{}, err
	}
	info, err := b.constraints.bufferInfo()
	if err != nil {
		_ = b.Close()
		return nil, image.Point{}, err
	}
	return b, image.Pt(int(info.width), int(info.height)), nil
}

func (b *ExtCaptureBackend) applyConstraints(op uint32, fd int, data []byte) {
	if b.fixed != nil && b.fixed.toplevel != "" && (b.constraints.current.sizeReported || op == 5) {
		b.fixed.changed.Store(true)
	}
	b.constraints.apply(op, fd, data)
}

// Sway reports the same opaque identifier over IPC and Wayland. Never
// correlate handles by title, PID, ordering, or visible screen coordinates.
func (s *swaySource) bindToplevel(ctx context.Context, session *wl.Session) (*wlRawProxy, error) {
	globals, _ := session.AppendGlobalsSnapshotWithRevision(nil, toplevelList)
	if len(globals) != 1 {
		return nil, capability.ErrUnsupported
	}
	list := &wlRawProxy{}
	selection := toplevelSelection{source: s}
	var count int
	list.dispatchFn = func(op uint32, _ int, data []byte) {
		if op == 1 {
			return
		}
		count++
		if op != 0 || len(data) != 4 || wl.Uint32(data) < 0xff000000 || count > 4096 {
			s.changed.Store(true)
			return
		}
		handle := selection.handle()
		session.Ctx.SetProxy(wl.Uint32(data), handle)
		if handle.ID() == 0 {
			s.changed.Store(true)
			return
		}
	}
	session.Ctx.Register(list)
	if err := session.Registry.BindContext(ctx, globals[0].Name, toplevelList, 1, list.ID()); err != nil {
		return nil, err
	}
	if err := session.Display.RoundTripContext(ctx); err != nil {
		return nil, err
	}
	if selection.match == nil || s.changed.Load() {
		return nil, errCaptureMapping
	}
	// Stop enumeration so subsequent applications cannot grow this stream.
	if err := sendWaylandRequest(ctx, session.Ctx, list.ID(), 0, nil); err != nil {
		return nil, err
	}
	return selection.match, nil
}

type toplevelSelection struct {
	source *swaySource
	match  *wlRawProxy
}

func (s *toplevelSelection) handle() *wlRawProxy {
	h := &wlRawProxy{}
	var seen, identified, done, closed bool
	h.dispatchFn = func(event uint32, _ int, payload []byte) {
		switch event {
		case 0: // closed
			closed = true
			if h == s.match {
				s.source.changed.Store(true)
			}
		case 1: // done
			if !done && identified && !closed {
				if s.match != nil || len(payload) != 0 {
					s.source.changed.Store(true)
					return
				}
				s.match = h
			}
			done = true
		case 4: // identifier
			if done || seen || closed {
				s.source.changed.Store(true)
				return
			}
			seen = true
			identified = wlrOutputName(payload) == s.source.toplevel
		}
	}
	return h
}

// grabInternal validates and allocates tightly packed rows. Wayland ARGB8888
// and image.RGBA both use premultiplied alpha, with red and blue swapped.
func decodeWindow(pixels []byte, info bufInfo) *image.RGBA {
	if info.format == 1 { // XRGB8888
		return decodeBGRA(pixels, int(info.width), int(info.height), int(info.stride))
	}
	img := image.NewRGBA(image.Rect(0, 0, int(info.width), int(info.height)))
	for i := 0; i < len(img.Pix); i += 4 {
		src, dst := pixels[i:i+4], img.Pix[i:i+4]
		dst[0], dst[1], dst[2], dst[3] = src[2], src[1], src[0], src[3]
	}
	return img
}
