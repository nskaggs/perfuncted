package screen

import (
	"context"
	"crypto/rand"
	"fmt"
	"image"
	"image/draw"
	"math"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

var errCaptureMapping = fmt.Errorf("screen: capture mapping is unavailable or inconsistent: %w", capability.ErrInvalidArgument)

// CaptureProvenance records a mapping at capture time. DesktopRect and
// PixelBounds are half-open. SourcePixels describes the retained bounds in
// the original, desktop-oriented raster before an explicit resize.
// A recorded mapping does not establish current desktop topology or authorize input.
// FrameNamespace and FrameID together identify the source frame across processes.
type CaptureProvenance struct {
	DesktopRect     image.Rectangle `json:"desktop_rect"`
	PixelBounds     image.Rectangle `json:"pixel_bounds"`
	CoordinateSpace string          `json:"coordinate_space"`
	SessionID       string          `json:"session_id,omitempty"`
	OutputID        string          `json:"output_id,omitempty"`
	Generation      uint64          `json:"mapping_generation,omitempty"`
	FrameNamespace  string          `json:"frame_namespace"`
	FrameID         uint64          `json:"frame_id"`
	OutputTransform string          `json:"output_transform,omitempty"`
	SourceDesktop   image.Rectangle `json:"source_desktop_rect"`
	SourceFrame     image.Rectangle `json:"source_frame_bounds"`
	SourcePixels    image.Rectangle `json:"source_pixel_bounds"`
	SourceScaleX    float64         `json:"source_scale_x"`
	SourceScaleY    float64         `json:"source_scale_y"`
}

type captureEvidence struct {
	image   image.Image
	source  image.Image
	mapping CaptureProvenance
}

var captureFrameSequence atomic.Uint64
var captureFrameNamespace = sync.OnceValue(rand.Text)

func captureWithProvenance(img image.Image, m CaptureProvenance) (Capture, error) {
	m.FrameNamespace = captureFrameNamespace()
	m.PixelBounds = img.Bounds()
	if !m.valid() || !reflect.TypeOf(img).Comparable() {
		return Capture{}, errCaptureMapping
	}
	return Capture{Image: img, ScreenRect: m.DesktopRect, evidence: &captureEvidence{image: img, source: img, mapping: m}}, nil
}

// mappedCapture is used only after the backend verifies source geometry and
// the compositor scale independently of the returned image dimensions.
func mappedCapture(img image.Image, rect image.Rectangle, space string, scale float64) (Capture, error) {
	bounds := img.Bounds()
	return captureWithProvenance(img, CaptureProvenance{
		DesktopRect: rect, CoordinateSpace: space, FrameID: captureFrameSequence.Add(1),
		SourceDesktop: rect, SourceFrame: bounds, SourcePixels: bounds, SourceScaleX: scale, SourceScaleY: scale,
	})
}

// Provenance returns the mapping established by the capture backend. Replacing
// the image or altering the desktop rectangle invalidates the association.
func (c Capture) Provenance() (CaptureProvenance, bool) {
	if c.evidence == nil || c.Image == nil || !reflect.TypeOf(c.Image).Comparable() || c.Image != c.evidence.image {
		return CaptureProvenance{}, false
	}
	m := c.evidence.mapping
	if c.ScreenRect != m.DesktopRect || c.Image.Bounds() != m.PixelBounds {
		return CaptureProvenance{}, false
	}
	return m, true
}

func boundedRect(r image.Rectangle) bool {
	w, wok := capture.AxisSpan(r.Min.X, r.Max.X)
	h, hok := capture.AxisSpan(r.Min.Y, r.Max.Y)
	return wok && hok && w <= math.MaxInt32 && h <= math.MaxInt32
}

func validSourceAxis(desktopSpan, pixelSpan int, scale float64) bool {
	if scale < 1 || math.IsNaN(scale) || math.IsInf(scale, 0) || desktopSpan <= 0 ||
		math.Round(float64(desktopSpan-1)*scale) >= float64(pixelSpan) {
		return false
	}
	desktop := float64(desktopSpan)
	pixels := float64(pixelSpan)
	return pixels == math.Round(desktop*scale) ||
		desktop == math.Floor(pixels/scale) || desktop == math.Ceil(pixels/scale)
}

func (m CaptureProvenance) valid() bool {
	return m.CoordinateSpace != "" && m.FrameNamespace != "" && m.FrameID != 0 &&
		boundedRect(m.SourceDesktop) && boundedRect(m.SourceFrame) &&
		boundedRect(m.DesktopRect) && m.DesktopRect.In(m.SourceDesktop) &&
		boundedRect(m.PixelBounds) && boundedRect(m.SourcePixels) &&
		validSourceAxis(m.SourceDesktop.Dx(), m.SourceFrame.Dx(), m.SourceScaleX) &&
		validSourceAxis(m.SourceDesktop.Dy(), m.SourceFrame.Dy(), m.SourceScaleY) &&
		m.SourcePixels == m.sourceEdges(m.DesktopRect)
}

// roundSourceEdge applies the compositor scale to each edge in output-local
// coordinates. The final edge is the actual raster boundary, including any
// fractional remainder in the reported logical output extent.
func roundSourceEdge(value, desktopMin, desktopMax, pixelMin, pixelMax int, scale float64) int {
	if value == desktopMax {
		return pixelMax
	}
	offset := math.Round(float64(value-desktopMin) * scale)
	return pixelMin + int(min(offset, float64(pixelMax-pixelMin)))
}

func (m CaptureProvenance) sourceEdges(rect image.Rectangle) image.Rectangle {
	x := func(value int) int {
		return roundSourceEdge(value, m.SourceDesktop.Min.X, m.SourceDesktop.Max.X, m.SourceFrame.Min.X, m.SourceFrame.Max.X, m.SourceScaleX)
	}
	y := func(value int) int {
		return roundSourceEdge(value, m.SourceDesktop.Min.Y, m.SourceDesktop.Max.Y, m.SourceFrame.Min.Y, m.SourceFrame.Max.Y, m.SourceScaleY)
	}
	return image.Rectangle{Min: image.Pt(x(rect.Min.X), y(rect.Min.Y)), Max: image.Pt(x(rect.Max.X), y(rect.Max.Y))}
}

func desktopAxis(pixel, lo, hi, desktopMin, desktopMax, pixelMin, pixelMax int, scale float64) int {
	// Find the logical cell whose rounded source edges enclose the pixel.
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		if roundSourceEdge(mid, desktopMin, desktopMax, pixelMin, pixelMax, scale) <= pixel {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

// DesktopPoint returns the logical cell containing the source pixel sampled
// for pixel. A resized capture uses nearest-neighbor sampling toward the
// minimum edge. The exclusive maximum is always out of bounds.
func (m CaptureProvenance) DesktopPoint(pixel image.Point) (image.Point, error) {
	if !m.valid() || !pixel.In(m.PixelBounds) {
		return image.Point{}, errCaptureMapping
	}
	x := m.SourcePixels.Min.X + int(capture.ScaleOffset(uint64(pixel.X-m.PixelBounds.Min.X), uint64(m.PixelBounds.Dx()), uint64(m.SourcePixels.Dx())))
	y := m.SourcePixels.Min.Y + int(capture.ScaleOffset(uint64(pixel.Y-m.PixelBounds.Min.Y), uint64(m.PixelBounds.Dy()), uint64(m.SourcePixels.Dy())))
	return image.Pt(
		desktopAxis(x, m.DesktopRect.Min.X, m.DesktopRect.Max.X, m.SourceDesktop.Min.X, m.SourceDesktop.Max.X, m.SourceFrame.Min.X, m.SourceFrame.Max.X, m.SourceScaleX),
		desktopAxis(y, m.DesktopRect.Min.Y, m.DesktopRect.Max.Y, m.SourceDesktop.Min.Y, m.SourceDesktop.Max.Y, m.SourceFrame.Min.Y, m.SourceFrame.Max.Y, m.SourceScaleY),
	), nil
}

// PixelPoint returns the first published pixel sampled from a desktop cell.
// Cells with no sampled pixels after a downsize return an error.
func (m CaptureProvenance) PixelPoint(desktop image.Point) (image.Point, error) {
	if !m.valid() || !desktop.In(m.DesktopRect) {
		return image.Point{}, errCaptureMapping
	}
	cell := m.sourceEdges(image.Rectangle{Min: desktop, Max: desktop.Add(image.Pt(1, 1))})
	if cell.Empty() {
		return image.Point{}, errCaptureMapping
	}
	first := func(sourceOffset, sourceSize, publishedSize int) int {
		return int((int64(sourceOffset)*int64(publishedSize) + int64(sourceSize) - 1) / int64(sourceSize))
	}
	pixel := image.Pt(
		m.PixelBounds.Min.X+first(cell.Min.X-m.SourcePixels.Min.X, m.SourcePixels.Dx(), m.PixelBounds.Dx()),
		m.PixelBounds.Min.Y+first(cell.Min.Y-m.SourcePixels.Min.Y, m.SourcePixels.Dy(), m.PixelBounds.Dy()),
	)
	if back, err := m.DesktopPoint(pixel); err != nil || back != desktop {
		return image.Point{}, errCaptureMapping
	}
	return pixel, nil
}

// CropDesktop takes an integer desktop region from the native captured
// raster. Both region edges are mapped independently. Out-of-bounds requests
// fail before copying pixels.
func (c Capture) CropDesktop(rect image.Rectangle) (Capture, error) {
	return c.cropDesktopAt(rect, image.Point{})
}

func (c Capture) cropDesktopAt(rect image.Rectangle, origin image.Point) (Capture, error) {
	m, ok := c.Provenance()
	if !ok || !boundedRect(rect) || !rect.In(m.DesktopRect) {
		return Capture{}, errCaptureMapping
	}
	edges := m.sourceEdges(rect)
	size := edges.Size()
	if !validCaptureDimensions(uint64(size.X), uint64(size.Y)) {
		return Capture{}, errCaptureMapping
	}
	bounds := image.Rectangle{Min: origin, Max: origin.Add(size)}
	if bounds.Empty() {
		return Capture{}, errCaptureMapping
	}
	img := image.NewNRGBA(bounds)
	draw.Draw(img, img.Bounds(), c.evidence.source, c.evidence.source.Bounds().Min.Add(edges.Min.Sub(m.SourcePixels.Min)), draw.Src)
	m.DesktopRect, m.SourcePixels = rect, edges
	return captureWithProvenance(img, m)
}

// Resize samples the original captured raster for this region using
// nearest-neighbor sampling toward the minimum edge. Repeated resizing always
// samples the same native source. The result starts at image coordinate zero.
func (c Capture) Resize(ctx context.Context, size image.Point) (Capture, error) {
	m, ok := c.Provenance()
	if !ok || !validCaptureDimensions(uint64(size.X), uint64(size.Y)) {
		return Capture{}, errCaptureMapping
	}
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return Capture{}, err
	}
	source := c.evidence.source
	bounds := source.Bounds()
	img := image.NewNRGBA(image.Rectangle{Max: size})
	for y := range size.Y {
		if err := ctx.Err(); err != nil {
			return Capture{}, err
		}
		sy := bounds.Min.Y + int(capture.ScaleOffset(uint64(y), uint64(size.Y), uint64(bounds.Dy())))
		for x := range size.X {
			sx := bounds.Min.X + int(capture.ScaleOffset(uint64(x), uint64(size.X), uint64(bounds.Dx())))
			img.Set(x, y, source.At(sx, sy))
		}
	}
	result, err := captureWithProvenance(img, m)
	if err == nil {
		result.evidence.source = source
	}
	return result, err
}
