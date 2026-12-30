package screen

import (
	"context"
	"errors"
	"fmt"
	"image"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

var errWlrSingleOutput = fmt.Errorf("screen/wlr: whole-desktop capture requires exactly one output: %w", capability.ErrUnsupported)

// wlrDesktopGeometry is owned by the screencopy connection. Its xdg-output
// object describes the same wl_output object used in CaptureOutput requests.
type wlrDesktopGeometry struct {
	registry          *wl.Registry
	manager, selected uint32
	outputs           map[uint32]struct{}
	outputVersions    map[uint32]uint32
	bound             bool
	position, size    image.Point
	hasPosition       bool
	name              string
	version           uint64
	outputInventory   uint64
}

func (g *wlrDesktopGeometry) addOutput(name uint32) {
	if _, exists := g.outputs[name]; !exists {
		g.outputs[name] = struct{}{}
		g.version++
		g.outputInventory++
	}
}

func (g *wlrDesktopGeometry) removeGlobal(name uint32) {
	if name == g.manager {
		g.manager = 0
	}
	if _, exists := g.outputs[name]; exists {
		delete(g.outputs, name)
		delete(g.outputVersions, name)
		g.version++
		g.outputInventory++
	}
}

func (g *wlrDesktopGeometry) applyEvent(opcode uint32, _ int, data []byte) {
	if len(data) != 8 {
		return
	}
	value := image.Pt(int(int32(wl.Uint32(data))), int(int32(wl.Uint32(data[4:]))))
	switch opcode {
	case 0: // logical_position
		if !g.hasPosition || g.position != value {
			g.position, g.hasPosition = value, true
			g.version++
		}
	case 1: // logical_size
		if g.size != value {
			g.size = value
			g.version++
		}
	}
}

func (b *WlrScreencopyBackend) prepareOutputGeometry(ctx context.Context, conn *wl.Context, singleOutput bool) (uint64, error) {
	g := &b.desktop
	if !g.bound && g.manager != 0 {
		manager, output := &wlRawProxy{}, &wlRawProxy{dispatchFn: g.applyEvent}
		conn.Register(manager)
		conn.Register(output)
		if err := g.registry.BindContext(ctx, g.manager, "zxdg_output_manager_v1", 1, manager.ID()); err != nil {
			return 0, fmt.Errorf("screen/wlr: bind xdg-output manager: %w", err)
		}
		if err := sendWaylandRequest(ctx, conn, manager.ID(), 1, wlUint32Payload(output.ID(), b.output.ID())); err != nil {
			return 0, fmt.Errorf("screen/wlr: bind xdg-output: %w", err)
		}
		g.bound = true
	}
	if err := conn.RoundTripContext(ctx); err != nil {
		return 0, fmt.Errorf("screen/wlr: read output geometry: %w", err)
	}
	if singleOutput {
		if err := g.requireSingleOutput(); err != nil {
			return 0, err
		}
	}
	if _, selected := g.outputs[g.selected]; !selected {
		return 0, fmt.Errorf("screen/wlr: selected output is no longer present: %w: %w", find.ErrUnverifiedCaptureGeometry, capability.ErrUnsupported)
	}
	if !g.hasPosition || g.size.X <= 0 || g.size.Y <= 0 {
		return 0, fmt.Errorf("screen/wlr: no authoritative xdg-output geometry: %w: %w", find.ErrUnverifiedCaptureGeometry, capability.ErrUnsupported)
	}
	return g.version, nil
}

func (g *wlrDesktopGeometry) requireSingleOutput() error {
	if len(g.outputs) != 1 {
		return errWlrSingleOutput
	}
	return nil
}

func (g *wlrDesktopGeometry) observeSingleOutput(ctx context.Context, conn *wl.Context) error {
	if err := conn.RoundTripContext(ctx); err != nil {
		return fmt.Errorf("screen/wlr: read desktop outputs: %w", err)
	}
	if err := g.requireSingleOutput(); err != nil {
		return err
	}
	if _, live := g.outputs[g.selected]; !live {
		return fmt.Errorf("screen/wlr: selected output is no longer present: %w: %w", find.ErrUnverifiedCaptureGeometry, capability.ErrUnsupported)
	}
	return nil
}

type wlrCaptureGeometry struct {
	outputRect     image.Rectangle
	singleOutput   bool
	region         image.Rectangle
	regionScale    uint32
	verifiedRegion image.Rectangle
	provenance     bool
	requested      image.Rectangle
	swaySocket     string
	swayOutput     swayCaptureOutput
	swayLayout     []swayCaptureOutput
	generation     uint64
	outputVersion  uint64
	layoutTarget   *swayLayoutTarget
}

func (g *wlrCaptureGeometry) verifiedPixelRegion(rect image.Rectangle, bi bufInfo) (image.Rectangle, uint32, error) {
	if !rect.In(g.outputRect) {
		return image.Rectangle{}, 0, fmt.Errorf("%w: desktop capture region %v is outside selected output %v", find.ErrUnverifiedCaptureGeometry, rect, g.outputRect)
	}
	logicalWidth := uint32(g.outputRect.Dx())
	if bi.width%logicalWidth != 0 {
		return image.Rectangle{}, 0, fmt.Errorf("%w: Wlr frame has a fractional output scale", find.ErrUnverifiedCaptureGeometry)
	}
	scale := bi.width / logicalWidth
	if g.swaySocket != "" && (g.swayOutput.Scale != float64(scale) ||
		uint64(g.outputRect.Dy())*uint64(scale) != uint64(bi.height)) {
		return image.Rectangle{}, 0, fmt.Errorf("%w: Wlr frame has no exact integer Sway output scale", find.ErrUnverifiedCaptureGeometry)
	}
	local := rect.Sub(g.outputRect.Min)
	physical, err := verifiedPhysicalRect(local, scale, int(bi.width), int(bi.height))
	return physical, scale, err
}

// directDesktopRegion runs after the xdg-output geometry round trip. The
// untransformed output must have an exact integer logical-to-mode scale.
func (b *WlrScreencopyBackend) directDesktopRegion(rect image.Rectangle) (image.Rectangle, uint32) {
	if b.desktop.manager == 0 || !b.normalTransform {
		return image.Rectangle{}, 0
	}
	return b.desktop.directRegion(rect, image.Pt(b.pW, b.pH), b.scale)
}

func (g *wlrDesktopGeometry) directRegion(rect image.Rectangle, mode image.Point, scale uint32) (image.Rectangle, uint32) {
	if !g.hasPosition || scale == 0 ||
		int64(g.size.X)*int64(scale) != int64(mode.X) || int64(g.size.Y)*int64(scale) != int64(mode.Y) {
		return image.Rectangle{}, 0
	}
	// Use the same overflow and containment checks as the verified full frame.
	desktop, err := g.captureRectangle(g.version, bufInfo{width: uint32(mode.X), height: uint32(mode.Y)}, false)
	if err != nil || !rect.In(desktop) || rect == desktop {
		return image.Rectangle{}, 0
	}
	// A near-full scaled crop saves little copying and uses different buffer
	// dimensions. Keep the full-frame path unless a crop can save substantial work.
	if scale > 1 && int64(rect.Dx())*int64(rect.Dy()) > int64(g.size.X)*int64(g.size.Y)/2 {
		return image.Rectangle{}, 0
	}
	return rect.Sub(desktop.Min), scale
}

func wlrNormalOutputTransform(data []byte) bool {
	// Skip x, y, physical width/height and subpixel, then the padded make and
	// model strings. The only remaining argument is the output transform.
	if len(data) < 20 {
		return false
	}
	data = data[20:]
	for range 2 {
		if len(data) < 4 {
			return false
		}
		n := uint64(wl.Uint32(data))
		data = data[4:]
		padded := (n + 3) &^ 3
		if padded > uint64(len(data)) || n == 0 || data[n-1] != 0 {
			return false
		}
		data = data[padded:]
	}
	return len(data) == 4 && wl.Uint32(data) == 0
}

// prepareCaptureRegion admits only an in-bounds crop on an untransformed,
// scale-one output. The full-frame path retains its existing clipping and
// mapping for other layouts.
func (b *WlrScreencopyBackend) prepareCaptureRegion(ctx context.Context, conn *wl.Context, rect image.Rectangle) (image.Rectangle, uint64, error) {
	if b.desktop.manager == 0 || b.scale != 1 || !b.normalTransform || !rect.In(image.Rect(0, 0, b.pW, b.pH)) {
		return image.Rectangle{}, 0, nil
	}
	version, err := b.prepareOutputGeometry(ctx, conn, false)
	if errors.Is(err, capability.ErrUnsupported) {
		return image.Rectangle{}, 0, nil
	}
	if err != nil {
		return image.Rectangle{}, 0, err
	}
	if b.desktop.manager == 0 || b.scale != 1 || !b.normalTransform || b.desktop.size != image.Pt(b.pW, b.pH) ||
		!rect.In(image.Rect(0, 0, b.pW, b.pH)) || rect.Size() == b.desktop.size {
		return image.Rectangle{}, 0, nil
	}
	return rect, version, nil
}

func (g *wlrDesktopGeometry) captureRectangle(version uint64, buffer bufInfo, yInverted bool) (image.Rectangle, error) {
	w, h := int64(buffer.width), int64(buffer.height)
	logicalW, logicalH := int64(g.size.X), int64(g.size.Y)
	if version != g.version || yInverted || w < logicalW || h < logicalH || w*logicalH != h*logicalW {
		return image.Rectangle{}, fmt.Errorf("screen/wlr: captured frame does not match stable desktop geometry: %w", find.ErrUnverifiedCaptureGeometry)
	}
	x, y := int64(g.position.X)+logicalW, int64(g.position.Y)+logicalH
	if int64(int(x)) != x || int64(int(y)) != y {
		return image.Rectangle{}, fmt.Errorf("screen/wlr: desktop bounds overflow: %w", find.ErrUnverifiedCaptureGeometry)
	}
	return image.Rectangle{Min: g.position, Max: image.Pt(int(x), int(y))}, nil
}

// CaptureDesktop returns a verified capture of the full desktop. On Sway,
// outputs with a shared integer scale and rectangular layout can be combined.
func (b *WlrScreencopyBackend) CaptureDesktop(ctx context.Context) (Capture, error) {
	frame, err := b.captureMappedOutput(ctx, true, image.Rectangle{})
	if errors.Is(err, errWlrSingleOutput) {
		return b.captureSwayDesktop(ctx)
	}
	return frame, err
}

// CaptureRegion captures a verified Sway desktop region. Other wlroots
// compositors still provide their legacy image-only region capture.
func (b *WlrScreencopyBackend) CaptureRegion(ctx context.Context, rect image.Rectangle) (Capture, error) {
	ctx = contextutil.Default(ctx)
	geometry := wlrCaptureGeometry{provenance: true, requested: rect, verifiedRegion: rect}
	result, err := b.captureMappedFrame(ctx, &geometry)
	if errors.Is(err, errNoSwayMapping) {
		img, grabErr := b.Grab(ctx, rect)
		return Capture{Image: img, ScreenRect: rect}, grabErr
	}
	if errors.Is(err, errSwayRegionCoverage) {
		result, err = b.captureSwayRegion(ctx, &geometry)
	}
	if err != nil {
		return Capture{}, err
	}
	if contextutil.ScreenWatchTarget(ctx) != 0 {
		// Retain the legacy image origin for integer-scale watches. Mapping
		// remains anchored to the authoritative Sway output geometry.
		mapping, _ := result.Provenance()
		scale := int(mapping.SourceScaleX)
		if float64(scale) == mapping.SourceScaleX {
			watchOrigin := logicalRectToPhysical(rect, scale).Min
			if rect != result.ScreenRect || watchOrigin != result.Image.Bounds().Min {
				return result.cropDesktopAt(rect, watchOrigin)
			}
		}
	}
	if rect == result.ScreenRect {
		return result, nil
	}
	return result.CropDesktop(rect)
}

// GrabScanFrame captures the union of regions in a compact hash scan. The
// optional mapping converts its desktop subregions to native frame pixels.
// If they cannot share one Sway output, the caller can capture them separately.
func (b *WlrScreencopyBackend) GrabScanFrame(ctx context.Context, rect image.Rectangle) (image.Image, func(image.Rectangle) image.Rectangle, error) {
	frame, err := b.captureMappedOutput(ctx, false, rect)
	if errors.Is(err, errNoSwayMapping) {
		img, grabErr := b.Grab(ctx, rect)
		return img, nil, grabErr
	}
	if errors.Is(err, errSwayRegionCoverage) {
		return nil, nil, capability.ErrUnsupported
	}
	if err != nil {
		return nil, nil, err
	}
	mapping, ok := frame.Provenance()
	if !ok || !rect.In(mapping.DesktopRect) {
		return nil, nil, find.ErrUnverifiedCaptureGeometry
	}
	offset := mapping.PixelBounds.Min.Sub(mapping.SourcePixels.Min)
	return frame.Image, func(region image.Rectangle) image.Rectangle {
		return mapping.sourceEdges(region).Add(offset)
	}, nil
}

func (b *WlrScreencopyBackend) captureMappedOutput(ctx context.Context, singleOutput bool, rect image.Rectangle) (Capture, error) {
	geometry := wlrCaptureGeometry{singleOutput: singleOutput, provenance: true, requested: rect, verifiedRegion: rect}
	return b.captureMappedFrame(ctx, &geometry)
}

func (b *WlrScreencopyBackend) captureMappedFrame(ctx context.Context, geometry *wlrCaptureGeometry) (Capture, error) {
	var result Capture
	var cropped bool
	buffer := contextutil.ScreenWatchCaptureBuffer(ctx)
	decode := func(pixels []byte, bi bufInfo) error {
		if geometry.layoutTarget != nil && geometry.swayOutput.Transform == "normal" && geometry.requested != geometry.outputRect {
			if rect, _, err := geometry.verifiedPixelRegion(geometry.requested, bi); err == nil {
				result.Image = decodeBGRARectInto(pixels, int(bi.width), int(bi.height), int(bi.stride), rect, buffer)
				cropped = true
				return nil
			}
		}
		var err error
		result.Image, err = decodeSwayOutput(contextutil.Default(ctx), pixels, bi, geometry.swayOutput.Transform, buffer)
		return err
	}
	if err := b.captureMappedPixels(ctx, geometry, decode); err != nil {
		return Capture{}, err
	}
	result.ScreenRect = geometry.outputRect
	if geometry.swaySocket != "" {
		if !geometry.region.Empty() || cropped {
			rect := geometry.requested
			output := geometry.swayOutput
			mapping := swayCaptureProvenance(output, geometry.generation, image.Rect(0, 0, int(output.CurrentMode.Width), int(output.CurrentMode.Height)))
			mapping.DesktopRect = rect
			mapping.SourcePixels = mapping.sourceEdges(rect)
			return captureWithProvenance(result.Image, mapping)
		}
		return mappedSwayCapture(result.Image, geometry.swayOutput, geometry.generation)
	}
	return result, nil
}

func (b *WlrScreencopyBackend) captureMappedPixels(ctx context.Context, geometry *wlrCaptureGeometry, use func([]byte, bufInfo) error) error {
	err := b.captureOutput(ctx, geometry, use)
	if errors.Is(err, errWlrRegionSize) {
		*geometry = wlrCaptureGeometry{singleOutput: geometry.singleOutput, provenance: true, requested: geometry.requested, layoutTarget: geometry.layoutTarget}
		return b.captureOutput(ctx, geometry, use)
	}
	return err
}

func mappedSwayCapture(img image.Image, output swayCaptureOutput, generation uint64) (Capture, error) {
	return captureWithProvenance(img, swayCaptureProvenance(output, generation, img.Bounds()))
}

func swayCaptureProvenance(output swayCaptureOutput, generation uint64, bounds image.Rectangle) CaptureProvenance {
	rect := output.desktopRect()
	return CaptureProvenance{
		DesktopRect: rect, CoordinateSpace: "wayland-logical",
		SessionID: output.SessionID, OutputID: output.Name, Generation: generation, FrameID: captureFrameSequence.Add(1),
		OutputTransform: output.Transform, SourceDesktop: rect, SourceFrame: bounds, SourcePixels: bounds, SourceScaleX: output.Scale, SourceScaleY: output.Scale,
	}
}
