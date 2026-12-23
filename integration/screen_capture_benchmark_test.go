//go:build integration

package integration_test

import (
	"context"
	"fmt"
	"image"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
)

// BenchmarkManagedScreenCapture measures capture only, with no diff or encoding.
func BenchmarkManagedScreenCapture(b *testing.B) {
	s := currentSuite
	if s.mode != displayHeadlessWayland {
		b.Skip("requires managed headless Wayland")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	w, h, err := s.pf.Screen().WithContext(ctx).Resolution()
	if err != nil || w <= 0 || h <= 0 {
		b.Fatalf("resolution %dx%d: %v", w, h, err)
	}
	rect := image.Rect(0, 0, w, h)
	// Exclude first-use protocol setup from the repeated capture baseline.
	first, err := s.pf.Screen().WithContext(ctx).Capture(rect)
	if err != nil {
		b.Fatal(err)
	}
	mapping, ok := first.Provenance()
	if !ok || mapping.DesktopRect != rect || mapping.OutputID == "" {
		b.Fatal("unverified output")
	}
	b.Logf("warm output=%s backend=%s", mapping.OutputID, s.pf.Capability(perfuncted.CapabilityScreen).Backend)
	b.Run(fmt.Sprintf("managed-headless-wayland/%dx%d", w, h), func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			capture, err := s.pf.Screen().WithContext(ctx).Capture(rect)
			if err != nil {
				b.Fatal(err)
			}
			m, ok := capture.Provenance()
			if !ok || m.OutputID != mapping.OutputID || m.Generation != mapping.Generation || m.SessionID != mapping.SessionID {
				b.Fatal("output mapping changed")
			}
			if capture.Image == nil || capture.Image.Bounds().Size() != rect.Size() {
				b.Fatal("unexpected capture dimensions")
			}
		}
	})
}
