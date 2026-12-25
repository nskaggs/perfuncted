package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

type latestRecord struct {
	StreamID string                   `json:"stream_id"`
	Sequence uint64                   `json:"sequence"`
	Skipped  uint64                   `json:"skipped"`
	Captured time.Time                `json:"captured"`
	Backend  string                   `json:"backend"`
	Mode     string                   `json:"mode"`
	Mapping  screen.CaptureProvenance `json:"provenance"`
	PNG      []byte                   `json:"png_base64,omitempty"`
}

func latestCmd(open sessionOpener) *cobra.Command {
	var name string
	var pixels bool
	var duration time.Duration
	cmd := &cobra.Command{Use: "latest", Short: "Stream complete native frames from one named Sway output as NDJSON", Args: cobra.NoArgs,
		Long: "Select one normal or rotated Sway output by name. Image copy preserves physical pixels at fractional scales. Emits metadata until cancellation, timeout or target loss. A slow reader skips intermediate images.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if name == "" || duration < 0 {
				return fmt.Errorf("screen latest requires --name and a non-negative duration")
			}
			ctx := cmd.Context()
			if duration > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, duration)
				defer cancel()
			}
			session, err := open(ctx)
			if err != nil {
				return err
			}
			defer session.Close()
			stream, err := session.Screen().WithContext(ctx).Latest(name)
			if err != nil {
				return err
			}
			defer stream.Close()
			return writeLatest(ctx, cmd.OutOrStdout(), stream.Next, pixels)
		}}
	cmd.Flags().StringVar(&name, "name", "", "Exact compositor output name")
	cmd.Flags().BoolVar(&pixels, "include-pixels", false, "Include a base64 PNG for each frame")
	cmd.Flags().DurationVar(&duration, "duration", 0, "Stop after this duration (zero runs until canceled)")
	return cmd
}

func openLatestPipe(out io.Writer) (*os.File, error) {
	file, ok := out.(*os.File)
	if !ok {
		return nil, nil
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return nil, nil
	}
	return inputSessionFile(file, unix.O_WRONLY)
}

func writeLatest(ctx context.Context, out io.Writer, next func(context.Context) (perfuncted.LatestFrame, error), pixels bool) error {
	pipe, err := openLatestPipe(out)
	if err != nil {
		return err
	}
	if pipe != nil {
		defer pipe.Close()
		out = pipe
	}
	enc := newCLIJSONEncoder(out)
	var buf *watchPNGWriter
	if pixels {
		buf = &watchPNGWriter{limit: watchPixelFrameLimit * 3 / 4}
	}
	for {
		frame, err := next(ctx)
		var png []byte
		if err == nil && buf != nil {
			buf.buf.Reset()
			err = capture.EncodePNG(ctx, buf, frame.Image)
			png = buf.buf.Bytes()
		}
		if pipe != nil {
			if deadlineErr := pipe.SetWriteDeadline(time.Now().Add(time.Second)); deadlineErr != nil {
				return deadlineErr
			}
		}
		if err != nil {
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return enc.Encode(map[string]string{"reason": ctx.Err().Error()})
			}
			return err
		}
		m, ok := frame.Provenance()
		if !ok {
			return errors.New("screen latest: missing capture mapping")
		}
		record := latestRecord{StreamID: frame.StreamID, Sequence: frame.Sequence, Skipped: frame.Skipped, Captured: frame.Captured, Backend: frame.Backend, Mode: frame.Mode, Mapping: m, PNG: png}
		if err := enc.Encode(record); err != nil {
			return err
		}
	}
}
