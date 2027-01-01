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
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/clipboard"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/sessioninput"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

func inputCommandGroup() *cobra.Command {
	return &cobra.Command{
		Use:   "input",
		Short: "Advanced input control and observation",
		Long:  "Advanced input control and observation. Use pf type or pf key for ordinary text and keyboard input.",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
}

func inputLocationCmd(openPF, openInputWindow, openWindow sessionOpener) *cobra.Command {
	var locationOutputJSON, space, compositor bool
	location := &cobra.Command{
		Use:   "cursor",
		Short: "Inspect pointer location or input coordinate space",
		Long:  "Print current pointer location as x,y or JSON. JSON reports the observation provider and coordinate space, including KWin or GNOME global logical coordinates (1:1) and X11 root framebuffer pixels (native 1:1). Signed coordinates and origin zero are valid. observedAt is the local receipt time. Subsequent input is a separate operation. JSON requires a supported observation provider.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("space") && (cmd.Flags().Changed("compositor") || cmd.Flags().Changed("json")) {
				return fmt.Errorf("--space cannot be combined with --compositor or --json")
			}
			if space {
				return writePointerCoordinateSpace(cmd, openPF)
			}
			if compositor {
				return writeCompositorCursor(cmd, openWindow, locationOutputJSON)
			}
			if !locationOutputJSON {
				return locatePointer(cmd.Context(), openPF, openInputWindow, cmd.OutOrStdout())
			}
			pf, err := openPF(contextutil.WithPointerQueryStartup(cmd.Context()))
			if err != nil {
				return err
			}
			defer pf.Close()
			result, err := pf.Input().WithContext(cmd.Context()).ObservePointer()
			if errors.Is(err, perfuncted.ErrUnsupported) && openWindow != nil {
				return writeCompositorCursor(cmd, openWindow, true)
			}
			if err != nil {
				return err
			}
			return newCLIJSONEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}

	location.Flags().BoolVar(&space, "space", false, "report input backend coordinate space without querying the cursor")
	location.Flags().BoolVar(&compositor, "compositor", false, "require KWin compositor cursor coordinates")
	_ = location.Flags().MarkHidden("compositor")
	addJSONFlag(location, &locationOutputJSON)
	return location
}

func writePointerCoordinateSpace(cmd *cobra.Command, openPF sessionOpener) error {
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
	return env.CurrentDisplay()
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
	var line [42]byte
	return writeCLIPair(out, line[:0], x, ',', y)
}

// runHostPointerAction uses the selected backend when it confirms delivery.
// Other providers retain the normal session handling.
//
//nolint:gocyclo // Fast-path eligibility, backend fallback and pointer mutation/cleanup must retain their ordered boundaries.
func runHostPointerAction(ctx context.Context, out io.Writer, x, y int, onX11, click bool) (bool, error) {
	start := ctx
	if onX11 && !click {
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
			if click {
				perform = func(ctx context.Context, x, y int) error {
					return x11.MouseClick(ctx, x, y, 1)
				}
			}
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
	if err != nil {
		operation := "pointer"
		if click {
			operation = "click"
		}
		return true, hostInputOperationError(operation, err)
	}
	if click {
		return true, writePointerClick(out, 1, x, y)
	}
	return true, writePointerMove(out, x, y)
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
	return writePointerMove(out, x, y)
}

type motionFlags struct {
	duration string
	opts     input.MotionOptions
}

func (m *motionFlags) options(cmd *cobra.Command) (input.MotionOptions, error) {
	duration, err := parseDuration(m.duration, 0)
	if err != nil {
		return input.MotionOptions{}, err
	}
	opts := m.opts
	opts.Duration = duration
	if err := input.ValidateMotionOptions(opts); err != nil {
		return opts, err
	}
	if opts.Duration == 0 {
		for _, flag := range []string{"easing", "curve", "variation", "seed", "from-x", "from-y"} {
			if cmd.Flags().Changed(flag) {
				return opts, fmt.Errorf("--%s requires a positive --duration", flag)
			}
		}
	}
	return opts, nil
}

func (m *motionFlags) bind(c *cobra.Command) {
	c.Flags().StringVar(&m.duration, "duration", "0", "motion duration (0 means direct; max 10s)")
	c.Flags().StringVar(&m.opts.Easing, "easing", "linear", "linear or ease-in-out (requires positive --duration)")
	c.Flags().Float64Var(&m.opts.Curve, "curve", 0, "perpendicular curve fraction (-0.5..0.5; requires positive --duration)")
	c.Flags().IntVar(&m.opts.Variation, "variation", 0, "seeded coordinate variation in units (0..16; requires positive --duration)")
	c.Flags().Uint64Var(&m.opts.Seed, "seed", 0, "variation seed (requires positive --duration)")
}

func dragCmd(run func(*cobra.Command, pointerDrag) error) *cobra.Command {
	var motion motionFlags
	var gesture pointerDrag
	drag := &cobra.Command{
		Use:   "drag",
		Short: "Drag from one coordinate to another (press, move, release)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateCLIButton(gesture.button); err != nil {
				return err
			}
			opts, err := motion.options(cmd)
			if err != nil {
				return err
			}
			gesture.motion = opts
			return run(cmd, gesture)
		},
	}
	decimalIntVar(drag.Flags(), &gesture.x1, "x1", 0, "start x")
	decimalIntVar(drag.Flags(), &gesture.y1, "y1", 0, "start y")
	decimalIntVar(drag.Flags(), &gesture.x2, "x2", 0, "end x")
	decimalIntVar(drag.Flags(), &gesture.y2, "y2", 0, "end y")
	decimalIntVar(drag.Flags(), &gesture.button, "button", 1, "1=left 2=middle 3=right")
	_ = drag.MarkFlagRequired("x1")
	_ = drag.MarkFlagRequired("y1")
	_ = drag.MarkFlagRequired("x2")
	_ = drag.MarkFlagRequired("y2")
	motion.bind(drag)

	return drag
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
	var openWindowRead sessionOpener
	if len(inputWindowOpeners) > 5 {
		openWindowRead = inputWindowOpeners[5]
	}
	cmd := &cobra.Command{Use: "pf"}
	advanced := inputCommandGroup()
	location := inputLocationCmd(openPF, openInputWindow, openInputWindow)
	openAction := inputActionOpener(openPF, cfg)
	openInputWindow = inputActionOpener(openInputWindow, cfg)
	openInputOutput = inputActionOpener(openInputOutput, cfg)
	openPointer = inputActionOpener(openPointer, cfg)
	syncIf := inputCommandSync(cfg)

	var mx, my, button int
	var motion motionFlags
	var fromX, fromY int
	var relX, relY int
	var verifyRelative bool
	moveBy := func(cmd *cobra.Command) error {
		if openInputWindow == nil {
			return fmt.Errorf("relative pointer movement requires window capability")
		}
		pf, err := openInputWindow(cmd.Context())
		if err != nil {
			return err
		}
		defer pf.Close()
		scoped := pf.Input().WithContext(cmd.Context())
		backend := pf.Capability(perfuncted.CapabilityInput).Backend
		if backend == "*input.XTestBackend" && plainX11Environment() &&
			!strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland") {
			return moveRelativeX11(cmd, scoped, relX, relY, verifyRelative, func() error { return syncIf(cmd.Context(), pf) })
		}
		// wlroots can send relative deltas without exposing the absolute cursor
		// position. An explicit --verify request still needs an observation.
		if backend == "*input.WlVirtualBackend" {
			if cmd.Flags().Changed("verify") && verifyRelative {
				return fmt.Errorf("relative pointer position verification: %w", perfuncted.ErrUnsupported)
			}
			if moveErr := scoped.MouseMoveBy(relX, relY); moveErr != nil {
				return moveErr
			}
			if syncErr := syncIf(cmd.Context(), pf); syncErr != nil {
				return syncErr
			}
			return writeCLIOutput(cmd.OutOrStdout(), "moved relative by %d,%d\n", relX, relY)
		}
		space, err := scoped.PointerCoordinateSpace()
		if err != nil {
			return err
		}
		// The cursor observation and input destination must use the same space.
		if space.Kind != input.CoordinateSpaceLogical || space.ScaleX != 1 || space.ScaleY != 1 {
			return fmt.Errorf("unverified logical pointer coordinate scale or space (%s, %g,%g)", space.Kind, space.ScaleX, space.ScaleY)
		}
		x, y, err := scoped.PointerLocation()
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
		if err := scoped.MouseMove(destX, destY); err != nil {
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
	}
	move := &cobra.Command{
		Use:     "move",
		Short:   "Move the pointer to coordinates or by a relative offset",
		Example: "pf move --x 100 --y 200\npf move --dx 10 --dy -5",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			if flags.Changed("dx") || flags.Changed("dy") {
				for _, flag := range []string{"x", "y", "from-x", "from-y", "duration", "easing", "curve", "variation", "seed"} {
					if flags.Changed(flag) {
						return fmt.Errorf("--%s cannot be combined with relative movement", flag)
					}
				}
				return moveBy(cmd)
			}
			if !flags.Changed("x") || !flags.Changed("y") || flags.Changed("verify") {
				return fmt.Errorf("absolute movement requires --x and --y; --verify applies to relative movement")
			}
			opts, err := motion.options(cmd)
			if err != nil {
				return err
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
			return writePointerMove(cmd.OutOrStdout(), mx, my)
		},
	}
	decimalIntVar(move.Flags(), &mx, "x", 0, "x coordinate")
	decimalIntVar(move.Flags(), &my, "y", 0, "y coordinate")
	decimalIntVar(move.Flags(), &relX, "dx", 0, "horizontal delta in native pointer units")
	decimalIntVar(move.Flags(), &relY, "dy", 0, "vertical delta in native pointer units")
	move.Flags().BoolVar(&verifyRelative, "verify", true, "relative movement only: confirm the destination where supported; explicitly true requires observation")
	motion.bind(move)
	decimalIntVar(move.Flags(), &fromX, "from-x", 0, "explicit start x (requires from-y and positive --duration)")
	decimalIntVar(move.Flags(), &fromY, "from-y", 0, "explicit start y (requires from-x and positive --duration)")

	var crRect, clickWindowCapture string
	var clickPhysical bool
	clickCenter := func(cmd *cobra.Command) error {
		r, err := parseRect(crRect)
		if err != nil {
			return err
		}
		pf, err := openAction(cmd.Context())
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
	}
	clickWindow := func(cmd *cobra.Command) error {
		selection, resolve, err := canonicalWindowActionSelector(cmd)
		if err != nil {
			return err
		}
		if openInputWindow == nil {
			return fmt.Errorf("window-relative click requires windows capability")
		}
		if cmd.Flags().Changed("id") && openWindowRead != nil && shouldCheckRemoteInputWindow(cfg, selection) {
			// Inspect a stable target before prompting. Selectors based on
			// focus or title are evaluated only when the click can proceed.
			if checkErr := preflightWindowClick(cmd.Context(), openWindowRead, resolve, selection); checkErr != nil {
				return checkErr
			}
		}
		pf, err := openInputWindow(cmd.Context())
		if err != nil {
			return err
		}
		defer pf.Close()
		info, id, err := windowClickInfo(cmd.Context(), pf.Windows(), resolve, selection)
		if err != nil {
			return err
		}
		space, err := pf.Input().WithContext(cmd.Context()).PointerCoordinateSpace()
		if err != nil {
			return fmt.Errorf("cannot safely map window coordinates to current input backend: %w (use --input-backend remote-desktop on Wayland)", err)
		}
		px, py, err := windowRelativePoint(info, mx, my, space)
		if err != nil {
			return err
		}
		if err := pf.Input().WithContext(cmd.Context()).Click(px, py, button); err != nil {
			return err
		}
		if err := syncIf(cmd.Context(), pf); err != nil {
			return err
		}
		return writeCLIOutput(cmd.OutOrStdout(), "click dispatched at %d,%d relative to window %s (backend %d,%d)\n", mx, my, id, px, py)
	}
	clickScreen := func(cmd *cobra.Command) error {
		if mx < 0 || my < 0 {
			return fmt.Errorf("screen coordinates must be non-negative")
		}
		if openInputOutput == nil {
			return fmt.Errorf("physical screen click requires outputs capability")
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
		lx, ly, err := screenshotPointToLogical(outs, mx, my)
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
		if err := pf.Input().WithContext(cmd.Context()).Click(px, py, button); err != nil {
			return err
		}
		if err := syncIf(cmd.Context(), pf); err != nil {
			return err
		}
		return writeCLIOutput(cmd.OutOrStdout(), "click event sent at screenshot %d,%d -> input %d,%d\n", mx, my, px, py)
	}
	var clickRepeat int
	var clickDelayFlag string
	click := &cobra.Command{
		Use:   "click",
		Short: "Click a mouse button at coordinates or at the current pointer",
		Long: `Click a mouse button at coordinates or at the current pointer.

Window selectors make --x and --y relative to the selected window.
Windows reported as hidden or minimized are rejected.
A covering window can receive the click.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			windowMode := flags.Changed("id") || flags.Changed("window") || flags.Changed("window-contains") || flags.Changed("active")
			captureMode, rectMode := flags.Changed("capture"), flags.Changed("rect")
			modes := 0
			for _, selected := range []bool{windowMode, captureMode, rectMode, flags.Changed("screen")} {
				if selected {
					modes++
				}
			}
			if modes > 1 {
				return fmt.Errorf("choose one click coordinate space")
			}
			if modes != 0 && (flags.Changed("repeat") || flags.Changed("delay")) {
				return fmt.Errorf("--repeat and --delay apply only to backend pointer coordinates")
			}
			if flags.Changed("screen") && !clickPhysical {
				return fmt.Errorf("use --screen to select physical screen pixels")
			}
			if rectMode {
				if flags.Changed("x") || flags.Changed("y") || flags.Changed("button") {
					return fmt.Errorf("--rect requires a left click and cannot be combined with --x or --y")
				}
				return clickCenter(cmd)
			}
			hasX, hasY := flags.Changed("x"), flags.Changed("y")
			if hasX != hasY || (modes != 0 && !hasX) {
				return fmt.Errorf("click requires both --x and --y")
			}
			if err := validateCLIButton(button); err != nil {
				return err
			}
			switch {
			case windowMode:
				return clickWindow(cmd)
			case clickPhysical:
				return clickScreen(cmd)
			case captureMode:
				if clickWindowCapture == "" {
					return fmt.Errorf("--capture requires a metadata path")
				}
				return clickFromWindowCapture(cmd, openInputWindow, syncIf, clickWindowCapture, image.Pt(mx, my), button)
			}
			if clickRepeat < 1 {
				return fmt.Errorf("click repeat count must be positive")
			}
			// Reject invalid timings before opening a potentially
			// authorization-prompting desktop input session.
			delay, err := parseDuration(clickDelayFlag, 0)
			if err != nil {
				return err
			}
			pf, err := openPointer(contextutil.WithStandalonePointerAction(cmd.Context()))
			if err != nil {
				return err
			}
			defer pf.Close()
			repeat := clickRepeat
			var timer *time.Timer
			if delay > 0 && repeat > 1 {
				timer = time.NewTimer(delay)
				stopAndDrainTimer(timer)
				defer timer.Stop()
			}
			scoped := pf.Input().WithContext(cmd.Context())
			click := func() error { return scoped.Click(mx, my, button) }
			if !hasX {
				click = func() error { return scoped.ClickCurrent(button) }
			}
			for i := 0; i < repeat; i++ {
				if err := click(); err != nil {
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
			if !hasX {
				return writeCLIOutput(cmd.OutOrStdout(), "clicked button %d at the current pointer\n", button)
			}
			return writePointerClick(cmd.OutOrStdout(), button, mx, my)
		},
	}
	addCanonicalWindowActionFlags(click)
	click.Flags().BoolVar(&clickPhysical, "screen", false, "use physical screen pixels")
	click.Flags().StringVar(&crRect, "rect", "", "left-click the center of a rectangle in backend pointer coordinates")
	click.Flags().StringVar(&clickWindowCapture, "capture", "", "use pixels and provenance from window screenshot metadata (native X11/XTEST)")
	decimalIntVar(click.Flags(), &mx, "x", 0, "x coordinate")
	decimalIntVar(click.Flags(), &my, "y", 0, "y coordinate")
	decimalIntVar(click.Flags(), &button, "button", 1, "1=left 2=middle 3=right")
	decimalIntVar(click.Flags(), &clickRepeat, "repeat", 1, "positive repeat count")
	click.Flags().StringVar(&clickDelayFlag, "delay", "0", "non-negative delay between clicks")

	drag := dragCmd(func(cmd *cobra.Command, gesture pointerDrag) error {
		return gesture.run(cmd.Context(), openPointer, cmd.OutOrStdout(), cfg)
	})
	keydown := &cobra.Command{
		Use:   "keydown <key>",
		Short: "Press and hold a key",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pf, err := openAction(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(input.WithDetachedXTestHold(cmd.Context())).KeyDown(args[0]); err != nil {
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
			pf, err := openAction(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pf.Input().WithContext(input.WithDetachedXTestHold(cmd.Context())).KeyUp(args[0]); err != nil {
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
			hasPosition := cmd.Flags().Changed("x")
			if hasPosition != cmd.Flags().Changed("y") {
				return fmt.Errorf("mousedown requires both --x and --y, or neither")
			}
			if err := validateCLIButton(mdButton); err != nil {
				return err
			}
			pf, err := openAction(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			if hasPosition {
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
			if !hasPosition {
				return writeCLIOutput(cmd.OutOrStdout(), "mousedown button %d\n", mdButton)
			}
			return writeCLIOutput(cmd.OutOrStdout(), "mousedown button %d at %d,%d\n", mdButton, mdx, mdy)
		},
	}
	decimalIntVar(mousedown.Flags(), &mdx, "x", 0, "x coordinate (optional)")
	decimalIntVar(mousedown.Flags(), &mdy, "y", 0, "y coordinate (optional)")
	decimalIntVar(mousedown.Flags(), &mdButton, "button", 1, "button number")

	var mux, muy, muButton int
	//nolint:dupl // Symmetric press/release commands preserve the same validation and output UX.
	mouseup := &cobra.Command{
		Use:   "mouseup",
		Short: "Release a mouse button (optional coords)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			hasPosition := cmd.Flags().Changed("x")
			if hasPosition != cmd.Flags().Changed("y") {
				return fmt.Errorf("mouseup requires both --x and --y, or neither")
			}
			if err := validateCLIButton(muButton); err != nil {
				return err
			}
			pf, err := openAction(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			// These backends scope holds to the connection, which this
			// command just opened. Let MouseUp reject the unowned release.
			backend := pf.Capability(perfuncted.CapabilityInput).Backend
			if hasPosition && backend != "*input.WlVirtualBackend" && backend != "*input.RemoteDesktopBackend" {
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
			if !hasPosition {
				return writeCLIOutput(cmd.OutOrStdout(), "mouseup button %d\n", muButton)
			}
			return writeCLIOutput(cmd.OutOrStdout(), "mouseup button %d at %d,%d\n", muButton, mux, muy)
		},
	}
	decimalIntVar(mouseup.Flags(), &mux, "x", 0, "x coordinate (optional)")
	decimalIntVar(mouseup.Flags(), &muy, "y", 0, "y coordinate (optional)")
	decimalIntVar(mouseup.Flags(), &muButton, "button", 1, "button number")

	selectFile := selectFileCmd(openInputDialog, openWindowRead, cfg, nil)
	advanced.AddCommand(selectFile, keydown, keyup, mousedown, mouseup, x11OutputGestureCmd(openPF), inputSessionCmd(openPF))

	cmd.AddCommand(move, click, drag, location, scrollCmd(openPointer, cfg))

	cmd.AddCommand(advanced)

	if openInputObserver != nil {
		advanced.AddCommand(inputStateCmd(openInputObserver))
		advanced.AddCommand(inputHotkeyCmd(openInputObserver))
	}

	return cmd
}

func selectFileCmd(openInputDialog, openWindowRead sessionOpener, cfg *cliConfig, script *scriptRunner) *cobra.Command {
	var confirmFile, focusedField bool
	selectFile := &cobra.Command{Use: "select-file <file>", Short: "Select a local file in an existing native file picker", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		selection, resolve, err := windowActionSelector(cmd, script)
		if err != nil || script != nil && script.checkOnly {
			return err
		}
		filePath, err := validateChooserPath(args[0], focusedField)
		if err != nil {
			return err
		}
		pf, err := openChooserSession(cmd, openInputDialog, openWindowRead, cfg, selection, script)
		if err != nil {
			return err
		}
		if script == nil {
			defer pf.Close()
		} else if syncErr := checkInputSync(pf, script.sync); syncErr != nil {
			return syncErr
		}
		target, err := chooseLocalFile(cmd.Context(), pf, resolve, selection, filePath, !cmd.Flags().Changed("active"), confirmFile, focusedField)
		if err != nil {
			return err
		}
		if script != nil {
			script.pendingActivation = nil
			if syncErr := script.syncInput(); syncErr != nil {
				return keyboardSyncResult(syncErr, true)
			}
		}
		return writeCLIOutput(cmd.OutOrStdout(), "file chooser closed after selection: %s (not proof of cloud upload)\n", target.ID().String())
	}}
	selectFile.Long = selectFile.Short + ". Uses the available input method and preserves the prior clipboard when possible. If the clipboard must be changed, its existing selection must be verified plain text or unset. The first Enter may accept the file even with --confirm=false."
	addCanonicalWindowActionFlags(selectFile)
	selectFile.Flags().BoolVar(&confirmFile, "confirm", true, "send a second Enter if the chooser stays open. The first Enter may accept the file even with --confirm=false")
	selectFile.Flags().BoolVar(&focusedField, "focused-field", false, "replace text in the already focused filename field (for example, Name in KDE) without opening the location bar")
	return selectFile
}

func validateChooserPath(path string, focusedField bool) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("file chooser path: %w", err)
	}
	if st.IsDir() {
		return "", fmt.Errorf("file chooser expects a regular file, not a directory")
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("file chooser path is not a regular file")
	}
	filePath, err := chooserPath(path)
	if err != nil {
		return "", fmt.Errorf("file chooser path: %w", err)
	}
	if focusedField && (strings.ContainsAny(filePath, "\\\"") || strings.IndexFunc(filePath, unicode.IsControl) >= 0 || !utf8.ValidString(filePath)) {
		return "", errors.New("focused filename field cannot safely select a path with quotes, backslashes, control characters or invalid UTF-8")
	}
	return filePath, nil
}

func openChooserSession(cmd *cobra.Command, openInputDialog, openWindowRead sessionOpener, cfg *cliConfig, selection string, script *scriptRunner) (*perfuncted.Session, error) {
	if script != nil {
		// Script startup accounts for later pointer operations in the shared session.
		return script.session(cmd.Context())
	}
	if openInputDialog == nil {
		return nil, fmt.Errorf("select-file requires window and clipboard capabilities")
	}
	if cmd.Flags().Changed("id") && shouldCheckRemoteInputWindow(cfg, selection) {
		if checkErr := checkWindowBeforeInput(cmd.Context(), openWindowRead, selection, nil); checkErr != nil {
			return nil, checkErr
		}
	}
	return openInputDialog(contextutil.WithKeyboardCommandStartup(cmd.Context()))
}

func chooseLocalFile(ctx context.Context, pf *perfuncted.Session, resolve windowResolver, selection, filePath string, activate, confirmFile, focusedField bool) (*perfuncted.Window, error) {
	inputStatus := pf.Capability(perfuncted.CapabilityInput)
	if !inputStatus.Available {
		return nil, &perfuncted.CapabilityError{Capability: perfuncted.CapabilityInput, Operation: "keyboard", Err: errors.Join(perfuncted.ErrUnavailable, inputStatus.Failure)}
	}
	status := pf.Capability(perfuncted.CapabilityClipboard)
	// The virtual keyboard builds a keymap for the literal filename, so
	// even Unicode paths need no clipboard staging.
	virtualKeyboard := inputStatus.Backend == "*input.WlVirtualBackend"
	typePath := virtualKeyboard ||
		(errors.Is(status.Failure, clipboard.ErrNoClipboardTool) && pf.X11Display() != "" && pf.WaylandDisplay() == "")
	if status.Failure != nil && !typePath {
		return nil, status.Failure
	}
	target, err := resolve(ctx, pf.Windows(), selection)
	if err != nil {
		return nil, err
	}
	if prepareErr := prepareChooser(ctx, target, activate, virtualKeyboard); prepareErr != nil {
		return nil, prepareErr
	}
	if typePath {
		err = typeChooserPath(ctx, pf, target, filePath, confirmFile, focusedField, virtualKeyboard)
	} else {
		err = selectFileGuarded(ctx, pf, target, filePath, confirmFile, focusedField)
	}
	if err != nil {
		return nil, err
	}
	return target, nil
}

func prepareChooser(ctx context.Context, target *perfuncted.Window, activate, virtualKeyboard bool) error {
	info := target.CachedInfo()
	if info.PID == 0 && info.AppID == "" && info.Class == "" {
		return fmt.Errorf("file chooser lacks independent identity: %w", perfuncted.ErrUnsupported)
	}
	if activate {
		if _, err := target.WithContext(ctx).Info(); err != nil { //nolint:contextcheck // WithContext binds the caller context to the window handle.
			return err
		}
		if err := target.WithContext(ctx).Activate(); err != nil { //nolint:contextcheck // WithContext binds the caller context to the window handle.
			return err
		}
		if err := waitWindowActive(ctx, target, 2*time.Second, 50*time.Millisecond); err != nil {
			return err
		}
	} else if err := checkChooserFocus(ctx, target); err != nil {
		return err
	}
	if virtualKeyboard {
		// A picker on an empty Wayland seat must attach to the
		// keyboard before it can receive the first shortcut.
		if settleErr := settledChooserFocus(ctx, target, chooserSettleDelay); settleErr != nil {
			return settleErr
		}
	}
	return nil
}

// ── scroll ─────────────────────────────────────────────────────────────────────────────

const defaultScrollClicks = 3

func scrollCmd(openPF sessionOpener, cfg *cliConfig) *cobra.Command {
	cmd := &cobra.Command{Use: "scroll", Short: "Scroll the mouse wheel"}
	for _, direction := range []string{"up", "down", "left", "right"} {
		var clicks int
		step := &cobra.Command{
			Use:   direction,
			Short: "Scroll " + direction + " by N clicks",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return scrollPointer(cmd.Context(), openPF, cmd.OutOrStdout(), cfg, direction, clicks)
			},
		}
		decimalIntVar(step.Flags(), &clicks, "clicks", defaultScrollClicks, "number of scroll clicks")
		cmd.AddCommand(step)
	}
	return cmd
}

type scrollActions struct {
	scoped func(perfuncted.InputBundle, int) error
	host   func(*sessioninput.Owner, context.Context, int) error
}

func scrollOperation(direction string) scrollActions {
	switch direction {
	case "up":
		return scrollActions{perfuncted.InputBundle.ScrollUp, (*sessioninput.Owner).ScrollUp}
	case "down":
		return scrollActions{perfuncted.InputBundle.ScrollDown, (*sessioninput.Owner).ScrollDown}
	case "left":
		return scrollActions{perfuncted.InputBundle.ScrollLeft, (*sessioninput.Owner).ScrollLeft}
	case "right":
		return scrollActions{perfuncted.InputBundle.ScrollRight, (*sessioninput.Owner).ScrollRight}
	default:
		return scrollActions{}
	}
}

func writeScroll(out io.Writer, direction string, clicks int) error {
	var buf [40]byte
	line := append(append(buf[:0], "scrolled "...), direction...)
	line = strconv.AppendInt(append(line, ' '), int64(clicks), 10)
	return writeCLILine(out, append(line, '\n'))
}

func scrollPointer(ctx context.Context, openPF sessionOpener, out io.Writer, cfg *cliConfig, direction string, clicks int) error {
	scroll := scrollOperation(direction).scoped
	pf, err := openPF(contextutil.WithStandalonePointerAction(ctx))
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Session cleanup must complete after caller cancellation.
	input := pf.Input().WithContext(ctx)
	if err := scroll(input, clicks); err != nil {
		return err
	}
	if cfg != nil && cfg.sync {
		if err := input.Sync(); err != nil { //nolint:contextcheck // The input bundle was scoped with WithContext(ctx) above.
			return err
		}
	}
	return writeScroll(out, direction, clicks)
}

// inputHotkeyCmd observes only explicitly requested global shortcuts or
// mouse-button transitions; it never opens an input-injection backend.
//
//nolint:gocyclo // Cobra command construction and streaming validation are collocated
func inputHotkeyCmd(openObserver sessionOpener) *cobra.Command {
	hotkey := &cobra.Command{Use: "hotkey", Short: "Observe authorized global shortcuts and mouse buttons"}
	var combo, buttonName, event string
	var reportRepeat bool
	var timeout time.Duration
	listen := &cobra.Command{
		Use:   "listen",
		Short: "Listen for an authorized global shortcut or mouse-button event",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (retErr error) {
			if timeout < 0 {
				return fmt.Errorf("--timeout must be non-negative")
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
			out := cmd.OutOrStdout()
			ctx, stopReader, err := watchStreamReader(ctx, out)
			if err != nil {
				return err
			}
			defer stopReader(&retErr)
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
			return streamInputObservation(ctx, sub, out)
		},
	}
	listen.Flags().StringVar(&combo, "combo", "", "named shortcut (for example F8 or Ctrl+Shift+P)")
	listen.Flags().StringVar(&buttonName, "button", "", "mouse button (left, middle, right; native X11 only)")
	listen.Flags().StringVar(&event, "event", "press", "press, release, or both")
	listen.Flags().BoolVar(&reportRepeat, "repeat", false, "report backend-attested repeat events when supported")
	listen.Flags().DurationVar(&timeout, "timeout", 0, "maximum listening duration (0 means until interrupted)")
	hotkey.AddCommand(listen)
	return hotkey
}

// streamInputObservation owns the single consumer of a bounded subscription.
// It neither registers input hooks nor changes Session/capability ownership.
func streamInputObservation(ctx context.Context, sub input.ObservationSubscription, out io.Writer) error {
	out, release, openErr := cancellableOutput(ctx, out)
	if openErr != nil {
		return openErr
	}
	defer release()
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

// Reject a known missing barrier before dispatch. A supported barrier still
// has to run after the action and can fail at that point.
func checkInputSync(pf *perfuncted.Session, requested bool) error {
	if !requested {
		return nil
	}
	if status := pf.Capability(perfuncted.CapabilityInput); status.Available && !status.Supports("sync") {
		return fmt.Errorf("input not sent: --sync: %w", perfuncted.ErrUnsupported)
	}
	return nil
}

func inputActionOpener(open sessionOpener, cfg *cliConfig) sessionOpener {
	if open == nil || cfg == nil {
		return open
	}
	return func(ctx context.Context) (*perfuncted.Session, error) {
		pf, err := open(ctx)
		if err != nil {
			return nil, err
		}
		if err := checkInputSync(pf, cfg.sync); err != nil {
			return nil, errors.Join(err, pf.Close()) //nolint:contextcheck // A rejected session must close even after cancellation.
		}
		return pf, nil
	}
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
func keyboardTextCmd(open, openWindow, lookup sessionOpener, syncIf func(context.Context, *perfuncted.Session) error, keys bool, cfg *cliConfig) *cobra.Command {
	name, short := "type", "Type literal text without changing the clipboard"
	if keys {
		name, short = "key", "Send interpreted key sequences (e.g. {ctrl+s})"
		// Targeted sequences are preflighted and guarded at parser-defined boundaries.
	}
	var stdin bool
	var delay time.Duration
	var title, id, expectedActive, expectedPointer string
	cmd := &cobra.Command{
		Use:   name + " TEXT | --stdin",
		Short: short,
		Long: short + ". Successful dispatch does not prove application acceptance. " +
			"With guarded keys, focus can change between the check and delivery. Guarded X11 pacing is between key units.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, err := keyboardDelayContext(cmd.Context(), cmd.Flags().Changed("delay"), delay)
			if err != nil {
				return err
			}
			targeted, expected, err := keyboardTargetSelection(cmd, title, id, expectedActive, expectedPointer)
			if err != nil {
				return err
			}
			text, err := readKeyboardText(ctx, cmd.InOrStdin(), args, stdin)
			if err != nil {
				return err
			}
			if !targeted {
				return runUntargetedKeyboardText(ctx, open, syncIf, text, keys)
			}
			var selectPointer, checkID sessionOpener
			checkWindowID := id
			if cmd.Flags().Changed("expect-pointer") {
				if lookup == nil {
					return fmt.Errorf("pointer selection unavailable: %w", perfuncted.ErrUnsupported)
				}
				selectPointer = lookup
			} else if expected != nil {
				checkWindowID = expected.NativeID
			}
			if shouldCheckRemoteInputWindow(cfg, checkWindowID) {
				checkID = lookup
			}
			return runTargetedKeyboardText(ctx, openWindow, syncIf, title, id, text, keys, expected, selectPointer, checkID)
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "read text from stdin")
	cmd.Flags().DurationVar(&delay, "delay", 0, "optional per-key delay (X11 or wlroots, 0 to 1s; overrides PF_X11_INPUT_DELAY or PF_WAYLAND_KEY_DELAY)")
	addActiveWindowFlag(cmd.Flags(), nil)
	if keys {
		cmd.Flags().StringVar(&expectedPointer, "expect-pointer", "", "check window under-pointer --json before consent, then activate and guard focus (named keys and chords only)")
	} else {
		cmd.Long += "\n\nThe input backend determines which text can be typed. RemoteDesktop requires an authorized EIS text device.\n" +
			"Use pf --input-backend remote-desktop info to inspect the operations available after consent.\n" +
			"Use pf paste for clipboard-based entry in applications that support pasting. Use pf key for Enter, Tab, and shortcuts."
		cmd.Example = "  printf '%s' 'Project Notes' | pf type --stdin"
	}
	cmd.Flags().StringVar(&expectedActive, "expect-active", "", "require the identity from window active --json or window wait --active --json without requesting activation")
	cmd.Flags().StringVar(&title, "window", "", "target an exact, unique window title")
	cmd.Flags().StringVar(&id, "id", "", "target a unique stable window ID")
	return cmd
}

func withLiteralTypingHint(err error) error {
	var unavailable *perfuncted.CapabilityError
	if !errors.As(err, &unavailable) || unavailable.Capability != perfuncted.CapabilityInput ||
		unavailable.Operation != "type-literal" || !errors.Is(unavailable, perfuncted.ErrUnsupported) ||
		errors.Is(err, contextutil.ErrInputEffectsPossible) {
		return err
	}
	var step *perfuncted.StepError
	if errors.As(err, &step) && step.MayHaveDispatched {
		return err
	}
	return fmt.Errorf("%w\nSee pf paste --help for text entry that replaces the clipboard and sends a paste shortcut", err)
}

func runTargetedKeyboardText(ctx context.Context, openWindow sessionOpener, syncIf func(context.Context, *perfuncted.Session) error, title, id, text string, keys bool, expected *window.Info, selectPointer, checkID sessionOpener) error {
	if openWindow == nil {
		return fmt.Errorf("targeted input requires window capability")
	}
	// --active and --expect-active both guard focus without activating a window.
	guardFocus := title == "" && id == ""
	var pin window.Info
	if keys && guardFocus && selectPointer == nil {
		if _, err := input.AtomicKeySequencesWithLiteralTaps(ctx, text); err != nil {
			return err
		}
	} else if keys {
		var err error
		pin, err = preflightTargetedKeys(ctx, text, selectPointer, expected)
		if err != nil {
			return err
		}
	}
	if err := checkWindowBeforeInput(ctx, checkID, id, expected); err != nil {
		return err
	}
	guardedInput := guardFocus && text != ""
	var startup context.Context
	if guardedInput {
		startup = contextutil.WithGuardedKeyboardStartup(ctx)
	} else {
		startup = contextutil.WithKeyboardCommandStartup(ctx)
	}
	pf, err := openWindow(startup)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Session cleanup must outlive a canceled keyboard command.
	switch {
	case selectPointer != nil:
		err = dispatchPinnedKeys(pf.Windows().WithContext(ctx), pin, perfuncted.SendKeys(text)) //nolint:contextcheck // ResolveID carries the caller's scope into the handle.
	case !guardFocus:
		err = dispatchKeyboardTextMode(ctx, pf, title, id, text, keys)
	default:
		step := perfuncted.Type(text)
		if keys {
			step = perfuncted.SendKeys(text)
		}
		err = dispatchActive(ctx, pf, expected, step)
	}
	if err != nil {
		return withLiteralTypingHint(err)
	}
	return keyboardSyncResult(syncIf(ctx, pf), guardedInput)
}

func keyboardSyncResult(err error, dispatched bool) error {
	if err != nil && dispatched {
		return fmt.Errorf("keyboard input was dispatched before synchronization failed: %w", err)
	}
	return err
}

func pasteText(ctx context.Context, pf *perfuncted.Session, text string, terminal bool, target *perfuncted.Window) error {
	if target != nil {
		ctx = contextutil.WithPasteDispatch(ctx, func(ctx context.Context, chord string) error {
			if err := target.WithContext(ctx).DoActive(perfuncted.SendKeys(chord)); err != nil { //nolint:contextcheck // Scoped window handle.
				return fmt.Errorf("clipboard already set: %w", err)
			}
			return nil
		})
	}
	pf = pf.WithContext(ctx)
	if terminal {
		return pf.PasteTerminal(text) //nolint:contextcheck // Scoped session.
	}
	return pf.Paste(text) //nolint:contextcheck // Scoped session.
}

func inputPasteCmd(open, guarded, lookup sessionOpener, cfg *cliConfig) *cobra.Command {
	var stdin, terminal bool
	var expectedActive string
	cmd := &cobra.Command{
		Use:   "paste TEXT | --stdin",
		Short: "Set the clipboard and paste text into the focused application",
		Long:  "Replace the clipboard and dispatch a paste chord without falling back to typing. With --expect-active, check focus before replacing the clipboard and again at dispatch. A late failure can leave the clipboard changed. Focus can still change after the last check.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			var expected *window.Info
			opener := open
			if cmd.Flags().Changed("expect-active") {
				info, err := parseExpectedWindow(expectedActive, true)
				if err != nil {
					return err
				}
				expected = &info
				opener = guarded
				ctx = contextutil.WithGuardedKeyboardStartup(ctx)
			} else {
				ctx = contextutil.WithKeyboardCommandStartup(ctx)
			}
			text, err := readKeyboardText(ctx, cmd.InOrStdin(), args, stdin)
			if err != nil {
				return err
			}
			if expected != nil && shouldCheckRemoteInputWindow(cfg, expected.NativeID) {
				if checkErr := checkWindowBeforeInput(ctx, lookup, "", expected); checkErr != nil {
					return checkErr
				}
			}
			pf, err := opener(contextutil.WithClipboardCommandStartup(withCLIClipboardOwner(ctx)))
			if err != nil {
				return err
			}
			defer pf.Close()
			var target *perfuncted.Window
			if expected != nil {
				target, err = expectedActiveWindow(ctx, pf, expected)
				if err != nil {
					return err
				}
			}
			if err := pasteText(ctx, pf, text, terminal, target); err != nil {
				return err
			}
			return keyboardSyncResult(inputCommandSync(cfg)(ctx, pf), true)
		},
	}
	cmd.Flags().BoolVar(&terminal, "terminal", false, "send Ctrl+Shift+V instead of Ctrl+V")
	_ = cmd.Flags().MarkHidden("terminal")
	cmd.Flags().StringVar(&expectedActive, "expect-active", "", "require the identity from window active --json or window wait --active --json without requesting activation")
	cmd.Flags().BoolVar(&stdin, "stdin", false, "read text from stdin")
	return cmd
}

func runUntargetedKeyboardText(ctx context.Context, open sessionOpener, syncIf func(context.Context, *perfuncted.Session) error, text string, keys bool) error {
	if keys {
		if err := input.ValidateKeySequence(ctx, text); err != nil {
			return err
		}
	}
	pf, err := open(contextutil.WithKeyboardCommandStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	if err := dispatchKeyboardTextMode(ctx, pf, "", "", text, keys); err != nil {
		return withLiteralTypingHint(err)
	}
	return syncIf(ctx, pf)
}

const maxKeyboardTextBytes = 4 * 1024 * 1024

// readTextStdin reads one byte past the limit to distinguish an exact fit
// from excess input. A regular file's size is only a capacity hint; stdin
// can be positioned mid-file, grow during the read, or report a stale size.
func readTextStdin(in io.Reader, limit int) (string, error) {
	if f, ok := in.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() && info.Size() > 4096 && info.Size() <= int64(limit) {
			var text strings.Builder
			text.Grow(int(info.Size()))
			_, copyErr := io.Copy(&text, io.LimitReader(in, int64(limit)+1))
			if copyErr != nil {
				return "", copyErr
			}
			return text.String(), nil
		}
	}
	return readTextStream(in, limit)
}

// Stream into progressively larger blocks, then copy directly into the
// final string once the byte count is known.
func readTextStream(in io.Reader, limit int) (string, error) {
	var blocks [][]byte
	size, total := 513, 0
	for total <= limit {
		buf := make([]byte, min(size, limit+1-total))
		var n int
		var err error
		for n < len(buf) && err == nil {
			var count int
			count, err = in.Read(buf[n:])
			n += count
		}
		if err != nil && err != io.EOF { //nolint:errorlint // Only bare EOF means a successful end of input for io.Reader.
			return "", err
		}
		blocks = append(blocks, buf[:n])
		total += n
		if err != nil {
			break
		}
		// Include one byte past each power of two to detect EOF without
		// reserving a larger block for an exact fit.
		size = min(total-1, 512<<10)
	}
	var text strings.Builder
	text.Grow(total)
	for _, block := range blocks {
		_, _ = text.Write(block)
	}
	return text.String(), nil
}

// Wait for stdin or cancellation without reopening the inherited pipe or
// changing its flags. The command is the sole reader of its input stream.
type pipeInput struct {
	file *os.File
	fds  [2]unix.PollFd
}

func (p *pipeInput) Read(buf []byte) (int, error) {
	for {
		_, err := unix.Poll(p.fds[:], -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if p.fds[1].Revents != 0 {
			return 0, context.Canceled
		}
		// Drain buffered bytes first. On a bare hangup, another FIFO
		// writer could connect before Read and leave it blocked again.
		if events := p.fds[0].Revents; events&unix.POLLHUP != 0 && events&unix.POLLIN == 0 {
			return 0, io.EOF
		}
		return p.file.Read(buf)
	}
}

func cancellableInput(ctx context.Context, in io.Reader) (io.Reader, func(), error) {
	file, ok := in.(*os.File)
	if !ok {
		return in, func() {}, nil
	}
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return in, func() {}, nil
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return nil, nil, err
	}
	var dup int
	if controlErr := raw.Control(func(fd uintptr) {
		var flags int
		flags, err = unix.FcntlInt(fd, unix.F_GETFL, 0)
		if err == nil && (flags&unix.O_ACCMODE == unix.O_WRONLY || flags&unix.O_PATH != 0) {
			err = unix.EBADF
		}
		if err == nil {
			dup, err = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 3)
		}
	}); controlErr != nil {
		return nil, nil, controlErr
	}
	if err != nil {
		return nil, nil, err
	}
	pipe := os.NewFile(uintptr(dup), file.Name())
	// Let Go read nonblocking pipes directly. A FIFO with no writer yet
	// returns EOF on read even when poll reports no events.
	if pipe.SetReadDeadline(time.Time{}) == nil {
		stop := context.AfterFunc(ctx, func() { _ = pipe.SetReadDeadline(time.Now()) })
		return pipe, func() { stop(); _ = pipe.Close() }, nil
	}
	wake, signal, err := os.Pipe()
	if err != nil {
		_ = pipe.Close()
		return nil, nil, err
	}
	p := &pipeInput{file: pipe}
	p.fds[0] = unix.PollFd{Fd: int32(dup), Events: unix.POLLIN}
	p.fds[1] = unix.PollFd{Fd: int32(wake.Fd())}
	stop := context.AfterFunc(ctx, func() { _ = signal.Close() })
	return p, func() {
		stop()
		_ = signal.Close()
		_ = wake.Close()
		_ = pipe.Close()
	}, nil
}

func readKeyboardText(ctx context.Context, in io.Reader, args []string, stdin bool) (string, error) {
	return readInputText(ctx, in, args, stdin, maxKeyboardTextBytes)
}

func readInputText(ctx context.Context, in io.Reader, args []string, stdin bool, limit int) (string, error) {
	var text string
	switch {
	case stdin && len(args) != 0:
		return "", fmt.Errorf("choose either text or --stdin")
	case stdin:
		reader, release, err := cancellableInput(ctx, in)
		if err != nil {
			return "", err
		}
		defer release()
		text, err = readTextStdin(reader, limit)
		if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
			return "", ctxErr
		}
		if err != nil {
			return "", err
		}
	case len(args) == 1:
		text = args[0]
	default:
		return "", fmt.Errorf("input requires exactly one text argument or --stdin")
	}
	if len(text) > limit {
		return "", fmt.Errorf("input text exceeds %d bytes", limit)
	}
	if !utf8.ValidString(text) {
		return "", fmt.Errorf("input text must be valid UTF-8")
	}
	if strings.IndexByte(text, 0) >= 0 {
		return "", errors.New("input text must not contain NUL")
	}
	return text, nil
}

func keyboardTarget(cmd *cobra.Command, title, id string) (bool, error) {
	byTitle, byID := cmd.Flags().Changed("window"), cmd.Flags().Changed("id")
	if byTitle && byID || byTitle && strings.TrimSpace(title) == "" || byID && strings.TrimSpace(id) == "" {
		return false, fmt.Errorf("choose one nonempty --window or --id")
	}
	return byTitle || byID, nil
}

func keyboardTargetSelection(cmd *cobra.Command, title, id, expectedActive, expectedPointer string) (bool, *window.Info, error) {
	targeted, err := keyboardTarget(cmd, title, id)
	if err != nil {
		return false, nil, err
	}
	if cmd.Flags().Changed("expect-pointer") {
		if targeted || cmd.Flags().Changed("active") || cmd.Flags().Changed("expect-active") {
			return false, nil, fmt.Errorf("choose --expect-pointer or another window selector")
		}
		info, parseErr := parseExpectedWindow(expectedPointer, false)
		return true, &info, parseErr
	}
	if cmd.Flags().Changed("active") {
		if targeted || cmd.Flags().Changed("expect-active") {
			return false, nil, fmt.Errorf("choose --active, --expect-active, --window, or --id")
		}
		return true, nil, nil
	}
	if !cmd.Flags().Changed("expect-active") {
		return targeted, nil, nil
	}
	if targeted {
		return false, nil, fmt.Errorf("choose --expect-active or a window selector")
	}
	info, err := parseExpectedWindow(expectedActive, true)
	if err != nil {
		return false, nil, err
	}
	return true, &info, nil
}

// parseExpectedWindow accepts identity metadata, never a title-only match.
func parseExpectedWindow(raw string, active bool) (window.Info, error) {
	var expected window.Info
	if len(raw) > 65536 || json.Unmarshal([]byte(raw), &expected) != nil ||
		(active && !expected.Active) || strings.TrimSpace(expected.NativeID) == "" || expected.PID < 0 ||
		(expected.PID == 0 && expected.AppID == "" && expected.Class == "") {
		kind := "pointer"
		if active {
			kind = "active"
		}
		return window.Info{}, fmt.Errorf("invalid expected %s window identity: %w", kind, window.ErrInvalidArgument)
	}
	return expected, nil
}

func dispatchActive(ctx context.Context, pf *perfuncted.Session, expected *window.Info, step perfuncted.Step) error {
	target, err := expectedActiveWindow(ctx, pf, expected)
	if err != nil {
		return err
	}
	return target.WithContext(ctx).DoActive(step) //nolint:contextcheck // The caller context is bound explicitly.
}

var errExpectedActiveWindowChanged = fmt.Errorf("expected active window changed: %w", perfuncted.ErrWindowIdentityChanged)

func expectedActiveWindow(ctx context.Context, pf *perfuncted.Session, expected *window.Info) (*perfuncted.Window, error) {
	target, err := activeWindow(ctx, pf.Windows())
	if err != nil {
		return nil, err
	}
	info := target.CachedInfo()
	// The JSON identity omits backend-private fields. DoActive binds the
	// complete observed identity, including the KWin owner, for revalidation.
	if expected != nil && (!matchesPublicWindow(info, *expected) || !info.Active) {
		return nil, errExpectedActiveWindowChanged
	}
	return target, nil
}

func dispatchKeyboardTextMode(ctx context.Context, pf *perfuncted.Session, title, id, text string, keys bool) error {
	if title == "" && id == "" {
		if keys {
			return pf.Input().WithContext(ctx).SendKeys(text) //nolint:contextcheck // Scoped context is bound explicitly.
		}
		return pf.Input().WithContext(ctx).Type(text) //nolint:contextcheck // Scoped context is bound explicitly.
	}
	step := perfuncted.Type(text)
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

// Give the chooser an absolute path without letting lexical cleanup of
// symlink/.. select a different file. Preserve the final filename.
func chooserPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd + "/" + path
	}
	if !strings.Contains(path, "/../") {
		return filepath.Clean(path), nil
	}
	dir, name := filepath.Split(path)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, name), nil
}

//nolint:contextcheck // The input bundle is bound to ctx for the entire interaction.
func typeChooserPath(ctx context.Context, pf *perfuncted.Session, target *perfuncted.Window, path string, confirm, focusedField, virtualKeyboard bool) error {
	if strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return errors.New("file chooser cannot type a path containing control characters")
	}
	in := pf.Input().WithContext(ctx)
	portalKeyboard := pf.Capability(perfuncted.CapabilityInput).Backend == "*input.RemoteDesktopBackend"
	firstShortcut := true
	sendKeys := func(keys string) error {
		keyCtx := ctx
		if portalKeyboard {
			keyCtx = contextutil.WithPortalNeutralKeyboard(ctx, firstShortcut)
			firstShortcut = false
		}
		return target.WithContext(keyCtx).DoActive(perfuncted.SendKeys(keys))
	}
	if err := checkChooserFocus(ctx, target); err != nil {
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
	text := prefix + path
	if !virtualKeyboard && !portalKeyboard {
		if err := in.PreflightLiteral(text); err != nil {
			preflightErr := fmt.Errorf("check file chooser path before typing: %w", err)
			if errors.Is(err, input.ErrNotSupported) && pf.Capability(perfuncted.CapabilityInput).Backend == "*input.GnomeNativeBackend" {
				return fillGTKChooserLocation(ctx, pf, target, path, focusedField, sendKeys, preflightErr)
			}
			return preflightErr
		}
	}
	if err := prepareTypedChooserField(ctx, target, focusedField, sendKeys); err != nil {
		return err
	}
	if err := checkChooserFocus(ctx, target); err != nil {
		return err
	}
	// KWin can report its keyboard state for the first time when the
	// field shortcut changes modifiers. Check the path before typing it.
	if portalKeyboard {
		if err := in.PreflightLiteral(text); err != nil {
			return fmt.Errorf("check file chooser path before typing: %w", err)
		}
	}
	return typePreparedChooserPath(ctx, in, target, text, len(prefix), confirm, virtualKeyboard, sendKeys)
}

//nolint:contextcheck // The input bundle is already bound to the chooser context.
func typePreparedChooserPath(ctx context.Context, in perfuncted.InputBundle, target *perfuncted.Window, text string, prefixLength int, confirm, virtualKeyboard bool, sendKeys func(string) error) error {
	var err error
	if virtualKeyboard {
		err = in.WithTimeout(30 * time.Second).Type(text)
	} else {
		err = target.WithContext(ctx).WithTimeout(30 * time.Second).DoActive(perfuncted.Type(text))
	}
	if err != nil {
		return err
	}
	if err := checkChooserFocus(ctx, target); err != nil {
		return err
	}
	if err := sendKeys("{home}" + strings.Repeat("{delete}", prefixLength)); err != nil {
		return err
	}
	return finishChooser(ctx, target, confirm, sendKeys)
}

//nolint:contextcheck // The accessibility bundle and locator are bound to the chooser context.
func fillGTKChooserLocation(ctx context.Context, pf *perfuncted.Session, target *perfuncted.Window, path string, focusedField bool, sendKeys func(string) error, preflightErr error) error {
	startup, cancel := context.WithTimeout(ctx, 2*time.Second)
	semantic, err := perfuncted.Open(perfuncted.WithStartupContext(startup), perfuncted.WithTarget(perfuncted.EnvironmentTarget(pf.Env())), perfuncted.Require(perfuncted.CapabilityAccessibility, perfuncted.CapabilityWindows))
	cancel()
	if err != nil {
		return errors.Join(preflightErr, err)
	}
	defer semantic.Close()
	chooser, err := findWindowByStableID(ctx, semantic.Windows(), target.ID().String())
	if err != nil || !sessionwindow.SameIdentity(chooser.CachedInfo(), target.CachedInfo()) {
		return preflightErr
	}
	return fillVerifiedGTKChooserLocation(ctx, semantic.Accessibility(), target, chooser, path, focusedField, sendKeys, preflightErr)
}

//nolint:contextcheck // The accessibility bundle and locator are bound to the chooser context.
func fillVerifiedGTKChooserLocation(ctx context.Context, a11y perfuncted.AccessibilityBundle, target, chooser *perfuncted.Window, path string, focusedField bool, sendKeys func(string) error, preflightErr error) error {
	a11y = a11y.WithContext(ctx).WithTimeout(2 * time.Second)
	scope, err := a11y.WindowRootFresh(chooser.ID().String())
	if err != nil {
		return preflightErr
	}
	tree, err := a11y.Snapshot(scope.Root, accessibility.SnapshotOptions{MaxNodes: 1, Fresh: true})
	if err != nil || tree.Root.Role != "file-chooser" || tree.Root.Attributes["toolkit"] != "gtk" {
		return preflightErr
	}

	focused, err := a11y.Focused(accessibility.SnapshotOptions{Fresh: true})
	if err != nil {
		return errors.Join(preflightErr, err)
	}
	placeholder := gtkChooserLocationPlaceholder(focused)
	if !focusedField && placeholder == "" {
		if keyErr := sendKeys("{ctrl+l}"); keyErr != nil {
			return keyErr
		}
		if focusErr := settledChooserFocus(ctx, target, chooserSettleDelay); focusErr != nil {
			return focusErr
		}
		focused, err = a11y.Focused(accessibility.SnapshotOptions{Fresh: true})
		if err != nil {
			return errors.Join(preflightErr, err)
		}
		placeholder = gtkChooserLocationPlaceholder(focused)
	}
	if placeholder == "" {
		return preflightErr
	}
	// The GtkFileChooserEntry advertises a placeholder. The GtkSearchEntry
	// in the chooser does not. Match the observed value without translating it.
	location := accessibility.Selector{
		RoleExact:  "text",
		States:     []string{"editable", "enabled", "focused", "showing", "single-line", "visible"},
		Attributes: map[string]string{"toolkit": "gtk", "placeholder-text": placeholder},
		Ancestors:  []accessibility.AncestorSelector{{Role: "file-chooser"}},
	}
	if focusErr := checkChooserFocus(ctx, target); focusErr != nil {
		return focusErr
	}
	field := chooser.WithContext(ctx).WithTimeout(2 * time.Second).Locator(location)
	receipt, _, err := field.FillVerified(path)
	if err != nil {
		return errors.Join(preflightErr, fmt.Errorf("fill file chooser location: %w", err))
	}
	if activateErr := activateGTKChooserLocation(ctx, a11y, target, receipt.Node.ID, path); activateErr != nil {
		return activateErr
	}
	return waitWindowGone(ctx, target, 10*time.Second, 75*time.Millisecond)
}

//nolint:contextcheck // The accessibility bundle is already bound to the chooser context.
func activateGTKChooserLocation(ctx context.Context, a11y perfuncted.AccessibilityBundle, target *perfuncted.Window, id accessibility.NodeID, path string) error {
	tree, err := a11y.Snapshot(id, accessibility.SnapshotOptions{Fresh: true, MaxNodes: 1, MaxTextBytes: len(path)})
	if err != nil {
		return err
	}
	current := tree.Root
	if current.ID != id || !slices.Contains(current.States, "focused") || current.TextTruncated || current.Text != path {
		return errors.New("file chooser location changed before activation")
	}
	if focusErr := checkChooserFocus(ctx, target); focusErr != nil {
		return focusErr
	}
	// Activate the verified entry itself. A global Return could accept a
	// different file if focus moved inside the chooser.
	_, err = a11y.InvokeActionByName(id, "activate")
	return err
}

func gtkChooserLocationPlaceholder(node accessibility.Node) string {
	if node.Role == "text" && node.Attributes["toolkit"] == "gtk" && slices.Contains(node.States, "editable") {
		return node.Attributes["placeholder-text"]
	}
	return ""
}

func prepareTypedChooserField(ctx context.Context, target *perfuncted.Window, focusedField bool, sendKeys func(string) error) error {
	prepare := "{ctrl+a}"
	if !focusedField {
		prepare = "{ctrl+l}"
	}
	if err := sendKeys(prepare); err != nil || focusedField {
		return err
	}
	if err := settledChooserFocus(ctx, target, chooserSettleDelay); err != nil {
		return err
	}
	return sendKeys("{ctrl+a}")
}

// selectFileGuarded never refocuses a chooser after initial activation. A
// successful final observation confirms disappearance, not acceptance of a file.
func selectFileGuarded(ctx context.Context, pf *perfuncted.Session, target *perfuncted.Window, path string, confirm, focusedField bool) (result error) {
	if err := checkChooserFocus(ctx, target); err != nil {
		return err
	}
	previous, err := pf.Clipboard().WithContext(ctx).Get() //nolint:contextcheck // Scoped context.
	wasUnset := errors.Is(err, clipboard.ErrSelectionUnset)
	if err != nil && !wasUnset {
		backend := pf.Capability(perfuncted.CapabilityInput).Backend
		canType := backend == "*input.GnomeNativeBackend" ||
			backend == "*input.RemoteDesktopBackend" ||
			(backend == "*input.XTestBackend" && pf.WaylandDisplay() == "")
		if ctx.Err() == nil && canType {
			return typeChooserPath(ctx, pf, target, path, confirm, focusedField, false)
		}
		return fmt.Errorf("read previous clipboard: %w", err)
	}
	cleanup, err := stageChooserClipboard(ctx, pf, path, previous, wasUnset)
	if cleanup != nil {
		defer func() { result = errors.Join(result, cleanup()) }()
	}
	if err != nil {
		return err
	}
	if pasteErr := pasteChooserPath(ctx, pf, target, path, focusedField); pasteErr != nil {
		return pasteErr
	}
	return finishChooser(ctx, target, confirm, pf.Input().WithContext(ctx).SendKeys) //nolint:contextcheck // Scoped context.
}

//nolint:contextcheck // Both the clipboard and input bundle use the caller's context.
func pasteChooserPath(ctx context.Context, pf *perfuncted.Session, target *perfuncted.Window, path string, focusedField bool) error {
	prepare := "{ctrl+l}"
	if focusedField {
		prepare = "{ctrl+a}"
	}
	if err := checkChooserFocus(ctx, target); err != nil {
		return err
	}
	in := pf.Input().WithContext(ctx)
	if err := in.SendKeys(prepare); err != nil {
		return err
	}
	current, err := pf.Clipboard().WithContext(ctx).Get()
	if err != nil {
		return err
	}
	if current != path {
		return errors.New("file chooser clipboard changed before paste")
	}
	if focusErr := checkChooserFocus(ctx, target); focusErr != nil {
		return focusErr
	}
	return in.SendKeys("{ctrl+v}")
}

// stageChooserClipboard returns cleanup even if publication may have failed.
// Previous text is restored while our owner is alive. An unset selection is
// restored by releasing only our owner, without clearing a new selection.
func stageChooserClipboard(ctx context.Context, pf *perfuncted.Session, path, previous string, wasUnset bool) (func() error, error) {
	var release func()
	register := func(stop func()) { release = stop }
	if wasUnset {
		stage := contextutil.WithTemporaryClipboardOwnerForUnsetSelection(ctx, register)
		err := pf.Clipboard().WithContext(stage).Set(path) //nolint:contextcheck // Scoped context.
		if release == nil {
			if err == nil {
				err = errors.New("file chooser clipboard backend did not provide a temporary owner")
			} else if errors.Is(err, perfuncted.ErrUnsupported) {
				err = fmt.Errorf("clipboard is unset and this backend cannot release a temporary selection: %w", err)
			}
			return nil, err
		}
		return func() error {
			release()
			return observeReleasedChooserClipboard(ctx, pf, path)
		}, err
	}
	stage := contextutil.WithClipboardPlainTextWrite(contextutil.WithClipboardOwnerRelease(ctx, register))
	err := pf.Clipboard().WithContext(stage).Set(path) //nolint:contextcheck // Scoped context.
	return func() error {
		if release != nil {
			defer release()
		}
		return restoreChooserClipboard(ctx, pf, path, previous)
	}, err
}

func finishChooser(ctx context.Context, target *perfuncted.Window, confirm bool, sendKeys func(string) error) error {
	if err := sendChooserEnter(ctx, target, chooserSettleDelay, false, sendKeys); err != nil {
		return err
	}
	if confirm {
		// The first Return may close the chooser. Observe its disappearance
		// while it settles, and leave the second Return timing unchanged.
		secondEnter := time.Now().Add(chooserSettleDelay)
		early := target.WithContext(ctx).WithTimeout(chooserSettleDelay)
		if err := early.WaitClosed(perfuncted.WaitEvery(chooserSettleDelay)); err == nil { //nolint:contextcheck // The early window handle carries the caller context and its bounded settling deadline.
			return ctx.Err()
		}
		if err := sendChooserEnter(ctx, target, time.Until(secondEnter), true, sendKeys); err != nil {
			return err
		}
	}
	return waitWindowGone(ctx, target, 10*time.Second, 75*time.Millisecond)
}

const chooserSettleDelay = 250 * time.Millisecond

// GTK can process a pasted location and resolve it after input dispatch has
// returned. Give each stage time to settle before rechecking focus and sending
// Return. The window still has to close before selection is reported.
func settledChooserFocus(ctx context.Context, target *perfuncted.Window, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	return checkChooserFocus(ctx, target)
}

func sendChooserEnter(ctx context.Context, target *perfuncted.Window, delay time.Duration, allowClosed bool, sendKeys func(string) error) error {
	err := settledChooserFocus(ctx, target, delay)
	if err == nil {
		err = sendKeys("{enter}")
	}
	if allowClosed && errors.Is(err, perfuncted.ErrWindowNotFound) {
		// The first Return may have accepted the selection on its own.
		return nil
	}
	return err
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
	cb := pf.Clipboard().WithContext(contextutil.WithClipboardPlainTextWrite(cleanup))
	current, err := cb.Get() //nolint:contextcheck // Bounded independent cleanup context.
	if err == nil && current == path {
		err = cb.Set(previous) //nolint:contextcheck // Bounded independent cleanup context.
	}
	if err != nil {
		return fmt.Errorf("restore clipboard: %w", err)
	}
	return nil
}

func observeReleasedChooserClipboard(ctx context.Context, pf *perfuncted.Session, path string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	current, err := pf.Clipboard().WithContext(cleanup).Get() //nolint:contextcheck // Bounded independent cleanup context.
	if errors.Is(err, clipboard.ErrSelectionUnset) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("verify clipboard after temporary owner release: %w", err)
	}
	if current == path {
		return errors.New("file chooser clipboard still holds the staged path after temporary owner release")
	}
	return nil
}

type pointerDrag struct {
	x1, y1, x2, y2 int
	button         int
	motion         input.MotionOptions
}

func moveRelativeX11(cmd *cobra.Command, scoped perfuncted.InputBundle, dx, dy int, verify bool, sync func() error) error {
	// Read from the same X11 backend that performs the motion. An XWayland
	// observation cannot certify a move on the host compositor.
	if !verify {
		if err := scoped.MouseMoveBy(dx, dy); err != nil {
			return err
		}
		if err := sync(); err != nil {
			return err
		}
		return writeCLIOutput(cmd.OutOrStdout(), "moved relative by %d,%d\n", dx, dy)
	}
	x, y, err := scoped.PointerLocation()
	if err != nil {
		return err
	}
	if moveErr := scoped.MouseMoveBy(dx, dy); moveErr != nil {
		return moveErr
	}
	if syncErr := sync(); syncErr != nil {
		return syncErr
	}
	gotX, gotY, err := scoped.PointerLocation()
	if err != nil {
		return fmt.Errorf("relative pointer position verification: %w", err)
	}
	if gotX != x+dx || gotY != y+dy {
		return fmt.Errorf("relative pointer move unverified: requested %d,%d, observed %d,%d", x+dx, y+dy, gotX, gotY)
	}
	return writeCLIOutput(cmd.OutOrStdout(), "moved relative by %d,%d to %d,%d\n", dx, dy, gotX, gotY)
}

// Only plain coordinate pairs take the short path. Leave motion options,
// repeated flags and invalid arguments to the regular command parser.
func exactX11Drag(args []string) (pointerDrag, bool) {
	if len(args) != 9 || args[0] != "drag" || !plainX11Environment() {
		return pointerDrag{}, false
	}
	d := pointerDrag{button: 1}
	seen := 0
	for i := 1; i < len(args); i += 2 {
		var coord *int
		switch args[i] {
		case "--x1":
			coord = &d.x1
			seen |= 1
		case "--y1":
			coord = &d.y1
			seen |= 2
		case "--x2":
			coord = &d.x2
			seen |= 4
		case "--y2":
			coord = &d.y2
			seen |= 8
		default:
			return d, false
		}
		if err := (*decimalGeometryValue)(coord).Set(args[i+1]); err != nil {
			return d, false
		}
	}
	return d, seen == 15
}

func (d pointerDrag) apply(scoped perfuncted.InputBundle) error {
	return scoped.DragAndDropWithButton(image.Pt(d.x1, d.y1), image.Pt(d.x2, d.y2), d.button, d.motion)
}

func (d pointerDrag) run(ctx context.Context, open sessionOpener, out io.Writer, cfg *cliConfig) error {
	pf, err := open(ctx)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	scoped := pf.Input().WithContext(ctx)
	err = d.apply(scoped) //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return err
	}
	if err := inputCommandSync(cfg)(ctx, pf); err != nil {
		return err
	}
	return d.write(out)
}

func (d pointerDrag) write(out io.Writer) error {
	var buf [96]byte
	line := appendCLIPair(append(buf[:0], "dragged "...), d.x1, ',', d.y1)
	return writeCLIPair(out, append(line, " to "...), d.x2, ',', d.y2)
}

func writePointerMove(out io.Writer, x, y int) error {
	var line [52]byte
	return writeCLIPair(out, append(line[:0], "moved to "...), x, ',', y)
}

func writePointerClick(out io.Writer, button, x, y int) error {
	var line [80]byte
	prefix := strconv.AppendInt(append(line[:0], "clicked button "...), int64(button), 10)
	return writeCLIPair(out, append(prefix, " at "...), x, ',', y)
}

// Only untraced, single-command X11 gestures enter this path. Keep the
// usual backend admission, coordinate validation and button cleanup.
func runHostGesture(ctx context.Context, out io.Writer, args []string) (bool, error) {
	drag, dragging := exactX11Drag(args)
	clicks, scrolling := exactX11Scroll(args)
	if !dragging && !scrolling {
		return false, nil
	}
	cfg := cliEnvironmentConfig()
	if cfg.traceActions || cfg.traceDelay != 0 || os.Getenv("PF_FORCE_INPUT") != "" {
		return false, nil
	}
	rt := hostX11InputRuntime()
	if rt.Display() == "" || rt.Get("WAYLAND_DISPLAY") != "" || rt.Get("WAYLAND_SOCKET") != "" {
		return false, nil
	}
	serial, release := contextutil.WithSerialOperationDeadlines(ctx)
	defer release()
	startup, op, _ := contextutil.StartSerialOperationDeadline(serial, perfuncted.DefaultTimeoutPolicy.Startup)
	backend, err := input.OpenPointerRuntimeContext(startup, rt, 0, 0)
	if backend != nil {
		defer backend.Close()
	}
	cause := contextutil.ErrorWithCause(startup)
	op.Finish(&err)
	if cause != nil {
		return true, cause
	}
	if err != nil {
		return true, &perfuncted.CapabilityError{Capability: perfuncted.CapabilityInput, Operation: "open", Err: errors.Join(perfuncted.ErrUnavailable, err)}
	}
	var direction string
	if scrolling {
		direction = args[1]
	}
	gate := x11GestureGate{backend}
	return true, gate.apply(serial, out, drag, direction, clicks)
}

func (g x11GestureGate) apply(ctx context.Context, out io.Writer, drag pointerDrag, direction string, clicks int) error {
	owner := sessioninput.New(g, g.backend)
	var err error
	query, op, _ := contextutil.StartSerialOperationDeadline(ctx, perfuncted.DefaultTimeoutPolicy.Short)
	if direction == "" {
		err = owner.DragAndDrop(query, drag.x1, drag.y1, drag.x2, drag.y2)
	} else {
		err = scrollOperation(direction).host(owner, query, clicks)
	}
	if err == nil {
		err = contextutil.ErrorWithCause(query)
	}
	op.Finish(&err)
	if err != nil {
		return err
	}
	if direction == "" {
		return drag.write(out)
	}
	return writeScroll(out, direction, clicks)
}

// The caller owns the backend until the action returns, and supplies
// the deadline for the single untimed gesture.
type x11GestureGate struct{ backend input.Inputter }

func (g x11GestureGate) CheckBackend(action string, backend any) error {
	reporter, ok := g.backend.(interface{ SupportedOperations() []string })
	if backend != g.backend || !ok || !slices.Contains(reporter.SupportedOperations(), action) {
		return &perfuncted.CapabilityError{Capability: perfuncted.CapabilityInput, Operation: action, Err: perfuncted.ErrUnsupported}
	}
	return nil
}
func (x11GestureGate) EnsureOpen() error { return nil }
func (x11GestureGate) InputContext(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
	return ctx, func() {}
}
func (x11GestureGate) Tracef(context.Context, string, string, ...any) {}
func (g x11GestureGate) Mechanism() string                            { return fmt.Sprintf("%T", g.backend) }
func (x11GestureGate) OperationError(operation string, err error) error {
	return hostInputOperationError(operation, err)
}

func hostInputOperationError(operation string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var unsupported capability.UnsupportedError
	if errors.Is(err, input.ErrNotSupported) || errors.As(err, &unsupported) {
		err = errors.Join(perfuncted.ErrUnsupported, err)
	}
	return &perfuncted.OperationError{Capability: perfuncted.CapabilityInput, Operation: operation, Err: err}
}
