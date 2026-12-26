package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/clipboard"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/selfupdate"
)

var (
	version = ""
	commit  = "none"
	date    = "unknown"
	builtBy = "unknown"
)

func main() {
	args := os.Args[1:]
	if len(args) != 0 && args[0] == input.XTestHoldCommand {
		// A canceled caller can close the receipt pipe after the native
		// press. Let the helper observe EPIPE and compensate.
		signal.Ignore(syscall.SIGPIPE)
		if err := input.ServeXTestHold(args[1:], os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(args) == 1 && args[0] == clipboard.X11OwnerCommand {
		if err := clipboard.ServeX11ClipboardOwner(os.NewFile(3, "x11-owner")); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(args) >= 2 && args[0] == clipboard.WaylandOwnerCommand {
		serveWaylandClipboardOwner(args)
		return
	}
	// The version probe owns no session or operation to clean up on a signal.
	if len(args) == 1 && args[0] == "version" {
		os.Exit(run(context.Background(), args))
	}
	if exactClipboardGet(args) && os.Getenv("GOGC") == "" {
		// A one-shot clipboard read retains its bounded result until exit.
		// Give the transfer room to finish before scheduling collection.
		debug.SetGCPercent(800)
	}
	if serialProtocolCommand(args) && os.Getenv("GOMAXPROCS") == "" {
		// These one-shot commands issue their protocol requests serially.
		runtime.GOMAXPROCS(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// The first signal requests cleanup. Restore normal signal handling so a
	// stalled operation (for example a stdin read) can still be terminated.
	context.AfterFunc(ctx, stop)
	// run owns command cleanup. Process exit releases the signal handler
	// after it returns, without waiting for the signal dispatcher again.
	os.Exit(run(contextutil.WithProcessExit(ctx), args))
}

// serveWaylandClipboardOwner selects the internal authenticated owner mode.
func serveWaylandClipboardOwner(args []string) {
	ready := os.NewFile(3, "clipboard-owner-ready")
	var err error
	switch {
	case len(args) == 2:
		err = clipboard.ServeWaylandOwner(context.Background(), args[1], os.Stdin, ready)
	case len(args) == 3 && args[2] == "--prepare":
		err = clipboard.ServePreparedWaylandOwner(context.Background(), args[1], os.Stdin, ready)
	case len(args) == 3 && args[2] == "--verify":
		err = clipboard.ServeVerifiedWaylandOwner(context.Background(), args[1], ready)
	case len(args) == 3 && args[2] == "--reuse":
		err = clipboard.ServeReusableWaylandOwner(context.Background(), args[1], ready)
	case len(args) == 3 && args[2] == "--reuse-verified":
		err = clipboard.ServeVerifiedReusableWaylandOwner(context.Background(), args[1], ready)
	default:
		os.Exit(1)
	}
	if err != nil {
		os.Exit(1)
	}
}

// Clipboard-writing commands can serve a Wayland selection through the CLI.
func withCLIClipboardOwner(ctx context.Context) context.Context {
	if contextutil.ProcessExit(ctx) {
		// The child still has our executable until exec. Let Linux resolve it
		// directly, even if the installed file is replaced during publication.
		return contextutil.WithClipboardOwnerExecutable(ctx, "/proc/self/exe")
	}
	return ctx
}

//nolint:gocyclo // Declarative exact-command dispatch predicates are independent routes, not nested protocol state.
func serialProtocolCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "input":
		return exactInputStateKind(args) != "" && plainX11Environment()
	case "type", "key":
		return exactKeyboardCommand(args)
	case "drag":
		_, exact := exactX11Drag(args)
		return exact
	case "move", "click", "cursor":
		_, _, pointerAction := exactPointerAction(args)
		_, _, x11Click := exactX11PointerClick(args)
		return pointerAction || x11Click || plainX11PointerQuery(args)
	case "scroll":
		_, exact := exactX11Scroll(args)
		return exact
	case "a11y":
		return exactAccessibilityApps(args)
	case "output":
		_, exact := exactOutputListFormat(args)
		return exact
	case "screen":
		_, hash := exactScreenHash(args)
		_, _, points := exactScreenPoints(args)
		return exactScreenResolution(args) || (hash || points && os.Getenv("PF_SCREEN_BACKEND") == "") && plainX11Environment()
	case "wait":
		return plainX11VisualWait(args)
	case "screenshot":
		return plainX11PNGGrab(args)
	case "window":
		return serialWindowCommand(args)
	case "desktop":
		return exactDesktopListFormat(args) != "" || exactDesktopSwitch(args)
	case "clipboard":
		return exactClipboardGet(args)
	case "find":
		_, _, _, color := directX11FindColor(args)
		return color
	case "run":
		return exactX11InputOnlyScript(args)
	case "session":
		return plainShortNamedSessionCommand(args)
	case "workflow":
		return plainWorkflowStatus(args)
	default:
		return false
	}
}

func serialWindowCommand(args []string) bool {
	_, _, move := exactWindowMove(args)
	_, _, resize := exactWindowResize(args)
	_, list := exactWindowListFormat(args)
	return move || resize || list || exactWindowFind(args) || exactActiveWindowTitle(args) || exactNativeWindowGeometry(args) ||
		exactKWinActiveWindowInfo(args) || exactNativeActivateID(args) || exactNativeCloseID(args)
}

func plainX11PointerQuery(args []string) bool {
	return len(args) == 1 && args[0] == "cursor" && plainX11Environment()
}

func plainWorkflowStatus(args []string) bool {
	return len(args) >= 3 && args[0] == "workflow" && args[1] == "status" && !strings.HasPrefix(args[2], "-")
}

func plainShortNamedSessionCommand(args []string) bool {
	if !plainNamedSessionOperation(args) {
		return false
	}
	if args[1] != "stop" {
		return true
	}
	_, exact := exactNamedSessionMode(args)
	return exact
}

func plainNamedSessionOperation(args []string) bool {
	if len(args) < 3 || args[0] != "session" || strings.HasPrefix(args[2], "-") {
		return false
	}
	switch args[1] {
	case "inspect", "attach", "recover", "stop":
		return true
	default:
		return false
	}
}

func exactNamedSessionMode(args []string) (outputMode, bool) {
	if !plainNamedSessionOperation(args) || args[2] == "help" {
		return outputModePlain, false
	}
	switch len(args) {
	case 3:
		return outputModePlain, true
	case 4:
		return outputModeJSON, args[3] == "--json"
	default:
		return outputModePlain, false
	}
}

func exactKeyboardCommand(args []string) bool {
	return len(args) == 2 && (args[0] == "type" || args[0] == "key") &&
		!strings.HasPrefix(args[1], "-") &&
		(os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("WAYLAND_SOCKET") != "")
}

func plainX11Environment() bool {
	return os.Getenv("DISPLAY") != "" && os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("WAYLAND_SOCKET") == ""
}

func exactX11InputOnlyScript(args []string) bool {
	return len(args) == 3 && args[0] == "run" && args[1] == "--input-only" &&
		args[2] != "" && !strings.HasPrefix(args[2], "-") && plainX11Environment()
}

func plainX11VisualWait(args []string) bool {
	return len(args) >= 2 &&
		args[0] == "wait" && (args[1] == "change" || args[1] == "settle") &&
		plainX11Environment()
}

func plainX11PNGGrab(args []string) bool {
	if !plainX11Environment() || len(args) == 0 || args[0] != "screenshot" {
		return false
	}
	return len(args) == 3 && args[1] == "--out" && args[2] == "-" ||
		len(args) == 5 && args[1] == "--rect" && args[3] == "--out" && args[4] == "-"
}

func exactPointerAction(args []string) (int, int, bool) {
	if len(args) != 5 {
		return 0, 0, false
	}
	if args[0] == "move" {
		if !plainX11Environment() && !swayWaylandEnvironment() {
			return 0, 0, false
		}
	} else if args[0] != "click" || !swayWaylandEnvironment() {
		return 0, 0, false
	}
	return pointerActionCoordinates(args)
}

func exactX11PointerClick(args []string) (int, int, bool) {
	if len(args) != 5 || args[0] != "click" || !plainX11Environment() || os.Getenv("PF_FORCE_INPUT") == "uinput" {
		return 0, 0, false
	}
	return pointerActionCoordinates(args)
}

func pointerActionCoordinates(args []string) (int, int, bool) {
	xFlag, xArg, yFlag, yArg := args[1], args[2], args[3], args[4]
	if xFlag == "--y" {
		xFlag, xArg, yFlag, yArg = yFlag, yArg, xFlag, xArg
	}
	if xFlag != "--x" || yFlag != "--y" {
		return 0, 0, false
	}
	x, xErr := strconv.Atoi(xArg)
	y, yErr := strconv.Atoi(yArg)
	return x, y, xErr == nil && yErr == nil
}

func exactX11Scroll(args []string) (int, bool) {
	if (len(args) != 2 && len(args) != 4) || args[0] != "scroll" || scrollOperation(args[1]).scoped == nil || !plainX11Environment() {
		return 0, false
	}
	if len(args) == 2 {
		return 3, true
	}
	count, err := strconv.ParseInt(args[3], 0, strconv.IntSize)
	return int(count), args[2] == "--clicks" && err == nil
}

func swayWaylandEnvironment() bool {
	return os.Getenv("SWAYSOCK") != "" && (os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("WAYLAND_SOCKET") != "")
}

func exactX11FindColor(args []string) (rect, target string, exact bool) {
	if len(args) != 5 || args[0] != "find" || args[1] != "color" || !plainX11Environment() {
		return "", "", false
	}
	if args[2] == "--rect" && !strings.HasPrefix(args[3], "-") && !strings.HasPrefix(args[4], "-") {
		return args[3], args[4], true
	}
	if !strings.HasPrefix(args[2], "-") && args[3] == "--rect" && !strings.HasPrefix(args[4], "-") {
		return args[4], args[2], true
	}
	return "", "", false
}

func directX11FindColor(args []string) (rect, target string, tolerance int, ok bool) {
	if len(args) == 7 && args[5] == "--tolerance" {
		value, err := strconv.ParseInt(args[6], 0, strconv.IntSize)
		if err != nil {
			return "", "", 0, false
		}
		tolerance = int(value)
		args = args[:5]
	}
	rect, target, ok = exactX11FindColor(args)
	return rect, target, tolerance, ok
}

func run(ctx context.Context, args []string) int {
	if handled, err := runExactHostCommand(ctx, args); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	code := runWithFactory(ctx, args, defaultOpenPFFactory)
	if enabled, repeat := updateNoticeCommand(args); code == 0 && enabled {
		selfupdate.Notify(contextutil.Default(ctx), reportedVersion(), builtBy, repeat)
	}
	return code
}

func updateNoticeCommand(args []string) (enabled, repeat bool) {
	if len(args) != 1 {
		return len(args) == 0, false
	}
	switch args[0] {
	case "--help", "-h":
		return true, false
	case "info", "version":
		return true, true
	}
	return false, false
}

func runExactHostCommand(ctx context.Context, args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "session":
		return runExactHostSession(ctx, args)
	case "desktop":
		return runExactHostDesktop(ctx, args)
	case "window":
		return runExactHostWindow(ctx, args)
	case "drag", "scroll":
		return runHostGesture(ctx, os.Stdout, args)
	case "cursor", "click":
		return runExactHostInput(ctx, args)
	case "clipboard":
		return runExactHostClipboard(ctx, args)
	case "screen":
		return runExactHostScreen(ctx, args)
	case "output":
		return runExactHostOutput(ctx, args)
	}
	return false, nil
}

func runExactHostSession(ctx context.Context, args []string) (bool, error) {
	if mode, exact := exactNamedSessionMode(args); exact {
		return true, runHostNamedSession(ctx, os.Stdout, mode, args[1], args[2])
	}

	return false, nil
}

func runExactHostDesktop(ctx context.Context, args []string) (bool, error) {
	if os.Getenv("WAYLAND_DISPLAY") != "" && strings.EqualFold(os.Getenv("XDG_CURRENT_DESKTOP"), "KDE") {
		format := exactDesktopListFormat(args)
		if format != "" || exactDesktopSwitch(args) {
			cfg := cliEnvironmentConfig()
			if !cfg.traceActions && cfg.traceDelay == 0 {
				var id string
				if format == "" {
					id = args[2]
				}
				return runHostKWinDesktop(ctx, os.Stdout, format, id)
			}
		}
	}

	return false, nil
}

func runExactHostWindow(ctx context.Context, args []string) (bool, error) {
	if a, b, ok := exactHostX11Geometry(args); ok {
		return runHostX11Geometry(ctx, os.Stdout, args[1], args[3], a, b)
	}
	if (exactNativeWindowGeometry(args) || len(args) == 4 && exactNativeCloseID(args)) && exactKWinWindowID(args[3]) {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			return runHostKWinWindow(ctx, os.Stdout, args[1], args[3], len(args) == 5)
		}
	}
	if exactActiveWindowTitle(args) {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			return true, writeHostActiveWindowTitle(ctx, os.Stdout)
		}
	}

	return false, nil
}

func runExactHostInput(ctx context.Context, args []string) (bool, error) {
	if x, y, exact := exactX11PointerClick(args); exact {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			return runHostPointerAction(ctx, os.Stdout, x, y, true, true)
		}
	}
	if plainX11PointerQuery(args) {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			openWithWindows := openRequired(defaultOpenPFFactory, cfg, perfuncted.CapabilityInput, perfuncted.CapabilityWindows)
			return true, locateHostPointer(ctx, openWithWindows, os.Stdout)
		}
	}

	return false, nil
}

func runExactHostClipboard(ctx context.Context, args []string) (bool, error) {
	if exactWaylandClipboardSet(args) {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			if handled, err := setHostWaylandClipboard(ctx, args[len(args)-1]); handled {
				return true, err
			}
		}
	}
	if exactClipboardSet(args) && plainX11Environment() {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			return true, setHostX11Clipboard(ctx, args[len(args)-1])
		}
	}
	if exactClipboardGet(args) {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			return true, writeHostClipboardSelection(ctx, os.Stdout, primarySelectionCommand(args))
		}
	}

	return false, nil
}

func runExactHostScreen(ctx context.Context, args []string) (bool, error) {
	if !plainX11Environment() || os.Getenv("PF_SCREEN_BACKEND") != "" {
		return false, nil
	}
	cfg := cliEnvironmentConfig()
	if cfg.traceActions || cfg.traceDelay != 0 {
		return false, nil
	}
	if exactScreenResolution(args) {
		return true, writeX11ScreenResolution(ctx, os.Stdout, os.Getenv("DISPLAY"))
	}
	if rect, exact := exactScreenHash(args); exact {
		return true, writeX11ScreenHash(ctx, os.Stdout, os.Getenv("DISPLAY"), rect)
	}
	if points, asJSON, exact := exactScreenPoints(args); exact {
		open := openRequired(defaultOpenPFFactory, cfg, perfuncted.CapabilityScreen)
		return true, writePointSamples(ctx, open, os.Stdout, points, asJSON)
	}
	return false, nil
}

func runExactHostOutput(ctx context.Context, args []string) (bool, error) {
	if format, exact := exactOutputListFormat(args); exact {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			return true, listHostOutputs(ctx, os.Stdout, format)
		}
	}
	return false, nil
}

func runWithFactory(
	ctx context.Context,
	args []string,
	openPFFactory cliOpenFactory,
) int {
	if len(args) == 1 && args[0] == "version" {
		if err := writeVersion(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	ctx = contextutil.Default(ctx)
	if exactAccessibilityApps(args) {
		cfg := cliEnvironmentConfig()
		cfg.inputBackend = "auto"
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityAccessibility)
		return reportDirectCommandError(listAccessibleApplications(ctx, open, os.Stdout, len(args) == 3))
	}
	if handled, code := runDirectInputCommands(ctx, args, openPFFactory); handled {
		return code
	}
	if handled, code := runDirectWindowCommands(ctx, args, openPFFactory); handled {
		return code
	}
	if handled, code := runDirectClipboardCommands(ctx, args, openPFFactory); handled {
		return code
	}
	if handled, code := runDirectDisplayCommands(ctx, args, openPFFactory); handled {
		return code
	}
	if handled, code := runDirectDesktopCommands(ctx, args, openPFFactory); handled {
		return code
	}
	if handled, code := runDirectActiveWindowCommands(ctx, args, openPFFactory); handled {
		return code
	}
	if handled, code := runDirectScriptCommands(ctx, args, openPFFactory); handled {
		return code
	}
	group := fallbackCommandGroup(args)
	cmd := newRootCmdForGroup(openPFFactory, group) //nolint:contextcheck // cobra command doesn't accept context at construction time
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(diagnosticWriter{cmd.ErrOrStderr()}, err)
		return 1
	}
	return 0
}

func exactAccessibilityApps(args []string) bool {
	return (len(args) == 2 || len(args) == 3 && args[2] == "--json") &&
		args[0] == "a11y" && args[1] == "apps"
}

func fallbackCommandGroup(args []string) string {
	group := exactCommandGroup(args)
	if group == "a11y" && len(args) > 1 && args[1] == "find" {
		return "a11y find"
	}
	if group == "window" && len(args) > 1 {
		if windowStateActionFor(args[1]).apply != nil || args[1] == "active" || args[1] == "activate" {
			group = "window " + args[1]
		}
	}
	return group
}

func reportDirectCommandError(err error) int {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runDirectInputCommands(ctx context.Context, args []string, openPFFactory cliOpenFactory) (bool, int) {
	if drag, exact := exactX11Drag(args); exact {
		cfg := cliEnvironmentConfig()
		cfg.pointerInput = true
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
		return true, reportDirectCommandError(drag.run(ctx, open, os.Stdout, cfg))
	}
	if clicks, exact := exactX11Scroll(args); exact {
		cfg := cliEnvironmentConfig()
		cfg.pointerInput = true
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
		return true, reportDirectCommandError(scrollPointer(ctx, open, os.Stdout, cfg, args[1], clicks))
	}
	if kind := exactInputStateKind(args); kind != "" {
		cfg := cliEnvironmentConfig()
		cfg.inputBackend = "auto"
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInputObservation)
		return true, reportDirectCommandError(writeInputState(ctx, open, os.Stdout, kind, args[3]))
	}
	if plainX11PointerQuery(args) {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
		openWithWindows := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput, perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(locatePointer(ctx, open, openWithWindows, os.Stdout))
	}
	if x, y, direct := exactPointerAction(args); direct {
		cfg := cliEnvironmentConfig()
		onX11 := plainX11Environment()
		click := args[0] == "click"
		if !cfg.traceActions && cfg.traceDelay == 0 {
			if handled, err := runHostPointerAction(ctx, os.Stdout, x, y, onX11, click); handled {
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					return true, 1
				}
				return true, 0
			}
		}
		if !click {
			cfg.pointerInput = true
			open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
			startup := ctx
			if onX11 {
				startup = contextutil.WithPointerMoveStartup(ctx)
			}
			return true, reportDirectCommandError(movePointerDirect(startup, open, os.Stdout, cfg, x, y))
		}
	}
	return false, 0
}

func geometryChangeLookup(ctx context.Context, id string, cfg *cliConfig, resize bool) context.Context {
	if exactSwayWindowID(id) {
		return windowIDDiscovery(ctx, id)
	}
	if exactKWinWindowID(id) {
		return contextutil.WithKWinMutationIdentity(ctx)
	}
	if !cfg.traceActions && cfg.traceDelay == 0 && !cfg.sync && !cfg.nested {
		return contextutil.WithX11GeometryChange(ctx)
	}
	if resize {
		return contextutil.WithX11GeometryLookup(ctx)
	}
	return contextutil.WithX11ActivationLookup(ctx)
}

func runDirectWindowCommands(ctx context.Context, args []string, openPFFactory cliOpenFactory) (bool, int) {
	if x, y, exact := exactWindowMove(args); exact {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityWindows)
		lookup := geometryChangeLookup(ctx, args[3], cfg, false)
		return true, reportDirectCommandError(moveSelectedWindow(lookup, os.Stdout, args[3], resolveUniqueWindowID, open, cfg, x, y, false, false))
	}
	if width, height, exact := exactWindowResize(args); exact {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityWindows)
		lookup := geometryChangeLookup(ctx, args[3], cfg, true)
		return true, reportDirectCommandError(resizeSelectedWindow(lookup, os.Stdout, args[3], resolveUniqueWindowID, open, cfg, width, height))
	}
	if format, direct := exactWindowListFormat(args); direct {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(writeWindowInventory(ctx, open, os.Stdout, format, false))
	}
	if exactWindowFind(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(findAndWriteWindows(ctx, open, os.Stdout, args[2:3], false, len(args) == 4))
	}
	if exactNativeWindowGeometry(args) {
		mode := outputModePlain
		if len(args) == 5 {
			mode = outputModeJSON
		}
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(writeWindowGeometry(ctx, open, os.Stdout, "", args[3], mode, nil))
	}
	if exactNativeActivateID(args) {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityWindows)
		if plainX11Environment() && canonicalX11WindowID(args[3]) && !cfg.traceActions && cfg.traceDelay == 0 && !cfg.sync && !cfg.nested {
			ctx = contextutil.WithX11ActivationStartup(ctx)
		}
		return true, reportDirectCommandError(activateSelectedWindow(ctx, os.Stdout, args[3], open, cfg, findWindowByStableID,
			"", true, true, defaultActivationVerifyTimeout, defaultActivationVerifyPoll))
	}
	if exactNativeCloseID(args) {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(closeWindowByID(ctx, os.Stdout, args[3], open, cfg,
			len(args) == 5, defaultCloseVerifyTimeout, defaultCloseVerifyPoll))
	}
	return false, 0
}

func runDirectClipboardCommands(ctx context.Context, args []string, openPFFactory cliOpenFactory) (bool, int) {
	if exactClipboardGet(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityClipboard)
		return true, reportDirectCommandError(writeClipboardSelection(ctx, open, os.Stdout, primarySelectionCommand(args)))
	}
	if exactWaylandClipboardSet(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityClipboard)
		return true, reportDirectCommandError(setClipboardSelection(ctx, open, args[len(args)-1]))
	}
	return false, 0
}

func runDirectDisplayCommands(ctx context.Context, args []string, openPFFactory cliOpenFactory) (bool, int) {
	if format, direct := exactOutputListFormat(args); direct {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityOutputs)
		return true, reportDirectCommandError(listOutputs(ctx, open, os.Stdout, format))
	}
	if exactScreenResolution(args) {
		open := openRequiredOptional(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityOutputs, perfuncted.CapabilityScreen)
		return true, reportDirectCommandError(writeScreenResolution(ctx, open, os.Stdout))
	}
	return false, 0
}

func runDirectDesktopCommands(ctx context.Context, args []string, openPFFactory cliOpenFactory) (bool, int) {
	if format := exactDesktopListFormat(args); format != "" {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(writeDesktopInventory(ctx, open, os.Stdout, format))
	}
	if exactDesktopSwitch(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(switchVirtualDesktop(ctx, open, os.Stdout, args[2], true))
	}
	if rect, target, tolerance, exact := directX11FindColor(args); exact {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityScreen)
		return true, reportDirectCommandError(writeFindColor(ctx, open, os.Stdout, rect, target, tolerance))
	}
	return false, 0
}

func runDirectScriptCommands(ctx context.Context, args []string, openPFFactory cliOpenFactory) (bool, int) {
	inputOnlyScript := exactX11InputOnlyScript(args)
	if inputOnlyScript || len(args) == 2 && args[0] == "run" && args[1] != "" &&
		!strings.HasPrefix(args[1], "-") && (plainX11Environment() || os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("WAYLAND_SOCKET") != "") {
		cfg := cliEnvironmentConfig()
		cfg.inputBackend = "auto"
		cfg.directPointerScript = !cfg.traceActions && cfg.traceDelay == 0
		scoped := scriptOpeners{
			input:  openRequired(openPFFactory, cfg, perfuncted.CapabilityInput),
			window: openOptional(openPFFactory, cfg, perfuncted.CapabilityWindows),
			output: openOptional(openPFFactory, cfg, perfuncted.CapabilityOutputs),
			paste:  openOptional(openPFFactory, cfg, perfuncted.CapabilityInput, perfuncted.CapabilityClipboard),
		}
		return true, reportDirectCommandError(runScript(ctx, args[len(args)-1], os.Stdin, os.Stdout, openAllOptional(openPFFactory, cfg), cfg, "", inputOnlyScript, scoped))
	}
	if exactKeyboardCommand(args) {
		cfg := cliEnvironmentConfig()
		text, err := readKeyboardText(ctx, nil, args[len(args)-1:], false)
		if err == nil {
			open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
			keys := args[0] == "key"
			err = runUntargetedKeyboardText(ctx, open, inputCommandSync(cfg), text, keys)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return true, 1
		}
		return true, 0
	}
	return false, 0
}

func runDirectActiveWindowCommands(ctx context.Context, args []string, openPFFactory cliOpenFactory) (bool, int) {
	if exactKWinActiveWindowInfo(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(writeActiveWindowInfo(ctx, open, os.Stdout))
	}
	if exactActiveWindowTitle(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(writeActiveWindowTitle(ctx, open, os.Stdout))
	}
	return false, 0
}

func exactInputStateKind(args []string) string {
	if len(args) != 4 || args[0] != "input" || args[1] != "state" || strings.HasPrefix(args[3], "-") {
		return ""
	}
	switch args[2] {
	case "--key", "--lock", "--button":
		return args[2][2:]
	default:
		return ""
	}
}

func exactOutputListFormat(args []string) (string, bool) {
	return exactListFormat(args, "output")
}

func exactScreenResolution(args []string) bool {
	return len(args) == 2 && args[0] == "screen" && args[1] == "resolution"
}

func exactScreenPoints(args []string) (points string, asJSON, exact bool) {
	if len(args) < 4 || len(args) > 5 || args[0] != "screen" || args[1] != "pixels" {
		return "", false, false
	}
	switch {
	case len(args) == 4 && args[2] == "--points":
		points = args[3]
	case len(args) == 5 && args[2] == "--json" && args[3] == "--points":
		points, asJSON = args[4], true
	case len(args) == 5 && args[2] == "--points" && args[4] == "--json":
		points, asJSON = args[3], true
	default:
		return "", false, false
	}
	return points, asJSON, points != "" && !strings.HasPrefix(points, "-")
}

func exactScreenHash(args []string) (string, bool) {
	if len(args) < 2 || args[0] != "screen" || args[1] != "hash" {
		return "", false
	}
	if len(args) == 4 && args[2] == "--rect" && !strings.HasPrefix(args[3], "-") && args[3] != "" {
		return args[3], true
	}
	return "", len(args) == 2
}

func exactWindowListFormat(args []string) (string, bool) {
	format, exact := exactListFormat(args, "window")
	return format, exact && (plainX11Environment() || os.Getenv("WAYLAND_DISPLAY") != "" &&
		(os.Getenv("SWAYSOCK") != "" || strings.EqualFold(os.Getenv("XDG_CURRENT_DESKTOP"), "KDE")))
}

func exactWindowFind(args []string) bool {
	return (len(args) == 3 || len(args) == 4 && args[3] == "--json") &&
		args[0] == "window" && args[1] == "find" && !strings.HasPrefix(args[2], "-")
}

func exactListFormat(args []string, group string) (string, bool) {
	if len(args) < 2 || args[0] != group || args[1] != "list" {
		return "", false
	}
	switch {
	case len(args) == 2:
		return "plain", true
	case len(args) == 3 && args[2] == "--json":
		return "json", true
	default:
		return "", false
	}
}

func exactDesktopListFormat(args []string) string {
	format, _ := exactListFormat(args, "desktop")
	return format
}

func exactDesktopSwitch(args []string) bool {
	return len(args) == 3 && args[0] == "desktop" && args[1] == "switch" && !strings.HasPrefix(args[2], "-")
}

func exactActiveWindowTitle(args []string) bool {
	return len(args) == 2 && args[0] == "window" && args[1] == "active"
}

func exactKWinActiveWindowInfo(args []string) bool {
	return len(args) == 3 && args[0] == "window" && args[1] == "active" && args[2] == "--json" &&
		os.Getenv("WAYLAND_DISPLAY") != "" && strings.EqualFold(os.Getenv("XDG_CURRENT_DESKTOP"), "KDE")
}

func exactClipboardGet(args []string) bool {
	return len(args) == 2 && args[0] == "clipboard" && (args[1] == "get" || args[1] == "selection")
}

func primarySelectionCommand(args []string) bool {
	return len(args) == 2 && args[0] == "clipboard" && args[1] == "selection"
}

func exactWaylandClipboardSet(args []string) bool {
	return os.Getenv("WAYLAND_DISPLAY") != "" && exactClipboardSet(args)
}

func exactClipboardSet(args []string) bool {
	if len(args) < 3 || args[0] != "clipboard" || args[1] != "set" {
		return false
	}
	return len(args) == 3 && !strings.HasPrefix(args[2], "-") || len(args) == 4 && args[2] == "--"
}

func exactNativeActivateID(args []string) bool {
	return len(args) == 4 && exactNativeWindowID(args, "activate")
}

func exactNativeCloseID(args []string) bool {
	return (len(args) == 4 || len(args) == 5 && args[4] == "--verify") &&
		exactNativeWindowID(args, "close")
}

// Callers check the exact argument count before checking the ID and session hint.
func exactNativeWindowID(args []string, operation string) bool {
	if args[0] != "window" || args[1] != operation || args[2] != "--id" {
		return false
	}
	idText := args[3]
	if exactKWinWindowID(idText) {
		return true
	}
	if !plainX11Environment() && (os.Getenv("SWAYSOCK") == "" || os.Getenv("WAYLAND_DISPLAY") == "") {
		return false
	}
	id, err := strconv.ParseUint(idText, 10, 63)
	return err == nil && id > 0
}

func exactKWinWindowID(id string) bool {
	return len(id) == 38 && id[0] == '{' && id[37] == '}' &&
		os.Getenv("WAYLAND_DISPLAY") != "" && strings.EqualFold(os.Getenv("XDG_CURRENT_DESKTOP"), "KDE")
}

func exactNativeWindowGeometry(args []string) bool {
	if (len(args) != 4 && (len(args) != 5 || args[4] != "--json")) ||
		args[0] != "window" || args[1] != "geometry" || args[2] != "--id" {
		return false
	}
	id := args[3]
	if exactKWinWindowID(id) {
		return true
	}
	return plainX11Environment() && canonicalX11WindowID(id) || exactSwayWindowID(id)
}

func exactSwayWindowID(id string) bool {
	if os.Getenv("SWAYSOCK") == "" || os.Getenv("WAYLAND_DISPLAY") == "" || os.Getenv("WAYLAND_SOCKET") != "" {
		return false
	}
	return canonicalSwayWindowID(id)
}

func canonicalSwayWindowID(id string) bool {
	native, err := strconv.ParseInt(id, 10, 64)
	return err == nil && native > 0 && id == strconv.FormatInt(native, 10)
}

func canonicalX11WindowID(id string) bool {
	xid, err := strconv.ParseUint(id, 10, 32)
	return err == nil && xid > 0 && id == strconv.FormatUint(xid, 10)
}

// exactCommandGroup specializes group-first invocations and exact "help <group>".
// Keep the complete tree for root flags, nested help topics, completion, docs, and unknown
// groups so Cobra's discovery and error semantics are unchanged.
func exactCommandGroup(args []string) string {
	if len(args) == 0 {
		return ""
	}
	for _, arg := range args[1:] {
		if arg == "help" {
			return ""
		}
	}
	group := args[0]
	if group == "help" && len(args) == 2 {
		group = args[1]
	}
	if isInputCommandGroup(group) {
		return group
	}
	switch group {
	case "screen", "screenshot", "wait", "window", "desktop", "output", "find", "clipboard", "a11y", "session", "workflow", "run", "launch", "info", "type", "paste":
		return group
	default:
		return ""
	}
}

func exactWindowMove(args []string) (int, int, bool) {
	return exactWindowCoordinates(args, "move", "--x", "--y")
}

func exactWindowResize(args []string) (int, int, bool) {
	width, height, exact := exactWindowCoordinates(args, "resize", "--w", "--h")
	return width, height, exact && width > 0 && height > 0
}

func exactWindowCoordinates(args []string, operation, first, second string) (int, int, bool) {
	if len(args) != 8 || args[0] != "window" || args[1] != operation || args[2] != "--id" ||
		args[4] != first || args[6] != second {
		return 0, 0, false
	}
	id := args[3]
	if !exactKWinWindowID(id) && !exactSwayWindowID(id) && (!plainX11Environment() || !canonicalX11WindowID(id)) {
		return 0, 0, false
	}
	var x, y decimalGeometryValue
	if x.Set(args[5]) != nil || y.Set(args[7]) != nil {
		return 0, 0, false
	}
	return int(x), int(y), true
}
