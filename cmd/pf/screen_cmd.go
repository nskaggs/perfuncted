package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	captureutil "github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

func writePNGHash(ctx context.Context, in io.Reader, out io.Writer, path string, rect image.Rectangle) error {
	img, err := decodeFindRegion(ctx, in, path, "source PNG", rect)
	if err != nil {
		return err
	}
	return writeCLIOutputContext(ctx, out, "0x%08x\n", find.PixelHash(img, nil))
}

// singleOutputPhysicalResolution uses already-authoritative output metadata
// instead of requesting permission to capture private screen pixels. Multiple
// displays are intentionally left to the established screen backend because
// their physical sizes cannot be safely combined from logical coordinates.
func singleOutputPhysicalResolution(ctx context.Context, outputs perfuncted.OutputBundle) (int, int, bool) {
	if outputs == (perfuncted.OutputBundle{}) {
		return 0, 0, false
	}
	items, err := outputs.WithContext(ctx).List() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	if err != nil || ctx.Err() != nil {
		return 0, 0, false
	}
	return singleAvailablePixelSize(items)
}

func singleAvailablePixelSize(items []output.Info) (int, int, bool) {
	if len(items) != 1 {
		return 0, 0, false
	}
	item := items[0]
	width, height := item.ScreenPixelSize()
	if !item.Available || width <= 0 || height <= 0 {
		return 0, 0, false
	}
	return width, height, true
}

func writeX11ScreenResolution(ctx context.Context, out io.Writer, display string) error {
	ctx = contextutil.Default(ctx)
	policy := perfuncted.DefaultTimeoutPolicy
	startup, stopStartup := context.WithTimeout(contextutil.WithScreenResolutionStartup(ctx), policy.Startup)
	lister, err := output.NewX11ListerContext(startup, display)
	startupErr := contextutil.ErrorWithCause(startup)
	stopStartup()
	if lister != nil {
		defer lister.Close()
	}
	if startupErr != nil {
		return startupErr
	}
	if err != nil {
		return &perfuncted.CapabilityError{
			Capability: perfuncted.CapabilityScreen,
			Operation:  "open",
			Err:        errors.Join(perfuncted.ErrUnavailable, fmt.Errorf("screen/x11: %w", err)),
		}
	}
	query, stopQuery := context.WithTimeout(ctx, policy.Medium)
	outs, err := lister.List(query)
	queryErr := query.Err()
	stopQuery()
	if err == nil && queryErr == nil {
		if w, h, ok := singleAvailablePixelSize(outs); ok {
			return writeResolution(out, w, h)
		}
	}
	resolution, stopResolution := context.WithTimeout(ctx, policy.Medium)
	defer stopResolution()
	w, h, err := lister.RootResolution(resolution)
	if contextErr := contextutil.ErrorWithCause(resolution); contextErr != nil {
		return contextErr
	}
	if err != nil {
		return &perfuncted.OperationError{Capability: perfuncted.CapabilityScreen, Operation: "resolution", Err: err}
	}
	return writeResolution(out, w, h)
}

func writeX11ScreenHash(ctx context.Context, out io.Writer, display, region string) error {
	var rect image.Rectangle
	if region != "" {
		var err error
		rect, err = parseRect(region)
		if err != nil {
			return err
		}
	}
	policy := perfuncted.DefaultTimeoutPolicy
	startup, stopStartup := context.WithTimeout(ctx, policy.Startup)
	backend, err := screen.OpenX11RootHash(startup, display)
	startupErr := contextutil.ErrorWithCause(startup)
	stopStartup()
	if backend != nil {
		defer backend.Close()
	}
	if startupErr != nil {
		return startupErr
	}
	if err != nil {
		return &perfuncted.CapabilityError{Capability: perfuncted.CapabilityScreen, Operation: "open", Err: errors.Join(perfuncted.ErrUnavailable, err)}
	}
	query, stopQuery := context.WithTimeout(ctx, policy.Medium)
	defer stopQuery()
	hash, err := backend.Hash(query, rect)
	if ctxErr := contextutil.ErrorWithCause(query); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return &perfuncted.OperationError{Capability: perfuncted.CapabilityScreen, Operation: "hash", Err: err}
	}
	return writeCLIOutput(out, "0x%08x\n", hash)
}

func writeScreenResolution(ctx context.Context, openPF sessionOpener, out io.Writer) error {
	ctx = contextutil.WithScreenWholeDesktop(ctx)
	pf, err := openPF(contextutil.WithScreenResolutionStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	if w, h, ok := singleOutputPhysicalResolution(ctx, pf.Outputs()); ok {
		return writeResolution(out, w, h)
	}
	w, h, err := pf.Screen().WithContext(ctx).Resolution() //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return err
	}
	return writeResolution(out, w, h)
}

type screenWindowSelector struct {
	kind  string
	id    string
	title string
	pid   int32
}

var screenWindowSelectorFlags = []string{"active", "id", "window", "window-contains", "pid"}

func parseScreenWindowSelector(cmd *cobra.Command, id string, pid int32, metadata string) (screenWindowSelector, bool, error) {
	if metadata == "-" {
		return screenWindowSelector{}, false, fmt.Errorf("%w: --metadata requires a file path separate from stdout", perfuncted.ErrInvalidArgument)
	}
	selected := make([]string, 0, len(screenWindowSelectorFlags))
	for _, flag := range screenWindowSelectorFlags {
		if cmd.Flags().Changed(flag) {
			selected = append(selected, flag)
		}
	}
	if len(selected) == 0 {
		return screenWindowSelector{}, false, nil
	}
	if len(selected) != 1 {
		return screenWindowSelector{}, false, fmt.Errorf("%w: choose exactly one window selector: --active, --id, --window, --window-contains, or --pid", perfuncted.ErrInvalidArgument)
	}
	if cmd.Flags().Changed("rect") {
		return screenWindowSelector{}, false, fmt.Errorf("%w: --rect cannot be combined with a window selector", perfuncted.ErrInvalidArgument)
	}
	var title string
	if selected[0] == "window" || selected[0] == "window-contains" {
		var err error
		title, err = cmd.Flags().GetString(selected[0])
		if err != nil {
			return screenWindowSelector{}, false, err
		}
	}
	return validateScreenWindowSelector(selected[0], id, title, pid)
}

func validateScreenWindowSelector(kind, id, title string, pid int32) (screenWindowSelector, bool, error) {
	selector := screenWindowSelector{kind: kind}
	switch selector.kind {
	case "id":
		if strings.TrimSpace(id) == "" {
			return screenWindowSelector{}, false, fmt.Errorf("%w: --id must be non-empty", perfuncted.ErrInvalidArgument)
		}
		selector.id = id
	case "window", "window-contains":
		if strings.TrimSpace(title) == "" {
			return screenWindowSelector{}, false, fmt.Errorf("%w: --%s must be non-empty", perfuncted.ErrInvalidArgument, kind)
		}
		selector.title = title
	case "pid":
		if pid <= 0 {
			return screenWindowSelector{}, false, fmt.Errorf("%w: --pid must be positive", perfuncted.ErrInvalidArgument)
		}
		selector.pid = pid
	}
	return selector, true, nil
}

func resolveScreenWindow(ctx context.Context, bundle perfuncted.WindowBundle, selector screenWindowSelector) (*perfuncted.Window, error) {
	switch selector.kind {
	case "active":
		return activeWindow(ctx, bundle)
	case "id":
		return resolveWindowID(ctx, bundle, selector.id, true)
	case "window":
		return bundle.WithContext(ctx).Find(window.Match{TitleExact: selector.title}) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	case "window-contains":
		return findWindowByTitle(ctx, bundle, selector.title)
	case "pid":
		pid := selector.pid
		return bundle.WithContext(ctx).Find(window.Match{PID: &pid}) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	default:
		return nil, fmt.Errorf("%w: unknown screen window selector", perfuncted.ErrInvalidArgument)
	}
}

func sameOutputPath(left, right string) bool {
	if left == "" || right == "" || left == "-" || right == "-" {
		return false
	}
	if left == right || sameFile(left, right) {
		return true
	}
	// An atomic rename publishes into a directory entry. Two names may
	// designate the same entry even before either output file exists.
	leftDir, leftName := filepath.Split(left)
	rightDir, rightName := filepath.Split(right)
	if leftName != rightName {
		return false
	}
	if leftDir == "" {
		leftDir = "."
	}
	if rightDir == "" {
		rightDir = "."
	}
	// Resolve the original parents before cleaning any symlink/.. pairs.
	leftInfo, leftErr := os.Stat(leftDir)
	rightInfo, rightErr := os.Stat(rightDir)
	if leftErr == nil && rightErr == nil {
		return os.SameFile(leftInfo, rightInfo)
	}
	// Preserve conservative collision detection for unavailable parents.
	leftAbs, leftErr := filepath.Abs(left)
	rightAbs, rightErr := filepath.Abs(right)
	return leftErr == nil && rightErr == nil && leftAbs == rightAbs
}

func sameFile(left, right string) bool {
	leftInfo, leftErr := os.Stat(left)
	rightInfo, rightErr := os.Stat(right)
	return leftErr == nil && rightErr == nil && os.SameFile(leftInfo, rightInfo)
}

func stageCaptureMetadata(ctx context.Context, path string) (*os.File, error) {
	if path == "" {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Rename replaces a symlink at the destination, so inspect the entry
	// itself. Reject directories before writing any PNG bytes.
	info, err := os.Lstat(path)
	if err == nil && info.IsDir() {
		return nil, fmt.Errorf("%w: metadata output %q is a directory", perfuncted.ErrInvalidArgument, path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect metadata %q: %w", path, err)
	}
	file, err := captureutil.CreateTempBeside(path, ".perfuncted-capture-*.json")
	if err != nil {
		return nil, fmt.Errorf("create metadata %q: %w", path, err)
	}
	return file, nil
}

func writeCaptureMetadata(ctx context.Context, capture any, file *os.File, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	encodeErr := encoder.Encode(capture)
	closeErr := file.Close()
	if encodeErr != nil && closeErr != nil {
		return errors.Join(encodeErr, fmt.Errorf("close metadata %q: %w", path, closeErr))
	}
	if encodeErr != nil {
		return encodeErr
	}
	if closeErr != nil {
		return fmt.Errorf("close metadata %q: %w", path, closeErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("publish metadata %q: %w", path, err)
	}
	return nil
}

type monitorWindowFlags struct {
	id  string
	pid int32
}

func (f *monitorWindowFlags) bind(cmd *cobra.Command) {
	addActiveWindowFlag(cmd.Flags(), nil)
	cmd.Flags().StringVar(&f.id, "id", "", "monitor a stable window ID")
	cmd.Flags().String("window", "", "monitor one exact case-insensitive window title")
	cmd.Flags().String("window-contains", "", "monitor one unique case-insensitive title substring")
	cmd.Flags().Var((*decimalPIDValue)(&f.pid), "pid", "monitor one unique window owned by this decimal PID")
}

type windowHashSource struct{ target *perfuncted.Window }

func writeWindowHash(ctx context.Context, out io.Writer, open sessionOpener, selector screenWindowSelector, read func(context.Context, windowHashSource) (uint32, error)) error {
	pf, err := open(ctx)
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	return writeWindowHashFromSession(ctx, out, pf, selector, read)
}

func writeWindowHashFromSession(ctx context.Context, out io.Writer, pf *perfuncted.Session, selector screenWindowSelector, read func(context.Context, windowHashSource) (uint32, error)) error {
	target, err := resolveScreenWindow(ctx, pf.Windows(), selector)
	if err != nil {
		return err
	}
	h, err := read(ctx, windowHashSource{target})
	if err != nil {
		return err
	}
	return writeCLIOutputContext(ctx, out, "0x%08x\n", h)
}

func (s windowHashSource) Grab(ctx context.Context, _ image.Rectangle) (image.Image, error) {
	capture, err := s.target.WithContext(contextutil.WithScreenWatchTarget(ctx, contextutil.ScreenWatchWindow)).Capture() //nolint:contextcheck // The scoped window already binds the caller context.
	return capture.Image, err
}

func windowHash(ctx context.Context, s windowHashSource) (uint32, error) {
	return find.GrabHash(ctx, s, image.Rectangle{}, nil)
}

func (s windowHashSource) waitForChange(ctx context.Context, initial uint32, captureInitial bool, poll time.Duration) (uint32, error) {
	if captureInitial {
		var err error
		initial, err = windowHash(ctx, s)
		if err != nil {
			return 0, err
		}
	}
	h, err := find.WaitForChange(ctx, s, image.Rectangle{}, initial, poll, nil)
	if canceled := ctx.Err(); canceled != nil && onlyWatchCancellation(err, canceled) {
		return 0, fmt.Errorf("waiting for window hash to change from %08x: %w", initial, contextutil.ErrorWithCause(ctx))
	}
	return h, err
}

func (s windowHashSource) waitForStable(ctx context.Context, last uint32, requireChange bool, stable int, poll time.Duration) (uint32, error) {
	confirmChange := requireChange && stable == 1
	count := 0
	if !requireChange && last != 0 {
		count = 1
	}
	// Each capture follows the selected window. A fixed desktop rectangle
	// would observe the old location after a move.
	_, err := find.WaitForFn(ctx, s, image.Rectangle{}, func(_ context.Context, img image.Image) bool {
		h := find.PixelHash(img, nil)
		// Count the first changed frame in this poll, so confirmation
		// comes on the next poll instead of an immediate second grab.
		if requireChange && h == last {
			return false
		}
		requireChange = false
		if h != last {
			last, count = h, 0
		}
		count++
		return count >= stable
	}, poll)
	if err == nil && confirmChange {
		// As for regions, still require a fresh capture after the change.
		last, err = windowHash(ctx, s)
	}
	if canceled := ctx.Err(); canceled != nil && onlyWatchCancellation(err, canceled) {
		if requireChange {
			return 0, fmt.Errorf("waiting for window hash to change from %08x: %w", last, contextutil.ErrorWithCause(ctx))
		}
		return 0, fmt.Errorf("waiting for stable window hash (%d/%d samples): %w", count, stable, contextutil.ErrorWithCause(ctx))
	}
	return last, err
}

//nolint:gocyclo // Cobra command assembly is intentionally centralized
func screenCmd(
	openPF sessionOpener,
	optionalOpeners ...sessionOpener,
) *cobra.Command {
	cmd := &cobra.Command{Use: "screen", Short: "Screen capture operations"}
	windowOpen := openPF
	if len(optionalOpeners) > 1 {
		windowOpen = optionalOpeners[1]
	}

	var checksumRectFlag, checksumImage string
	var checksumWindow monitorWindowFlags
	checksum := &cobra.Command{
		Use:   "hash",
		Short: "Print the CRC32 pixel hash of the desktop, a window, or a PNG",
		Long: `Print the CRC32 pixel hash of the whole desktop by default.

On Sway, whole-desktop and region hashes can span outputs with complete,
nonoverlapping coverage at one integer scale. Each output is captured separately.
To hash one named output:
  pf screen latest --name OUTPUT --once --png - | pf screen hash --image -

Use --image FILE to hash a saved PNG without desktop access, or --image -
to read one complete PNG from stdin. With --image, --rect selects image pixels.

pf wait hash, pf wait change and pf wait stable default to --rect 0,0,100,100.
To compare hashes, pass the same --rect to both commands. To track changes
in one window, use the same --id with pf screen hash and pf wait change.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			selector, hasWindow, err := parseScreenWindowSelector(cmd, checksumWindow.id, checksumWindow.pid, "")
			if err != nil {
				return err
			}
			if hasWindow {
				if cmd.Flags().Changed("image") {
					return fmt.Errorf("--image cannot be combined with a window selector")
				}
				return writeWindowHash(cmd.Context(), cmd.OutOrStdout(), windowOpen, selector, windowHash)
			}
			r, err := findCaptureRect(cmd, checksumRectFlag, checksumImage)
			if err != nil {
				return err
			}
			if checksumImage != "" {
				return writePNGHash(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), checksumImage, r)
			}
			ctx := contextutil.WithScreenHashStartup(cmd.Context(), r)
			if r.Empty() {
				ctx = contextutil.WithScreenWholeDesktop(ctx)
			}
			pf, err := openPF(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			h, err := pf.Screen().WithContext(ctx).GrabRegionHash(r)
			if err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "0x%08x\n", h)
		},
	}
	checksum.Flags().StringVar(&checksumRectFlag, "rect", "", "x0,y0,x1,y1 (image pixels with --image)")
	checksum.Flags().StringVar(&checksumImage, "image", "", "hash a PNG file or one PNG from stdin (-)")
	checksumWindow.bind(checksum)

	cmd.AddCommand(checksum, pixelsCmd(openPF))

	var watchRectFlag, watchPollFlag, watchDurFlag string
	var watchWindow monitorWindowFlags
	var watchJSON bool
	var watchChanges, watchIncludePixels bool
	watch := &cobra.Command{
		Use:   "watch",
		Short: "Continuously observe changes in the desktop, a region, or a window",
		Args:  cobra.NoArgs,
		Long: `Polls the desktop by default, an explicit region, or a stable window, and
prints a timestamped line whenever the pixel hash
changes. Useful for tuning poll intervals, spotting oscillating regions, and
understanding which parts of the screen change during an action.

Output format:
  <timestamp>  <hash>  <label>

With --changes --json, emit metadata-only NDJSON.
--active selects once when the watch starts.
On Sway, desktop and region watches can span outputs with complete,
nonoverlapping coverage at one integer scale. Each output is captured separately.
Window capture uses the visible desktop crop.
With the Screenshot portal, hash-only regions use PNG pixel coordinates.
For portal frames, use pf screen latest --portal monitor or
pf screen latest --portal window.
With native KWin ScreenShot2, --rect uses physical workspace pixels. Change
records use coordinate_space=kwin-workspace-pixels for screen_rect and
dirty_rects. Pixels beyond a partially clipped workspace edge are transparent.
Other change records use desktop coordinates.
The initial frame and resyncs have no base frame; unchanged samples are silent.
Dirty rectangles are capped at 256 before full-frame resync.
Geometry version starts at 1 and advances when screen bounds, image bounds, or
the coordinate space or provenance changes.
Format and rectangle-overflow resyncs retain the geometry version.
Negative poll intervals and durations are rejected.
With --include-pixels (requires --changes --json), pixels contains PNG
payloads in base64, with image-space bounds, dimensions and capture scale.
Full frames contain the entire capture; deltas contain exact changed crops.
Pixel records are limited to 16 MiB serialized (including newline), and PNG
working dimensions to 16 Mi pixels and 16384 pixels per axis. Oversized
records fail before output. No pixels are encoded without explicit opt-in.

Runs until --duration expires or Ctrl+C. If --duration expires before the
first sample, the command reports an error.`,
		RunE: func(cmd *cobra.Command, _ []string) (retErr error) {

			mode := cliOutputMode(watchJSON)
			if watchIncludePixels && (!watchChanges || mode != outputModeJSON) {
				return fmt.Errorf("--include-pixels requires --changes --json")
			}
			if watchChanges && mode != outputModeJSON {
				return fmt.Errorf("--changes requires --json")
			}
			selector, hasWindow, err := parseScreenWindowSelector(cmd, watchWindow.id, watchWindow.pid, "")
			if err != nil {
				return err
			}
			var r image.Rectangle
			if cmd.Flags().Changed("rect") {
				r, err = parseRect(watchRectFlag)
				if err != nil {
					return err
				}
			}
			poll, err := parseDuration(watchPollFlag, 100*time.Millisecond)
			if err != nil {
				return err
			}
			if poll <= 0 {
				poll = 100 * time.Millisecond
			}
			dur, err := parseDuration(watchDurFlag, 0)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var samples watchSampleWriter
			if dur > 0 {
				deadline, cancel := context.WithTimeoutCause(ctx, dur, errScreenWatchDuration)
				defer cancel()
				defer func() { samples.classifyDuration(deadline, ctx, &retErr) }()
				ctx = deadline
			}
			if ctx.Err() != nil {
				return nil
			}
			if !hasWindow {
				if r.Empty() {
					ctx = contextutil.WithScreenWholeDesktop(ctx)
				}
				switch {
				case !watchChanges:
					ctx = contextutil.WithScreenHashWaitStartup(ctx, r)
				case !r.Empty():
					ctx = contextutil.WithScreenGrabStartup(ctx, r)
				}
			}
			streamCtx, closeOutput, err := openWatchOutput(ctx, cmd.OutOrStdout(), &samples)
			if err != nil {
				return err
			}
			defer closeOutput(&retErr)
			ctx = streamCtx
			out := &samples
			watchOpen := openPF
			if hasWindow {
				watchOpen = windowOpen
			}
			pf, err := watchOpen(ctx)
			if err != nil {
				return watchError(ctx, err)
			}
			defer pf.Close()

			var target *perfuncted.Window
			if hasWindow {
				target, err = resolveScreenWindow(ctx, pf.Windows(), selector)
				if err != nil {
					return watchError(ctx, err)
				}
			}
			if watchChanges {
				// Dirty comparison holds the current and previous frames.
				// Give each one separate storage for the life of that frame.
				var buffers [2][]byte
				nextBuffer := 0
				return watchScreenChanges(ctx, out, r, poll, func(ctx context.Context, r image.Rectangle) (screen.Capture, error) {
					if target != nil {
						capture, err := pf.Screen().WithContext(contextutil.WithScreenWatchTarget(ctx, contextutil.ScreenWatchWindow)).CaptureWindow(target) //nolint:contextcheck // Bound by WithContext.
						return capture.Capture, err
					}
					ctx = contextutil.WithScreenWatchCaptureBuffer(ctx, &buffers[nextBuffer])
					nextBuffer ^= 1
					if r == (image.Rectangle{}) {
						return pf.Screen().WithContext(ctx).Capture() //nolint:contextcheck // Bound by WithContext.
					}
					return pf.Screen().WithContext(contextutil.WithScreenWatchTarget(ctx, contextutil.ScreenWatchRegion)).Capture(r) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
				}, watchIncludePixels)
			}
			var last uint32
			first := true
			start := time.Now()
			streak := 0
			enc := newCLIJSONEncoder(out)
			timer := time.NewTimer(poll)
			stopAndDrainTimer(timer)
			defer timer.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				default:
				}
				var h uint32
				var err error
				switch {
				case target != nil:
					h, err = windowHash(ctx, windowHashSource{target})
				case r == (image.Rectangle{}):
					h, err = pf.Screen().WithContext(ctx).GrabFullHash()
				default:
					h, err = pf.Screen().WithContext(ctx).GrabRegionHash(r)
				}
				if err != nil {
					return watchError(ctx, err)
				}
				ts := time.Now().Format("15:04:05.000")
				switch {
				case first:
					if mode == outputModeJSON {
						if err := enc.Encode(map[string]any{"timestamp": ts, "hash": fmt.Sprintf("0x%08x", h), "event": "initial"}); err != nil {
							return err
						}
					} else {
						if err := writeCLIOutput(out, "%s  0x%08x  (initial)\n", ts, h); err != nil {
							return err
						}
					}
					last = h
					first = false
					streak = 1
				case h != last:
					elapsed := time.Since(start)
					if mode == outputModeJSON {
						if err := enc.Encode(map[string]any{"timestamp": ts, "hash": fmt.Sprintf("0x%08x", h), "event": "change", "elapsed": elapsed.Round(time.Millisecond).String(), "stable": streak}); err != nil {
							return err
						}
					} else {
						if err := writeCLIOutput(out, "%s  0x%08x  (+%s after %d stable)\n", ts, h, elapsed.Round(time.Millisecond), streak); err != nil {
							return err
						}
					}
					last = h
					start = time.Now()
					streak = 1
				default:
					streak++
				}
				timer.Reset(poll)
				select {
				case <-ctx.Done():
					return nil
				case <-timer.C:
				}
			}
		},
	}
	watch.Flags().StringVar(&watchRectFlag, "rect", "", "x0,y0,x1,y1 region to monitor (default: desktop)")
	watch.Flags().StringVar(&watchPollFlag, "poll", "100ms", "poll interval")
	watch.Flags().StringVar(&watchDurFlag, "duration", "", "stop after this duration (e.g. 10s); default runs until Ctrl+C")
	watch.Flags().BoolVar(&watchJSON, "json", false, "emit JSON output")
	watchWindow.bind(watch)
	watch.Flags().BoolVar(&watchChanges, "changes", false, "emit metadata-only dirty rectangles (requires --json)")
	watch.Flags().BoolVar(&watchIncludePixels, "include-pixels", false, "include exact PNG crops (requires --changes --json)")
	cmd.AddCommand(watch)
	portalOpen := openPF
	if len(optionalOpeners) > 2 {
		portalOpen = optionalOpeners[2]
	}
	cmd.AddCommand(latestCmd(openPF, windowOpen, portalOpen))

	openResolution := openPF
	if len(optionalOpeners) != 0 {
		openResolution = optionalOpeners[0]
	}
	resolution := &cobra.Command{
		Use:   "resolution",
		Short: "Print the screen resolution",
		Long:  "Print the desktop raster dimensions. On Sway with multiple outputs, use pf output list to see each output's resolution.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeScreenResolution(cmd.Context(), openResolution, cmd.OutOrStdout())
		},
	}

	cmd.AddCommand(resolution)

	return cmd
}

// The session validates the source layout before returning a capture.
func writePackedRGBAPixels(ctx context.Context, dst io.Writer, img image.Image) error {
	bounds := img.Bounds()
	width := bounds.Dx()
	if invalidPackedFrameBounds(bounds) {
		return fmt.Errorf("screen: invalid RGBA frame bounds %v", bounds)
	}
	rgba, packed := img.(*image.RGBA)
	const largeFrameBytes = 16 * 1024 * 1024
	if packed && rgba.Stride == width*4 && bounds.Dy() <= len(rgba.Pix)/rgba.Stride &&
		bounds.Dy() > largeFrameBytes/rgba.Stride {
		return writePackedFrame(ctx, dst, rgba.Pix[:bounds.Dy()*rgba.Stride])
	}
	var converted *image.RGBA
	if !packed {
		// Bound scratch space even when a custom image represents a very wide row.
		converted = image.NewRGBA(image.Rect(0, 0, min(width, 16*1024), 1))
	}
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; {
			if err := ctx.Err(); err != nil {
				return err
			}
			var pixels []byte
			if packed {
				offset := rgba.PixOffset(x, y)
				pixels = rgba.Pix[offset : offset+width*4]
			} else {
				n := min(bounds.Max.X-x, converted.Rect.Dx())
				draw.Draw(converted, image.Rect(0, 0, n, 1), img, image.Pt(x, y), draw.Src)
				pixels = converted.Pix[:n*4]
			}
			n, err := dst.Write(pixels)
			if err != nil {
				return err
			}
			if n != len(pixels) {
				return io.ErrShortWrite
			}
			x += n / 4
		}
	}
	return nil
}

func invalidPackedFrameBounds(bounds image.Rectangle) bool {
	return bounds.Empty() || bounds.Dy() <= 0 || bounds.Dx() <= 0 || bounds.Dx() > int(^uint(0)>>1)/4
}

func writePackedFrame(ctx context.Context, dst io.Writer, pixels []byte) error {
	// Large packed frames benefit from fewer writes. Keep the batch
	// size bounded so cancellation is checked during output.
	remaining := pixels
	for len(remaining) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := remaining[:min(len(remaining), 64*1024)]
		n, err := dst.Write(chunk)
		if err != nil {
			return err
		}
		if n != len(chunk) {
			return io.ErrShortWrite
		}
		remaining = remaining[n:]
	}
	return nil
}

func stopAndDrainTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

// ── input ────────────────────────────────────────────────────────────────────────────

// grabDestination never silently writes the Flatpak default into its private
// /tmp. Piping stdout to a host file works without widening sandbox grants.
func grabDestination(requested string, flatpak bool) string {
	if requested != "" {
		return requested
	}
	if flatpak {
		return "-"
	}
	return "/tmp/pf-grab.png"
}

func insideFlatpakSandbox() bool {
	_, err := os.Stat("/.flatpak-info")
	return err == nil
}

// Binary screen output can corrupt terminal state. Files, pipes, and
// non-terminal character devices are valid destinations.
func refuseBinaryTerminal(w io.Writer) error {
	f, ok := w.(*os.File)
	if !ok {
		return nil
	}
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("inspect screenshot output: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return nil
	}
	_, err = unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	if errors.Is(err, unix.ENOTTY) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect screenshot output: %w", err)
	}
	return errors.New("screen output is binary; redirect stdout to a file or pipe")
}

// Check every path as it is parsed. A repeated --out or --metadata could
// otherwise hide a missing path that turned a selector into a filename.
func screenshotPath(cmd *cobra.Command, dst *string) func(string) error {
	return func(path string) error {
		if path == "" {
			return fmt.Errorf("%w: path must be nonempty", perfuncted.ErrInvalidArgument)
		}
		key, _, _ := strings.Cut(path, "=")
		if key == "-h" || strings.HasPrefix(key, "--") && cmd.Flags().Lookup(key[2:]) != nil {
			return errors.New("use ./ before a filename that matches a flag")
		}
		*dst = path
		return nil
	}
}

func screenshotCmd(openPF, windowOpen sessionOpener) *cobra.Command {
	var grabRectFlag, grabOutFlag string
	var grabWindowIDFlag, grabMetadataFlag string
	var grabPIDFlag int32
	var grabBackgroundFlag bool

	grab := &cobra.Command{
		Use:   "screenshot",
		Short: "Capture the desktop, a screen region, or selected window as PNG",
		Long: `Capture the entire desktop by default, an explicit --rect region, or select one window with exactly one of
--active, --id, --window, --window-contains, or --pid. Title
matching is exact and case-insensitive unless --window-contains is used;
PID selection fails if that process owns multiple windows. Window selectors
cannot be combined with --rect. Window capture uses the window manager's
reported bounds to crop the visible desktop composite, so overlapping windows
may appear. Minimized, clipped, or geometry-unknown targets are rejected.
The Screenshot portal supplies image pixels without a window mapping. On
that backend, --rect uses coordinates in the portal image. For a window,
use the desktop chooser with pf screen latest --portal window --once --png window.png.

For one Sway monitor, use pf screen latest --focused-output --once --png monitor.png
or select a specific monitor with --name instead of --focused-output.
On Sway, --rect uses logical desktop coordinates. Screenshots spanning
outputs require complete, nonoverlapping coverage at the same integer scale.
Each output is captured separately.

With a window selector, --background requests target-only pixels. On X11
this requires an already-redirected Composite pixmap. On KDE Wayland it
requires authorized KWin ScreenShot2 capture and a frame on the current
desktop with an integer logical position and size. The PNG preserves native
pixels and may be larger than the logical window. The frame includes
decorations and excludes the cursor and drop shadow. Capture keeps the
current window focused and fails if the target frame cannot be verified.
On Sway, --background captures the window’s own pixels even when another window covers it.

Use --metadata FILE to write capture provenance as JSON. Desktop and region
captures require verified coordinates with this option. On scaled KWin,
--rect uses physical pixels without --metadata and logical coordinates with
it. On native GNOME, --metadata preserves native pixels, so the PNG can be
larger than the logical desktop or region.

Window metadata includes the window ID, capture mode, and occlusion note.
Window captures also report bounds on stderr. With --out -, only PNG bytes
go to stdout.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			selector, hasWindowSelector, err := parseScreenWindowSelector(cmd, grabWindowIDFlag, grabPIDFlag, grabMetadataFlag)
			if err != nil {
				return err
			}
			if grabBackgroundFlag && !hasWindowSelector {
				return fmt.Errorf("%w: --background requires a window selector", perfuncted.ErrInvalidArgument)
			}
			var r image.Rectangle
			if cmd.Flags().Changed("rect") {
				r, err = parseRect(grabRectFlag)
				if err != nil {
					return err
				}
			}
			inFlatpak := insideFlatpakSandbox()
			out := grabDestination(grabOutFlag, inFlatpak)
			if sameOutputPath(out, grabMetadataFlag) {
				return fmt.Errorf("%w: PNG output and metadata output must use different paths", perfuncted.ErrInvalidArgument)
			}
			if out == "-" {
				if outputErr := refuseBinaryTerminal(cmd.OutOrStdout()); outputErr != nil {
					return outputErr
				}
			}
			ctx := cmd.Context()
			metadataFile, err := stageCaptureMetadata(ctx, grabMetadataFlag)
			if err != nil {
				return err
			}
			if metadataFile != nil {
				defer os.Remove(metadataFile.Name())
				defer metadataFile.Close()
			}
			captureOpen := openPF
			if hasWindowSelector {
				captureOpen = windowOpen
			} else {
				ctx = contextutil.WithScreenGrabStartup(ctx, r)
			}
			pf, err := captureOpen(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			if hasWindowSelector {
				return writeWindowScreenshot(cmd, pf, selector, out, metadataFile, grabMetadataFlag, grabBackgroundFlag, inFlatpak)
			}
			if metadataFile != nil {
				return writeMappedScreenshot(cmd, pf, r, out, metadataFile, grabMetadataFlag, inFlatpak)
			}
			return writeRegionScreenshot(ctx, cmd, pf, r, out, inFlatpak)
		},
	}
	grab.Flags().StringVar(&grabRectFlag, "rect", "", "x0,y0,x1,y1 (default: entire desktop)")
	grab.Flags().Func("out", "PNG output `path` or '-' for stdout (Flatpak defaults to stdout when redirected; native defaults to /tmp/pf-grab.png)", screenshotPath(grab, &grabOutFlag))
	addActiveWindowFlag(grab.Flags(), nil)
	grab.Flags().StringVar(&grabWindowIDFlag, "id", "", "capture the visible screen rectangle of one stable window ID")
	grab.Flags().String("window", "", "capture one window by exact case-insensitive title")
	grab.Flags().String("window-contains", "", "capture one window by unique case-insensitive title substring")
	grab.Flags().Var((*decimalPIDValue)(&grabPIDFlag), "pid", "capture the visible screen rectangle of one unique window owned by this decimal process ID")
	grab.Flags().Func("metadata", "write capture provenance as JSON to a separate file `path`", screenshotPath(grab, &grabMetadataFlag))
	grab.Flags().BoolVar(&grabBackgroundFlag, "background", false, "capture target-only pixels without activating the window")

	return grab
}

func writeMappedScreenshot(cmd *cobra.Command, pf *perfuncted.Session, rect image.Rectangle, out string, metadataFile *os.File, metadata string, inFlatpak bool) error {
	ctx := cmd.Context()
	bundle := pf.Screen().WithContext(ctx)
	var regions []image.Rectangle
	if rect != (image.Rectangle{}) {
		regions = append(regions, rect)
	}
	frame, err := bundle.Capture(regions...) //nolint:contextcheck // The screen bundle already carries ctx.
	if err != nil {
		return err
	}
	mapping, ok := frame.Provenance()
	if !ok {
		return fmt.Errorf("screen: backend cannot attest screenshot provenance: %w", perfuncted.ErrUnsupported)
	}
	if out == "-" {
		err = writeScreenshotPNG(ctx, cmd.OutOrStdout(), frame.Image)
	} else {
		err = captureutil.WritePNG(ctx, out, frame.Image, nil)
	}
	if err != nil {
		return err
	}
	mapping.PixelBounds = image.Rectangle{Max: mapping.PixelBounds.Size()}
	if err := writeCaptureMetadata(ctx, mapping, metadataFile, metadata); err != nil || out == "-" {
		return err
	}
	return writeScreenshotFileResult(cmd, out, inFlatpak)
}

func writeScreenshotPNG(ctx context.Context, out io.Writer, img image.Image) error {
	out, closeOutput, err := cancellableOutput(ctx, out)
	if err != nil {
		return err
	}
	defer closeOutput()
	return captureutil.EncodePNG(ctx, out, img)
}

func writeRegionScreenshot(ctx context.Context, cmd *cobra.Command, pf *perfuncted.Session, rect image.Rectangle, out string, inFlatpak bool) error {
	if err := captureRegionPNG(ctx, pf, rect, out, cmd.OutOrStdout()); err != nil || out == "-" {
		return err
	}
	return writeScreenshotFileResult(cmd, out, inFlatpak)
}

func captureRegionPNG(ctx context.Context, pf *perfuncted.Session, rect image.Rectangle, out string, stdout io.Writer) error {
	if rect.Empty() {
		ctx = contextutil.WithScreenWholeDesktop(ctx)
	}
	bundle := pf.Screen().WithContext(ctx)
	if out != "-" {
		return bundle.CaptureRegion(rect, out) //nolint:contextcheck // The screen bundle already carries ctx.
	}
	if !rect.Empty() && swayScreenshotTarget(pf) {
		frame, err := bundle.Capture(rect) //nolint:contextcheck // The screen bundle already carries ctx.
		if err != nil {
			return err
		}
		return writeScreenshotPNG(ctx, stdout, frame.Image)
	}
	img, err := bundle.Grab(rect) //nolint:contextcheck // The screen bundle already carries ctx.
	if err != nil {
		return err
	}
	return writeScreenshotPNG(ctx, stdout, img)
}

func swayScreenshotTarget(pf *perfuncted.Session) bool {
	target := pf.Target()
	switch target.Kind() {
	case perfuncted.TargetHeadless, perfuncted.TargetNested:
		return true
	default:
		runtime := env.FromEnviron(target.Env())
		return runtime.Get("SWAYSOCK") != "" && runtime.Get("WAYLAND_DISPLAY") != ""
	}
}

func writeWindowScreenshot(cmd *cobra.Command, pf *perfuncted.Session, selector screenWindowSelector, out string, metadataFile *os.File, metadata string, background, inFlatpak bool) error {
	target, err := resolveScreenWindow(cmd.Context(), pf.Windows(), selector)
	if err != nil {
		return err
	}
	bundle := pf.Screen().WithContext(cmd.Context())
	capture, err := captureScreenshotWindow(bundle, target, out, background)
	if err != nil {
		return err
	}
	if out == "-" {
		if err := writeScreenshotPNG(cmd.Context(), cmd.OutOrStdout(), capture.Image); err != nil {
			return err
		}
	}
	if metadataFile != nil {
		if err := writeCaptureMetadata(cmd.Context(), windowPNGMetadata(capture), metadataFile, metadata); err != nil {
			return err
		}
	}
	if err := writeCLIOutput(cmd.ErrOrStderr(), "window=%s screen_rect=%d,%d,%d,%d mode=%s state=%s geometry=%s occlusion=%s\n",
		capture.WindowID, capture.ScreenRect.Min.X, capture.ScreenRect.Min.Y,
		capture.ScreenRect.Max.X, capture.ScreenRect.Max.Y, capture.Mode,
		capture.State, capture.GeometrySource, capture.Occlusion); err != nil {
		return err
	}
	if out == "-" {
		return nil
	}
	return writeScreenshotFileResult(cmd, out, inFlatpak)
}

func captureScreenshotWindow(bundle perfuncted.ScreenBundle, target *perfuncted.Window, out string, background bool) (screen.WindowCapture, error) {
	switch {
	case out == "-" && background:
		return bundle.CaptureWindowBackground(target)
	case out == "-":
		return bundle.CaptureWindow(target)
	case background:
		return bundle.CaptureWindowBackgroundTo(target, out)
	default:
		return bundle.CaptureWindowTo(target, out)
	}
}

func windowPNGMetadata(capture screen.WindowCapture) screen.WindowCapture {
	capture.PixelBounds = image.Rectangle{Max: capture.PixelBounds.Size()}
	if capture.RecordedProvenance != nil {
		provenance := *capture.RecordedProvenance
		provenance.PixelBounds = capture.PixelBounds
		capture.RecordedProvenance = &provenance
	}
	return capture
}

func writeScreenshotFileResult(cmd *cobra.Command, out string, inFlatpak bool) error {
	if inFlatpak {
		if err := writeCLIOutput(cmd.ErrOrStderr(), "Flatpak: %s may be sandbox-private unless its directory was explicitly shared; use --out - > screenshot.png for a host file.\n", out); err != nil {
			return err
		}
	}
	return writeCLIMessage(cmd.OutOrStdout(), out)
}

func pixelsCmd(openPF sessionOpener) *cobra.Command {
	var multiPointsFlag string
	var all, jsonOutput bool
	getMultiplePixels := &cobra.Command{
		Use:   "pixels",
		Short: "Read all screen pixels or selected points",
		Args:  cobra.NoArgs,
		Long: `Prints the colour of each requested point in order from a bounding capture.
On Sway, points on different outputs are sampled separately in logical
desktop coordinates. Use --json for machine parsing. With --all, write
packed 8-bit RGBA with premultiplied alpha to stdout. On Sway with multiple
outputs, use --points or capture a named output with pf screen latest.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			hasPoints := cmd.Flags().Changed("points")
			if all == hasPoints || (cmd.Flags().Changed("all") && hasPoints) {
				return fmt.Errorf("choose exactly one of --all and --points")
			}
			if all {
				if cmd.Flags().Changed("json") {
					return fmt.Errorf("--json applies only to --points")
				}
				return writeAllPixels(cmd, openPF)
			}
			return writePointSamples(cmd.Context(), openPF, cmd.OutOrStdout(), multiPointsFlag, jsonOutput)
		},
	}
	getMultiplePixels.Flags().StringVar(&multiPointsFlag, "points", "", "semicolon-separated x,y pairs")
	getMultiplePixels.Flags().BoolVar(&all, "all", false, "write raw RGBA for the entire screen")
	addJSONFlag(getMultiplePixels, &jsonOutput)
	return getMultiplePixels
}

func writePointSamples(ctx context.Context, openPF sessionOpener, out io.Writer, multiPointsFlag string, jsonOutput bool) error {
	points, err := parsePoints(multiPointsFlag)
	if err != nil {
		return err
	}
	if len(points) == 0 {
		return fmt.Errorf("--points must contain at least one x,y pair")
	}
	bounds, err := captureutil.PointsBounds(points)
	if err != nil {
		return err
	}
	ctx = contextutil.WithScreenGrabStartup(contextutil.WithScreenPointsStartup(ctx), bounds)
	pf, err := openPF(ctx)
	if err != nil {
		return err
	}
	defer pf.Close()                                                    //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	cols, err := pf.Screen().WithContext(ctx).GetMultiplePixels(points) //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return err
	}
	out, closeOutput, err := cancellableOutput(ctx, out)
	if err != nil {
		return err
	}
	defer closeOutput()
	type sample struct {
		X int   `json:"x"`
		Y int   `json:"y"`
		R uint8 `json:"r"`
		G uint8 `json:"g"`
		B uint8 `json:"b"`
		A uint8 `json:"a"`
	}
	samples := make([]sample, len(points))
	for i, p := range points {
		c := cols[i]
		samples[i] = sample{X: p.X, Y: p.Y, R: c.R, G: c.G, B: c.B, A: c.A}
	}
	if jsonOutput {
		return newCLIJSONEncoder(out).Encode(samples)
	}
	for _, sample := range samples {
		if err := writeCLIOutput(out, "%d,%d R=%d G=%d B=%d A=%d\n", sample.X, sample.Y, sample.R, sample.G, sample.B, sample.A); err != nil {
			return err
		}
	}
	return nil
}

func writeAllPixels(cmd *cobra.Command, openPF sessionOpener) error {
	if err := refuseBinaryTerminal(cmd.OutOrStdout()); err != nil {
		return err
	}
	ctx := contextutil.WithScreenGrabStartup(contextutil.WithScreenWholeDesktop(cmd.Context()), image.Rectangle{})
	pf, err := openPF(ctx)
	if err != nil {
		return err
	}
	defer pf.Close()
	img, err := pf.Screen().WithContext(ctx).Grab()
	if err != nil {
		return err
	}
	out, closeOutput, err := cancellableOutput(ctx, cmd.OutOrStdout())
	if err != nil {
		return err
	}
	defer closeOutput()
	return writePackedRGBAPixels(ctx, out, img)
}

func waitPredicateCmd(openPF sessionOpener) *cobra.Command {
	var waitFnRectFlag, waitFnPollFlag, waitFnTimeoutFlag string
	waitForFn := &cobra.Command{
		Use:   "predicate NAME",
		Short: "Wait until at least one pixel satisfies an explicit predicate",
		Args:  cobra.ExactArgs(1),
		Long: `non-transparent: at least one pixel has nonzero alpha.
non-zero: at least one pixel has a nonzero premultiplied RGBA component.
Neither predicate requires every pixel to match.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := parseRect(waitFnRectFlag)
			if err != nil {
				return err
			}
			pred, err := screenPredicate(args[0])
			if err != nil {
				return err
			}
			poll, err := parseDuration(waitFnPollFlag, 50*time.Millisecond)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(waitFnTimeoutFlag, 5*time.Second)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			ctx = contextutil.WithScreenGrabStartup(ctx, r)
			pf, err := openPF(ctx)
			if err != nil {
				return err
			}
			defer pf.Close()
			img, err := pf.Screen().WithContext(ctx).WithTimeout(timeout).WaitForFn(r, pred, poll)
			if err != nil {
				return err
			}
			return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "0x%08x\n", find.PixelHash(img, nil))
		},
	}
	waitForFn.Flags().StringVar(&waitFnRectFlag, "rect", "0,0,100,100", "x0,y0,x1,y1")
	waitForFn.Flags().StringVar(&waitFnPollFlag, "poll", "50ms", "poll interval")
	waitForFn.Flags().StringVar(&waitFnTimeoutFlag, "timeout", "5s", "timeout duration")
	return waitForFn
}

func waitSettleCmd(openPF, windowOpen sessionOpener, script *scriptRunner) *cobra.Command {
	var settleRectFlag, settleStableFlag, settlePollFlag, settleTimeoutFlag string
	var settleWindow monitorWindowFlags
	waitForSettle := &cobra.Command{
		Use:   "settle",
		Short: "Wait for a screen region to change and then settle",
		Args:  cobra.NoArgs,
		Long: `Capture the current region or window, wait for it to change, and then become
stable for the requested number of consecutive samples.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			selector, hasWindow, err := parseScreenWindowSelector(cmd, settleWindow.id, settleWindow.pid, "")
			if err != nil {
				return err
			}
			r, err := parseRect(settleRectFlag)
			if err != nil {
				return err
			}
			stable, err := strconv.Atoi(strings.TrimSpace(settleStableFlag))
			if err != nil {
				return fmt.Errorf("invalid --stable %q: %w", settleStableFlag, err)
			}
			if stable < 1 {
				return fmt.Errorf("--stable must be at least 1")
			}
			poll, err := parseDuration(settlePollFlag, 100*time.Millisecond)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(settleTimeoutFlag, 5*time.Second)
			if err != nil {
				return err
			}
			open := openPF
			if hasWindow {
				open = windowOpen
			}
			return runRegionWait(cmd.Context(), timeout, open, script, func(ctx context.Context, pf *perfuncted.Session) error {
				if hasWindow {
					return writeWindowHashFromSession(ctx, cmd.OutOrStdout(), pf, selector, func(ctx context.Context, source windowHashSource) (uint32, error) {
						before, grabErr := windowHash(ctx, source)
						if grabErr != nil {
							return 0, grabErr
						}
						return source.waitForStable(ctx, before, true, stable, poll)
					})
				}
				h, err := pf.Screen().WithContext(ctx).WithTimeout(timeout).WaitForSettle(r, nil, stable, poll) //nolint:contextcheck // WithContext binds the wait deadline.
				if err != nil {
					return err
				}
				return writeCLIOutputContext(ctx, cmd.OutOrStdout(), "0x%08x\n", h)
			})
		},
	}
	waitForSettle.Flags().StringVar(&settleRectFlag, "rect", "0,0,100,100", "x0,y0,x1,y1")
	waitForSettle.Flags().StringVar(&settleStableFlag, "stable", "3", "consecutive identical samples required")
	waitForSettle.Flags().StringVar(&settlePollFlag, "poll", "100ms", "poll interval")
	waitForSettle.Flags().StringVar(&settleTimeoutFlag, "timeout", "5s", "timeout duration")
	settleWindow.bind(waitForSettle)

	return waitForSettle
}

func writeResolution(out io.Writer, w, h int) error {
	var line [42]byte
	return writeCLIPair(out, line[:0], w, 'x', h)
}
