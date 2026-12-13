package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func contextReader(ctx context.Context, src io.Reader) io.Reader {
	return readerFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return src.Read(p)
	})
}

const maxProbeOutput = 64 << 10

type cappedOutput struct {
	data      bytes.Buffer
	truncated bool
}

func (b *cappedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := maxProbeOutput - b.data.Len(); n > remaining {
		b.truncated = true
		p = p[:remaining]
	}
	_, _ = b.data.Write(p)
	return n, nil
}

// Drain both streams without allowing a subprocess to allocate unbounded memory.
// Keep stdout separate from diagnostics so a version printed on stderr is not accepted.
func runProbe(ctx context.Context, name string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.WaitDelay = 2 * time.Second
	var stdout, stderr cappedOutput
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	if cancelErr := ctx.Err(); cancelErr != nil {
		return nil, cancelErr
	}
	if stdout.truncated || stderr.truncated {
		return nil, errors.New("subprocess output exceeds limit")
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.data.String()))
	}
	return stdout.data.Bytes(), nil
}
