//go:build linux && nativedesktop

package native_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	pf "github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/capturebench"
	"github.com/nskaggs/perfuncted/v2/window"
	"golang.org/x/sys/unix"
)

func (f fixture) open(t *testing.T, ctx context.Context) *pf.FrameStream {
	t.Helper()
	s, err := f.session.Screen().WithContext(ctx).Latest(f.name)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f fixture) accept(t *testing.T, binary string) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	if s, err := f.session.Screen().Latest("absent"); err == nil {
		_ = s.Close()
		t.Fatal("accepted missing output")
	}
	warm, closeWarm, _ := f.reader(t, ctx, "warm")
	if _, err := warm(); err != nil {
		t.Fatal(err)
	}
	start, baseline := time.Now(), cpu()
	for time.Since(start) < time.Second {
		if _, err := warm(); err != nil {
			t.Fatal(err)
		}
	}
	t.Log("warm idle CPU", cpu()-baseline, "over", time.Since(start))
	closeWarm()
	s := f.open(t, ctx)
	first, err := s.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := first.Provenance()
	last, err := m.DesktopPoint(raster.Max.Sub(image.Pt(1, 1)))
	if !ok || err != nil || last != f.rect.Max.Sub(image.Pt(1, 1)) || m.OutputID != f.name ||
		m.SourceScaleX != f.scale || m.SourceScaleY != f.scale || m.DesktopRect != f.rect || m.PixelBounds != raster {
		t.Fatal("wrong output mapping", m, last, err)
	}
	idle := cpu()
	time.Sleep(time.Second)
	t.Log("native idle CPU per second", cpu()-idle)
	for i := 2; i <= 11; i++ {
		f.send(i)
		time.Sleep(100 * time.Millisecond)
	}
	// Leave the reader stalled through a full second of idle time. The last
	// terminal write precedes presentation and race-instrumented decoding.
	time.Sleep(time.Second)
	frame, err := s.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	v, err := capturebench.Marker(frame.Image)
	initial, initialErr := capturebench.Marker(first.Image)
	if err != nil || initialErr != nil || initial != 1 || v != 11 || frame.Skipped == 0 || frame.Skipped != frame.Sequence-first.Sequence-1 {
		t.Fatal(initial, v, frame, err, initialErr)
	}
	t.Log("slow reader", frame.Sequence, frame.Skipped)
	if f.rect.Min.X != 0 {
		f.moveScene(t, ctx, s, frame)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	f.cycles(t, ctx, f.open)
	f.cli(t, ctx, binary)
	other, err := pf.Open(pf.Require(pf.CapabilityScreen))
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := other.Screen().Latest(f.name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = blocked.Next(ctx); err != nil {
		t.Fatal(err)
	}
	if err = other.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = blocked.Next(ctx); !errors.Is(err, pf.ErrSessionClosed) {
		t.Fatal("session close", err)
	}
	s = f.open(t, ctx)
	defer s.Close()
	time.Sleep(150 * time.Millisecond)
	run(t, "swaymsg", "output", f.name, "scale", "1.5")
	// Restore the original layout before handoff. A current snapshot alone
	// cannot distinguish the queued frame from a fresh capture.
	run(t, "swaymsg", "output", f.name, "scale", fmt.Sprint(f.scale))
	if _, err := s.Next(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("stale output", err)
	}
	f.rotations(t, ctx)
	if f.rect.Min.X != 0 {
		f.rejectLayoutChanges(t, ctx)
	}
}

func (f fixture) rotations(t *testing.T, ctx context.Context) {
	for _, angle := range []string{"90", "180", "270", "flipped", "flipped-90", "flipped-180", "flipped-270"} {
		run(t, "swaymsg", "output", f.name, "transform", angle)
		f.send(42)
		f.markCorner()
		time.Sleep(300 * time.Millisecond)
		s := f.open(t, ctx)
		defer s.Close()
		frame, err := s.Next(ctx)
		if err != nil {
			t.Fatal(angle, err)
		}
		m, ok := frame.Provenance()
		want := raster.Size()
		switch angle {
		case "90", "270", "flipped-90", "flipped-270":
			want = image.Pt(want.Y, want.X)
		}
		if !ok || m.OutputTransform != angle || m.OutputID != f.name || m.PixelBounds.Size() != want || m.SourceScaleX != f.scale {
			t.Fatal(angle, m)
		}
		still, err := f.session.Screen().WithContext(ctx).Capture(m.DesktopRect)
		if err != nil {
			t.Fatal(angle, err)
		}
		// The terminal centers its character grid with variable edge padding.
		if !hasCornerMarker(frame.Image) {
			t.Fatalf("%s: top left marker missing", angle)
		}
		if !bytes.Equal(frame.Image.(*image.RGBA).Pix, still.Image.(*image.RGBA).Pix) {
			t.Fatal(angle, "different pixels")
		}
		f.send(43)
		time.Sleep(150 * time.Millisecond)
		run(t, "swaymsg", "output", f.name, "transform", "normal")
		if _, err := s.Next(ctx); err == nil || ctx.Err() != nil {
			t.Fatal(angle, "stale rotation", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func (f fixture) rejectLayoutChanges(t *testing.T, ctx context.Context) {
	s := f.open(t, ctx)
	defer s.Close()
	if _, err := s.Next(ctx); err != nil {
		t.Fatal(err)
	}
	// Leave capture waiting for damage with no queued frame to validate.
	time.Sleep(150 * time.Millisecond)
	run(t, "swaymsg", "output", "HEADLESS-2", "scale", "1.25")
	run(t, "swaymsg", "output", "HEADLESS-2", "scale", "1")
	idle, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if _, err := s.Next(idle); err == nil || idle.Err() != nil {
		t.Fatal("missed transient sibling change", err)
	}
	next := f.open(t, ctx)
	defer next.Close()
	if _, err := next.Next(ctx); err != nil {
		t.Fatal(err)
	}
	run(t, "swaymsg", "output", f.name, "unplug")
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := next.Next(bounded); err == nil || bounded.Err() != nil {
		t.Fatal("selected output loss", err)
	}
}

func (f fixture) cycles(t *testing.T, ctx context.Context, open func(*testing.T, context.Context) *pf.FrameStream) {
	counts := func() (int, int, int) {
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(fds), strings.Count(read("/proc/self/maps"), "rw-s"), runtime.NumGoroutine()
	}
	fd, maps, g := counts()
	var longest time.Duration
	for i := range 100 {
		parent, cancel := context.WithCancel(ctx)
		s := open(t, parent)
		if i%2 == 0 {
			if _, err := s.Next(ctx); err != nil {
				cancel()
				t.Fatal(err)
			}
		} else {
			time.Sleep(25 * time.Millisecond)
		}
		start := time.Now()
		cancel()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		longest = max(longest, time.Since(start))
	}
	a, b, c := counts()
	t.Logf("100 cycles max close=%v fd=%d/%d shared=%d/%d goroutines=%d/%d", longest, fd, a, maps, b, g, c)
	if longest > time.Second || a > fd || b > maps || c > g {
		t.Fatal("stream resource growth")
	}
}

func (f fixture) cli(t *testing.T, ctx context.Context, binary string) {
	out := run(t, binary, "screen", "latest", "--name", f.name, "--duration", "600ms")
	var record struct {
		Mode, Backend string
		Sequence      uint64
		Provenance    struct {
			Output string `json:"output_id"`
		}
	}
	if err := json.Unmarshal([]byte(strings.Split(out, "\n")[0]), &record); err != nil || record.Mode != "native" || record.Backend != "ext-image-copy" || record.Sequence != 1 || record.Provenance.Output != f.name || strings.Contains(out, "png_base64") || !strings.Contains(out, "deadline exceeded") {
		t.Fatal(out, err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err = unix.FcntlInt(w.Fd(), unix.F_SETPIPE_SZ, 4096); err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	bounded, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(bounded, binary, "screen", "latest", "--name", f.name, "--include-pixels")
	cmd.Stdout = w
	var stderr strings.Builder
	cmd.Stderr = &stderr
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || bounded.Err() != nil || !strings.Contains(stderr.String(), "timeout") {
		t.Fatal(err, stderr.String())
	}
}

// Moving the fullscreen client and focus must not retarget the output stream.
func (f fixture) moveScene(t *testing.T, ctx context.Context, s *pf.FrameStream, previous pf.LatestFrame) {
	const sibling = "HEADLESS-2"
	other, err := f.session.Screen().WithContext(ctx).Latest(sibling)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	next := func(read context.Context, stream *pf.FrameStream) image.Image {
		t.Helper()
		frame, err := stream.Next(read)
		if errors.Is(err, context.DeadlineExceeded) && read.Err() != nil && ctx.Err() == nil {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		m, ok := frame.Provenance()
		if stream == other {
			if !ok || m.OutputID != sibling {
				t.Fatal("wrong sibling mapping", m)
			}
			return frame.Image
		}
		if !ok || m.OutputID != f.name || m.DesktopRect != f.rect || m.SourceScaleX != f.scale ||
			frame.StreamID != previous.StreamID || frame.Sequence != previous.Sequence+frame.Skipped+1 || frame.Captured.Before(previous.Captured) {
			t.Fatal("stream changed with window focus", frame.Sequence, m)
		}
		previous = frame
		return frame.Image
	}
	// Terminal resize can follow focus. Repaint until all samples agree.
	present := func(stream *pf.FrameStream, marker int) {
		t.Helper()
		for {
			f.send(marker)
			read, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			img := next(read, stream)
			cancel()
			if img != nil {
				if v, err := capturebench.Marker(img); err == nil && v == marker {
					return
				}
			}
		}
	}
	for marker := 12; marker < 22; marker += 2 {
		run(t, "swaymsg", "[title=^scene$] move container to output "+sibling)
		run(t, "swaymsg", "focus output "+sibling)
		present(other, marker)
		// The selected output now shows the empty Sway workspace.
		for {
			img := next(ctx, s)
			if v, err := capturebench.Marker(img); err == nil && v == marker {
				t.Fatal("stream followed window to sibling output")
			}
			// An earlier frame can still be pending from before the move.
			if emptyWorkspace(img) {
				break
			}
		}
		run(t, "swaymsg", "[title=^scene$] move container to output "+f.name)
		for _, active := range []bool{false, true} {
			if active {
				run(t, "swaymsg", "focus output "+f.name)
			}
			if _, err := f.session.Windows().WithContext(ctx).Wait(window.Match{TitleContains: "scene", Active: &active}); err != nil {
				t.Fatal("window focus", active, err)
			}
		}
		present(s, marker+1)
	}
}

func emptyWorkspace(img image.Image) bool {
	for _, p := range []image.Point{{200, 200}, {800, 200}, {300, 600}} {
		r, g, b, a := img.At(p.X, p.Y).RGBA()
		if r|g|b != 0 || a != 65535 {
			return false
		}
	}
	return true
}

func (f fixture) windowStream(t *testing.T, w *pf.Window, binary string) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	bundle := f.session.Screen().WithContext(ctx)
	f.cycles(t, ctx, func(t *testing.T, parent context.Context) *pf.FrameStream {
		t.Helper()
		stream, err := f.session.Screen().WithContext(parent).LatestWindow(w)
		if err != nil {
			t.Fatal(err)
		}
		return stream
	})
	out := run(t, binary, "screen", "latest", "--id", w.ID().String(), "--duration", "600ms")
	if !strings.Contains(out, `"window_id":"`+w.ID().String()+`"`) || strings.Contains(out, "provenance") || strings.Contains(out, "png_base64") || !strings.Contains(out, "deadline exceeded") {
		t.Fatal(out)
	}
	s, err := bundle.LatestWindow(w)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	frame, err := s.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := frame.Provenance(); ok || frame.Window == nil || frame.Window.WindowID != w.ID().String() || frame.Window.SessionID != w.CachedInfo().SessionID || frame.Window.PixelBounds != frame.Image.Bounds() || !frame.ScreenRect.Empty() {
		t.Fatal("invalid provenance", frame.Window)
	}
	still, err := bundle.Capture(f.rect)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frame.Image.(*image.RGBA).Pix, still.Image.(*image.RGBA).Pix) {
		t.Fatal("wrong fullscreen pixels")
	}
	f.send(2)
	time.Sleep(200 * time.Millisecond)
	run(t, "swaymsg", "[title=^scene$] fullscreen disable")
	time.Sleep(300 * time.Millisecond)
	if _, err := s.Next(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("resize", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	start(t, "foot", "--app-id=pf-decoy", "--title=decoy", "--override=colors-dark.background=cc3366", "-e", "sleep", "45")
	run(t, binary, "window", "wait", "decoy")
	run(t, "swaymsg", "[app_id=pf-decoy] resize set width 440 px height 320 px, move position center")
	// Repaint after the terminal reflows on leaving fullscreen.
	f.send(2)
	time.Sleep(300 * time.Millisecond)
	covered, err := bundle.Capture(f.rect)
	if err != nil {
		t.Fatal(err)
	}
	center := func(img image.Image) uint32 {
		r, g, b, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()/2).RGBA()
		return (r>>8)<<16 | (g>>8)<<8 | (b >> 8)
	}
	if center(covered.Image) != 0xcc3366 {
		t.Fatalf("missing overlay: %06x", center(covered.Image))
	}
	isolated, err := bundle.CaptureWindowBackground(w)
	if err != nil {
		t.Fatal(err)
	}
	if center(isolated.Image) != 0x280263 || isolated.WindowID != w.ID().String() ||
		isolated.PixelBounds != isolated.Image.Bounds() || !isolated.ScreenRect.Empty() ||
		isolated.InputMapping != nil || isolated.RecordedProvenance != nil {
		t.Fatal("wrong isolated window pixels or provenance", isolated.WindowID, isolated.ScreenRect)
	}
	if _, err := isolated.RecordedScreenPoint(isolated.PixelBounds.Min); err == nil {
		t.Fatal("mapped window-local pixels to the desktop")
	}
	if active := strings.TrimSpace(run(t, binary, "window", "active")); active != "decoy" {
		t.Fatalf("foreground before script capture: %q", active)
	}
	script := filepath.Join(t.TempDir(), "background.pf")
	if err := os.WriteFile(script, []byte("window select title=scene\nscreenshot --background --out -\n"), 0600); err != nil {
		t.Fatal(err)
	}
	captured, err := png.Decode(strings.NewReader(run(t, binary, "run", script)))
	if err != nil {
		t.Fatal(err)
	}
	if captured.Bounds() != isolated.Image.Bounds() || center(captured) != 0x280263 {
		t.Fatalf("script captured %v with center %06x", captured.Bounds(), center(captured))
	}
	if active := strings.TrimSpace(run(t, binary, "window", "active")); active != "decoy" {
		t.Fatalf("foreground after script capture: %q", active)
	}
	template := filepath.Join(filepath.Dir(script), "scene-template.png")
	if _, err := bundle.CaptureWindowBackgroundTo(w, template); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(filepath.Dir(script), "saved-scene.png")
	lines := fmt.Sprintf("window select title=scene\nscreenshot --background --out %q\nfind image %q --image %q --confidence 1\n", saved, template, saved)
	if err := os.WriteFile(script, []byte(lines), 0600); err != nil {
		t.Fatal(err)
	}
	wantMatch := fmt.Sprintf("match x=0 y=0 width=%d height=%d confidence=1.000000 coordinates=image-pixels\n", captured.Bounds().Dx(), captured.Bounds().Dy())
	if match := run(t, binary, "run", script); match != wantMatch {
		t.Fatalf("script template match %q, want %q", match, wantMatch)
	}
	s, err = bundle.LatestWindow(w)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	frame, err = s.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 3; i <= 8; i++ {
		f.send(i)
		time.Sleep(125 * time.Millisecond)
	}
	latest, err := s.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if center(latest.Image) != 0x280863 || center(frame.Image) != 0x280263 {
		t.Fatalf("covered window or reused image %06x %06x", center(latest.Image), center(frame.Image))
	}
	v, err := capturebench.Marker(latest.Image)
	if err != nil || v != 8 || latest.Skipped == 0 || latest.Sequence-frame.Sequence != latest.Skipped+1 {
		t.Fatal("occluded", v, latest.Sequence, latest.Skipped, err)
	}
	f.send(9)
	time.Sleep(150 * time.Millisecond)
	run(t, "swaymsg", "[title=^scene$] kill")
	if _, err := s.Next(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("closed target", err)
	}
}

func hasCornerMarker(img image.Image) bool {
	for y := range 32 {
		for x := range 32 {
			r, g, b, _ := img.At(x, y).RGBA()
			if r>>8 == 255 && g>>8 == 10 && b>>8 == 10 {
				return true
			}
		}
	}
	return false
}
