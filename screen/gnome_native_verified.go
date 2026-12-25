package screen

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/capturepng"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/shmutil"
)

// GrabVerified captures the requested GNOME logical desktop region only when
// the native bridge's authoritative screenshot metadata proves that the PNG
// represents every requested pixel. An ambiguous, clipped, or fractionally
// scaled capture is rejected instead of publishing inaccurate desktop points.
//
// This retains native pixels and the verified pixel scale. Grab returns an
// image resampled to logical coordinates.
func (b *GnomeNativeScreenBackend) GrabVerified(ctx context.Context, rect image.Rectangle) (result find.VerifiedTemplateCapture, retErr error) {
	if rect.Empty() {
		return result, fmt.Errorf("screen/gnome-native: verified capture requires nonempty rectangle")
	}
	frame, err := b.captureNativeRegion(ctx, rect, true)
	if err != nil {
		return result, err
	}
	return find.VerifiedTemplateCapture{Image: frame.Image, DesktopRect: frame.ScreenRect,
		PixelScale: int(frame.evidence.mapping.SourceScaleX)}, nil
}

// CaptureDesktop returns the full desktop and its native coordinate mapping.
func (b *GnomeNativeScreenBackend) CaptureDesktop(ctx context.Context) (Capture, error) {
	return b.CaptureRegion(ctx, image.Rectangle{})
}

// CaptureRegion preserves the raster and the scale attested by GNOME Shell.
func (b *GnomeNativeScreenBackend) CaptureRegion(ctx context.Context, rect image.Rectangle) (Capture, error) {
	frame, err := b.captureNativeRegion(ctx, rect, false)
	if err != nil || contextutil.ScreenWatchTarget(ctx) == 0 || frame.Image.Bounds().Size() == rect.Size() {
		return frame, err
	}
	// Region watches use the same logical samples as the legacy hash watch.
	// Keep the attested native raster available for provenance and later crops.
	img, err := resizeNearest(ctx, frame.Image, rect.Dx(), rect.Dy())
	if err != nil {
		return Capture{}, err
	}
	watchFrame, err := captureWithProvenance(img, frame.evidence.mapping)
	if err == nil {
		watchFrame.evidence.source = frame.evidence.source
	}
	return watchFrame, err
}

func (b *GnomeNativeScreenBackend) captureNativeRegion(ctx context.Context, rect image.Rectangle, integral bool) (result Capture, retErr error) { //nolint:gocyclo // Keep transport cleanup and geometry validation in one capture transaction.
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if b == nil || b.bridge == nil {
		return result, fmt.Errorf("screen/gnome-native: backend is not initialised")
	}
	if err := validateGnomeCaptureRect(rect); err != nil {
		return result, err
	}
	file, err := shmutil.CreateUnlinkedTemp("", "perfuncted-gnome-verified-*.png")
	if err != nil {
		return result, fmt.Errorf("screen/gnome-native: create verified screenshot transport: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("screen/gnome-native: close verified transport: %w", closeErr))
			result = Capture{}
		}
	}()
	var captured gnomebridge.ScreenCapture
	if rect.Empty() {
		captured, err = b.bridge.CaptureFull(ctx, int(file.Fd()))
	} else {
		captured, err = b.bridge.CaptureRegion(ctx, int(file.Fd()), rect)
	}
	if err != nil {
		return result, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return result, ctxErr
	}
	if rect.Empty() {
		if captured.Width <= 0 || captured.Height <= 0 || int64(captured.X)+int64(captured.Width) > int64(math.MaxInt) || int64(captured.Y)+int64(captured.Height) > int64(math.MaxInt) {
			return result, fmt.Errorf("screen/gnome-native: invalid desktop geometry: %w", find.ErrUnverifiedCaptureGeometry)
		}
		rect = image.Rect(int(captured.X), int(captured.Y), int(captured.X)+int(captured.Width), int(captured.Y)+int(captured.Height))
	}
	if geometryErr := checkGnomeCapturedRegion(captured, rect); geometryErr != nil {
		return result, geometryErr
	}
	// The compositor's stage capture scale is independent of the requested
	// PNG dimensions. A partial capture could otherwise look like a lower
	// apparent image scale after normalization.
	scale := captured.Scale
	if math.IsNaN(scale) || math.IsInf(scale, 0) || scale < 1 || scale > math.MaxInt32 || integral && math.Trunc(scale) != scale {
		return result, fmt.Errorf("screen/gnome-native: unsupported or unverified screenshot scale %g: %w", scale, find.ErrUnverifiedCaptureGeometry)
	}
	if math.Round(float64(rect.Dx())*scale) != float64(captured.PixelWidth) ||
		math.Round(float64(rect.Dy())*scale) != float64(captured.PixelHeight) {
		return result, fmt.Errorf("screen/gnome-native: actual pixel geometry does not cover requested region: %w", find.ErrUnverifiedCaptureGeometry)
	}
	if _, seekErr := file.Seek(0, 0); seekErr != nil {
		return result, fmt.Errorf("screen/gnome-native: rewind verified screenshot transport: %w", seekErr)
	}
	expected := image.Pt(int(captured.PixelWidth), int(captured.PixelHeight))
	pixels, err := capturepng.DecodeWithSize(ctx, file, expected)
	if err != nil {
		return result, fmt.Errorf("screen/gnome-native: decode verified PNG: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	return mappedCapture(pixels, rect, "wayland-logical", scale)
}
