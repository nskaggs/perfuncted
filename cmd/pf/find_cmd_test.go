package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
)

// A failed capture is never evidence of a match, change, or settled state.
// These paths must propagate the original screenshot failure without retries
// that could falsely transform an unavailable frame into a successful sample.
func TestFindCommandsPropagateCaptureFailureWithoutPublishingHashes(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"wait for", []string{"wait", "hash", "--rect", "0,0,8,8", "0x1234", "--poll", "1ms", "--timeout", "200ms"}},
		{"wait for change", []string{"wait", "change", "--rect", "0,0,8,8", "--initial", "0x1234", "--poll", "1ms", "--timeout", "200ms"}},
		{"wait for stable", []string{"wait", "stable", "--rect", "0,0,8,8", "--stable", "2", "--poll", "1ms", "--timeout", "200ms"}},
		{"scan for", []string{"wait", "match", "0,0,8,8=0x1234", "--poll", "1ms", "--timeout", "200ms"}},
		{"visible change initial", []string{"wait", "visible-change", "--rect", "0,0,8,8", "--poll", "1ms", "--timeout", "200ms"}},
		{"find color", []string{"find", "color", "--rect", "0,0,8,8", "0c2238"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens, frames := 0, 0
			stdout, stderr, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return pftest.New(&pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) { frames++; return nil, os.ErrPermission }}, nil, nil, nil), nil
				}
			})
			if opens != 1 || frames != 1 || code == 0 || stdout != "" || !strings.Contains(stderr, "permission denied") {
				t.Fatalf("failed capture args=%v opens=%d frames=%d code=%d stdout=%q stderr=%q", tc.args, opens, frames, code, stdout, stderr)
			}
		})
	}
}

// CLI rectangle parsing must reject malformed regions before performing any
// screen reads, regardless of which find operation the caller selected.
func TestFindCommandsRejectMalformedRectangleBeforeCapture(t *testing.T) {
	for _, args := range [][]string{
		{"wait", "hash", "0x1234", "--rect", "invalid"},
		{"wait", "change", "--initial", "0x1234", "--rect", "invalid"},
		{"wait", "stable", "--rect", "invalid"},
		{"wait", "visible-change", "--rect", "invalid"},
		{"find", "color", "0c2238", "--rect", "invalid"},
		{"wait", "match", "invalid=1234"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			opens, frames := 0, 0
			stdout, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return pftest.New(&pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) { frames++; return nil, os.ErrPermission }}, nil, nil, nil), nil
				}
			})
			if opens != 0 || frames != 0 || code == 0 || stdout != "" || stderr == "" || strings.Contains(stderr, "permission denied") {
				t.Fatalf("malformed rect args=%v opens=%d frames=%d code=%d stdout=%q stderr=%q", args, opens, frames, code, stdout, stderr)
			}
		})
	}
}

func TestFindColorRequiresAnExplicitSearchRegion(t *testing.T) {
	for _, extra := range [][]string{nil, {"--rect="}, {"--rect", "0,0,0,0"}} {
		args := append([]string{"find", "color", "0c2238"}, extra...)
		opens := 0
		stdout, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				opens++
				return nil, errors.New("unexpected session open")
			}
		})
		if opens != 0 || code == 0 || stdout != "" || !strings.Contains(stderr, "rect") {
			t.Fatalf("args=%v opens=%d code=%d stdout=%q stderr=%q", args, opens, code, stdout, stderr)
		}
	}
}

func TestFindColorSavedPNG(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 4, 2))
	frame.SetGray(2, 1, color.Gray{Y: 254})
	frame.SetGray(3, 1, color.Gray{Y: 255})
	path := writeTemplatePNG(t, frame)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
		err  error
	}{
		{name: "file", args: []string{"ffffff", "--image", path}, want: "3,1\n"},
		{name: "stdin with tolerance", args: []string{"ffffff", "--image", "-", "--tolerance", "1"}, want: "2,1\n"},
		{name: "no match", args: []string{"ff0000", "--image", path}, err: find.ErrNotFound},
		{name: "PNG region", args: []string{"ffffff", "--image", "-", "--rect", "3,1,4,2", "--tolerance", "1"}, want: "3,1\n"},
		{name: "PNG region misses match", args: []string{"ffffff", "--image", path, "--rect", "0,0,3,2"}, err: find.ErrNotFound},
		{name: "PNG region outside image", args: []string{"ffffff", "--image", path, "--rect", "0,0,5,2"}},
		{name: "live wait and PNG", args: []string{"ffffff", "--image", path, "--until", "present"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := findColorCmd(func(context.Context) (*perfuncted.Session, error) {
				t.Fatal("finding a color in a PNG opened a desktop session")
				return nil, nil
			}, nil)
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs(tc.args)
			cmd.SetIn(bytes.NewReader(data))
			var out bytes.Buffer
			cmd.SetOut(&out)
			err := cmd.ExecuteContext(t.Context())
			if out.String() != tc.want || (err == nil) != (tc.want != "") || (tc.err != nil && !errors.Is(err, tc.err)) {
				t.Fatalf("output %q, err %v, want %q and %v", out.String(), err, tc.want, tc.err)
			}
		})
	}
}

// Invalid timing controls must fail before the desktop session opens.
func TestFindCommandsRejectInvalidTimingBeforeScreenshot(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"wait hash invalid poll", []string{"wait", "hash", "0x12", "--poll", "invalid"}},
		{"wait hash invalid timeout", []string{"wait", "hash", "0x12", "--timeout", "invalid"}},
		{"wait change invalid poll", []string{"wait", "change", "--initial", "0x12", "--poll", "invalid"}},
		{"wait change explicit false", []string{"wait", "change", "--capture-initial=false"}},
		{"wait change invalid timeout", []string{"wait", "change", "--initial", "0x12", "--timeout", "invalid"}},
		{"stable wait invalid poll", []string{"wait", "stable", "--poll", "invalid"}},
		{"stable wait invalid timeout", []string{"wait", "stable", "--timeout", "invalid"}},
		{"scan invalid poll", []string{"wait", "match", "0,0,8,8=0x12", "--poll", "invalid"}},
		{"scan invalid timeout", []string{"wait", "match", "0,0,8,8=0x12", "--timeout", "invalid"}},
		{"visible wait invalid poll", []string{"wait", "visible-change", "--poll", "invalid"}},
		{"visible wait invalid timeout", []string{"wait", "visible-change", "--timeout", "invalid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens, grabs := 0, 0
			stdout, stderr, exit := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return pftest.New(&pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
						grabs++
						return pftest.SolidImage(8, 8, color.RGBA{A: 255}), nil
					}}, nil, nil, nil), nil
				}
			})
			if opens != 0 || grabs != 0 || exit == 0 || stdout != "" || stderr == "" {
				t.Fatalf("invalid timing %v opens=%d grabs=%d exit=%d stdout=%q stderr=%q", tc.args, opens, grabs, exit, stdout, stderr)
			}
		})
	}
}

// Capture-initial is an actual screenshot authorization, not a zero-hash
// fallback. Failed initial capture must not proceed to poll or print a hash.
func TestFindChangeCaptureInitialFailureDoesNotPretendToObserveChange(t *testing.T) {
	frames := 0
	stdout, stderr, exit := captureRunIO(t, []string{"wait", "change", "--capture-initial", "--rect", "0,0,8,8", "--poll", "1ms"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(&pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) { frames++; return nil, os.ErrPermission }}, nil, nil, nil), nil
		}
	})
	if exit == 0 || stdout != "" || !strings.Contains(stderr, "permission denied") || frames != 1 {
		t.Fatalf("initial capture failure acknowledged: exit=%d stdout=%q stderr=%q frames=%d", exit, stdout, stderr, frames)
	}
}

// Every find command needs a real session before it can observe screen data.
// A failed open must never be converted to a successful match, pixel, or hash;
// retrying a failed open within the command would also duplicate authorization.
func TestFindCommandsRejectFailedSessionOpenWithoutPublishingResults(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"wait for", []string{"wait", "hash", "0x12"}},
		{"wait for change", []string{"wait", "change", "--initial", "0x12"}},
		{"wait for change capture", []string{"wait", "change", "--capture-initial"}},
		{"wait for change default capture", []string{"wait", "change"}},
		{"wait for no change", []string{"wait", "stable"}},
		{"scan for", []string{"wait", "match", "0,0,8,8=0x12"}},
		{"wait for visible change", []string{"wait", "visible-change"}},
		{"color", []string{"find", "color", "0c2238", "--rect", "0,0,8,8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			failure := errors.New("synthetic session authorization refused")
			stdout, stderr, exit := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { attempts++; return nil, failure }
			})
			if attempts != 1 || exit == 0 || !strings.Contains(stderr, failure.Error()) || stdout != "" {
				t.Fatalf("failed find session args=%v attempts=%d exit=%d stdout=%q stderr=%q", tc.args, attempts, exit, stdout, stderr)
			}
		})
	}
}

// The visual-change command has two independent polling stages: first find
// a changed frame, then optionally ensure that it settles. A failure in
// either stage must not publish a partial success or silently keep polling.
func TestFindVisibleChangeDoesNotPublishPartialHashAfterLateCaptureFailure(t *testing.T) {
	before := pftest.SolidImage(8, 8, color.RGBA{R: 1, A: 255})
	after := pftest.SolidImage(8, 8, color.RGBA{G: 1, A: 255})
	for _, tc := range []struct {
		name      string
		frames    []image.Image
		stable    string
		wantReads int
	}{
		{"change observation denied", []image.Image{before}, "1", 2},
		{"stabilization denied after observed change", []image.Image{before, after}, "3", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			stdout, stderr, exit := captureRunIO(t, []string{"wait", "visible-change", "--rect", "0,0,8,8", "--stable", tc.stable, "--poll", "1ms", "--timeout", "200ms"}, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(&pftest.Screenshotter{GrabFunc: func(_ context.Context, _ image.Rectangle) (image.Image, error) {
						reads++
						if reads <= len(tc.frames) {
							return tc.frames[reads-1], nil
						}
						return nil, os.ErrPermission
					}}, nil, nil, nil), nil
				}
			})
			if exit == 0 || stdout != "" || !strings.Contains(stderr, "permission denied") || reads != tc.wantReads {
				t.Fatalf("late denied frame accepted: exit=%d stdout=%q stderr=%q reads=%d want=%d", exit, stdout, stderr, reads, tc.wantReads)
			}
		})
	}
}

func TestVisualWaitCountsConsecutiveCaptures(t *testing.T) {
	before := pftest.SolidImage(8, 8, color.RGBA{R: 255, A: 255})
	transition := pftest.SolidImage(8, 8, color.RGBA{G: 255, A: 255})
	after := pftest.SolidImage(8, 8, color.RGBA{B: 255, A: 255})
	loading := slices.Repeat([]image.Image{transition}, 8)
	ready := slices.Repeat([]image.Image{after}, 10)
	for _, tc := range []struct {
		command, stable string
		frames          []image.Image
	}{
		{"visible-change", "2", []image.Image{before, after, after}},
		{"visible-change", "3", []image.Image{before, transition, transition, after, after, after}},
		{"visible-change", "010", slices.Concat([]image.Image{before}, loading, ready)},
		{"stable", "010", slices.Concat(loading, ready)},
	} {
		reads := 0
		args := []string{"wait", tc.command, "--rect", "0,0,8,8", "--poll", "1ms", "--stable", tc.stable}
		stdout, stderr, exit := captureRunIO(t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
					if reads == len(tc.frames) {
						return nil, io.ErrUnexpectedEOF
					}
					reads++
					return tc.frames[reads-1], nil
				}}, nil, nil, nil), nil
			}
		})
		want := fmt.Sprintf("0x%08x\n", find.PixelHash(after, nil))
		if exit != 0 || stdout != want || reads != len(tc.frames) {
			t.Errorf("%v reads=%d exit=%d stdout=%q stderr=%q want %q", args, reads, exit, stdout, stderr, want)
		}
	}
}

func TestFindImageAllCLI(t *testing.T) {
	ref := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	ref.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	src := image.NewNRGBA(image.Rect(0, 0, 3, 1))
	src.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	src.SetNRGBA(2, 0, color.NRGBA{R: 255, A: 255})
	path := writeTemplatePNG(t, ref)
	session := perfuncted.NewSessionForTesting(&verifiedTemplateTestScreenshotter{Screenshotter: &pftest.Screenshotter{Frames: []image.Image{src}}}, nil, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	opens := 0
	output, stderr, code := captureRunIO(t, []string{"find", "image", path, "--rect", "0,0,3,1", "--all", "--confidence", "1"}, templateCommandOpener(session, &opens))
	if code != 0 || opens != 1 || strings.Count(output, "match x=") != 2 || !strings.Contains(output, "match x=0") || !strings.Contains(output, "match x=2") {
		t.Fatalf("code=%d opens=%d out=%q err=%q", code, opens, output, stderr)
	}
	for _, args := range [][]string{
		{"find", "image", path, "--rect", "0,0,3,1", "--all", "--max-results", "0"},
		{"find", "image", path, "--rect", "0,0,3,1", "--all", "--until", "absent"},
		{"find", "image", path, "--rect", "0,0,3,1", "--until", "maybe"},
		{"find", "image", path, "--rect", "0,0,3,1", "--all", "--max-results", "65"},
		{"find", "image", path, "--rect", "0,0,3,1", "--all", "--max-results", "065"},
		{"find", "image", path, "--rect", "0,0,3,1", "--max-results", "2"},
	} {
		before := opens
		out, _, code := captureRunIO(t, args, templateCommandOpener(session, &opens))
		if code == 0 || opens != before || out != "" {
			t.Fatalf("args=%v code=%d opens=%d out=%q", args, code, opens, out)
		}
	}
}

type templateFailWriter struct{}

func (templateFailWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestFindImageAllCLIErrorPaths(t *testing.T) {
	ref := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	ref.SetNRGBA(0, 0, color.NRGBA{A: 255, R: 255})
	frame := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	frame.SetNRGBA(0, 0, color.NRGBA{A: 255, R: 255})
	path := writeTemplatePNG(t, ref)
	session := perfuncted.NewSessionForTesting(&verifiedTemplateTestScreenshotter{Screenshotter: &pftest.Screenshotter{Frames: []image.Image{frame}}}, nil, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	for _, args := range [][]string{
		{"find", "image", path, "--rect", "0,0,1,1", "--timeout", "invalid"},
	} {
		opens := 0
		_, _, code := captureRunIO(t, args, templateCommandOpener(session, &opens))
		if code == 0 || opens != 0 {
			t.Fatalf("args=%v code=%d opens=%d", args, code, opens)
		}
	}
	noSession := func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) { return nil, os.ErrPermission }
	}
	_, _, code := captureRunIO(t, []string{"find", "image", path, "--rect", "0,0,1,1", "--all"}, noSession)
	if code == 0 {
		t.Fatal("open error swallowed")
	}
	missing := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil)
	t.Cleanup(func() { _ = missing.Close() })
	opens := 0
	out, _, code := captureRunIO(t, []string{"find", "image", path, "--rect", "0,0,1,1", "--all"}, templateCommandOpener(missing, &opens))
	if code == 0 || out != "" {
		t.Fatalf("all error code=%d out=%q", code, out)
	}
	cmd := findTemplateCmd(func(context.Context) (*perfuncted.Session, error) { return session, nil }, nil)
	cmd.SetArgs([]string{path, "--rect", "0,0,1,1", "--all"})
	cmd.SetOut(templateFailWriter{})
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("write error=%v", err)
	}
}

func writeTemplatePNG(t *testing.T, img image.Image) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "template.png")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, img); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func templateCommandOpener(session *perfuncted.Session, calls *int) cliOpenFactory {
	return func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			(*calls)++
			return session, nil
		}
	}
}

type verifiedTemplateTestScreenshotter struct {
	*pftest.Screenshotter
}

func (s *verifiedTemplateTestScreenshotter) GrabVerified(ctx context.Context, rect image.Rectangle) (find.VerifiedTemplateCapture, error) {
	img, err := s.Grab(ctx, rect)
	if err != nil {
		return find.VerifiedTemplateCapture{}, err
	}
	return find.VerifiedTemplateCapture{Image: img, DesktopRect: rect, PixelScale: 1}, nil
}

func TestFindImageSavedPNG(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 4, 2))
	frame.SetGray(1, 0, color.Gray{Y: 255})
	frame.SetGray(3, 1, color.Gray{Y: 255})
	source := writeTemplatePNG(t, frame)
	white := writeTemplatePNG(t, frame.SubImage(image.Rect(1, 0, 2, 1)))
	other := image.NewGray(image.Rect(0, 0, 1, 1))
	other.SetGray(0, 0, color.Gray{Y: 128})
	gray := writeTemplatePNG(t, other)
	const first = "match x=1 y=0 width=1 height=1 confidence=1.000000"
	for _, tc := range []struct {
		args []string
		want string
		fail bool
	}{
		{[]string{white}, first + " coordinates=image-pixels\n", false},
		{[]string{gray, white}, first + " template=2 coordinates=image-pixels\n", false},
		{[]string{white, "--all"}, first + " coordinates=image-pixels\nmatch x=3 y=1 width=1 height=1 confidence=1.000000 coordinates=image-pixels\n", false},
		{[]string{gray, "--all"}, "", false},
		{[]string{gray}, "", true},
		{[]string{white, "--until", "present"}, "", true},
		{[]string{white, "--rect", "2,1,4,2"}, "match x=3 y=1 width=1 height=1 confidence=1.000000 coordinates=image-pixels\n", false},
		{[]string{gray, white, "--rect", "2,1,4,2"}, "match x=3 y=1 width=1 height=1 confidence=1.000000 template=2 coordinates=image-pixels\n", false},
		{[]string{white, "--all", "--rect", "2,1,4,2"}, "match x=3 y=1 width=1 height=1 confidence=1.000000 coordinates=image-pixels\n", false},
		{[]string{white, "--rect", "-1,0,2,1"}, "", true},
	} {
		opens := 0
		args := append([]string{"find", "image", "--image", source}, tc.args...)
		out, stderr, code := captureRunIO(t, args, templateCommandOpener(nil, &opens))
		if opens != 0 || out != tc.want || (code != 0) != tc.fail {
			t.Fatalf("%v: %d opens, code %d, %q %q", tc.args, opens, code, out, stderr)
		}
	}
}

func TestFindImagePNGFromStdin(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 4, 2))
	frame.SetGray(2, 1, color.Gray{Y: 255})
	template := writeTemplatePNG(t, frame.SubImage(image.Rect(2, 1, 3, 2)))
	var source bytes.Buffer
	if err := png.Encode(&source, frame); err != nil {
		t.Fatal(err)
	}
	open := func(context.Context) (*perfuncted.Session, error) {
		t.Fatal("stdin PNG search opened desktop")
		return nil, nil
	}
	for _, tc := range []struct {
		name string
		in   io.Reader
		want string
	}{
		{"valid", bytes.NewReader(source.Bytes()), "match x=2 y=1 width=1 height=1 confidence=1.000000 coordinates=image-pixels\n"},
		{"no EOF required", io.MultiReader(bytes.NewReader(source.Bytes()), iotest.ErrReader(errors.New("read beyond PNG"))), "match x=2 y=1 width=1 height=1 confidence=1.000000 coordinates=image-pixels\n"},
		{"truncated", bytes.NewReader(source.Bytes()[:24]), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := findTemplateCmd(open, nil)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetIn(tc.in)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{template, "--image", "-", "--confidence", "1"})
			err := cmd.ExecuteContext(t.Context())
			if out.String() != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("output %q, err %v, want %q", out.String(), err, tc.want)
			}
		})
	}
}

func TestFindImageStdinDeadline(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	template := writeTemplatePNG(t, image.NewGray(image.Rect(0, 0, 1, 1)))
	cmd := findTemplateCmd(func(context.Context) (*perfuncted.Session, error) {
		t.Error("stdin PNG search opened desktop")
		return nil, errors.New("unexpected desktop startup")
	}, nil)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetIn(r)
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{template, "--image", "-", "--timeout", "20ms"})
	result := make(chan error, 1)
	go func() { result <- cmd.ExecuteContext(t.Context()) }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want stdin deadline, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("source read did not stop while the pipe writer stayed open")
	}
}

func TestFindImageAlternatives(t *testing.T) {
	blank := image.NewRGBA(image.Rect(0, 0, 2, 1))
	second := image.NewRGBA(blank.Bounds())
	second.Set(0, 0, color.White)
	both := image.NewRGBA(blank.Bounds())
	both.Set(0, 0, color.White)
	both.Set(1, 0, color.RGBA{R: 255, A: 255})
	red := writeTemplatePNG(t, both.SubImage(image.Rect(1, 0, 2, 1)))
	white := writeTemplatePNG(t, both.SubImage(image.Rect(0, 0, 1, 1)))
	for _, tc := range []struct {
		until  string
		frames []image.Image
		want   string
	}{
		{"present", []image.Image{blank, second}, "match x=0 y=0 width=1 height=1 confidence=1.000000 template=2\n"},
		{"", []image.Image{both}, "match x=1 y=0 width=1 height=1 confidence=1.000000 template=1\n"},
		{"absent", []image.Image{second, blank}, ""},
		{"absent", nil, ""},
	} {
		synctest.Test(t, func(t *testing.T) {
			captures, opens := 0, 0
			sc := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
				captures++
				if captures > len(tc.frames) {
					return nil, find.ErrNotFound
				}
				return tc.frames[captures-1], nil
			}}
			args := []string{"find", "image", red, white, "--rect", "0,0,2,1"}
			if tc.until != "" {
				args = append(args, "--until", tc.until)
			}
			session := pftest.New(&verifiedTemplateTestScreenshotter{sc}, nil, nil, nil)
			out, stderr, code := captureRunIO(t, args, templateCommandOpener(session, &opens))
			if opens != 1 || captures != max(1, len(tc.frames)) || out != tc.want || (code == 0) != (tc.frames != nil) {
				t.Fatalf("%s: %d opens, %d captures, code %d, %q %q", tc.until, opens, captures, code, out, stderr)
			}
		})
	}
}

func TestFindImageUntil(t *testing.T) {
	blank := image.NewRGBA(image.Rect(0, 0, 2, 2))
	marked := image.NewRGBA(blank.Bounds())
	marked.Set(1, 1, color.White)
	path := writeTemplatePNG(t, marked.SubImage(image.Rect(1, 1, 2, 2)))
	for _, tc := range []struct {
		until   string
		frames  []image.Image
		failure error
		want    string
	}{
		{"present", []image.Image{blank, marked}, nil, "match x=1 y=1 width=1 height=1 confidence=1.000000\n"},
		{"absent", []image.Image{marked, blank}, nil, ""},
		{"absent", []image.Image{marked}, context.DeadlineExceeded, ""},
		{"absent", nil, find.ErrNotFound, ""},
	} {
		synctest.Test(t, func(t *testing.T) {
			captures, opens := 0, 0
			sc := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
				captures++
				if len(tc.frames) == 0 {
					return nil, tc.failure
				}
				return tc.frames[min(captures, len(tc.frames))-1], nil
			}}
			session := pftest.New(&verifiedTemplateTestScreenshotter{sc}, nil, nil, nil)
			out, stderr, code := captureRunIO(t, []string{"find", "image", path, "--rect", "0,0,2,2", "--until", tc.until, "--timeout", "1s"}, templateCommandOpener(session, &opens))
			if opens != 1 || out != tc.want || (code == 0) != (tc.failure == nil) ||
				tc.failure == nil && captures != 2 || tc.failure != nil && !strings.Contains(stderr, tc.failure.Error()) ||
				len(tc.frames) == 0 && captures != 1 {
				t.Fatalf("%s: %d opens, %d captures, code %d, %q %q", tc.until, opens, captures, code, out, stderr)
			}
		})
	}
}

func TestFindImageCommandLocatesPNGAndPrintsDesktopScore(t *testing.T) {
	template := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	template.SetNRGBA(0, 0, color.NRGBA{R: 20, G: 30, B: 40, A: 255})
	template.SetNRGBA(1, 0, color.NRGBA{R: 60, G: 70, B: 80, A: 255})
	template.SetNRGBA(0, 1, color.NRGBA{R: 90, G: 100, B: 110, A: 255})
	template.SetNRGBA(1, 1, color.NRGBA{R: 120, G: 130, B: 140, A: 255})
	frame := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			frame.SetNRGBA(3+x, 4+y, template.NRGBAAt(x, y))
		}
	}
	path := writeTemplatePNG(t, template)
	session := perfuncted.NewSessionForTesting(&verifiedTemplateTestScreenshotter{Screenshotter: &pftest.Screenshotter{Frames: []image.Image{frame}}}, nil, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	calls := 0
	out, stderr, code := captureRunIO(t, []string{
		"find", "image", path, "--rect", "0,0,8,8", "--confidence", "0.95",
	}, templateCommandOpener(session, &calls))
	if code != 0 || calls != 1 || !strings.Contains(out, "match x=3 y=4 width=2 height=2 confidence=1.000000") {
		t.Fatalf("find image failed: code=%d opens=%d stdout=%q stderr=%q", code, calls, out, stderr)
	}
}

func TestFindImageCommandDecodesAndValidatesBeforeOpeningSession(t *testing.T) {
	validTemplate := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	validTemplate.SetNRGBA(0, 0, color.NRGBA{R: 10, A: 255})
	validPath := writeTemplatePNG(t, validTemplate)
	transparent := writeTemplatePNG(t, image.NewNRGBA(image.Rect(0, 0, 2, 2)))
	faint := image.NewNRGBA64(image.Rect(0, 0, 1, 1))
	faint.SetNRGBA64(0, 0, color.NRGBA64{A: 255})
	faintPath := writeTemplatePNG(t, faint)
	invalidPath := filepath.Join(t.TempDir(), "invalid.png")
	if err := os.WriteFile(invalidPath, []byte("not a png"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "bad PNG", args: []string{"find", "image", invalidPath, "--rect", "0,0,8,8"}},
		{name: "bad source", args: []string{"find", "image", validPath, "--image", invalidPath}},
		{name: "empty source", args: []string{"find", "image", validPath, "--image="}},
		{name: "missing source", args: []string{"find", "image", validPath}},
		{name: "transparent PNG", args: []string{"find", "image", transparent, "--rect", "0,0,8,8"}},
		{name: "transparent at eight bits", args: []string{"find", "image", faintPath, "--rect", "0,0,8,8", "--all"}},
		{name: "low confidence", args: []string{"find", "image", validPath, "--rect", "0,0,8,8", "--confidence", "-0.1"}},
		{name: "high confidence", args: []string{"find", "image", validPath, "--rect", "0,0,8,8", "--confidence", "1.1"}},
		{name: "NaN confidence", args: []string{"find", "image", validPath, "--rect", "0,0,8,8", "--confidence", "NaN"}},
		{name: "infinite confidence", args: []string{"find", "image", validPath, "--rect", "0,0,8,8", "--confidence", "+Inf"}},
		{name: "invalid rect", args: []string{"find", "image", validPath, "--rect", "bad"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil)
			t.Cleanup(func() { _ = session.Close() })
			calls := 0
			out, stderr, code := captureRunIO(t, tc.args, templateCommandOpener(session, &calls))
			if code == 0 || stderr == "" || calls != 0 || strings.Contains(out, "match x=") {
				t.Fatalf("invalid invocation reached session or printed match: code=%d opens=%d stdout=%q stderr=%q", code, calls, out, stderr)
			}
		})
	}
}

func TestTemplatePNGAcceptsLastPixelWithMinimumWeight(t *testing.T) {
	mask := image.NewNRGBA64(image.Rect(0, 0, 2, 2))
	mask.SetNRGBA64(1, 1, color.NRGBA64{A: 256})
	if _, err := decodeTemplatePNG(writeTemplatePNG(t, mask)); err != nil {
		t.Fatal(err)
	}
}

func TestFindImageCommandUsesSemiTransparentPNGMaskWeight(t *testing.T) {
	template := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	template.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	template.SetNRGBA(1, 0, color.NRGBA{G: 255, A: 128})
	frame := image.NewRGBA(image.Rect(0, 0, 2, 1))
	frame.SetRGBA(0, 0, color.RGBA{R: 255, A: 255})
	frame.SetRGBA(1, 0, color.RGBA{G: 205, A: 255})
	path := writeTemplatePNG(t, template)
	session := perfuncted.NewSessionForTesting(&verifiedTemplateTestScreenshotter{Screenshotter: &pftest.Screenshotter{Frames: []image.Image{frame}}}, nil, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	calls := 0
	out, stderr, code := captureRunIO(t, []string{
		"find", "image", path, "--rect", "0,0,2,1", "--confidence", "0.97",
	}, templateCommandOpener(session, &calls))
	wantScore := 1 - float64(128*50)/float64((255+128)*3*255)
	wantScoreText := fmt.Sprintf("confidence=%.6f", wantScore)
	if code != 0 || calls != 1 || !strings.Contains(out, wantScoreText) {
		t.Fatalf("semi-transparent PNG match: code=%d opens=%d stdout=%q stderr=%q want score %s", code, calls, out, stderr, wantScoreText)
	}
}

func TestFindImageCommandRejectsOversizedPNGBeforeOpeningSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oversized.png")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxFindPNGBytes + 1); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	session := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	calls := 0
	out, stderr, code := captureRunIO(t, []string{
		"find", "image", path, "--rect", "0,0,8,8",
	}, templateCommandOpener(session, &calls))
	if code == 0 || calls != 0 || !strings.Contains(stderr, "exceeds") || strings.Contains(out, "match x=") {
		t.Fatalf("oversized template was not rejected before session open: code=%d opens=%d stdout=%q stderr=%q", code, calls, out, stderr)
	}
}

func TestFindImageCommandRejectsPNGPixelLimitBeforeOpeningSession(t *testing.T) {
	template := image.NewNRGBA(image.Rect(0, 0, 2049, 1024))
	path := writeTemplatePNG(t, template)
	session := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	calls := 0
	out, stderr, code := captureRunIO(t, []string{
		"find", "image", path, "--rect", "0,0,8,8",
	}, templateCommandOpener(session, &calls))
	if code == 0 || calls != 0 || !strings.Contains(stderr, "dimensions") || strings.Contains(out, "match x=") {
		t.Fatalf("oversized PNG dimensions reached session open: code=%d opens=%d stdout=%q stderr=%q", code, calls, out, stderr)
	}
}

func TestFindImageCommandPropagatesCaptureFailureWithoutCoordinates(t *testing.T) {
	template := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	template.SetNRGBA(0, 0, color.NRGBA{R: 20, A: 255})
	path := writeTemplatePNG(t, template)
	session := perfuncted.NewSessionForTesting(&verifiedTemplateTestScreenshotter{Screenshotter: &pftest.Screenshotter{Err: os.ErrPermission}}, nil, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	calls := 0
	out, stderr, code := captureRunIO(t, []string{
		"find", "image", path, "--rect", "0,0,8,8",
	}, templateCommandOpener(session, &calls))
	if code == 0 || calls != 1 || strings.Contains(out, "match x=") || !strings.Contains(stderr, "permission denied") {
		t.Fatalf("capture failure was hidden: code=%d opens=%d stdout=%q stderr=%q", code, calls, out, stderr)
	}
}

func TestFindImageCommandPreservesNotFoundError(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 8, 8))
	source := writeTemplatePNG(t, frame)
	for _, tc := range []struct {
		width int
		want  string
	}{
		{1, "confidence below 0.9900"},
		{9, "reference image larger than screenshot"},
	} {
		template := image.NewGray(image.Rect(0, 0, tc.width, 1))
		template.SetGray(0, 0, color.Gray{Y: 255})
		path := writeTemplatePNG(t, template)
		for _, flag := range []string{"--rect", "--image"} {
			value, wantCalls := "0,0,8,8", 1
			if flag == "--image" {
				value, wantCalls = source, 0
			}
			session := pftest.New(&verifiedTemplateTestScreenshotter{&pftest.Screenshotter{Frames: []image.Image{frame}}}, nil, nil, nil)
			calls := 0
			args := []string{"find", "image", path, flag, value, "--confidence", "0.99"}
			out, stderr, code := captureRunIO(t, args, templateCommandOpener(session, &calls))
			_ = session.Close()
			if code == 0 || calls != wantCalls || out != "" || !strings.Contains(stderr, find.ErrNotFound.Error()) || !strings.Contains(stderr, tc.want) {
				t.Fatalf("%s: want %q, code=%d opens=%d stdout=%q stderr=%q", flag, tc.want, code, calls, out, stderr)
			}
		}
	}
}

type commandTextRecognizer struct{ words []find.OCRWord }

func (*commandTextRecognizer) Name() string     { return "fixture" }
func (*commandTextRecognizer) Language() string { return "eng" }
func (r *commandTextRecognizer) Recognize(context.Context, image.Image) ([]find.OCRWord, error) {
	return r.words, nil
}

func TestFindCommandsHonorLongCaptureTimeout(t *testing.T) {
	frame := pftest.SolidImage(2, 2, color.RGBA{R: 33, A: 255})
	path := writeTemplatePNG(t, frame)
	open := func(context.Context) (*perfuncted.Session, error) {
		screen := &pftest.Screenshotter{GrabFunc: func(ctx context.Context, _ image.Rectangle) (image.Image, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(31 * time.Second):
				return frame, nil
			}
		}}
		return pftest.New(&verifiedTemplateTestScreenshotter{Screenshotter: screen}, nil, nil, nil), nil
	}
	for _, mode := range []string{"image", "image --all", "text"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cmd := findTemplateCmd(open, nil)
				args := []string{path}
				switch mode {
				case "image --all":
					args = append(args, "--all")
				case "text":
					cmd = findTextCmd(open, func(context.Context, string, string) (find.OCRRecognizer, error) {
						return &commandTextRecognizer{words: []find.OCRWord{{Text: "Ready", PixelRect: frame.Bounds()}}}, nil
					}, nil)
					args = []string{"Ready", "--provider", "tesseract"}
				}
				var out bytes.Buffer
				cmd.SilenceUsage, cmd.SilenceErrors = true, true
				cmd.SetOut(&out)
				cmd.SetArgs(append(args, "--rect", "0,0,2,2", "--timeout", "40s"))
				if err := cmd.ExecuteContext(t.Context()); err != nil || !strings.HasPrefix(out.String(), "match ") {
					t.Fatalf("got %q, %v", out.String(), err)
				}
			})
		})
	}
}

func TestFindTextCLIJSONUsesDefaultProviderAndScreenCoordinates(t *testing.T) {
	region := image.Rect(0, 0, 4, 2)
	frame := image.NewNRGBA(image.Rect(0, 0, 4, 2))
	provider := &commandTextRecognizer{words: []find.OCRWord{
		{Text: "Continue", PixelRect: image.Rect(0, 0, 2, 1), Page: 1, Block: 1, Paragraph: 1, Line: 1, Word: 1},
		{Text: "Continue", PixelRect: image.Rect(2, 1, 4, 2), Page: 1, Block: 1, Paragraph: 1, Line: 2, Word: 1},
	}}
	session := perfuncted.NewSessionForTesting(&verifiedTemplateTestScreenshotter{Screenshotter: &pftest.Screenshotter{Frames: []image.Image{frame}}}, nil, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	openCalls := 0
	open := func(context.Context) (*perfuncted.Session, error) { openCalls++; return session, nil }
	factory := func(_ context.Context, executable, language string) (find.OCRRecognizer, error) {
		if executable != "" || language != "eng" {
			t.Fatalf("factory executable=%q language=%q", executable, language)
		}
		return provider, nil
	}
	cmd := findTextCmd(open, factory, nil)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"Continue", "--rect", "0,0,4,2", "--json"})
	var output bytes.Buffer
	cmd.SetOut(&output)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var got find.TextResult
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("JSON %q: %v", output.String(), err)
	}
	if openCalls != 1 || got.Provider != "fixture" || got.SourceRect != region || len(got.Matches) != 2 || got.Matches[0].Rect != image.Rect(0, 0, 2, 1) || got.Matches[1].Rect != image.Rect(2, 1, 4, 2) {
		t.Fatalf("openCalls=%d result=%+v", openCalls, got)
	}
}

func TestFindTextSavedPNG(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 8, 4))
	path := writeTemplatePNG(t, frame)
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	box := image.Rect(2, 1, 6, 3)
	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := findTextCmd(func(context.Context) (*perfuncted.Session, error) {
			t.Fatal("image search opened desktop")
			return nil, nil
		}, func(context.Context, string, string) (find.OCRRecognizer, error) {
			return &commandTextRecognizer{words: []find.OCRWord{{Text: "Ready", PixelRect: box}}}, nil
		}, nil)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetIn(bytes.NewReader(source))
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs(append([]string{"ready", "--match", "normalize-case", "--provider", "tesseract"}, args...))
		err := cmd.ExecuteContext(t.Context())
		return out.String(), err
	}
	raw, err := run("--image", path, "--json")
	var got find.TextResult
	if err != nil || json.Unmarshal([]byte(raw), &got) != nil || got.CoordinateSpace != "image-pixels" || got.SourceRect != frame.Bounds() || len(got.Matches) != 1 || got.Matches[0].Rect != box || got.Matches[0].PixelRect != box {
		t.Fatalf("image match %q, %v", raw, err)
	}
	if fromStdin, err := run("--image", "-", "--json"); err != nil || fromStdin != raw {
		t.Fatalf("stdin image match %q, %v, want %q", fromStdin, err, raw)
	}
	if text, err := run("--image", path, "--max-results", "009"); err != nil || !strings.Contains(text, "image-pixels") || !strings.Contains(text, "x=2 y=1") {
		t.Fatalf("plain image match %q, %v", text, err)
	}
	region := image.Rect(1, 1, 8, 4)
	cropped, err := run("--image", path, "--rect", "1,1,8,4", "--json")
	got = find.TextResult{}
	shifted := box.Add(region.Min)
	if err != nil || json.Unmarshal([]byte(cropped), &got) != nil || got.CoordinateSpace != "image-pixels" || got.SourceRect != region || len(got.Matches) != 1 || got.Matches[0].Rect != shifted || got.Matches[0].PixelRect != shifted {
		t.Fatalf("region match %q, %v", cropped, err)
	}
	wide := writeTemplatePNG(t, image.NewGray(image.Rect(0, 0, 8193, 1)))
	for _, args := range [][]string{nil, {"--image="}, {"--image", path, "--rect", "0,0,9,4"}, {"--image=", "--rect", "0,0,8,4"}, {"--image", wide}, {"--image", t.TempDir()}} {
		if out, err := run(args...); err == nil || out != "" {
			t.Fatalf("args %v, got %q, %v", args, out, err)
		}
	}
}

func TestFindTextExtract(t *testing.T) {
	path := writeTemplatePNG(t, image.NewGray(image.Rect(0, 0, 100, 50)))
	provider := &commandTextRecognizer{words: []find.OCRWord{
		{Text: "東京", Block: 2, Word: 1, PixelRect: image.Rect(2, 25, 20, 40)},
		{Text: "7284", Block: 1, Word: 2, PixelRect: image.Rect(50, 2, 75, 15)},
		{Text: "Invoice", Block: 1, Word: 1, PixelRect: image.Rect(2, 1, 45, 14)},
	}}
	run := func(args ...string) (string, error) {
		cmd := findTextCmd(nil, func(context.Context, string, string) (find.OCRRecognizer, error) {
			return provider, nil
		}, nil)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs(append([]string{"--extract", "--image", path, "--provider", "tesseract"}, args...))
		err := cmd.ExecuteContext(t.Context())
		return out.String(), err
	}
	if got, err := run(); err != nil || got != "Invoice 7284\n東京\n" {
		t.Fatalf("extracted %q, %v", got, err)
	}
	for _, args := range [][]string{{"Invoice"}, {"--match", "exact"}, {"--max-results", "1"}} {
		if got, err := run(args...); err == nil || got != "" {
			t.Fatalf("%v: unexpected output %q, %v", args, got, err)
		}
	}
	raw, err := run("--json", "--max-results", "1")
	var result find.TextResult
	if err != nil || json.Unmarshal([]byte(raw), &result) != nil || !result.Truncated || len(result.Matches) != 1 ||
		result.Matches[0].Text != "Invoice 7284" || result.Matches[0].Rect != image.Rect(2, 1, 75, 15) {
		t.Fatalf("line geometry: %s, %v", raw, err)
	}
	provider.words = nil
	if got, err := run(); err != nil || got != "" {
		t.Fatalf("empty extraction: %q, %v", got, err)
	}
}

func TestFindTextCLIMissingProviderAndBadRequestsDoNotOpenSession(t *testing.T) {
	openCalls := 0
	open := func(context.Context) (*perfuncted.Session, error) {
		openCalls++
		return nil, errors.New("must not open")
	}
	missing := func(context.Context, string, string) (find.OCRRecognizer, error) {
		return nil, find.ErrOCRProviderUnavailable
	}
	cmd := findTextCmd(open, missing, nil)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"Continue", "--rect", "0,0,1,1"})
	var output bytes.Buffer
	cmd.SetOut(&output)
	if err := cmd.Execute(); !errors.Is(err, find.ErrOCRProviderUnavailable) || openCalls != 0 || output.Len() != 0 {
		t.Fatalf("missing provider err=%v open=%d out=%q", err, openCalls, output.String())
	}

	cmd = findTextCmd(open, func(context.Context, string, string) (find.OCRRecognizer, error) {
		return &commandTextRecognizer{}, nil
	}, nil)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"Continue", "--rect", "0,0,1,1", "--provider", "remote"})
	if err := cmd.Execute(); err == nil || openCalls != 0 {
		t.Fatalf("unsupported provider err=%v open=%d", err, openCalls)
	}
}

type textRecognizerIdentity struct {
	commandTextRecognizer
	name, language string
}

func (r textRecognizerIdentity) Name() string     { return r.name }
func (r textRecognizerIdentity) Language() string { return r.language }

func TestFindTextRejectsInvalidRecognizerBeforeOpeningSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		recognizer find.OCRRecognizer
	}{
		{name: "nil"},
		{name: "missing name", recognizer: &textRecognizerIdentity{language: "eng"}},
		{name: "missing language", recognizer: &textRecognizerIdentity{name: "fixture"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			cmd := findTextCmd(func(context.Context) (*perfuncted.Session, error) {
				opens++
				return nil, errors.New("unexpected session open")
			}, func(context.Context, string, string) (find.OCRRecognizer, error) {
				return tc.recognizer, nil
			}, nil)
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{"Ready", "--rect", "0,0,10,10", "--provider", "tesseract"})
			if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, find.ErrOCRProviderUnavailable) || opens != 0 {
				t.Fatalf("opens=%d err=%v", opens, err)
			}
		})
	}
}

type changingTextRecognizer struct {
	commandTextRecognizer
	calls            int
	initiallyPresent bool
}

func (r *changingTextRecognizer) Recognize(context.Context, image.Image) ([]find.OCRWord, error) {
	r.calls++
	if (r.calls == 1) != r.initiallyPresent {
		return nil, nil
	}
	return r.words, nil
}

func TestFindTextWait(t *testing.T) {
	for _, until := range []string{"present", "absent"} {
		t.Run(until, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &changingTextRecognizer{initiallyPresent: until == "absent"}
				provider.words = []find.OCRWord{{Text: "Done", PixelRect: image.Rect(0, 0, 2, 1), Page: 1, Block: 1, Paragraph: 1, Line: 1, Word: 1}}
				screen := &pftest.Screenshotter{Width: 2, Height: 2}
				session := perfuncted.NewSessionForTesting(&verifiedTemplateTestScreenshotter{screen}, nil, nil, nil, nil)
				cmd := findTextCmd(func(context.Context) (*perfuncted.Session, error) { return session, nil }, func(context.Context, string, string) (find.OCRRecognizer, error) { return provider, nil }, nil)
				cmd.SetArgs([]string{"Done", "--rect", "0,0,2,2", "--provider", "tesseract", "--until", until})
				var out bytes.Buffer
				cmd.SetOut(&out)
				if err := cmd.Execute(); err != nil {
					t.Fatal(err)
				}
				if provider.calls != 2 || (until == "present") != strings.Contains(out.String(), "Done") {
					t.Fatalf("calls=%d output=%q", provider.calls, out.String())
				}
			})
		})
	}
}

func TestScriptFindTextWaitUsesExistingSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		screen := &verifiedTemplateTestScreenshotter{&pftest.Screenshotter{Width: 2, Height: 2}}
		session := perfuncted.NewSessionForTesting(screen, nil, nil, nil, nil)
		t.Cleanup(func() { _ = session.Close() })
		runner := &scriptRunner{pf: session}
		provider := &changingTextRecognizer{}
		provider.words = []find.OCRWord{{Text: "Done", PixelRect: image.Rect(0, 0, 2, 1), Page: 1, Block: 1, Paragraph: 1, Line: 1, Word: 1}}
		newRecognizer := func(context.Context, string, string) (find.OCRRecognizer, error) {
			return provider, nil
		}
		run := func(state string) (string, error) {
			cmd := findTextCmd(runner.session, newRecognizer, runner)
			cmd.SetArgs([]string{"Done", "--rect", "0,0,2,2", "--provider", "tesseract", "--until", state, "--timeout", "1s"})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			var out bytes.Buffer
			cmd.SetOut(&out)
			err := cmd.ExecuteContext(t.Context())
			return out.String(), err
		}
		out, err := run("present")
		if err != nil || !strings.Contains(out, `match text="Done"`) || provider.calls != 2 {
			t.Fatalf("present wait: calls=%d output=%q err=%v", provider.calls, out, err)
		}
		out, err = run("absent")
		if !errors.Is(err, context.DeadlineExceeded) || out != "" || provider.calls <= 2 {
			t.Fatalf("absent wait: calls=%d output=%q err=%v", provider.calls, out, err)
		}
	})
}

func TestFindTextCLIPlainNoMatchIsSuccess(t *testing.T) {
	region := image.Rect(0, 0, 2, 2)
	session := perfuncted.NewSessionForTesting(&verifiedTemplateTestScreenshotter{Screenshotter: &pftest.Screenshotter{Frames: []image.Image{image.NewNRGBA(region)}}}, nil, nil, nil, nil)
	t.Cleanup(func() { _ = session.Close() })
	provider := &commandTextRecognizer{}
	cmd := findTextCmd(func(context.Context) (*perfuncted.Session, error) { return session, nil }, func(context.Context, string, string) (find.OCRRecognizer, error) { return provider, nil }, nil)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"missing", "--rect", "0,0,2,2", "--provider", "tesseract"})
	var output bytes.Buffer
	cmd.SetOut(&output)
	if err := cmd.Execute(); err != nil || output.String() != "no match\n" {
		t.Fatalf("err=%v output=%q", err, output.String())
	}
}

func TestFindColorWaitDoesNotTreatCaptureFailureAsAbsence(t *testing.T) {
	before := pftest.SolidImage(2, 2, color.RGBA{R: 255, A: 255})
	captures := 0
	open := func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(&pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) {
			captures++
			if captures == 1 {
				return before, nil
			}
			return nil, os.ErrPermission
		}}, nil, nil, nil), nil
	}
	cmd := findColorCmd(open, nil)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"ff0000", "--rect", "0,0,2,2", "--until", "absent", "--timeout", "1s"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, os.ErrPermission) || captures != 2 || out.Len() != 0 {
		t.Fatalf("err=%v captures=%d stdout=%q", err, captures, out.String())
	}
}

func TestFindColorDirectBlockedCombinedOutput(t *testing.T) {
	t.Setenv("DISPLAY", ":1")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	t.Setenv("XDG_SESSION_TYPE", "x11")
	r, w, _ := fullOutputPipe(t)
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	frame := image.NewGray(image.Rect(0, 0, 2, 2))
	session := pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	unblock := time.AfterFunc(3*time.Second, func() { _ = r.Close() })
	calls := 0
	args := []string{"find", "color", "000000", "--rect", "0,0,2,2"}
	handled, code := runDirectDesktopCommands(ctx, args, templateCommandOpener(session, &calls))
	if !unblock.Stop() || !handled || code != 1 || calls != 1 || ctx.Err() == nil {
		t.Fatalf("blocked combined output: handled=%v code=%d calls=%d ctx=%v", handled, code, calls, ctx.Err())
	}
}

func TestFindCancellationInterruptsBlockedOutput(t *testing.T) {
	frame := image.NewGray(image.Rect(0, 0, 2, 2))
	path := writeTemplatePNG(t, frame)
	for _, args := range [][]string{
		{"image", path, "--image", path, "--all"},
		{"color", "000000", "--rect", "0,0,2,2"},
	} {
		t.Run(args[0], func(t *testing.T) {
			cmd := findCmd(func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil), nil
			})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs(args)
			checkFullPipeCancellation(t, func(ctx context.Context, out io.Writer) error {
				cmd.SetOut(out)
				return cmd.ExecuteContext(ctx)
			})
		})
	}
}

func TestFindTextCancellationInterruptsBlockedOutput(t *testing.T) {
	frame := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	screen := &verifiedTemplateTestScreenshotter{Screenshotter: &pftest.Screenshotter{Frames: []image.Image{frame}}}
	cmd := findTextCmd(func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(screen, nil, nil, nil, nil), nil
	}, func(context.Context, string, string) (find.OCRRecognizer, error) {
		return &commandTextRecognizer{words: []find.OCRWord{{Text: "OK", PixelRect: frame.Bounds()}}}, nil
	}, nil)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"OK", "--rect", "0,0,2,2", "--provider", "tesseract", "--json"})
	checkFullPipeCancellation(t, func(ctx context.Context, out io.Writer) error {
		cmd.SetOut(out)
		return cmd.ExecuteContext(ctx)
	})
}

func TestFindTextTimeoutIncludesLanguageProbe(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tesseract"), []byte("#!/bin/sh\nexec /bin/sleep 2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	cmd := findTextCmd(func(context.Context) (*perfuncted.Session, error) {
		t.Fatal("opened desktop after provider timeout")
		return nil, nil
	}, defaultTextRecognizer, nil)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"word", "--rect", "0,0,1,1", "--provider", "tesseract", "--timeout", "50ms"})
	started := time.Now()
	if err := cmd.Execute(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probe timeout: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("50ms provider timeout took %s", elapsed)
	}
}

func TestWaitCommandsBoundSessionStartup(t *testing.T) {
	for _, args := range [][]string{
		{"wait", "hash", "1"}, {"wait", "change", "--initial", "1"},
		{"wait", "stable"}, {"wait", "visible-change"},
		{"wait", "match", "0,0,2,2=1"},
		{"wait", "predicate", "non-zero"}, {"wait", "settle"},
		{"window", "wait", "Editor"}, {"window", "wait", "--until", "absent", "Editor"},
		{"screen", "watch", "--duration", "5s"},
	} {
		t.Run(strings.Join(args[:2], "/"), func(t *testing.T) {
			stop := errors.New("stop at session startup")
			cmd := newRootCmd(func(*cliConfig) sessionOpener {
				return func(ctx context.Context) (*perfuncted.Session, error) {
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) > 5*time.Second {
						t.Error("startup did not receive command deadline")
					}
					return nil, stop
				}
			})
			if args[1] != "watch" {
				args = append(args, "--timeout", "5s")
			}
			cmd.SetArgs(args)
			if err := cmd.ExecuteContext(context.Background()); !errors.Is(err, stop) {
				t.Fatalf("command failed before startup: %v", err)
			}
		})
	}
}

func TestTemplatePNGRejectsNamedPipeBeforeReading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stream.png")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	peer, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	result := make(chan error, 1)
	go func() {
		_, err := decodeTemplatePNG(path)
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "template PNG must be a regular file") {
			t.Fatalf("unexpected template result: %v", err)
		}
	case <-time.After(time.Second):
		_ = peer.Close()
		t.Fatalf("template loader tried to read the named pipe: %v", <-result)
	}
}

func TestVisualHashCanonicalRoundTripAndRejectedSpellings(t *testing.T) {
	for _, want := range []uint32{0, 0x12345678, 0x00000010, 0xabcdef01, 0xffffffff} {
		raw := fmt.Sprintf("0x%08x", want)
		got, err := parseHash(raw)
		if err != nil || got != want {
			t.Fatalf("round trip %q: got %#x, error %v, want %#x", raw, got, err, want)
		}
	}
	for _, raw := range []string{"abcdef", "0o10", "0b10", "0x", "4294967296", "0x100000000"} {
		if got, err := parseHash(raw); err == nil {
			t.Errorf("invalid hash %q accepted as %#x", raw, got)
		}
	}
}

func TestVisualTargetOperandsRejectRetiredFlagsBeforeOpening(t *testing.T) {
	for _, args := range [][]string{
		{"wait", "hash", "--hash", "0x12345678"},
		{"wait", "hash"},
		{"wait", "hash", "0x12345678", "0xabcdef01"},
		{"find", "color", "--color", "ff0000", "--rect", "0,0,8,8"},
		{"find", "color", "--rect", "0,0,8,8"},
		{"find", "color", "ff0000", "00ff00", "--rect", "0,0,8,8"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Setenv("DISPLAY", ":1")
			t.Setenv("WAYLAND_DISPLAY", "")
			t.Setenv("WAYLAND_SOCKET", "")
			t.Setenv("XDG_SESSION_TYPE", "x11")
			opens := 0
			stdout, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return nil, errors.New("unexpected open")
				}
			})
			if opens != 0 || code == 0 || stdout != "" || stderr == "" {
				t.Fatalf("args=%v opens=%d code=%d stdout=%q stderr=%q", args, opens, code, stdout, stderr)
			}
		})
	}
}

func TestExactX11FindColorCanonicalOperands(t *testing.T) {
	t.Setenv("DISPLAY", ":1")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	t.Setenv("XDG_SESSION_TYPE", "x11")
	for _, args := range [][]string{
		{"find", "color", "ff0000", "--rect", "0,0,8,8"},
		{"find", "color", "--rect", "0,0,8,8", "ff0000"},
	} {
		rect, color, exact := exactX11FindColor(args)
		if !exact || rect != "0,0,8,8" || color != "ff0000" {
			t.Fatalf("args=%v rect=%q color=%q exact=%v", args, rect, color, exact)
		}
		if _, _, tolerance, ok := directX11FindColor(append(args, "--tolerance", "010")); !ok || tolerance != 10 {
			t.Errorf("args=%v padded tolerance=%d direct=%t", args, tolerance, ok)
		}
	}
	for _, args := range [][]string{
		{"find", "color", "--color", "ff0000", "--rect", "0,0,8,8"},
		{"find", "color", "--rect", "0,0,8,8", "--help"},
		{"find", "color", "ff0000", "--rect", "--help"},
	} {
		if _, _, exact := exactX11FindColor(args); exact {
			t.Fatalf("noncanonical invocation routed directly: %v", args)
		}
	}
}

func TestWaitMatchPairsPreserveOrderAndValidateAllOperands(t *testing.T) {
	rects, hashes, err := parseMatchPairs([]string{"-10,0,10,20=0x12345678", "30,40,50,60=1234"})
	if err != nil || len(rects) != 2 || len(hashes) != 2 ||
		rects[0] != image.Rect(-10, 0, 10, 20) || hashes[0] != 0x12345678 ||
		rects[1] != image.Rect(30, 40, 50, 60) || hashes[1] != 1234 {
		t.Fatalf("rects=%v hashes=%v err=%v", rects, hashes, err)
	}
	for _, args := range [][]string{
		nil, {"0,0,1,1"}, {"0,0,1,1="}, {"=1"}, {"0,0,0,1=1"},
		{"0,0,1,1=1", "2,2,3,3=bad"}, {"0,0,1,1=0x1=2"},
	} {
		if rects, hashes, err := parseMatchPairs(args); err == nil || rects != nil || hashes != nil {
			t.Fatalf("invalid pairs %v produced rects=%v hashes=%v err=%v", args, rects, hashes, err)
		}
	}
}

func TestVisualWaitRejectsRetiredGrammarAndInvalidCountsBeforeSession(t *testing.T) {
	for _, args := range [][]string{
		{"wait", "predicate"},
		{"wait", "predicate", "opaque"},
		{"wait", "predicate", "non-empty"},
		{"wait", "predicate", "--predicate", "non-transparent"},
		{"wait", "predicate", "non-zero", "non-transparent"},
		{"wait", "match", "--rects", "0,0,1,1", "--wants", "1"},
		{"wait", "match", "0,0,1,1=1", "invalid"},
		{"wait", "stable", "--stable", "0"},
		{"wait", "stable", "--stable", "-1"},
		{"wait", "stable", "--stable", "0xa"},
		{"wait", "settle", "--stable", "0"},
		{"wait", "settle", "--stable", "-1"},
		{"wait", "visible-change", "--stable", "0"},
		{"wait", "visible-change", "--stable", "-1"},
		{"wait", "visible-change", "--stable", "0xa"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			opened := 0
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, errors.New("unexpected open")
				}
			})
			if code == 0 || opened != 0 || out != "" || stderr == "" {
				t.Fatalf("args=%v code=%d opened=%d out=%q stderr=%q", args, code, opened, out, stderr)
			}
		})
	}
}

func TestCLIRejectsNegativeWaitDurationsBeforeSession(t *testing.T) {
	for _, base := range [][]string{
		{"wait", "hash", "1"}, {"wait", "change", "--initial", "1"},
		{"wait", "stable"}, {"wait", "visible-change"},
		{"wait", "match", "0,0,2,2=1"}, {"wait", "predicate", "non-zero"},
		{"wait", "settle"}, {"window", "wait", "title=Editor"},
		{"window", "wait", "--until", "absent", "title=Editor"},
	} {
		for _, flag := range []string{"--poll", "--timeout"} {
			args := append(append([]string(nil), base...), flag, "-1ms")
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				opened := 0
				out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
					return func(context.Context) (*perfuncted.Session, error) {
						opened++
						return nil, errors.New("unexpected session open")
					}
				})
				if code == 0 || opened != 0 || out != "" || !strings.Contains(stderr, "non-negative") {
					t.Fatalf("code=%d opened=%d stdout=%q stderr=%q", code, opened, out, stderr)
				}
			})
		}
	}
}

func TestCLIDurationParserKeepsZeroAndDefault(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", time.Second}, {"0", 0}, {"0s", 0}, {"15ms", 15 * time.Millisecond},
	} {
		got, err := parseDuration(tc.value, time.Second)
		if err != nil || got != tc.want {
			t.Fatalf("parseDuration(%q)=%v,%v want %v", tc.value, got, err, tc.want)
		}
	}
}

func TestScriptFindTimeoutStartsAfterSessionOpen(t *testing.T) {
	frame := pftest.SolidImage(2, 2, color.RGBA{R: 33, A: 255})
	path := writeTemplatePNG(t, frame)
	synctest.Test(t, func(t *testing.T) {
		for _, mode := range []string{"color", "image", "text"} {
			s := &scriptRunner{openPF: func(ctx context.Context) (*perfuncted.Session, error) {
				time.Sleep(time.Second)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				screen := &pftest.Screenshotter{GrabFunc: func(ctx context.Context, _ image.Rectangle) (image.Image, error) {
					want := 50 * time.Millisecond
					if mode == "text" {
						want -= 10 * time.Millisecond
					}
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != want {
						t.Errorf("%s: remaining %v, want %v", mode, time.Until(deadline), want)
					}
					return frame, nil
				}}
				return pftest.New(&verifiedTemplateTestScreenshotter{Screenshotter: screen}, nil, nil, nil), nil
			}}
			cmd := findColorCmd(s.session, s)
			args := make([]string, 0, 7)
			switch mode {
			case "color":
				args = append(args, "210000", "--until", "present")
			case "image":
				cmd = findTemplateCmd(s.session, s)
				args = append(args, path)
			case "text":
				cmd = findTextCmd(s.session, func(context.Context, string, string) (find.OCRRecognizer, error) {
					time.Sleep(10 * time.Millisecond)
					return &commandTextRecognizer{words: []find.OCRWord{{Text: "Ready", PixelRect: frame.Bounds()}}}, nil
				}, s)
				args = append(args, "Ready", "--provider", "tesseract")
			}
			cmd.SetArgs(append(args, "--rect", "0,0,2,2", "--timeout", "50ms"))
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			var out bytes.Buffer
			cmd.SetOut(&out)
			err := cmd.ExecuteContext(t.Context())
			_ = s.pf.Close()
			if err != nil || out.Len() == 0 {
				t.Errorf("%s: got %q, %v", mode, out.String(), err)
			}
		}
	})
}

func TestScriptFindImageZeroTimeoutSkipsDesktop(t *testing.T) {
	path := writeTemplatePNG(t, image.NewGray(image.Rect(0, 0, 2, 2)))
	s := &scriptRunner{openPF: func(context.Context) (*perfuncted.Session, error) {
		t.Fatal("expired template search opened the desktop")
		return nil, nil
	}}
	cmd := findTemplateCmd(s.session, s)
	cmd.SetArgs([]string{path, "--rect", "0,0,2,2", "--timeout", "0"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
}
