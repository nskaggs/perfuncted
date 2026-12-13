package output

import (
	"context"
	"fmt"
	"math"

	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

// WaylandPointerLayout tracks the logical output geometry used by an unmapped
// Wayland virtual pointer on a private connection.
type WaylandPointerLayout struct {
	lister   *WaylandLister
	revision uint64
}

// AppendWaylandPointerLayout appends the output bindings to the caller's
// startup batch. The caller owns the session and must synchronize the batch
// before using the layout.
func AppendWaylandPointerLayout(ctx context.Context, session *wl.Session, globals []wl.GlobalEvent, requests []byte) ([]byte, *WaylandPointerLayout, error) {
	layout := &WaylandPointerLayout{
		lister:   &WaylandLister{session: session},
		revision: session.GlobalsRevision(),
	}
	var selected [4]wl.GlobalEvent
	requests, err := layout.lister.bindInitialOutputs(ctx, globals, appendOutputGlobals(selected[:0], globals), requests)
	if err != nil {
		return nil, nil, err
	}
	return requests, layout, nil
}

// Map converts a global logical point to the normalized request's origin
// and extent. A point must be inside an actual output rather than in a gap.
func (l *WaylandPointerLayout) Map(x, y int) (localX, localY, width, height uint32, err error) {
	outputs := l.lister.outputs
	for _, o := range outputs {
		o.mu.Lock()
	}
	defer func() {
		for i := len(outputs) - 1; i >= 0; i-- {
			outputs[i].mu.Unlock()
		}
	}()
	if l.lister.session.GlobalsRevision() != l.revision {
		return 0, 0, 0, 0, fmt.Errorf("wayland output topology changed")
	}
	var left, top, right, bottom int64
	hit := false
	for i, o := range outputs {
		g := o.info.Geometry
		if !o.info.Available || o.logicalGeometry != completeLogicalGeometry {
			return 0, 0, 0, 0, fmt.Errorf("wayland logical output geometry unavailable")
		}
		x0, y0 := int64(g.X), int64(g.Y)
		x1, y1 := x0+int64(g.W), y0+int64(g.H)
		if i == 0 {
			left, top, right, bottom = x0, y0, x1, y1
		} else {
			left, top, right, bottom = min(left, x0), min(top, y0), max(right, x1), max(bottom, y1)
		}
		hit = hit || int64(x) >= x0 && int64(x) < x1 && int64(y) >= y0 && int64(y) < y1
	}
	if !hit || right-left > math.MaxUint32 || bottom-top > math.MaxUint32 {
		return 0, 0, 0, 0, fmt.Errorf("point (%d,%d) is outside supported Wayland output bounds", x, y)
	}
	return uint32(int64(x) - left), uint32(int64(y) - top), uint32(right - left), uint32(bottom - top), nil
}
