package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"os"
	"syscall"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/spf13/cobra"
)

func clickFromWindowCapture(cmd *cobra.Command, open sessionOpener, syncIf func(context.Context, *perfuncted.Session) error, path string, pixel image.Point, button int) error {
	if open == nil {
		return fmt.Errorf("capture click requires input and windows capabilities")
	}
	capture, err := readWindowCapture(path)
	if err != nil {
		return err
	}
	if _, pointErr := capture.RecordedScreenPoint(pixel); pointErr != nil {
		return pointErr
	}
	ctx := cmd.Context()
	pf, err := open(ctx)
	if err != nil {
		return err
	}
	defer pf.Close()
	target, err := findWindowByStableID(ctx, pf.Windows(), capture.WindowID)
	if err != nil {
		return err
	}
	if err := target.WithContext(ctx).ClickCaptured(capture, pixel, button); err != nil {
		return err
	}
	if err := syncIf(ctx, pf); err != nil {
		return err
	}
	return writeCLIOutput(cmd.OutOrStdout(), "click event sent to window %s at capture pixel %d,%d\n", capture.WindowID, pixel.X, pixel.Y)
}

func readWindowCapture(path string) (screen.WindowCapture, error) {
	const limit = 16 << 10
	var result screen.WindowCapture
	// Check the open file itself. A FIFO must not block the CLI before
	// its size and regular file checks can run.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return result, fmt.Errorf("open capture metadata: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return result, fmt.Errorf("stat capture metadata: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return result, fmt.Errorf("capture metadata must be a regular file of at most %d bytes", limit)
	}
	payload, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return result, fmt.Errorf("read capture metadata: %w", err)
	}
	if len(payload) > limit {
		return result, fmt.Errorf("capture metadata exceeds %d bytes", limit)
	}
	if err := json.Unmarshal(payload, &result); err != nil {
		return result, fmt.Errorf("decode capture metadata: %w", err)
	}
	mapping := result.InputMapping
	if result.WindowID == "" || mapping == nil || mapping.Space != string(input.PointerCoordinateSpaceRootPixels) || mapping.Display == "" {
		return result, fmt.Errorf("capture metadata does not contain a supported window input mapping")
	}
	return result, nil
}
