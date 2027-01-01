//go:build linux

package window

import (
	"encoding/json"
	"math"
	"testing"
)

func TestSwayFrame(t *testing.T) {
	r := swayRect{X: -1000, Y: -75, W: 900, H: 575}
	bar := swayRect{X: -1000, Y: -100, W: 900, H: 25}
	for _, tt := range []struct {
		name             string
		decoration, want swayRect
	}{
		{"normal", bar, swayRect{X: -1000, Y: -100, W: 900, H: 600}},
		{"borderless", swayRect{}, r},
		{"tab", swayRect{X: -1000, Y: -100, W: 450, H: 25}, r},
		{"different column", swayRect{X: 0, Y: -100, W: 900, H: 25}, r},
		{"gap", swayRect{X: -1000, Y: -101, W: 900, H: 25}, r},
		{"overlap", swayRect{X: -1000, Y: -99, W: 900, H: 25}, r},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := swayNode{Rect: r, Decoration: tt.decoration}
			if got := n.frame(); got != tt.want {
				t.Fatalf("frame %+v, want %+v", got, tt.want)
			}
		})
	}
	for _, h := range []int{0, -1, math.MaxInt} {
		r.H = h
		if got := (&swayNode{Rect: r, Decoration: bar}).frame(); got != r {
			t.Fatalf("modified invalid or overflowing frame: %+v", got)
		}
	}
}

func TestSwayFrameBothReadersAndReuse(t *testing.T) {
	const decorated = `{"id":1,"type":"root","floating_nodes":[{"id":5,"type":"floating_con","name":"Editor","rect":{"x":-900,"y":-25,"width":900,"height":575},"deco_rect":{"x":100,"y":50,"width":900,"height":25},"window_rect":{"x":2,"y":0,"width":896,"height":573}}]}`
	const bare = `{"id":1,"type":"root","floating_nodes":[{"id":5,"type":"floating_con","name":"Editor","rect":{"x":-900,"y":-25,"width":900,"height":575}}]}`
	var root, standard swayNode
	if !readSwaySnapshot([]byte(decorated), &root) {
		t.Fatal("native Sway reader rejected a decoration")
	}
	if err := json.Unmarshal([]byte(decorated), &standard); err != nil {
		t.Fatal(err)
	}
	for _, tree := range []*swayNode{&root, &standard} {
		w, err := swayWindowInTree(t.Context(), tree, 5)
		if err != nil || w.X != -900 || w.Y != -50 || w.W != 900 || w.H != 600 {
			t.Fatalf("decorated %+v: %v", w, err)
		}
		if w.FrameGeometry != (Geometry{X: -900, Y: -50, W: 900, H: 600}) ||
			w.ClientGeometry != (Geometry{X: -898, Y: -25, W: 896, H: 573}) {
			t.Fatalf("paired geometry %+v", w)
		}
		if err := decodeSwayTree([]byte(bare), tree, ""); err != nil {
			t.Fatal(err)
		}
		w, err = swayWindowInTree(t.Context(), tree, 5)
		if err != nil || w.Y != -25 || w.H != 575 || w.ClientGeometry.Available() {
			t.Fatalf("stale title bar %+v: %v", w, err)
		}
	}
}

func TestSwayTiledClientBoundsWithSharedDecoration(t *testing.T) {
	node := swayNode{
		Type: "con", Rect: swayRect{X: -1024, Y: 50, W: 1024, H: 718},
		Decoration: swayRect{X: 0, Y: 25, W: 1024, H: 25},
		WindowRect: swayRect{X: 3, Y: 0, W: 1018, H: 715},
	}
	got := node.windowInfo()
	if got.FrameGeometry.Available() || got.ClientGeometry != (Geometry{X: -1021, Y: 50, W: 1018, H: 715}) {
		t.Fatalf("shared decoration bounds %+v", got)
	}
	node.WindowRect.Y = 50
	if got := node.windowInfo(); got.ClientGeometry.Available() {
		t.Fatalf("ambiguous titlebar offset yielded client bounds %+v", got)
	}
}
