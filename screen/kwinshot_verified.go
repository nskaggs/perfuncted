//go:build linux

package screen

import (
	"context"
	"fmt"
	"image"
	"strconv"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"github.com/nskaggs/perfuncted/v2/output"
)

var kwinOutputGlobals = wl.RegistryFilter{Interfaces: kwinAreaFilter.Additional}

type kwinRecognitionCapture struct{ backend *KWinShotBackend }

type kwinVerifiedArea struct {
	find.VerifiedTemplateCapture
	sessionID string
	outputID  uint32
}

func (frame kwinVerifiedArea) capture() (Capture, error) {
	bounds, scale := frame.Image.Bounds(), float64(frame.PixelScale)
	return captureWithProvenance(frame.Image, CaptureProvenance{
		DesktopRect: frame.DesktopRect, CoordinateSpace: "wayland-logical", FrameID: captureFrameSequence.Add(1),
		SessionID: frame.sessionID, OutputID: strconv.FormatUint(uint64(frame.outputID), 10),
		SourceDesktop: frame.DesktopRect, SourceFrame: bounds, SourcePixels: bounds, SourceScaleX: scale, SourceScaleY: scale,
	})
}

// CaptureRegion returns an attested KWin logical crop. Grab provides
// image-only captures for other output configurations.
func (b *KWinShotBackend) CaptureRegion(ctx context.Context, rect image.Rectangle) (Capture, error) {
	// Existing dirty-region watches select physical pixels.
	if contextutil.ScreenWatchTarget(ctx) == contextutil.ScreenWatchRegion {
		img, err := b.Grab(ctx, rect)
		if err != nil {
			return Capture{}, err
		}
		return Capture{Image: img, ScreenRect: rect, coordinateSpace: WatchCoordinateSpaceKWinWorkspacePixels}, nil
	}
	frame, err := b.grabVerifiedArea(ctx, rect)
	if err != nil {
		return Capture{}, err
	}
	return frame.capture()
}

// RecognitionCapture provides exact desktop crops within an untransformed
// integer-scale output. Multi-output capture requires unit scale and a unique
// containing output. The topology and ScreenShot2 owner attest pixel mapping.
func (b *KWinShotBackend) RecognitionCapture() find.VerifiedTemplateScreenshotter {
	return kwinRecognitionCapture{backend: b}
}

func (c kwinRecognitionCapture) GrabVerified(ctx context.Context, rect image.Rectangle) (find.VerifiedTemplateCapture, error) {
	frame, err := c.backend.grabVerifiedArea(ctx, rect)
	return frame.VerifiedTemplateCapture, err
}

func (b *KWinShotBackend) grabVerifiedArea(ctx context.Context, rect image.Rectangle) (kwinVerifiedArea, error) {
	ctx, cancel := context.WithTimeout(contextutil.Default(ctx), kwinPipeDrainTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return kwinVerifiedArea{}, err
	}
	if err := validateKWinRect(rect); err != nil {
		return kwinVerifiedArea{}, fmt.Errorf("%w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	if b == nil || b.socket == "" {
		return kwinVerifiedArea{}, fmt.Errorf("screen/kwin: no Wayland topology source: %w", find.ErrUnverifiedCaptureGeometry)
	}
	if first := b.firstVerifiedGrab.Load(); first != nil && first.request == contextutil.ScreenVerifiedGrabStartup(ctx) &&
		rect == *first.request && b.firstVerifiedGrab.CompareAndSwap(first, nil) {
		if err := ctx.Err(); err != nil {
			return kwinVerifiedArea{}, err
		}
		return first.frame, nil
	}
	transport, ok := b.transport.(*kwinDBusTransport)
	if !ok || transport.conn == nil {
		return kwinVerifiedArea{}, fmt.Errorf("screen/kwin: no native capture connection: %w", find.ErrUnverifiedCaptureGeometry)
	}
	registry, err := kwinOutputGlobals.OpenContext(ctx, b.socket)
	if err != nil {
		return kwinVerifiedArea{}, fmt.Errorf("screen/kwin: topology source: %w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	defer registry.Close()
	monitor, err := output.NewWaylandCaptureMonitor(ctx, registry)
	if err != nil {
		return kwinVerifiedArea{}, fmt.Errorf("screen/kwin: topology monitor: %w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	defer monitor.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	check, err := prepareKWinArea(ctx, monitor, rect, true)
	if err != nil {
		return kwinVerifiedArea{}, fmt.Errorf("screen/kwin: capture bounds: %w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	return transport.captureVerifiedArea(ctx, &check)
}

func (t *kwinDBusTransport) captureVerifiedArea(ctx context.Context, check *kwinAreaCheck) (kwinVerifiedArea, error) {
	img := t.captureAlignedArea(ctx, check)
	if err := ctx.Err(); err != nil {
		return kwinVerifiedArea{}, err
	}
	if img == nil {
		return kwinVerifiedArea{}, fmt.Errorf("screen/kwin: cannot verify aligned capture: %w", find.ErrUnverifiedCaptureGeometry)
	}
	return kwinVerifiedArea{
		VerifiedTemplateCapture: find.VerifiedTemplateCapture{Image: img, DesktopRect: check.desktopRect, PixelScale: check.initial.IntegerScale},
		sessionID:               t.windowCapture.Destination(), outputID: check.initial.OutputID(),
	}, nil
}
