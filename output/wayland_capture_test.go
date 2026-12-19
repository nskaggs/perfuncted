package output

import (
	"image"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

func TestWaylandCaptureGeometryMultiOutputRegion(t *testing.T) {
	makeOutput := func(id uint32, x int32) *waylandOutput {
		return &waylandOutput{
			globalID: id, normalTransform: true, logicalGeometry: completeLogicalGeometry,
			info: waylandInfo{
				Available: true, Geometry: waylandGeometry{X: x, W: 100, H: 80},
				ResolutionW: 100, ResolutionH: 80, ScaleNumerator: 1, ScaleDenominator: 1,
			},
		}
	}
	left, right := makeOutput(1, -100), makeOutput(2, 0)
	l := &WaylandLister{session: &wl.Session{}, outputs: []*waylandOutput{left, right}}
	roi := image.Rect(-90, 10, -20, 70)
	got := l.captureGeometry(roi)
	if got.Bounds != image.Rect(-100, 0, 0, 80) || got.IntegerScale != 1 || got.id != left.globalID {
		t.Fatalf("capture geometry = %+v", got)
	}
	right.revision++
	if after := l.captureGeometry(roi); after == got || after.Bounds != got.Bounds {
		t.Fatalf("unrelated output revision did not invalidate the snapshot: %+v", after)
	}
	for _, rect := range []image.Rectangle{
		{}, image.Rect(-30, 10, 35, 30), image.Rect(100, 10, 110, 20),
	} {
		if got := l.captureGeometry(rect); got != (WaylandCaptureGeometry{}) {
			t.Errorf("unattested region %v accepted: %+v", rect, got)
		}
	}
	right.info.Geometry.X = -65
	if got := l.captureGeometry(roi); got != (WaylandCaptureGeometry{}) {
		t.Errorf("overlapping region accepted: %+v", got)
	}
	right.info.Geometry.X = 0
	right.info.ScaleNumerator = 2
	if got := l.captureGeometry(roi); got != (WaylandCaptureGeometry{}) {
		t.Errorf("mixed-scale desktop yielded capture geometry: %+v", got)
	}
}
