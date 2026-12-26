//go:build integration && linux

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/screen"
)

func certifyReleaseWindowCapture(t *testing.T, ctx context.Context, s *suite, binary string, target *perfuncted.Window) {
	t.Helper()
	info, err := target.WithContext(ctx).Info()
	if err != nil {
		t.Fatal(err)
	}
	want, err := s.pf.Screen().WithContext(ctx).CaptureWindow(target)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	metaPath := filepath.Join(dir, "metadata.json")
	for _, selector := range [][]string{{"--id", info.StableID()}, {"--window", info.Title}} {
		args := append([]string{"screenshot", "--out", "-", "--metadata", metaPath}, selector...)
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = s.rt.EnvList()
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("window PNG: %v: %s", err, stderr.String())
		}
		img, err := png.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		var meta screen.WindowCapture
		if err := json.Unmarshal(data, &meta); err != nil {
			t.Fatal(err)
		}
		expected := image.Rect(info.X, info.Y, info.X+info.W, info.Y+info.H)
		if meta.WindowID != info.StableID() || meta.ScreenRect != expected || meta.ScreenRect != want.ScreenRect || meta.PixelBounds != want.PixelBounds || meta.Mode != screen.WindowCaptureVisibleScreenCrop || meta.PixelScaleX != want.PixelScaleX || meta.PixelScaleY != want.PixelScaleY || img.Bounds().Size() != meta.PixelBounds.Size() {
			t.Fatalf("wrong CLI provenance: %+v; expected %v, API=%+v", meta, expected, want)
		}
	}
	if s.mode != displayHeadlessWayland && s.mode != displayNestedWayland {
		return
	}
	output := filepath.Join(dir, "background.png")
	metadata := filepath.Join(dir, "background.json")
	cmd := exec.CommandContext(ctx, binary, "screenshot", "--id", info.StableID(), "--background", "--out", output, "--metadata", metadata)
	cmd.Env = s.rt.EnvList()
	out, err := cmd.CombinedOutput()
	if !s.pf.Capability(perfuncted.CapabilityScreen).Supports("background-capture") || info.SwayToplevel == "" {
		if err == nil || !bytes.Contains(out, []byte(perfuncted.ErrUnsupported.Error())) {
			t.Fatalf("expected unsupported background capture: %v: %s", err, out)
		}
		for _, path := range []string{output, metadata} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("unsupported background capture emitted %s: %v", path, err)
			}
		}
		return
	}
	if err != nil {
		t.Fatalf("Sway background capture: %v: %s", err, out)
	}
	data, err := os.ReadFile(metadata)
	if err != nil {
		t.Fatal(err)
	}
	var meta screen.WindowCapture
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	if info.Backend != "sway" || info.SessionID == "" || meta.WindowID != info.StableID() || meta.PID != info.PID || meta.Mode != screen.WindowCaptureSwayToplevel {
		t.Fatalf("wrong Sway background target: %+v, expected %+v", meta, info)
	}
	if meta.ScreenRect != (image.Rectangle{}) || meta.RecordedProvenance != nil || meta.InputMapping != nil || meta.PixelScaleX != 0 || meta.PixelScaleY != 0 {
		t.Fatalf("unexpected desktop mapping for Sway surface: %+v", meta)
	}
	data, err = os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil || img.Bounds() != meta.PixelBounds {
		t.Fatalf("background PNG does not match %+v: %v", meta, err)
	}
}
