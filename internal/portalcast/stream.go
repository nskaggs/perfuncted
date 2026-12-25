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
	"github.com/nskaggs/perfuncted/v2/screen"
)

// Source owns a single restricted remote and its frame reader.
type Source struct {
	portal  *portal
	cmd     *exec.Cmd
	pipe    *os.File
	frames  *bufio.Reader
	workers sync.WaitGroup
}

func (p *portal) start(bin string, rt env.Runtime, remote *os.File, target string, cancel context.CancelCauseFunc) (*Source, error) {
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer write.Close()
	// Never connect by name on the default PipeWire server. Drop excess work
	// before conversion. PNG frames carry their own size across resizes.
	cmd := exec.Command(bin, "-q", "pipewiresrc", "fd=3", target, "min-buffers=3", "on-disconnect=error",
		"!", "video/x-raw", "!", "queue", "leaky=downstream", "max-size-buffers=1",
		"!", "videoconvert", "!", "video/x-raw,format=RGBA",
		"!", "pngenc", "compression-level=0", "!", "fdsink", "fd=4", "sync=false")
	cmd.Env = rt.EnvList()
	cmd.ExtraFiles = []*os.File{remote, write}
	if err := cmd.Start(); err != nil {
		read.Close()
		return nil, err
	}
	s := &Source{portal: p, cmd: cmd, pipe: read, frames: bufio.NewReaderSize(read, 64<<10)}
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

// Check rejects a lost bus even if a complete frame was already queued.
func (s *Source) Check(context.Context) error {
	if !s.portal.conn.Connected() {
		return errClosed
	}
	return nil
}

// Close follows producer shutdown. The private connection closes its signal channel.
func (s *Source) Close() error {
	_ = s.pipe.Close()
	err := s.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		err = nil
	}
	err = errors.Join(err, s.portal.close(context.Background()))
	s.workers.Wait()
	return err
}
