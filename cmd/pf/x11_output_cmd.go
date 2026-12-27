package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"time"

	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/motion"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/spf13/cobra"
)

func x11TargetsCmd(openPF sessionOpener) *cobra.Command {
	return &cobra.Command{
		Use: "targets [name]", Short: "Observe RandR targets for guarded X11 pointer input", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			targets, err := pf.Outputs().WithContext(cmd.Context()).X11Targets()
			if err != nil {
				return err
			}
			encoder := newCLIJSONEncoder(cmd.OutOrStdout())
			if len(args) == 0 {
				return encoder.Encode(targets)
			}
			var found *output.X11Target
			for i := range targets {
				if targets[i].Name == args[0] {
					if found != nil {
						return output.ErrX11TargetChanged
					}
					found = &targets[i]
				}
			}
			if found == nil {
				return output.ErrX11TargetChanged
			}
			return encoder.Encode(found)
		},
	}
}

func decodeX11OutputTarget(raw string) (output.X11Target, error) {
	var target output.X11Target
	if len(raw) > 4096 || json.Unmarshal([]byte(raw), &target) != nil || target.Display == "" || target.Output == 0 || target.CRTC == 0 {
		return target, fmt.Errorf("invalid X11 output target JSON")
	}
	return target, nil
}

func x11OutputGestureCmd(openPF sessionOpener) *cobra.Command {
	var raw string
	var x, y, toX, toY, button, taps int
	var duration time.Duration
	cmd := &cobra.Command{
		Use: "on-output <move|click|drag|scroll>", Short: "Dispatch pointer input against an observed X11 output",
		Long: "Dispatch against a JSON target from pf output targets NAME. Coordinates are absolute X11 root pixels. Each short server grab orders other X11 clients around target validation and injection. Physical input, server-side changes and application behavior can still affect delivery. Check the JSON receipt and exit status before issuing further input.",
		Args: cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs), ValidArgs: []string{"move", "click", "drag", "scroll"},
		RunE: func(cmd *cobra.Command, args []string) error {
			target, err := decodeX11OutputTarget(raw)
			if err != nil {
				return err
			}
			gesture := input.X11OutputGesture{Action: args[0], Points: []image.Point{image.Pt(x, y)}}
			if args[0] != "move" {
				gesture.Button = button
			}
			if args[0] == "scroll" {
				gesture.Taps = taps
				if !cmd.Flags().Changed("button") {
					gesture.Button = 4
				}
			}
			if args[0] == "drag" {
				if !cmd.Flags().Changed("to-x") || !cmd.Flags().Changed("to-y") || duration < 0 || duration > 10*time.Second {
					return fmt.Errorf("drag requires --to-x and --to-y with duration from zero to 10s")
				}
				points := motion.Samples(motion.Point{X: x, Y: y}, motion.Point{X: toX, Y: toY}, input.MotionOptions{Duration: duration})
				gesture.Points = make([]image.Point, len(points))
				for i, p := range points {
					gesture.Points[i] = image.Pt(p.X, p.Y)
				}
				gesture.Interval = duration / time.Duration(len(points)-1)
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			progress, dispatchErr := pf.Input().WithContext(cmd.Context()).DispatchX11Output(target, gesture)
			return errors.Join(dispatchErr, newCLIJSONEncoder(cmd.OutOrStdout()).Encode(progress))
		},
	}
	cmd.Flags().StringVar(&raw, "target", "", "JSON observation from pf output targets NAME")
	decimalIntVar(cmd.Flags(), &x, "x", 0, "X coordinate in root pixels")
	decimalIntVar(cmd.Flags(), &y, "y", 0, "Y coordinate in root pixels")
	decimalIntVar(cmd.Flags(), &toX, "to-x", 0, "Drag destination X in root pixels")
	decimalIntVar(cmd.Flags(), &toY, "to-y", 0, "Drag destination Y in root pixels")
	cmd.Flags().IntVar(&button, "button", 1, "Mouse button or scroll direction (4 up, 5 down, 6 left, 7 right)")
	decimalIntVar(cmd.Flags(), &taps, "taps", 1, "Scroll steps")
	cmd.Flags().DurationVar(&duration, "duration", 0, "Drag duration")
	for _, flag := range []string{"target", "x", "y"} {
		_ = cmd.MarkFlagRequired(flag)
	}
	return cmd
}
