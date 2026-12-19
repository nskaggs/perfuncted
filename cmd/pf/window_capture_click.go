package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"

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
	return writeCLIOutput(cmd.OutOrStdout(), "XTEST click dispatched for window capture %s at pixel %d,%d\n", capture.WindowID, pixel.X, pixel.Y)
}

func readWindowCapture(path string) (screen.WindowCapture, error) {
	const limit = 16 << 10
	var result screen.WindowCapture
	payload, err := readCLIRegularFile(path, "capture metadata", limit)
	if err != nil {
		return result, err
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
