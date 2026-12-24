// Command check_kde checks the CLI records collected by the private KWin fixture.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"reflect"
	"slices"
	"strings"
)

type record = map[string]any

func main() {
	if err := check(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func read(name string, dst any) error {
	data, err := os.ReadFile(name + ".json")
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func check(args []string) error {
	switch args[0] {
	case "info", "input", "screen":
		return capability(args[0])
	case "desktop", "current":
		return desktop(args)
	case "covered":
		return covered(args[1])
	case "decorated":
		return decorated(args[1])
	case "state", "shadeable", "active":
		return window(args)
	}
	return fmt.Errorf("unknown KDE check %q", args[0])
}

func capability(mode string) error {
	name, key := "info", mode
	if mode == "screen" {
		name = "kwin-info"
	}
	if mode == "info" {
		key = "windows"
	}
	var info struct {
		Compositor   string
		Capabilities map[string]struct {
			Supported  *bool
			Operations []string
		}
	}
	if err := read(name, &info); err != nil {
		return err
	}
	c := info.Capabilities[key]
	if c.Supported == nil {
		return fmt.Errorf("missing %s support status", key)
	}
	if mode == "input" {
		fmt.Println(*c.Supported)
		return nil
	}
	if !*c.Supported {
		return fmt.Errorf("unsupported %s", key)
	}
	if mode == "info" && (!strings.Contains(info.Compositor, "KDE") || !strings.Contains(info.Compositor, "Wayland")) {
		return fmt.Errorf("unexpected compositor %q", info.Compositor)
	}
	if mode == "screen" && !slices.Contains(c.Operations, "background-capture") {
		return errors.New("missing background-capture")
	}
	return nil
}

func desktop(args []string) error {
	var rows []struct {
		ID, Name string
		Current  bool
	}
	if err := read("desktops", &rows); err != nil {
		return err
	}
	var ids []string
	for _, d := range rows {
		if args[0] == "current" {
			if d.ID == args[1] && d.Current {
				return nil
			}
		} else if d.Name == "PF Acceptance" {
			ids = append(ids, d.ID)
		}
	}
	if len(ids) != 1 || ids[0] == "" {
		return fmt.Errorf("unexpected desktop state: %v", rows)
	}
	fmt.Println(ids[0])
	return nil
}

func window(args []string) error {
	var rows []record
	if err := read("windows", &rows); err != nil {
		return err
	}
	var matches []record
	for _, w := range rows {
		if w["Title"] == "pf-kde-acceptance" {
			matches = append(matches, w)
		}
	}
	if len(matches) != 1 {
		return fmt.Errorf("found %d target windows", len(matches))
	}
	w := matches[0]
	switch args[0] {
	case "active":
		id, ok := w["NativeID"].(string)
		if !ok || id == "" || w["Active"] != true {
			return errors.New("target not active")
		}
		fmt.Println(id)
	case "shadeable":
		shadeable, ok := w["Shadeable"].(bool)
		if !ok {
			return errors.New("missing shadeability")
		}
		fmt.Println(shadeable)
	default:
		var want any = args[2]
		if args[2] == "true" || args[2] == "false" {
			want = args[2] == "true"
		}
		if w[args[1]] != want {
			return fmt.Errorf("%s: got %v, want %v", args[1], w[args[1]], want)
		}
	}
	return nil
}

func loadPNG(name string) (*image.NRGBA, error) {
	f, err := os.Open(name + ".png")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return nil, err
	}
	if n, ok := img.(*image.NRGBA); ok {
		return n, nil
	}
	n := image.NewNRGBA(img.Bounds())
	draw.Draw(n, n.Bounds(), img, image.Point{}, draw.Src)
	return n, nil
}

var targetColor = color.NRGBA{48, 48, 144, 255}

func pixel(img *image.NRGBA, x, y int) color.NRGBA {
	c := img.NRGBAAt(x, y)
	c.A = 255
	return c
}

func coveredMetadata(id string) error {
	var m record
	if err := read("covered", &m); err != nil {
		return err
	}
	_, mapping := m["input_mapping"]
	if m["window_id"] != id || m["mode"] != "background-kwin-frame" || m["state"] != "unknown" || mapping ||
		m["geometry_source"] != "kwin-logical-frame-geometry" || m["pixel_scale_x"] != 1.0 || m["pixel_scale_y"] != 1.0 {
		return fmt.Errorf("unexpected covered metadata: %v", m)
	}
	return nil
}

func covered(id string) error {
	if err := coveredMetadata(id); err != nil {
		return err
	}
	target, err := loadPNG("covered")
	if err != nil {
		return err
	}
	desktopFrame, err := loadPNG("desktop")
	if err != nil {
		return err
	}
	if target.Bounds() != desktopFrame.Bounds() {
		return errors.New("desktop and target size differ")
	}
	if diff := compareFrames(target, "uncovered", targetColor, false); diff != nil {
		return diff
	}
	if diff := compareFrames(desktopFrame, "desktop-after", color.NRGBA{144, 48, 48, 255}, true); diff != nil {
		return diff
	}
	before, err := observed("before")
	if err != nil {
		return err
	}
	after, err := observed("windows")
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(before, after) {
		return errors.New("window state changed during capture")
	}
	return nil
}

func observed(name string) (map[string]record, error) {
	var rows []record
	if err := read(name, &rows); err != nil {
		return nil, err
	}
	state := make(map[string]record, len(rows))
	for _, w := range rows {
		id, ok := w["NativeID"].(string)
		if !ok || id == "" || state[id] != nil {
			return nil, fmt.Errorf("invalid window ID in %s", name)
		}
		state[id] = record{}
		for _, key := range []string{"Active", "Fullscreen", "DesktopIDs", "X", "Y", "W", "H"} {
			v, found := w[key]
			if !found {
				return nil, fmt.Errorf("missing %s in %s", key, name)
			}
			state[id][key] = v
		}
	}
	return state, nil
}

func compareFrames(a *image.NRGBA, name string, want color.NRGBA, alpha bool) error {
	b, err := loadPNG(name)
	if err != nil {
		return err
	}
	size := a.Bounds().Size()
	if size != b.Bounds().Size() || pixel(a, size.X/2, size.Y/2) != want {
		return fmt.Errorf("unexpected size or center pixel for %s", name)
	}
	// Ignore Foot's blinking caret in the first 32 rows.
	for y := 32; y < size.Y; y++ {
		for x := range size.X {
			if pixel(a, x, y) != pixel(b, x, y) {
				return fmt.Errorf("%s changed at %d,%d", name, x, y)
			}
			if alpha && a.NRGBAAt(x, y).A != b.NRGBAAt(x, y).A {
				return fmt.Errorf("%s alpha changed at %d,%d", name, x, y)
			}
		}
	}
	return nil
}

func decorated(id string) error {
	var rows []struct {
		NativeID   string
		X, Y, W, H *int
	}
	if err := read("windows", &rows); err != nil {
		return err
	}
	var m record
	if err := read("decorated", &m); err != nil {
		return err
	}
	img, err := loadPNG("decorated")
	if err != nil {
		return err
	}
	for _, w := range rows {
		if w.NativeID != id {
			continue
		}
		if w.X == nil || w.Y == nil || w.W == nil || w.H == nil {
			return errors.New("incomplete window geometry")
		}
		x, y, width, height := *w.X, *w.Y, *w.W, *w.H
		want := record{
			"Min": record{"X": float64(x), "Y": float64(y)},
			"Max": record{"X": float64(x + width), "Y": float64(y + height)},
		}
		if !reflect.DeepEqual(m["screen_rect"], want) || img.Bounds().Size() != image.Pt(width, height) {
			return errors.New("decorated geometry mismatch")
		}
		if height <= 8 || pixel(img, width/2, height/2) != targetColor || pixel(img, width/2, 8) == targetColor {
			return errors.New("unexpected decorated pixels")
		}
		return nil
	}
	return errors.New("missing decorated target")
}
