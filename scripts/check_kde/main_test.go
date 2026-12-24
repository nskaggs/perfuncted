package main

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"strings"
	"testing"
)

func write(t *testing.T, name string, b []byte) {
	t.Helper()
	if err := os.WriteFile(name, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func expect(t *testing.T, ok bool, commands ...string) {
	t.Helper()
	for _, cmd := range commands {
		if err := check(strings.Fields(cmd)); (err == nil) != ok {
			t.Errorf("%q want success=%v, got %v", cmd, ok, err)
		}
	}
}

func TestRecords(t *testing.T) {
	t.Chdir(t.TempDir())
	write(t, "info.json", []byte(`{"compositor":"KDE Wayland","capabilities":{"windows":{"supported":true},"input":{"supported":false}}}`))
	write(t, "kwin-info.json", []byte(`{"capabilities":{"screen":{"supported":true,"operations":["background-capture"]}}}`))
	write(t, "desktops.json", []byte(`[{"name":"PF Acceptance","id":"abc","current":true}]`))
	const target = `{"Title":"pf-kde-acceptance","NativeID":"target","Active":true,"DesktopIDs":"abc","Shadeable":false}`
	write(t, "windows.json", []byte("["+target+"]"))
	expect(t, true, "info", "screen", "input", "desktop", "current abc", "state Active true", "state DesktopIDs abc", "shadeable", "active")
	expect(t, false, "state Active false", "current other", "state Missing false")
	write(t, "windows.json", []byte("["+target+","+target+"]"))
	write(t, "info.json", []byte(`{"compositor":"Wayland","capabilities":{"windows":{"supported":true}}}`))
	write(t, "kwin-info.json", []byte(`{"capabilities":{"screen":{"supported":true}}}`))
	write(t, "desktops.json", []byte(`[{"name":"PF Acceptance","id":"a"},{"name":"PF Acceptance","id":"b"}]`))
	expect(t, false, "state Active true", "active", "shadeable", "info", "input", "screen", "desktop", "current a")
}

func TestFrames(t *testing.T) {
	t.Chdir(t.TempDir())
	const windows = `[{"NativeID":"target","Active":false,"Fullscreen":true,"DesktopIDs":"abc","X":-2,"Y":3,"W":64,"H":80}]`
	const metadata = `{"window_id":"target","mode":"background-kwin-frame","state":"unknown","geometry_source":"kwin-logical-frame-geometry","pixel_scale_x":1,"pixel_scale_y":1}`
	write(t, "windows.json", []byte(windows))
	write(t, "before.json", []byte(windows))
	write(t, "covered.json", []byte(metadata))
	write(t, "decorated.json", []byte(`{"screen_rect":{"Min":{"X":-2,"Y":3},"Max":{"X":62,"Y":83}}}`))
	img := image.NewNRGBA(image.Rect(0, 0, 64, 80))
	save := func(name string) {
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		write(t, name+".png", b.Bytes())
	}
	draw.Draw(img, img.Bounds(), image.NewUniform(targetColor), image.Point{}, draw.Src)
	save("covered")
	img.Set(32, 8, color.Black)
	save("uncovered")
	save("decorated")
	img.Set(2, 33, color.Black)
	save("bad")
	draw.Draw(img, img.Bounds(), image.NewUniform(color.NRGBA{144, 48, 48, 255}), image.Point{}, draw.Src)
	save("desktop")
	save("desktop-after")
	expect(t, true, "covered target", "decorated target")
	expect(t, false, "covered other", "decorated other")
	write(t, "before.json", []byte(strings.Replace(windows, "false", "true", 1)))
	expect(t, false, "covered target")
	write(t, "before.json", []byte(windows))
	write(t, "covered.json", []byte(strings.Replace(metadata, "{", `{"input_mapping":null,`, 1)))
	expect(t, false, "covered target")
	write(t, "covered.json", []byte(metadata))
	if err := os.Rename("bad.png", "uncovered.png"); err != nil {
		t.Fatal(err)
	}
	expect(t, false, "covered target")
	save("decorated")
	expect(t, false, "decorated target")
}

func TestDecoratedRequiresCompleteGeometryAndInBoundsSample(t *testing.T) {
	t.Chdir(t.TempDir())
	const window = `[{"NativeID":"target","X":0,"Y":0,"W":64,"H":80}]`
	const meta = `{"screen_rect":{"Min":{"X":0,"Y":0},"Max":{"X":64,"Y":80}}}`
	save := func(height int) {
		img := image.NewNRGBA(image.Rect(0, 0, 64, height))
		img.SetNRGBA(32, height/2, targetColor)
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		write(t, "decorated.png", b.Bytes())
	}
	save(80)
	write(t, "windows.json", []byte(window))
	write(t, "decorated.json", []byte(meta))
	expect(t, true, "decorated target")
	write(t, "decorated.json", []byte(strings.Replace(meta, `"X":0,`, "", 1)))
	expect(t, false, "decorated target")
	write(t, "decorated.json", []byte(meta))
	write(t, "windows.json", []byte(strings.Replace(window, `"X":0,`, "", 1)))
	expect(t, false, "decorated target")
	save(8)
	write(t, "windows.json", []byte(strings.Replace(window, "80", "8", 1)))
	write(t, "decorated.json", []byte(strings.Replace(meta, "80", "8", 1)))
	expect(t, false, "decorated target")
}
