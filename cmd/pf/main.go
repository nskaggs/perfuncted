package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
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
	_, outputs := exactOutputListFormat(args)
	_, windows := exactWaylandWindowListFormat(args)
	_, _, moves := exactX11PointerMove(args)
	_, _, color := exactX11FindColor(args)
	if (outputs || windows || exactScreenResolution(args) || exactDesktopListFormat(args) != "" || exactDesktopSwitch(args) || exactActiveWindowTitle(args) || exactClipboardGet(args) || exactNativeWindowGeometry(args) || exactKWinActiveWindowInfo(args) || plainWorkflowStatus(args) || plainShortNamedSessionCommand(args)) && os.Getenv("GOMAXPROCS") == "" {
		// Short queries spend most of their time in protocol I/O.
		// Avoid running their protocol and cancellation work on separate workers.
		runtime.GOMAXPROCS(1)
	} else if (plainX11PointerQuery(args) || moves || color || exactX11InputOnlyScript(args) || exactNativeActivateID(args) || exactNativeCloseID(args) || plainX11VisualWait(args) || plainX11PNGGrab(args) || exactWaylandKeyboardCommand(args)) && os.Getenv("GOMAXPROCS") == "" {
		// These operations issue their protocol requests serially.
		runtime.GOMAXPROCS(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if len(args) >= 2 && args[0] == "clipboard" && args[1] == "set" {
		if path, err := os.Executable(); err == nil {
			ctx = contextutil.WithClipboardOwnerExecutable(ctx, path)
		}
	}
	// The first signal requests cleanup. Restore normal signal handling so a
	// stalled operation (for example a stdin read) can still be terminated.
	restoreOnCancel := context.AfterFunc(ctx, stop)
	code := run(context.WithValue(ctx, processExitContextKey{}, true), args)
	restoreOnCancel()
	stop()
	os.Exit(code)
}

func plainX11PointerQuery(args []string) bool {
	return len(args) == 2 && args[0] == "input" && args[1] == "location" && plainX11Environment()
}

func plainWorkflowStatus(args []string) bool {
	return len(args) >= 3 && args[0] == "workflow" && args[1] == "status" && !strings.HasPrefix(args[2], "-")
}

func plainShortNamedSessionCommand(args []string) bool {
	if len(args) < 3 || args[0] != "session" || strings.HasPrefix(args[2], "-") {
		return false
	}
	switch args[1] {
	case "inspect", "attach", "recover":
		return true
	default:
		return false
	}
}

func exactWaylandKeyboardCommand(args []string) bool {
	if len(args) < 3 || args[0] != "input" ||
		(os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("WAYLAND_SOCKET") == "") {
		return false
	}
	if len(args) == 3 && args[1] == "sendkeys" {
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

func exactX11PointerMove(args []string) (int, int, bool) {
	if len(args) != 6 || args[0] != "input" || args[1] != "move" || !plainX11Environment() {
		return 0, 0, false
	}
	xFlag, xArg, yFlag, yArg := args[2], args[3], args[4], args[5]
	if xFlag == "--y" {
		xFlag, xArg, yFlag, yArg = yFlag, yArg, xFlag, xArg
	}
	if xFlag != "--x" || yFlag != "--y" {
		return 0, 0, false
	}
	x, xErr := strconv.ParseInt(xArg, 0, 64)
	y, yErr := strconv.ParseInt(yArg, 0, 64)
	return int(x), int(y), xErr == nil && yErr == nil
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
	return runWithFactory(ctx, args, defaultOpenPFFactory)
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
	if plainX11PointerQuery(args) {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
		openWithWindows := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput, perfuncted.CapabilityWindows)
		if err := locatePointer(ctx, open, openWithWindows, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if x, y, direct := exactX11PointerMove(args); direct {
		cfg := cliEnvironmentConfig()
		cfg.pointerInput = true
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
		if err := movePointerDirect(contextutil.WithPointerMoveStartup(ctx), open, os.Stdout, cfg, x, y); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if format, direct := exactWaylandWindowListFormat(args); direct {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		if err := writeWindowInventory(ctx, open, os.Stdout, format); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if exactNativeWindowGeometry(args) {
		mode := outputModePlain
		if len(args) == 6 {
			mode = outputModeJSON
		}
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		if err := writeWindowGeometry(ctx, open, os.Stdout, "", args[3], mode); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if exactNativeActivateID(args) {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityWindows)
		if err := activateSelectedWindow(ctx, os.Stdout, args[2], open, cfg, findWindowByStableID,
			true, true, defaultActivationVerifyTimeout, defaultActivationVerifyPoll); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if exactNativeCloseID(args) {
		cfg := cliEnvironmentConfig()
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityWindows)
		if err := closeWindowByID(ctx, os.Stdout, args[2], open, cfg,
			len(args) == 4, defaultCloseVerifyTimeout, defaultCloseVerifyPoll); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if exactClipboardGet(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityClipboard)
		if err := writeClipboardSelection(ctx, open, os.Stdout, len(args) == 3); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if format, direct := exactOutputListFormat(args); direct {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityOutputs)
		if err := listOutputs(ctx, open, os.Stdout, format); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if exactScreenResolution(args) {
		open := openRequiredOptional(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityOutputs, perfuncted.CapabilityScreen)
		if err := writeScreenResolution(ctx, open, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if format := exactDesktopListFormat(args); format != "" {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		if err := writeDesktopInventory(ctx, open, os.Stdout, format); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if exactDesktopSwitch(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		if err := switchVirtualDesktop(ctx, open, os.Stdout, args[2], true); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if rect, target, exact := exactX11FindColor(args); exact {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityScreen)
		if err := writeFindColor(ctx, open, os.Stdout, rect, target, 0); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if exactKWinActiveWindowInfo(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		if err := writeActiveWindowInfo(ctx, open, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if exactActiveWindowTitle(args) {
		open := openRequired(openPFFactory, cliEnvironmentConfig(), perfuncted.CapabilityWindows)
		if err := writeActiveWindowTitle(ctx, open, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	inputOnlyScript := exactX11InputOnlyScript(args)
	if inputOnlyScript || len(args) == 2 && args[0] == "run" && args[1] != "" &&
		!strings.HasPrefix(args[1], "-") && plainX11Environment() {
		cfg := cliEnvironmentConfig()
		cfg.inputBackend = "auto"
		inputOpen := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput)
		if err := runScript(ctx, args[len(args)-1], os.Stdin, os.Stdout, openAllOptional(openPFFactory, cfg), cfg, "", inputOnlyScript, inputOpen); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	group := exactCommandGroup(args)
	if group == "input" && args[1] == "location" {
		group = "input location"
	}
	if group == "input" && exactWaylandKeyboardCommand(args) {
		group = "input " + args[1]
	}
	if group == "window" {
		if _, ok := windowStateActions[args[1]]; ok || args[1] == "active" || args[1] == "activate-id" {
			group = "window " + args[1]
		}
	}
	cmd := newRootCmdForGroup(openPFFactory, group) //nolint:contextcheck // cobra command doesn't accept context at construction time
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
		return 1
	}
	return 0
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
	return (len(args) == 2 || len(args) == 3 && args[2] == "--primary") &&
		args[0] == "clipboard" && args[1] == "get"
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
