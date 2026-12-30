package screen

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math/bits"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/util"
)

// Capture keeps captured pixels together with the screen rectangle they
// represent. Image coordinates may have a different origin or scale than the
// corresponding ScreenRect.
//
// Use named fields for caller-supplied images, for example
// Capture{Image: img, ScreenRect: rect}. A literal has no backend provenance.
// Copy the whole Capture to retain an existing association.
type Capture struct {
	Image           image.Image
	ScreenRect      image.Rectangle
	evidence        *captureEvidence
	coordinateSpace string
}

// WindowCaptureMode identifies how a window capture obtains its pixels.
type WindowCaptureMode string

const (
	// WindowCaptureVisibleScreenCrop captures the target's reported screen
	// rectangle from the visible desktop composite.
	WindowCaptureVisibleScreenCrop WindowCaptureMode = "visible-screen-crop"
	// WindowCaptureBackgroundPixmap reads the target's own already-redirected
	// X11 Composite pixmap, independent of overlapping desktop windows.
	WindowCaptureBackgroundPixmap WindowCaptureMode = "background-window-pixmap"
	// WindowCaptureKWinFrame reads the target frame from KWin ScreenShot2.
	WindowCaptureKWinFrame WindowCaptureMode = "background-kwin-frame"
	// WindowCaptureSwayToplevel captures the window’s own pixels on Sway.
	WindowCaptureSwayToplevel WindowCaptureMode = "background-sway-toplevel"
)

// WindowCaptureState is the state established alongside a capture.
type WindowCaptureState string

const (
	// WindowCaptureForeground means the target is focused and no occlusion was established.
	WindowCaptureForeground WindowCaptureState = "foreground"
	// WindowCaptureBackgroundVisible means an inactive target has no mapped sibling overlap.
	WindowCaptureBackgroundVisible WindowCaptureState = "background-visible"
	// WindowCaptureOccluded means a mapped top-level sibling overlaps the target bounds.
	WindowCaptureOccluded WindowCaptureState = "occluded"
	// WindowCaptureStateUnknown means visibility could not be established.
	WindowCaptureStateUnknown WindowCaptureState = "unknown"
)

var (
	// ErrKWinWindowFrameUnsupported identifies an unavailable target-only
	// frame or a frame whose logical mapping cannot be established.
	ErrKWinWindowFrameUnsupported = errors.New("screen/kwin: window frame capture unsupported")
	// ErrWindowCaptureMinimized identifies a target that is minimized, so its
	// background buffer may be absent or stale.
	ErrWindowCaptureMinimized = errors.New("perfuncted: minimized window has no freshness-guaranteed background buffer")
	// ErrWindowCaptureUnmapped identifies a target that is not currently mapped
	// and viewable by its screen backend.
	ErrWindowCaptureUnmapped = errors.New("perfuncted: target window is unmapped or unviewable")
)

// WindowCapture describes pixels captured for a stable window handle. Mode
// identifies whether pixels came from the desktop crop or the target's own
// background buffer. State is authoritative only for background-pixmap mode;
// visible-screen crops report unknown visibility. GeometrySource records how
// screen bounds were established.
//
// Use named fields in literals. For a WindowCapture w, w.RecordedProvenance is
// optional window metadata. Use w.Provenance() to check the mapping
// on the embedded capture.
type WindowCapture struct {
	Capture            `json:"-"`
	WindowID           string              `json:"window_id"`
	Title              string              `json:"title"`
	AppID              string              `json:"app_id,omitempty"`
	PID                int32               `json:"pid,omitempty"`
	ScreenRect         image.Rectangle     `json:"screen_rect"`
	PixelBounds        image.Rectangle     `json:"pixel_bounds"`
	PixelScaleX        float64             `json:"pixel_scale_x"`
	PixelScaleY        float64             `json:"pixel_scale_y"`
	Mode               WindowCaptureMode   `json:"mode"`
	State              WindowCaptureState  `json:"state,omitempty"`
	GeometrySource     string              `json:"geometry_source"`
	Occlusion          string              `json:"occlusion"`
	InputMapping       *WindowInputMapping `json:"input_mapping,omitempty"`
	RecordedProvenance *CaptureProvenance  `json:"provenance,omitempty"`
}

// WindowInputMapping records the desktop coordinate space and observed
// window class for a capture that can be checked before pointer input.
type WindowInputMapping struct {
	Space   string `json:"space"`
	Display string `json:"display"`
	Class   string `json:"class,omitempty"`
}

// ReportsDownscale reports a smaller raster only when the capture has
// independently established coverage of the entire desktop rectangle.
func (c Capture) ReportsDownscale() bool {
	m, ok := c.Provenance()
	return ok && (m.PixelBounds.Dx() < m.DesktopRect.Dx() || m.PixelBounds.Dy() < m.DesktopRect.Dy())
}

// ScreenPoint maps a point in Image coordinates to the corresponding screen
// coordinate. The point identifies an image pixel, so the result is always
// inside ScreenRect rather than at its exclusive maximum edge.
func (c Capture) ScreenPoint(pixel image.Point) (image.Point, error) {
	if c.evidence != nil {
		m, ok := c.Provenance()
		if !ok {
			return image.Point{}, errCaptureMapping
		}
		return m.DesktopPoint(pixel)
	}
	if util.IsNil(c.Image) {
		return image.Point{}, fmt.Errorf("perfuncted: capture has no image: %w", capability.ErrInvalidArgument)
	}
	return mapCapturePoint(c.Image.Bounds(), c.ScreenRect, pixel)
}

// RecordedScreenPoint maps a captured pixel to its recorded screen coordinate. It
// also works on metadata read from JSON. The result is not input authority.
func (c WindowCapture) RecordedScreenPoint(pixel image.Point) (image.Point, error) {
	if c.RecordedProvenance != nil {
		if c.RecordedProvenance.DesktopRect != c.ScreenRect || c.RecordedProvenance.PixelBounds != c.PixelBounds {
			return image.Point{}, errCaptureMapping
		}
		return c.RecordedProvenance.DesktopPoint(pixel)
	}
	return mapCapturePoint(c.PixelBounds, c.ScreenRect, pixel)
}

func mapCapturePoint(imageBounds, screenRect image.Rectangle, pixel image.Point) (image.Point, error) {
	imageWidth, imageWidthOK := capture.AxisSpan(imageBounds.Min.X, imageBounds.Max.X)
	imageHeight, imageHeightOK := capture.AxisSpan(imageBounds.Min.Y, imageBounds.Max.Y)
	screenWidth, screenWidthOK := capture.AxisSpan(screenRect.Min.X, screenRect.Max.X)
	screenHeight, screenHeightOK := capture.AxisSpan(screenRect.Min.Y, screenRect.Max.Y)
	if !imageWidthOK || !imageHeightOK || !screenWidthOK || !screenHeightOK {
		return image.Point{}, fmt.Errorf("perfuncted: capture has empty or invalid bounds: %w", capability.ErrInvalidArgument)
	}
	if !pixel.In(imageBounds) {
		return image.Point{}, fmt.Errorf("perfuncted: image point %v is outside capture bounds %v: %w", pixel, imageBounds, capability.ErrInvalidArgument)
	}
	// A capture that is not a uniform scaling of the region is refused rather than mapped
	// through. translatePointsToImage refuses the same captures, so accepting one here
	// would hand back a desktop coordinate whose inverse this package disowns.
	//
	// Both axes have to describe one scale. Comparing them separately is not enough: a
	// capture twice as wide as the region and half as tall passes both size checks and
	// maps a point onto a pixel standing for a different place on screen. The products
	// are compared through 128 bits because the spans come from int coordinates, so on a
	// wide enough rectangle the 64-bit products wrap and two spans of different aspect
	// ratios compare equal.
	lhsHi, lhsLo := bits.Mul64(imageWidth, screenHeight)
	rhsHi, rhsLo := bits.Mul64(imageHeight, screenWidth)
	if lhsHi != rhsHi || lhsLo != rhsLo {
		return image.Point{}, fmt.Errorf(
			"perfuncted: capture %v is not a uniform scaling of region %v: %w",
			imageBounds, screenRect, capability.ErrInvalidArgument,
		)
	}
	if imageWidth < screenWidth || imageHeight < screenHeight {
		return image.Point{}, fmt.Errorf(
			"perfuncted: capture %v is smaller than region %v: it cannot be told apart from a clipped capture: %w",
			imageBounds, screenRect, capability.ErrInvalidArgument,
		)
	}

	xOffset := capture.ScaleOffset(uint64(pixel.X)-uint64(imageBounds.Min.X), imageWidth, screenWidth)
	yOffset := capture.ScaleOffset(uint64(pixel.Y)-uint64(imageBounds.Min.Y), imageHeight, screenHeight)
	return image.Point{
		X: screenRect.Min.X + int(xOffset),
		Y: screenRect.Min.Y + int(yOffset),
	}, nil
}

// DesktopCapturer is an optional screenshot backend capability that returns
// the actual desktop-coordinate rectangle represented by the same capture.
// Backends that cannot attest this mapping must not implement it.
type DesktopCapturer interface {
	CaptureDesktop(context.Context) (Capture, error)
}

// RegionCapturer can provide an attested capture for a desktop rectangle.
// Consumers that require a mapping must check Capture.Provenance.
type RegionCapturer interface {
	CaptureRegion(context.Context, image.Rectangle) (Capture, error)
}
