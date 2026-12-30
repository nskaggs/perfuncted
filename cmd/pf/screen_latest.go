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
	var name, id, portal, pngPath string
	var pixels, active, focusedOutput, once bool
	var duration time.Duration
	cmd := &cobra.Command{Use: "latest", Short: "Stream complete frames from Sway or the desktop chooser as NDJSON", Args: cobra.NoArgs,
		Long: "Select a Sway output or isolated window at startup, or ask the portal to share a monitor or window. Later focus changes do not switch the source. Portal and window pixels have no desktop coordinates. Image copy preserves physical pixels at fractional scales. Emits metadata until cancellation, timeout or target loss. A slow reader skips intermediate images. With --once --png -, stdout contains only the PNG.\n\n" +
			"Portal capture requires a desktop ScreenCast portal, PipeWire with a running session manager, and gst-launch-1.0 with the pipewiresrc, videoconvert, and pngenc elements.",
		Example: "pf screen latest --focused-output --once --png monitor.png\n" +
			"pf screen latest --portal window --once --duration 30s --png window.png",
		RunE: func(cmd *cobra.Command, _ []string) (retErr error) {
			if err := validateLatestSelector(cmd, name, id, portal); err != nil {
				return err
			}
			if err := validateLatestOutput(cmd, duration, pngPath, once, pixels); err != nil {
				return err
			}
			ctx := cmd.Context()
			if duration > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, duration)
				defer cancel()
			}
			out := cmd.OutOrStdout()
			endOut := out
			pipe, err := openOutputPipe(out)
			if err != nil {
				return err
			}
			outputCtx := ctx
			var stop func(*error)
			if pipe != nil {
				defer pipe.Close()
				ctx, stop, err = watchStreamReader(ctx, pipe)
				if err != nil {
					return err
				}
				defer func() {
					if stop != nil {
						stop(&retErr)
					}
				}()
				// A single PNG is written after the capture stream closes.
				// Let the caller's context bound that write.
				out = deadlinePipe{file: pipe, ctx: outputCtx, contextOnly: pngPath == "-"}
				endOut = deadlinePipe{file: pipe}
			}
			start := open
			switch {
			case portal != "":
				start = openPortal
			case active, id != "":
				start = openWindow
			}
			session, err := start(ctx)
			if err != nil {
				return latestEnd(ctx, endOut, err, once)
			}
			defer func() { retErr = errors.Join(retErr, session.Close()) }()
			stream, err := openLatestStream(session.WithContext(ctx), name, id, portal, active, focusedOutput)
			if err != nil {
				return latestEnd(ctx, endOut, err, once)
			}
			if once {
				// The frame owns its pixels. End sharing before encoding. Once
				// writing begins, the write itself reports a lost reader.
				frame, readErr := stream.Next(ctx)
				readErr = errors.Join(latestFirstFrameError(portal, readErr), stream.Close())
				if stop != nil {
					stop(&readErr)
					stop = nil
				}
				if readErr != nil {
					return readErr
				}
				return writeLatestFrame(outputCtx, out, frame, pixels, pngPath)
			}
			defer func() { retErr = errors.Join(retErr, stream.Close()) }()
			return latestEnd(ctx, endOut, writeLatest(ctx, out, stream.Next, pixels), false)
		}}
	cmd.Flags().StringVar(&portal, "portal", "", "Ask the desktop chooser to share one monitor or window")
	cmd.Flags().StringVar(&name, "name", "", "Exact compositor output name")
	cmd.Flags().BoolVar(&focusedOutput, "focused-output", false, "Select the entire Sway monitor with keyboard focus at startup")
	addActiveWindowFlag(cmd.Flags(), &active)
	cmd.Flags().StringVar(&id, "id", "", "Exact Sway window ID for isolated capture")
	cmd.Flags().BoolVar(&pixels, "include-pixels", false, "Include a base64 PNG for each frame")
	cmd.Flags().BoolVar(&once, "once", false, "Stop sharing after one frame and fail if no frame arrives")
	cmd.Flags().Func("png", "With --once, save the PNG to `path` and print frame metadata, or use '-' for PNG-only stdout", screenshotPath(cmd, &pngPath))
	cmd.Flags().DurationVar(&duration, "duration", 0, "Stop after this duration (zero runs until canceled)")
	return cmd
}

func latestFirstFrameError(portal string, err error) error {
	if portal != "" && onlyWatchCancellation(err, context.DeadlineExceeded) {
		return fmt.Errorf("ScreenCast did not deliver a first PipeWire frame before the deadline. Check that PipeWire and its session manager are running: %w", err)
	}
	return err
}

func validateLatestOutput(cmd *cobra.Command, duration time.Duration, pngPath string, once, pixels bool) error {
	if duration < 0 {
		return errors.New("screen latest --duration must be non-negative")
	}
	if !cmd.Flags().Changed("png") {
		return nil
	}
	switch {
	case !once:
		return errors.New("screen latest --png requires --once")
	case pixels:
		return errors.New("screen latest --png cannot be combined with --include-pixels")
	case pngPath == "-":
		return refuseBinaryTerminal(cmd.OutOrStdout())
	}
	return nil
}

func openLatestStream(session *perfuncted.Session, name, id, portal string, active, focusedOutput bool) (*perfuncted.FrameStream, error) {
	bundle := session.Screen()
	if portal != "" {
		return bundle.LatestPortal(portal)
	}
	if name != "" {
		return bundle.Latest(name)
	}
	if focusedOutput {
		return bundle.LatestFocusedOutput()
	}
	var w *perfuncted.Window
	var err error
	if active {
		w, err = session.Windows().Find(windowListMatch(true))
	} else {
		w, err = session.Windows().ResolveID(id, true)
	}
	if err != nil {
		return nil, err
	}
	return bundle.LatestWindow(w)
}

func writeLatestFrame(ctx context.Context, out io.Writer, frame perfuncted.LatestFrame, pixels bool, pngPath string) error {
	record, err := describeLatest(ctx, frame, latestBuffer(pixels))
	if err != nil {
		return err
	}
	if pngPath == "-" {
		return capture.EncodePNG(ctx, out, frame.Image)
	}
	if pngPath != "" {
		if err := capture.WritePNG(ctx, pngPath, frame.Image, nil); err != nil {
			return err
		}
	}
	return newCLIJSONEncoder(out).Encode(record)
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

func latestBuffer(pixels bool) *watchPNGWriter {
	if !pixels {
		return nil
	}
	return &watchPNGWriter{limit: watchPixelFrameLimit * 3 / 4}
}

func writeLatest(ctx context.Context, out io.Writer, next func(context.Context) (perfuncted.LatestFrame, error), pixels bool) error {
	enc := newCLIJSONEncoder(out)
	buf := latestBuffer(pixels)
	for {
		frame, err := next(ctx)
		if err != nil {
			return err
		}
		record, err := describeLatest(ctx, frame, buf)
		if err != nil {
			return err
		}
		if err := enc.Encode(record); err != nil {
			return err
		}
	}
}

func validateLatestSelector(cmd *cobra.Command, name, id, portal string) error {
	flags := cmd.Flags()
	count := 0
	for _, flag := range []string{"name", "focused-output", "id", "active", "portal"} {
		if flags.Changed(flag) {
			count++
		}
	}
	if count != 1 {
		return errors.New("screen latest requires exactly one of --name, --focused-output, --id, --active or --portal")
	}
	switch {
	case flags.Changed("portal"):
		if portal != "window" && portal != "monitor" {
			return errors.New("screen latest --portal must be monitor or window")
		}
	case flags.Changed("name"):
		if name == "" {
			return errors.New("screen latest --name must specify a nonempty output name")
		}
	case flags.Changed("focused-output"):
		if on, _ := flags.GetBool("focused-output"); !on {
			return errors.New("--focused-output requires true")
		}
		return requireLatestSway("--focused-output")
	default:
		if flags.Changed("id") && !canonicalSwayWindowID(id) {
			return errors.New("screen latest --id requires a positive decimal Sway window ID from pf window list")
		}
		return requireLatestSway("window capture")
	}
	return nil
}

func requireLatestSway(source string) error {
	if !swayWaylandEnvironment() || os.Getenv("WAYLAND_SOCKET") != "" {
		return fmt.Errorf("screen latest %s requires a Sway session with SWAYSOCK and WAYLAND_DISPLAY set and WAYLAND_SOCKET unset", source)
	}
	return nil
}

func describeLatest(ctx context.Context, frame perfuncted.LatestFrame, buf *watchPNGWriter) (latestRecord, error) {
	var png []byte
	if buf != nil {
		buf.buf.Reset()
		if err := capture.EncodePNG(ctx, buf, frame.Image); err != nil {
			return latestRecord{}, err
		}
		png = buf.buf.Bytes()
	}
	record := latestRecord{StreamID: frame.StreamID, Sequence: frame.Sequence, Skipped: frame.Skipped, Captured: frame.Captured, Backend: frame.Backend, Mode: frame.Mode, Window: frame.Window, Portal: frame.Portal, PNG: png}
	if m, ok := frame.Provenance(); ok {
		record.Mapping = &m
	} else if frame.Window == nil && frame.Portal == nil {
		return latestRecord{}, errors.New("screen latest: missing capture mapping")
	}
	return record, nil
}

// The duration includes session startup and time spent in the chooser.
func latestEnd(ctx context.Context, out io.Writer, err error, once bool) error {
	if once || ctx.Err() == nil || !onlyWatchCancellation(err, ctx.Err()) {
		return err
	}
	return newCLIJSONEncoder(out).Encode(map[string]string{"reason": ctx.Err().Error()})
}

type deadlinePipe struct {
	file        *os.File
	ctx         context.Context //nolint:containedctx // Lifetime of frame output. Final status uses only the write deadline.
	contextOnly bool
}

func (p deadlinePipe) Write(data []byte) (int, error) {
	if !p.contextOnly {
		if err := p.file.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			return 0, err
		}
	}
	if p.ctx != nil {
		done := make(chan struct{})
		stop := context.AfterFunc(p.ctx, func() {
			_ = p.file.SetWriteDeadline(time.Now())
			close(done)
		})
		defer func() {
			if !stop() {
				<-done
			}
		}()
	}
	return p.file.Write(data)
}
