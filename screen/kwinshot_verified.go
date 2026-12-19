//go:build linux

package screen

import (
	"context"
	"fmt"
	"image"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"github.com/nskaggs/perfuncted/v2/output"
)

var kwinOutputGlobals = wl.RegistryFilter{Interfaces: kwinAreaFilter.Additional}

type kwinRecognitionCapture struct{ backend *KWinShotBackend }

// CaptureRegion returns an attested KWin logical crop. Grab provides
// image-only captures for other output configurations.
func (b *KWinShotBackend) CaptureRegion(ctx context.Context, rect image.Rectangle) (Capture, error) {
	// Existing dirty-region watches select physical pixels. The watch context
	// supplies its frame buffer independently of whether a backend uses it.
	if contextutil.ScreenWatchCaptureBuffer(contextutil.Default(ctx)) != nil {
		img, err := b.Grab(ctx, rect)
		if err != nil {
			return Capture{}, err
		}
		return Capture{Image: img, ScreenRect: rect}, nil
	}
	frame, err := b.RecognitionCapture().GrabVerified(ctx, rect)
	if err != nil {
		return Capture{}, err
	}
	return mappedCapture(frame.Image, frame.DesktopRect, "wayland-logical", float64(frame.PixelScale))
}

// RecognitionCapture provides exact desktop captures on one untransformed
// integer-scale output. The topology and ScreenShot2 owner attest pixel mapping.
func (b *KWinShotBackend) RecognitionCapture() find.VerifiedTemplateScreenshotter {
	return kwinRecognitionCapture{backend: b}
}

func (c kwinRecognitionCapture) GrabVerified(ctx context.Context, rect image.Rectangle) (find.VerifiedTemplateCapture, error) {
	b := c.backend
	ctx, cancel := context.WithTimeout(contextutil.Default(ctx), kwinPipeDrainTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return find.VerifiedTemplateCapture{}, err
	}
	if err := validateKWinRect(rect); err != nil {
		return find.VerifiedTemplateCapture{}, fmt.Errorf("%w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	if b == nil || b.socket == "" {
		return find.VerifiedTemplateCapture{}, fmt.Errorf("screen/kwin: no Wayland topology source: %w", find.ErrUnverifiedCaptureGeometry)
	}
	if first := b.firstVerifiedGrab.Load(); first != nil && first.request == contextutil.ScreenVerifiedGrabStartup(ctx) &&
		rect == *first.request && b.firstVerifiedGrab.CompareAndSwap(first, nil) {
		if err := ctx.Err(); err != nil {
			return find.VerifiedTemplateCapture{}, err
		}
		return first.frame, nil
	}
	transport, ok := b.transport.(*kwinDBusTransport)
	if !ok || transport.conn == nil {
		return find.VerifiedTemplateCapture{}, fmt.Errorf("screen/kwin: no native capture connection: %w", find.ErrUnverifiedCaptureGeometry)
	}
	registry, err := kwinOutputGlobals.OpenContext(ctx, b.socket)
	if err != nil {
		return find.VerifiedTemplateCapture{}, fmt.Errorf("screen/kwin: topology source: %w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	defer registry.Close()
	monitor, err := output.NewWaylandCaptureMonitor(ctx, registry)
	if err != nil {
		return find.VerifiedTemplateCapture{}, fmt.Errorf("screen/kwin: topology monitor: %w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	defer monitor.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	check, err := prepareKWinArea(ctx, monitor, rect, true)
	if err != nil {
		return find.VerifiedTemplateCapture{}, fmt.Errorf("screen/kwin: capture bounds: %w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	return transport.captureVerifiedArea(ctx, &check)
}

func (t *kwinDBusTransport) captureVerifiedArea(ctx context.Context, check *kwinAreaCheck) (find.VerifiedTemplateCapture, error) {
	img := t.captureAlignedArea(ctx, check)
	if err := ctx.Err(); err != nil {
		return find.VerifiedTemplateCapture{}, err
	}
	if img == nil {
		return find.VerifiedTemplateCapture{}, fmt.Errorf("screen/kwin: cannot verify aligned capture: %w", find.ErrUnverifiedCaptureGeometry)
	}
	return find.VerifiedTemplateCapture{Image: img, DesktopRect: check.desktopRect, PixelScale: check.initial.IntegerScale}, nil
}
