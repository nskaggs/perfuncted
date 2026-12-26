package capture

import (
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// EncodePNG validates the captured pixels and writes one complete PNG while
// the operation remains live.
func EncodePNG(ctx context.Context, dst io.Writer, img image.Image) error {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if err := ValidateImageLayout(img); err != nil {
		return err
	}
	// Screenshots are primarily latency-sensitive. BestSpeed is still
	// lossless and avoids the default compressor's longer search.
	writer := contextutil.Writer(ctx, dst)
	handled, err := TryEncodeFastPNG(ctx, writer, img)
	if err != nil {
		return err
	}
	if !handled {
		encoder := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := encoder.Encode(writer, img); err != nil {
			return err
		}
	}
	return contextutil.ErrorWithCause(ctx)
}

// CreateTempBeside stages a capture or its metadata in the directory used
// by rename. Preserve symlink/.. components for the kernel to resolve.
func CreateTempBeside(path, pattern string) (*os.File, error) {
	dir, _ := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	return os.CreateTemp(dir, pattern)
}

// WritePNG stages a validated image in the destination directory. An optional
// authorization check runs immediately before publishing the complete file.
func WritePNG(ctx context.Context, path string, img image.Image, checkPublish func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := CreateTempBeside(path, ".perfuncted-png-*")
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return &os.PathError{Op: "create screenshot", Path: path, Err: pathErr.Err}
		}
		return err
	}
	defer os.Remove(file.Name())
	writeErr := EncodePNG(ctx, file, img)
	if writeErr == nil {
		writeErr = file.Chmod(0600)
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if checkPublish != nil {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		if err := checkPublish(); err != nil {
			return err
		}
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
