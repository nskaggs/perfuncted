package main

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/spf13/cobra"
)

func addFindSourceFlags(cmd *cobra.Command, rect, imagePath *string) {
	cmd.Flags().StringVar(rect, "rect", "", "search region as x0,y0,x1,y1 (image pixels with --image)")
	cmd.Flags().StringVar(imagePath, "image", "", "search a PNG file or one PNG from stdin (-) and return image-pixel coordinates without desktop access")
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
	if cmd.Flags().Changed("image") && imagePath == "" {
		return image.Rectangle{}, fmt.Errorf("--image requires a PNG path")
	}
	if cmd.Flags().Changed("rect") {
		return parseRect(rect)
	}
	return image.Rectangle{}, nil
}

type colorSearch struct {
	rect, imagePath, until string
	tolerance              int
	timeout                time.Duration
}

func (q colorSearch) targetColor(target string) (color.RGBA, error) {
	c, err := parseColor(target)
	if err != nil {
		return color.RGBA{}, err
	}
	if q.tolerance < 0 || q.tolerance > 255 {
		return color.RGBA{}, fmt.Errorf("invalid --tolerance %d (want 0..255)", q.tolerance)
	}
	return c, nil
}

func (q colorSearch) run(ctx context.Context, openPF sessionOpener, out io.Writer, target string, script *scriptRunner) error {
	r, err := parseRect(q.rect)
	if err != nil {
		return err
	}
	c, err := q.targetColor(target)
	if err != nil {
		return err
	}
	if script != nil && script.checkOnly {
		return nil
	}
	if q.until != "" {
		if script != nil {
			if _, err = script.session(ctx); err != nil {
				return err
			}
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, q.timeout)
		defer cancel()
	}
	if script == nil {
		ctx = contextutil.WithScreenGrabStartup(ctx, r)
	}
	pf, err := openPF(ctx)
	if err != nil {
		return err
	}
	if script == nil {
		defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	}
	pt, err := q.find(ctx, pf, r, c)
	if err != nil || q.until == "absent" {
		return err
	}
	return writeCLIOutputContext(ctx, out, "%d,%d\n", pt.X, pt.Y)
}

func (q colorSearch) runImage(cmd *cobra.Command, target string, script *scriptRunner) error {
	rect, err := findCaptureRect(cmd, q.rect, q.imagePath)
	if err != nil {
		return err
	}
	c, err := q.targetColor(target)
	if err != nil {
		return err
	}
	if script != nil && script.checkOnly {
		return nil
	}
	ctx := cmd.Context()
	img, err := decodeFindRegion(ctx, cmd.InOrStdin(), q.imagePath, "source PNG", rect)
	if err != nil {
		return err
	}
	pt, err := find.FindColor(ctx, staticColorFrame{img}, image.Rectangle{}, c, q.tolerance)
	if err != nil {
		return err
	}
	return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "%d,%d\n", pt.X, pt.Y)
}

// staticColorFrame lets FindColor scan an already captured PNG.
type staticColorFrame struct{ image.Image }

func (f staticColorFrame) Grab(context.Context, image.Rectangle) (image.Image, error) {
	return f.Image, nil
}

func (q colorSearch) find(ctx context.Context, pf *perfuncted.Session, r image.Rectangle, c color.RGBA) (image.Point, error) {
	screen := pf.Screen()
	if q.until == "" {
		return screen.WithContext(ctx).FindColor(r, c, q.tolerance) //nolint:contextcheck // The scoped handle binds the caller context.
	}
	var point image.Point
	condition := perfuncted.Predicate("color "+q.until, func(ctx context.Context) (bool, error) {
		var err error
		point, err = screen.WithContext(ctx).FindColor(r, c, q.tolerance) //nolint:contextcheck // The scoped handle binds the poll context.
		if errors.Is(err, find.ErrNotFound) {
			return q.until == "absent", nil
		}
		return q.until == "present" && err == nil, err
	})
	err := pf.WithContext(ctx).WithTimeout(q.timeout).Wait(condition, perfuncted.WaitFailFast()) //nolint:contextcheck // The scoped session binds the command deadline.
	return point, err
}

func findColorCmd(openPF sessionOpener, script *scriptRunner) *cobra.Command {
	var q colorSearch
	cmd := &cobra.Command{
		Use:   "color RRGGBB",
		Short: "Find the first pixel matching a colour within tolerance",
		Long: `Find the first pixel matching a colour within tolerance.
Use --rect to search a live region or --image to search a PNG file.
Combine --image and --rect to search only part of the PNG.
Use --image - to read one complete PNG from stdin outside scripts.
PNG matches are x,y pixels from the top left of the image. For transparent
pixels, RGB is compared after premultiplying by alpha.
Live matches are desktop coordinates. With --until present, wait for a match.
With --until absent, wait for no match and exit silently.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if script != nil {
				if err := validateScriptFindSource(cmd, q.imagePath); err != nil {
					return err
				}
			}
			if cmd.Flags().Changed("until") && q.until != "present" && q.until != "absent" {
				return fmt.Errorf("--until must be present or absent")
			}
			if cmd.Flags().Changed("timeout") && q.until == "" {
				return fmt.Errorf("--timeout requires --until")
			}
			if q.timeout <= 0 {
				return fmt.Errorf("--timeout must be positive")
			}
			if cmd.Flags().Changed("image") {
				return q.runImage(cmd, args[0], script)
			}
			return q.run(cmd.Context(), openPF, cmd.OutOrStdout(), args[0], script)
		},
	}
	f := cmd.Flags()
	decimalIntVar(f, &q.tolerance, "tolerance", 0, "per-channel tolerance (0-255)")
	f.StringVar(&q.until, "until", "", "wait for the color to be present or absent")
	f.DurationVar(&q.timeout, "timeout", 5*time.Second, "maximum time to wait for --until")
	addFindSourceFlags(cmd, &q.rect, &q.imagePath)
	return cmd
}

func waitHashCmd(openPF sessionOpener, script *scriptRunner) *cobra.Command {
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
			ctx := cmd.Context()
			if script == nil {
				ctx = contextutil.WithScreenHashWaitStartup(ctx, r)
			}
			return runRegionWait(ctx, timeout, openPF, script, func(ctx context.Context, pf *perfuncted.Session) error {
				h, err := pf.Screen().WithContext(ctx).WithTimeout(timeout).WaitFor(r, want, poll) //nolint:contextcheck // WithContext binds the wait deadline.
				if err != nil {
					return err
				}
				return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "0x%08x\n", h)
			})
		},
	}
	waitFor.Flags().StringVar(&waitForRectFlag, "rect", "0,0,100,100", "x0,y0,x1,y1 matching the region used by pf screen hash")
	waitFor.Flags().StringVar(&waitForPollFlag, "poll", "50ms", "poll interval")
	waitFor.Flags().StringVar(&waitForTimeoutFlag, "timeout", "5s", "timeout duration")

	return waitFor
}

func visualWaitCmd(openPF, windowOpen sessionOpener) *cobra.Command {
	cmd := &cobra.Command{
		Use: "wait", Short: "Wait for a visual condition",
		Long: "Wait for a visual condition. Use change for the first change, stable for an unchanged region, or settle for a change followed by stability. Use pf find color, pf find image, or pf find text with --until present or --until absent.",
	}
	cmd.AddCommand(waitHashCmd(openPF, nil), waitChangeCmd(openPF, windowOpen, nil), waitStableCmd(openPF, windowOpen, nil), waitMatchCmd(openPF, nil))

	// Manual wrappers for additional Screen find APIs
	var vfRect, vfPoll, vfTimeout string
	var vfStable int
	waitForVisibleChange := &cobra.Command{
		Use:    "visible-change",
		Hidden: true,
		Short:  "Wait until a region's visible content changes (useful for animations/loads)",
		Args:   cobra.NoArgs,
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

	cmd.AddCommand(waitForVisibleChange, waitPredicateCmd(openPF), waitSettleCmd(openPF, windowOpen, nil))
	return cmd
}

// Open before starting the command timer, unless the wait is already over.
func (s *scriptRunner) prepareTimedSession(ctx context.Context, timeout time.Duration) error {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if timeout == 0 {
		return context.DeadlineExceeded
	}
	_, err := s.session(ctx)
	return err
}

func runRegionWait(ctx context.Context, timeout time.Duration, openPF sessionOpener, script *scriptRunner, run func(context.Context, *perfuncted.Session) error) error {
	var pf *perfuncted.Session
	if script != nil {
		if script.checkOnly {
			return nil
		}
		if err := script.prepareTimedSession(ctx, timeout); err != nil {
			return err
		}
		pf = script.pf
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if script == nil {
		var err error
		pf, err = openPF(ctx)
		if err != nil {
			return err
		}
		defer pf.Close() //nolint:contextcheck // Session cleanup must complete after caller cancellation.
	}
	return run(ctx, pf)
}

func waitMatchCmd(openPF sessionOpener, script *scriptRunner) *cobra.Command {
	var pollFlag, timeoutFlag string
	cmd := &cobra.Command{
		Use:   "match RECT=HASH [RECT=HASH ...]",
		Short: "Scan regions in the supplied order until one matches its paired hash",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rects, wants, err := parseMatchPairs(args)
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
			return runRegionWait(cmd.Context(), timeout, openPF, script, func(ctx context.Context, pf *perfuncted.Session) error {
				res, err := pf.Screen().WithContext(ctx).WithTimeout(timeout).ScanFor(rects, wants, poll) //nolint:contextcheck // WithContext binds the wait deadline.
				if err != nil {
					return err
				}
				return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "match %v -> 0x%08x\n", res.Rect, res.Hash)
			})
		},
	}
	cmd.Flags().StringVar(&pollFlag, "poll", "50ms", "poll interval")
	cmd.Flags().StringVar(&timeoutFlag, "timeout", "5s", "timeout duration")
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
			if cmd.Flags().Changed("capture-initial") && !captureInitial {
				return fmt.Errorf("wait change: --capture-initial=false is not supported; supply --initial instead")
			}
			capture := !cmd.Flags().Changed("initial")
			if !capture {
				if initial, err = parseHash(initialFlag); err != nil {
					return err
				}
			}
			if script != nil {
				if script.checkOnly {
					return nil
				}
				if startErr := script.prepareTimedSession(cmd.Context(), timeout); startErr != nil {
					return startErr
				}
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			if hasWindow {
				read := func(ctx context.Context, source windowHashSource) (uint32, error) {
					return source.waitForChange(ctx, initial, capture, poll)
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
			if capture {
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
	cmd.Flags().StringVar(&initialFlag, "initial", "", "previous hash (decimal or 0xhex); omit to capture the current region or window")
	cmd.Flags().BoolVar(&captureInitial, "capture-initial", false,
		"capture current region hash and wait for it to change")
	cmd.Flags().StringVar(&pollFlag, "poll", "50ms", "poll interval")
	cmd.Flags().StringVar(&timeoutFlag, "timeout", "5s", "timeout duration")
	cmd.MarkFlagsMutuallyExclusive("initial", "capture-initial")
	_ = cmd.Flags().MarkHidden("capture-initial")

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
			if script != nil {
				if script.checkOnly {
					return nil
				}
				if startErr := script.prepareTimedSession(cmd.Context(), timeout); startErr != nil {
					return startErr
				}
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
	cmd.AddCommand(findColorCmd(openPF, nil), findTemplateCmd(openPF, nil), findTextCmd(openPF, defaultTextRecognizer, nil))
	return cmd
}
