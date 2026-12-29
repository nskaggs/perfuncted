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
	const decorated = `{"id":1,"type":"root","floating_nodes":[{"id":5,"type":"floating_con","name":"Editor","rect":{"x":-900,"y":-25,"width":900,"height":575},"deco_rect":{"x":100,"y":50,"width":900,"height":25}}]}`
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
		if err := decodeSwayTree([]byte(bare), tree); err != nil {
			t.Fatal(err)
		}
		w, err = swayWindowInTree(t.Context(), tree, 5)
		if err != nil || w.Y != -25 || w.H != 575 {
			t.Fatalf("stale title bar %+v: %v", w, err)
		}
	}
}
