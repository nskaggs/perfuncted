package perfuncted

import (
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/output"
)

// X11Targets observes native X11 outputs for later guarded pointer dispatch.
func (h OutputBundle) X11Targets() (targets []output.X11Target, err error) {
	ctx, op, err := h.operationScope().begin(scopeMedium, 0)
	if err != nil {
		return nil, err
	}
	defer op.Finish(&err)
	if err := h.state.CheckAvailable("list"); err != nil {
		return nil, err
	}
	core := h.scope.core
	if core == nil {
		return nil, ErrNilSession
	}
	if core.X11Display() == "" || core.WaylandDisplay() != "" || core.env.Get("XDG_SESSION_TYPE") == "wayland" {
		return nil, ErrUnsupported
	}
	return output.ObserveX11Targets(ctx, core.X11Display())
}

// DispatchX11Output sends pointer input guarded by an X11 RandR observation.
// The receipt identifies requests that may have run if err is non-nil.
func (h InputBundle) DispatchX11Output(target output.X11Target, gesture input.X11OutputGesture) (progress input.XTestDispatchProgress, err error) {
	ctx, op, err := h.operationScope().begin(scopeLong, 0)
	if err != nil {
		return progress, err
	}
	defer op.Finish(&err)
	core := h.scope.core
	if core == nil {
		return progress, ErrNilSession
	}
	if core.X11Display() == "" || core.WaylandDisplay() != "" || core.env.Get("XDG_SESSION_TYPE") == "wayland" {
		return progress, ErrUnsupported
	}
	return h.handle.DispatchOutput(ctx, target, gesture)
}
