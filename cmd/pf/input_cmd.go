package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/clipboard"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
)

func inputCommandGroup() *cobra.Command {
	return &cobra.Command{
		Use:   "input",
		Short: "Mouse and keyboard injection",
		Long:  "Mouse and keyboard injection. X11 XTEST and wlroots virtual keyboard input use zero artificial key delay by default. Use --delay on type or sendkeys to override pacing (0 to 1s); PF_X11_INPUT_DELAY and PF_WAYLAND_KEY_DELAY remain environment defaults. Other input backends and mouse hold intervals have independent timing policies.",
	}
}

func inputLocationCmd(openPF, openInputWindow sessionOpener) *cobra.Command {
	var locationOutput string
	location := &cobra.Command{
		Use:   "location",
		Short: "Print current pointer location",
		Long:  "Print current pointer location as x,y or JSON. JSON reports fresh GNOME global logical coordinates (1:1) or X11 root framebuffer pixels (native 1:1, not monitor scaling). Signed coordinates and origin zero are valid. observedAt is the local observation receipt time, not an atomic guarantee for subsequent input. Portal/EIS, virtual pointer, uinput and unverified KDE routes return unsupported in JSON; plain output retains its existing fallback.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if locationOutput != "plain" && locationOutput != "json" {
				return fmt.Errorf("invalid location output %q", locationOutput)
			}
			if locationOutput == "plain" {
				return locatePointer(cmd.Context(), openPF, openInputWindow, cmd.OutOrStdout())
			}
			pf, err := openPF(contextutil.WithPointerQueryStartup(cmd.Context()))
			if err != nil {
				return err
			}
			defer pf.Close()
			result, err := pf.Input().WithContext(cmd.Context()).ObservePointer()
			if err != nil {
				return err
			}
			return newCLIJSONEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}

	location.Flags().StringVar(&locationOutput, "output", "plain", "Output format: plain or json (authoritative input provider only)")
	return location
}

func locatePointer(ctx context.Context, openPF, openInputWindow sessionOpener, out io.Writer) error {
	pf, err := openPF(contextutil.WithPointerQueryStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close()                                           //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	x, y, err := pf.Input().WithContext(ctx).PointerLocation() //nolint:contextcheck // The scoped handle already binds the caller context.
	return writePointerLocation(ctx, openInputWindow, out, x, y, err)
}

func hostX11InputRuntime() env.Runtime {
	// The uinput fallback also uses display routing to resolve its bounds.
	return env.CurrentFor("DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "WAYLAND_SOCKET")
}

func locateHostPointer(ctx context.Context, openInputWindow sessionOpener, out io.Writer) error {
	ctx = contextutil.Default(ctx)
	policy := perfuncted.DefaultTimeoutPolicy
	startup, stopStartup := context.WithTimeout(contextutil.WithPointerQueryStartup(ctx), policy.Startup)
	backend, err := input.OpenRuntimeContext(startup, hostX11InputRuntime(), 0, 0)
	startupErr := contextutil.ErrorWithCause(startup)
	stopStartup()
	if backend != nil {
		defer backend.Close()
	}
	if startupErr != nil {
		return startupErr
	}
	if err != nil {
		return &perfuncted.CapabilityError{
			Capability: perfuncted.CapabilityInput,
			Operation:  "open",
			Err:        errors.Join(perfuncted.ErrUnavailable, err),
		}
	}
	const operation = "pointer-location"
	if provider, ok := backend.(interface{ SupportedOperations() []string }); ok &&
		!slices.Contains(provider.SupportedOperations(), operation) {
		err := &perfuncted.CapabilityError{Capability: perfuncted.CapabilityInput, Operation: operation, Err: perfuncted.ErrUnsupported}
		return writePointerLocation(ctx, openInputWindow, out, 0, 0, err)
	}
	query, stopQuery := context.WithTimeout(ctx, policy.Short)
	x, y, err := backend.PointerLocation(query)
	queryErr := contextutil.ErrorWithCause(query)
	stopQuery()
	if queryErr != nil {
		return queryErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if err != nil {
		var unsupported capability.UnsupportedError
		if errors.Is(err, input.ErrNotSupported) || errors.As(err, &unsupported) {
			err = errors.Join(perfuncted.ErrUnsupported, err)
		}
		err = &perfuncted.OperationError{Capability: perfuncted.CapabilityInput, Operation: operation, Err: err}
	}
	return writePointerLocation(ctx, openInputWindow, out, x, y, err)
}

func writePointerLocation(ctx context.Context, openInputWindow sessionOpener, out io.Writer, x, y int, err error) error {
	if errors.Is(err, perfuncted.ErrUnsupported) && openInputWindow != nil {
		// KDE can query the composited cursor through its window backend
		// when the input backend only offers injection.
		other, openErr := openInputWindow(ctx)
		if openErr == nil {
			x, y, err = other.Windows().WithContext(ctx).CursorPosition() //nolint:contextcheck // The scoped handle already binds the caller context.
			_ = other.Close()                                             //nolint:contextcheck // Cleanup must run even when the caller has canceled.
		}
	}
	if err != nil {
		return err
	}
	return writeCLIOutput(out, "%d,%d\n", x, y)
}

// runHostPointerAction uses the selected backend when it confirms delivery.
// Other providers retain the normal session handling.
//
//nolint:gocyclo // Fast-path eligibility, backend fallback and pointer mutation/cleanup must retain their ordered boundaries.
func runHostPointerAction(ctx context.Context, out io.Writer, x, y int, onX11, click bool) (bool, error) {
	start := ctx
	if onX11 {
		start = contextutil.WithPointerMoveStartup(ctx)
	}
	startup, stop := context.WithTimeout(start, perfuncted.DefaultTimeoutPolicy.Startup)
	var rt env.Runtime
	if onX11 {
		rt = hostX11InputRuntime()
	} else {
		rt = env.Current()
	}
	backend, err := input.OpenPointerRuntimeContext(startup, rt, 0, 0)
	startupErr := contextutil.ErrorWithCause(startup)
	stop()
	if backend != nil {
		defer backend.Close()
	}
	if startupErr != nil {
		return true, startupErr
	}
	if err != nil {
		return false, nil
	}
	var perform func(context.Context, int, int) error
	if onX11 {
		if x11, ok := backend.(*input.XTestBackend); ok {
			perform = x11.MouseMove
		}
	} else if wayland, ok := backend.(interface {
		MouseMoveAndFlush(context.Context, int, int) error
		MouseClick(context.Context, int, int, int) error
	}); ok {
		perform = wayland.MouseMoveAndFlush
		if click {
			perform = func(ctx context.Context, x, y int) error {
				return wayland.MouseClick(ctx, x, y, 1)
			}
		}
	}
	if perform == nil {
		return false, nil
	}
	query, stop := context.WithTimeout(ctx, perfuncted.DefaultTimeoutPolicy.Short)
	defer stop()
	err = perform(query, x, y)
	if cause := contextutil.ErrorWithCause(query); cause != nil {
		return true, cause
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true, err
	}
	if err != nil {
		operation := "pointer"
		if click {
			operation = "click"
		}
		var unsupported capability.UnsupportedError
		if errors.Is(err, input.ErrNotSupported) || errors.As(err, &unsupported) {
			err = errors.Join(perfuncted.ErrUnsupported, err)
		}
		return true, &perfuncted.OperationError{Capability: perfuncted.CapabilityInput, Operation: operation, Err: err}
	}
	if click {
		return true, writeCLIOutput(out, "clicked button %d at %d,%d\n", 1, x, y)
	}
	return true, writeCLIOutput(out, "moved to %d,%d\n", x, y)
}

func movePointerDirect(ctx context.Context, openPF sessionOpener, out io.Writer, cfg *cliConfig, x, y int) error {
	pf, err := openPF(ctx)
	if err != nil {
		return err
	}
	defer pf.Close()                                                    //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	if err := pf.Input().WithContext(ctx).MouseMove(x, y); err != nil { //nolint:contextcheck // The scoped handle already binds the caller context.
		return err
	}
	if cfg != nil && cfg.sync {
		if err := pf.Input().WithContext(ctx).Sync(); err != nil { //nolint:contextcheck // The scoped handle already binds the caller context.
			return err
		}
	}
	return writeCLIOutput(out, "moved to %d,%d\n", x, y)
}

//nolint:gocyclo // Cobra command assembly is intentionally centralized
func inputCmd(
	openPF sessionOpener,
	cfg *cliConfig,
	inputWindowOpeners ...sessionOpener,
) *cobra.Command {
	var openInputWindow sessionOpener
	if len(inputWindowOpeners) > 0 {
		openInputWindow = inputWindowOpeners[0]
	}
	var openInputOutput, openInputDialog, openInputObserver sessionOpener
	if len(inputWindowOpeners) > 1 {
		openInputOutput = inputWindowOpeners[1]
	}
	if len(inputWindowOpeners) > 2 {
		openInputDialog = inputWindowOpeners[2]
	}
	if len(inputWindowOpeners) > 3 {
		openInputObserver = inputWindowOpeners[3]
	}
	openPointer := openPF
	if len(inputWindowOpeners) > 4 {
		openPointer = inputWindowOpeners[4]
	}
	cmd := inputCommandGroup()
	syncIf := inputCommandSync(cfg)

	var mx, my, button int
	var motionDuration, motionEasing string
	var motionCurve float64
	var motionVariation int
	var motionSeed uint64
	var fromX, fromY int
	motionOpts := func() (input.MotionOptions, error) {
		duration, err := parseDuration(motionDuration, 0)
		if err != nil {
			return input.MotionOptions{}, err
		}
		return input.MotionOptions{Duration: duration, Easing: motionEasing, Curve: motionCurve, Variation: motionVariation, Seed: motionSeed}, nil
	}
	addMotionFlags := func(c *cobra.Command) {
		c.Flags().StringVar(&motionDuration, "duration", "0", "motion duration (0 means direct; max 10s)")
		c.Flags().StringVar(&motionEasing, "easing", "linear", "linear or ease-in-out")
		c.Flags().Float64Var(&motionCurve, "curve", 0, "perpendicular curve fraction (-0.5..0.5)")
		c.Flags().IntVar(&motionVariation, "variation", 0, "seeded coordinate variation in units (0..16)")
		c.Flags().Uint64Var(&motionSeed, "seed", 0, "variation seed")
	}

	move := &cobra.Command{
		Use:   "move",
		Short: "Move mouse to absolute coordinates",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := motionOpts()
			if err != nil {
				return err
			}
			if validationErr := input.ValidateMotionOptions(opts); validationErr != nil {
				return validationErr
			}
			if cmd.Flags().Changed("from-x") != cmd.Flags().Changed("from-y") {
				return fmt.Errorf("from-x and from-y must both be supplied")
			}
			if opts.Duration == 0 {
				return movePointerDirect(cmd.Context(), openPointer, cmd.OutOrStdout(), cfg, mx, my)
			}
			pf, err := openPointer(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			var origin *image.Point
			if cmd.Flags().Changed("from-x") {
				origin = &image.Point{X: fromX, Y: fromY}
			}
			err = pf.Input().WithContext(cmd.Context()).MouseMoveSmooth(origin, image.Point{X: mx, Y: my}, opts)
			if err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "moved to %d,%d\n", mx, my)
		},
	}
	move.Flags().IntVar(&mx, "x", 0, "x coordinate")
	move.Flags().IntVar(&my, "y", 0, "y coordinate")
	addMotionFlags(move)
	move.Flags().IntVar(&fromX, "from-x", 0, "explicit start x (required with from-y)")
	move.Flags().IntVar(&fromY, "from-y", 0, "explicit start y (required with from-x)")

	var relX, relY int
	var verifyRelative bool
	moveRelative := &cobra.Command{
		Use:   "move-relative",
		Short: "Move pointer relative to its compositor-reported position",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if openInputWindow == nil {
				return fmt.Errorf("relative pointer movement requires window capability")
			}
			pf, err := openInputWindow(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			space, err := pf.Input().WithContext(cmd.Context()).PointerCoordinateSpace()
			if err != nil {
				return err
			}
			// KWin cursorPos is compositor-logical; never add its values to
			// physical framebuffer or unverified device coordinates.
			if string(space.Kind) != "global-logical" || space.ScaleX != 1 || space.ScaleY != 1 {
				return fmt.Errorf("cannot safely move relative to KWin cursor in pointer space %s with scale %g,%g", space.Kind, space.ScaleX, space.ScaleY)
			}
			x, y, err := pf.Input().WithContext(cmd.Context()).PointerLocation()
			if err != nil && errors.Is(err, perfuncted.ErrUnsupported) {
				x, y, err = pf.Windows().WithContext(cmd.Context()).CursorPosition()
			}
			if err != nil {
				return err
			}
			maxInt := int(^uint(0) >> 1)
			minInt := -maxInt - 1
			if (relX > 0 && x > maxInt-relX) || (relX < 0 && x < minInt-relX) ||
				(relY > 0 && y > maxInt-relY) || (relY < 0 && y < minInt-relY) {
				return fmt.Errorf("relative movement overflows pointer coordinates")
			}
			destX, destY := x+relX, y+relY
			if err := pf.Input().WithContext(cmd.Context()).MouseMove(destX, destY); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			if verifyRelative {
				verifiedX, verifiedY, readErr := pf.Windows().WithContext(cmd.Context()).CursorPosition()
				if readErr != nil {
					return fmt.Errorf("relative pointer position verification: %w", readErr)
				}
				if verifiedX != destX || verifiedY != destY {
					return fmt.Errorf("relative pointer move unverified: requested %d,%d, observed %d,%d", destX, destY, verifiedX, verifiedY)
				}
			}
			return writeCLIOutput(cmd.OutOrStdout(), "moved relative by %d,%d to %d,%d\n", relX, relY, destX, destY)
		},
	}
	moveRelative.Flags().IntVar(&relX, "dx", 0, "horizontal delta in compositor-logical pixels")
	moveRelative.Flags().IntVar(&relY, "dy", 0, "vertical delta in compositor-logical pixels")
	moveRelative.Flags().BoolVar(&verifyRelative, "verify", true, "confirm compositor cursor reached the target")
	cmd.AddCommand(moveRelative)

	var clickRepeat int
	var clickDelayFlag string
	click := &cobra.Command{
		Use:   "click",
		Short: "Click a mouse button at coordinates",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if clickRepeat < 0 {
				return fmt.Errorf("click repeat count must not be negative")
			}
			// Reject invalid timings before opening a potentially
			// authorization-prompting desktop input session.
			delay, err := parseDuration(clickDelayFlag, 0)
			if err != nil {
				return err
			}
			pf, err := openPointer(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			repeat := clickRepeat
			if repeat <= 0 {
				repeat = 1
			}
			var timer *time.Timer
			if delay > 0 && repeat > 1 {
				timer = time.NewTimer(delay)
				stopAndDrainTimer(timer)
				defer timer.Stop()
			}
			for i := 0; i < repeat; i++ {
				if err := pf.Input().WithContext(cmd.Context()).Click(mx, my, button); err != nil {
					return err
				}
				if i+1 < repeat && timer != nil {
					timer.Reset(delay)
					select {
					case <-cmd.Context().Done():
						stopAndDrainTimer(timer)
						return cmd.Context().Err()
					case <-timer.C:
					}
				}
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "clicked button %d at %d,%d\n", button, mx, my)
		},
	}
	click.Flags().IntVar(&mx, "x", 0, "x coordinate")
	click.Flags().IntVar(&my, "y", 0, "y coordinate")
	click.Flags().IntVar(&button, "button", 1, "1=left 2=middle 3=right")
	click.Flags().IntVar(&clickRepeat, "repeat", 1, "repeat count")
	click.Flags().StringVar(&clickDelayFlag, "delay", "0", "delay between clicks")

	doubleClick := &cobra.Command{
		Use:   "double-click",
		Short: "Double-click at coordinates",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(cmd.Context()).DoubleClick(mx, my); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "double-clicked at %d,%d\n", mx, my)
		},
	}
	doubleClick.Flags().IntVar(&mx, "x", 0, "x coordinate")
	doubleClick.Flags().IntVar(&my, "y", 0, "y coordinate")

	var x1, y1, x2, y2 int
	drag := &cobra.Command{
		Use:   "drag-and-drop",
		Short: "Drag from one coordinate to another (press, move, release)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := motionOpts()
			if err != nil {
				return err
			}
			if validationErr := input.ValidateMotionOptions(opts); validationErr != nil {
				return validationErr
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if opts.Duration == 0 {
				err = pf.Input().WithContext(cmd.Context()).DragAndDrop(x1, y1, x2, y2)
			} else {
				err = pf.Input().WithContext(cmd.Context()).DragAndDropSmooth(image.Point{X: x1, Y: y1}, image.Point{X: x2, Y: y2}, opts)
			}
			if err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "dragged %d,%d to %d,%d\n", x1, y1, x2, y2)
		},
	}
	drag.Flags().IntVar(&x1, "x1", 0, "start x")
	drag.Flags().IntVar(&y1, "y1", 0, "start y")
	drag.Flags().IntVar(&x2, "x2", 0, "end x")
	drag.Flags().IntVar(&y2, "y2", 0, "end y")
	addMotionFlags(drag)

	var crRect string
	clickCenter := &cobra.Command{
		Use:   "click-center",
		Short: "Click the center of a rectangle",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := parseRect(crRect)
			if err != nil {
				return err
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(cmd.Context()).ClickCenter(r); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "clicked center %d,%d\n", r.Min.X+r.Dx()/2, r.Min.Y+r.Dy()/2)
		},
	}
	clickCenter.Flags().StringVar(&crRect, "rect", "0,0,100,100", "x0,y0,x1,y1")

	keydown := &cobra.Command{
		Use:   "keydown <key>",
		Short: "Press and hold a key",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(cmd.Context()).KeyDown(args[0]); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "keydown %s\n", args[0])
		},
	}

	keyup := &cobra.Command{
		Use:   "keyup <key>",
		Short: "Release a held key",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(cmd.Context()).KeyUp(args[0]); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "keyup %s\n", args[0])
		},
	}

	var mdx, mdy, mdButton int
	//nolint:dupl // Symmetric press/release commands preserve the same validation and output UX.
	mousedown := &cobra.Command{
		Use:   "mousedown",
		Short: "Press a mouse button (optional coords)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if (mdx == -1) != (mdy == -1) {
				return fmt.Errorf("mousedown requires both --x and --y, or neither")
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if mdx != -1 && mdy != -1 {
				if err := pf.Input().WithContext(cmd.Context()).MouseMove(mdx, mdy); err != nil {
					return err
				}
			}
			if err := pf.Input().WithContext(cmd.Context()).MouseDown(mdButton); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "mousedown button %d at %d,%d\n", mdButton, mdx, mdy)
		},
	}
	mousedown.Flags().IntVar(&mdx, "x", -1, "x coordinate (optional)")
	mousedown.Flags().IntVar(&mdy, "y", -1, "y coordinate (optional)")
	mousedown.Flags().IntVar(&mdButton, "button", 1, "button number")

	var mux, muy, muButton int
	//nolint:dupl // Symmetric press/release commands preserve the same validation and output UX.
	mouseup := &cobra.Command{
		Use:   "mouseup",
		Short: "Release a mouse button (optional coords)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if (mux == -1) != (muy == -1) {
				return fmt.Errorf("mouseup requires both --x and --y, or neither")
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if mux != -1 && muy != -1 {
				if err := pf.Input().WithContext(cmd.Context()).MouseMove(mux, muy); err != nil {
					return err
				}
			}
			if err := pf.Input().WithContext(cmd.Context()).MouseUp(muButton); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "mouseup button %d at %d,%d\n", muButton, mux, muy)
		},
	}
	mouseup.Flags().IntVar(&mux, "x", -1, "x coordinate (optional)")
	mouseup.Flags().IntVar(&muy, "y", -1, "y coordinate (optional)")
	mouseup.Flags().IntVar(&muButton, "button", 1, "button number")

	location := inputLocationCmd(openPF, openInputWindow)
	coordinateSpace := &cobra.Command{
		Use:   "coordinate-space",
		Short: "Print the pointer backend coordinate space",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			info, err := pf.Input().WithContext(cmd.Context()).PointerCoordinateSpace()
			if err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "kind=%s scaleX=%g scaleY=%g\n", info.Kind, info.ScaleX, info.ScaleY)
		},
	}

	var clickWindowID, clickWindowLegacyID, clickWindowCapture string
	var clickWindowTitle string
	var clickWindowX, clickWindowY, clickWindowButton int
	clickWindow := &cobra.Command{
		Use:   "click-window",
		Short: "Click a window-relative point or a pixel from a window capture",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("capture") {
				if cmd.Flags().Changed("id") || cmd.Flags().Changed("window-id") || cmd.Flags().Changed("title") {
					return fmt.Errorf("--capture supplies the target; omit other window selectors")
				}
				if !cmd.Flags().Changed("x") || !cmd.Flags().Changed("y") {
					return fmt.Errorf("--capture requires --x and --y image pixel coordinates")
				}
				return clickFromWindowCapture(cmd, openInputWindow, syncIf, clickWindowCapture, image.Pt(clickWindowX, clickWindowY), clickWindowButton)
			}
			id := clickWindowID
			if cmd.Flags().Changed("id") {
				if cmd.Flags().Changed("window-id") {
					return fmt.Errorf("choose only one of --window-id and --id")
				}
				id = clickWindowLegacyID
			}
			if cmd.Flags().Changed("window-id") && strings.TrimSpace(id) == "" {
				return fmt.Errorf("--window-id must be nonempty")
			}
			if (id == "") == (clickWindowTitle == "") {
				return fmt.Errorf("specify exactly one of --window-id (or --id) and --title")
			}
			if openInputWindow == nil {
				return fmt.Errorf("click-window requires windows capability")
			}
			pf, err := openInputWindow(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			var target *perfuncted.Window
			if id != "" {
				target, err = findWindowByStableID(cmd.Context(), pf.Windows(), id)
			} else {
				target, err = findWindowByTitle(cmd.Context(), pf.Windows(), clickWindowTitle)
			}
			if err != nil {
				return err
			}
			info, err := target.WithContext(cmd.Context()).Info()
			if err != nil {
				return err
			}
			space, err := pf.Input().WithContext(cmd.Context()).PointerCoordinateSpace()
			if err != nil {
				return fmt.Errorf("cannot safely map window coordinates to current input backend: %w (use --input-backend remote-desktop on Wayland)", err)
			}
			px, py, err := windowRelativePoint(info, clickWindowX, clickWindowY, space)
			if err != nil {
				return err
			}
			if err := pf.Input().WithContext(cmd.Context()).Click(px, py, clickWindowButton); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "click event sent to window %s at %d,%d (backend %d,%d)\n", target.ID().String(), clickWindowX, clickWindowY, px, py)
		},
	}
	clickWindow.Flags().StringVar(&clickWindowID, "window-id", "", "stable ID from window discovery")
	clickWindow.Flags().StringVar(&clickWindowLegacyID, "id", "", "alias for --window-id")
	clickWindow.Flags().StringVar(&clickWindowTitle, "title", "", "unique window title substring")
	clickWindow.Flags().StringVar(&clickWindowCapture, "capture", "", "use window capture JSON metadata and image pixel coordinates (native X11/XTEST)")
	clickWindow.Flags().IntVar(&clickWindowX, "x", -1, "logical window-relative X (image pixel with --capture)")
	clickWindow.Flags().IntVar(&clickWindowY, "y", -1, "logical window-relative Y (image pixel with --capture)")
	clickWindow.Flags().IntVar(&clickWindowButton, "button", 1, "mouse button")
	cmd.AddCommand(clickWindow)
	var clickScreenX, clickScreenY, clickScreenButton int
	clickScreen := &cobra.Command{Use: "click-screen", Short: "Click at physical screenshot pixels via authoritative output and backend coordinates", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if clickScreenX < 0 || clickScreenY < 0 {
			return fmt.Errorf("screen coordinates must be non-negative")
		}
		if openInputOutput == nil {
			return fmt.Errorf("click-screen requires outputs capability")
		}
		pf, err := openInputOutput(cmd.Context())
		if err != nil {
			return err
		}
		defer pf.Close()
		outs, err := pf.Outputs().WithContext(cmd.Context()).List()
		if err != nil {
			return err
		}
		lx, ly, err := screenshotPointToLogical(outs, clickScreenX, clickScreenY)
		if err != nil {
			return err
		}
		space, err := pf.Input().WithContext(cmd.Context()).PointerCoordinateSpace()
		if err != nil {
			return fmt.Errorf("cannot map screenshot point to input backend: %w (use --input-backend remote-desktop on Wayland)", err)
		}
		fx, fy := math.Round(float64(lx)*space.ScaleX), math.Round(float64(ly)*space.ScaleY)
		// float64(math.MaxInt) rounds up to 2^63 on 64-bit hosts.
		// A value at that rounded limit already exceeds the largest int.
		if fx >= float64(math.MaxInt) || fx < float64(math.MinInt) || fy >= float64(math.MaxInt) || fy < float64(math.MinInt) {
			return fmt.Errorf("mapped screenshot point outside pointer range")
		}
		px, py := int(fx), int(fy)
		if err := pf.Input().WithContext(cmd.Context()).Click(px, py, clickScreenButton); err != nil {
			return err
		}
		if err := syncIf(cmd.Context(), pf); err != nil {
			return err
		}
		return writeCLIOutput(cmd.OutOrStdout(), "click event sent at screenshot %d,%d -> input %d,%d\n", clickScreenX, clickScreenY, px, py)
	}}
	clickScreen.Flags().IntVar(&clickScreenX, "x", -1, "physical screenshot X")
	clickScreen.Flags().IntVar(&clickScreenY, "y", -1, "physical screenshot Y")
	clickScreen.Flags().IntVar(&clickScreenButton, "button", 1, "mouse button")
	cmd.AddCommand(clickScreen)

	var fileTargetID, fileTargetTitle, filePath string
	var confirmFile bool
	selectFile := &cobra.Command{Use: "select-file", Short: "Select a local file in an existing native file picker, preserving clipboard", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if (fileTargetID == "") == (fileTargetTitle == "") {
			return fmt.Errorf("specify exactly one of --id or --title for the open file chooser")
		}
		if !filepath.IsAbs(filePath) {
			return fmt.Errorf("file path must be absolute")
		}
		st, err := os.Stat(filePath)
		if err != nil {
			return fmt.Errorf("file chooser path: %w", err)
		}
		if st.IsDir() {
			return fmt.Errorf("file chooser expects a regular file, not a directory")
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("file chooser path is not a regular file")
		}
		if openInputDialog == nil {
			return fmt.Errorf("select-file requires window and clipboard capabilities")
		}
		pf, err := openInputDialog(cmd.Context())
		if err != nil {
			return err
		}
		defer pf.Close()
		status := pf.Capability(perfuncted.CapabilityClipboard)
		typePath := errors.Is(status.Failure, clipboard.ErrNoClipboardTool) && pf.X11Display() != "" && pf.WaylandDisplay() == ""
		if status.Failure != nil && !typePath {
			return status.Failure
		}
		var target *perfuncted.Window
		if fileTargetID != "" {
			target, err = resolveWindowID(cmd.Context(), pf.Windows(), fileTargetID, true)
		} else {
			target, err = findWindowByTitle(cmd.Context(), pf.Windows(), fileTargetTitle)
		}
		if err != nil {
			return err
		}
		info := target.CachedInfo()
		if info.PID == 0 && info.AppID == "" && info.Class == "" {
			return fmt.Errorf("file chooser lacks independent identity: %w", perfuncted.ErrUnsupported)
		}
		if _, infoErr := target.WithContext(cmd.Context()).Info(); infoErr != nil {
			return infoErr
		}
		if activateErr := target.WithContext(cmd.Context()).Activate(); activateErr != nil {
			return activateErr
		}
		if waitErr := waitWindowActive(cmd.Context(), target, 2*time.Second, 50*time.Millisecond); waitErr != nil {
			return waitErr
		}
		if typePath {
			err = typeChooserPath(cmd.Context(), pf, target, filePath, confirmFile)
		} else {
			err = selectFileGuarded(cmd.Context(), pf, target, filePath, confirmFile)
		}
		if err != nil {
			return err
		}
		return writeCLIOutput(cmd.OutOrStdout(), "file chooser closed after selection: %s (not proof of cloud upload)\n", target.ID().String())
	}}
	selectFile.Flags().StringVar(&fileTargetID, "id", "", "stable window ID of open file chooser")
	selectFile.Flags().StringVar(&fileTargetTitle, "title", "", "unique file chooser title")
	selectFile.Flags().StringVar(&filePath, "path", "", "absolute path to existing file")
	selectFile.Flags().BoolVar(&confirmFile, "confirm", true, "press final Enter to accept selection")
	cmd.AddCommand(selectFile)

	cmd.AddCommand(move, click, doubleClick, drag, clickCenter,
		keyboardTextCmd(openPF, openInputWindow, syncIf, false), keyboardTextCmd(openPF, openInputWindow, syncIf, true), keydown, keyup, mousedown, mouseup, location, coordinateSpace, scrollCmd(openPF, cfg))

	sync := &cobra.Command{
		Use:   "sync",
		Short: "Synchronize the input backend with the compositor",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			return pf.Input().WithContext(cmd.Context()).Sync()
		},
	}
	cmd.AddCommand(sync)

	if openInputObserver != nil {
		cmd.AddCommand(inputStateCmd(openInputObserver))
		cmd.AddCommand(inputHotkeyCmd(openInputObserver))
	}

	return cmd
}

// ── scroll ─────────────────────────────────────────────────────────────────────────────

func scrollCmd(openPF sessionOpener, cfg *cliConfig) *cobra.Command {
	cmd := &cobra.Command{Use: "scroll", Short: "Scroll the mouse wheel"}
	syncIf := func(ctx context.Context, pf *perfuncted.Session) error {
		if cfg != nil && cfg.sync {
			return pf.Input().WithContext(ctx).Sync() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		}
		return nil
	}

	var clicks int

	up := &cobra.Command{
		Use:   "up",
		Short: "Scroll up by N clicks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(cmd.Context()).ScrollUp(clicks); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "scrolled up %d\n", clicks)
		},
	}
	up.Flags().IntVar(&clicks, "clicks", 3, "number of scroll clicks")

	down := &cobra.Command{
		Use:   "down",
		Short: "Scroll down by N clicks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(cmd.Context()).ScrollDown(clicks); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "scrolled down %d\n", clicks)
		},
	}
	down.Flags().IntVar(&clicks, "clicks", 3, "number of scroll clicks")

	cmd.AddCommand(up, down)

	left := &cobra.Command{
		Use:   "left",
		Short: "Scroll left by N clicks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(cmd.Context()).ScrollLeft(clicks); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "scrolled left %d\n", clicks)
		},
	}
	left.Flags().IntVar(&clicks, "clicks", 3, "number of scroll clicks")

	right := &cobra.Command{
		Use:   "right",
		Short: "Scroll right by N clicks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(cmd.Context()).ScrollRight(clicks); err != nil {
				return err
			}
			if err := syncIf(cmd.Context(), pf); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "scrolled right %d\n", clicks)
		},
	}
	right.Flags().IntVar(&clicks, "clicks", 3, "number of scroll clicks")

	cmd.AddCommand(left, right)
	return cmd
}

// inputHotkeyCmd observes only explicitly requested global shortcuts or
// mouse-button transitions; it never opens an input-injection backend.
//
//nolint:gocyclo // Cobra command construction and streaming validation are collocated
func inputHotkeyCmd(openObserver sessionOpener) *cobra.Command {
	hotkey := &cobra.Command{Use: "hotkey", Short: "Observe authorized global shortcuts and mouse buttons"}
	var combo, buttonName, event, output string
	var reportRepeat bool
	var timeout time.Duration
	listen := &cobra.Command{
		Use:   "listen",
		Short: "Listen for an authorized global shortcut or mouse-button event",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if output != "json" {
				return fmt.Errorf("unsupported output %q (use json)", output)
			}
			button := 0
			switch buttonName {
			case "":
			case "left", "1":
				button = 1
			case "middle", "2":
				button = 2
			case "right", "3":
				button = 3
			default:
				return fmt.Errorf("invalid mouse button %q", buttonName)
			}
			filter := input.ObservationFilter{Combo: combo, Button: button, Transition: event, ReportRepeat: reportRepeat}
			if err := input.ValidateObservationFilter(filter); err != nil {
				return err
			}
			ctx := cmd.Context()
			if timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			pf, err := openObserver(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			sub, err := pf.InputObservation().WithContext(ctx).Listen(filter)
			if err != nil {
				return err
			}
			defer sub.Close()
			return streamInputObservation(ctx, sub, cmd.OutOrStdout())
		},
	}
	listen.Flags().StringVar(&combo, "combo", "", "named shortcut (for example F8 or Ctrl+Shift+P)")
	listen.Flags().StringVar(&buttonName, "button", "", "mouse button (left, middle, right; native X11 only)")
	listen.Flags().StringVar(&event, "event", "press", "press, release, or both")
	listen.Flags().BoolVar(&reportRepeat, "repeat", false, "report backend-attested repeat events when supported")
	listen.Flags().StringVar(&output, "output", "json", "output format: json")
	listen.Flags().DurationVar(&timeout, "timeout", 0, "maximum listening duration (0 means until interrupted)")
	hotkey.AddCommand(listen)
	return hotkey
}

// streamInputObservation owns the single consumer of a bounded subscription.
// It neither registers input hooks nor changes Session/capability ownership.
func streamInputObservation(ctx context.Context, sub input.ObservationSubscription, out io.Writer) error {
	encoder := newCLIJSONEncoder(out)
	for {
		select {
		case <-ctx.Done():
			return inputObservationContextResult(ctx.Err())
		case ev, ok := <-sub.Events():
			if !ok {
				if err := sub.Err(); err != nil && !errors.Is(err, context.Canceled) {
					return err
				}
				return nil
			}
			if err := ctx.Err(); err != nil {
				return inputObservationContextResult(err)
			}
			if err := encoder.Encode(ev); err != nil {
				return err
			}
		}
	}
}

func inputObservationContextResult(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func inputCommandSync(cfg *cliConfig) func(context.Context, *perfuncted.Session) error {
	return func(ctx context.Context, pf *perfuncted.Session) error {
		if cfg != nil && cfg.sync {
			return pf.Input().WithContext(ctx).Sync() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
		}
		return nil
	}
}

func keyboardDelayContext(ctx context.Context, explicit bool, delay time.Duration) (context.Context, error) {
	if !explicit {
		return ctx, nil
	}
	if delay < 0 || delay > time.Second {
		return nil, fmt.Errorf("--delay must be between 0 and 1s")
	}
	return contextutil.WithInputKeyDelay(ctx, delay), nil
}

// keyboardTextCmd shares validation, targeting, stdin and synchronization.
func keyboardTextCmd(open, openWindow sessionOpener, syncIf func(context.Context, *perfuncted.Session) error, keys bool) *cobra.Command {
	name, short := "type", "Type literal text without changing the clipboard"
	if keys {
		name, short = "sendkeys", "Send interpreted key sequences (e.g. {ctrl+s})"
		// Targeted sequences are preflighted and guarded at parser-defined boundaries.
	}
	var stdin, preserveClipboard bool
	var delay time.Duration
	var title, id, expectedActive string
	cmd := &cobra.Command{
		Use:   name + " <text>",
		Short: short,
		Long:  short + ". Successful dispatch does not prove application acceptance.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, err := keyboardDelayContext(cmd.Context(), cmd.Flags().Changed("delay"), delay)
			if err != nil {
				return err
			}
			targeted, expected, err := keyboardTargetSelection(cmd, title, id, expectedActive)
			if err != nil {
				return err
			}
			text, err := readKeyboardText(cmd.InOrStdin(), args, stdin)
			if err != nil {
				return err
			}
			if !targeted {
				return runUntargetedKeyboardText(ctx, open, syncIf, text, keys, preserveClipboard)
			}
			if keys {
				if _, validationErr := input.AtomicKeySequences(ctx, text); validationErr != nil {
					return validationErr
				}
			}
			if openWindow == nil {
				return fmt.Errorf("targeted input requires window capability")
			}
			pf, err := openWindow(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			var dispatchErr error
			if expected != nil {
				dispatchErr = dispatchExpectedActive(ctx, pf, *expected, text, preserveClipboard)
			} else {
				dispatchErr = dispatchKeyboardTextMode(ctx, pf, title, id, text, keys, preserveClipboard)
			}
			if dispatchErr != nil {
				return dispatchErr
			}
			return syncIf(ctx, pf)
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "read text from stdin")
	cmd.Flags().DurationVar(&delay, "delay", 0, "keyboard pacing per key (X11 XTEST and wlroots, 0 to 1s; overrides environment default)")
	if !keys {
		cmd.Flags().BoolVar(&preserveClipboard, "preserve-clipboard", false, "compatibility alias; typing always preserves the clipboard")
		_ = cmd.Flags().MarkHidden("preserve-clipboard")
		cmd.Flags().StringVar(&expectedActive, "expect-active", "", "expected identity JSON from window active-info; never activate another window")
	}
	cmd.Flags().StringVar(&title, "window", "", "target an exact, unique window title")
	cmd.Flags().StringVar(&id, "window-id", "", "target a unique stable window ID")
	return cmd
}

func inputPasteCmd(open sessionOpener, cfg *cliConfig) *cobra.Command {
	var stdin bool
	cmd := &cobra.Command{
		Use:   "paste <text>",
		Short: "Set the clipboard and paste text into the focused application",
		Long:  "Explicitly replace the clipboard contents and dispatch a paste chord. This requires clipboard and input access and does not fall back to typing.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			text, err := readKeyboardText(cmd.InOrStdin(), args, stdin)
			if err != nil {
				return err
			}
			pf, err := open(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.WithContext(ctx).Paste(text); err != nil {
				return err
			}
			return inputCommandSync(cfg)(ctx, pf)
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "read text from stdin")
	return cmd
}

func runUntargetedKeyboardText(ctx context.Context, open sessionOpener, syncIf func(context.Context, *perfuncted.Session) error, text string, keys, preserveClipboard bool) error {
	if keys {
		if err := input.ValidateKeySequence(ctx, text); err != nil {
			return err
		}
	}
	startup := ctx
	if text != "" {
		startup = contextutil.WithKeyboardCommandStartup(ctx)
	}
	pf, err := open(startup)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	if err := dispatchKeyboardTextMode(ctx, pf, "", "", text, keys, preserveClipboard); err != nil {
		return err
	}
	return syncIf(ctx, pf)
}

const maxKeyboardTextBytes = 4 * 1024 * 1024

func readKeyboardText(in io.Reader, args []string, stdin bool) (string, error) {
	var text string
	switch {
	case stdin && len(args) != 0:
		return "", fmt.Errorf("choose either text or --stdin")
	case stdin:
		b, err := io.ReadAll(io.LimitReader(in, maxKeyboardTextBytes+1))
		if err != nil {
			return "", err
		}
		text = string(b)
	case len(args) == 1:
		text = args[0]
	default:
		return "", fmt.Errorf("input requires text or --stdin")
	}
	if len(text) > maxKeyboardTextBytes {
		return "", fmt.Errorf("input text exceeds %d bytes", maxKeyboardTextBytes)
	}
	if !utf8.ValidString(text) {
		return "", fmt.Errorf("input text must be valid UTF-8")
	}
	return text, nil
}

func keyboardTarget(cmd *cobra.Command, title, id string) (bool, error) {
	byTitle, byID := cmd.Flags().Changed("window"), cmd.Flags().Changed("window-id")
	if byTitle && byID || byTitle && strings.TrimSpace(title) == "" || byID && strings.TrimSpace(id) == "" {
		return false, fmt.Errorf("choose one nonempty --window or --window-id")
	}
	return byTitle || byID, nil
}

func keyboardTargetSelection(cmd *cobra.Command, title, id, expectedActive string) (bool, *window.Info, error) {
	targeted, err := keyboardTarget(cmd, title, id)
	if err != nil {
		return false, nil, err
	}
	if !cmd.Flags().Changed("expect-active") {
		return targeted, nil, nil
	}
	if targeted {
		return false, nil, fmt.Errorf("choose --expect-active or a window selector")
	}
	info, err := parseExpectedActive(expectedActive)
	if err != nil {
		return false, nil, err
	}
	return true, &info, nil
}

// parseExpectedActive accepts identity metadata, never a title-only match.
func parseExpectedActive(raw string) (window.Info, error) {
	var expected window.Info
	if len(raw) > 65536 || json.Unmarshal([]byte(raw), &expected) != nil ||
		!expected.Active || strings.TrimSpace(expected.NativeID) == "" || expected.PID < 0 ||
		(expected.PID == 0 && expected.AppID == "" && expected.Class == "") {
		return window.Info{}, fmt.Errorf("invalid expected active window identity: %w", window.ErrInvalidArgument)
	}
	return expected, nil
}

func dispatchExpectedActive(ctx context.Context, pf *perfuncted.Session, expected window.Info, text string, preserveClipboard bool) error {
	active := true
	target, err := pf.Windows().WithContext(ctx).Find(window.Match{Active: &active}) //nolint:contextcheck // The caller context is bound explicitly.
	if err != nil {
		return err
	}
	info := target.CachedInfo()
	if info.StableID() != expected.NativeID || info.PID != expected.PID || info.AppID != expected.AppID || info.Class != expected.Class || !info.Active {
		return fmt.Errorf("expected active window changed: %w", perfuncted.ErrWindowIdentityChanged)
	}
	step := perfuncted.Type(text)
	if preserveClipboard {
		step = perfuncted.TypePreservingClipboard(text)
	}
	return target.WithContext(ctx).DoActive(step) //nolint:contextcheck // The caller context is bound explicitly.
}

func dispatchKeyboardTextMode(ctx context.Context, pf *perfuncted.Session, title, id, text string, keys, preserveClipboard bool) error {
	if title == "" && id == "" {
		if keys {
			return pf.Input().WithContext(ctx).SendKeys(text) //nolint:contextcheck // Scoped context is bound explicitly.
		}
		if preserveClipboard {
			return pf.Input().WithContext(ctx).TypePreservingClipboard(text) //nolint:contextcheck // Scoped context is bound explicitly.
		}
		return pf.Input().WithContext(ctx).Type(text) //nolint:contextcheck // Scoped context is bound explicitly.
	}
	step := perfuncted.Type(text)
	if preserveClipboard {
		step = perfuncted.TypePreservingClipboard(text)
	}
	if keys {
		step = perfuncted.SendKeys(text)
	}
	if id == "" {
		return pf.WithContext(ctx).Window(title).Do(step) //nolint:contextcheck // Scoped context is bound explicitly.
	}
	target, err := resolveWindowID(ctx, pf.Windows(), id, true)
	if err != nil {
		return err
	}
	return target.WithContext(ctx).Do(step) //nolint:contextcheck // Scoped context is bound explicitly.
}

//nolint:contextcheck // The input bundle is bound to ctx for the entire interaction.
func typeChooserPath(ctx context.Context, pf *perfuncted.Session, target *perfuncted.Window, path string, confirm bool) error {
	if strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return errors.New("file chooser cannot type a path containing control characters")
	}
	in := pf.Input().WithContext(ctx)
	if err := checkChooserFocus(ctx, target); err != nil {
		return err
	}
	if err := in.SendKeys("{ctrl+l}"); err != nil {
		return err
	}
	if err := settledChooserFocus(ctx, target); err != nil {
		return err
	}
	if err := in.SendKeys("{ctrl+a}"); err != nil {
		return err
	}
	// GTK inserts inline directory completions between synthetic keystrokes.
	// Stage beneath a nonexistent root child and remove that prefix in the
	// field once the entire unmodified filename is present.
	prefix := "/:"
	for {
		_, err := os.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return fmt.Errorf("file chooser staging prefix: %w", err)
		}
		prefix += ":"
	}
	prefix += "/"
	if err := checkChooserFocus(ctx, target); err != nil {
		return err
	}
	if err := in.WithTimeout(30 * time.Second).Type(prefix + path); err != nil {
		return err
	}
	if err := checkChooserFocus(ctx, target); err != nil {
		return err
	}
	if err := in.SendKeys("{home}" + strings.Repeat("{delete}", len(prefix))); err != nil {
		return err
	}
	return finishChooser(ctx, pf, target, confirm)
}

// selectFileGuarded never refocuses a chooser after initial activation. A
// successful final observation confirms disappearance, not acceptance of a file.
func selectFileGuarded(ctx context.Context, pf *perfuncted.Session, target *perfuncted.Window, path string, confirm bool) (result error) {
	if err := checkChooserFocus(ctx, target); err != nil {
		return err
	}
	previous, err := pf.Clipboard().WithContext(ctx).Get() //nolint:contextcheck // Scoped context.
	if err != nil {
		return err
	}
	// Cleanup also covers uncertain staging failures; never restore if a
	// newer clipboard value has been observed. Clipboard has no atomic CAS.
	defer func() { result = errors.Join(result, restoreChooserClipboard(ctx, pf, path, previous)) }()
	if err := pf.Clipboard().WithContext(ctx).Set(path); err != nil { //nolint:contextcheck // Scoped context.
		return err
	}
	for _, sequence := range []string{"{ctrl+l}", "{ctrl+v}"} {
		if sequence == "{ctrl+v}" {
			current, err := pf.Clipboard().WithContext(ctx).Get() //nolint:contextcheck // Scoped context.
			if err != nil {
				return err
			}
			if current != path {
				return errors.New("file chooser clipboard changed before paste")
			}
		}
		if err := checkChooserFocus(ctx, target); err != nil {
			return err
		}
		if err := pf.Input().WithContext(ctx).SendKeys(sequence); err != nil { //nolint:contextcheck // Scoped context.
			return err
		}
	}
	return finishChooser(ctx, pf, target, confirm)
}

func finishChooser(ctx context.Context, pf *perfuncted.Session, target *perfuncted.Window, confirm bool) error {
	if err := sendChooserEnter(ctx, pf, target, false); err != nil {
		return err
	}
	if confirm {
		if err := sendChooserEnter(ctx, pf, target, true); err != nil {
			return err
		}
	}
	return waitWindowGone(ctx, target, 10*time.Second, 75*time.Millisecond)
}

// GTK can process a pasted location and resolve it after input dispatch has
// returned. Give each stage time to settle before rechecking focus and sending
// Return. The window still has to close before selection is reported.
func settledChooserFocus(ctx context.Context, target *perfuncted.Window) error {
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	return checkChooserFocus(ctx, target)
}

func sendChooserEnter(ctx context.Context, pf *perfuncted.Session, target *perfuncted.Window, allowClosed bool) error {
	err := settledChooserFocus(ctx, target)
	if allowClosed && errors.Is(err, perfuncted.ErrWindowNotFound) {
		// The first Return may have accepted the selection on its own.
		return nil
	}
	if err != nil {
		return err
	}
	return pf.Input().WithContext(ctx).SendKeys("{enter}") //nolint:contextcheck // Scoped context.
}

func checkChooserFocus(ctx context.Context, target *perfuncted.Window) error {
	info, err := target.WithContext(ctx).Info() //nolint:contextcheck // Scoped context.
	if err != nil {
		return err
	}
	if !info.Active {
		return perfuncted.ErrWindowFocusUnverified
	}
	return ctx.Err()
}

func restoreChooserClipboard(ctx context.Context, pf *perfuncted.Session, path, previous string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	cb := pf.Clipboard().WithContext(cleanup)
	current, err := cb.Get() //nolint:contextcheck // Bounded independent cleanup context.
	if err == nil && current == path {
		err = cb.Set(previous) //nolint:contextcheck // Bounded independent cleanup context.
	}
	if err != nil {
		return fmt.Errorf("restore clipboard: %w", err)
	}
	return nil
}
