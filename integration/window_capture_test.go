//go:build integration
// +build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestSwayFractionalWindowCapture(t *testing.T) {
	binary := integrationCLIBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	desktop, err := perfuncted.Open(perfuncted.WithStartupContext(ctx),
		perfuncted.WithHeadless(perfuncted.SessionConfig{Resolution: image.Pt(1280, 720)}),
		perfuncted.Require(perfuncted.CapabilityScreen, perfuncted.CapabilityWindows, perfuncted.CapabilityInput))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = desktop.Close() })
	log, err := os.Create(filepath.Join(t.TempDir(), "client.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	_, stop, _ := startWaylandMotionFixture(t, ctx, desktop.Env(), log)
	t.Cleanup(stop)
	target, err := desktop.Windows().WithContext(ctx).Wait(window.Match{AppID: "wev", Active: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "window.png")
	t.Run("cross-session", func(t *testing.T) {
		checkSwayWindowCaptureSession(t, ctx, desktop, target.CachedInfo())
	})
	t.Run("region-metadata", func(t *testing.T) {
		metadata := filepath.Join(t.TempDir(), "capture.json")
		cmd := exec.CommandContext(ctx, binary, "screenshot", "--rect", "10,20,70,80", "--out", path, "--metadata", metadata)
		cmd.Env = desktop.Env()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("capture region with provenance: %v: %s", err, out)
		}
		contents, err := os.ReadFile(metadata)
		if err != nil {
			t.Fatal(err)
		}
		var provenance screen.CaptureProvenance
		if err := json.Unmarshal(contents, &provenance); err != nil {
			t.Fatal(err)
		}
		if provenance.SessionID == "" || provenance.OutputID == "" || provenance.FrameNamespace == "" || provenance.FrameID == 0 || provenance.Generation == 0 {
			t.Fatalf("missing region provenance: %+v", provenance)
		}
		cmd = exec.CommandContext(ctx, binary, "screenshot", "--rect", "10,20,70,80", "--out", path, "--metadata", metadata)
		cmd.Env = desktop.Env()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("capture region in a new process: %v: %s", err, out)
		}
		nextBytes, err := os.ReadFile(metadata)
		if err != nil {
			t.Fatal(err)
		}
		var next screen.CaptureProvenance
		if err := json.Unmarshal(nextBytes, &next); err != nil {
			t.Fatal(err)
		}
		if next.FrameNamespace == "" || provenance.FrameNamespace == next.FrameNamespace {
			t.Fatalf("captures in separate processes share a frame namespace: %q and %q", provenance.FrameNamespace, next.FrameNamespace)
		}
	})
	for _, scale := range []string{"1", "1.5"} {
		t.Run(scale, func(t *testing.T) {
			cmd := exec.CommandContext(ctx, "swaymsg", "-s", desktop.SwaySocket(), "output", "*", "scale", scale)
			cmd.Env = desktop.Env()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("scale output: %v: %s", err, out)
			}
			id := target.CachedInfo().StableID()
			metadata := filepath.Join(t.TempDir(), "window.json")
			cmd = exec.CommandContext(ctx, binary, "screenshot", "--id", id, "--out", path, "--metadata", metadata)
			cmd.Env = desktop.Env()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("capture fully visible window at scale %s: %v: %s", scale, err, out)
			}
			checkSwayWindowCaptureEdges(t, path, metadata, scale)
			if scale == "1" {
				certifySwayWindowWatch(t, ctx, desktop, target, binary)
			}
			if scale == "1.5" {
				certifyMappedWaylandRecipient(t, ctx, desktop, log.Name(), id)
			}
		})
	}
	t.Run("2.75", func(t *testing.T) {
		cmd := exec.CommandContext(ctx, "swaymsg", "-s", desktop.SwaySocket(), "output", "*", "scale", "2.75")
		cmd.Env = desktop.Env()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("scale output: %v: %s", err, out)
		}
		frame, err := desktop.Screen().WithContext(ctx).Capture()
		if err != nil {
			t.Fatal(err)
		}
		mapping, ok := frame.Provenance()
		if !ok || mapping.SourceScaleX != 2.75 || mapping.PixelBounds.Size() != image.Pt(1280, 720) {
			t.Fatalf("invalid scale 2.75 provenance: %+v", mapping)
		}
		if _, err := mapping.PixelPoint(mapping.DesktopRect.Max.Sub(image.Pt(1, 1))); err != nil {
			t.Fatalf("last logical cell is uncovered: %v", err)
		}
	})
	t.Run("rotated", func(t *testing.T) {
		cmd := exec.CommandContext(ctx, "swaymsg", "-s", desktop.SwaySocket(), "output", "*", "transform", "90", "scale", "1.5")
		cmd.Env = desktop.Env()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("rotate output: %v: %s", err, out)
		}
		frame, err := desktop.Screen().WithContext(ctx).Capture()
		if err != nil {
			t.Fatal(err)
		}
		mapping, ok := frame.Provenance()
		if !ok || mapping.OutputTransform != "90" || mapping.SourceScaleX != 1.5 || mapping.PixelBounds.Size() != image.Pt(720, 1280) {
			t.Fatalf("unexpected rotated output mapping: %+v", mapping)
		}
		certifySwayCaptureOrientation(t, ctx, desktop)
	})
	t.Run("mixed-scale-negative-origin", func(t *testing.T) {
		var outputs []struct {
			Name   string
			Active bool
		}
		sway := func(args ...string) []byte {
			t.Helper()
			cmd := exec.CommandContext(ctx, "swaymsg", append([]string{"-s", desktop.SwaySocket()}, args...)...)
			cmd.Env = desktop.Env()
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("swaymsg %v: %v: %s", args, err, out)
			}
			return out
		}
		if err := json.Unmarshal(sway("-t", "get_outputs", "-r"), &outputs); err != nil || len(outputs) != 1 {
			t.Fatalf("initial headless outputs: %+v, %v", outputs, err)
		}
		primary := outputs[0].Name
		sway("output", primary, "pos", "0", "0", "transform", "normal", "scale", "1.5")
		sway("create_output")
		if err := json.Unmarshal(sway("-t", "get_outputs", "-r"), &outputs); err != nil || len(outputs) != 2 {
			t.Fatalf("mixed-scale outputs: %+v, %v", outputs, err)
		}
		for _, output := range outputs {
			if output.Name != primary {
				sway("--", "output", output.Name, "mode", "800x600", "pos", "-800", "0", "scale", "1")
			}
		}
		view := desktop.Screen().WithContext(ctx)
		region := image.Rect(-800, 20, -749, 63)
		frame, err := view.Capture(region)
		if err != nil {
			t.Fatal(err)
		}
		mapping, ok := frame.Provenance()
		center := frame.Image.Bounds().Min.Add(image.Pt(25, 21))
		point, err := frame.ScreenPoint(center)
		if !ok || mapping.DesktopRect != region || mapping.SourceDesktop.Min != image.Pt(-800, 0) ||
			mapping.SourceScaleX != 1 || mapping.OutputID == primary || point != image.Pt(-775, 41) || err != nil {
			t.Fatalf("secondary region: %+v, point %v, %v", mapping, point, err)
		}
		if _, err := view.Capture(image.Rect(-10, 20, 10, 40)); !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
			t.Fatalf("mixed-output region error: %v", err)
		}
	})
}

func checkSwayWindowCaptureEdges(t *testing.T, path, metadata, scale string) {
	t.Helper()
	data, err := os.ReadFile(metadata)
	if err != nil {
		t.Fatal(err)
	}
	var window screen.WindowCapture
	if err := json.Unmarshal(data, &window); err != nil || window.RecordedProvenance == nil {
		t.Fatalf("missing capture metadata: %v", err)
	}
	wantScale, err := strconv.ParseFloat(scale, 64)
	if err != nil {
		t.Fatal(err)
	}
	p := window.RecordedProvenance
	sourceEdge := func(point image.Point) image.Point {
		offset := point.Sub(p.SourceDesktop.Min)
		return p.SourceFrame.Min.Add(image.Pt(int(math.Round(float64(offset.X)*wantScale)), int(math.Round(float64(offset.Y)*wantScale))))
	}
	pixels := image.Rectangle{Min: sourceEdge(window.ScreenRect.Min), Max: sourceEdge(window.ScreenRect.Max)}
	if window.PixelScaleX != wantScale || window.PixelScaleY != wantScale || p.SourcePixels != pixels {
		t.Fatalf("scale %s capture source bounds %+v, want %v", scale, p, pixels)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	pngConfig, err := png.DecodeConfig(file)
	if err != nil || image.Pt(pngConfig.Width, pngConfig.Height) != pixels.Size() || window.PixelBounds != p.PixelBounds {
		t.Fatalf("scale %s PNG bounds %+v, metadata %v, want dimensions %v: %v", scale, pngConfig, window.PixelBounds, pixels.Size(), err)
	}
	last := image.Pt(1, 1)
	for _, pair := range [][2]image.Point{{p.PixelBounds.Min, window.ScreenRect.Min}, {p.PixelBounds.Max.Sub(last), window.ScreenRect.Max.Sub(last)}} {
		if point, err := p.DesktopPoint(pair[0]); err != nil || point != pair[1] {
			t.Fatalf("scale %s maps pixel %v to %v, want %v: %v", scale, pair[0], point, pair[1], err)
		}
	}
}

func certifyMappedWaylandRecipient(t *testing.T, ctx context.Context, desktop *perfuncted.Session, log, id string) {
	t.Helper()
	region := image.Rect(90, 100, 160, 160)
	frame, err := desktop.Screen().WithContext(ctx).Capture(region)
	if err != nil {
		t.Fatal(err)
	}
	mapping, ok := frame.Provenance()
	if !ok || mapping.SourceScaleX != 1.5 {
		t.Fatalf("missing fractional capture mapping: %+v", mapping)
	}
	input := desktop.Input().WithContext(ctx)
	// The input connection opened at 1280x720. Its first action after
	// scaling must already use the smaller logical desktop.
	start := releaseLogSize(t, log)
	if err := input.Click(1000, 300); err == nil || !strings.Contains(err.Error(), "outside supported Wayland output bounds") {
		t.Errorf("click outside scaled desktop: %v", err)
	}
	if err := input.Click(300, 200, 3); err != nil {
		t.Fatal(err)
	}
	trace := waitReleaseLog(t, log, func(s string) bool {
		return slices.Contains(waylandButtonTransitions(s[start:]), "273:0")
	})
	if got := waylandButtonTransitions(trace[start:]); !slices.Equal(got, []string{"273:1", "273:0"}) {
		t.Fatalf("buttons received after scaling: %v", got)
	}
	points := []image.Point{{X: 94, Y: 107}, {X: 112, Y: 119}, {X: 141, Y: 126}}
	move := func(desktopPoint image.Point) {
		pixel, err := mapping.PixelPoint(desktopPoint)
		if err != nil {
			t.Fatal(err)
		}
		point, err := frame.ScreenPoint(pixel)
		if err != nil || point != desktopPoint {
			t.Fatalf("pixel %v mapped to %v, want %v: %v", pixel, point, desktopPoint, err)
		}
		if err := input.MouseMove(point.X, point.Y); err != nil {
			t.Fatal(err)
		}
	}
	offset := releaseLogSize(t, log)
	move(points[0])
	warmup := waitReleaseLog(t, log, func(trace string) bool {
		tail := trace[offset:]
		return strings.Contains(tail, "enter:") || releaseMotionPattern.MatchString(tail)
	})
	offset = len(warmup)
	origin := swayRecipientOrigin(t, ctx, desktop, id)
	for _, point := range points[1:] {
		move(point)
		trace := waitReleaseLog(t, log, func(trace string) bool { return releaseMotionPattern.MatchString(trace[offset:]) })
		position := releaseMotionPattern.FindStringSubmatch(trace[offset:])
		want := point.Sub(origin)
		for axis, coordinate := range []int{want.X, want.Y} {
			seen, err := strconv.ParseFloat(position[axis+1], 64)
			if err != nil || absRelease(seen-float64(coordinate)) > 1 {
				t.Fatalf("recipient motion %v, want local point %v (desktop %v, surface origin %v)", position, want, point, origin)
			}
		}
		offset = len(trace)
	}
}

func swayRecipientOrigin(t *testing.T, ctx context.Context, desktop *perfuncted.Session, id string) image.Point {
	t.Helper()
	cmd := exec.CommandContext(ctx, "swaymsg", "-s", desktop.SwaySocket(), "-t", "get_tree", "-r")
	cmd.Env = desktop.Env()
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	type node struct {
		ID         json.Number
		Rect       struct{ X, Y int }
		WindowRect struct{ X, Y int } `json:"window_rect"`
		Nodes      []*node
		Floating   []*node `json:"floating_nodes"`
	}
	var root node
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatal(err)
	}
	queue := []*node{&root}
	for len(queue) != 0 {
		entry := queue[0]
		queue = queue[1:]
		if entry.ID.String() == id {
			return image.Pt(entry.Rect.X+entry.WindowRect.X, entry.Rect.Y+entry.WindowRect.Y)
		}
		queue = append(queue, entry.Nodes...)
		queue = append(queue, entry.Floating...)
	}
	t.Fatalf("native Sway tree omitted recipient %s", id)
	return image.Point{}
}

func certifySwayCaptureOrientation(t *testing.T, ctx context.Context, desktop *perfuncted.Session) {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "background.png"))
	if err != nil {
		t.Fatal(err)
	}
	palette := []color.RGBA{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}, {255, 255, 0, 255}}
	background := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := range 32 {
		for x := range 32 {
			background.SetRGBA(x, y, palette[x/16+2*(y/16)])
		}
	}
	if err := errors.Join(png.Encode(file, background), file.Close()); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "swaymsg", "-s", desktop.SwaySocket(),
		"[app_id=wev] floating enable, resize set 280 240, move position center; output * bg "+file.Name()+" stretch")
	cmd.Env = desktop.Env()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("set rotated output background: %v: %s", err, out)
	}
	var got []color.RGBA
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		frame, err := desktop.Screen().WithContext(ctx).Capture()
		if err != nil {
			t.Fatal(err)
		}
		max := frame.Image.Bounds().Max
		got = got[:0]
		for _, p := range []image.Point{{X: 16, Y: 16}, {X: max.X - 16, Y: 16}, {X: 16, Y: max.Y - 16}, {X: max.X - 16, Y: max.Y - 16}} {
			c := color.RGBAModel.Convert(frame.Image.At(p.X, p.Y)).(color.RGBA)
			channel := func(value uint8) uint8 {
				if value >= 180 {
					return 255
				}
				return 0
			}
			got = append(got, color.RGBA{R: channel(c.R), G: channel(c.G), B: channel(c.B), A: c.A})
		}
		if slices.Equal(got, palette) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("rotated desktop corners: got %v, want %v", got, palette)
}

func TestWindowCaptureIntegration(t *testing.T) {
	s := mustSuite(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	match := window.Match{}
	if s.mode == displayHeadlessX11 || s.mode == displayNestedX11 {
		id := newX11CaptureFixture(t, ctx, s.rt.Get("DISPLAY"))
		match.ID = &id
	} else {
		match.TitleContains = launchWindowCaptureEditor(t, s)
	}
	target, err := s.pf.Windows().WithContext(ctx).Wait(match, perfuncted.WaitEvery(250*time.Millisecond))
	if err != nil {
		t.Fatalf("find capture fixture: %v", err)
	}
	before, err := target.WithContext(ctx).Info()
	if err != nil {
		t.Fatalf("read window geometry: %v", err)
	}
	capture, err := s.pf.Screen().WithContext(ctx).CaptureWindow(target)
	if before.W <= 0 || before.H <= 0 {
		if !errors.Is(err, perfuncted.ErrUnsupported) {
			t.Fatalf("geometry-unavailable backend capture error=%v, want ErrUnsupported", err)
		}
		t.Logf("%s reports no window bounds; capture was rejected as unsupported", s.mode)
		return
	}
	want := image.Rect(before.X, before.Y, before.X+before.W, before.Y+before.H)
	if err != nil {
		t.Fatalf("capture window with geometry %v: %v", want, err)
	}
	if capture.WindowID != target.ID().String() || capture.ScreenRect != want || capture.Capture.ScreenRect != want {
		t.Fatalf("window capture metadata=%+v, want id=%q rect=%v", capture, target.ID().String(), want)
	}
	if capture.Capture.Image == nil || capture.Capture.Image.Bounds().Empty() {
		t.Fatalf("window capture returned empty pixels: %+v", capture.Capture.Image)
	}
	if capture.PixelScaleX <= 0 || capture.PixelScaleY <= 0 || capture.PixelScaleX != capture.PixelScaleY {
		t.Fatalf("capture scale=(%v,%v), want equal positive scale", capture.PixelScaleX, capture.PixelScaleY)
	}
	if capture.Mode != screen.WindowCaptureVisibleScreenCrop {
		t.Fatalf("capture mode=%q", capture.Mode)
	}
	if s.mode == displayHeadlessX11 || s.mode == displayNestedX11 {
		display := s.rt.Get("DISPLAY")
		conn, err := xgb.NewConnDisplay(display)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		root := xproto.Setup(conn).DefaultScreen(conn).Root
		if p := capture.RecordedProvenance; p == nil || p.SessionID != display || p.OutputID != fmt.Sprintf("root:%#x", root) {
			t.Fatalf("capture omitted its native X11 display or root: %+v", p)
		}
	}
	t.Logf("%s captured window %q at %v with pixel scale (%v,%v)", s.mode, capture.WindowID, capture.ScreenRect, capture.PixelScaleX, capture.PixelScaleY)
	if info, infoErr := target.WithContext(ctx).Info(); infoErr != nil {
		t.Fatalf("refresh window after capture: %v", infoErr)
	} else if info.StableID() != before.StableID() {
		t.Fatalf("selected window changed after capture: %q -> %q", before.StableID(), info.StableID())
	}
}

func launchWindowCaptureEditor(t *testing.T, s *suite) string {
	t.Helper()
	var app *appSpec
	for _, candidate := range requiredApps(t) {
		if !candidate.isBrowser {
			selected := candidate
			app = &selected
			break
		}
	}
	if app == nil {
		t.Skip("no supported editor application is installed")
	}
	app.saveFile = filepath.Join(t.TempDir(), app.name+"-window-capture.txt")
	if err := os.WriteFile(app.saveFile, nil, 0o600); err != nil {
		t.Fatalf("create temporary editor document: %v", err)
	}
	cmd, err := launchApp(s.rt, *app, app.extraEnvFor(s.mode)...)
	if err != nil {
		t.Fatalf("launch %s: %v", app.name, err)
	}
	t.Cleanup(func() { terminateCmd(cmd, 5*time.Second) })
	return app.winMatch
}

func newX11CaptureFixture(t *testing.T, ctx context.Context, display string) uint64 {
	t.Helper()
	// A fixed window keeps the frame stable while Openbox manages it. Editors
	// can restore or maximize themselves after appearing in the client list.
	conn, err := xgb.NewConnDisplayContext(ctx, display)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Abort)
	root := xproto.Setup(conn).DefaultScreen(conn)
	win, err := xproto.NewWindowId(conn)
	if err != nil {
		t.Fatal(err)
	}
	if err := xproto.CreateWindowChecked(conn, root.RootDepth, win, root.Root, 100, 100, 160, 100, 0,
		xproto.WindowClassInputOutput, root.RootVisual, xproto.CwBackPixel, []uint32{0x0000ff}).Check(); err != nil {
		t.Fatal(err)
	}
	class := []byte("pf-window-capture\x00PerfunctedFixture\x00")
	if err := xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, win, xproto.AtomWmClass,
		xproto.AtomString, 8, uint32(len(class)), class).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.MapWindowChecked(conn, win).Check(); err != nil {
		t.Fatal(err)
	}
	return uint64(win)
}

func checkSwayWindowCaptureSession(t *testing.T, ctx context.Context, selected *perfuncted.Session, info window.Info) {
	t.Helper()
	other, err := perfuncted.Open(perfuncted.WithStartupContext(ctx),
		perfuncted.WithHeadless(perfuncted.SessionConfig{Resolution: image.Pt(1280, 720)}),
		perfuncted.Require(perfuncted.CapabilityScreen, perfuncted.CapabilityWindows))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	screenshotter, err := screen.OpenRuntimeContext(ctx, env.FromEnviron(other.Env()))
	if err != nil {
		t.Fatal(err)
	}
	manager, err := window.NewSwayManagerRuntimeContext(ctx, env.FromEnviron(selected.Env()))
	if err != nil {
		t.Fatal(err)
	}
	mixed := perfuncted.NewSessionForTesting(screenshotter, nil, manager, nil, nil)
	t.Cleanup(func() { _ = mixed.Close() })
	target, err := mixed.Windows().WithContext(ctx).Find(window.Match{ID: &info.ID})
	if err != nil {
		t.Fatal(err)
	}
	rect := image.Rect(info.X, info.Y, info.X+info.W, info.Y+info.H)
	frame, err := mixed.Screen().WithContext(ctx).Capture(rect)
	if err != nil {
		t.Fatal(err)
	}
	provenance, ok := frame.Provenance()
	if !ok || provenance.SessionID == "" || provenance.SessionID == info.SessionID || frame.ScreenRect != rect {
		t.Fatalf("fixture needs identical geometry with different Sway sessions: window=%+v, source=%+v", info, provenance)
	}
	if _, err := mixed.Screen().WithContext(ctx).CaptureWindow(target); !errors.Is(err, perfuncted.ErrUnsupported) {
		t.Fatalf("capture should refuse a raster from the other Sway session: %v", err)
	}
}

func certifySwayWindowWatch(t *testing.T, ctx context.Context, desktop *perfuncted.Session, target *perfuncted.Window, binary string) {
	t.Helper()
	setPosition := func(x, y string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "swaymsg", "-s", desktop.SwaySocket(), "output", "*", "position", x, y)
		cmd.Env = desktop.Env()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("position Sway output: %v: %s", err, out)
		}
	}
	setPosition("20", "30")
	defer setPosition("0", "0")
	info, err := target.WithContext(ctx).Info()
	if err != nil {
		t.Fatal(err)
	}
	rect := image.Rect(info.X, info.Y, info.X+info.W, info.Y+info.H)
	if rect.Min == (image.Point{}) {
		t.Fatal("Sway window watch fixture needs a nonzero window origin")
	}
	watch, err := desktop.Screen().WithContext(ctx).Watch(perfuncted.ScreenWatchOptions{Window: target, IncludePixels: true})
	if err != nil {
		t.Fatal(err)
	}
	frame, ok := <-watch.Frames()
	if err := watch.Close(); err != nil {
		t.Fatal(err)
	}
	if !ok || frame.ScreenRect != rect || frame.ImageBounds != rect || frame.Provenance == nil ||
		frame.Provenance.PixelBounds != rect || len(frame.Pixels) != 1 {
		t.Errorf("Go window watch: screen %v, image %v, want %v", frame.ScreenRect, frame.ImageBounds, rect)
	}

	cmd := exec.CommandContext(ctx, binary, "screen", "watch", "--id", info.StableID(), "--changes", "--json", "--include-pixels", "--duration", "200ms")
	cmd.Env = desktop.Env()
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var initial screen.ChangeFrame
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&initial); err != nil {
		t.Fatal(err)
	}
	if initial.ScreenRect != rect || initial.ImageBounds != rect || initial.Provenance == nil || initial.Provenance.PixelBounds != rect {
		t.Errorf("CLI window watch: screen %v, image %v, want %v", initial.ScreenRect, initial.ImageBounds, rect)
	}
}
