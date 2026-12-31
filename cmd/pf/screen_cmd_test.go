package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/spf13/cobra"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestWindowScreenshotMetadataUsesPNGCoordinates(t *testing.T) {
	bounds := image.Rect(-7, 11, -1, 15)
	desktop := image.Rect(-4, 5, -1, 7)
	img := image.NewRGBA(bounds)
	p := screen.CaptureProvenance{DesktopRect: desktop, PixelBounds: bounds, SourceFrame: bounds, SourcePixels: bounds}
	metadata := windowPNGMetadata(screen.WindowCapture{ScreenRect: desktop, PixelBounds: bounds, RecordedProvenance: &p})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	decoded, err := png.Decode(&encoded)
	if err != nil {
		t.Fatal(err)
	}
	if metadata.PixelBounds != decoded.Bounds() || metadata.RecordedProvenance.PixelBounds != decoded.Bounds() ||
		metadata.ScreenRect != desktop || metadata.RecordedProvenance.DesktopRect != desktop ||
		metadata.RecordedProvenance.SourceFrame != bounds || metadata.RecordedProvenance.SourcePixels != bounds || p.PixelBounds != bounds {
		t.Fatalf("PNG bounds %v, metadata %+v, source %+v", decoded.Bounds(), metadata, p)
	}
}

type screenCommandFailureWriter struct {
	bytes.Buffer
	failAt  int
	failure error
	writes  int
}

func (w *screenCommandFailureWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failAt {
		return 0, w.failure
	}
	return w.Buffer.Write(p)
}

func runScreenCommandWithCapture(t *testing.T, capture *pftest.Screenshotter, out io.Writer, args ...string) error {
	t.Helper()
	cmd := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(capture, nil, nil, nil), nil
	})
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetOut(out)
	cmd.SetArgs(args)
	return cmd.ExecuteContext(context.Background())
}

func TestScreenCommandsPreserveCaptureAndEncodingFailures(t *testing.T) {
	failure := errors.New("synthetic screenshot source failure")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"stdout grab", []string{"screenshot", "--out", "-"}},
		{"file grab", []string{"screenshot", "--out", t.TempDir() + "/capture.png"}},
		{"wait for predicate", []string{"wait", "predicate", "non-zero"}},
		{"wait for settle", []string{"wait", "settle"}},
		{"multiple pixels", []string{"screen", "pixels", "--points", "0,0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runScreenCommandWithCapture(t, &pftest.Screenshotter{Err: failure}, io.Discard, tc.args...)
			if !errors.Is(err, failure) {
				t.Fatalf("screen command error = %v, want source failure", err)
			}
		})
	}
}

func TestGetAllPixelsConvertsPNGPixelFormats(t *testing.T) {
	rect := image.Rect(-3, 4, -1, 6)
	for _, tc := range []struct {
		name  string
		frame image.Image
		want  []byte
	}{
		{"gray", &image.Gray{Rect: rect, Stride: 3, Pix: []byte{10, 20, 99, 30, 40}},
			[]byte{10, 10, 10, 255, 20, 20, 20, 255, 30, 30, 30, 255, 40, 40, 40, 255}},
		{"straight alpha", &image.NRGBA{Rect: rect, Stride: 8, Pix: []byte{
			255, 0, 0, 128, 255, 255, 255, 0, 1, 2, 3, 255, 0, 255, 0, 64,
		}}, []byte{128, 0, 0, 128, 0, 0, 0, 0, 1, 2, 3, 255, 0, 64, 0, 64}},
		{"indexed", &image.Paletted{Rect: rect, Stride: 3, Pix: []byte{1, 0, 99, 0, 1},
			Palette: color.Palette{color.Black, color.White}},
			[]byte{255, 255, 255, 255, 0, 0, 0, 255, 0, 0, 0, 255, 255, 255, 255, 255}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rawScreenshotCommand(t, tc.frame)
			if err != nil || !bytes.Equal(got, tc.want) {
				t.Fatalf("pixels = %x, error = %v, want %x", got, err, tc.want)
			}
		})
	}
}

func TestGetAllPixelsConvertsAcrossChunks(t *testing.T) {
	frame := image.NewGray(image.Rect(7, -2, 20007, 0))
	want := make([]byte, 0, len(frame.Pix)*4)
	for i := range frame.Pix {
		v := byte(i % 251)
		frame.Pix[i] = v
		want = append(want, v, v, v, 255)
	}
	got, err := rawScreenshotCommand(t, frame)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("converted %d of %d expected bytes, error = %v", len(got), len(want), err)
	}
}

func TestGetMultiplePixelsPreservesPlainAndJSONWriterFailures(t *testing.T) {
	failure := errors.New("synthetic output consumer failure")
	for _, tc := range []struct {
		name   string
		format string
	}{
		{"plain", "plain"},
		{"json", "json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &screenCommandFailureWriter{failAt: 1, failure: failure}
			err := runScreenCommandWithCapture(
				t,
				&pftest.Screenshotter{Width: 1, Height: 1},
				out,
				withTestJSON([]string{"screen", "pixels", "--points", "0,0"}, tc.format)...,
			)
			if !errors.Is(err, failure) || out.writes != 1 {
				t.Fatalf("screen output error=%v writes=%d, want one propagated write failure", err, out.writes)
			}
		})
	}
}

func TestScreenWatchPropagatesBackendAndOutputFailures(t *testing.T) {
	failure := errors.New("synthetic screen watch failure")
	t.Run("backend", func(t *testing.T) {
		err := runScreenCommandWithCapture(
			t,
			&pftest.Screenshotter{Err: failure},
			io.Discard,
			"screen", "watch", "--poll", "1ms", "--duration", "1s",
		)
		if !errors.Is(err, failure) {
			t.Fatalf("screen watch error = %v, want backend failure", err)
		}
	})

	for _, tc := range []struct {
		name   string
		format string
		failAt int
	}{
		{"initial plain result", "plain", 1},
		{"initial JSON result", "json", 1},
		{"changed plain result", "plain", 2},
		{"changed JSON result", "json", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &screenCommandFailureWriter{failAt: tc.failAt, failure: failure}
			frames := []image.Image{
				solidScreenCommandFrame(color.RGBA{A: 255}),
				solidScreenCommandFrame(color.RGBA{R: 255, A: 255}),
			}
			err := runScreenCommandWithCapture(
				t,
				&pftest.Screenshotter{Frames: frames},
				out,
				withTestJSON([]string{"screen", "watch", "--poll", "1ms", "--duration", "1s"}, tc.format)...,
			)
			if !errors.Is(err, failure) || out.writes != tc.failAt {
				t.Fatalf("screen watch output error=%v writes=%d, want failure at write %d", err, out.writes, tc.failAt)
			}
		})
	}
}

func solidScreenCommandFrame(c color.RGBA) image.Image {
	frame := image.NewRGBA(image.Rect(0, 0, 1, 1))
	frame.SetRGBA(0, 0, c)
	return frame
}

// A compositor may return an image that fails PNG encoding after capture.
// Output path publication must be all-or-nothing: failure must not truncate
// an existing file or leave a partial PNG at the requested destination.
func TestPNGGrabRegionKeepsExistingFileWhenEncodingFails(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "existing.png")
	if err := os.WriteFile(target, []byte("retain original private screenshot"), 0600); err != nil {
		t.Fatal(err)
	}
	sc := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
		return image.NewRGBA(image.Rectangle{}), nil
	}}
	cmd := screenTestRoot(func(context.Context) (*perfuncted.Session, error) { return pftest.New(sc, nil, nil, nil), nil })
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"screenshot", "--rect", "0,0,2,2", "--out", target})
	var out, errout bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errout)
	err := cmd.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("invalid PNG capture was reported as success")
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil || string(data) != "retain original private screenshot" {
		t.Fatalf("failed PNG encoding truncated existing target: %v data=%q", readErr, data)
	}
	if strings.Contains(errout.String(), target) {
		t.Fatalf("failed PNG encoding published success destination: %q", errout.String())
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".perfuncted-png-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("failed PNG encoding leaked temp files: %v %v", matches, err)
	}
}

func TestPNGGrabRegionPublishesCompleteImageAfterSuccessfulEncoding(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "capture.png")
	frame := image.NewRGBA(image.Rect(0, 0, 2, 2))
	frame.SetRGBA(1, 1, color.RGBA{R: 17, G: 28, B: 39, A: 255})
	calls := 0
	sc := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) { calls++; return frame, nil }}
	cmd := screenTestRoot(func(context.Context) (*perfuncted.Session, error) { return pftest.New(sc, nil, nil, nil), nil })
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"screenshot", "--rect", "0,0,2,2", "--out", target})
	var output, diagnostics bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&diagnostics)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("file publication captured %d times", calls)
	}
	if strings.TrimSpace(output.String()) != target || diagnostics.Len() != 0 {
		t.Fatalf("wrong CLI publication receipt: stdout=%q stderr=%q", output.String(), diagnostics.String())
	}
	f, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	decoded, err := png.Decode(f)
	if err != nil {
		t.Fatalf("published invalid PNG: %v", err)
	}
	got := color.RGBAModel.Convert(decoded.At(1, 1)).(color.RGBA) //nolint:errcheck // Color models and synthetic fixture builders guarantee this concrete type.
	if got != (color.RGBA{R: 17, G: 28, B: 39, A: 255}) {
		t.Fatalf("published image pixel changed: %+v", got)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".perfuncted-png-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary capture remained: %v %v", matches, err)
	}
}

// Reject malformed capture buffers before PNG encoding. Encoding untrusted
// image.RGBA can read outside Pix, or emit PNG headers before discovering an
// unusable capture; neither a crash nor a partial image is a valid response.
func TestPNGScreenCaptureRejectsTruncatedProviderBufferBeforeOutput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame image.Image
	}{
		{"RGBA short last row", &image.RGBA{Rect: image.Rect(0, 0, 2, 2), Stride: 8, Pix: make([]byte, 11)}},
		{"RGBA overlapping rows", &image.RGBA{Rect: image.Rect(0, 0, 2, 2), Stride: 4, Pix: make([]byte, 12)}},
		{"NRGBA short last row", &image.NRGBA{Rect: image.Rect(0, 0, 2, 2), Stride: 8, Pix: make([]byte, 11)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) { return tc.frame, nil }}
			cmd := screenTestRoot(func(context.Context) (*perfuncted.Session, error) { return pftest.New(sc, nil, nil, nil), nil })
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"screenshot", "--rect", "0,0,2,2", "--out", "-"})
			err := cmd.ExecuteContext(context.Background())
			if err == nil || !strings.Contains(err.Error(), "invalid") {
				t.Fatalf("malformed PNG source accepted: %v", err)
			}
			if out.Len() != 0 {
				t.Fatalf("invalid capture emitted %d PNG bytes before validation", out.Len())
			}
		})
	}
}

// The screen-settle poller reuses one timer across captures. A previously
// expired timer must not wake the next polling interval immediately, and a
// stopped timer must remain reusable without a stale notification.
func TestScreenPollTimerStopDrainAllowsSafeReuse(t *testing.T) {
	const poll = 15 * time.Millisecond
	for _, scenario := range []string{"active", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			timer := time.NewTimer(time.Hour)
			defer timer.Stop()
			if scenario == "expired" {
				if !timer.Stop() {
					t.Fatal("fresh long timer already expired")
				}
				timer.Reset(time.Nanosecond)
				select {
				case <-timer.C:
				case <-time.After(time.Second):
					t.Fatal("expired timer notification missing")
				}
			}
			stopAndDrainTimer(timer)
			for attempt := 0; attempt < 4; attempt++ {
				started := time.Now()
				timer.Reset(poll)
				select {
				case <-timer.C:
					if elapsed := time.Since(started); elapsed < poll/2 {
						t.Fatalf("stale timer wakeup after %s (expected interval %s)", elapsed, poll)
					}
				case <-time.After(time.Second):
					t.Fatal("reused screen polling timer never fired")
				}
				stopAndDrainTimer(timer)
			}
		})
	}
}

func TestScreenHashSavedPNG(t *testing.T) {
	frame := image.NewNRGBA(image.Rect(0, 0, 4, 2))
	frame.SetNRGBA(2, 1, color.NRGBA{R: 204, G: 90, B: 30, A: 128})
	frame.SetNRGBA(3, 1, color.NRGBA{G: 255, A: 255})
	path := writeTemplatePNG(t, frame)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want image.Image
	}{
		{"file", []string{"--image", path}, frame},
		{"stdin crop", []string{"--image", "-", "--rect", "2,1,4,2"}, frame.SubImage(image.Rect(2, 1, 4, 2))},
		{"outside image", []string{"--image", path, "--rect", "0,0,5,2"}, nil},
		{"window selector", []string{"--image", path, "--active"}, nil},
		{"missing path", []string{"--image="}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := screenCmd(func(context.Context) (*perfuncted.Session, error) {
				t.Fatal("hashing a PNG opened a desktop session")
				return nil, nil
			})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs(append([]string{"hash"}, tc.args...))
			cmd.SetIn(bytes.NewReader(data))
			var out bytes.Buffer
			cmd.SetOut(&out)
			err := cmd.ExecuteContext(t.Context())
			if tc.want == nil {
				if err == nil || out.Len() != 0 {
					t.Fatalf("invalid hash request: output %q, error %v", out.String(), err)
				}
				return
			}
			want := fmt.Sprintf("0x%08x\n", find.PixelHash(tc.want, nil))
			if err != nil || out.String() != want {
				t.Fatalf("output %q, error %v, want %q", out.String(), err, want)
			}
		})
	}
}

// A malformed local flag must never trigger desktop authorization, including
// a portal consent prompt or a compositor-backed capture session.
func TestScreenInvalidLocalArgumentsNeverOpenDesktopSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"grab rectangle", []string{"screenshot", "--rect", "malformed"}},
		{"empty output", []string{"screenshot", "--out", ""}},
		{"empty repeated output", []string{"screenshot", "--out", "crop.png", "--out="}},
		{"empty metadata before replacement", []string{"screenshot", "--metadata=", "--metadata=info.json"}},
		{"out consumes active", []string{"screenshot", "--out", "--active"}},
		{"repeated out consumes active", []string{"screenshot", "--out", "--active=true", "--out", "second.png"}},
		{"out consumes region", []string{"screenshot", "--out", "--rect=1,2,6,7"}},
		{"metadata consumes background", []string{"screenshot", "--active", "--metadata", "--background", "--out", "capture.png"}},
		{"out consumes help", []string{"screenshot", "--out", "--help"}},
		{"out consumes short help", []string{"screenshot", "--out", "-h"}},
		{"latest png consumes active", []string{"screen", "latest", "--name", "display", "--once", "--png", "--active"}},
		{"latest repeated png consumes selector", []string{"screen", "latest", "--name", "display", "--once", "--png", "--active=true", "--png", "second.png"}},
		{"latest png consumes help", []string{"screen", "latest", "--portal", "window", "--once", "--png", "--help"}},
		{"hash rectangle", []string{"screen", "hash", "--rect", "malformed"}},
		{"grab region rectangle", []string{"screenshot", "--rect", "malformed"}},
		{"watch rectangle", []string{"screen", "watch", "--rect", "malformed"}},
		{"watch poll", []string{"screen", "watch", "--poll", "not-a-duration"}},
		{"overflowing width", []string{"screenshot", "--rect", fmt.Sprintf("%d,0,%d,1", math.MinInt, math.MaxInt)}},
		{"overflowing height", []string{"screenshot", "--rect", fmt.Sprintf("0,%d,1,%d", math.MinInt, math.MaxInt)}},
		{"negative watch duration", []string{"screen", "watch", "--duration=-1s"}},
		{"watch duration", []string{"screen", "watch", "--duration", "not-a-duration"}},
		{"wait predicate rectangle", []string{"wait", "predicate", "non-zero", "--rect", "malformed"}},
		{"wait predicate name", []string{"wait", "predicate", "unknown-predicate"}},
		{"wait predicate poll", []string{"wait", "predicate", "non-zero", "--poll", "not-a-duration"}},
		{"wait predicate timeout", []string{"wait", "predicate", "non-zero", "--timeout", "not-a-duration"}},
		{"wait settle rectangle", []string{"wait", "settle", "--rect", "malformed"}},
		{"wait settle samples", []string{"wait", "settle", "--stable", "invalid"}},
		{"wait settle poll", []string{"wait", "settle", "--poll", "not-a-duration"}},
		{"wait settle timeout", []string{"wait", "settle", "--timeout", "not-a-duration"}},
		{"multiple pixels empty", []string{"screen", "pixels", "--points", ""}},
		{"multiple pixels format", []string{"screen", "pixels", "--points", "1,2", "--output", "unknown"}},
		{"multiple pixels coordinates", []string{"screen", "pixels", "--points", "one,two"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			cmd := newRootCmd(func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return nil, errors.New("unexpected screen authorization")
				}
			})
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs(tc.args)
			err := cmd.ExecuteContext(context.Background())
			if err == nil {
				t.Fatal("invalid input was accepted")
			}
			if opens != 0 {
				t.Fatalf("invalid screen flags opened %d desktop sessions: %v", opens, err)
			}
			if out.Len() != 0 {
				t.Fatalf("invalid invocation published data: %q", out.String())
			}
		})
	}
}

func TestRawScreenshotRejectsInvalidPaletteBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name    string
		palette color.Palette
	}{
		{"missing index", color.Palette{color.Black}},
		{"nil color", color.Palette{color.Black, nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := &image.Paletted{Rect: image.Rect(0, 0, 1, 2), Stride: 1,
				Pix: []byte{0, 1}, Palette: tc.palette}
			got, err := rawScreenshotCommand(t, frame)
			if err == nil || len(got) != 0 {
				t.Fatalf("invalid palette produced %x, error = %v", got, err)
			}
		})
	}
}

// No output metadata is not evidence of a particular monitor resolution.
// The caller must continue to the authorized screenshot fallback.
func TestScreenOutputResolutionProbeWithoutBundleMustFallBack(t *testing.T) {
	w, h, ok := singleOutputPhysicalResolution(context.Background(), perfuncted.OutputBundle{})
	if ok || w != 0 || h != 0 {
		t.Fatalf("missing output bundle fabricated geometry: %dx%d ok=%t", w, h, ok)
	}
}

// A single confirmed output's physical resolution is already available without
// exposing screen pixels or asking the user to approve a screenshot portal.
func TestScreenResolutionUsesSingleConfirmedOutputWithoutCapture(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outputs []output.Info
		want    string
	}{
		{"physical pixels not logical coordinates", []output.Info{{Name: "eDP-1", Available: true, Geometry: output.Geometry{W: 1600, H: 900}, ResolutionW: 1920, ResolutionH: 1080}}, "1920x1080\n"},
		{"rotated screenshot axes", []output.Info{{Name: "DP-1", Available: true, Geometry: output.Geometry{W: 540, H: 960}, ResolutionW: 1920, ResolutionH: 1080, SwapsAxes: true}}, "1080x1920\n"},
		{"multi-output falls back to capture", []output.Info{{Available: true, ResolutionW: 1920, ResolutionH: 1080}, {Available: true, ResolutionW: 1280, ResolutionH: 720}}, ""},
		{"missing pixel size falls back to capture", []output.Info{{Available: true, Geometry: output.Geometry{W: 1600, H: 900}}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := &pftest.Screenshotter{Err: errors.New("screenshot portal awaits consent")}
			stdout, stderr, code := captureRunIO(t, []string{"screen", "resolution"}, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.NewWithOutputs(sc, nil, nil, &fakeOutputLister{infos: tc.outputs}, nil), nil
				}
			})
			if tc.want != "" {
				if code != 0 || stdout != tc.want || stderr != "" {
					t.Fatalf("resolution used screenshot: code=%d stdout=%q stderr=%q", code, stdout, stderr)
				}
			} else if code == 0 || stdout != "" {
				t.Fatalf("ambiguous output did not fall back to capture: code=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
		})
	}
}

func TestScreenWatchCancellationDuringCaptureExitsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sc := &pftest.Screenshotter{GrabFunc: func(ctx context.Context, _ image.Rectangle) (image.Image, error) {
		cancel()
		return nil, ctx.Err()
	}}
	stdout, stderr, code := captureRunIOContext(ctx, t,
		[]string{"screen", "watch", "--rect", "0,0,2,2", "--poll", "1ms", "--json"},
		func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(sc, nil, nil, nil), nil
			}
		})
	if code != 0 {
		t.Fatalf("canceled screen watch exited %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestScreenWatchDurationRequiresAnInitialSample(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{"hash", nil},
		{"changes", []string{"--changes"}},
		{"pixel changes", []string{"--changes", "--include-pixels"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				args := append([]string{"screen", "watch", "--rect", "0,0,2,2", "--json", "--duration", "30ms"}, tc.flags...)
				var out bytes.Buffer
				sc := &pftest.Screenshotter{GrabFunc: func(ctx context.Context, _ image.Rectangle) (image.Image, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}}
				err := runScreenCommandWithCapture(t, sc, &out, args...)
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "did not deliver an initial sample") || out.Len() != 0 {
					t.Fatalf("unstarted watch returned %v, output=%q", err, out.String())
				}
				err = runScreenCommandWithCapture(t, &pftest.Screenshotter{Width: 2, Height: 2}, &out, args...)
				if err != nil || bytes.Count(out.Bytes(), []byte("\n")) != 1 {
					t.Fatalf("established watch returned %v, output=%q", err, out.String())
				}
			})
		})
	}
}

func TestScreenWatchPortalRejectsDesktopAndRegionChanges(t *testing.T) {
	for _, flags := range [][]string{nil, {"--rect", "1040,220,1060,240", "--include-pixels"}} {
		args := append([]string{"screen", "watch", "--changes", "--json"}, flags...)
		command := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(&screen.PortalDBusBackend{}, nil, nil, nil), nil
		})
		command.SilenceErrors, command.SilenceUsage = true, true
		command.SetArgs(args)
		var out bytes.Buffer
		command.SetOut(&out)
		err := command.ExecuteContext(t.Context())
		if !errors.Is(err, perfuncted.ErrUnsupported) || !strings.Contains(err.Error(), "ScreenCast portal") || out.Len() != 0 {
			t.Fatalf("%v returned %v, output=%q", args, err, out.String())
		}
	}
}

func TestSyntheticScreenCaptureCommandsWriteRealImageAndPixels(t *testing.T) {
	pixels := pftest.SolidImage(8, 8, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	for _, tc := range []struct {
		name string
		args []string
		want string
		path bool
	}{
		{"region hash", []string{"screen", "hash", "--rect", "0,0,8,8"}, fmt.Sprintf("0x%08x", find.PixelHash(pixels, nil)), false},
		{"pixel", []string{"screen", "pixels", "--points", "4,3"}, "R=12 G=34 B=56", false},
		{"resolution", []string{"screen", "resolution"}, "8x8", false},
		{"screenshot", []string{"screenshot", "--rect", "0,0,8,8"}, "", true},
		{"grab region", []string{"screenshot", "--rect", "0,0,8,8"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.path {
				tc.args = append(tc.args, "--out", filepath.Join(t.TempDir(), "screen.png"))
			}
			out, stderr, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(&pftest.Screenshotter{Frames: []image.Image{pixels}}, nil, nil, nil), nil
				}
			})
			if code != 0 || !strings.Contains(out, tc.want) {
				t.Fatalf("screenshot command %v failed code=%d out=%q err=%q", tc.args, code, out, stderr)
			}
			if tc.path {
				p := tc.args[len(tc.args)-1]
				f, err := os.Open(p)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				decoded, err := png.Decode(f)
				if err != nil {
					t.Fatalf("capture is not PNG: %v", err)
				}
				if decoded.Bounds().Dx() != 8 || decoded.Bounds().Dy() != 8 {
					t.Fatalf("wrong PNG geometry: %v", decoded.Bounds())
				}
				r, g, b, _ := decoded.At(3, 4).RGBA()
				if r>>8 != 12 || g>>8 != 34 || b>>8 != 56 {
					t.Fatalf("corrupted screenshot pixel: %d %d %d", r>>8, g>>8, b>>8)
				}
			}
		})
	}
}
func TestSyntheticScreenCommandsRejectCaptureFailures(t *testing.T) {
	for _, args := range [][]string{{"screen", "hash"}, {"screen", "pixels", "--points", "0,0"}, {"screenshot", "--rect", "0,0,8,8", "--out", "-"}, {"screen", "pixels", "--all"}, {"find", "color", "0c2238", "--rect", "0,0,8,8"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(&pftest.Screenshotter{Err: os.ErrPermission}, nil, nil, nil), nil
				}
			})
			if code == 0 || strings.Contains(out, "0x") || !strings.Contains(stderr, "permission denied") {
				t.Fatalf("failed capture unexpectedly succeeded code=%d out=%q err=%q", code, out, stderr)
			}
		})
	}
}
func TestSyntheticFindCLIHashAndColorMatches(t *testing.T) {
	pixels := pftest.SolidImage(8, 8, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	hash := find.PixelHash(pixels, nil)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"find color", []string{"find", "color", "0c2238", "--rect", "0,0,8,8"}, "0,0"},
		{"find color padded tolerance", []string{"find", "color", "162238", "--rect", "0,0,8,8", "--tolerance=010"}, "0,0"},
		{"wait hash", []string{"wait", "hash", "--rect", "0,0,8,8", fmt.Sprintf("0x%x", hash), "--poll", "1ms", "--timeout", "150ms"}, fmt.Sprintf("0x%08x", hash)},
		{"stable hash", []string{"wait", "stable", "--rect", "0,0,8,8", "--stable", "2", "--poll", "1ms", "--timeout", "150ms"}, fmt.Sprintf("0x%08x", hash)},
		{"multi rect scan", []string{"wait", "match", fmt.Sprintf("0,0,8,8=0x%x", hash), "--poll", "1ms", "--timeout", "150ms"}, "match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(&pftest.Screenshotter{Frames: []image.Image{pixels}}, nil, nil, nil), nil
				}
			})
			if code != 0 || !strings.Contains(out, tc.want) {
				t.Fatalf("matching command %v code=%d out=%q err=%q want=%q", tc.args, code, out, stderr, tc.want)
			}
		})
	}
}

func TestSyntheticScreenAndFindCommandsObserveActualFrameChanges(t *testing.T) {
	before := pftest.SolidImage(8, 8, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	after := pftest.SolidImage(8, 8, color.RGBA{R: 20, G: 30, B: 40, A: 255})
	initialHash := find.PixelHash(before, nil)
	changedHash := find.PixelHash(after, nil)
	for _, tc := range []struct {
		name   string
		args   []string
		want   string
		images []image.Image
	}{
		{"find wait for change", []string{"wait", "change", "--rect", "0,0,8,8", "--initial", fmt.Sprintf("0x%x", initialHash), "--poll", "1ms", "--timeout", "200ms"}, fmt.Sprintf("0x%08x", changedHash), []image.Image{after}},
		{"find change after capture", []string{"wait", "change", "--rect", "0,0,8,8", "--capture-initial", "--poll", "1ms", "--timeout", "200ms"}, fmt.Sprintf("0x%08x", changedHash), []image.Image{before, after}},
		{"find visible change", []string{"wait", "visible-change", "--rect", "0,0,8,8", "--stable", "1", "--poll", "1ms", "--timeout", "200ms"}, fmt.Sprintf("0x%08x", changedHash), []image.Image{before, after}},
		{"find stable after change", []string{"wait", "settle", "--rect", "0,0,8,8", "--stable", "2", "--poll", "1ms", "--timeout", "200ms"}, fmt.Sprintf("0x%08x", changedHash), []image.Image{before, after}},
		{"nonempty predicate", []string{"wait", "predicate", "non-zero", "--rect", "0,0,8,8", "--poll", "1ms", "--timeout", "200ms"}, fmt.Sprintf("0x%08x", changedHash), []image.Image{after}},
		{"multiple pixels plain", []string{"screen", "pixels", "--points", "1,2;3,4"}, "R=20 G=30 B=40 A=255", []image.Image{after}},
		{"multiple pixels JSON", []string{"screen", "pixels", "--points", "1,2;3,4", "--json"}, `"x":1`, []image.Image{after}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(&pftest.Screenshotter{Frames: tc.images}, nil, nil, nil), nil
				}
			})
			if code != 0 || !strings.Contains(out, tc.want) {
				t.Fatalf("changing frames command %v: code=%d stdout=%q stderr=%q want %q", tc.args, code, out, stderr, tc.want)
			}
		})
	}
}

func TestSyntheticScreenAndFindRejectInvalidInputsBeforeAnyCapture(t *testing.T) {
	cases := [][]string{
		{"wait", "hash", "--rect", "not-a-rect", "0x1234"},
		{"wait", "hash", "--rect", "0,0,8,8", "invalid"},
		{"wait", "change", "--rect", "bad", "--initial", "0x12"},
		{"wait", "change", "--rect", "0,0,8,8", "--initial", "invalid"},
		{"wait", "stable", "--rect", "bad"},
		{"wait", "match", "bad=0x1234"},
		{"wait", "match", "0,0,8,8=nothex"},
		{"wait", "match", "0,0,8,8;1,1,2,2=0x1234"},
		{"find", "color", "--rect", "0,0,8,8", "not-hex"},
		{"wait", "predicate", "invalid", "--rect", "0,0,8,8"},
		{"wait", "settle", "--rect", "0,0,8,8", "--stable", "not-a-count"},
		{"screen", "pixels", "--points", "not-coordinates"},
		{"screen", "pixels", "--points", "1,2", "--output", "garbage"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			calls := 0
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(&pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
						calls++
						return pftest.SolidImage(8, 8, color.RGBA{A: 255}), nil
					}}, nil, nil, nil), nil
				}
			})
			if code == 0 || stderr == "" || strings.Contains(out, "match") {
				t.Fatalf("invalid input %v was accepted: stdout=%q stderr=%q code=%d", args, out, stderr, code)
			}
			// Some invalid output-mode configurations are checked after collecting a
			// valid sample; all other rejected forms must not reach the transport.
			if calls != 0 && (len(args) <= 1 || args[1] != "pixels" || !strings.Contains(strings.Join(args, " "), "garbage")) {
				t.Fatalf("invalid argument reached screenshot transport %v: %d grabs", args, calls)
			}
		})
	}
}

type cancelingPredicateImage struct {
	bounds image.Rectangle
	calls  int
	cancel context.CancelFunc
}

func (img *cancelingPredicateImage) ColorModel() color.Model { return color.RGBAModel }
func (img *cancelingPredicateImage) Bounds() image.Rectangle { return img.bounds }
func (img *cancelingPredicateImage) At(_, _ int) color.Color {
	img.calls++
	if img.cancel != nil && img.calls == 5 {
		img.cancel()
	}
	return color.RGBA{}
}

// The screen wait predicate is an application cancellation boundary. A long
// transparent screenshot must not continue scanning all remaining pixels
// after its wait was canceled, nor accept a successful match after cancel.
func TestScreenPredicateStopsScanningOnCancellation(t *testing.T) {
	for _, name := range []string{"non-zero", "non-transparent"} {
		t.Run(name, func(t *testing.T) {
			predicate, err := screenPredicate(name)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			img := &cancelingPredicateImage{bounds: image.Rect(0, 0, 900, 900), cancel: cancel}
			if predicate(ctx, img) {
				t.Fatal("empty image matched")
			}
			if img.calls > 900 {
				t.Fatalf("predicate continued after cancellation: %d pixel reads", img.calls)
			}
			cancel()
			img.calls = 0
			img.cancel = nil
			if predicate(ctx, img) {
				t.Fatal("canceled predicate matched")
			}
			if img.calls != 0 {
				t.Fatalf("predicate read %d pixels after pre-cancellation", img.calls)
			}
		})
	}
}

func TestScreenPredicateStillFindsVisiblePixelsWhenNotCanceled(t *testing.T) {
	for _, tc := range []struct {
		name string
		rgba color.RGBA
		want bool
	}{
		{"non-zero", color.RGBA{R: 50, A: 255}, true},
		{"non-zero", color.RGBA{A: 255}, true},
		{"non-transparent", color.RGBA{R: 50, A: 255}, true},
		{"non-transparent", color.RGBA{A: 1}, true},
		{"non-transparent", color.RGBA{}, false},
		{"non-zero", color.RGBA{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			predicate, err := screenPredicate(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			img := image.NewRGBA(image.Rect(-3, -4, 4, 5))
			img.SetRGBA(3, 4, tc.rgba)
			if got := predicate(context.Background(), img); got != tc.want {
				t.Fatalf("visible pixel observed=%t want=%t", got, tc.want)
			}
		})
	}
}

func rawScreenshotCommand(t *testing.T, frame image.Image) ([]byte, error) {
	t.Helper()
	command := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil), nil
	})
	var output bytes.Buffer
	command.SilenceUsage = true
	command.SilenceErrors = true
	command.SetOut(&output)
	command.SetArgs([]string{"screen", "pixels", "--all"})
	err := command.ExecuteContext(context.Background())
	return bytes.Clone(output.Bytes()), err
}

// Row padding is not pixel data; it can contain uninitialized or sensitive
// backing-buffer bytes. The CLI promises exactly width*height*4 RGBA bytes.
func TestRawScreenshotOutputOmitsProviderRowPaddingAndTrailingBytes(t *testing.T) {
	frame := &image.RGBA{Rect: image.Rect(20, 30, 22, 32), Stride: 12, Pix: []byte{
		1, 2, 3, 4, 5, 6, 7, 8, 0xf1, 0xf2, 0xf3, 0xf4,
		9, 10, 11, 12, 13, 14, 15, 16, 0xe1, 0xe2, 0xe3, 0xe4,
	}}
	got, err := rawScreenshotCommand(t, frame)
	if err != nil {
		t.Fatalf("raw capture: %v", err)
	}
	want := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	if !bytes.Equal(got, want) {
		t.Fatalf("raw stream disclosed nonpixel bytes or wrong stride: got %x want %x", got, want)
	}
}

func TestRawScreenshotRejectsMalformedProviderBuffersBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame *image.RGBA
	}{
		{"truncated row", &image.RGBA{Rect: image.Rect(0, 0, 2, 2), Stride: 8, Pix: make([]byte, 11)}},
		{"invalid stride", &image.RGBA{Rect: image.Rect(0, 0, 2, 2), Stride: 4, Pix: make([]byte, 8)}},
		{"negative stride", &image.RGBA{Rect: image.Rect(0, 0, 2, 2), Stride: -8, Pix: make([]byte, 16)}},
		{"huge width overflow", &image.RGBA{Rect: image.Rect(0, 0, math.MaxInt, 2), Stride: 8, Pix: make([]byte, 16)}},
		{"inverted bounds", &image.RGBA{Rect: image.Rectangle{Min: image.Pt(10, 0), Max: image.Pt(1, 2)}, Stride: 8, Pix: make([]byte, 16)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rawScreenshotCommand(t, tc.frame)
			if err == nil || !strings.Contains(err.Error(), "invalid") {
				t.Fatalf("malformed provider buffer accepted: %v", err)
			}
			if len(got) > 0 {
				t.Fatalf("malformed provider buffer emitted %d bytes", len(got))
			}
		})
	}
}

// A valid subimage may omit trailing row padding. The final row only needs
// enough backing bytes for its actual pixels, not another complete stride.
func TestRawScreenshotAcceptsMinimalFinalRowOfPaddedSubimage(t *testing.T) {
	frame := &image.RGBA{Rect: image.Rect(9, 12, 11, 14), Stride: 12, Pix: []byte{
		1, 2, 3, 4, 5, 6, 7, 8, 0xfa, 0xfb, 0xfc, 0xfd,
		9, 10, 11, 12, 13, 14, 15, 16,
	}}
	got, err := rawScreenshotCommand(t, frame)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	if !bytes.Equal(got, want) {
		t.Fatalf("valid padded subimage bytes %x, want %x", got, want)
	}
}

// A pre-canceled watch should exit before opening a desktop session.
func TestScreenWatchCanceledBeforeInitialSampleDoesNotCapture(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	samples := 0
	opens := 0
	capture := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
		samples++
		t.Fatal("canceled watch tried to sample private pixels")
		return nil, context.Canceled
	}}
	out, errOut, code := captureRunIOContext(ctx, t, []string{"screen", "watch", "--rect", "0,0,2,2", "--poll", "1ms"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			opens++
			return pftest.New(capture, nil, nil, nil), nil
		}
	})
	if code != 0 || opens != 0 || samples != 0 || out != "" {
		t.Fatalf("canceled watch code=%d opens=%d samples=%d stdout=%q stderr=%q", code, opens, samples, out, errOut)
	}
}

type backgroundCLIScreenshotter struct {
	*pftest.Screenshotter
	capture func(context.Context, string) (screen.WindowPixmapCapture, error)
}

func (s *backgroundCLIScreenshotter) CaptureWindowPixmap(ctx context.Context, id string) (screen.WindowPixmapCapture, error) {
	return s.capture(ctx, id)
}

func TestScreenGrabBackgroundUsesTargetPixmapAndReportsOcclusion(t *testing.T) {
	info := window.Info{NativeID: "42", Title: "Editor", PID: 42, X: 10, Y: 20, W: 20, H: 10}
	mgr := &pftest.Manager{Lists: [][]window.Info{{info}, {info}, {info}}}
	backend := &backgroundCLIScreenshotter{
		Screenshotter: &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
			t.Fatal("background capture must not fall back to a visible screen crop")
			return nil, nil
		}},
		capture: func(_ context.Context, id string) (screen.WindowPixmapCapture, error) {
			if id != info.NativeID {
				t.Fatalf("target ID=%q, want %q", id, info.NativeID)
			}
			return screen.WindowPixmapCapture{Image: image.NewRGBA(image.Rect(0, 0, 20, 10)),
				ScreenRect: image.Rect(10, 20, 30, 30), Visibility: screen.WindowPixmapOccluded}, nil
		},
	}
	command := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(backend, nil, mgr, nil), nil
	})
	command.SilenceErrors = true
	command.SilenceUsage = true
	command.SetArgs([]string{"screenshot", "--id", "42", "--background", "--out", "-"})
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	if err := command.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("execute: %v (stderr=%q)", err, stderr.String())
	}
	if _, err := png.Decode(bytes.NewReader(stdout.Bytes())); err != nil {
		t.Fatalf("decode target PNG: %v", err)
	}
	if !strings.Contains(stderr.String(), "mode=background-window-pixmap") || !strings.Contains(stderr.String(), "state=occluded") {
		t.Fatalf("background provenance report=%q", stderr.String())
	}
	if len(mgr.Activated) != 0 {
		t.Fatalf("activated windows=%v", mgr.Activated)
	}
}

func TestScreenGrabSelectsWindowByStableIDTitleAndPID(t *testing.T) {
	first := window.Info{NativeID: "editor-one", Title: "Editor", PID: 34, X: -5, Y: 10, W: 30, H: 20}
	second := window.Info{NativeID: "editor-two", Title: "Editor", PID: 42, Active: true, X: 50, Y: 60, W: 20, H: 15}
	spaced := second
	spaced.Title = "Text Editor"
	for _, tc := range []struct {
		name     string
		args     []string
		windows  []window.Info
		wantRect image.Rectangle
	}{
		{name: "active window with duplicate title", args: []string{"screenshot", "--active", "--out", "-"}, windows: []window.Info{first, second}, wantRect: image.Rect(50, 60, 70, 75)},
		{name: "stable id disambiguates duplicate title", args: []string{"screenshot", "--id", "editor-two", "--out", "-"}, windows: []window.Info{first, second}, wantRect: image.Rect(50, 60, 70, 75)},
		{name: "exact title", args: []string{"screenshot", "--window", "Editor", "--out", "-"}, windows: []window.Info{first}, wantRect: image.Rect(-5, 10, 25, 30)},
		{name: "canonical exact title", args: []string{"screenshot", "--window", "editor", "--out", "-"}, windows: []window.Info{first}, wantRect: image.Rect(-5, 10, 25, 30)},
		{name: "explicit substring", args: []string{"screenshot", "--window-contains", "dit", "--out", "-"}, windows: []window.Info{first}, wantRect: image.Rect(-5, 10, 25, 30)},
		{name: "significant space", args: []string{"screenshot", "--window-contains", " Editor", "--out", "-"}, windows: []window.Info{first, spaced}, wantRect: image.Rect(50, 60, 70, 75)},
		{name: "pid", args: []string{"screenshot", "--pid", "42", "--out", "-"}, windows: []window.Info{first, second}, wantRect: image.Rect(50, 60, 70, 75)},
		{name: "padded pid selects 42 instead of 34", args: []string{"screenshot", "--pid", "042", "--out", "-"}, windows: []window.Info{first, second}, wantRect: image.Rect(50, 60, 70, 75)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			windows := tc.windows
			mgr := &pftest.Manager{Lists: [][]window.Info{windows, windows, windows, windows}}
			var rect image.Rectangle
			grabs := 0
			sc := &pftest.Screenshotter{GrabFunc: func(_ context.Context, requested image.Rectangle) (image.Image, error) {
				rect = requested
				grabs++
				return image.NewRGBA(image.Rect(0, 0, requested.Dx(), requested.Dy())), nil
			}}
			command := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(sc, nil, mgr, nil), nil
			})
			command.SilenceErrors = true
			command.SilenceUsage = true
			command.SetArgs(tc.args)
			var stdout, stderr bytes.Buffer
			command.SetOut(&stdout)
			command.SetErr(&stderr)
			if err := command.ExecuteContext(context.Background()); err != nil {
				t.Fatalf("execute: %v (stderr=%q)", err, stderr.String())
			}
			if grabs != 1 {
				t.Fatalf("captures=%d, want one", grabs)
			}
			if rect != tc.wantRect {
				t.Fatalf("capture rect=%v, want %v", rect, tc.wantRect)
			}
			if len(mgr.Activated) != 0 {
				t.Fatalf("activated windows=%v", mgr.Activated)
			}
			if !bytes.HasPrefix(stdout.Bytes(), []byte("\x89PNG\r\n\x1a\n")) {
				t.Fatalf("stdout is not a PNG: %q", stdout.Bytes()[:min(stdout.Len(), 32)])
			}
			if _, err := png.Decode(bytes.NewReader(stdout.Bytes())); err != nil {
				t.Fatalf("decode stdout PNG: %v", err)
			}
			if !strings.Contains(stderr.String(), "mode=visible-screen-crop") || !strings.Contains(stderr.String(), "screen_rect=") {
				t.Fatalf("missing separate capture report: %q", stderr.String())
			}
		})
	}
}

func TestScreenshotCancellationInterruptsFullPipe(t *testing.T) {
	for _, mode := range []string{"region", "window"} {
		t.Run(mode, func(t *testing.T) {
			open := func(context.Context) (*perfuncted.Session, error) {
				windows := []window.Info{{NativeID: "editor", Title: "Editor", AppID: "editor", PID: 42, W: 2, H: 2}}
				manager := &pftest.Manager{Lists: [][]window.Info{windows, windows, windows}}
				return pftest.New(&pftest.Screenshotter{Width: 2, Height: 2}, nil, manager, nil), nil
			}
			cmd := screenshotCmd(open, open)
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			metadata := filepath.Join(t.TempDir(), "capture.json")
			args := []string{"--out", "-", "--rect", "0,0,2,2"}
			if mode == "window" {
				args = []string{"--out", "-", "--window", "Editor", "--metadata", metadata}
			}
			cmd.SetArgs(args)
			checkFullPipeCancellation(t, func(ctx context.Context, out io.Writer) error {
				cmd.SetOut(out)
				return cmd.ExecuteContext(ctx)
			})
			if _, err := os.Stat(metadata); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("metadata after interrupted PNG: %v", err)
			}
		})
	}
}

func TestScreenGrabWindowWritesPNGAndSeparateMetadata(t *testing.T) {
	dir := t.TempDir()
	// The kernel resolves .. from the symlink target. Cleaning this path
	// before staging either file would select the nonexistent dir/results.
	child := filepath.Join(dir, "real", "child")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "real", "results"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(child, alias); err != nil {
		t.Fatal(err)
	}
	imagePath := alias + "/../results/window.png"
	metadataPath := alias + "/../results/window.json"
	if !sameOutputPath(imagePath, filepath.Join(dir, "real", "results", "window.png")) {
		t.Fatal("missed the same destination through a symlink and ..")
	}
	if sameOutputPath(alias+"/../window.png", filepath.Join(dir, "window.png")) {
		t.Fatal("distinct destinations treated as the same after cleaning")
	}
	info := window.Info{NativeID: "editor", Title: "Editor", AppID: "org.example.Editor", PID: 42, X: 10, Y: 20, W: 24, H: 12}
	windows := []window.Info{info}
	mgr := &pftest.Manager{Lists: [][]window.Info{windows, windows, windows}}
	sc := &pftest.Screenshotter{GrabFunc: func(_ context.Context, requested image.Rectangle) (image.Image, error) {
		return image.NewRGBA(image.Rect(0, 0, requested.Dx(), requested.Dy())), nil
	}}
	command := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(sc, nil, mgr, nil), nil
	})
	command.SilenceErrors = true
	command.SilenceUsage = true
	command.SetArgs([]string{"screenshot", "--window", "Editor", "--out", imagePath, "--metadata", metadataPath})
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	if err := command.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("execute: %v (stderr=%q)", err, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != imagePath {
		t.Fatalf("stdout=%q, want image path", stdout.String())
	}
	file, err := os.Open(imagePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := png.Decode(file); err != nil {
		_ = file.Close()
		t.Fatalf("published invalid PNG: %v", err)
	}
	_ = file.Close()
	metadataBytes, err := os.ReadFile(metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	var metadata screen.WindowCapture
	if err := json.Unmarshal(metadataBytes, &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if metadata.WindowID != "editor" || metadata.ScreenRect != image.Rect(10, 20, 34, 32) || metadata.Mode != "visible-screen-crop" {
		t.Fatalf("metadata=%+v", metadata)
	}
	if metadata.PixelBounds != image.Rect(0, 0, 24, 12) || metadata.PixelScaleX != 1 || metadata.PixelScaleY != 1 {
		t.Fatalf("pixel provenance=%+v", metadata)
	}
	if metadata.Occlusion == "" || metadata.GeometrySource != "window-manager-reported" {
		t.Fatalf("incomplete provenance metadata=%+v", metadata)
	}
}

func TestScreenGrabPortalWindowPreservesExistingFiles(t *testing.T) {
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "window.png")
	metadataPath := filepath.Join(dir, "window.json")
	const original = "previous capture"
	for _, path := range []string{imagePath, metadataPath} {
		if err := os.WriteFile(path, []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
	}
	info := window.Info{NativeID: "editor", Title: "Editor", Backend: "kwin", X: 1040, Y: 220, W: 280, H: 160}
	windows := &pftest.Manager{Lists: [][]window.Info{{info}}}
	command := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
		// An unconnected backend would return a connection error if the
		// command tried to capture before checking coordinate compatibility.
		return pftest.New(&screen.PortalDBusBackend{}, nil, windows, nil), nil
	})
	command.SilenceErrors = true
	command.SilenceUsage = true
	command.SetArgs([]string{"screenshot", "--id", "editor", "--out", imagePath, "--metadata", metadataPath})
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	err := command.ExecuteContext(t.Context())
	if !errors.Is(err, perfuncted.ErrUnsupported) || !strings.Contains(err.Error(), "ScreenCast portal") {
		t.Fatalf("expected a window mapping error with a chooser hint, got %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("unexpected success output: %q", stdout.String())
	}
	for _, path := range []string{imagePath, metadataPath} {
		content, err := os.ReadFile(path)
		if err != nil || string(content) != original {
			t.Fatalf("%s changed: %q, %v", path, content, err)
		}
	}
}

func TestScreenGrabWindowRejectsAmbiguityAndSelectorConflictsBeforeCapture(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		list [][]window.Info
	}{
		{name: "duplicate exact title", args: []string{"screenshot", "--window", "Editor", "--out", "-"}, list: [][]window.Info{{
			{NativeID: "one", Title: "Editor", X: 1, Y: 2, W: 5, H: 5},
			{NativeID: "two", Title: "Editor", X: 8, Y: 2, W: 5, H: 5},
		}}},
		{name: "PID with multiple windows", args: []string{"screenshot", "--pid", "42", "--out", "-"}, list: [][]window.Info{{
			{NativeID: "one", Title: "Editor", PID: 42, X: 1, Y: 2, W: 5, H: 5},
			{NativeID: "two", Title: "Dialog", PID: 42, X: 8, Y: 2, W: 5, H: 5},
		}}},
		{name: "active and pid", args: []string{"screenshot", "--active", "--pid", "42"}},
		{name: "active and rect", args: []string{"screenshot", "--active", "--rect", "1,2,6,7"}},
		{name: "active disabled", args: []string{"screenshot", "--active=false"}},
		{name: "multiple selectors", args: []string{"screenshot", "--id", "one", "--pid", "42"}},
		{name: "canonical selector conflict", args: []string{"screenshot", "--window", "Editor", "--window-contains", "Editor"}},
		{name: "empty canonical selector", args: []string{"screenshot", "--window", ""}},
		{name: "empty substring selector", args: []string{"screenshot", "--window-contains", ""}},
		{name: "blank substring", args: []string{"screenshot", "--window-contains", " "}},
		{name: "blank title", args: []string{"screenshot", "--window", "\u2003"}},
		{name: "blank id", args: []string{"screenshot", "--id", "\t"}},
		{name: "window and rect", args: []string{"screenshot", "--id", "one", "--rect", "1,2,6,7"}},
		{name: "background requires window selector", args: []string{"screenshot", "--background"}},
		{name: "background selector cannot use rect", args: []string{"screenshot", "--id", "one", "--background", "--rect", "1,2,6,7"}},
		{name: "metadata stdout", args: []string{"screenshot", "--id", "one", "--metadata", "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens, grabs := 0, 0
			mgr := &pftest.Manager{Lists: tc.list}
			sc := &pftest.Screenshotter{GrabFunc: func(_ context.Context, requested image.Rectangle) (image.Image, error) {
				grabs++
				return image.NewRGBA(image.Rect(0, 0, requested.Dx(), requested.Dy())), nil
			}}
			command := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
				opens++
				return pftest.New(sc, nil, mgr, nil), nil
			})
			command.SilenceErrors = true
			command.SilenceUsage = true
			command.SetArgs(tc.args)
			var stdout, stderr bytes.Buffer
			command.SetOut(&stdout)
			command.SetErr(&stderr)
			err := command.ExecuteContext(context.Background())
			if err == nil {
				t.Fatal("invalid or ambiguous selector was accepted")
			}
			if tc.name != "duplicate exact title" && tc.name != "PID with multiple windows" && opens != 0 {
				t.Fatalf("opened session %d times before selector validation", opens)
			}
			if grabs != 0 {
				t.Fatalf("captured %d times for rejected selector", grabs)
			}
			if len(mgr.Activated) != 0 {
				t.Fatalf("activated windows=%v", mgr.Activated)
			}
		})
	}
}

func TestScreenshotAllowsExplicitFlagLikePaths(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, path := range []string{"./--active", "--active-data.png"} {
		sc := &pftest.Screenshotter{Width: 7, Height: 3}
		if err := runScreenCommandWithCapture(t, sc, io.Discard, "screenshot", "--out", path); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScreenshotRejectsUnusableMetadataBeforeCapture(t *testing.T) {
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "existing.png")
	previous := []byte("previous screenshot")
	if err := os.WriteFile(imagePath, previous, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"desktop directory", []string{"--out", imagePath, "--metadata", dir}},
		{"window missing parent", []string{"--window", "Editor", "--out", "-", "--metadata", filepath.Join(dir, "missing", "capture.json")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
				t.Fatal("opened desktop before rejecting metadata destination")
				return nil, nil
			})
			var stdout bytes.Buffer
			command.SilenceErrors, command.SilenceUsage = true, true
			command.SetOut(&stdout)
			command.SetArgs(append([]string{"screenshot"}, tc.args...))
			if err := command.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "metadata") {
				t.Fatalf("expected a metadata destination error, got %v", err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("invalid metadata produced %d bytes on stdout", stdout.Len())
			}
			got, err := os.ReadFile(imagePath)
			if err != nil || !bytes.Equal(got, previous) {
				t.Fatalf("previous screenshot changed: %q, %v", got, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("unexpected files: %v, %v", entries, err)
			}
		})
	}
}

func TestScreenGrabMetadataCannotOverwritePNG(t *testing.T) {
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "image.png")
	if err := os.WriteFile(imagePath, []byte("existing image"), 0o600); err != nil {
		t.Fatal(err)
	}
	metadataAlias := filepath.Join(dir, "metadata.json")
	if err := os.Symlink(imagePath, metadataAlias); err != nil {
		t.Fatal(err)
	}
	dirAlias := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, dirAlias); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name         string
		imagePath    string
		metadataPath string
	}{
		{name: "same lexical path", imagePath: "same.png", metadataPath: "./same.png"},
		{name: "same file through symlink", imagePath: imagePath, metadataPath: metadataAlias},
		{name: "new file through directory alias", imagePath: filepath.Join(dir, "new.png"), metadataPath: filepath.Join(dirAlias, "new.png")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			command := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
				opens++
				return nil, nil
			})
			command.SilenceErrors = true
			command.SilenceUsage = true
			command.SetArgs([]string{"screenshot", "--id", "id", "--out", tc.imagePath, "--metadata", tc.metadataPath})
			var stdout, stderr bytes.Buffer
			command.SetOut(&stdout)
			command.SetErr(&stderr)
			if err := command.ExecuteContext(context.Background()); err == nil {
				t.Fatal("same PNG and metadata path was accepted")
			}
			if opens != 0 {
				t.Fatalf("opened session %d times before path-conflict validation", opens)
			}
		})
	}
}

// The vertical axis must reject a logical coordinate beyond the platform int
// range even when the horizontal axis maps correctly. Returning either partial
// coordinate could send an input event to an unrelated window.
func TestScreenshotLogicalVerticalOverflowRejectsEntirePoint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin int
		pixel  int
	}{
		{name: "positive overflow", origin: math.MaxInt, pixel: 1},
		{name: "negative underflow", origin: math.MinInt, pixel: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := []output.Info{{Available: true, Geometry: output.Geometry{X: 100, Y: tc.origin, W: 3, H: 3}, ResolutionW: 3, ResolutionH: 3}}
			x, y, err := screenshotPointToLogical(info, 1, tc.pixel)
			if tc.origin == math.MinInt {
				// Pixel 0 is exactly the valid minimum coordinate.
				if err != nil || x != 101 || y != math.MinInt {
					t.Fatalf("minimum valid origin: (%d,%d), err=%v", x, y, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "out of range") || x != 0 || y != 0 {
				t.Fatalf("vertical overflow produced (%d,%d), err=%v; must reject whole point", x, y, err)
			}
		})
	}
}

func TestScreenshotPointBoundsAndConversionsFuzzTable(t *testing.T) {
	rng := rand.New(rand.NewSource(2032))
	for i := 0; i < 2500; i++ {
		physicalW := rng.Intn(3840) + 1
		physicalH := rng.Intn(2160) + 1
		logicalW := rng.Intn(3840) + 1
		logicalH := rng.Intn(2160) + 1
		offsetX := rng.Intn(1200) - 600
		offsetY := rng.Intn(1200) - 600
		outputInfo := []output.Info{{Available: true, Geometry: output.Geometry{X: offsetX, Y: offsetY, W: logicalW, H: logicalH}, ResolutionW: physicalW, ResolutionH: physicalH}}
		x := rng.Intn(physicalW+4) - 2
		y := rng.Intn(physicalH+4) - 2
		rx, ry, err := screenshotPointToLogical(outputInfo, x, y)
		valid := x >= 0 && y >= 0 && x < physicalW && y < physicalH
		if valid && err != nil || !valid && err == nil {
			t.Fatalf("case %d: xy=%d,%d physical=%dx%d logical=%dx%d error=%v", i, x, y, physicalW, physicalH, logicalW, logicalH, err)
		}
		if valid {
			expectedX := offsetX + min(logicalW-1, int(math.Round(float64(x)*float64(logicalW)/float64(physicalW))))
			expectedY := offsetY + min(logicalH-1, int(math.Round(float64(y)*float64(logicalH)/float64(physicalH))))
			if expectedX != rx || expectedY != ry {
				t.Fatalf("case %d want %d,%d got %d,%d", i, expectedX, expectedY, rx, ry)
			}
		}
	}
}

func TestScreenshotPointRejectsLogicalOverflow(t *testing.T) {
	o := []output.Info{{Available: true, Geometry: output.Geometry{X: math.MaxInt - 5, Y: math.MaxInt - 5, W: 100, H: 100}, ResolutionW: 100, ResolutionH: 100}}
	if _, _, err := screenshotPointToLogical(o, 90, 90); err == nil {
		t.Fatal("accepted overflowing logical screen coordinate")
	}
}

func TestScreenshotPixelNearFarEdgeNeverMapsOutsideLogicalOutput(t *testing.T) {
	for _, tc := range []struct{ physical, logical int }{{10000, 1}, {1000, 2}, {3840, 1}, {1920, 800}, {800, 1920}, {1, 3840}} {
		o := []output.Info{{Available: true, Geometry: output.Geometry{W: tc.logical, H: tc.logical}, ResolutionW: tc.physical, ResolutionH: tc.physical}}
		for _, px := range []int{0, tc.physical / 2, tc.physical - 1} {
			x, y, err := screenshotPointToLogical(o, px, px)
			if err != nil {
				t.Fatalf("scale=%v pixel=%d err=%v", tc, px, err)
			}
			if x < 0 || y < 0 || x >= tc.logical || y >= tc.logical {
				t.Fatalf("scale=%v pixel=%d -> out of bounds (%d,%d)", tc, px, x, y)
			}
		}
	}
}

func TestGrabDefaultCapturesEntireDesktop(t *testing.T) {
	for _, command := range []string{"screenshot"} {
		for _, bounds := range []image.Rectangle{image.Rect(0, 0, 7, 3), image.Rect(-4, -2, 12, 8)} {
			t.Run(command+" "+bounds.String(), func(t *testing.T) {
				var got image.Rectangle
				capture := &pftest.Screenshotter{GrabFunc: func(_ context.Context, rect image.Rectangle) (image.Image, error) {
					got = rect
					return image.NewRGBA(bounds), nil
				}}
				var out bytes.Buffer
				if err := runScreenCommandWithCapture(t, capture, &out, command, "--out", "-"); err != nil {
					t.Fatal(err)
				}
				img, err := png.Decode(&out)
				if err != nil {
					t.Fatal(err)
				}
				if got != (image.Rectangle{}) || img.Bounds().Size() != bounds.Size() {
					t.Fatalf("capture rect=%v output size=%v; want full desktop %v", got, img.Bounds().Size(), bounds.Size())
				}
			})
		}
	}
}

func TestScreenPredicatePreservesAlphaSemantics(t *testing.T) {
	bounds := image.Rect(-3, -2, 5, 7)
	rgba, rgbaOK := image.NewRGBA(bounds).SubImage(bounds.Inset(1)).(*image.RGBA)
	nrgba, nrgbaOK := image.NewNRGBA(bounds).SubImage(bounds.Inset(1)).(*image.NRGBA)
	if !rgbaOK || !nrgbaOK {
		t.Fatal("expected packed subimages")
	}
	point := nrgba.Bounds().Max.Sub(image.Pt(1, 1))
	rgba.SetRGBA(point.X, point.Y, color.RGBA{R: 100})
	nrgba.SetNRGBA(point.X, point.Y, color.NRGBA{R: 100})
	for _, tc := range []struct {
		name string
		img  image.Image
		want bool
	}{
		{"non-zero", rgba, true},
		{"non-transparent", rgba, false},
		{"non-zero", nrgba, false},
		{"non-transparent", nrgba, false},
	} {
		match, err := screenPredicate(tc.name)
		if err != nil {
			t.Fatal(err)
		}
		if got := match(context.Background(), tc.img); got != tc.want {
			t.Errorf("%s of %T with hidden RGB = %t, want %t", tc.name, tc.img, got, tc.want)
		}
	}
	nrgba.SetNRGBA(point.X, point.Y, color.NRGBA{A: 1})
	match, err := screenPredicate("non-transparent")
	if err != nil || !match(context.Background(), nrgba) {
		t.Fatalf("nonzero alpha did not match non-transparent predicate: %v", err)
	}
}

func BenchmarkScreenPredicateTransparentFrame(b *testing.B) {
	bounds := image.Rect(0, 0, 1920, 1080)
	for _, frame := range []struct {
		name string
		img  image.Image
	}{
		{"RGBA", image.NewRGBA(bounds)},
		{"NRGBA", image.NewNRGBA(bounds)},
	} {
		for _, name := range []string{"non-transparent", "non-zero"} {
			b.Run(frame.name+"/"+name, func(b *testing.B) {
				predicate, err := screenPredicate(name)
				if err != nil {
					b.Fatal(err)
				}
				ctx := context.Background()
				b.ReportAllocs()
				for b.Loop() {
					if predicate(ctx, frame.img) {
						b.Fatal("transparent frame unexpectedly satisfied predicate")
					}
				}
			})
		}
	}
}

func screenTestRoot(open sessionOpener, optional ...sessionOpener) *cobra.Command {
	root := &cobra.Command{Use: "pf"}
	windowOpen := open
	if len(optional) > 1 {
		windowOpen = optional[1]
	}
	root.AddCommand(screenCmd(open, optional...), screenshotCmd(open, windowOpen), visualWaitCmd(open, windowOpen))
	return root
}

func TestPointOverflowBeforeOpen(t *testing.T) {
	open := func(context.Context) (*perfuncted.Session, error) {
		t.Error("opened a session for invalid points")
		return nil, errors.New("opened")
	}
	for _, points := range []string{strconv.Itoa(math.MaxInt) + ",2", "1,0;1," + strconv.Itoa(math.MinInt)} {
		if err := writePointSamples(t.Context(), open, io.Discard, points, false); err == nil {
			t.Error(points)
		}
	}
}

func TestWindowHashAndChange(t *testing.T) {
	first := window.Info{NativeID: "first", Title: "Editor", PID: 89, Active: true, X: 8, Y: 10, W: 3, H: 2}
	other := window.Info{NativeID: "other", Title: "Editor", X: 20, Y: 30, W: 3, H: 2}
	before := pftest.SolidImage(3, 2, color.RGBA{R: 11, A: 255})
	after := pftest.SolidImage(3, 2, color.RGBA{R: 79, A: 255})
	hash := func(img image.Image) string { return fmt.Sprintf("0x%08x", find.PixelHash(img, nil)) }
	for _, tc := range []struct {
		args   []string
		frames []image.Image
	}{
		{[]string{"screen", "hash", "--active"}, []image.Image{before}},
		{[]string{"screen", "hash", "--pid=0089"}, []image.Image{before}},
		{[]string{"wait", "change", "--active", "--capture-initial", "--poll", "1ms"}, []image.Image{before, before, after}},
		{[]string{"wait", "change", "--active", "--poll", "1ms"}, []image.Image{before, before, after}},
		{[]string{"wait", "change", "--id", "first", "--initial", hash(before), "--poll", "1ms"}, []image.Image{before, after}},
		{[]string{"wait", "stable", "--active", "--stable", "3", "--poll", "1ms"}, []image.Image{before, before, after, after, after}},
		{[]string{"wait", "stable", "--id", "first", "--initial", hash(before), "--stable", "2", "--poll", "1ms"}, []image.Image{before}},
		{[]string{"wait", "stable", "--id", "first", "--initial", hash(before), "--stable", "2", "--poll", "1ms"}, []image.Image{after, after}},
		{[]string{"wait", "settle", "--active", "--stable", "2", "--poll", "1ms"}, []image.Image{before, before, before, after, after}},
		{[]string{"wait", "settle", "--active", "--stable", "1", "--poll", "1s"}, []image.Image{before, after, before}},
		{[]string{"wait", "settle", "--id", "first", "--stable", "2", "--poll", "1ms"}, []image.Image{before, after, before, before}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			windows := []window.Info{first, other}
			mgr := &pftest.Manager{Lists: [][]window.Info{windows}}
			calls := 0
			sc := &pftest.Screenshotter{GrabFunc: func(_ context.Context, r image.Rectangle) (image.Image, error) {
				if r != image.Rect(8, 10, 11, 12) || calls >= len(tc.frames) {
					return nil, fmt.Errorf("unexpected grab %d of %v", calls, r)
				}
				windows[0].Active, windows[1].Active = false, true
				calls++
				return tc.frames[calls-1], nil
			}}
			open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(sc, nil, mgr, nil), nil }
			cmd := screenTestRoot(nil, nil, open)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs(tc.args)
			cmd.SilenceUsage = true
			if err := cmd.ExecuteContext(t.Context()); err != nil || calls != len(tc.frames) || out.String() != hash(tc.frames[len(tc.frames)-1])+"\n" {
				t.Fatalf("output=%q grabs=%d err=%v", out.String(), calls, err)
			}
		})
	}
}

func TestVisualWaitHonorsLongTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		frame := image.NewRGBA(image.Rect(0, 0, 4, 4))
		reads := 0
		sc := &pftest.Screenshotter{GrabFunc: func(ctx context.Context, _ image.Rectangle) (image.Image, error) {
			reads++
			deadline, ok := ctx.Deadline()
			want := min(30*time.Second, 105*time.Second-time.Since(start))
			if !ok || time.Until(deadline) != want {
				t.Fatalf("capture %d deadline in %v, want %v", reads, time.Until(deadline), want)
			}
			return frame, nil
		}}
		cmd := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(sc, nil, nil, nil), nil
		})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"wait", "stable", "--rect", "0,0,4,4", "--stable", "3", "--poll", "48s", "--timeout", "105s"})
		err := cmd.ExecuteContext(t.Context())
		if err != nil || out.String() != fmt.Sprintf("0x%08x\n", find.PixelHash(frame, nil)) || reads != 3 || time.Since(start) != 96*time.Second {
			t.Fatalf("hash=%q reads=%d elapsed=%v err=%v", out.String(), reads, time.Since(start), err)
		}
	})
}

func TestSettleSamplesAfterChangeAtPollInterval(t *testing.T) {
	before := pftest.SolidImage(4, 4, color.RGBA{R: 255, A: 255})
	loading := pftest.SolidImage(4, 4, color.RGBA{G: 255, A: 255})
	ready := pftest.SolidImage(4, 4, color.RGBA{B: 255, A: 255})
	for _, args := range [][]string{
		{"wait", "settle", "--rect", "0,0,4,4"},
		{"wait", "visible-change", "--rect", "0,0,4,4"},
		{"wait", "settle", "--active"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				reads := 0
				sc := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
					reads++
					if reads == 1 {
						return before, nil
					}
					if time.Since(start) < 100*time.Millisecond {
						return loading, nil
					}
					return ready, nil
				}}
				mgr := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "panel", Active: true, W: 4, H: 4}}}}
				cmd := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(sc, nil, mgr, nil), nil
				})
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetArgs(append(args, "--stable", "2", "--poll", "100ms"))
				err := cmd.ExecuteContext(t.Context())
				if err != nil || out.String() != fmt.Sprintf("0x%08x\n", find.PixelHash(ready, nil)) || reads != 4 || time.Since(start) != 200*time.Millisecond {
					t.Fatalf("hash=%q reads=%d elapsed=%v err=%v", out.String(), reads, time.Since(start), err)
				}
			})
		})
	}
}

func TestSettleWindowPreservesFinalCaptureCancellation(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("capture interrupted")
	reads := 0
	sc := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
		reads++
		if reads == 3 {
			cancel(cause)
		}
		return pftest.SolidImage(4, 4, color.RGBA{R: uint8(reads), A: 255}), nil
	}}
	mgr := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "panel", Active: true, W: 4, H: 4}}}}
	cmd := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(sc, nil, mgr, nil), nil
	})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"wait", "settle", "--active", "--stable", "1"})
	err := cmd.ExecuteContext(ctx)
	if reads != 3 || out.Len() != 0 || !errors.Is(err, context.Canceled) || !errors.Is(err, cause) ||
		!strings.Contains(err.Error(), "waiting for stable window hash") {
		t.Fatalf("hash=%q reads=%d err=%v", out.String(), reads, err)
	}
}

func TestWindowHashRejectsAmbiguousTarget(t *testing.T) {
	for _, args := range [][]string{
		{"screen", "hash", "--active", "--rect", "0,0,1,1"},
		{"wait", "change", "--active", "--id", "second", "--initial", "0"},
		{"wait", "change", "--id=", "--capture-initial"},
		{"wait", "stable", "--active", "--rect", "0,0,1,1"},
		{"wait", "stable", "--id", "first", "--window", "Editor"},
		{"wait", "settle", "--active", "--rect", "0,0,1,1"},
		{"wait", "settle", "--active", "--id", "first"},
	} {
		cmd := screenTestRoot(func(context.Context) (*perfuncted.Session, error) {
			t.Fatal("opened session for", args)
			return nil, nil
		})
		cmd.SetArgs(args)
		cmd.SilenceUsage = true
		if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, perfuncted.ErrInvalidArgument) {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

func TestWindowHashStopsOnLostTarget(t *testing.T) {
	original := window.Info{NativeID: "first", Title: "Editor", Active: true, W: 3, H: 2}
	other := original
	other.NativeID = "second"
	mgr := &pftest.Manager{Lists: [][]window.Info{{original}}}
	calls := 0
	sc := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
		calls++
		mgr.Lists[0] = []window.Info{other}
		return image.NewRGBA(image.Rect(0, 0, 3, 2)), nil
	}}
	for _, name := range []string{"change", "stable", "settle"} {
		mgr.Lists[0] = []window.Info{original}
		calls = 0
		cmd := screenTestRoot(func(context.Context) (*perfuncted.Session, error) { return pftest.New(sc, nil, mgr, nil), nil })
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SilenceUsage = true
		args := []string{"wait", name, "--active", "--timeout", "1s"}
		if name != "settle" {
			args = append(args, "--initial", "0")
		}
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, perfuncted.ErrWindowNotFound) || out.Len() != 0 || calls != 1 {
			t.Fatalf("%s output=%q grabs=%d err=%v", name, out.String(), calls, err)
		}
	}
}
