//go:build integration && linux

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/input"
	pfruntime "github.com/nskaggs/perfuncted/v2/internal/runtime"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestReleaseVisualAcceptanceWayland(t *testing.T) {
	if _, _, err := waylandMotionExecutables(); err != nil {
		t.Fatal(err)
	}
	s := mustSuite(t)
	if s.mode != displayHeadlessWayland && s.mode != displayNestedWayland {
		t.Fatal("requires isolated headless or nested Wayland")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	w, h, err := s.pf.Screen().WithContext(ctx).Resolution()
	if err != nil || w < 480 || h < 320 {
		t.Fatalf("fixture requires at least 480x320: %dx%d, %v", w, h, err)
	}
	if err := s.pf.Input().WithContext(ctx).MouseMove(w-40, h-40); err != nil {
		t.Fatal(err)
	}
	base := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(base, base.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	red := color.RGBA{R: 255, A: 255}
	a, b := image.Rect(52, 190, 62, 200), image.Rect(82, 190, 92, 200)
	for _, r := range []image.Rectangle{a, b} {
		draw.Draw(base, r, image.NewUniform(red), image.Point{}, draw.Src)
	}
	paintReleaseGlyphs(base)
	setReleaseWallpaper(t, ctx, s, base)
	area := image.Rect(40, 40, 460, 210)
	waitReleasePixels(t, ctx, s, area, base)
	t.Run("real-framebuffer-templates", func(t *testing.T) {
		template := image.NewRGBA(image.Rect(0, 0, 10, 10))
		draw.Draw(template, template.Bounds(), image.NewUniform(red), image.Point{}, draw.Src)
		region := image.Rect(40, 180, 110, 210)
		got, err := s.pf.Screen().WithContext(ctx).FindTemplate(region, template, 1)
		if err != nil || got.Rect != a || got.Confidence != 1 {
			t.Fatalf("best template: %+v, %v", got, err)
		}
		all, err := s.pf.Screen().WithContext(ctx).FindTemplates(region, template, 1, 4)
		if err != nil || len(all) != 2 || all[0].Rect != a || all[1].Rect != b {
			t.Fatalf("ordered templates: %+v, %v", all, err)
		}
	})
	binary := integrationCLIBinary(t)
	t.Run("real-screen-ocr", func(t *testing.T) {
		region := image.Rect(40, 40, 460, 180)
		cmd := exec.CommandContext(ctx, binary, "find", "text", "HELLO", "--rect", "40,40,460,180", "--provider", "tesseract", "--json")
		cmd.Env = s.rt.EnvList()
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("OCR: %v: %s", err, stderr.String())
		}
		var got find.TextResult
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Matches) != 1 || got.Matches[0].Text != "HELLO" || got.Matches[0].Rect.Empty() || !got.Matches[0].Rect.In(region) || got.Matches[0].Confidence == nil {
			t.Fatalf("unexpected OCR: %+v", got)
		}
	})
	t.Run("cross-api-visual-find", func(t *testing.T) { certifyReleaseFindCLIAndGoOCR(t, ctx, s, binary) })
	t.Run("screen-and-find-command-contracts", func(t *testing.T) { certifyReleaseScreenCommands(t, ctx, s, binary) })
	t.Run("real-screen-stream", func(t *testing.T) {
		certifyWaylandStream(t, ctx, s, binary, base)
	})
	t.Run("native-timed-motion-and-drag", func(t *testing.T) {
		certifyWaylandMotion(t, ctx, s, binary)
		if s.mode == displayNestedWayland {
			t.Run("keyboard-after-transient-device", func(t *testing.T) {
				certifyNewKeyboardReceiver(t, ctx, s.rt.EnvList())
			})
		}
	})
	if s.mode == displayHeadlessWayland {
		t.Run("standalone-click", certifyStandaloneClickWayland)
	}
	t.Run("unsupported-global-observation", func(t *testing.T) {
		for _, args := range [][]string{{"cursor", "--json"}, {"input", "state", "--button", "left"}, {"input", "hotkey", "listen", "--button", "left", "--timeout", "500ms"}} {
			cmd := exec.CommandContext(ctx, binary, args...)
			cmd.Env = s.rt.EnvList()
			var diagnostic bytes.Buffer
			cmd.Stderr = &diagnostic
			out, err := cmd.Output()
			if err == nil || len(out) != 0 || !strings.Contains(strings.ToLower(diagnostic.String()), "unsupported") {
				t.Fatalf("unsupported command %v: stdout=%q stderr=%q err=%v", args, out, diagnostic.String(), err)
			}
		}
	})
	t.Run("rotated-fractional-output", func(t *testing.T) {
		sockets, err := filepath.Glob(filepath.Join(s.rt.Get("XDG_RUNTIME_DIR"), "sway-ipc.*.sock"))
		if err != nil || len(sockets) != 1 {
			t.Fatalf("private Sway IPC: %v, %v", sockets, err)
		}
		configure := func(transform, scale string) {
			t.Helper()
			cmd := exec.CommandContext(ctx, "swaymsg", "-s", sockets[0], "output", "*", "transform", transform, "scale", scale)
			cmd.Env = s.rt.EnvList()
			if reply, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("configure private output: %s: %v", reply, err)
			}
		}
		t.Cleanup(func() { configure("normal", "1") })
		configure("90", "1.6")
		cmd := exec.CommandContext(ctx, binary, "output", "list", "--json")
		cmd.Env = s.rt.EnvList()
		data, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		var inventory []output.Info
		if err := json.Unmarshal(data, &inventory); err != nil {
			t.Fatal(err)
		}
		if len(inventory) != 1 {
			t.Fatalf("expected one output, got %+v", inventory)
		}
		info := inventory[0]
		if info.Geometry.W != h*5/8 || info.Geometry.H != w*5/8 || info.Scale != 0 || info.ScaleNumerator != 8 || info.ScaleDenominator != 5 {
			t.Fatalf("rotated %dx%d output at 160%%: %+v", w, h, info)
		}
		outputs, err := s.pf.Outputs().WithContext(ctx).List()
		if err != nil || len(outputs) != 1 || outputs[0] != info {
			t.Fatalf("existing session outputs %v, %v; fresh CLI output %+v", outputs, err, info)
		}
	})
}

func paintReleaseGlyphs(img *image.RGBA) {
	black := image.NewUniform(color.Black)
	for _, rect := range releaseGlyphRects() {
		draw.Draw(img, rect, black, image.Point{}, draw.Src)
	}
}

func setReleaseWallpaper(t *testing.T, ctx context.Context, s *suite, img image.Image) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	encodeErr := png.Encode(f, img)
	if err := errors.Join(encodeErr, f.Close()); err != nil {
		t.Fatal(err)
	}
	sockets, err := filepath.Glob(filepath.Join(s.rt.Get("XDG_RUNTIME_DIR"), "sway-ipc.*.sock"))
	if err != nil || len(sockets) != 1 {
		t.Fatalf("private Sway IPC: %v, %v", sockets, err)
	}
	cmd := exec.CommandContext(ctx, "swaymsg", "-s", sockets[0], "output", "*", "bg", path, "stretch")
	cmd.Env = s.rt.EnvList()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("paint independent wallpaper: %v: %s", err, out)
	}
}

func releasePixelsEqual(got image.Image, want image.Image, region image.Rectangle) bool {
	if got == nil || got.Bounds().Size() != region.Size() {
		return false
	}
	for y := 0; y < region.Dy(); y++ {
		for x := 0; x < region.Dx(); x++ {
			p := image.Pt(x, y)
			if color.RGBAModel.Convert(got.At(got.Bounds().Min.X+p.X, got.Bounds().Min.Y+p.Y)) != color.RGBAModel.Convert(want.At(region.Min.X+p.X, region.Min.Y+p.Y)) {
				return false
			}
		}
	}
	return true
}

func waitReleasePixels(t *testing.T, ctx context.Context, s *suite, region image.Rectangle, want image.Image) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		got, err := s.pf.Screen().WithContext(ctx).Grab(region)
		if err != nil {
			t.Fatal(err)
		}
		if releasePixelsEqual(got, want, region) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("independently rendered pixels did not appear in %v", region)
}

type releaseWireFrame struct {
	ID      uint64            `json:"frame_id"`
	Version uint64            `json:"geometry_version"`
	Base    *uint64           `json:"base_frame_id"`
	Full    bool              `json:"full_frame"`
	Screen  image.Rectangle   `json:"screen_rect"`
	Bounds  image.Rectangle   `json:"image_bounds"`
	Dirty   []image.Rectangle `json:"dirty_rects"`
	Pixels  []struct {
		Bounds   image.Rectangle `json:"image_bounds"`
		Encoding string          `json:"encoding"`
		Data     []byte          `json:"data"`
	} `json:"pixels"`
}

func certifyWaylandStream(t *testing.T, ctx context.Context, s *suite, binary string, base *image.RGBA) {
	t.Helper()
	region := image.Rect(240, 180, 320, 220)
	watchCtx, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	cmd := exec.CommandContext(watchCtx, binary, "screen", "watch", "--changes", "--include-pixels", "--json", "--rect", "240,180,320,220", "--poll", "50ms")
	cmd.Env = s.rt.EnvList()
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { stop(); _ = cmd.Wait() }()
	decoder := json.NewDecoder(out)
	var first releaseWireFrame
	if err := decoder.Decode(&first); err != nil {
		t.Fatal(err)
	}
	if !first.Full || first.Base != nil || first.ID != 1 {
		t.Fatalf("initial frame: %+v", first)
	}
	reconstructed := applyWaylandFrame(t, nil, first, region, 0)
	if !releasePixelsEqual(reconstructed, base, region) {
		t.Fatal("initial reconstructed frame differs from independent fixture")
	}
	next := image.NewRGBA(base.Bounds())
	draw.Draw(next, next.Bounds(), base, base.Bounds().Min, draw.Src)
	patch := image.Rect(251, 190, 260, 197)
	draw.Draw(next, patch, image.NewUniform(color.RGBA{B: 255, A: 255}), image.Point{}, draw.Src)
	setReleaseWallpaper(t, ctx, s, next)
	// A compositor may briefly show its old background during replacement.
	// Validate every wire record, and require exact final independent pixels.
	id := first.ID
	for {
		var frame releaseWireFrame
		if err := decoder.Decode(&frame); err != nil {
			t.Fatalf("read changed Wayland frame: %v", err)
		}
		reconstructed = applyWaylandFrame(t, reconstructed, frame, region, id)
		id = frame.ID
		if releasePixelsEqual(reconstructed, next, region) {
			if !frame.Full && len(frame.Dirty) == 1 && frame.Dirty[0] == patch {
				t.Log("exact dirty-region delta observed")
			} else {
				t.Logf("compositor replacement required full/intermediate resync: full=%t dirty=%v", frame.Full, frame.Dirty)
			}
			break
		}
	}
}

func applyWaylandFrame(t *testing.T, previous *image.RGBA, frame releaseWireFrame, region image.Rectangle, id uint64) *image.RGBA {
	t.Helper()
	if frame.ID != id+1 || frame.Version != 1 || frame.Screen != region || frame.Bounds.Size() != region.Size() || len(frame.Pixels) == 0 || len(frame.Pixels) != len(frame.Dirty) {
		t.Fatalf("invalid frame header: %+v", frame)
	}
	if frame.Full {
		if frame.Base != nil || len(frame.Pixels) != 1 || frame.Pixels[0].Bounds != frame.Bounds || frame.Dirty[0] != region {
			t.Fatal("bad full resync")
		}
		previous = image.NewRGBA(frame.Bounds)
	} else if previous == nil || frame.Base == nil || *frame.Base != id || previous.Bounds() != frame.Bounds {
		t.Fatal("bad delta base")
	}
	for i, p := range frame.Pixels {
		if p.Encoding != "png+base64" || p.Bounds.Empty() || !p.Bounds.In(frame.Bounds) || p.Bounds.Sub(frame.Bounds.Min).Add(region.Min) != frame.Dirty[i] {
			t.Fatal("bad pixel geometry")
		}
		img, err := png.Decode(bytes.NewReader(p.Data))
		if err != nil || img.Bounds().Size() != p.Bounds.Size() {
			t.Fatalf("bad PNG: %v", err)
		}
		draw.Draw(previous, p.Bounds, img, img.Bounds().Min, draw.Src)
	}
	return previous
}

var releaseMotionPattern = regexp.MustCompile(`motion:.*x, y: ([0-9.]+), ([0-9.]+)`)

func certifyWaylandMotion(t *testing.T, ctx context.Context, s *suite, binary string) {
	t.Helper()
	space, err := s.pf.Input().WithContext(ctx).PointerCoordinateSpace()
	if err != nil || space.Kind != input.CoordinateSpaceLogical || space.ScaleX != 1 || space.ScaleY != 1 {
		t.Fatalf("Wayland motion coordinate metadata: %+v, %v", space, err)
	}
	log, err := os.Create(filepath.Join(t.TempDir(), "wev.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	ctx, stopFixture, _ := startWaylandMotionFixture(t, ctx, s.rt.EnvList(), log)
	defer stopFixture()
	win, err := s.pf.Windows().WithContext(ctx).Wait(window.Match{TitleContains: "wev"}, perfuncted.WaitEvery(100*time.Millisecond))
	if err != nil {
		t.Fatalf("wev window readiness: %v (fixture: %v)", err, context.Cause(ctx))
	}
	info, err := win.WithContext(ctx).Info()
	if err != nil || info.W < 320 || info.H < 250 {
		t.Fatalf("wev geometry: %+v, %v", info, err)
	}
	origin := image.Pt(info.X, info.Y)
	start := origin.Add(image.Pt(60, 60))
	end := origin.Add(image.Pt(260, 180))
	if err := s.pf.Input().WithContext(ctx).MouseMove(start.X, start.Y); err != nil {
		t.Fatal(err)
	}
	// Window discovery can precede Wayland surface commit and pointer focus.
	// Repeated native motion establishes readiness, rather than assuming
	// that a successful injection call implies delivery to the client.
	if err := win.WithContext(ctx).Activate(); err != nil {
		t.Fatal(err)
	}
	waitReleasePointerFocus(t, ctx, s, log.Name(), start)
	t.Run("one-shot-scroll", func(t *testing.T) {
		certifyWaylandScroll(t, ctx, s, binary, log.Name(), start, start.Sub(origin))
	})
	certifyWaylandIndependentInput(t, ctx, s, binary, log.Name())
	certifyWaylandRelativeAndClick(t, ctx, s, binary, log.Name(), start.Sub(origin))
	t.Run("held-button-isolation", func(t *testing.T) {
		certifyWaylandHeldButton(t, ctx, s, log.Name(), start, start.Sub(origin))
	})
	offset := releaseLogSize(t, log.Name())
	began := time.Now()
	opts := input.MotionOptions{Duration: 450 * time.Millisecond, Easing: "linear"}
	if err := s.pf.Input().WithContext(ctx).MouseMoveSmooth(&start, end, opts); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(began); elapsed < 400*time.Millisecond {
		t.Fatalf("timed move returned early: %v", elapsed)
	}
	verifyReleaseMotion(t, log.Name(), offset, end.Sub(origin), false)
	offset = releaseLogSize(t, log.Name())
	if err := s.pf.Input().WithContext(ctx).DragAndDropSmooth(end, start, opts); err != nil {
		t.Fatal(err)
	}
	verifyReleaseMotion(t, log.Name(), offset, start.Sub(origin), true)
	offset = releaseLogSize(t, log.Name())
	cli := exec.CommandContext(ctx, binary, "move", "--from-x", strconv.Itoa(start.X), "--from-y", strconv.Itoa(start.Y), "--x", strconv.Itoa(end.X), "--y", strconv.Itoa(end.Y), "--duration", "450ms", "--easing", "ease-in-out", "--curve", "0.2", "--variation", "2", "--seed", "42")
	cli.Env = s.rt.EnvList()
	if out, err := cli.CombinedOutput(); err != nil {
		t.Fatalf("CLI timed move: %v: %s", err, out)
	}
	verifyReleaseMotion(t, log.Name(), offset, end.Sub(origin), false)
	for _, gesture := range []struct {
		buttonFlag []string
		nativeCode string
	}{{nil, "272"}, {[]string{"--button", "2"}, "274"}} {
		offset = releaseLogSize(t, log.Name())
		args := []string{"drag", "--x1", strconv.Itoa(end.X), "--y1", strconv.Itoa(end.Y), "--x2", strconv.Itoa(start.X), "--y2", strconv.Itoa(start.Y), "--duration", "450ms"}
		cli = exec.CommandContext(ctx, binary, append(args, gesture.buttonFlag...)...)
		cli.Env = s.rt.EnvList()
		if out, err := cli.CombinedOutput(); err != nil {
			t.Fatalf("CLI timed drag: %v: %s", err, out)
		}
		verifyReleaseMotion(t, log.Name(), offset, start.Sub(origin), true)
		waitReleaseLog(t, log.Name(), func(s string) bool { return strings.Count(s[offset:], "button: "+gesture.nativeCode) == 2 })
	}
	assertCanceledWaylandDrag(t, ctx, s, log.Name(), start, end, 1, "272")
	assertCanceledWaylandDrag(t, ctx, s, log.Name(), start, end, 2, "274")
	assertCanceledWaylandDrag(t, ctx, s, log.Name(), start, end, 3, "273")
}

func certifyWaylandHeldButton(t *testing.T, ctx context.Context, s *suite, path string, start, surfaceStart image.Point) {
	t.Helper()
	pointer, err := input.OpenPointerRuntimeContext(ctx, s.rt, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pointer.Close()
	offset := releaseLogSize(t, path)
	exerciseHeldPointer(t, ctx, pointer, start.X, start.Y, func() {
		foreign, err := input.OpenPointerRuntimeContext(ctx, s.rt, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer foreign.Close()
		if err := foreign.MouseUp(ctx, 1); err == nil || !strings.Contains(err.Error(), "not held") {
			t.Errorf("second virtual device releasing the first one's hold: %v", err)
		}
	})
	fence := start.Add(image.Pt(5, 0))
	if err := pointer.MouseMove(ctx, fence.X, fence.Y); err != nil {
		t.Fatal(err)
	}
	fencePosition := fmt.Sprintf("x, y: %d.000000, %d.000000", surfaceStart.X+5, surfaceStart.Y)
	trace := waitReleaseLog(t, path, func(s string) bool {
		return strings.Contains(s[offset:], fencePosition)
	})[offset:]
	want := []string{"272:1", "274:1", "274:0", "273:1", "272:0", "272:1", "272:0", "273:0"}
	if got := waylandButtonTransitions(trace); !slices.Equal(got, want) || strings.Count(trace, "wl_pointer] button:") != len(want) {
		t.Errorf("native button transitions %v, want %v", got, want)
	}
	unwanted := fmt.Sprintf("x, y: %d.000000, %d.000000", surfaceStart.X+25, surfaceStart.Y)
	if strings.Contains(trace, unwanted) || strings.Contains(trace, "wl_keyboard] key:") {
		t.Errorf("rejected operations emitted input: %s", trace)
	}
	waitReleasePointerFocus(t, ctx, s, path, start)
	offset = releaseLogSize(t, path)
	if err := pointer.MouseDown(ctx, 3); err != nil {
		t.Fatal(err)
	}
	waitReleaseLog(t, path, func(s string) bool {
		return slices.Contains(waylandButtonTransitions(s[offset:]), "273:1")
	})
	if err := pointer.Close(); err != nil {
		t.Fatal(err)
	}
	trace = waitReleaseLog(t, path, func(s string) bool {
		return slices.Contains(waylandButtonTransitions(s[offset:]), "273:0")
	})[offset:]
	if got := waylandButtonTransitions(trace); !slices.Equal(got, []string{"273:1", "273:0"}) {
		t.Errorf("native button transitions during close: %v", got)
	}
}

var releaseScrollPattern = regexp.MustCompile(`wl_pointer\] axis: [^\n]*; axis: ([01]) \([^)]*\), value: (-?[0-9]+)\.000000`)

func certifyWaylandScroll(t *testing.T, ctx context.Context, s *suite, binary, path string, start, surfaceStart image.Point) {
	t.Helper()
	run := func(direction string, clicks int) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binary, "scroll", direction, "--clicks", strconv.Itoa(clicks))
		cmd.Env = s.rt.EnvList()
		return cmd.CombinedOutput()
	}
	offset := releaseLogSize(t, path)
	var want []string
	for trial := range 20 {
		clicks := trial%3 + 1
		for _, step := range []struct {
			direction string
			axis      int
			sign      int
		}{{"down", 0, 1}, {"left", 1, -1}, {"up", 0, -1}, {"right", 1, 1}} {
			if out, err := run(step.direction, clicks); err != nil {
				t.Fatalf("scroll %s %d: %v: %s", step.direction, clicks, err, out)
			}
			want = append(want, fmt.Sprintf("%d:%d", step.axis, step.sign*clicks*15))
		}
	}
	if out, err := run("up", 0); err != nil {
		t.Fatalf("zero scroll: %v: %s", err, out)
	}
	if out, err := run("right", -1); err == nil {
		t.Fatalf("invalid scroll succeeded: %s", out)
	}
	// A final observed motion fences the independent event client. Each
	// preceding scroll process has already exited without a caller-side delay.
	if err := s.pf.Input().WithContext(ctx).MouseMove(start.X+5, start.Y); err != nil {
		t.Fatal(err)
	}
	log := waitReleaseLog(t, path, func(data string) bool {
		return len(releaseMotionPattern.FindAllStringSubmatch(data[offset:], -1)) > 0
	})
	part := log[offset:]
	motions := releaseMotionPattern.FindAllStringSubmatch(part, -1)
	if len(motions) != 1 {
		t.Fatalf("scroll should leave pointer still until the motion fence: %v", motions)
	}
	x, xerr := strconv.ParseFloat(motions[0][1], 64)
	y, yerr := strconv.ParseFloat(motions[0][2], 64)
	if xerr != nil || yerr != nil || absRelease(x-float64(surfaceStart.X+5)) > 1 || absRelease(y-float64(surfaceStart.Y)) > 1 {
		t.Fatalf("unexpected motion fence: %v", motions)
	}
	var got []string
	for _, match := range releaseScrollPattern.FindAllStringSubmatch(part, -1) {
		got = append(got, match[1]+":"+match[2])
	}
	if !slices.Equal(got, want) || strings.Count(part, "wl_pointer] axis:") != len(want) ||
		strings.Contains(part, "wl_pointer] button:") || strings.Contains(part, "wl_keyboard] key:") {
		t.Fatalf("native scroll events (%d), want %d in order:\ngot  %v\nwant %v", len(got), len(want), got, want)
	}
	t.Logf("observed all %d one-shot scroll events on both axes, with no extra input", len(got))
	if err := s.pf.Input().WithContext(ctx).MouseMove(start.X, start.Y); err != nil {
		t.Fatal(err)
	}
	waitReleasePointerFocus(t, ctx, s, path, start)
}

func assertCanceledWaylandDrag(t *testing.T, ctx context.Context, s *suite, path string, start, end image.Point, button int, nativeCode string) {
	t.Helper()
	offset := releaseLogSize(t, path)
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- s.pf.Input().WithContext(cancelCtx).DragAndDropWithButton(start, end, button, input.MotionOptions{Duration: 2 * time.Second})
	}()
	waitReleaseLog(t, path, func(s string) bool { return strings.Contains(s[offset:], "state: 1 (pressed)") })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled drag: %v", err)
	}
	waitReleaseLog(t, path, func(s string) bool { return strings.Contains(s[offset:], "state: 0 (released)") })
	part := observedWaylandInput(t, path, offset)
	if strings.Count(part, "button: "+nativeCode) != 2 || strings.Count(part, "wl_pointer] button:") != 2 ||
		strings.Index(part, "state: 1 (pressed)") >= strings.Index(part, "state: 0 (released)") {
		t.Fatalf("canceled drag delivered the wrong transitions: %s", part)
	}
}

func certifyWaylandIndependentInput(t *testing.T, ctx context.Context, s *suite, binary, path string) {
	t.Helper()
	offset := releaseLogSize(t, path)
	tap := exec.CommandContext(ctx, binary, "key", "{f8}")
	tap.Env = s.rt.EnvList()
	if out, err := tap.CombinedOutput(); err != nil {
		t.Fatalf("atomic F8: %v: %s", err, out)
	}
	waitReleaseLog(t, path, func(s string) bool { return strings.Contains(s[offset:], "state: 0 (released)") })
	part := observedWaylandInput(t, path, offset)
	if strings.Count(part, "wl_keyboard] key:") != 2 || strings.Count(part, "sym: F8") != 2 ||
		strings.Count(part, "state: 1 (pressed)") != 1 || strings.Count(part, "state: 0 (released)") != 1 {
		t.Fatalf("atomic F8 emitted unexpected native events: %s", part)
	}
	offset = releaseLogSize(t, path)
	startup := exec.CommandContext(ctx, binary, "run", "-", "--input-only")
	startup.Env = s.rt.EnvList()
	if out, err := startup.CombinedOutput(); err != nil {
		t.Fatalf("ordinary input-only startup: %v: %s", err, out)
	}
	part = observedWaylandInput(t, path, offset)
	if strings.Contains(part, "wl_keyboard] key:") || strings.Contains(part, "wl_pointer] button:") || strings.Contains(part, "motion:") {
		t.Fatalf("opening an input session emitted unsolicited input: %s", part)
	}
	for _, test := range []struct {
		args      []string
		rejection string
		key       string
		button    string
	}{
		{args: []string{"input", "keydown", "f8"}, key: "F8"},
		{args: []string{"input", "keyup", "f8"}, rejection: "not held"},
		{args: []string{"input", "mousedown", "--button", "2"}, button: "274"},
		{args: []string{"input", "mouseup", "--button", "2"}, rejection: "not held"},
		{args: []string{"input", "mouseup", "--button", "2", "--x", "150", "--y", "150"}, rejection: "not held"},
	} {
		offset := releaseLogSize(t, path)
		cmd := exec.CommandContext(ctx, binary, test.args...)
		cmd.Env = s.rt.EnvList()
		out, err := cmd.CombinedOutput()
		if test.rejection == "" {
			if err != nil {
				t.Fatalf("standalone %v: %v: %s", test.args, err, out)
			}
		} else if err == nil || !strings.Contains(string(out), test.rejection) {
			t.Fatalf("standalone %v expected %q: %v: %s", test.args, test.rejection, err, out)
		}
		if test.rejection == "" {
			waitReleaseLog(t, path, func(s string) bool { return strings.Contains(s[offset:], "state: 0 (released)") })
		}
		part := observedWaylandInput(t, path, offset)
		nativeKeys := strings.Count(part, "wl_keyboard] key:")
		nativeButtons := strings.Count(part, "wl_pointer] button:")
		press := strings.Index(part, "state: 1 (pressed)")
		release := strings.Index(part, "state: 0 (released)")
		invocationPair := press >= 0 && release > press &&
			strings.Count(part, "state: 1 (pressed)") == 1 && strings.Count(part, "state: 0 (released)") == 1
		validKey := test.key != "" && nativeKeys == 2 && nativeButtons == 0 && strings.Count(part, "sym: "+test.key) == 2
		validButton := test.button != "" && nativeButtons == 2 && nativeKeys == 0 && strings.Count(part, "button: "+test.button) == 2
		valid := nativeKeys+nativeButtons == 0
		if test.rejection == "" {
			valid = invocationPair && (validKey || validButton)
		}
		if strings.Contains(part, "motion:") || !valid {
			t.Fatalf("standalone %v emitted unexpected or unpaired input: %s", test.args, part)
		}
		t.Logf("standalone %v: %d native key events, %d native button events, no motion (rejection %q)", test.args, nativeKeys, nativeButtons, test.rejection)
	}
	certifyWaylandScriptKeyHold(t, ctx, s, binary, path)
}

func certifyWaylandScriptKeyHold(t *testing.T, ctx context.Context, s *suite, binary, path string) {
	t.Helper()
	offset := releaseLogSize(t, path)
	cmd := exec.CommandContext(ctx, binary, "run", "-", "--input-only")
	cmd.Env = s.rt.EnvList()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	defer func() {
		_ = cmd.Process.Kill()
		<-done
	}()
	if _, err := io.WriteString(in, "key \"{shift down}\"\n"); err != nil {
		t.Fatal(err)
	}
	waitReleaseLog(t, path, func(s string) bool { return strings.Contains(s[offset:], "sym: Shift_L") })
	part := observedWaylandInput(t, path, offset)
	if strings.Count(part, "wl_keyboard] key:") != 1 || !strings.Contains(part, "state: 1 (pressed)") {
		t.Fatalf("script released its key before the explicit up: %s", part)
	}
	if _, err := io.WriteString(in, "key \"{shift up}\"\n"); err != nil {
		t.Fatal(err)
	}
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("input-only script: %v: %s", err, stderr.String())
	}
	waitReleaseLog(t, path, func(s string) bool { return strings.Contains(s[offset:], "state: 0 (released)") })
	part = observedWaylandInput(t, path, offset)
	if strings.Count(part, "wl_keyboard] key:") != 2 || strings.Count(part, "sym: Shift_L") != 2 {
		t.Fatalf("input-only script generated unexpected key events: %s", part)
	}
}

func observedWaylandInput(t *testing.T, path string, offset int) string {
	t.Helper()
	time.Sleep(100 * time.Millisecond) // The independent event client can read after the sender exits.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data[offset:])
}

func certifyWaylandRelativeAndClick(t *testing.T, ctx context.Context, s *suite, binary, path string, start image.Point) {
	t.Helper()
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = s.rt.EnvList()
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	offset := releaseLogSize(t, path)
	if out, err := run("move", "--dx=50000000", "--dy=0"); err == nil || !strings.Contains(out, "range") {
		t.Fatalf("invalid relative delta: %v: %s", err, out)
	}
	if out, err := run("move", "--dx=8", "--dy=8", "--verify"); err == nil || !strings.Contains(out, "unsupported") {
		t.Fatalf("unsupported verified motion: %v: %s", err, out)
	}
	if out, err := run("click", "--button", "3", "--repeat", "2", "--delay", "25ms"); err != nil {
		t.Fatalf("coordinate-free right click: %v: %s", err, out)
	}
	waitReleaseLog(t, path, func(s string) bool {
		return strings.Count(s[offset:], "state: 0 (released)") >= 2
	})
	part := observedWaylandInput(t, path, offset)
	if strings.Count(part, "button: 273") != 4 || strings.Count(part, "wl_pointer] button:") != 4 ||
		strings.Count(part, "state: 1 (pressed)") != 2 ||
		strings.Count(part, "state: 0 (released)") != 2 ||
		strings.Contains(part, "motion:") || strings.Contains(part, "wl_keyboard] key:") {
		t.Fatalf("unexpected events from rejected moves or the right clicks: %s", part)
	}
	if out, err := run("move", "--dx=15", "--dy=-10"); err != nil {
		t.Fatalf("native relative motion: %v: %s", err, out)
	}
	waitReleaseLog(t, path, func(s string) bool {
		part := s[offset:]
		matches := releaseMotionPattern.FindAllStringSubmatch(part, -1)
		if len(matches) != 1 || strings.Contains(part, "wl_keyboard] key:") {
			return false
		}
		x, xerr := strconv.ParseFloat(matches[0][1], 64)
		y, yerr := strconv.ParseFloat(matches[0][2], 64)
		return xerr == nil && yerr == nil && absRelease(x-float64(start.X+15)) <= 2 && absRelease(y-float64(start.Y-10)) <= 2
	})
}

func waitReleasePointerFocus(t *testing.T, ctx context.Context, s *suite, path string, start image.Point) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		if err := s.pf.Input().WithContext(ctx).MouseMove(start.X+i%2, start.Y); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "enter:") || strings.Contains(string(data), "motion:") {
			return
		}
	}
	data, _ := os.ReadFile(path)
	t.Fatalf("native Wayland client never acquired pointer focus: %s", data)
}

func releaseLogSize(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}
func waitReleaseLog(t *testing.T, path string, predicate func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		last = string(b)
		if predicate(last) {
			return last
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("native pointer events missing: %s", last)
	return ""
}
func verifyReleaseMotion(t *testing.T, path string, offset int, end image.Point, drag bool) {
	t.Helper()
	waitReleaseLog(t, path, func(log string) bool {
		part := log[offset:]
		matches := releaseMotionPattern.FindAllStringSubmatch(part, -1)
		if len(matches) < 3 {
			return false
		}
		last := matches[len(matches)-1]
		x, xerr := strconv.ParseFloat(last[1], 64)
		y, yerr := strconv.ParseFloat(last[2], 64)
		if xerr != nil || yerr != nil || absRelease(x-float64(end.X)) > 2 || absRelease(y-float64(end.Y)) > 2 {
			return false
		}
		if drag {
			press := strings.Index(part, "state: 1 (pressed)")
			release := strings.LastIndex(part, "state: 0 (released)")
			return press >= 0 && release > press && strings.Contains(part[press:release], "motion:")
		}
		return !strings.Contains(part, "button:")
	})
}
func absRelease(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// Resolve both programs before starting the isolated desktop. stdbuf alone
// can start successfully even when its child executable does not exist.
func waylandMotionExecutables() (string, string, error) {
	stdbuf, err := exec.LookPath("stdbuf")
	if err != nil {
		return "", "", fmt.Errorf("Wayland pointer fixture requires stdbuf: %w", err)
	}
	wev, err := exec.LookPath("wev")
	if err != nil {
		return "", "", fmt.Errorf("Wayland pointer fixture requires wev: %w", err)
	}
	return stdbuf, wev, nil
}

func startWaylandMotionFixture(t *testing.T, parent context.Context, environ []string, log *os.File) (context.Context, func(), int) {
	t.Helper()
	stdbuf, wev, err := waylandMotionExecutables()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(parent)
	cmd := exec.CommandContext(ctx, stdbuf, "-oL", "-eL", wev, "-f", "wl_pointer", "-f", "wl_keyboard:key")
	cmd.Env = environ
	cmd.Stdout, cmd.Stderr = log, log
	// Some stdbuf implementations fork wev. Cancel both before Sway exits.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err := cmd.Start(); err != nil {
		cancel(err)
		t.Fatal(err)
	}
	group := pfruntime.NewGroup(cmd, cmd.Process.Pid)
	finished := watchWaylandMotionFixture(cmd, log.Name(), cancel)
	return ctx, func() {
		cancel(nil)
		<-finished
		cleanup, stop := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
		defer stop()
		if err := group.WaitGroup(cleanup, os.ErrInvalid); err != nil {
			t.Errorf("Wayland fixture process group %d survived cancellation: %v", group.PID(), err)
		}
	}, cmd.Process.Pid
}

// Wait exactly once. A premature child exit cancels the window wait instead
// of letting the parent acceptance timeout obscure the process failure.
func watchWaylandMotionFixture(cmd *exec.Cmd, path string, cancel context.CancelCauseFunc) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := cmd.Wait()
		if err == nil {
			err = errors.New("unexpected successful exit")
		}
		var tail string
		if f, openErr := os.Open(path); openErr == nil {
			defer f.Close()
			if info, statErr := f.Stat(); statErr == nil {
				_, _ = f.Seek(max(0, info.Size()-2048), io.SeekStart)
				data, _ := io.ReadAll(io.LimitReader(f, 2048))
				tail = strings.ToValidUTF8(string(data), "?")
			}
		}
		cancel(fmt.Errorf("Wayland pointer fixture exited: %w; log tail: %q", err, tail))
	}()
	return done
}

func TestWaylandMotionFixtureMissingDependency(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, _, err := waylandMotionExecutables(); err == nil || !strings.Contains(err.Error(), "requires stdbuf") {
		t.Fatalf("missing prerequisite not reported: %v", err)
	}
}

func TestWaylandMotionFixtureEarlyExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fixtureCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	path := filepath.Join(t.TempDir(), "fixture.log")
	log, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.CommandContext(fixtureCtx, "/bin/sh", "-c", "printf synthetic-fixture-failure; exit 7")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := watchWaylandMotionFixture(cmd, path, stop)
	<-done
	if cause := context.Cause(fixtureCtx); cause == nil || !strings.Contains(cause.Error(), "synthetic-fixture-failure") || !strings.Contains(cause.Error(), "exit status 7") {
		t.Fatalf("early exit cause: %v", cause)
	}
}
