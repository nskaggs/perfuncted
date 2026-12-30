package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/screen"
	"golang.org/x/sys/unix"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestScreenWatchChanges(t *testing.T) {
	region := image.Rect(10, 20, 30, 40)
	bounds := image.Rect(5, 7, 25, 27)
	initial := image.NewRGBA(bounds)
	changed := image.NewRGBA(bounds)
	changed.Pix[0] = 1
	resized := image.NewRGBA(image.Rect(3, 9, 43, 49))
	scaled := image.NewRGBA(resized.Bounds())
	scaled.Pix[3*scaled.Stride+5*4] = 1
	format := image.NewNRGBA(resized.Bounds())
	overflow := image.NewNRGBA(resized.Bounds())
	for y := 0; y < 40; y++ {
		for x := 0; x < 40; x++ {
			if (x+y)%2 == 0 {
				overflow.Pix[y*overflow.Stride+x*4] = 1
			}
		}
	}
	cases := []struct {
		name   string
		frames []image.Image
		want   int
		fail   bool
	}{
		{"changes", []image.Image{initial, initial, changed, changed, resized, scaled, format, overflow}, 6, false},
		{"mapping", []image.Image{image.NewRGBA(image.Rect(0, 0, 20, 10))}, 0, true},
		{"layout", []image.Image{image.NewGray(bounds)}, 0, true},
		{"late-invalid", []image.Image{initial, image.NewGray(bounds)}, 1, true},
		{"malformed", []image.Image{&image.RGBA{Rect: bounds, Stride: 80}}, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			n := 0
			sc := &pftest.Screenshotter{GrabFunc: func(ctx context.Context, r image.Rectangle) (image.Image, error) {
				if r != region {
					t.Fatalf("capture region %v", r)
				}
				if n == len(tc.frames) {
					cancel()
					return nil, ctx.Err()
				}
				img := tc.frames[n]
				n++
				return img, nil
			}}
			out, stderr, code := captureRunIOContext(ctx, t, []string{"screen", "watch", "--changes", "--json", "--rect", "10,20,30,40", "--poll", "1ms"}, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { return pftest.New(sc, nil, nil, nil), nil }
			})
			if (code != 0) != tc.fail {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
			}
			dec := json.NewDecoder(strings.NewReader(out))
			for i := 0; i < tc.want; i++ {
				var f watchChangeFrame
				if err := dec.Decode(&f); err != nil {
					t.Fatal(err)
				}
				if f.FrameID != uint64(i+1) || f.Timestamp.IsZero() || f.ScreenRect != region {
					t.Fatalf("frame %+v", f)
				}
				wantVersion := uint64(1)
				if i >= 2 {
					wantVersion = 2
				}
				if f.GeometryVersion != wantVersion {
					t.Fatalf("geometry version: %+v", f)
				}
				if i == 1 {
					if f.FullFrame || f.BaseFrameID == nil || *f.BaseFrameID != 1 || len(f.DirtyRects) != 1 || f.DirtyRects[0] != image.Rect(10, 20, 11, 21) {
						t.Fatalf("delta %+v", f)
					}
				} else if i == 3 {
					if f.FullFrame || f.BaseFrameID == nil || *f.BaseFrameID != 3 || len(f.DirtyRects) != 1 || f.DirtyRects[0] != image.Rect(12, 21, 13, 22) {
						t.Fatalf("scaled delta %+v", f)
					}
				} else if !f.FullFrame || f.BaseFrameID != nil || len(f.DirtyRects) != 1 || f.DirtyRects[0] != region {
					t.Fatalf("full %+v", f)
				}
			}
			// Cobra may write usage on failure; successful streams must be pure NDJSON.
			if !tc.fail {
				var extra any
				if err := dec.Decode(&extra); err != io.EOF {
					t.Fatalf("extra output: %v %v", extra, err)
				}
			}
		})
	}
}

func TestScreenWatchLegacyHashCompatibility(t *testing.T) {
	for _, mode := range []string{"plain", "json"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			n := 0
			img := image.NewRGBA(image.Rect(0, 0, 2, 2))
			sc := &pftest.Screenshotter{GrabFunc: func(ctx context.Context, _ image.Rectangle) (image.Image, error) {
				n++
				if n == 3 {
					cancel()
					return nil, ctx.Err()
				}
				return img, nil
			}}
			args := []string{"screen", "watch", "--rect", "0,0,2,2", "--poll", "1ms"}
			if mode == "json" {
				args = append(args, "--json")
			}
			out, stderr, code := captureRunIOContext(ctx, t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { return pftest.New(sc, nil, nil, nil), nil }
			})
			if code != 0 {
				t.Fatalf("code=%d stderr=%s", code, stderr)
			}
			if mode == "plain" {
				if len(out) != len("00:00:00.000  0xecbb4b55  (initial)\n") || out[12:] != "  0xecbb4b55  (initial)\n" {
					t.Fatalf("legacy %q", out)
				}
			} else {
				var m map[string]any
				if err := json.Unmarshal([]byte(out), &m); err != nil || len(m) != 3 || m["event"] != "initial" || m["hash"] != "0xecbb4b55" || m["timestamp"] == nil {
					t.Fatalf("legacy %q: %v", out, err)
				}
			}
		})
	}
}

type watchTruncatingWriter struct {
	writes int
}

func (w *watchTruncatingWriter) Write(data []byte) (int, error) {
	w.writes++
	return len(data) - 1, nil
}

func TestScreenWatchStopsAfterIncompleteOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"hash text", nil},
		{"hash JSON", []string{"--json"}},
		{"geometry JSON", []string{"--json", "--changes"}},
		{"pixels JSON", []string{"--json", "--changes", "--include-pixels"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			samples := 0
			sc := &pftest.Screenshotter{GrabFunc: func(ctx context.Context, rect image.Rectangle) (image.Image, error) {
				samples++
				if samples > 1 {
					cancel()
					return nil, ctx.Err()
				}
				return image.NewRGBA(rect), nil
			}}
			cmd := screenCmd(func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(sc, nil, nil, nil), nil
			})
			out := &watchTruncatingWriter{}
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetOut(out)
			cmd.SetArgs(append([]string{"watch", "--rect", "0,0,2,2", "--poll", "1ms"}, tc.args...))
			err := cmd.ExecuteContext(ctx)
			if !errors.Is(err, io.ErrShortWrite) || samples != 1 || out.writes != 1 {
				t.Fatalf("watch returned err=%v after %d samples and %d writes", err, samples, out.writes)
			}
		})
	}
}

func TestScreenWatchChangesNegativePoll(t *testing.T) {
	opens := 0
	_, stderr, code := captureRunIOContext(context.Background(), t, []string{"screen", "watch", "--changes", "--json", "--poll=-1ms"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			opens++
			t.Fatal("opened session for negative poll")
			return nil, nil
		}
	})
	if code == 0 || opens != 0 || !strings.Contains(stderr, "non-negative") {
		t.Fatalf("code=%d opens=%d stderr=%q", code, opens, stderr)
	}
}

// Measures the real PNG/base64/JSON encoder for sparse crops of a synthetic
// full-HD capture. Unchanged frames are suppressed by the watch path.
func BenchmarkWatchPixelFrameFullHD(b *testing.B) {
	b.Run("Sparse", func(b *testing.B) {
		bounds := image.Rect(0, 0, 1920, 1080)
		img := image.NewRGBA(bounds)
		for i := 0; i < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(i/4), byte(i/7680), 64, 255
		}
		crops := []image.Image{
			img.SubImage(image.Rect(100, 100, 132, 132)),
			img.SubImage(image.Rect(160, 140, 192, 172)),
			img.SubImage(image.Rect(1800, 20, 1864, 36)),
		}
		frame := watchChangeFrame{ImageBounds: bounds, ScreenRect: bounds, GeometryVersion: 1}
		ctx := context.Background()
		var wire benchmarkWireCounter
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := writeWatchPixelCrops(ctx, &wire, frame, crops, watchPixelFrameLimit); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(wire)/float64(b.N), "wire-B/frame")
	})
}

type benchmarkWireCounter int64

func (c *benchmarkWireCounter) Write(p []byte) (int, error) {
	*c += benchmarkWireCounter(len(p))
	return len(p), nil
}

func TestScreenWatchPixelPayloads(t *testing.T) {
	bounds := image.Rect(5, 7, 9, 11)
	region := image.Rect(10, 20, 12, 22)
	a := image.NewNRGBA(bounds)
	b := image.NewNRGBA(bounds)
	for y := 7; y < 11; y++ {
		for x := 5; x < 9; x++ {
			c := color.NRGBA{uint8(x), uint8(y), 42, 255}
			a.SetNRGBA(x, y, c)
			b.SetNRGBA(x, y, c)
		}
	}
	b.SetNRGBA(6, 8, color.NRGBA{100, 20, 30, 255})
	b.SetNRGBA(8, 10, color.NRGBA{80, 90, 10, 255})
	for _, opt := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		var out bytes.Buffer
		n := 0
		err := watchScreenChanges(ctx, &out, region, time.Nanosecond, func(context.Context, image.Rectangle) (screen.Capture, error) {
			n++
			if n == 3 {
				cancel()
				return screen.Capture{}, ctx.Err()
			}
			img := a
			if n == 2 {
				img = b
			}
			return screen.Capture{Image: img, ScreenRect: region}, nil
		}, opt)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if !opt && strings.Contains(out.String(), "\"pixels\"") {
			t.Fatal("metadata disclosed pixels")
		}
		dec := json.NewDecoder(&out)
		for i, src := range []*image.NRGBA{a, b} {
			var f watchChangeFrame
			if err := dec.Decode(&f); err != nil {
				t.Fatal(err)
			}
			if !opt {
				continue
			}
			want := []image.Rectangle{bounds}
			if i == 1 {
				want = []image.Rectangle{image.Rect(6, 8, 7, 9), image.Rect(8, 10, 9, 11)}
			}
			if len(f.Pixels) != len(want) {
				t.Fatalf("payload count %d", len(f.Pixels))
			}
			for j, p := range f.Pixels {
				r := want[j]
				if p.Encoding != "png+base64" || p.ImageBounds != r || p.Width != r.Dx() || p.Height != r.Dy() || p.PixelScale != 2 || p.GeometryVersion != f.GeometryVersion {
					t.Fatalf("provenance %+v", p)
				}
				img, err := png.Decode(bytes.NewReader(p.Data))
				if err != nil {
					t.Fatal(err)
				}
				if img.Bounds().Size() != r.Size() {
					t.Fatal("crop dimensions")
				}
				for y := 0; y < r.Dy(); y++ {
					for x := 0; x < r.Dx(); x++ {
						if color.NRGBAModel.Convert(img.At(x, y)) != src.NRGBAAt(r.Min.X+x, r.Min.Y+y) {
							t.Fatal("wrong crop pixel")
						}
					}
				}
			}
		}
	}
}

func TestScreenWatchPixelLimit(t *testing.T) {
	r := image.Rect(0, 0, 8, 8)
	crops := []image.Image{image.NewNRGBA(r)}
	f := watchChangeFrame{ImageBounds: r, ScreenRect: r, GeometryVersion: 1}
	for _, limit := range []int{32, 200} {
		var out bytes.Buffer
		if err := writeWatchPixelCrops(context.Background(), &out, f, crops, limit); err == nil || out.Len() != 0 {
			t.Fatalf("limit=%d err=%v bytes=%d", limit, err, out.Len())
		}
	}
}

func TestScreenWatchPixelOptions(t *testing.T) {
	for _, extra := range [][]string{nil, {"--changes"}, {"--json"}} {
		args := append([]string{"screen", "watch", "--include-pixels"}, extra...)
		_, stderr, code := captureRunIOContext(context.Background(), t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) { t.Fatal("opened session"); return nil, nil }
		})
		if code == 0 || !strings.Contains(stderr, "--include-pixels requires") {
			t.Fatalf("code=%d stderr=%s", code, stderr)
		}
	}
}

func TestScreenWatchFullCoverageResync(t *testing.T) {
	bounds := image.Rect(5, 7, 9, 11)
	region := image.Rect(10, 20, 12, 22)
	a := image.NewNRGBA(bounds)
	b := image.NewNRGBA(bounds)
	c := image.NewNRGBA(bounds)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			a.SetNRGBA(x, y, color.NRGBA{A: 255})
			b.SetNRGBA(x, y, color.NRGBA{R: 100, A: 255})
			c.SetNRGBA(x, y, color.NRGBA{R: 100, A: 255})
		}
	}
	c.SetNRGBA(6, 8, color.NRGBA{R: 200, A: 255})
	for _, mode := range []struct {
		name   string
		pixels bool
	}{{"metadata", false}, {"pixels", true}} {
		t.Run(mode.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var out bytes.Buffer
			frames := []*image.NRGBA{a, b, b, c}
			n := 0
			err := watchScreenChanges(ctx, &out, region, time.Nanosecond, func(context.Context, image.Rectangle) (screen.Capture, error) {
				if n == len(frames) {
					cancel()
					return screen.Capture{}, ctx.Err()
				}
				img := frames[n]
				n++
				return screen.Capture{Image: img, ScreenRect: region}, nil
			}, mode.pixels)
			if err != nil {
				t.Fatal(err)
			}
			if !mode.pixels && strings.Contains(out.String(), "\"pixels\"") {
				t.Fatal("metadata disclosed pixels")
			}
			dec := json.NewDecoder(&out)
			for i, src := range []*image.NRGBA{a, b, c} {
				var f watchChangeFrame
				if err := dec.Decode(&f); err != nil {
					t.Fatal(err)
				}
				if f.FrameID != uint64(i+1) || f.GeometryVersion != 1 || f.ScreenRect != region || f.ImageBounds != bounds {
					t.Fatalf("provenance %+v", f)
				}
				crop, dirty := bounds, region
				if i < 2 {
					if !f.FullFrame || f.BaseFrameID != nil {
						t.Fatalf("expected resync %+v", f)
					}
				} else {
					if f.FullFrame || f.BaseFrameID == nil || *f.BaseFrameID != 2 {
						t.Fatalf("expected delta from new base %+v", f)
					}
					crop = image.Rect(6, 8, 7, 9)
					dirty = image.Rect(10, 20, 11, 21)
				}
				if len(f.DirtyRects) != 1 || f.DirtyRects[0] != dirty {
					t.Fatalf("dirty rectangles %+v", f)
				}
				if !mode.pixels {
					continue
				}
				if len(f.Pixels) != 1 {
					t.Fatalf("payload count %d", len(f.Pixels))
				}
				p := f.Pixels[0]
				if p.ImageBounds != crop || p.Width != crop.Dx() || p.Height != crop.Dy() || p.GeometryVersion != 1 {
					t.Fatalf("payload provenance %+v", p)
				}
				img, err := png.Decode(bytes.NewReader(p.Data))
				if err != nil {
					t.Fatal(err)
				}
				if img.Bounds().Size() != crop.Size() {
					t.Fatal("payload size")
				}
				for y := 0; y < crop.Dy(); y++ {
					for x := 0; x < crop.Dx(); x++ {
						if color.NRGBAModel.Convert(img.At(x, y)) != src.NRGBAAt(crop.Min.X+x, crop.Min.Y+y) {
							t.Fatal("wrong payload pixel")
						}
					}
				}
			}
			if dec.More() {
				t.Fatal("unexpected extra frame")
			}
		})
	}
}

type cancelingWatchWriter struct {
	cancel context.CancelFunc
	err    error
}

func (w cancelingWatchWriter) Write([]byte) (int, error) {
	w.cancel()
	return 0, errors.Join(context.Canceled, w.err)
}

func TestScreenWatchReportsOutputFailureAlongsideCancellation(t *testing.T) {
	for _, includePixels := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		region := image.Rect(0, 0, 2, 2)
		outputErr := errors.New("output unavailable")
		err := watchScreenChanges(ctx, cancelingWatchWriter{cancel: cancel, err: outputErr}, region, time.Millisecond, func(context.Context, image.Rectangle) (screen.Capture, error) {
			return screen.Capture{Image: image.NewRGBA(region), ScreenRect: region}, nil
		}, includePixels)
		cancel()
		if !errors.Is(err, outputErr) {
			t.Fatalf("include pixels %v: watch returned %v, want output error", includePixels, err)
		}
	}
}

func TestScreenWatchNegativeTimingRejectedInBothModes(t *testing.T) {
	for _, mode := range [][]string{nil, {"--changes", "--json"}} {
		for _, flag := range []string{"--poll=-1ms", "--duration=-1ms"} {
			args := append(append([]string{"screen", "watch"}, mode...), flag)
			opened := 0
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, errors.New("unexpected session open")
				}
			})
			if code == 0 || opened != 0 || out != "" || !strings.Contains(stderr, "non-negative") {
				t.Fatalf("%v: code=%d opened=%d stdout=%q stderr=%q", args, code, opened, out, stderr)
			}
		}
	}
}

func TestScreenWatchPixelsReportVerifiedSourceScale(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 8, 5))
	frame := watchChangeFrame{
		ScreenRect: image.Rect(-5, -3, 0, 0), ImageBounds: img.Bounds(),
		Provenance: &screen.CaptureProvenance{SourcePixels: img.Bounds(), SourceScaleX: 1.5, SourceScaleY: 1.5},
	}
	data, _, err := encodeWatchPixelCrops(t.Context(), frame, []image.Image{img}, 1<<20, false)
	if err != nil {
		t.Fatal(err)
	}
	var result watchChangeFrame
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Pixels) != 1 || result.Pixels[0].PixelScale != 1.5 {
		t.Fatalf("pixel payload reported dimensions as the source scale: %+v", result.Pixels)
	}
}

func TestScreenWatchPixelsReportPublishedScaleForNormalizedGnomeFrame(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	frame := watchChangeFrame{
		ScreenRect: image.Rect(3, 7, 5, 9), ImageBounds: img.Bounds(),
		Provenance: &screen.CaptureProvenance{
			SourcePixels: image.Rect(0, 0, 4, 4), SourceScaleX: 2, SourceScaleY: 2,
		},
	}
	data, _, err := encodeWatchPixelCrops(t.Context(), frame, []image.Image{img}, 1<<20, false)
	if err != nil {
		t.Fatal(err)
	}
	var result watchChangeFrame
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Pixels) != 1 || result.Pixels[0].PixelScale != 1 ||
		result.Provenance == nil || result.Provenance.SourceScaleX != 2 {
		t.Fatalf("logical pixel payload did not preserve both scales: %+v", result)
	}
}

func TestIdleStreamLosesReader(t *testing.T) {
	for _, mode := range []string{"latest", "screen", "window"} {
		t.Run(mode, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			// Simulate a reader leaving while the chooser or backend is
			// still opening. No output can be written to detect the loss.
			open := func(ctx context.Context) (*perfuncted.Session, error) {
				if err := r.Close(); err != nil {
					t.Fatal(err)
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			cmd := screenCmd(open)
			args := []string{"watch"}
			switch mode {
			case "latest":
				cmd = latestCmd(nil, nil, open)
				args = []string{"--portal", "window"}
			case "screen":
				args = []string{"watch", "--duration", "5s"}
			case "window":
				cmd = windowCmd(open, nil)
			}
			cmd.SetOut(w)
			cmd.SetArgs(args)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := cmd.ExecuteContext(ctx); !errors.Is(err, unix.EPIPE) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				t.Fatalf("reader lost: command error %v, parent error %v", err, ctx.Err())
			}
		})
	}
}

func TestCommandCancellationInterruptsFullPipe(t *testing.T) {
	for _, mode := range []string{"hash", "changes", "window", "latest", "get", "selection", "events", "script", "pixels", "points"} {
		t.Run(mode, func(t *testing.T) {
			open := func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{Width: 2, Height: 2}, nil, &pftest.Manager{}, nil), nil
			}
			cmd := screenCmd(open)
			args := []string{"watch", "--json"}
			if mode == "get" || mode == "selection" {
				cmd = clipboardCmd(func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(nil, nil, nil, &cliPrimaryClipboard{Clipboard: pftest.Clipboard{Text: "regular"}, primary: "primary"}), nil
				})
				args = []string{mode}
			} else if mode == "pixels" {
				args = []string{"pixels", "--all"}
			} else if mode == "points" {
				args = []string{"pixels", "--points", "0,0", "--json"}
			} else if mode == "script" {
				cmd = runCmd(open, nil)
				cmd.SetIn(strings.NewReader("info\n"))
				args = []string{"-"}
			} else if mode == "events" {
				cmd = accessibilityCmd(openCLIWithEvents(nil), nil)
				args = []string{"events"}
			} else if mode == "latest" {
				cmd = latestCmd(func(ctx context.Context) (*perfuncted.Session, error) { <-ctx.Done(); return nil, ctx.Err() }, nil, nil)
				args = []string{"--name", "owned"}
			} else if mode == "window" {
				cmd = windowCmd(open, nil)
			} else {
				args = append(args, "--rect", "0,0,2,2")
			}
			if mode == "changes" {
				args = append(args, "--changes", "--include-pixels")
			}
			cmd.SetArgs(args)
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			checkFullPipeCancellation(t, func(ctx context.Context, out io.Writer) error {
				cmd.SetOut(out)
				return cmd.ExecuteContext(ctx)
			})
		})
	}
}

func TestScreenWatchDurationDuringFirstPipeWrite(t *testing.T) {
	for _, flags := range [][]string{nil, {"--changes"}, {"--changes", "--include-pixels"}} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			_, out, _ := fullOutputPipe(t)
			args := append([]string{"screen", "watch", "--rect", "0,0,2,2", "--json", "--duration", "200ms"}, flags...)
			err := runScreenCommandWithCapture(t, &pftest.Screenshotter{Width: 2, Height: 2}, out, args...)
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, os.ErrDeadlineExceeded) ||
				!strings.Contains(err.Error(), "did not deliver an initial sample") {
				t.Fatalf("first write to full pipe returned %v", err)
			}
		})
	}
}

func TestWatchOutputSetsStreamCauseBeforeWakingPipe(t *testing.T) {
	reader, output, _ := fullOutputPipe(t)
	parent, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var samples watchSampleWriter
	stream, closeOutput, err := openWatchOutput(parent, output, &samples)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOutput(&err)
	started := make(chan struct{})
	type writeResult struct{ err, cause error }
	result := make(chan writeResult, 1)
	go func() {
		close(started)
		_, writeErr := samples.Write([]byte("first record\n"))
		result <- writeResult{err: writeErr, cause: context.Cause(stream)}
	}()
	<-started
	cancel(errScreenWatchDuration)
	select {
	case got := <-result:
		if !errors.Is(got.err, os.ErrDeadlineExceeded) || !errors.Is(got.cause, errScreenWatchDuration) {
			t.Fatalf("write returned %v with stream cause %v", got.err, got.cause)
		}
	case <-time.After(3 * time.Second):
		_ = reader.Close()
		t.Fatal("duration did not interrupt blocked output", (<-result).err)
	}
}

func fullOutputPipe(t *testing.T) (*os.File, *os.File, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	size, err := unix.FcntlInt(r.Fd(), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	return r, w, size
}

func checkFullPipeCancellation(t *testing.T, run func(context.Context, io.Writer) error) {
	t.Helper()
	r, w, size := fullOutputPipe(t)
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- run(ctx, w) }()
	select {
	case err := <-result:
		if !errors.Is(err, os.ErrDeadlineExceeded) || ctx.Err() == nil {
			t.Fatalf("blocked output: %v", err)
		}
	case <-time.After(3 * time.Second):
		_ = r.Close()
		t.Fatal("cancellation did not interrupt blocked output", <-result)
	}
	if _, err := io.CopyN(io.Discard, r, int64(size)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal("caller pipe changed", err)
	}
}

func TestOutputPipePreservesCallerFlags(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	raw, err := w.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	flags := func() int {
		var f int
		var ferr error
		if err := raw.Control(func(fd uintptr) { f, ferr = unix.FcntlInt(fd, unix.F_GETFL, 0) }); err != nil || ferr != nil {
			t.Fatal(err, ferr)
		}
		return f
	}
	before := flags()
	pipe, err := openOutputPipe(w)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	if after := flags(); before != after {
		t.Fatalf("caller flags changed from %#x to %#x", before, after)
	}
}

func TestOutputPipePreservesPacketBoundaries(t *testing.T) {
	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_DIRECT|unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	r, w := os.NewFile(uintptr(fds[0]), "reader"), os.NewFile(uintptr(fds[1]), "writer")
	defer r.Close()
	defer w.Close()
	pipe, err := openOutputPipe(w)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	for _, s := range []string{"one", "two"} {
		if _, err := pipe.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	var data [6]byte
	if n, err := r.Read(data[:]); err != nil || string(data[:n]) != "one" {
		t.Fatalf("first packet %q, %v", data[:n], err)
	}
}

func TestReopenPipeAccess(t *testing.T) {
	path := t.TempDir() + "/fifo"
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	rw, err := os.OpenFile(path, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	handle, err := os.OpenFile(path, unix.O_PATH, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	for _, mode := range []int{unix.O_RDONLY, unix.O_WRONLY} {
		if f, err := reopenPipe(handle, mode); !errors.Is(err, unix.EBADF) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("path-only handle reopened for mode %d: %v", mode, err)
		}
		f, err := reopenPipe(rw, mode)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
