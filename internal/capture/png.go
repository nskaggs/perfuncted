package capture

import (
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// WritePNG stages a validated image in the destination directory. An optional
// authorization check runs immediately before publishing the complete file.
func WritePNG(ctx context.Context, path string, img image.Image, checkPublish func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".perfuncted-png-*")
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return &os.PathError{Op: "create screenshot", Path: path, Err: pathErr.Err}
		}
		return err
	}
	defer os.Remove(file.Name())
	if err := ValidateImageLayout(img); err != nil {
		return errors.Join(err, file.Close())
	}
	writeErr := png.Encode(contextutil.Writer(ctx, file), img)
	if writeErr == nil {
		writeErr = file.Chmod(0600)
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if checkPublish != nil {
		if err := checkPublish(); err != nil {
			return err
		}
	}
	return os.Rename(file.Name(), path)
}
