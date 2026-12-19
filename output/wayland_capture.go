package output

import (
	"context"
	"image"

	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

// WaylandCaptureMonitor owns a Wayland connection for checking output geometry
// around a compositor capture on another connection.
type WaylandCaptureMonitor struct {
	lister *WaylandLister
}

// WaylandCaptureGeometry identifies an untransformed capture output.
// Two observations compare equal only while the monitor
// has received no output or registry changes.
type WaylandCaptureGeometry struct {
	Bounds           image.Rectangle
	id               uint32
	Scale125         bool
	IntegerScale     int
	outputRevision   uint64
	registryRevision uint64
	topologyRevision uint64
}

// OutputID identifies the observed output in the Wayland registry.
func (g WaylandCaptureGeometry) OutputID() uint32 { return g.id }

// NewWaylandCaptureMonitor takes ownership of a private registry connection
// and binds its output globals to monitor changes.
func NewWaylandCaptureMonitor(ctx context.Context, registry *wl.Session) (*WaylandCaptureMonitor, error) {
	lister, err := initWaylandLister(ctx, registry, true)
	if err != nil {
		return nil, err
	}
	return &WaylandCaptureMonitor{lister: lister}, nil
}

// PeerPID reports the owner of the monitor's Wayland connection.
func (m *WaylandCaptureMonitor) PeerPID() (uint32, error) {
	return m.lister.session.Ctx.PeerPID()
}

// Snapshot synchronizes with the compositor. An empty result means the
// current output arrangement cannot establish physical crop geometry.
func (m *WaylandCaptureMonitor) Snapshot(ctx context.Context) (WaylandCaptureGeometry, error) {
	return m.SnapshotRegion(ctx, image.Rectangle{})
}

// SnapshotRegion can also attest a complete region on one output of a
// normal, unit-scale desktop. An empty region
// retains the single-output workspace check.
func (m *WaylandCaptureMonitor) SnapshotRegion(ctx context.Context, region image.Rectangle) (WaylandCaptureGeometry, error) {
	var geometry WaylandCaptureGeometry
	err := m.lister.withCurrentOutputs(ctx, func() { geometry = m.lister.captureGeometry(region) })
	if err != nil {
		return WaylandCaptureGeometry{}, err
	}
	return geometry, nil
}

func (l *WaylandLister) captureGeometry(region image.Rectangle) WaylandCaptureGeometry {
	l.outputsMu.RLock()
	defer l.outputsMu.RUnlock()
	if len(l.outputs) != 1 {
		if len(l.outputs) > 1 && !region.Empty() {
			return l.unitScaleRegionGeometry(region)
		}
		return WaylandCaptureGeometry{}
	}
	return l.singleOutputCaptureGeometry(l.outputs[0])
}

func (l *WaylandLister) singleOutputCaptureGeometry(o *waylandOutput) WaylandCaptureGeometry {
	o.mu.Lock()
	defer o.mu.Unlock()
	info := o.info.snapshot()
	g := info.Geometry
	if !info.Available || !o.normalTransform ||
		o.logicalGeometry != completeLogicalGeometry || g.X != 0 || g.Y != 0 {
		return WaylandCaptureGeometry{}
	}
	geometry := WaylandCaptureGeometry{
		Bounds: image.Rect(0, 0, g.W, g.H),
		id:     o.globalID, outputRevision: o.revision, registryRevision: l.session.GlobalsRevision(),
	}
	scale := info.ScaleNumerator
	if scale > 0 && info.ScaleDenominator == 1 &&
		int64(info.ResolutionW) == int64(g.W)*int64(scale) &&
		int64(info.ResolutionH) == int64(g.H)*int64(scale) {
		geometry.Bounds.Max = image.Pt(info.ResolutionW, info.ResolutionH)
		geometry.IntegerScale = scale
		return geometry
	}
	if info.ScaleNumerator != 5 || info.ScaleDenominator != 4 ||
		int64(info.ResolutionW)*4 != int64(g.W)*5 || int64(info.ResolutionH)*4 != int64(g.H)*5 {
		return WaylandCaptureGeometry{}
	}
	geometry.Bounds.Max = image.Pt(info.ResolutionW, info.ResolutionH)
	geometry.Scale125 = true
	return geometry
}

// unitScaleRegionGeometry runs under outputsMu. The sum of monotonic
// revisions records changes on other outputs as well as the selected one.
func (l *WaylandLister) unitScaleRegionGeometry(region image.Rectangle) WaylandCaptureGeometry {
	var selected WaylandCaptureGeometry
	var revision uint64
	for _, o := range l.outputs {
		o.mu.Lock()
		info, valid, changed := o.info, o.normalTransform && o.logicalGeometry == completeLogicalGeometry, o.revision
		o.mu.Unlock()
		g := info.Geometry
		if !valid || !info.Available || info.ScaleNumerator != 1 || info.ScaleDenominator != 1 ||
			g.W <= 0 || g.H <= 0 || info.ResolutionW != g.W || info.ResolutionH != g.H {
			return WaylandCaptureGeometry{}
		}
		revision += changed
		bounds := image.Rect(int(g.X), int(g.Y), int(int64(g.X)+int64(g.W)), int(int64(g.Y)+int64(g.H)))
		if !region.Overlaps(bounds) {
			continue
		}
		if selected.id != 0 || !region.In(bounds) {
			return WaylandCaptureGeometry{}
		}
		selected = WaylandCaptureGeometry{Bounds: bounds, IntegerScale: 1, id: o.globalID}
	}
	if selected.id == 0 {
		return WaylandCaptureGeometry{}
	}
	selected.registryRevision = l.session.GlobalsRevision()
	selected.topologyRevision = revision
	return selected
}

// Close releases the monitor's private Wayland connection.
func (m *WaylandCaptureMonitor) Close() error {
	return m.lister.Close()
}
