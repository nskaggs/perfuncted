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
	for _, args := range [][]string{{}, {"--name", "x", "--duration=-1s"}, {"--window", "x"}, {"--id", "5", "--name", "x"}, {"--id", ""}, {"--id", "invalid"}, {"--id", "5", "--name="}} {
		cmd := latestCmd(nil, nil)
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
