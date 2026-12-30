package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestLatestRejectsInvalidOptionsBeforeOpening(t *testing.T) {
	t.Setenv("SWAYSOCK", "")
	t.Setenv("WAYLAND_DISPLAY", "wayland-test")
	t.Setenv("WAYLAND_SOCKET", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{}, "exactly one"},
		{[]string{"--portal", ""}, "--portal must be"},
		{[]string{"--portal", "desktop"}, "--portal must be"},
		{[]string{"--portal", "monitor", "--name="}, "exactly one"},
		{[]string{"--portal", "window", "--id", "5"}, "exactly one"},
		{[]string{"--portal", "window", "--png", "frame.png"}, "--once"},
		{[]string{"--portal", "window", "--once", "--png="}, "path must be nonempty"},
		{[]string{"--portal", "window", "--png", "-"}, "--once"},
		{[]string{"--portal", "window", "--once", "--png", "-", "--include-pixels"}, "--include-pixels"},
		{[]string{"--portal", "window", "--once", "--png", "frame.png", "--include-pixels"}, "--include-pixels"},
		{[]string{"--name", "x", "--duration=-1s"}, "--duration must"},
		{[]string{"--window", "x"}, "unknown flag"},
		{[]string{"--name="}, "--name must"},
		{[]string{"--id", "5", "--name", "x"}, "exactly one"},
		{[]string{"--id", ""}, "decimal"},
		{[]string{"--id", "invalid"}, "decimal"},
		{[]string{"--id", "5", "--name="}, "exactly one"},
		{[]string{"--id", "5"}, "SWAYSOCK"},
		{[]string{"--active"}, "SWAYSOCK"},
		{[]string{"--focused-output"}, "SWAYSOCK"},
		{[]string{"--focused-output=false"}, "requires true"},
		{[]string{"--active", "--focused-output"}, "exactly one"},
		{[]string{"--name", "x", "--focused-output"}, "exactly one"},
		{[]string{"--active", "--id", "5"}, "exactly one"},
	} {
		cmd := latestCmd(nil, nil, nil)
		cmd.SetArgs(tc.args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want error containing %q", tc.args, err, tc.want)
		}
	}
}

func TestLatestPNGRejectsTerminalBeforeSharing(t *testing.T) {
	tty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no PTY: %v", err)
	}
	defer tty.Close()
	cmd := latestCmd(nil, nil, nil)
	cmd.SetOut(tty)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"--portal", "window", "--once", "--png", "-"})
	if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "screen output is binary") {
		t.Fatalf("expected terminal rejection before opening the chooser, got %v", err)
	}
}

func TestLatestCommand(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	err = writeLatest(ctx, w, func(context.Context) (perfuncted.LatestFrame, error) {
		return perfuncted.LatestFrame{}, context.Canceled
	}, false)
	if !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
		t.Fatal(err)
	}
}

type slowPixel struct{ image.Image }

func (s slowPixel) At(x, y int) color.Color {
	time.Sleep(time.Second)
	return s.Image.At(x, y)
}

func TestLatestExpiryDuringPNG(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		var out bytes.Buffer
		err := writeLatest(ctx, &out, func(context.Context) (perfuncted.LatestFrame, error) {
			return perfuncted.LatestFrame{Capture: screen.Capture{Image: slowPixel{image.NewRGBA(image.Rect(0, 0, 1, 1))}}}, nil
		}, true)
		if !errors.Is(err, context.DeadlineExceeded) || out.Len() != 0 {
			t.Fatal(err, out.String())
		}
	})
}

func TestLatestPortalRecord(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 3))
	img.SetRGBA(3, 1, color.RGBA{R: 123, A: 255})
	frame := perfuncted.LatestFrame{Backend: "portal-pipewire", Capture: screen.Capture{Image: img}}
	if _, err := describeLatest(t.Context(), frame, nil); err == nil {
		t.Fatal("missing source accepted")
	}
	frame.Portal = &perfuncted.PortalFrameProvenance{SourceType: "window", PixelBounds: frame.Image.Bounds()}
	for _, pixels := range []bool{false, true} {
		var out bytes.Buffer
		sent := false
		err := writeLatest(t.Context(), &out, func(context.Context) (perfuncted.LatestFrame, error) {
			if sent {
				return perfuncted.LatestFrame{}, io.EOF
			}
			sent = true
			return frame, nil
		}, pixels)
		line, end, ok := strings.Cut(out.String(), "\n")
		if !errors.Is(err, io.EOF) || !ok || end != "" {
			t.Fatal(err, out.String())
		}
		var got latestRecord
		if err := json.Unmarshal([]byte(line), &got); err != nil || got.Portal == nil || *got.Portal != *frame.Portal || got.Backend != frame.Backend {
			t.Fatal(line, err)
		}
		if strings.Contains(line, `"provenance":`) || strings.Contains(line, `"window":`) || strings.Contains(line, `"png_base64":`) != pixels {
			t.Fatal(line)
		}
		if pixels {
			decoded, err := png.Decode(bytes.NewReader(got.PNG))
			if err != nil || decoded.Bounds() != img.Bounds() || color.RGBAModel.Convert(decoded.At(3, 1)) != img.At(3, 1) {
				t.Fatal("portal pixels did not round trip", err)
			}
		}
	}
}

func TestLatestJoinedFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var out bytes.Buffer
	failure := errors.New("link failed")
	err := writeLatest(ctx, &out, func(ctx context.Context) (perfuncted.LatestFrame, error) {
		cancel()
		return perfuncted.LatestFrame{}, errors.Join(ctx.Err(), failure)
	}, false)
	if !errors.Is(err, failure) || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
}

func TestLatestFirstFrameOnlyExplainsPortalDeadline(t *testing.T) {
	deadline := context.DeadlineExceeded
	err := latestFirstFrameError("monitor", deadline)
	if !errors.Is(err, deadline) || !strings.Contains(err.Error(), "first PipeWire frame") || !strings.Contains(err.Error(), "session manager") {
		t.Fatalf("expected a PipeWire diagnostic wrapping the deadline, got %v", err)
	}
	failure := errors.New("portal connection lost")
	for _, tc := range []struct {
		portal string
		err    error
	}{
		{"", deadline},
		{"window", context.Canceled},
		{"window", failure},
		{"window", errors.Join(deadline, failure)},
		{"window", nil},
	} {
		if got := latestFirstFrameError(tc.portal, tc.err); !errors.Is(got, tc.err) || (got != nil && got.Error() != tc.err.Error()) {
			t.Errorf("portal=%q error=%v was changed to %v", tc.portal, tc.err, got)
		}
	}
}

func TestLatestDurationIncludesStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := func(ctx context.Context) (*perfuncted.Session, error) { <-ctx.Done(); return nil, ctx.Err() }
		cmd := latestCmd(nil, nil, start)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--portal", "monitor", "--duration", "2s"})
		if err := cmd.ExecuteContext(t.Context()); err != nil || out.String() != "{\"reason\":\"context deadline exceeded\"}\n" {
			t.Fatal(err, out.String())
		}
		out.Reset()
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs([]string{"--portal", "monitor", "--duration", "2s", "--once"})
		if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, context.DeadlineExceeded) || out.Len() != 0 {
			t.Fatal(err, out.String())
		}
	})
}

type closingPreview struct{ err error }

func (s closingPreview) Capture(ctx context.Context) (screen.Capture, error) {
	<-ctx.Done()
	return screen.Capture{}, ctx.Err()
}
func (s closingPreview) Check(context.Context) error { return nil }
func (s closingPreview) Close() error                { return s.err }

type previewBackend struct {
	closeErr error
	onClose  func()
	pftest.Screenshotter
	capture.StreamOpener[screen.Capture]
}

func (b *previewBackend) Close() error {
	if b.onClose != nil {
		b.onClose()
	}
	return b.closeErr
}

type singlePreview struct {
	closingPreview
	frame image.Image
}

func (s singlePreview) Capture(context.Context) (screen.Capture, error) {
	frame := s.frame
	if frame == nil {
		frame = image.NewRGBA(image.Rect(0, 0, 4, 3))
	}
	return screen.Capture{Image: frame}, nil
}

type observedFrame struct {
	image.Image
	onBounds func()
}

func (f observedFrame) Bounds() image.Rectangle {
	f.onBounds()
	return f.Image.Bounds()
}

func TestLatestCancellationInterruptsFrameOutput(t *testing.T) {
	t.Setenv("SWAYSOCK", "fixture")
	t.Setenv("WAYLAND_DISPLAY", "fixture")
	t.Setenv("WAYLAND_SOCKET", "")
	r, w, size := fullOutputPipe(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	frameReady := make(chan struct{})
	frame := observedFrame{image.NewRGBA(image.Rect(0, 0, 4, 3)), sync.OnceFunc(func() { close(frameReady) })}
	start := func(context.Context) (*perfuncted.Session, error) {
		backend := &previewBackend{StreamOpener: func(context.Context, capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
			return singlePreview{frame: frame}, nil
		}}
		info := window.Info{ID: 5, NativeID: "5", Backend: "sway", SessionID: "session", SwayToplevel: "scene"}
		return pftest.New(backend, nil, &pftest.Manager{Lists: [][]window.Info{{info}}}, nil), nil
	}
	cmd := latestCmd(nil, start, nil)
	cmd.SetOut(w)
	cmd.SetArgs([]string{"--id", "5"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	result := make(chan error, 1)
	go func() { result <- cmd.ExecuteContext(ctx) }()
	select {
	case <-frameReady:
		cancel()
	case err := <-result:
		t.Fatalf("stopped before writing a frame: %v", err)
	case <-time.After(3 * time.Second):
		cancel()
		_ = r.Close()
		t.Fatal("no frame became available", <-result)
	}
	select {
	case err := <-result:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("frame write: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		_ = r.Close()
		t.Fatal("cancellation did not interrupt the frame write", <-result)
	}
	if _, err := io.CopyN(io.Discard, r, int64(size)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal("caller pipe changed", err)
	}
}

func TestLatestOncePNG(t *testing.T) {
	t.Setenv("SWAYSOCK", "fixture")
	t.Setenv("WAYLAND_DISPLAY", "fixture")
	t.Setenv("WAYLAND_SOCKET", "")
	start := func(context.Context) (*perfuncted.Session, error) {
		backend := &previewBackend{StreamOpener: func(context.Context, capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
			return singlePreview{}, nil
		}}
		info := window.Info{ID: 5, NativeID: "5", Backend: "sway", SessionID: "session", SwayToplevel: "scene"}
		return pftest.New(backend, nil, &pftest.Manager{Lists: [][]window.Info{{info}}}, nil), nil
	}
	dir := t.TempDir()
	path := dir + "/frame.png"
	var out bytes.Buffer
	run := func(dest string) error {
		cmd := latestCmd(nil, start, nil)
		cmd.SetOut(&out)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs([]string{"--id", "5", "--once", "--png", dest})
		return cmd.ExecuteContext(t.Context())
	}
	if err := run(path); err != nil {
		t.Fatal(err)
	}
	var record latestRecord
	if err := json.Unmarshal(out.Bytes(), &record); err != nil || record.Window == nil || record.Window.WindowID != "5" || record.PNG != nil || record.Mapping != nil {
		t.Fatal(err, out.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil || img.Bounds() != record.Window.PixelBounds {
		t.Fatal("wrong image", err)
	}
	out.Reset()
	if err := run(dir); err == nil || out.Len() != 0 {
		t.Fatal("failed save emitted metadata", err, out.String())
	}
	if err := run("-"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) {
		t.Fatal("stdout must contain the same PNG bytes as file mode and no metadata")
	}
}

func TestLatestOnceReaderClosesAfterRecord(t *testing.T) {
	t.Setenv("SWAYSOCK", "fixture")
	t.Setenv("WAYLAND_DISPLAY", "fixture")
	t.Setenv("WAYLAND_SOCKET", "")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := r.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	cleanup := errors.New("session cleanup")
	var got latestRecord
	start := func(watched context.Context) (*perfuncted.Session, error) {
		backend := &previewBackend{closeErr: cleanup, StreamOpener: func(context.Context, capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
			return singlePreview{}, nil
		}}
		backend.onClose = func() {
			// Hold session cleanup until the reader has consumed its record
			// and the reader watcher has observed closure or been stopped.
			if err := json.NewDecoder(r).Decode(&got); err != nil {
				t.Error(err)
			}
			r.Close()
			<-watched.Done()
		}
		info := window.Info{ID: 5, NativeID: "5", Backend: "sway", SessionID: "session", SwayToplevel: "scene"}
		manager := &pftest.Manager{Lists: [][]window.Info{{info}}}
		return pftest.New(backend, nil, manager, nil), nil
	}
	cmd := latestCmd(nil, start, nil)
	cmd.SetOut(w)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"--id", "5", "--once"})
	err = cmd.ExecuteContext(ctx)
	if ctx.Err() != nil || got.Window == nil || got.Window.WindowID != "5" || !errors.Is(err, cleanup) || errors.Is(err, syscall.EPIPE) {
		t.Fatalf("frame %v, context %v, result %v", got.Window, ctx.Err(), err)
	}
}

func TestLatestBlockedEndRecordPreservesCleanupError(t *testing.T) {
	// Cancellation still writes a final reason. A stalled reader must not
	// prevent session cleanup or hide its error behind the write timeout.
	cleanup := errors.New("session cleanup failed")
	backend := &previewBackend{closeErr: cleanup, StreamOpener: func(context.Context, capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
		return closingPreview{}, nil
	}}
	start := func(context.Context) (*perfuncted.Session, error) { return pftest.New(backend, nil, nil, nil), nil }
	checkFullPipeCancellation(t, func(ctx context.Context, out io.Writer) error {
		cmd := latestCmd(start, nil, nil)
		cmd.SetOut(out)
		cmd.SetArgs([]string{"--name", "owned"})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.ExecuteContext(ctx)
		if !errors.Is(err, cleanup) {
			t.Errorf("missing session cleanup error: %v", err)
		}
		return err
	})
}

func TestLatestReportsCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("preview cleanup failed")
		sessionFailure := errors.New("session cleanup failed")
		backend := &previewBackend{closeErr: sessionFailure, StreamOpener: func(context.Context, capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
			return closingPreview{failure}, nil
		}}
		start := func(context.Context) (*perfuncted.Session, error) { return pftest.New(backend, nil, nil, nil), nil }
		cmd := latestCmd(start, nil, nil)
		cmd.SetOut(io.Discard)
		cmd.SetArgs([]string{"--name", "owned", "--duration", "2s"})
		if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, failure) || !errors.Is(err, sessionFailure) {
			t.Fatal(err)
		}
		cmd.SetArgs([]string{"--name", "owned", "--duration", "2s", "--once"})
		if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, failure) || !errors.Is(err, sessionFailure) {
			t.Fatal(err)
		}
	})
}

func TestLatestFailedOpenAtExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("open failed")
		backend := &previewBackend{StreamOpener: func(ctx context.Context, _ capture.StreamTarget) (capture.StreamSource[screen.Capture], error) {
			<-ctx.Done()
			return nil, errors.Join(ctx.Err(), failure)
		}}
		start := func(context.Context) (*perfuncted.Session, error) { return pftest.New(backend, nil, nil, nil), nil }
		cmd := latestCmd(start, nil, nil)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs([]string{"--name", "owned", "--duration", "1ms"})
		err := cmd.ExecuteContext(t.Context())
		if !errors.Is(err, failure) || !errors.Is(err, context.DeadlineExceeded) || out.Len() != 0 {
			t.Fatal(err, out.String())
		}
	})
}
