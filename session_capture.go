package perfuncted

import (
	"context"
	"errors"
	"fmt"
	"image"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

// ErrWindowGeometryChanged means the selected window moved, resized, or
// changed visibility while its screen crop was being captured.
var ErrWindowGeometryChanged = errors.New("perfuncted: selected window geometry changed during capture")

// CaptureWindow captures the current screen rectangle reported by a stable
// Session-owned window handle. It captures the visible desktop composite in
// that rectangle, including any windows drawn above the target; it does not
// retrieve hidden or minimized window contents.
func (s *screenState) CaptureWindow(ctx context.Context, target *windowState) (screen.WindowCapture, error) {
	before, requested, err := s.visibleWindowCaptureRegion(ctx, target)
	if err != nil {
		return screen.WindowCapture{}, err
	}

	mapping := s.x11WindowInputMapping(ctx, before, requested)
	capture, err := s.Capture(ctx, requested)
	if err != nil {
		return screen.WindowCapture{}, err
	}

	after, err := verifyWindowCaptureTarget(ctx, target, before, "capture window")
	if err != nil {
		return screen.WindowCapture{}, err
	}
	if after.Visibility == "hidden" {
		return screen.WindowCapture{}, fmt.Errorf("perfuncted: window %q became hidden during capture: %w", target.id.native, ErrWindowGeometryChanged)
	}
	if after.KWinShowingDesktop {
		return screen.WindowCapture{}, fmt.Errorf("perfuncted: KDE Show Desktop became active during capture of window %q: %w", target.id.native, ErrWindowGeometryChanged)
	}
	if err := validateWindowCaptureImage(capture); err != nil {
		return screen.WindowCapture{}, err
	}
	if mapping != nil && !s.session.checkX11RootGeometry(ctx, after.StableID(), capture.ScreenRect) {
		mapping = nil
	}
	if err := ctx.Err(); err != nil {
		return screen.WindowCapture{}, err
	}
	if err := s.session.ensureOpen(); err != nil {
		return screen.WindowCapture{}, err
	}
	imageBounds := capture.Image.Bounds()
	scaleX := float64(imageBounds.Dx()) / float64(capture.ScreenRect.Dx())
	scaleY := float64(imageBounds.Dy()) / float64(capture.ScreenRect.Dy())
	observed, mapped := capture.Provenance()
	provenance, mappingErr := windowCaptureProvenance(observed, mapped, before)
	if mappingErr != nil {
		return screen.WindowCapture{}, mappingErr
	}
	if provenance != nil {
		scaleX, scaleY = provenance.SourceScaleX, provenance.SourceScaleY
	}
	return screen.WindowCapture{
		Capture:            capture,
		WindowID:           after.StableID(),
		Title:              after.Title,
		AppID:              after.AppID,
		PID:                after.PID,
		ScreenRect:         capture.ScreenRect,
		PixelBounds:        imageBounds,
		PixelScaleX:        scaleX,
		PixelScaleY:        scaleY,
		Mode:               screen.WindowCaptureVisibleScreenCrop,
		State:              screen.WindowCaptureStateUnknown,
		GeometrySource:     "window-manager-reported",
		Occlusion:          "desktop composite; overlapping windows may appear",
		InputMapping:       mapping,
		RecordedProvenance: provenance,
	}, nil
}

func (s *screenState) visibleWindowCaptureRegion(ctx context.Context, target *windowState) (window.Info, image.Rectangle, error) {
	if err := s.validateWindowCaptureTarget(ctx, target, "capture window"); err != nil {
		return window.Info{}, image.Rectangle{}, err
	}
	if _, portal := s.backend().(*screen.PortalDBusBackend); portal {
		// Screenshot portal responses carry a PNG URI without the desktop
		// origin or scale needed to map the window manager's bounds.
		return window.Info{}, image.Rectangle{}, fmt.Errorf("perfuncted: Screenshot portal pixels lack a managed-window coordinate mapping; select a window in the ScreenCast portal: %w", ErrUnsupported)
	}
	before, err := readWindowCaptureTarget(ctx, target, target.CachedInfo(), "capture window")
	if err != nil {
		return window.Info{}, image.Rectangle{}, err
	}
	if before.Visibility == "hidden" {
		return window.Info{}, image.Rectangle{}, fmt.Errorf("perfuncted: hidden window %q has no visible screen crop: %w", target.id.native, ErrUnsupported)
	}
	if before.KWinShowingDesktop {
		return window.Info{}, image.Rectangle{}, fmt.Errorf("perfuncted: KDE Show Desktop is active; exit it before capturing the visible crop of window %q: %w", target.id.native, ErrUnsupported)
	}
	rect, err := windowCaptureRect(before)
	return before, rect, err
}

func windowCaptureProvenance(observed screen.CaptureProvenance, ok bool, target window.Info) (*screen.CaptureProvenance, error) {
	if target.Backend == "sway" && (!ok || target.SessionID == "" || observed.SessionID != target.SessionID) {
		return nil, fmt.Errorf("perfuncted: Sway window crop has no verified mapping in the selected session: %w", ErrUnsupported)
	}
	if !ok {
		return nil, nil
	}
	return &observed, nil
}

func (s *screenState) x11WindowInputMapping(ctx context.Context, info window.Info, bounds image.Rectangle) *screen.WindowInputMapping {
	if _, ok := s.backend().(*screen.X11Backend); !ok ||
		!s.session.nativeX11Windows() || (info.Class == "" && info.AppID == "" && info.PID == 0) ||
		!s.session.checkX11RootGeometry(ctx, info.StableID(), bounds) {
		return nil
	}
	return &screen.WindowInputMapping{
		Space: string(input.PointerCoordinateSpaceRootPixels), Display: s.session.X11Display(), Class: info.Class,
	}
}

func (s *sessionCore) nativeX11Windows() bool {
	if s.X11Display() == "" || s.WaylandDisplay() != "" || s.env.Get("XDG_SESSION_TYPE") == "wayland" {
		return false
	}
	_, ok := s.windows.backend().(*window.X11Backend)
	return ok
}

func (s *sessionCore) checkX11RootGeometry(ctx context.Context, id string, bounds image.Rectangle) bool {
	manager, ok := s.windows.backend().(*window.X11Backend)
	if !ok {
		return false
	}
	actual, err := manager.RootGeometryByID(ctx, id)
	return err == nil && actual == bounds
}

// CaptureWindowBackground reads a target-only buffer when the selected screen
// backend exposes that capability. It never activates the target and never
// falls back to a visible desktop crop.
func (s *screenState) CaptureWindowBackground(ctx context.Context, target *windowState) (screen.WindowCapture, error) {
	if err := s.validateWindowCaptureTarget(ctx, target, "background capture"); err != nil {
		return screen.WindowCapture{}, err
	}
	selected := target.InitialInfo()
	before, err := readWindowCaptureTarget(ctx, target, selected, "background capture")
	if err != nil {
		return screen.WindowCapture{}, err
	}
	if before.Minimized {
		return screen.WindowCapture{}, errors.Join(ErrUnsupported,
			fmt.Errorf("perfuncted: minimized window %q: %w", target.id.native, screen.ErrWindowCaptureMinimized))
	}
	s.traceAction(ctx, "background-capture window=%s", target.id.native)
	backendCtx, cancel := s.backendContext(ctx, s.session.Timeouts().Medium)
	defer cancel()
	if ctxErr := backendCtx.Err(); ctxErr != nil {
		return screen.WindowCapture{}, ctxErr
	}
	frame, captureErr := s.captureTargetBuffer(backendCtx, selected, before)
	if ctxErr := backendCtx.Err(); ctxErr != nil {
		return screen.WindowCapture{}, ctxErr
	}
	if openErr := s.session.ensureOpen(); openErr != nil {
		return screen.WindowCapture{}, openErr
	}
	if bufferErr := validateBackgroundBuffer(frame, captureErr); bufferErr != nil {
		return screen.WindowCapture{}, s.operationError("background-capture", bufferErr)
	}
	after, err := verifyWindowCaptureTarget(ctx, target, before, "background capture")
	if err != nil {
		return screen.WindowCapture{}, err
	}
	if err := ctx.Err(); err != nil {
		return screen.WindowCapture{}, err
	}
	if err := s.session.ensureOpen(); err != nil {
		return screen.WindowCapture{}, err
	}
	if frame.Mode == screen.WindowCaptureKWinFrame && !after.KWinFrameCaptureEligible {
		return screen.WindowCapture{}, errors.Join(ErrUnsupported, screen.ErrWindowCaptureUnmapped)
	}
	frame.WindowID = after.StableID()
	frame.Title = after.Title
	frame.AppID = after.AppID
	frame.PID = after.PID
	frame.ScreenRect = frame.Capture.ScreenRect
	frame.PixelBounds = frame.Image.Bounds()
	if frame.Mode == screen.WindowCaptureSwayToplevel {
		if _, err := swayWindowTarget(before, after); err != nil {
			return screen.WindowCapture{}, err
		}
	} else {
		frame.PixelScaleX = float64(frame.PixelBounds.Dx()) / float64(frame.ScreenRect.Dx())
		frame.PixelScaleY = float64(frame.PixelBounds.Dy()) / float64(frame.ScreenRect.Dy())
	}
	return frame, nil
}

func (s *screenState) captureTargetBuffer(ctx context.Context, selected, before window.Info) (screen.WindowCapture, error) {
	if before.Backend == "sway" {
		target, err := swayWindowTarget(selected, before)
		if err != nil {
			return screen.WindowCapture{}, err
		}
		open := capture.NativeStream[screen.Capture](s.backend())
		if open == nil {
			return screen.WindowCapture{}, ErrUnsupported
		}
		source, err := open(ctx, target)
		if err != nil {
			return screen.WindowCapture{}, err
		}
		frame, err := source.Capture(ctx)
		if err == nil {
			err = source.Check(ctx)
		}
		return screen.WindowCapture{
			Capture:        screen.Capture{Image: frame.Image},
			Mode:           screen.WindowCaptureSwayToplevel,
			State:          screen.WindowCaptureStateUnknown,
			GeometrySource: "sway-toplevel-pixels",
			Occlusion:      "target-only Sway surface without desktop coordinates",
		}, errors.Join(err, source.Close())
	}
	switch backend := s.backend().(type) {
	case interface {
		CaptureWindowFrame(context.Context, string, string, image.Rectangle) (image.Image, error)
	}:
		if !before.KWinFrameCaptureEligible {
			return screen.WindowCapture{}, errors.Join(ErrUnsupported, screen.ErrWindowCaptureUnmapped)
		}
		frame, err := windowCaptureRect(before)
		if err != nil {
			return screen.WindowCapture{}, err
		}
		img, err := backend.CaptureWindowFrame(ctx, before.KWinOwner, before.StableID(), frame)
		return screen.WindowCapture{
			Capture:        screen.Capture{Image: img, ScreenRect: frame},
			Mode:           screen.WindowCaptureKWinFrame,
			State:          screen.WindowCaptureStateUnknown,
			GeometrySource: "kwin-logical-frame-geometry",
			Occlusion:      "target-only KWin ScreenShot2 frame; visibility unknown",
		}, err
	case interface {
		CaptureWindowPixmap(context.Context, string) (screen.WindowPixmapCapture, error)
	}:
		buffer, err := backend.CaptureWindowPixmap(ctx, before.StableID())
		return screen.WindowCapture{
			Capture:        screen.Capture{Image: buffer.Image, ScreenRect: buffer.ScreenRect},
			Mode:           screen.WindowCaptureBackgroundPixmap,
			State:          backgroundCaptureState(buffer),
			GeometrySource: "x11-window-geometry",
			Occlusion:      "target-only Composite pixmap; visibility uses conservative top-level bounding-box overlap",
		}, err
	default:
		return screen.WindowCapture{}, ErrUnsupported
	}
}

func validateBackgroundBuffer(frame screen.WindowCapture, captureErr error) error {
	if captureErr != nil {
		switch {
		case errors.Is(captureErr, screen.ErrBackgroundWindowUnmapped), errors.Is(captureErr, screen.ErrWindowCaptureUnmapped):
			return errors.Join(ErrUnsupported, screen.ErrWindowCaptureUnmapped, captureErr)
		case errors.Is(captureErr, screen.ErrBackgroundWindowCaptureUnsupported), errors.Is(captureErr, screen.ErrKWinWindowFrameUnsupported):
			return errors.Join(ErrUnsupported, captureErr)
		default:
			return captureErr
		}
	}
	if err := capture.ValidateImageLayout(frame.Image); err != nil {
		return err
	}
	if frame.Mode == screen.WindowCaptureSwayToplevel {
		return nil
	}
	// KWin matches its native raster to the logical window before decoding.
	if frame.Capture.ScreenRect.Empty() ||
		(frame.Mode != screen.WindowCaptureKWinFrame && frame.Image.Bounds().Size() != frame.Capture.ScreenRect.Size()) {
		return fmt.Errorf("target buffer geometry does not match its screen rectangle: %w", ErrUnsupported)
	}
	return nil
}

func backgroundCaptureState(buffer screen.WindowPixmapCapture) screen.WindowCaptureState {
	switch {
	case buffer.Visibility == screen.WindowPixmapOccluded:
		return screen.WindowCaptureOccluded
	case buffer.Visibility != screen.WindowPixmapUnobscured || !buffer.ForegroundKnown:
		return screen.WindowCaptureStateUnknown
	case buffer.Foreground:
		return screen.WindowCaptureForeground
	default:
		return screen.WindowCaptureBackgroundVisible
	}
}

func (s *screenState) validateWindowCaptureTarget(ctx context.Context, target *windowState, operation string) error {
	if ctx == nil {
		return fmt.Errorf("perfuncted: %s: %w: nil context", operation, ErrInvalidArgument)
	}
	if s == nil || s.session == nil {
		return ErrNilSession
	}
	if target == nil || target.id.session == nil || target.id.native == "" {
		return fmt.Errorf("perfuncted: %s: %w: missing stable window handle", operation, ErrInvalidArgument)
	}
	if target.id.session != s.session {
		return fmt.Errorf("perfuncted: %s: %w: window belongs to another session", operation, ErrInvalidArgument)
	}
	if err := s.checkAvailable("capture"); err != nil {
		return err
	}
	return ctx.Err()
}

func readWindowCaptureTarget(ctx context.Context, target *windowState, expected window.Info, operation string) (window.Info, error) {
	current, err := target.Info(ctx)
	if err != nil {
		return window.Info{}, err
	}
	if !sameWindowCaptureIdentity(expected, current) {
		return window.Info{}, fmt.Errorf("perfuncted: %s %q: %w", operation, target.id.native, ErrWindowIdentityChanged)
	}
	return current, nil
}

func verifyWindowCaptureTarget(ctx context.Context, target *windowState, before window.Info, operation string) (window.Info, error) {
	after, err := readWindowCaptureTarget(ctx, target, before, operation)
	if err != nil {
		return window.Info{}, err
	}
	if before.Minimized != after.Minimized || after.Minimized || !sameWindowCaptureGeometry(before, after) {
		return window.Info{}, fmt.Errorf("perfuncted: %s %q: %w", operation, target.id.native, ErrWindowGeometryChanged)
	}
	return after, nil
}

// CaptureWindowBackgroundTo captures one target-only background buffer and
// atomically publishes it as PNG at path.
func (s *screenState) CaptureWindowBackgroundTo(ctx context.Context, target *windowState, path string) (screen.WindowCapture, error) {
	if path == "" {
		return screen.WindowCapture{}, fmt.Errorf("perfuncted: background capture: %w: empty output path", ErrInvalidArgument)
	}
	capture, err := s.CaptureWindowBackground(ctx, target)
	if err != nil {
		return screen.WindowCapture{}, err
	}
	if err := s.savePNG(ctx, capture.Image, path); err != nil {
		return screen.WindowCapture{}, err
	}
	return capture, nil
}

// CaptureWindowTo captures one stable window's visible screen rectangle and
// atomically publishes it as PNG at path. The captured content is the desktop
// composite, not a background-only buffer.
func (s *screenState) CaptureWindowTo(ctx context.Context, target *windowState, path string) (screen.WindowCapture, error) {
	if path == "" {
		return screen.WindowCapture{}, fmt.Errorf("perfuncted: capture window: %w: empty output path", ErrInvalidArgument)
	}
	capture, err := s.CaptureWindow(ctx, target)
	if err != nil {
		return screen.WindowCapture{}, err
	}
	if err := s.savePNG(ctx, capture.Image, path); err != nil {
		return screen.WindowCapture{}, err
	}
	return capture, nil
}

func windowCaptureRect(info window.Info) (image.Rectangle, error) {
	if info.Minimized {
		return image.Rectangle{}, fmt.Errorf("perfuncted: minimized window %q has no visible screen crop: %w", info.StableID(), ErrUnsupported)
	}
	if err := window.ValidatePosition(info.X, info.Y); err != nil {
		return image.Rectangle{}, fmt.Errorf("perfuncted: window %q has unsupported screen position: %w", info.StableID(), errors.Join(ErrUnsupported, err))
	}
	if err := window.ValidateSize(info.W, info.H); err != nil {
		return image.Rectangle{}, fmt.Errorf("perfuncted: window %q has unsupported screen bounds: %w", info.StableID(), errors.Join(ErrUnsupported, err))
	}
	maxInt := int(^uint(0) >> 1)
	if info.X > maxInt-info.W || info.Y > maxInt-info.H {
		return image.Rectangle{}, fmt.Errorf("perfuncted: window %q screen bounds overflow: %w", info.StableID(), ErrUnsupported)
	}
	return image.Rect(info.X, info.Y, info.X+info.W, info.Y+info.H), nil
}

func sameWindowCaptureIdentity(left, right window.Info) bool {
	return sessionwindow.SameIdentity(left, right)
}

func sameWindowCaptureGeometry(left, right window.Info) bool {
	return left.X == right.X && left.Y == right.Y && left.W == right.W && left.H == right.H
}

func validateWindowCaptureImage(capture screen.Capture) error {
	bounds := capture.Image.Bounds()
	if bounds.Empty() {
		return fmt.Errorf("perfuncted: screen backend returned an empty window crop: %w", ErrUnsupported)
	}
	for _, point := range []image.Point{
		bounds.Min,
		image.Pt(bounds.Max.X-1, bounds.Max.Y-1),
	} {
		if _, err := capture.ScreenPoint(point); err != nil {
			return fmt.Errorf("perfuncted: screen backend did not cover requested window bounds %v: %w", capture.ScreenRect, errors.Join(ErrUnsupported, err))
		}
	}
	return nil
}

// Capture captures this window's visible desktop rectangle. Overlapping
// windows may appear in the image; it does not activate or unocclude the target.
func (w *Window) Capture() (screen.WindowCapture, error) {
	if w == nil || w.state == nil || w.state.id.session == nil {
		return screen.WindowCapture{}, ErrNilSession
	}
	s := &Session{core: w.state.id.session, scope: w.scope}
	return s.Screen().CaptureWindow(w)
}

// ClickCaptured clicks an image pixel from a visible window capture, after
// checking the original window identity, geometry and current pointer target.
// Native X11 capture and XTEST input are required. The window must already be
// active, and the pixel must be inside the observed client input tree.
// X11 grabs may route the click elsewhere. A successful call confirms XTEST
// dispatch only. Use this operation where the desktop input route is known.
func (w *Window) ClickCaptured(capture screen.WindowCapture, pixel image.Point, button int) (result error) {
	if w == nil || w.state == nil || w.state.id.session == nil {
		return ErrNilSession
	}
	s := w.state.id.session
	view := &Session{core: s, scope: w.scope}
	ctx, op, err := view.operationContext()
	if err != nil {
		return err
	}
	defer op.Finish(&result)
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
	if capture.RecordedProvenance != nil && !matchesNativeX11Capture(capture) {
		return image.Point{}, fmt.Errorf("perfuncted: capture provenance contradicts its native X11 input mapping: %w", ErrUnsupported)
	}
	return capture.RecordedScreenPoint(pixel)
}

func matchesNativeX11Capture(capture screen.WindowCapture) bool {
	m := capture.RecordedProvenance
	return m.CoordinateSpace == capture.InputMapping.Space && m.SourceScaleX == 1 && m.SourceScaleY == 1 &&
		(m.SessionID == "" || m.SessionID == capture.InputMapping.Display) &&
		m.OutputTransform == "" && m.SourceDesktop == capture.ScreenRect &&
		m.SourceFrame == m.SourcePixels && m.SourcePixels.Size() == capture.PixelBounds.Size()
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
