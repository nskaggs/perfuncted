package capture

import (
	"image"
	"math"
	"testing"
)

func TestPointsBoundsRepresentable(t *testing.T) {
	for _, p := range []image.Point{{X: math.MinInt}, {Y: math.MinInt}} {
		if r, err := PointsBounds([]image.Point{p, {}}); err == nil {
			t.Errorf("accepted overflowing span %v", r)
		}
		if r, err := PointsBounds([]image.Point{p}); err != nil || r.Min != p || r.Size() != image.Pt(1, 1) {
			t.Fatal("single point", r, err)
		}
	}
}
