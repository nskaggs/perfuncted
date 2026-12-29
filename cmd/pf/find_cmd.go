package main

import (
	"context"
	"fmt"
	"image"
	"io"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/spf13/cobra"
)

func addFindSourceFlags(cmd *cobra.Command, rect, imagePath *string) {
	cmd.Flags().StringVar(rect, "rect", "", "capture region as x0,y0,x1,y1")
	cmd.Flags().StringVar(imagePath, "image", "", "search a PNG file or stdin (-) and return image-pixel coordinates without desktop access")
	cmd.MarkFlagsMutuallyExclusive("rect", "image")
	cmd.MarkFlagsOneRequired("rect", "image")
	cmd.MarkFlagsMutuallyExclusive("until", "image")
}

func validateScriptFindSource(cmd *cobra.Command, imagePath string) error {
	if err := cmd.ValidateFlagGroups(); err != nil {
		return err
	}
	if imagePath == "-" {
		return fmt.Errorf("--image requires a PNG file in scripts")
	}
	return nil
}

func findCaptureRect(cmd *cobra.Command, rect, imagePath string) (image.Rectangle, error) {
	if cmd.Flags().Changed("rect") {
		return parseRect(rect)
	}
	if imagePath == "" {
		return image.Rectangle{}, fmt.Errorf("--image requires a PNG path")
	}
	return image.Rectangle{}, nil
}

//nolint:gocyclo // Cobra command assembly is intentionally centralized
func writeFindColor(ctx context.Context, openPF sessionOpener, out io.Writer, rect, target string, tolerance int) error {
	r, err := parseRect(rect)
	if err != nil {
		return err
	}
	c, err := parseColor(target)
	if err != nil {
		return err
	}
	if tolerance < 0 || tolerance > 255 {
		return fmt.Errorf("invalid --tolerance %d (want 0..255)", tolerance)
	}
	ctx = contextutil.WithScreenGrabStartup(ctx, r)
	pf, err := openPF(ctx)
	if err != nil {
		return err
	}
	defer pf.Close()                                                   //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	pt, err := pf.Screen().WithContext(ctx).FindColor(r, c, tolerance) //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return err
	}
	out, closeOutput, err := cancellableOutput(ctx, out)
	if err != nil {
		return err
	}
	defer closeOutput()
	return writeCLIOutput(out, "%d,%d\n", pt.X, pt.Y)
}

//nolint:gocyclo // Independent Cobra subcommands and their validation closures are counted together by this heuristic.
func visualWaitCmd(openPF, windowOpen sessionOpener) *cobra.Command {
	cmd := &cobra.Command{
		Use: "wait", Short: "Wait for a visual condition",
		Long: "Wait for a visual condition. Use pf find image or pf find text with --until present or --until absent to wait for an image or recognized text.",
	}

	var waitForRectFlag, waitForPollFlag, waitForTimeoutFlag string

	waitFor := &cobra.Command{
		Use:   "hash HASH",
		Short: "Wait until a region's pixel hash equals the provided hash (decimal or 0xhex)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := parseRect(waitForRectFlag)
			if err != nil {
				return err
			}
			want, err := parseHash(args[0])
			if err != nil {
				return err
			}
			poll, err := parseDuration(waitForPollFlag, 50*time.Millisecond)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(waitForTimeoutFlag, 5*time.Second)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(contextutil.WithScreenHashWaitStartup(cmd.Context(), r), timeout)
			defer cancel()
			pf, err := openPF(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			h, err := pf.Screen().WithContext(ctx).WithTimeout(timeout).WaitFor(r, want, poll)
			if err != nil {
				return err
			}
			return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "0x%08x\n", h)
		},
	}
	waitFor.Flags().StringVar(&waitForRectFlag, "rect", "0,0,100,100", "x0,y0,x1,y1 matching the region used by pf screen hash")
	waitFor.Flags().StringVar(&waitForPollFlag, "poll", "50ms", "poll interval")
	waitFor.Flags().StringVar(&waitForTimeoutFlag, "timeout", "5s", "timeout duration")

	var scanForPollFlag, scanForTimeoutFlag string
	scanFor := &cobra.Command{
		Use:   "match RECT=HASH [RECT=HASH ...]",
		Short: "Scan regions in the supplied order until one matches its paired hash",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rects, wants, err := parseMatchPairs(args)
			if err != nil {
				return err
			}
			poll, err := parseDuration(scanForPollFlag, 50*time.Millisecond)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(scanForTimeoutFlag, 5*time.Second)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			pf, err := openPF(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			res, err := pf.Screen().WithContext(ctx).WithTimeout(timeout).ScanFor(rects, wants, poll)
			if err != nil {
				return err
			}
			return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "match %v -> 0x%08x\n", res.Rect, res.Hash)
		},
	}
	scanFor.Flags().StringVar(&scanForPollFlag, "poll", "50ms", "poll interval")
	scanFor.Flags().StringVar(&scanForTimeoutFlag, "timeout", "5s", "timeout duration")

	cmd.AddCommand(waitFor, waitChangeCmd(openPF, windowOpen, nil), waitStableCmd(openPF, windowOpen, nil), scanFor)

	// Manual wrappers for additional Screen find APIs
	var vfRect, vfPoll, vfTimeout string
	var vfStable int
	waitForVisibleChange := &cobra.Command{
		Use:   "visible-change",
		Short: "Wait until a region's visible content changes (useful for animations/loads)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if vfStable < 1 {
				return fmt.Errorf("--stable must be at least 1")
			}
			r, err := parseRect(vfRect)
			if err != nil {
				return err
			}
			poll, err := parseDuration(vfPoll, 50*time.Millisecond)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(vfTimeout, 5*time.Second)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			pf, err := openPF(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			screen := pf.Screen().WithContext(ctx)
			var h uint32
			if vfStable > 1 {
				h, err = screen.WithTimeout(timeout).WaitForSettle(r, nil, vfStable, poll)
			} else {
				initial, captureErr := screen.GrabRegionHash(r)
				if captureErr != nil {
					return captureErr
				}
				h, err = screen.WithTimeout(timeout).WaitForChange(r, initial, poll)
			}
			if err != nil {
				return err
			}
			return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "0x%08x\n", h)
		},
	}
	waitForVisibleChange.Flags().StringVar(&vfRect, "rect", "0,0,100,100", "x0,y0,x1,y1")
	waitForVisibleChange.Flags().StringVar(&vfPoll, "poll", "50ms", "poll interval")
	waitForVisibleChange.Flags().StringVar(&vfTimeout, "timeout", "5s", "timeout duration")
	decimalIntVar(waitForVisibleChange.Flags(), &vfStable, "stable", 3, "consecutive identical samples required")

	cmd.AddCommand(waitForVisibleChange, waitPredicateCmd(openPF), waitSettleCmd(openPF, windowOpen))
	return cmd
}

//nolint:gocyclo // Keep shared flag validation and the window and region paths together.
func waitChangeCmd(openPF, windowOpen sessionOpener, script *scriptRunner) *cobra.Command {
	var rectFlag, initialFlag, pollFlag, timeoutFlag string
	var captureInitial bool
	var windowFlags monitorWindowFlags
	cmd := &cobra.Command{
		Use:   "change",
		Short: "Wait until a region's pixel hash changes from an initial value",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if script != nil {
				if err := cmd.ValidateFlagGroups(); err != nil {
					return err
				}
			}
			selector, hasWindow, err := parseScreenWindowSelector(cmd, windowFlags.id, windowFlags.pid, "")
			if err != nil {
				return err
			}
			r, err := parseRect(rectFlag)
			if err != nil {
				return err
			}
			poll, err := parseDuration(pollFlag, 50*time.Millisecond)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(timeoutFlag, 5*time.Second)
			if err != nil {
				return err
			}
			var initial uint32
			if !captureInitial {
				if initial, err = parseHash(initialFlag); err != nil {
					return err
				}
			}
			if script != nil && script.checkOnly {
				return nil
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			if hasWindow {
				read := func(ctx context.Context, source windowHashSource) (uint32, error) {
					return source.waitForChange(ctx, initial, captureInitial, poll)
				}
				if script != nil {
					return writeWindowHashFromSession(ctx, cmd.OutOrStdout(), script.pf, selector, read)
				}
				return writeWindowHash(ctx, cmd.OutOrStdout(), windowOpen, selector, read)
			}
			var pf *perfuncted.Session
			if script != nil {
				pf = script.pf
			} else {
				ctx = contextutil.WithScreenHashWaitStartup(ctx, r)
				pf, err = openPF(ctx)
				if err != nil {
					return err
				}
				defer pf.Close()
			}
			if captureInitial {
				if initial, err = pf.Screen().WithContext(ctx).GrabRegionHash(r); err != nil {
					return err
				}
			}
			h, err := pf.Screen().WithContext(ctx).WithTimeout(timeout).WaitForChange(r, initial, poll)
			if err != nil {
				return err
			}
			return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "0x%08x\n", h)
		},
	}
	cmd.Flags().StringVar(&rectFlag, "rect", "0,0,100,100", "x0,y0,x1,y1")
	cmd.Flags().StringVar(&initialFlag, "initial", "", "hash of the same region or window (decimal or 0xhex)")
	cmd.Flags().BoolVar(&captureInitial, "capture-initial", false,
		"capture current region hash and wait for it to change")
	cmd.Flags().StringVar(&pollFlag, "poll", "50ms", "poll interval")
	cmd.Flags().StringVar(&timeoutFlag, "timeout", "5s", "timeout duration")
	cmd.MarkFlagsMutuallyExclusive("initial", "capture-initial")
	cmd.MarkFlagsOneRequired("initial", "capture-initial")
	windowFlags.bind(cmd)
	return cmd
}

//nolint:gocyclo // Keep shared flag validation and the window and region paths together.
func waitStableCmd(openPF, windowOpen sessionOpener, script *scriptRunner) *cobra.Command {
	var rectFlag, pollFlag, timeoutFlag string
	var samples int
	var initialFlag string
	var windowFlags monitorWindowFlags
	cmd := &cobra.Command{
		Use:   "stable",
		Short: "Wait until a region's pixel hash is stable for N consecutive samples",
		Args:  cobra.NoArgs,
		Long: `Polls a screen region until its pixel hash is unchanged for --stable consecutive
samples. Pairs with wait change: use wait change to detect when something
starts (e.g. navigation begins), then wait stable to detect when it finishes.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if samples < 1 {
				return fmt.Errorf("--stable must be at least 1")
			}
			selector, hasWindow, err := parseScreenWindowSelector(cmd, windowFlags.id, windowFlags.pid, "")
			if err != nil {
				return err
			}
			r, err := parseRect(rectFlag)
			if err != nil {
				return err
			}
			poll, err := parseDuration(pollFlag, 200*time.Millisecond)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(timeoutFlag, 30*time.Second)
			if err != nil {
				return err
			}
			var initial uint32
			fromInitial := cmd.Flags().Changed("initial")
			if fromInitial {
				initial, err = parseHash(initialFlag)
				if err != nil {
					return err
				}
			}
			if script != nil && script.checkOnly {
				return nil
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			var pf *perfuncted.Session
			switch {
			case script != nil:
				pf = script.pf
			case hasWindow:
				pf, err = windowOpen(ctx)
			default:
				ctx = contextutil.WithScreenHashWaitStartup(ctx, r)
				pf, err = openPF(ctx)
			}
			if err != nil {
				return err
			}
			if script == nil {
				defer pf.Close()
			}
			if hasWindow {
				return writeWindowHashFromSession(ctx, cmd.OutOrStdout(), pf, selector, func(ctx context.Context, source windowHashSource) (uint32, error) {
					return source.waitForStable(ctx, initial, false, samples, poll)
				})
			}
			var h uint32
			bundle := pf.Screen().WithContext(ctx).WithTimeout(timeout)
			if fromInitial {
				h, err = bundle.WaitForNoChangeFrom(r, initial, samples, poll)
			} else {
				h, err = bundle.WaitForNoChange(r, samples, poll)
			}
			if err != nil {
				return err
			}
			return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "0x%08x\n", h)
		},
	}
	cmd.Flags().StringVar(&initialFlag, "initial", "", "hash of the same region or window (decimal or 0xhex)")
	cmd.Flags().StringVar(&rectFlag, "rect", "0,0,100,100", "x0,y0,x1,y1")
	decimalIntVar(cmd.Flags(), &samples, "stable", 5,
		"consecutive identical samples required")
	cmd.Flags().StringVar(&pollFlag, "poll", "200ms", "poll interval")
	cmd.Flags().StringVar(&timeoutFlag, "timeout", "30s", "timeout duration")
	windowFlags.bind(cmd)
	return cmd
}

func findCmd(openPF sessionOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "find", Short: "Locate rendered text, images, and colors"}
	var colorRectFlag string
	var colorTolerance int
	findColor := &cobra.Command{
		Use:   "color RRGGBB",
		Short: "Find the first pixel matching a colour within tolerance",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return writeFindColor(cmd.Context(), openPF, cmd.OutOrStdout(), colorRectFlag, args[0], colorTolerance)
		},
	}
	findColor.Flags().StringVar(&colorRectFlag, "rect", "", "search area x0,y0,x1,y1 (required)")
	decimalIntVar(findColor.Flags(), &colorTolerance, "tolerance", 0, "per-channel tolerance (0-255)")
	_ = findColor.MarkFlagRequired("rect")

	cmd.AddCommand(findColor, findTemplateCmd(openPF, nil), findTextCmd(openPF, defaultTextRecognizer, nil))
	return cmd
}
