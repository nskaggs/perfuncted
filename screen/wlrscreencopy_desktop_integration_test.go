//go:build integration && linux

package screen_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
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

	binary := filepath.Join(t.TempDir(), "pf")
	build := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", binary, "../cmd/pf")
	build.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v: %s", err, out)
	}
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
	frame, err := backend.CaptureDesktop(ctx)
	if !errors.Is(err, perfuncted.ErrUnsupported) || frame.Image != nil {
		t.Fatalf("single-output capture claimed a multi-output desktop: %v", err)
	}
	img, err := backend.Grab(ctx, image.Rect(4, 6, 36, 22))
	if err != nil || img.Bounds().Size() != image.Pt(64, 32) {
		t.Fatalf("legacy region capture failed: %v", err)
	}
	checkRegion(image.Rect(-64, 18, -54, 29), image.Rect(12, 12, 32, 34))
}
