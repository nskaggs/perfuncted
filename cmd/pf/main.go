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
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

var (
	version = ""
	commit  = "none"
	date    = "unknown"
	builtBy = "unknown"
)

// processExitContextKey marks commands whose caller exits after cleanup.
type processExitContextKey struct{}

func main() {
	args := os.Args[1:]
	if len(args) == 2 && args[0] == clipboard.WaylandOwnerCommand {
		ready := os.NewFile(3, "clipboard-owner-ready")
		if err := clipboard.ServeWaylandOwner(context.Background(), args[1], os.Stdin, ready); err != nil {
			os.Exit(1)
		}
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
	if clipboardOwnerCommand(args) {
		if path, err := os.Executable(); err == nil {
			ctx = contextutil.WithClipboardOwnerExecutable(ctx, path)
		}
	}
	// The first signal requests cleanup. Restore normal signal handling so a
	// stalled operation (for example a stdin read) can still be terminated.
	context.AfterFunc(ctx, stop)
	// run owns command cleanup. Process exit releases the signal handler
	// after it returns, without waiting for the signal dispatcher again.
	os.Exit(run(context.WithValue(ctx, processExitContextKey{}, true), args))
}

// The explicit clipboard-writing commands (including scripts) can serve
// native Wayland selection ownership through this executable.
func clipboardOwnerCommand(args []string) bool {
	return len(args) >= 2 && (args[0] == "clipboard" && args[1] == "set" ||
		args[0] == "input" && args[1] == "paste" || args[0] == "run")
}

//nolint:gocyclo // Declarative exact-command dispatch predicates are independent routes, not nested protocol state.
func serialProtocolCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "input":
		_, _, pointerAction := exactPointerAction(args)
		return pointerAction || plainX11PointerQuery(args) || exactWaylandKeyboardCommand(args)
	case "output":
		_, exact := exactOutputListFormat(args)
		return exact
	case "screen":
		return exactScreenResolution(args) || plainX11VisualWait(args) || plainX11PNGGrab(args)
	case "window":
		return serialWindowCommand(args)
	case "desktop":
		return exactDesktopListFormat(args) != "" || exactDesktopSwitch(args)
	case "clipboard", "selected-text":
		return exactClipboardGet(args)
	case "find":
		_, _, color := exactX11FindColor(args)
		return color || plainX11VisualWait(args)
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
	_, list := exactWaylandWindowListFormat(args)
	return list || exactActiveWindowTitle(args) || exactNativeWindowGeometry(args) ||
		exactKWinActiveWindowInfo(args) || exactNativeActivateID(args) || exactNativeCloseID(args)
}

func plainX11PointerQuery(args []string) bool {
	return len(args) == 2 && args[0] == "input" && args[1] == "location" && plainX11Environment()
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
		return outputModeJSON, args[3] == "--output=json"
	case 5:
		return outputModeJSON, args[3] == "--output" && args[4] == "json"
	default:
		return outputModePlain, false
	}
}

func exactWaylandKeyboardCommand(args []string) bool {
	if len(args) < 3 || args[0] != "input" ||
		(os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("WAYLAND_SOCKET") == "") {
		return false
	}
	if len(args) == 3 && (args[1] == "sendkeys" || args[1] == "type") {
		return !strings.HasPrefix(args[2], "-")
	}
	return len(args) == 4 && args[1] == "type" &&
		args[2] == "--preserve-clipboard" && !strings.HasPrefix(args[3], "-")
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
		(args[0] == "find" && args[1] == "wait-for-change" ||
			args[0] == "screen" && args[1] == "wait-for-settle") &&
		plainX11Environment()
}

func plainX11PNGGrab(args []string) bool {
	if !plainX11Environment() || (len(args) != 4 && len(args) != 6) || args[0] != "screen" {
		return false
	}
	switch args[1] {
	case "grab":
		return len(args) == 4 && args[2] == "--out" && args[3] == "-"
	case "grab-region":
		return len(args) == 6 && args[2] == "--rect" && args[4] == "--out" && args[5] == "-"
	default:
		return false
	}
}

func exactPointerAction(args []string) (int, int, bool) {
	if len(args) != 6 || args[0] != "input" {
		return 0, 0, false
	}
	if args[1] == "move" {
		if !plainX11Environment() && !swayWaylandEnvironment() {
			return 0, 0, false
		}
	} else if args[1] != "click" || !swayWaylandEnvironment() {
		return 0, 0, false
	}
	xFlag, xArg, yFlag, yArg := args[2], args[3], args[4], args[5]
	if xFlag == "--y" {
		xFlag, xArg, yFlag, yArg = yFlag, yArg, xFlag, xArg
	}
	if xFlag != "--x" || yFlag != "--y" {
		return 0, 0, false
	}
	x, xErr := strconv.ParseInt(xArg, 0, strconv.IntSize)
	y, yErr := strconv.ParseInt(yArg, 0, strconv.IntSize)
	return int(x), int(y), xErr == nil && yErr == nil
}

func swayWaylandEnvironment() bool {
	return os.Getenv("SWAYSOCK") != "" && (os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("WAYLAND_SOCKET") != "")
}

func exactX11FindColor(args []string) (rect, target string, exact bool) {
	if len(args) != 6 || args[0] != "find" || args[1] != "color" || !plainX11Environment() {
		return "", "", false
	}
	if args[2] == "--rect" && args[4] == "--color" {
		return args[3], args[5], true
	}
	if args[2] == "--color" && args[4] == "--rect" {
		return args[5], args[3], true
	}
	return "", "", false
}

func run(ctx context.Context, args []string) int {
	if handled, err := runExactHostCommand(ctx, args); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	return runWithFactory(ctx, args, defaultOpenPFFactory)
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
	case "input":
		return runExactHostInput(ctx, args)
	case "clipboard", "selected-text":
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
	if exactNativeWindowGeometry(args) && exactKWinWindowID(args[3]) {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			return writeHostKWinGeometry(ctx, os.Stdout, args[3], len(args) == 6)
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
	if exactClipboardGet(args) {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			return true, writeHostClipboardSelection(ctx, os.Stdout, primarySelectionCommand(args))
		}
	}

	return false, nil
}

func runExactHostScreen(ctx context.Context, args []string) (bool, error) {
	if exactScreenResolution(args) && plainX11Environment() && os.Getenv("PF_SCREEN_BACKEND") == "" {
		cfg := cliEnvironmentConfig()
		if !cfg.traceActions && cfg.traceDelay == 0 {
			return true, writeX11ScreenResolution(ctx, os.Stdout, os.Getenv("DISPLAY"))
		}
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
		fmt.Fprintln(cmd.ErrOrStderr(), err)
		return 1
	}
	return 0
}

func fallbackCommandGroup(args []string) string {
	group := exactCommandGroup(args)
	if group == "input" && args[1] == "location" {
		group = "input location"
	}
	if group == "window" {
		if windowStateActionFor(args[1]).apply != nil || args[1] == "active" || args[1] == "activate-id" {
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
		click := args[1] == "click"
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

func runDirectWindowCommands(ctx context.Context, args []string, openPFFactory cliOpenFactory) (bool, int) {
	if format, direct := exactWaylandWindowListFormat(args); direct {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(writeWindowInventory(ctx, open, os.Stdout, format))
	}
	if exactNativeWindowGeometry(args) {
		mode := outputModePlain
		if len(args) == 6 {
			mode = outputModeJSON
		}
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(writeWindowGeometry(ctx, open, os.Stdout, "", args[3], mode))
	}
	if exactNativeActivateID(args) {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(activateSelectedWindow(ctx, os.Stdout, args[2], open, cfg, findWindowByStableID,
			true, true, defaultActivationVerifyTimeout, defaultActivationVerifyPoll))
	}
	if exactNativeCloseID(args) {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityWindows)
		return true, reportDirectCommandError(closeWindowByID(ctx, os.Stdout, args[2], open, cfg,
			len(args) == 4, defaultCloseVerifyTimeout, defaultCloseVerifyPoll))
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
	if rect, target, exact := exactX11FindColor(args); exact {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityScreen)
		return true, reportDirectCommandError(writeFindColor(ctx, open, os.Stdout, rect, target, 0))
	}
	return false, 0
}

func runDirectScriptCommands(ctx context.Context, args []string, openPFFactory cliOpenFactory) (bool, int) {
	inputOnlyScript := exactX11InputOnlyScript(args)
	if inputOnlyScript || len(args) == 2 && args[0] == "run" && args[1] != "" &&
		!strings.HasPrefix(args[1], "-") && plainX11Environment() {
		cfg := cliEnvironmentConfig()
		cfg.inputBackend = "auto"
		cfg.directPointerScript = !cfg.traceActions && cfg.traceDelay == 0
		inputOpen := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
		return true, reportDirectCommandError(runScript(ctx, args[len(args)-1], os.Stdin, os.Stdout, openAllOptional(openPFFactory, cfg), cfg, "", inputOnlyScript, inputOpen))
	}
	if exactWaylandKeyboardCommand(args) {
		cfg := cliEnvironmentConfig()
		text, err := readKeyboardText(nil, args[len(args)-1:], false)
		if err == nil {
			open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
			keys := args[1] == "sendkeys"
			err = runUntargetedKeyboardText(ctx, open, inputCommandSync(cfg), text, keys, !keys && len(args) == 4)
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

func exactWaylandWindowListFormat(args []string) (string, bool) {
	format, exact := exactListFormat(args, "window")
	return format, exact && os.Getenv("WAYLAND_DISPLAY") != "" &&
		(os.Getenv("SWAYSOCK") != "" || strings.EqualFold(os.Getenv("XDG_CURRENT_DESKTOP"), "KDE"))
}

func exactListFormat(args []string, group string) (string, bool) {
	if len(args) < 2 || args[0] != group || args[1] != "list" {
		return "", false
	}
	format := "plain"
	switch len(args) {
	case 2:
	case 3:
		var ok bool
		format, ok = strings.CutPrefix(args[2], "--output=")
		if !ok {
			return "", false
		}
	case 4:
		if args[2] != "--output" {
			return "", false
		}
		format = args[3]
	default:
		return "", false
	}
	format = strings.ToLower(format)
	return format, format == "plain" || format == "json"
}

func exactDesktopListFormat(args []string) string {
	if len(args) < 2 || args[0] != "desktop" || args[1] != "list" {
		return ""
	}
	var format string
	switch len(args) {
	case 2:
		return "plain"
	case 3:
		var ok bool
		format, ok = strings.CutPrefix(args[2], "--output=")
		if !ok {
			return ""
		}
	case 4:
		if args[2] == "--output" {
			format = args[3]
		}
	}
	if format == "plain" || format == "json" {
		return format
	}
	return ""
}

func exactDesktopSwitch(args []string) bool {
	return len(args) == 3 && args[0] == "desktop" && args[1] == "switch" && !strings.HasPrefix(args[2], "-")
}

func exactActiveWindowTitle(args []string) bool {
	return len(args) == 2 && args[0] == "window" && args[1] == "active"
}

func exactKWinActiveWindowInfo(args []string) bool {
	return len(args) == 2 && args[0] == "window" && args[1] == "active-info" &&
		os.Getenv("WAYLAND_DISPLAY") != "" && strings.EqualFold(os.Getenv("XDG_CURRENT_DESKTOP"), "KDE")
}

func exactClipboardGet(args []string) bool {
	return len(args) == 1 && args[0] == "selected-text" ||
		(len(args) == 2 || len(args) == 3 && args[2] == "--primary") &&
			args[0] == "clipboard" && args[1] == "get"
}

func primarySelectionCommand(args []string) bool {
	return len(args) == 1 && args[0] == "selected-text" || len(args) == 3 && args[2] == "--primary"
}

func exactWaylandClipboardSet(args []string) bool {
	if len(args) < 3 || args[0] != "clipboard" || args[1] != "set" || os.Getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	return len(args) == 3 && !strings.HasPrefix(args[2], "-") || len(args) == 4 && args[2] == "--"
}

func exactNativeActivateID(args []string) bool {
	return len(args) == 3 && exactNativeWindowID(args, "activate-id")
}

func exactNativeCloseID(args []string) bool {
	return (len(args) == 3 || len(args) == 4 && args[3] == "--verify") &&
		exactNativeWindowID(args, "close-id")
}

// Callers check the exact argument count before checking the ID and session hint.
func exactNativeWindowID(args []string, operation string) bool {
	if args[0] != "window" || args[1] != operation {
		return false
	}
	idText := args[2]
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
	if (len(args) != 4 && (len(args) != 6 || args[4] != "--output" || args[5] != "json")) ||
		args[0] != "window" || args[1] != "get-geometry" || args[2] != "--id" {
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
	native, err := strconv.ParseInt(id, 10, 64)
	return err == nil && native > 0 && id == strconv.FormatInt(native, 10)
}

func canonicalX11WindowID(id string) bool {
	xid, err := strconv.ParseUint(id, 10, 32)
	return err == nil && xid > 0 && id == strconv.FormatUint(xid, 10)
}

// exactCommandGroup only specializes an unambiguous group-first invocation.
// Keep the complete tree for root flags, help, completion, docs, and unknown
// groups so Cobra's discovery and error semantics are unchanged.
func exactCommandGroup(args []string) string {
	if len(args) < 2 {
		return ""
	}
	for _, arg := range args[1:] {
		if arg == "--help" || arg == "-h" || arg == "help" {
			return ""
		}
	}
	switch args[0] {
	case "screen", "input", "window", "desktop", "output", "find", "clipboard", "a11y", "session", "workflow", "run", "launch", "info":
		return args[0]
	default:
		return ""
	}
}
