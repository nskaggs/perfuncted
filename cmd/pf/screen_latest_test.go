package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/screen"
)

func TestLatestCommand(t *testing.T) {
	for _, args := range [][]string{{}, {"--portal", ""}, {"--portal", "desktop"}, {"--portal", "monitor", "--name="}, {"--portal", "window", "--id", "5"}, {"--name", "x", "--duration=-1s"}, {"--window", "x"}, {"--id", "5", "--name", "x"}, {"--id", ""}, {"--id", "invalid"}, {"--id", "5", "--name="}} {
		cmd := latestCmd(nil, nil, nil)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Fatal(args)
		}
	}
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
	if err != nil || time.Since(start) > time.Second {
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
		if err != nil || out.String() != "{\"reason\":\"context deadline exceeded\"}\n" {
			t.Fatal(err, out.String())
		}
	})
}

func TestLatestPortalRecord(t *testing.T) {
	frame := perfuncted.LatestFrame{Backend: "portal-pipewire", Capture: screen.Capture{Image: image.NewRGBA(image.Rect(0, 0, 4, 3))}}
	if _, err := describeLatest(frame, nil); err == nil {
		t.Fatal("missing source accepted")
	}
	frame.Portal = &perfuncted.PortalFrameProvenance{SourceType: "window", PixelBounds: frame.Image.Bounds()}
	got, err := describeLatest(frame, nil)
	if err != nil || got.Portal != frame.Portal || got.Mapping != nil || got.Window != nil || got.Backend != frame.Backend {
		t.Fatal(got, err)
	}
}
