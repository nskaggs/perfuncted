package portalcast

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"

	"github.com/nskaggs/perfuncted/v2/internal/capturepng"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/unixstream"
	"github.com/nskaggs/perfuncted/v2/screen"
)

// Source owns a single restricted remote and its frame reader.
type Source struct {
	portal     *portal
	cmd        *exec.Cmd
	pipe       *os.File
	remote     *os.File
	stopRemote func()
	frames     *bufio.Reader
	workers    sync.WaitGroup
}

func (p *portal) start(bin string, rt env.Runtime, remote *os.File, target string, cancel context.CancelCauseFunc) (*Source, error) {
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer write.Close()
	// Never connect by name on the default PipeWire server. Discard flagged
	// buffers before they can displace a valid frame or lose the flag in PNG.
	cmd := exec.Command(bin, "-q", "pipewiresrc", "fd=3", target, "min-buffers=3", "on-disconnect=error",
		"!", "video/x-raw", "!", "identity", "drop-buffer-flags=corrupted",
		"!", "queue", "leaky=downstream", "max-size-buffers=1",
		"!", "videoconvert", "!", "video/x-raw,format=RGBA",
		"!", "pngenc", "compression-level=0", "!", "fdsink", "fd=4", "sync=false")
	cmd.Env = rt.EnvList()
	cmd.ExtraFiles = []*os.File{remote, write}
	// GStreamer can stay blocked after the PipeWire server exits. Keep
	// our end of the restricted socket until the consumer is torn down.
	stop, err := unixstream.WatchHangup(remote, func(err error) {
		cancel(remoteError(err))
	})
	if err != nil {
		read.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		stop()
		read.Close()
		return nil, err
	}
	s := &Source{portal: p, cmd: cmd, pipe: read, remote: remote, stopRemote: stop, frames: bufio.NewReaderSize(read, 64<<10)}
	s.workers.Go(func() {
		if err := cmd.Wait(); err != nil {
			cancel(fmt.Errorf("ScreenCast PipeWire consumer stopped (check GStreamer pipewiresrc, videoconvert and pngenc): %w", err))
			return
		}
		cancel(errClosed)
	})
	s.workers.Go(func() {
		for sig := range p.signals {
			if p.ended(sig) {
				break
			}
		}
		cancel(errClosed)
	})
	return s, nil
}

// Capture interrupts even a stalled PipeWire read on cancellation.
func (s *Source) Capture(ctx context.Context) (screen.Capture, error) {
	stop := context.AfterFunc(ctx, func() { _ = s.pipe.Close() })
	defer stop()
	img, err := capturepng.Decode(ctx, s.frames)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return screen.Capture{}, fmt.Errorf("ScreenCast PipeWire stream ended (check GStreamer pipewiresrc, videoconvert and pngenc): %w", err)
		}
		return screen.Capture{}, fmt.Errorf("ScreenCast PipeWire frame: %w", err)
	}
	return screen.Capture{Image: img}, nil
}

func remoteError(err error) error {
	return fmt.Errorf("ScreenCast PipeWire connection lost: %w", err)
}

// Check rejects a lost bus or PipeWire remote even for already queued frames.
func (s *Source) Check(context.Context) error {
	if !s.portal.conn.Connected() {
		return errClosed
	}
	if err := unixstream.CheckHangup(s.remote); err != nil {
		return remoteError(err)
	}
	return nil
}

// Close follows producer shutdown. The private connection closes its signal channel.
func (s *Source) Close() error {
	s.stopRemote()
	_ = s.pipe.Close()
	err := s.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		err = nil
	}
	err = errors.Join(err, s.remote.Close(), s.portal.close(context.Background()))
	s.workers.Wait()
	return err
}
