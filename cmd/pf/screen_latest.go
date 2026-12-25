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
	StreamID string                            `json:"stream_id"`
	Sequence uint64                            `json:"sequence"`
	Skipped  uint64                            `json:"skipped"`
	Captured time.Time                         `json:"captured"`
	Backend  string                            `json:"backend"`
	Mode     string                            `json:"mode"`
	Mapping  *screen.CaptureProvenance         `json:"provenance,omitempty"`
	Window   *perfuncted.WindowFrameProvenance `json:"window,omitempty"`
	Portal   *perfuncted.PortalFrameProvenance `json:"portal,omitempty"`
	PNG      []byte                            `json:"png_base64,omitempty"`
}

func latestCmd(open, openWindow, openPortal sessionOpener) *cobra.Command {
	var name, id, portal string
	var pixels bool
	var duration time.Duration
	cmd := &cobra.Command{Use: "latest", Short: "Stream complete frames from Sway or the desktop chooser as NDJSON", Args: cobra.NoArgs,
		Long: "Select a Sway output by name, an isolated Sway window by ID, or ask the portal to share a monitor or window. Portal and window pixels have no desktop coordinates. Image copy preserves physical pixels at fractional scales. Emits metadata until cancellation, timeout or target loss. A slow reader skips intermediate images.",
		RunE: func(cmd *cobra.Command, _ []string) (retErr error) {
			if !validLatestSelector(cmd, name, id, portal) || duration < 0 {
				return fmt.Errorf("screen latest requires exactly one of --name OUTPUT, --id ID, --portal monitor or --portal window and a non-negative duration")
			}
			ctx := cmd.Context()
			if duration > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, duration)
				defer cancel()
			}
			out := cmd.OutOrStdout()
			pipe, err := openOutputPipe(out)
			if err != nil {
				return err
			}
			if pipe != nil {
				defer pipe.Close()
				out = latestPipe{pipe}
			}
			start := open
			if portal != "" {
				start = openPortal
			}
			if id != "" {
				start = openWindow
			}
			session, err := start(ctx)
			if err != nil {
				return latestEnd(ctx, out, err)
			}
			defer func() { retErr = errors.Join(retErr, session.Close()) }()
			bundle := session.Screen().WithContext(ctx)
			var stream *perfuncted.FrameStream
			switch {
			case portal != "":
				stream, err = bundle.LatestPortal(portal)
			case id != "":
				w, resolveErr := resolveWindowID(ctx, session.Windows(), id, true)
				if resolveErr != nil {
					return latestEnd(ctx, out, resolveErr)
				}
				stream, err = bundle.LatestWindow(w)
			default:
				stream, err = bundle.Latest(name)
			}
			if err != nil {
				return latestEnd(ctx, out, err)
			}
			defer func() { retErr = errors.Join(retErr, stream.Close()) }()
			return writeLatest(ctx, out, stream.Next, pixels)
		}}
	cmd.Flags().StringVar(&portal, "portal", "", "Ask the desktop chooser to share one monitor or window")
	cmd.Flags().StringVar(&name, "name", "", "Exact compositor output name")
	cmd.Flags().StringVar(&id, "id", "", "Exact Sway window ID for isolated capture")
	cmd.Flags().BoolVar(&pixels, "include-pixels", false, "Include a base64 PNG for each frame")
	cmd.Flags().DurationVar(&duration, "duration", 0, "Stop after this duration (zero runs until canceled)")
	return cmd
}

func openOutputPipe(out io.Writer) (*os.File, error) {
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
	return reopenPipe(file, unix.O_WRONLY)
}

func writeLatest(ctx context.Context, out io.Writer, next func(context.Context) (perfuncted.LatestFrame, error), pixels bool) error {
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
		if err != nil {
			return latestEnd(ctx, out, err)
		}
		record, err := describeLatest(frame, png)
		if err != nil {
			return err
		}
		if err := enc.Encode(record); err != nil {
			return err
		}
	}
}

func validLatestSelector(cmd *cobra.Command, name, id, portal string) bool {
	flags := cmd.Flags()
	switch {
	case flags.Changed("portal"):
		return !flags.Changed("id") && !flags.Changed("name") && (portal == "window" || portal == "monitor")
	case flags.Changed("id"):
		return !flags.Changed("name") && exactSwayWindowID(id)
	default:
		return name != ""
	}
}

func describeLatest(frame perfuncted.LatestFrame, png []byte) (latestRecord, error) {
	record := latestRecord{StreamID: frame.StreamID, Sequence: frame.Sequence, Skipped: frame.Skipped, Captured: frame.Captured, Backend: frame.Backend, Mode: frame.Mode, Window: frame.Window, Portal: frame.Portal, PNG: png}
	if m, ok := frame.Provenance(); ok {
		record.Mapping = &m
	} else if frame.Window == nil && frame.Portal == nil {
		return latestRecord{}, errors.New("screen latest: missing capture mapping")
	}
	return record, nil
}

// The duration includes session startup and time spent in the chooser.
func latestEnd(ctx context.Context, out io.Writer, err error) error {
	if ctx.Err() == nil || !onlyWatchCancellation(err, ctx.Err()) {
		return err
	}
	return newCLIJSONEncoder(out).Encode(map[string]string{"reason": ctx.Err().Error()})
}

type latestPipe struct{ file *os.File }

func (p latestPipe) Write(data []byte) (int, error) {
	if err := p.file.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return 0, err
	}
	return p.file.Write(data)
}
