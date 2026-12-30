package screen

import (
	"context"
	"image"
	"image/color"
	"testing"
)

func TestPhysicalWatchFrameRetainsCoordinateSpaceAcrossDeltas(t *testing.T) {
	rect := image.Rect(600, 100, 620, 120)
	point := image.Pt(603, 108)
	before := Capture{Image: image.NewNRGBA(rect), ScreenRect: rect, coordinateSpace: WatchCoordinateSpaceKWinWorkspacePixels}
	pixels := image.NewNRGBA(rect)
	pixels.SetNRGBA(point.X, point.Y, color.NRGBA{R: 255, A: 255})
	after := before
	after.Image = pixels

	delta, changed, err := changeFrame(before, after, 1, 1, true, false)
	wantDirty := image.Rectangle{Min: point, Max: point.Add(image.Pt(1, 1))}
	if err != nil || !changed || delta.FullFrame || delta.BaseFrameID == nil || *delta.BaseFrameID != 1 ||
		delta.CoordinateSpace != WatchCoordinateSpaceKWinWorkspacePixels || delta.Provenance != nil ||
		len(delta.DirtyRects) != 1 || delta.DirtyRects[0] != wantDirty || len(delta.Pixels) != 1 || delta.Pixels[0].Bounds() != wantDirty {
		t.Fatalf("physical delta = %+v, changed=%t, err=%v", delta, changed, err)
	}

	unlabeled := after
	unlabeled.coordinateSpace = ""
	resync, changed, err := changeFrame(after, unlabeled, delta.FrameID, delta.GeometryVersion, false, false)
	if err != nil || !changed || !resync.FullFrame || resync.CoordinateSpace != "" ||
		resync.GeometryVersion != delta.GeometryVersion+1 || resync.BaseFrameID != nil {
		t.Fatalf("coordinate space change = %+v, changed=%t, err=%v", resync, changed, err)
	}
}

func TestChangeFrameMappingRejectsDroppedAndStaleBases(t *testing.T) {
	region := image.Rect(-4, 0, 0, 4)
	snapshot := func(red uint8, generation uint64) Capture {
		t.Helper()
		img := image.NewNRGBA(image.Rect(0, 0, 6, 6))
		img.SetNRGBA(2, 2, color.NRGBA{R: red, A: 255})
		cap, err := captureWithProvenance(img, CaptureProvenance{
			DesktopRect: region, CoordinateSpace: "wayland-logical", SessionID: "fixture",
			Generation: generation, FrameID: captureFrameSequence.Add(1), SourceDesktop: region,
			SourceFrame: img.Bounds(), SourcePixels: img.Bounds(), SourceScaleX: 1.5, SourceScaleY: 1.5,
		})
		if err != nil {
			t.Fatal(err)
		}
		return cap
	}
	next := func(before Capture, current Capture, base ChangeFrame) ChangeFrame {
		t.Helper()
		frame, changed, err := changeFrame(before, current, base.FrameID, base.GeometryVersion, false, false)
		if !changed || err != nil {
			t.Fatalf("expected changed frame, got %v, %v", changed, err)
		}
		frame.StreamID = "test-stream"
		return frame
	}
	first, second, third, reconfigured := snapshot(1, 1), snapshot(2, 1), snapshot(3, 1), snapshot(3, 2)
	full := next(Capture{}, first, ChangeFrame{})
	delta := next(first, second, full)
	later := next(second, third, delta)
	if _, err := full.MappingAfter(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := later.MappingAfter(&delta); err != nil {
		t.Fatal(err)
	}
	if _, err := later.MappingAfter(&full); err == nil {
		t.Fatal("delta accepted a dropped base")
	}
	zero := full
	zero.FrameID = 0
	firstDelta := delta
	firstDelta.FrameID = 1
	firstDelta.BaseFrameID = &zero.FrameID
	if _, err := firstDelta.MappingAfter(&zero); err == nil {
		t.Fatal("first delta accepted frame zero as its base")
	}
	foreign := delta
	foreign.StreamID = "other-stream"
	if _, err := later.MappingAfter(&foreign); err == nil {
		t.Fatal("delta accepted a base from a different stream")
	}
	for name, corrupt := range map[string]func(*ChangeFrame){
		"desktop rectangle":   func(base *ChangeFrame) { base.ScreenRect = base.ScreenRect.Add(image.Pt(1, 0)) },
		"image bounds":        func(base *ChangeFrame) { base.ImageBounds = base.ImageBounds.Add(image.Pt(1, 0)) },
		"missing predecessor": func(base *ChangeFrame) { base.BaseFrameID = nil },
		"wrong predecessor": func(base *ChangeFrame) {
			id := base.FrameID
			base.BaseFrameID = &id
		},
		"full frame with predecessor": func(base *ChangeFrame) { base.FullFrame = true },
		"capture namespace": func(base *ChangeFrame) {
			mapping := *base.Provenance
			mapping.FrameNamespace = "different-capture-process"
			base.Provenance = &mapping
		},
		"provenance ID": func(base *ChangeFrame) {
			mapping := *base.Provenance
			mapping.FrameID = 0
			base.Provenance = &mapping
		},
	} {
		malformed := delta
		corrupt(&malformed)
		if _, err := later.MappingAfter(&malformed); err == nil {
			t.Errorf("delta accepted malformed base %s", name)
		}
	}
	resync := next(third, reconfigured, later)
	if !resync.FullFrame || resync.BaseFrameID != nil || resync.GeometryVersion != later.GeometryVersion+1 {
		t.Fatalf("mapping generation change did not reset the stream: %+v", resync)
	}
	if _, err := resync.MappingAfter(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := resync.MappingAfter(&full); err != nil {
		t.Fatalf("forward full frame did not recover from a dropped delta: %v", err)
	}
	for name, older := range map[string]ChangeFrame{"out of order": full, "duplicate": resync} {
		if _, err := older.MappingAfter(&resync); err == nil {
			t.Errorf("accepted %s full frame after resync", name)
		}
	}
	regressedSource := next(reconfigured, third, resync)
	duplicateSource := regressedSource
	mapping := *duplicateSource.Provenance
	mapping.FrameID = resync.Provenance.FrameID
	duplicateSource.Provenance = &mapping
	for name, stale := range map[string]ChangeFrame{"older source": regressedSource, "duplicate source": duplicateSource} {
		if !stale.FullFrame || stale.FrameID <= resync.FrameID || stale.GeometryVersion < resync.GeometryVersion {
			t.Fatalf("invalid %s fixture: %+v", name, stale)
		}
		if _, err := stale.MappingAfter(&resync); err == nil {
			t.Errorf("accepted a newer full frame with %s capture provenance", name)
		}
	}
	newNamespace := regressedSource
	newMapping := *newNamespace.Provenance
	newMapping.FrameNamespace = "restarted-capture-source"
	newNamespace.Provenance = &newMapping
	if _, err := newNamespace.MappingAfter(&resync); err != nil {
		t.Fatalf("full frame could not rebuild from another capture namespace: %v", err)
	}
	regressedGeometry := full
	regressedGeometry.FrameID = resync.FrameID + 1
	if _, err := regressedGeometry.MappingAfter(&resync); err == nil {
		t.Error("accepted a forward frame with a regressed geometry version")
	}
	otherStream := resync
	otherStream.StreamID = "replaced-stream"
	if _, err := full.MappingAfter(&otherStream); err != nil {
		t.Fatalf("full frame did not initialize a different stream: %v", err)
	}
}

func TestCaptureProvenanceFractionalCropAndResize(t *testing.T) {
	output := image.Rect(-5, -3, 0, 0)
	frame := image.NewNRGBA(image.Rect(4, 7, 12, 12))
	for y := frame.Bounds().Min.Y; y < frame.Bounds().Max.Y; y++ {
		for x := frame.Bounds().Min.X; x < frame.Bounds().Max.X; x++ {
			frame.SetNRGBA(x, y, color.NRGBA{R: uint8(x), G: uint8(y), A: 255})
		}
	}
	captured, err := mappedCapture(frame, output, "logical", 1.5)
	if err != nil {
		t.Fatal(err)
	}
	cropped, err := captured.CropDesktop(image.Rect(-4, -2, -2, 0))
	if err != nil {
		t.Fatal(err)
	}
	provenance, ok := cropped.Provenance()
	if !ok || provenance.SourcePixels != image.Rect(6, 9, 9, 12) || provenance.PixelBounds != image.Rect(0, 0, 3, 3) {
		t.Fatalf("unexpected crop mapping: %+v", provenance)
	}
	if got := cropped.Image.At(0, 0); got != frame.At(6, 9) {
		t.Fatalf("cropped pixel = %v, want %v", got, frame.At(6, 9))
	}
	point, err := provenance.DesktopPoint(image.Pt(2, 2))
	if err != nil || point != image.Pt(-3, -1) {
		t.Fatalf("last pixel maps to %v, %v", point, err)
	}
	if _, err := provenance.DesktopPoint(image.Pt(3, 2)); err == nil {
		t.Fatal("exclusive pixel edge mapped to desktop")
	}
	if _, err := captured.CropDesktop(image.Rect(-6, -3, -2, -1)); err == nil {
		t.Fatal("clipped crop accepted")
	}
	resized, err := cropped.Resize(context.Background(), image.Pt(1, 1))
	if err != nil {
		t.Fatal(err)
	}
	resizedMapping, ok := resized.Provenance()
	if !ok || resizedMapping.FrameID != provenance.FrameID {
		t.Fatalf("resize lost original frame: %+v", resizedMapping)
	}
	if _, err := resizedMapping.PixelPoint(image.Pt(-3, -1)); err == nil {
		t.Fatal("downsampled desktop cell unexpectedly maps to a pixel")
	}
	reexpanded, err := resized.Resize(context.Background(), image.Pt(3, 3))
	if err != nil || reexpanded.Image.At(2, 2) != frame.At(8, 11) {
		t.Fatalf("second resize failed to sample original crop: %v", err)
	}
	resized.Image = image.NewNRGBA(resized.Image.Bounds())
	if _, ok := resized.Provenance(); ok {
		t.Fatal("replacement image reused capture evidence")
	}
}
