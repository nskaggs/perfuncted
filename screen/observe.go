package screen

import (
	"context"
	"crypto/rand"
	"fmt"
	"image"
	"slices"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// WatchCoordinateSpaceKWinWorkspacePixels identifies physical KWin ScreenShot2
// workspace image coordinates used by explicit region watches.
const WatchCoordinateSpaceKWinWorkspacePixels = "kwin-workspace-pixels"

// ChangeFrame describes one reconstructable observation. Full frames have no
// base; deltas refer to the previous delivered frame. Pixel crops, when
// requested, are independently owned by the consumer.
// Use named fields in literals so optional stream metadata can be omitted.
type ChangeFrame struct {
	FrameID         uint64             `json:"frame_id"`
	GeometryVersion uint64             `json:"geometry_version"`
	BaseFrameID     *uint64            `json:"base_frame_id"`
	Timestamp       time.Time          `json:"timestamp"`
	ScreenRect      image.Rectangle    `json:"screen_rect"`
	ImageBounds     image.Rectangle    `json:"image_bounds"`
	DirtyRects      []image.Rectangle  `json:"dirty_rects"`
	FullFrame       bool               `json:"full_frame"`
	Pixels          []image.Image      `json:"-"`
	StreamID        string             `json:"stream_id,omitempty"`
	Provenance      *CaptureProvenance `json:"provenance,omitempty"`
	// CoordinateSpace identifies ScreenRect and DirtyRects when they use
	// backend image coordinates without a verified desktop mapping.
	CoordinateSpace string `json:"coordinate_space,omitempty"`
}

// MappingAfter returns the recorded mapping for a full frame or a delta
// applied to its immediately preceding reconstructed frame. The base must
// come from the same stream and geometry version for a delta. A full frame
// can rebuild independently or advance a supplied frame from the same stream.
// Within a capture namespace, source frame IDs must also advance.
// The returned mapping only describes captured pixels.
func (f ChangeFrame) MappingAfter(base *ChangeFrame) (CaptureProvenance, error) {
	if f.Provenance == nil || f.StreamID == "" || f.FrameID == 0 || f.GeometryVersion == 0 {
		return CaptureProvenance{}, errCaptureMapping
	}
	m := *f.Provenance
	if !m.valid() || m.DesktopRect != f.ScreenRect || m.PixelBounds != f.ImageBounds {
		return CaptureProvenance{}, errCaptureMapping
	}
	if f.FullFrame && f.BaseFrameID == nil {
		if !f.advancesFullFrame(base, m) {
			return CaptureProvenance{}, errCaptureMapping
		}
		return m, nil
	}
	if !f.hasMappingBase(base, m) {
		return CaptureProvenance{}, errCaptureMapping
	}
	return m, nil
}

func (f ChangeFrame) advancesFullFrame(base *ChangeFrame, mapping CaptureProvenance) bool {
	if base == nil || base.StreamID != f.StreamID {
		return true
	}
	if base.FrameID >= f.FrameID || base.GeometryVersion > f.GeometryVersion {
		return false
	}
	source := base.Provenance
	return source == nil || source.FrameNamespace != mapping.FrameNamespace || source.FrameID < mapping.FrameID
}

func (f ChangeFrame) hasMappingBase(base *ChangeFrame, mapping CaptureProvenance) bool {
	return !f.FullFrame && f.FrameID > 1 && f.BaseFrameID != nil && base != nil && base.Provenance != nil &&
		base.FrameID == *f.BaseFrameID && base.FrameID == f.FrameID-1 &&
		base.StreamID == f.StreamID && base.GeometryVersion == f.GeometryVersion &&
		base.hasValidPredecessor() &&
		base.Provenance.FrameID != 0 && base.ScreenRect == mapping.DesktopRect && base.ImageBounds == mapping.PixelBounds &&
		base.Provenance.FrameID < mapping.FrameID && sameCaptureMapping(*base.Provenance, mapping)
}

func (f ChangeFrame) hasValidPredecessor() bool {
	if f.FullFrame {
		return f.BaseFrameID == nil
	}
	return f.FrameID > 1 && f.BaseFrameID != nil && *f.BaseFrameID == f.FrameID-1
}

func sameCaptureMapping(a, b CaptureProvenance) bool {
	a.FrameID, b.FrameID = 0, 0
	return a == b
}

// ObserveChanges polls a capture source and delivers each changed frame before
// sampling again. Backpressure is deliberate: no frame is queued or dropped,
// so a slow consumer can never receive a delta with a missing base. Each call
// has its own reconstruction state. Capture sources return owned snapshots;
// delivery is synchronous and must honor cancellation.
//
//nolint:gocyclo // Sampling, cancellation and delivery share the last accepted frame.
func ObserveChanges(ctx context.Context, poll time.Duration, includePixels bool, sample func(context.Context) (Capture, error), deliver func(ChangeFrame) error) error {
	if ctx == nil || poll <= 0 || sample == nil || deliver == nil {
		return fmt.Errorf("screen: invalid observation arguments")
	}
	var previous Capture
	var id, version uint64
	var streamID string
	borrowFrame := includePixels && contextutil.BorrowedScreenWatchFrame(ctx)
	timer := time.NewTimer(poll)
	timer.Stop()
	defer timer.Stop()
	for ctx.Err() == nil {
		current, err := sample(ctx)
		if err != nil {
			return err
		}
		if cancelErr := contextutil.ErrorWithCause(ctx); cancelErr != nil {
			return cancelErr
		}
		frame, changed, err := changeFrame(previous, current, id, version, includePixels, borrowFrame)
		if err != nil {
			return err
		}
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		if changed {
			if frame.Provenance != nil {
				if streamID == "" {
					streamID = rand.Text()
				}
				frame.StreamID = streamID
			}
			if err := deliver(frame); err != nil {
				return err
			}
			id, version = frame.FrameID, frame.GeometryVersion
		}
		previous = current
		timer.Reset(poll)
		select {
		case <-ctx.Done():
			return contextutil.ErrorWithCause(ctx)
		case <-timer.C:
		}
	}
	return contextutil.ErrorWithCause(ctx)
}

func changeFrame(previous, current Capture, id, version uint64, includePixels, borrowFrame bool) (ChangeFrame, bool, error) { //nolint:gocyclo // Full and delta frames share one geometry and ownership decision.
	view, err := dirtyFrame(current.Image)
	if err != nil {
		return ChangeFrame{}, false, err
	}
	bounds := view.bounds
	if _, geometryErr := current.ScreenPoint(bounds.Min); geometryErr != nil {
		return ChangeFrame{}, false, geometryErr
	}
	mapping, mapped := current.Provenance()
	before, mappedBefore := previous.Provenance()
	geometryChanged := id == 0 || current.ScreenRect != previous.ScreenRect || bounds != previous.Image.Bounds() ||
		current.coordinateSpace != previous.coordinateSpace ||
		mapped != mappedBefore || (mapped && !sameCaptureMapping(before, mapping))
	var dirty []image.Rectangle
	var resync bool
	if geometryChanged {
		version++
	} else {
		dirty, resync, err = DirtyRects(previous.Image, current.Image, 256)
		if err != nil {
			return ChangeFrame{}, false, err
		}
	}
	full := geometryChanged || resync || slices.Equal(dirty, []image.Rectangle{bounds})
	if !full && len(dirty) == 0 {
		return ChangeFrame{}, false, nil
	}
	frame := ChangeFrame{FrameID: id + 1, GeometryVersion: version, Timestamp: time.Now().UTC(), ScreenRect: current.ScreenRect,
		ImageBounds: bounds, FullFrame: full, CoordinateSpace: current.coordinateSpace}
	if mapped {
		frame.Provenance = &mapping
	}
	if full {
		frame.DirtyRects = []image.Rectangle{current.ScreenRect}
		dirty = []image.Rectangle{bounds}
	} else {
		frame.BaseFrameID = &id
		frame.DirtyRects, err = screenDirtyRects(current, dirty)
		if err != nil {
			return ChangeFrame{}, false, err
		}
	}
	if includePixels {
		frame.Pixels, err = changeCrops(current.Image, dirty, borrowFrame)
		if err != nil {
			return ChangeFrame{}, false, err
		}
	}
	return frame, true, nil
}

func changeCrops(source image.Image, dirty []image.Rectangle, borrowFrame bool) ([]image.Image, error) {
	// Bound owned crop allocations before copying. The CLI also bounds the
	// serialized record at the encoding boundary.
	bounds := source.Bounds()
	if bounds.Dx() > 16384 || bounds.Dy() > 16384 || bounds.Dx() > (16<<20)/bounds.Dy() {
		return nil, fmt.Errorf("screen watch: pixel frame exceeds dimension limit")
	}
	if borrowFrame && len(dirty) == 1 && dirty[0] == bounds {
		return []image.Image{source}, nil
	}
	pixels := make([]image.Image, 0, len(dirty))
	for _, r := range dirty {
		pixels = append(pixels, changeCrop(source, r, borrowFrame))
	}
	return pixels, nil
}

func screenDirtyRects(capture Capture, dirty []image.Rectangle) ([]image.Rectangle, error) {
	rects := make([]image.Rectangle, 0, len(dirty))
	for _, r := range dirty {
		min, err := capture.ScreenPoint(r.Min)
		if err != nil {
			return nil, err
		}
		last, err := capture.ScreenPoint(r.Max.Sub(image.Pt(1, 1)))
		if err != nil {
			return nil, err
		}
		rects = append(rects, image.Rectangle{Min: min, Max: last.Add(image.Pt(1, 1))})
	}
	return rects, nil
}

// Only the synchronous CLI encoder borrows pixels. Owned crops preserve
// partially transparent pixels by copying the exact bytes.
func changeCrop(src image.Image, r image.Rectangle, borrowFrame bool) image.Image {
	switch img := src.(type) {
	case *image.RGBA:
		if borrowFrame {
			return img.SubImage(r)
		}
		dst := image.NewRGBA(r)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			start := img.PixOffset(r.Min.X, y)
			copy(dst.Pix[dst.PixOffset(r.Min.X, y):], img.Pix[start:start+r.Dx()*4])
		}
		return dst
	case *image.NRGBA:
		if borrowFrame {
			return img.SubImage(r)
		}
		dst := image.NewNRGBA(r)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			start := img.PixOffset(r.Min.X, y)
			copy(dst.Pix[dst.PixOffset(r.Min.X, y):], img.Pix[start:start+r.Dx()*4])
		}
		return dst
	default:
		// DirtyRects validates the layout before reaching this point.
		return nil
	}
}
