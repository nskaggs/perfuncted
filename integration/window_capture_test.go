//go:build integration
// +build integration

package integration_test

import (
	"context"
	"errors"
	"image"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestWindowCaptureIntegration(t *testing.T) {
	s := mustSuite(t)
	match := window.Match{}
	if s.mode == displayHeadlessX11 || s.mode == displayNestedX11 {
		id := newX11CaptureFixture(t, s.rt.Get("DISPLAY"))
		match.ID = &id
	} else {
		match.TitleContains = launchWindowCaptureEditor(t, s)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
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

func newX11CaptureFixture(t *testing.T, display string) uint64 {
	t.Helper()
	// A fixed window keeps the frame stable while Openbox manages it. Editors
	// can restore or maximize themselves after appearing in the client list.
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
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
