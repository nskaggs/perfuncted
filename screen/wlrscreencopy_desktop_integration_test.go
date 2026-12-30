//go:build integration && linux

package screen_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/screen"
)

func TestWlrDesktopCaptureUsesScaledOutputGeometry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	size := image.Pt(896, 640)
	session, err := perfuncted.Open(perfuncted.WithStartupContext(ctx),
		perfuncted.WithHeadless(perfuncted.SessionConfig{Resolution: size, LogDir: t.TempDir()}),
		perfuncted.Require(perfuncted.CapabilityScreen))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	sockets, err := filepath.Glob(filepath.Join(session.XDG(), "sway-ipc.*.sock"))
	if err != nil || len(sockets) != 1 {
		t.Fatalf("private Sway socket: %v, %v", sockets, err)
	}
	sway := func(command string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "swaymsg", "-s", sockets[0], "--", command)
		cmd.Env = session.Env()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("private Sway command %q: %v: %s", command, err, out)
		}
	}
	sway("output HEADLESS-1 scale 2 pos -44 -26")
	backend, err := screen.NewWlrScreencopyBackendForSocketContext(ctx, filepath.Join(session.XDG(), session.WaylandDisplay()))
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()

	check := func(want image.Rectangle) {
		t.Helper()
		frame, err := backend.CaptureDesktop(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if frame.ScreenRect != want || frame.Image.Bounds() != (image.Rectangle{Max: size}) {
			t.Fatalf("desktop bounds %v, image bounds %v, want %v and %v",
				frame.ScreenRect, frame.Image.Bounds(), want, size)
		}
	}
	check(image.Rect(-44, -26, 404, 294))
	checkRegion := func(region, wantPixels image.Rectangle) {
		t.Helper()
		frame, err := backend.GrabVerified(ctx, region)
		if err != nil || frame.Image == nil || frame.DesktopRect != region || frame.PixelScale != 2 || frame.Image.Bounds() != wantPixels {
			t.Fatalf("verified region %v returned %+v, %v; want image bounds %v at scale 2", region, frame, err, wantPixels)
		}
	}
	checkRegion(image.Rect(-40, -22, -30, -14), image.Rect(8, 8, 28, 24))
	mapped, err := backend.CaptureRegion(ctx, image.Rect(-40, -22, -30, -14))
	if err != nil {
		t.Fatal(err)
	}
	provenance, ok := mapped.Provenance()
	if !ok || provenance.SourceFrame != (image.Rectangle{Max: size}) ||
		provenance.SourceDesktop != image.Rect(-44, -26, 404, 294) || provenance.SourcePixels != image.Rect(8, 8, 28, 24) {
		t.Fatalf("regional raster lost its output-relative provenance: %+v", provenance)
	}
	nested, err := mapped.CropDesktop(image.Rect(-38, -19, -34, -16))
	if err != nil || nested.Image.Bounds() != image.Rect(0, 0, 8, 6) {
		t.Fatalf("nested crop from native region: %+v, %v", nested, err)
	}

	binary := filepath.Join(t.TempDir(), "pf")
	build := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", binary, "../cmd/pf")
	build.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v: %s", err, out)
	}
	info := func(wantLimit bool) {
		t.Helper()
		const limit = "exactly one output."
		const hint = "Use pf output list to inspect the layout."
		cmd := exec.CommandContext(ctx, binary, "info", "--json")
		cmd.Env = session.Env()
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("screen diagnostic JSON: %v", err)
		}
		var report struct {
			Probes map[string][]probe.Result
		}
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatalf("decode screen diagnostics: %v", err)
		}
		found := false
		for _, result := range report.Probes["screen"] {
			if result.Name == "wlr-screencopy" && result.Available {
				found = true
			}
			want := wantLimit && result.Available && (result.Name == "wlr-screencopy" || result.Name == "ext-image-copy-capture")
			wantHint := want && result.Name == "wlr-screencopy"
			if strings.Contains(result.Limitation, limit) != want || strings.Contains(result.Limitation, hint) != wantHint ||
				strings.Contains(result.Limitation, "screenshots and hashes can combine") != wantHint {
				t.Fatalf("screen diagnostic want limit=%t, probe %+v", want, result)
			}
		}
		if !found {
			t.Fatalf("missing available wlr-screencopy diagnostic: %s", raw)
		}
		cmd = exec.CommandContext(ctx, binary, "info")
		cmd.Env = session.Env()
		raw, err = cmd.Output()
		if err != nil || bytes.Contains(raw, []byte(hint)) != wantLimit {
			t.Fatalf("screen diagnostic plain, want limit=%t: %s (%v)", wantLimit, raw, err)
		}
	}
	info(false)
	watch := exec.CommandContext(ctx, binary, "screen", "watch", "--changes", "--json", "--duration", "300ms")
	watch.Env = session.Env()
	wire, err := watch.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("default screen watch: %v: %s", err, exit.Stderr)
		}
		t.Fatal(err)
	}
	var initial screen.ChangeFrame
	if err := json.NewDecoder(bytes.NewReader(wire)).Decode(&initial); err != nil {
		t.Fatalf("decode initial stream frame: %v: %s", err, wire)
	}
	if !initial.FullFrame || initial.FrameID != 1 || initial.GeometryVersion != 1 || initial.BaseFrameID != nil ||
		initial.ScreenRect != image.Rect(-44, -26, 404, 294) || initial.ImageBounds != (image.Rectangle{Max: size}) {
		t.Fatalf("unexpected initial stream frame: %+v", initial)
	}

	sway("output HEADLESS-1 pos -70 12")
	check(image.Rect(-70, 12, 378, 332))
	checkRegion(image.Rect(-64, 18, -54, 29), image.Rect(12, 12, 32, 34))
	if frame, err := backend.GrabVerified(ctx, image.Rect(-71, 18, -54, 29)); !errors.Is(err, find.ErrUnverifiedCaptureGeometry) || frame.Image != nil {
		t.Fatalf("partially outside region returned a verified image: %+v, %v", frame, err)
	}

	sway("create_output")
	info(true)
	frame, err := backend.CaptureDesktop(ctx)
	if !errors.Is(err, perfuncted.ErrUnsupported) || frame.Image != nil {
		t.Fatalf("single-output capture claimed a multi-output desktop: %v", err)
	}
	img, err := backend.Grab(ctx, image.Rect(4, 6, 36, 22))
	if err != nil || img.Bounds().Size() != image.Pt(64, 32) {
		t.Fatalf("legacy region capture failed: %v", err)
	}
	checkRegion(image.Rect(-64, 18, -54, 29), image.Rect(12, 12, 32, 34))

	sway("output HEADLESS-2 pos 378 12 scale 1 bg #abcdef solid_color")
	screenshot := func(args []string, script string) ([]byte, error) {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = append(session.Env(), "SWAYSOCK="+sockets[0])
		cmd.Stdin = strings.NewReader(script)
		return cmd.Output()
	}
	// An image-only request must not succeed with just one monitor's pixels
	// when the command promised the whole desktop.
	fullPath := filepath.Join(t.TempDir(), "existing.png")
	original := []byte("existing file")
	if err := os.WriteFile(fullPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"screenshot", "--out", "-"},
		{"screenshot", "--out", fullPath},
		{"screen", "hash"},
		{"screen", "pixels", "--all"},
		{"screen", "resolution"},
		{"screen", "watch", "--json", "--duration", "1s"},
		{"screen", "watch", "--changes", "--json", "--duration", "1s"},
	} {
		out, err := screenshot(args, "")
		var exit *exec.ExitError
		if !errors.As(err, &exit) || len(out) != 0 || !bytes.Contains(exit.Stderr, []byte("whole-desktop capture requires exactly one output")) {
			t.Fatalf("%v returned %d stdout bytes, error %v and exit %+v", args, len(out), err, exit)
		}
	}
	if saved, err := os.ReadFile(fullPath); err != nil || !bytes.Equal(saved, original) {
		t.Fatalf("refused capture changed the existing destination: %q, %v", saved, err)
	}
	const secondary = "390,22,410,42"
	for _, args := range [][]string{{"screenshot", "--rect", secondary, "--out", "-"}, {"run", "-"}} {
		output, err := screenshot(args, "screenshot --rect "+secondary+" --out -\n")
		if err != nil {
			t.Fatalf("secondary output screenshot via %v: %v", args, err)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(output))
		if err != nil || cfg.Width != 20 || cfg.Height != 20 {
			t.Fatalf("secondary output PNG via %v: %+v, %v", args, cfg, err)
		}
	}
	savedPath := filepath.Join(t.TempDir(), "region.png")
	bundle := session.Screen().WithContext(ctx)
	checkSavedRegion := func() []byte {
		t.Helper()
		data, err := os.ReadFile(savedPath)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if img.Bounds().Size() != image.Pt(20, 20) || color.RGBAModel.Convert(img.At(5, 5)) != (color.RGBA{R: 0xab, G: 0xcd, B: 0xef, A: 0xff}) {
			t.Fatalf("saved capture has bounds %v and pixel %v", img.Bounds(), img.At(5, 5))
		}
		return data
	}
	if err := bundle.CaptureRegion(image.Rect(390, 22, 410, 42), savedPath); err != nil {
		t.Fatal(err)
	}
	saved := checkSavedRegion()
	leftPoint, rightPoint := image.Pt(-60, 20), image.Pt(390, 22)
	left, err := bundle.GetMultiplePixels([]image.Point{leftPoint})
	if err != nil || len(left) != 1 {
		t.Fatalf("left output sample: %v, %v", left, err)
	}
	right := color.RGBA{R: 0xab, G: 0xcd, B: 0xef, A: 255}
	samplesJSON, err := screenshot([]string{"screen", "pixels", "--points", "390,22;-60,20;390,22", "--json"}, "")
	if err != nil {
		t.Fatalf("multi-output point samples: %v", err)
	}
	type pixelSample struct {
		image.Point
		color.RGBA
	}
	var samples []pixelSample
	wantSamples := []pixelSample{{rightPoint, right}, {leftPoint, left[0]}, {rightPoint, right}}
	if err := json.Unmarshal(samplesJSON, &samples); err != nil || !slices.Equal(samples, wantSamples) {
		t.Fatalf("multi-output point samples = %s, %v, want %+v", samplesJSON, err, wantSamples)
	}
	samplesJSON, err = screenshot([]string{"screen", "pixels", "--points", "390,22;-60,20;0,0", "--json"}, "")
	var invalidPoint *exec.ExitError
	if !errors.As(err, &invalidPoint) || !bytes.Contains(invalidPoint.Stderr, []byte("not on a single active output")) || len(samplesJSON) != 0 {
		t.Fatalf("off-output point admitted a partial result: %q, %v", samplesJSON, err)
	}
	sway("output HEADLESS-2 pos 300 100")
	const partlyOverlapping = "350,30;250,250;390,150"
	samplesJSON, err = screenshot([]string{"screen", "pixels", "--points", partlyOverlapping, "--json"}, "")
	if err != nil {
		t.Fatalf("unambiguous points with an overlapping crop: %v", err)
	}
	wantSamples = []pixelSample{{image.Pt(350, 30), left[0]}, {image.Pt(250, 250), left[0]}, {image.Pt(390, 150), right}}
	if err := json.Unmarshal(samplesJSON, &samples); err != nil || !slices.Equal(samples, wantSamples) {
		t.Fatalf("overlapping crop samples = %s, %v, want %+v", samplesJSON, err, wantSamples)
	}
	samplesJSON, err = screenshot([]string{"screen", "pixels", "--points", "350,30;350,150;390,150", "--json"}, "")
	if !errors.As(err, &invalidPoint) || !bytes.Contains(invalidPoint.Stderr, []byte("overlaps output boundaries")) || len(samplesJSON) != 0 {
		t.Fatalf("ambiguous point admitted a partial result: %q, %v", samplesJSON, err)
	}
	sway("output HEADLESS-2 pos 378 12")
	if err := bundle.CaptureRegion(image.Rect(370, 22, 390, 42), savedPath); !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
		t.Fatalf("cross-output PNG: %v", err)
	}
	if after, err := os.ReadFile(savedPath); err != nil || !bytes.Equal(after, saved) {
		t.Fatalf("refused PNG changed the previous file: %v", err)
	}
	for _, args := range [][]string{{"screenshot", "--rect", secondary, "--out", savedPath}, {"run", "-"}} {
		if err := os.Remove(savedPath); err != nil {
			t.Fatal(err)
		}
		if _, err := screenshot(args, fmt.Sprintf("screenshot --rect %s --out %q\n", secondary, savedPath)); err != nil {
			t.Fatalf("save secondary screenshot via %v: %v", args, err)
		}
		checkSavedRegion()
	}
	for _, region := range []string{"-64,18,-54,29", secondary} {
		output, err := screenshot([]string{"screenshot", "--rect", region, "--out", "-"}, "")
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(output))
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("0x%08x", find.PixelHash(img, nil))
		for _, args := range [][]string{
			{"screen", "hash", "--rect", region},
			{"wait", "hash", want, "--rect", region, "--timeout", "1s"},
		} {
			output, err := screenshot(args, "")
			if err != nil || strings.TrimSpace(string(output)) != want {
				t.Fatalf("hash via %v returned %q, %v; want %s", args, output, err, want)
			}
		}
		match, err := screenshot([]string{"wait", "match", "--timeout", "1s", "--", region + "=" + want}, "")
		if err != nil || !bytes.HasSuffix(match, []byte(" -> "+want+"\n")) {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				t.Fatalf("wait match for %s: %v: %s", region, err, exit.Stderr)
			}
			t.Fatalf("wait match for %s returned %q, %v; want %s", region, match, err, want)
		}
	}
	output, err := screenshot([]string{"screenshot", "--rect", "370,22,390,42", "--out", "-"}, "")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !bytes.Contains(exit.Stderr, []byte("coverage at one integer scale")) || len(output) != 0 {
		t.Fatalf("cross-output screenshot emitted %d bytes: %v", len(output), err)
	}
	output, err = screenshot([]string{"screen", "hash", "--rect", "370,22,390,42"}, "")
	if !errors.As(err, &exit) || !bytes.Contains(exit.Stderr, []byte("coverage at one integer scale")) || len(output) != 0 {
		t.Fatalf("cross-output hash emitted %q: %v", output, err)
	}
	for _, args := range [][]string{
		{"find", "color", "abcdef", "--rect", secondary, "--until", "present", "--timeout", "2s"},
		{"find", "color", "aaccee", "--rect", secondary, "--tolerance", "1"},
	} {
		got, err := screenshot(args, "")
		if err != nil || strings.TrimSpace(string(got)) != "390,22" {
			t.Fatalf("find color via %v returned %q, %v; want 390,22", args, got, err)
		}
	}
	sway("output HEADLESS-2 transform 180")
	point, found, err := backend.FindExactColor(ctx, image.Rect(390, 22, 410, 42), color.RGBA{R: 0xab, G: 0xcd, B: 0xef, A: 255})
	if err != nil || !found || point != image.Pt(390, 22) {
		t.Fatalf("raw lookup on a rotated output returned %v, %t, %v", point, found, err)
	}

	checkCompactMatch := func(first, second image.Rectangle) {
		t.Helper()
		firstFrame, err := backend.CaptureRegion(ctx, first)
		if err != nil {
			t.Fatal(err)
		}
		secondFrame, err := backend.CaptureRegion(ctx, second)
		if err != nil {
			t.Fatal(err)
		}
		want := find.PixelHash(secondFrame.Image, nil)
		if hash, err := backend.GrabRegionHash(ctx, second); err != nil || hash != want {
			t.Fatalf("region hash %v returned %08x, %v; want %08x from mapped capture", second, hash, err, want)
		}
		got, err := session.Screen().WithContext(ctx).WithTimeout(time.Second).ScanFor(
			[]image.Rectangle{first, second}, []uint32{^find.PixelHash(firstFrame.Image, nil), want}, 20*time.Millisecond,
		)
		if err != nil || got.Rect != second || got.Hash != want {
			t.Fatalf("scan %v and %v: got %+v, %v; want %v with %08x", first, second, got, err, second, want)
		}
	}
	checkCompactMatch(image.Rect(390, 22, 410, 42), image.Rect(408, 22, 428, 42))
	checkCompactMatch(image.Rect(358, 22, 378, 42), image.Rect(378, 22, 398, 42))
	sway("output HEADLESS-2 scale 2 transform normal")
	checkRegion(image.Rect(390, 22, 410, 42), image.Rect(24, 20, 64, 60))
	checkCompactMatch(image.Rect(390, 22, 410, 42), image.Rect(408, 22, 428, 42))
	sway("output HEADLESS-2 scale 1.25 transform flipped-90")
	checkCompactMatch(image.Rect(391, 23, 411, 42), image.Rect(405, 31, 428, 52))
	sway("output HEADLESS-2 mode 896x640 scale 2 transform normal pos 378 12")
	checkSwayDesktopComposite(t, screenshot, fullPath, left[0], right)
	// The crop remains covered when the outputs no longer fill the entire
	// desktop rectangle.
	sway("output HEADLESS-2 pos 378 18")
	checkSwayRegionComposite(t, screenshot, left[0], right)
	sway("output HEADLESS-2 pos 380 12")
	output, err = screenshot([]string{"screenshot", "--out", "-"}, "")
	if !errors.As(err, &exit) || !bytes.Contains(exit.Stderr, []byte("rectangular Sway layout")) || len(output) != 0 {
		t.Fatalf("layout with a gap emitted %d bytes: %v", len(output), err)
	}
	output, err = screenshot([]string{"screenshot", "--rect", "370,22,390,42", "--out", "-"}, "")
	if !errors.As(err, &exit) || !bytes.Contains(exit.Stderr, []byte("coverage at one integer scale")) || len(output) != 0 {
		t.Fatalf("region with a gap emitted %d bytes: %v", len(output), err)
	}
	output, err = screenshot([]string{"screen", "hash", "--rect", "370,22,390,42"}, "")
	if !errors.As(err, &exit) || !bytes.Contains(exit.Stderr, []byte("coverage at one integer scale")) || len(output) != 0 {
		t.Fatalf("hash of region with a gap emitted %q: %v", output, err)
	}
	sway("output HEADLESS-2 disable")
	info(false)
}

func checkSwayRegionComposite(t *testing.T, screenshot func([]string, string) ([]byte, error), left, right color.RGBA) {
	t.Helper()
	const rect = "370,22,390,42"
	dir := t.TempDir()
	path, metadata := filepath.Join(dir, "region.png"), filepath.Join(dir, "region.json")
	checkPNG := func(data []byte) {
		t.Helper()
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if img.Bounds() != image.Rect(0, 0, 40, 40) {
			t.Fatalf("spanning region has bounds %v", img.Bounds())
		}
		for y := range 40 {
			for x := range 40 {
				want := right
				if x < 16 {
					want = left
				}
				if pixel := color.RGBAModel.Convert(img.At(x, y)); pixel != want {
					t.Fatalf("spanning region pixel (%d,%d) = %v, want %v", x, y, pixel, want)
				}
			}
		}
	}
	for _, args := range [][]string{{"screenshot", "--rect", rect, "--out", "-"}, {"run", "-"}} {
		data, err := screenshot(args, "screenshot --rect "+rect+" --out -\n")
		if err != nil {
			t.Fatal(err)
		}
		checkPNG(data)
	}
	if _, err := screenshot([]string{"screenshot", "--rect", rect, "--out", path, "--metadata", metadata}, ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	checkPNG(data)
	raw, err := os.ReadFile(metadata)
	if err != nil {
		t.Fatal(err)
	}
	var mapping screen.CaptureProvenance
	if err := json.Unmarshal(raw, &mapping); err != nil {
		t.Fatal(err)
	}
	point, err := mapping.PixelPoint(image.Pt(378, 22))
	if err != nil || point != image.Pt(16, 0) || mapping.DesktopRect != image.Rect(370, 22, 390, 42) ||
		mapping.PixelBounds != image.Rect(0, 0, 40, 40) || mapping.SessionID == "" || mapping.OutputID != "" {
		t.Fatalf("spanning region mapping %+v, first right-output pixel %v, %v", mapping, point, err)
	}
	watch, err := screenshot([]string{"screen", "watch", "--changes", "--json", "--duration", "300ms", "--rect", rect}, "")
	if err != nil {
		t.Fatal(err)
	}
	var first screen.ChangeFrame
	if err := json.NewDecoder(bytes.NewReader(watch)).Decode(&first); err != nil || !first.FullFrame ||
		first.ScreenRect != mapping.DesktopRect || first.ImageBounds != image.Rect(740, 44, 780, 84) {
		t.Fatalf("spanning region watch returned %+v, %v", first, err)
	}
	want := checkSwayCompositeHashes(t, screenshot, data, "--rect", rect)
	for _, args := range [][]string{
		{"wait", "hash", want, "--rect", rect, "--timeout", "1s"},
		{"wait", "stable", "--rect", rect, "--stable", "2", "--poll", "20ms", "--timeout", "1s"},
	} {
		if out, err := screenshot(args, ""); err != nil || strings.TrimSpace(string(out)) != want {
			t.Fatalf("%v returned %q, %v, want %s", args, out, err, want)
		}
	}
}

func checkSwayDesktopComposite(t *testing.T, screenshot func([]string, string) ([]byte, error), path string, left, right color.RGBA) {
	t.Helper()
	metadata := filepath.Join(t.TempDir(), "composite.json")
	checkPNG := func(data []byte) {
		t.Helper()
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if img.Bounds().Size() != image.Pt(1792, 640) || color.RGBAModel.Convert(img.At(20, 16)) != left ||
			color.RGBAModel.Convert(img.At(920, 20)) != right {
			t.Fatalf("composite bounds %v, left %v, right %v", img.Bounds(), img.At(20, 16), img.At(920, 20))
		}
	}
	if _, err := screenshot([]string{"screenshot", "--out", path, "--metadata", metadata}, ""); err != nil {
		t.Fatal(err)
	}
	var mapping screen.CaptureProvenance
	raw, err := os.ReadFile(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &mapping); err != nil {
		t.Fatal(err)
	}
	point, err := mapping.PixelPoint(image.Pt(390, 22))
	if err != nil || point != image.Pt(920, 20) || mapping.DesktopRect != image.Rect(-70, 12, 826, 332) ||
		mapping.SessionID == "" || mapping.OutputID != "" || mapping.CoordinateSpace != "wayland-logical" {
		t.Fatalf("composite mapping %+v, right-output point %v, %v", mapping, point, err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	checkPNG(saved)
	for _, args := range [][]string{{"screenshot", "--out", "-"}, {"run", "-"}} {
		data, err := screenshot(args, "screenshot --out -\n")
		if err != nil {
			t.Fatal(err)
		}
		checkPNG(data)
	}
	watch, err := screenshot([]string{"screen", "watch", "--changes", "--json", "--duration", "300ms"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var first screen.ChangeFrame
	if err := json.NewDecoder(bytes.NewReader(watch)).Decode(&first); err != nil ||
		!first.FullFrame || first.ScreenRect != mapping.DesktopRect || first.ImageBounds != mapping.PixelBounds {
		t.Fatalf("desktop watch returned %+v, %v", first, err)
	}
	checkSwayCompositeHashes(t, screenshot, saved)
}

func checkSwayCompositeHashes(t *testing.T, screenshot func([]string, string) ([]byte, error), pngBytes []byte, target ...string) string {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("0x%08x", find.PixelHash(img, nil))
	if out, err := screenshot(append([]string{"screen", "hash"}, target...), ""); err != nil || strings.TrimSpace(string(out)) != want {
		t.Fatalf("composite hash returned %q, %v, want %s for %v", out, err, want, target)
	}
	watch, err := screenshot(append([]string{"screen", "watch", "--json", "--duration", "300ms"}, target...), "")
	if err != nil {
		t.Fatal(err)
	}
	var first struct{ Event, Hash string }
	if err := json.NewDecoder(bytes.NewReader(watch)).Decode(&first); err != nil || first.Event != "initial" || first.Hash != want {
		t.Fatalf("composite hash watch returned %q, %v, want initial hash %s", watch, err, want)
	}
	return want
}
