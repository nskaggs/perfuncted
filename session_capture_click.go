package perfuncted

import (
	"context"
	"fmt"
	"image"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

// ClickCaptured clicks an image pixel from a visible window capture, after
// checking the original window identity, geometry and current pointer target.
// Native X11 capture and XTEST input are required. The window must already be
// active, and the pixel must currently reach its client area. This is a guarded
// dispatch, not an atomic desktop lock or proof of an application effect.
func (w *Window) ClickCaptured(capture screen.WindowCapture, pixel image.Point, button int) (result error) {
	if w == nil || w.state == nil || w.state.id.session == nil {
		return ErrNilSession
	}
	s := w.state.id.session
	view := &Session{core: s, scope: w.scope}
	ctx, finish, err := view.operationContext()
	if err != nil {
		return err
	}
	defer finish(&result)
	mapping := capture.InputMapping
	if mapping == nil || !s.nativeX11Windows() || mapping.Display != s.X11Display() {
		return fmt.Errorf("perfuncted: capture click requires native X11 metadata from this display: %w", ErrUnsupported)
	}
	if capture.WindowID != w.ID().String() {
		return ErrWindowIdentityChanged
	}
	point, err := capturedInputPoint(capture, pixel)
	if err != nil {
		return err
	}
	return s.input.MouseClickWindow(ctx, capture.WindowID, point, button, func(ctx context.Context) error {
		info, err := w.state.Info(ctx)
		if err != nil {
			return err
		}
		if err := checkCapturedWindow(capture, info); err != nil {
			return err
		}
		if !s.checkX11RootGeometry(ctx, capture.WindowID, capture.ScreenRect) {
			return fmt.Errorf("perfuncted: captured root geometry could not be revalidated: %w", ErrWindowGeometryChanged)
		}
		return nil
	})
}

func capturedInputPoint(capture screen.WindowCapture, pixel image.Point) (image.Point, error) {
	mapping := capture.InputMapping
	if mapping == nil || mapping.Space != string(input.PointerCoordinateSpaceRootPixels) || mapping.Display == "" ||
		capture.Mode != screen.WindowCaptureVisibleScreenCrop || capture.GeometrySource != "window-manager-reported" ||
		capture.PixelScaleX != 1 || capture.PixelScaleY != 1 || capture.PixelBounds.Min != (image.Point{}) ||
		capture.PixelBounds.Size() != capture.ScreenRect.Size() {
		return image.Point{}, fmt.Errorf("perfuncted: capture does not attest native X11 pixel mapping: %w", ErrUnsupported)
	}
	return capture.RecordedScreenPoint(pixel)
}

func checkCapturedWindow(capture screen.WindowCapture, info window.Info) error {
	if capture.WindowID != info.StableID() || capture.PID != info.PID || capture.AppID != info.AppID ||
		capture.InputMapping.Class != info.Class || (info.Class == "" && info.AppID == "" && info.PID == 0) {
		return ErrWindowIdentityChanged
	}
	rect, err := windowCaptureRect(info)
	if err != nil {
		return err
	}
	if rect != capture.ScreenRect {
		return fmt.Errorf("perfuncted: window moved or resized since capture: %w", ErrWindowGeometryChanged)
	}
	if !info.Active {
		return fmt.Errorf("perfuncted: captured window is not active: %w", ErrUnsupported)
	}
	return nil
}
