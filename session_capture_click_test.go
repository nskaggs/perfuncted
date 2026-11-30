package perfuncted

import (
	"errors"
	"image"
	"testing"

	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestCapturedInputRejectsStaleOrUnsupportedTarget(t *testing.T) {
	info := window.Info{NativeID: "7", AppID: "editor", PID: 12, Class: "Editor", Active: true, X: 20, Y: 30, W: 100, H: 80}
	capture := screen.WindowCapture{
		WindowID: "7", AppID: info.AppID, PID: info.PID, ScreenRect: image.Rect(20, 30, 120, 110),
		PixelBounds: image.Rect(0, 0, 100, 80), PixelScaleX: 1, PixelScaleY: 1,
		Mode: screen.WindowCaptureVisibleScreenCrop, GeometrySource: "window-manager-reported",
		InputMapping: &screen.WindowInputMapping{Space: "x11-root-pixels", Display: ":7", Class: info.Class},
	}
	point, err := capturedInputPoint(capture, image.Pt(5, 6))
	if err != nil || point != (image.Pt(25, 36)) {
		t.Fatalf("point=%v err=%v", point, err)
	}
	if err := checkCapturedWindow(capture, info); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*window.Info)
		want   error
	}{
		{"move", func(w *window.Info) { w.X++ }, ErrWindowGeometryChanged},
		{"resize", func(w *window.Info) { w.W++ }, ErrWindowGeometryChanged},
		{"replacement", func(w *window.Info) { w.PID++ }, ErrWindowIdentityChanged},
		{"focus lost", func(w *window.Info) { w.Active = false }, ErrUnsupported},
		{"minimized", func(w *window.Info) { w.Minimized = true }, ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := info
			tc.change(&current)
			if err := checkCapturedWindow(capture, current); !errors.Is(err, tc.want) {
				t.Fatalf("err=%v want %v", err, tc.want)
			}
		})
	}
	if _, err := capturedInputPoint(capture, image.Pt(100, 80)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("out of bounds: %v", err)
	}
	capture.InputMapping = nil
	if _, err := capturedInputPoint(capture, image.Point{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unmapped capture: %v", err)
	}
}
