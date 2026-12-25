//go:build linux && nativedesktop

package native_test

import (
	"context"
	"fmt"
	pf "github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/capturebench"
	"github.com/nskaggs/perfuncted/v2/internal/latest"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
	"golang.org/x/sys/unix"
	"image"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func captureRun(t *testing.T, desktop, mode, binary string) {
	for _, line := range strings.Split(run(t, "wayland-info"), "\n") {
		if strings.Contains(line, "capture") || strings.Contains(line, "screencopy") {
			t.Log(line)
		}
	}
	name := ""
	count := 1
	scale := 1.0
	if desktop == "sway" {
		name = "HEADLESS-1"
		if layout, action, ok := strings.Cut(mode, "-"); ok {
			mode = action
			switch layout {
			case "multi", "mixed":
				count = 2
				run(t, "swaymsg", "output", name, "position", "1024", "0")
				run(t, "swaymsg", "focus", "output", name)
			case "fractional":
			default:
				t.Fatal("unknown layout", layout)
			}
			if layout != "multi" {
				scale = 1.25
				run(t, "swaymsg", "output", name, "scale", "1.25")
			}
		}
	}
	pipe := filepath.Join(os.Getenv("HOME"), "scene")
	if err := unix.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	start(t, "foot", "--fullscreen", "--title=scene", "-e", "cat", pipe)
	run(t, binary, "window", "wait", "scene")
	send := func(i int) {
		if _, err := fmt.Fprintf(f, "\033[?25l\033[48;2;%d;%d;99m\033[2J", i/256+40, i%256); err != nil {
			t.Fatal(err)
		}
	}
	send(1)
	time.Sleep(600 * time.Millisecond)
	session, err := pf.Open(pf.Require(pf.CapabilityScreen, pf.CapabilityOutputs, pf.CapabilityWindows))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	outputs, err := session.Outputs().List()
	if err != nil || len(outputs) != count {
		t.Fatal(outputs, err)
	}
	t.Log(desktop, session.Capability(pf.CapabilityScreen).Backend, outputs, runtime.Version())
	selected, err := session.Windows().Find(window.Match{TitleContains: "scene"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = session.Screen().CaptureWindowBackground(selected)
	t.Log("isolated window probe", err)
	if desktop == "GNOME" {
		interfaces := run(t, "gdbus", "introspect", "--session", "--dest", "org.freedesktop.portal.Desktop", "--object-path", "/org/freedesktop/portal/desktop")
		t.Log("portal ScreenCast", strings.Contains(interfaces, "interface org.freedesktop.portal.ScreenCast"), "Screenshot", strings.Contains(interfaces, "interface org.freedesktop.portal.Screenshot"))
	}
	scene := fixture{session: session, send: send, scale: scale, target: selected}
	scene.markCorner = func() {
		if _, err := fmt.Fprint(f, "\033[1;1H\033[48;2;255;10;10m  "); err != nil {
			t.Fatal(err)
		}
	}
	for _, o := range outputs {
		if name == "" || o.Name == name {
			g := o.Geometry
			scene.name = o.Name
			scene.rect = image.Rect(g.X, g.Y, g.X+g.W, g.Y+g.H)
		}
	}
	if scene.rect.Empty() || count == 2 && scene.rect.Min != image.Pt(1024, 0) {
		t.Fatal("output missing", name)
	}
	modes := []string{"warm", "native", "watch"}
	if desktop == "GNOME" {
		modes = []string{"warm", "poll", "watch"}
	}
	switch mode {
	case "window":
		scene.windowStream(t, selected, binary)
	case "rotation":
		scene.rotations(t, t.Context())
	case "accept":
		scene.accept(t, binary)
	case "pairs":
		for i := range 5 {
			scene.measure(t, modes[i%2], 300)
			scene.measure(t, modes[1-i%2], 300)
		}
		scene.measure(t, "watch", 300)
	case "smoke":
		for _, m := range modes {
			scene.measure(t, m, 22)
		}
	default:
		scene.measure(t, mode, 300)
	}
}

type fixture struct {
	target     *pf.Window
	markCorner func()
	session    *pf.Session
	name       string
	send       func(int)
	rect       image.Rectangle
	scale      float64
}

const interval = (time.Second + 29) / 30

var raster = image.Rect(0, 0, 1024, 768)

func (f fixture) reader(t *testing.T, ctx context.Context, mode string) (func() (image.Image, error), func(), *uint64) {
	var skipped uint64
	bundle := f.session.Screen().WithContext(ctx)
	source := func(ctx context.Context) (screen.Capture, error) { return bundle.WithContext(ctx).Capture(f.rect) }
	check := func(c screen.Capture, err error) (image.Image, error) {
		if err != nil {
			return nil, err
		}
		m, ok := c.Provenance()
		if !ok || m.PixelBounds != raster || m.DesktopRect != f.rect || m.SourceScaleX != f.scale || m.SourceScaleY != f.scale || m.OutputID != "" && m.OutputID != f.name {
			return nil, fmt.Errorf("wrong mapping %+v", m)
		}
		return c.Image, nil
	}
	switch mode {
	case "watch":
		w, err := bundle.Watch(pf.ScreenWatchOptions{Region: f.rect, Poll: interval, IncludePixels: true})
		if err != nil {
			t.Fatal(err)
		}
		var r Reconstruction
		return func() (image.Image, error) {
			frame, ok := <-w.Frames()
			if !ok {
				return nil, w.Err()
			}
			return r.Apply(frame, f.rect)
		}, func() { _ = w.Close() }, &skipped
	case "toplevel", "reopen":
		return f.windowReader(t, ctx, mode == "reopen")
	case "warm":
		var next time.Time
		return func() (image.Image, error) {
			time.Sleep(time.Until(next))
			next = time.Now().Add(interval)
			return check(source(ctx))
		}, func() {}, &skipped
	case "native":
		t.Log("native backend=ext-image-copy")
		s, err := bundle.Latest(f.name)
		if err != nil {
			t.Fatal(err)
		}
		return func() (image.Image, error) {
				frame, err := s.Next(ctx)
				skipped += frame.Skipped
				return check(frame.Capture, err)
			}, func() {
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			}, &skipped
	case "poll":
		s := latest.Start(ctx, source, interval, nil)
		return func() (image.Image, error) {
			frame, err := s.Next(ctx)
			skipped += frame.Skipped
			return check(frame.Capture, err)
		}, s.Close, &skipped
	default:
		t.Fatal(mode)
		return nil, nil, nil
	}
}

func cpu() time.Duration {
	var r unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &r); err != nil {
		panic(err)
	}
	return time.Duration(r.Utime.Nano() + r.Stime.Nano())
}

func (f fixture) measure(t *testing.T, mode string, n int) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(n)*100*time.Millisecond+5*time.Second)
	defer cancel()
	f.send(0)
	time.Sleep(150 * time.Millisecond)
	start := time.Now()
	next, closeReader, skipped := f.reader(t, ctx, mode)
	setup := time.Since(start)
	defer func() {
		if closeReader != nil {
			closeReader()
		}
	}()
	readMarker := func() int {
		img, err := next()
		if err != nil {
			t.Fatal(mode, err)
		}
		v, err := capturebench.Marker(img)
		if err != nil {
			t.Fatal(mode, img.At(200, 200), err)
		}
		return v
	}
	if v := readMarker(); v != 0 {
		t.Fatal("initial marker", v)
	}
	first := time.Since(start) - setup
	times := make(chan time.Time, n)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	cpuStart := cpu()
	start = time.Now()
	go func() {
		for i := 1; i <= n; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Until(start.Add(time.Duration(i) * 100 * time.Millisecond))):
			}
			times <- time.Now()
			f.send(i)
		}
	}()
	var latencies []time.Duration
	last := 0
	for last < n {
		v := readMarker()
		received := time.Now()
		if v < last || v > n {
			t.Fatal("marker out of order", last, v)
		}
		if v == last {
			continue
		}
		var submit time.Time
		for last < v {
			select {
			case submit = <-times:
				last++
			default:
				t.Fatal("unsubmitted marker", v)
			}
		}
		latencies = append(latencies, received.Sub(submit))
	}
	elapsedCPU := cpu() - cpuStart
	runtime.ReadMemStats(&after)
	closeAt := time.Now()
	closeReader()
	closeReader = nil
	closed := time.Since(closeAt)
	d, err := capturebench.Summarize(latencies)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s %d/%d skips=%d cpu=%v p95_submit=%v allocations=%d bytes=%d heap=%d setup=%v first=%v close=%v", mode, len(latencies), n, *skipped, elapsedCPU, d.P95, after.Mallocs-before.Mallocs, after.TotalAlloc-before.TotalAlloc, after.HeapAlloc, setup, first, closed)
	if len(latencies)*100 < n*95 || closed > time.Second {
		t.Error("failed coverage or shutdown")
	}
}

// Reopening isolates the same toplevel in the same warm session. Screen
// crops would measure a different source and could include other clients.
func (f fixture) windowReader(t *testing.T, ctx context.Context, reopen bool) (func() (image.Image, error), func(), *uint64) {
	var skipped uint64
	var next time.Time
	bundle := f.session.Screen().WithContext(ctx)
	s, err := bundle.LatestWindow(f.target)
	if err != nil {
		t.Fatal(err)
	}
	closeStream := func() {
		if s != nil {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
			s = nil
		}
	}
	return func() (image.Image, error) {
		if reopen {
			time.Sleep(time.Until(next))
			next = time.Now().Add(interval)
			defer closeStream()
		}
		if s == nil {
			s, err = bundle.LatestWindow(f.target)
			if err != nil {
				return nil, err
			}
		}
		frame, readErr := s.Next(ctx)
		if readErr != nil {
			return nil, readErr
		}
		if frame.Window == nil || frame.Window.WindowID != f.target.ID().String() || frame.Window.SessionID != f.target.CachedInfo().SessionID || frame.Window.PixelBounds != raster || frame.Image.Bounds() != raster {
			return nil, fmt.Errorf("wrong window frame %+v", frame.Window)
		}
		skipped += frame.Skipped
		return frame.Image, nil
	}, closeStream, &skipped
}
