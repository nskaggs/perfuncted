//go:build linux
// +build linux

package screen

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"math"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/capturepng"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/shmutil"
	"github.com/nskaggs/perfuncted/v2/internal/util"
)

var _ Screenshotter = (*GnomeNativeScreenBackend)(nil)

// GnomeNativeScreenBackend captures through Shell.Screenshot in the bundled
// extension. Screenshots use a private, unlinked file as a seekable Unix-FD
// transport.
type GnomeNativeScreenBackend struct {
	bridge *gnomebridge.Client
}

// CanonicalHashing reports that GNOME native hashes are computed from Grab
// pixels using the public find.PixelHash representation.
func (b *GnomeNativeScreenBackend) CanonicalHashing() bool { return true }

// NewGnomeNativeScreenBackendForRuntime connects to the versioned bridge.
func NewGnomeNativeScreenBackendForRuntime(rt env.Runtime) (*GnomeNativeScreenBackend, error) {
	return NewGnomeNativeScreenBackendForRuntimeContext(context.Background(), rt)
}

// NewGnomeNativeScreenBackendForRuntimeContext connects to the versioned
// bridge while honoring ctx during capability negotiation.
func NewGnomeNativeScreenBackendForRuntimeContext(ctx context.Context, rt env.Runtime) (*GnomeNativeScreenBackend, error) {
	ctx = contextutil.Default(ctx)
	bridge, err := gnomebridge.ConnectForCapability(ctx, rt, gnomebridge.CapabilityScreen)
	if err != nil {
		return nil, fmt.Errorf("gnome screen: %w", err)
	}
	return &GnomeNativeScreenBackend{bridge: bridge}, nil
}

// Grab captures the full desktop or a non-empty global logical-screen region.
func (b *GnomeNativeScreenBackend) Grab(ctx context.Context, rect image.Rectangle) (img image.Image, retErr error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b == nil || b.bridge == nil {
		return nil, fmt.Errorf("screen/gnome-native: backend is not initialised")
	}
	if err := validateGnomeCaptureRect(rect); err != nil {
		return nil, err
	}
	f, err := shmutil.CreateUnlinkedTemp("", "perfuncted-gnome-capture-*.png")
	if err != nil {
		return nil, fmt.Errorf("screen/gnome-native: create transport: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("screen/gnome-native: close transport: %w", closeErr))
			img = nil // Never expose pixels after a failed transport teardown.
		}
	}()
	capture, err := b.capturePNG(ctx, int(f.Fd()), rect)
	if err != nil {
		return nil, err
	}
	if !rect.Empty() {
		if geometryErr := checkGnomeCapturedRegion(capture, rect); geometryErr != nil {
			return nil, geometryErr
		}
	}
	if geometryErr := validateGnomeCaptureMetadata(capture); geometryErr != nil {
		return nil, geometryErr
	}
	if _, seekErr := f.Seek(0, 0); seekErr != nil {
		return nil, fmt.Errorf("screen/gnome-native: rewind transport: %w", seekErr)
	}
	expected := image.Pt(int(capture.PixelWidth), int(capture.PixelHeight))
	img, err = capturepng.DecodeWithSize(ctx, f, expected)
	if err != nil {
		return nil, fmt.Errorf("screen/gnome-native: decode PNG: %w", err)
	}
	return normalizeGnomeCapture(ctx, img, capture)
}

func (b *GnomeNativeScreenBackend) capturePNG(ctx context.Context, fd int, rect image.Rectangle) (gnomebridge.ScreenCapture, error) {
	if rect.Empty() {
		return b.bridge.CaptureFull(ctx, fd)
	}
	// Shell can pad off-screen pixels with transparency while reporting the
	// entire requested geometry, so the PNG dimensions alone cannot prove coverage.
	bounds, err := b.bridge.ScreenBounds(ctx)
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		return gnomebridge.ScreenCapture{}, ctxErr
	}
	if err != nil {
		return gnomebridge.ScreenCapture{}, fmt.Errorf("screen/gnome-native: read desktop bounds: %w: %w", find.ErrUnverifiedCaptureGeometry, err)
	}
	if !rect.In(bounds) {
		return gnomebridge.ScreenCapture{}, fmt.Errorf("screen/gnome-native: region %v outside desktop %v: %w", rect, bounds, find.ErrUnverifiedCaptureGeometry)
	}
	return b.bridge.CaptureRegion(ctx, fd, rect)
}

func checkGnomeCapturedRegion(capture gnomebridge.ScreenCapture, rect image.Rectangle) error {
	if int(capture.X) != rect.Min.X || int(capture.Y) != rect.Min.Y ||
		int(capture.Width) != rect.Dx() || int(capture.Height) != rect.Dy() {
		return fmt.Errorf("screen/gnome-native: captured desktop region does not match requested region: %w", find.ErrUnverifiedCaptureGeometry)
	}
	return nil
}

func validateGnomeCaptureRect(rect image.Rectangle) error {
	if rect == (image.Rectangle{}) {
		return nil
	}
	if rect.Empty() {
		return fmt.Errorf("screen/gnome: invalid empty capture region %v", rect)
	}
	if rect.Min.X < -1<<31 || rect.Min.X > 1<<31-1 || rect.Min.Y < -1<<31 || rect.Min.Y > 1<<31-1 {
		return fmt.Errorf("screen/gnome: capture origin %v exceeds int32 range", rect.Min)
	}
	width := uint64(rect.Max.X) - uint64(rect.Min.X)
	height := uint64(rect.Max.Y) - uint64(rect.Min.Y)
	if width > 1<<31-1 || height > 1<<31-1 {
		return fmt.Errorf("screen/gnome: capture size %dx%d exceeds int32 range", width, height)
	}
	if !validCaptureDimensions(width, height) {
		return fmt.Errorf("screen/gnome: capture size %dx%d exceeds screenshot limits", width, height)
	}
	return nil
}

func normalizeGnomeCapture(ctx context.Context, img image.Image, capture gnomebridge.ScreenCapture) (image.Image, error) {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return nil, err
	}
	if util.IsNil(img) {
		return nil, fmt.Errorf("screen/gnome-native: capture returned a nil image")
	}
	if err := validateGnomeCaptureMetadata(capture); err != nil {
		return nil, err
	}
	if got := img.Bounds(); got.Dx() != int(capture.PixelWidth) || got.Dy() != int(capture.PixelHeight) {
		return nil, fmt.Errorf(
			"screen/gnome-native: PNG dimensions %dx%d do not match capture geometry %dx%d",
			got.Dx(),
			got.Dy(),
			capture.PixelWidth,
			capture.PixelHeight,
		)
	}
	if capture.Width == capture.PixelWidth && capture.Height == capture.PixelHeight {
		return img, nil
	}
	return resizeNearest(ctx, img, int(capture.Width), int(capture.Height))
}

func validateGnomeCaptureMetadata(capture gnomebridge.ScreenCapture) error {
	if capture.Width <= 0 || capture.Height <= 0 ||
		capture.PixelWidth <= 0 || capture.PixelHeight <= 0 ||
		capture.Scale <= 0 || math.IsNaN(capture.Scale) || math.IsInf(capture.Scale, 0) {
		return fmt.Errorf("screen/gnome-native: invalid capture geometry %#v", capture)
	}
	if !validCaptureDimensions(uint64(capture.Width), uint64(capture.Height)) {
		return fmt.Errorf("screen/gnome-native: logical capture dimensions %dx%d exceed screenshot limits", capture.Width, capture.Height)
	}
	if !validCaptureDimensions(uint64(capture.PixelWidth), uint64(capture.PixelHeight)) {
		return fmt.Errorf("screen/gnome-native: physical capture dimensions %dx%d exceed screenshot limits", capture.PixelWidth, capture.PixelHeight)
	}
	return nil
}

func resizeNearest(ctx context.Context, src image.Image, width, height int) (image.Image, error) {
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	srcBounds := src.Bounds()
	srcWidth := srcBounds.Dx()
	srcHeight := srcBounds.Dy()
	// Every row uses the same source columns.
	sourceColumns := make([]int, width)
	for x := range sourceColumns {
		sourceColumns[x] = srcBounds.Min.X + int(int64(x)*int64(srcWidth)/int64(width))
	}
	readPixel := resizePixelReader(src)
	const pixelsPerChunk = 128
	for y := 0; y < height; y++ {
		srcY := srcBounds.Min.Y + int(int64(y)*int64(srcHeight)/int64(height))
		for x := 0; x < width; x += pixelsPerChunk {
			if err := contextutil.ErrorWithCause(ctx); err != nil {
				return nil, err
			}
			columns := sourceColumns[x:min(x+pixelsPerChunk, width)]
			for i, srcX := range columns {
				dst.SetRGBA(x+i, y, readPixel(srcX, srcY))
			}
		}
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return nil, err
	}
	return dst, nil
}

func resizePixelReader(src image.Image) func(int, int) color.RGBA {
	switch frame := src.(type) {
	case *image.RGBA:
		return frame.RGBAAt
	case *image.NRGBA:
		return func(x, y int) color.RGBA {
			pixel := frame.NRGBAAt(x, y)
			if pixel.A == 255 {
				return color.RGBA(pixel)
			}
			r, g, b, a := pixel.RGBA()
			return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
		}
	default:
		return func(x, y int) color.RGBA {
			r, g, b, a := src.At(x, y).RGBA()
			return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
		}
	}
}

// GrabFullHash returns a pixel hash for the full screen.
func (b *GnomeNativeScreenBackend) GrabFullHash(ctx context.Context) (uint32, error) {
	return b.GrabRegionHash(ctx, image.Rectangle{})
}

// GrabRegionHash returns a pixel hash for a screen region.
func (b *GnomeNativeScreenBackend) GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	img, err := b.Grab(ctx, rect)
	if err != nil {
		return 0, err
	}
	return capturedPixelHash(ctx, img)
}

// Resolution returns the dimensions of a full-screen capture.
func (b *GnomeNativeScreenBackend) Resolution() (int, int, error) {
	return b.ResolutionWithContext(context.Background())
}

// ResolutionWithContext preserves the caller's cancellation and deadline
// while using the same full-screen capture path as Resolution.
func (b *GnomeNativeScreenBackend) ResolutionWithContext(ctx context.Context) (int, int, error) {
	img, err := b.Grab(ctx, image.Rectangle{})
	if err != nil {
		return 0, 0, err
	}
	return img.Bounds().Dx(), img.Bounds().Dy(), nil
}

// Close releases the GNOME bridge connection.
func (b *GnomeNativeScreenBackend) Close() error {
	if b == nil || b.bridge == nil {
		return nil
	}
	return b.bridge.Close()
}
