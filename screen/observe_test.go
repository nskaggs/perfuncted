package screen

import (
	"image"
	"image/color"
	"image/draw"
	"testing"
)

func TestChangeCropOwnership(t *testing.T) {
	bounds := image.Rect(-4, 2, 12, 8)
	r := image.Rect(2, 4, 5, 7)
	for _, src := range []draw.Image{image.NewRGBA(bounds), image.NewNRGBA(bounds)} {
		src.Set(2, 4, color.White)
		owned, err := changeCrops(src, []image.Rectangle{r}, false)
		if err != nil {
			t.Fatal(err)
		}
		borrowed, err := changeCrops(src, []image.Rectangle{r}, true)
		if err != nil {
			t.Fatal(err)
		}
		if owned[0].Bounds() != r || borrowed[0].Bounds() != r {
			t.Fatalf("%T crop lost its source coordinates", src)
		}
		src.Set(2, 4, color.Black)
		old, _, _, _ := owned[0].At(2, 4).RGBA()
		current, _, _, _ := borrowed[0].At(2, 4).RGBA()
		if old != 0xffff || current != 0 {
			t.Fatalf("%T red values after source change: owned %d, borrowed %d", src, old, current)
		}
	}
}
