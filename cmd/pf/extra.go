package main

import (
	"github.com/nskaggs/perfuncted/v2/internal/sessionregistry"

	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/sys/unix"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	diagnostic "github.com/nskaggs/perfuncted/v2/internal/diagnostic"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/internal/workflow"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/window"
)

func outputCmd(openPF sessionOpener) *cobra.Command {
	var outputFormatJSON bool
	cmd := &cobra.Command{Use: "output", Short: "Output discovery and metadata"}
	list := &cobra.Command{
		Use:   "list",
		Short: "List outputs with geometry, resolution, scale and nominal refresh rate when known",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return listOutputs(cmd.Context(), openPF, cmd.OutOrStdout(), string(cliOutputMode(outputFormatJSON)))
		},
	}
	addJSONFlag(list, &outputFormatJSON)
	cmd.AddCommand(list, x11TargetsCmd(openPF))
	return cmd
}

func listOutputs(ctx context.Context, openPF sessionOpener, out io.Writer, format string) error {
	format = strings.ToLower(format)
	if format != "plain" && format != "json" {
		return fmt.Errorf("unknown output format %q", format)
	}
	pf, err := openPF(contextutil.WithOutputListStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close()                                  //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	outs, err := pf.Outputs().WithContext(ctx).List() //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return err
	}
	return writeOutputList(out, format, outs)
}

func writeOutputList(out io.Writer, format string, outs []output.Info) error {
	switch format {
	case "plain":
		if file, ok := out.(*os.File); ok {
			return writePlainOutputFile(file, outs)
		}
		return new(plainOutputBuffer).write(out, outs, false)
	case "json":
		// Budget for field names, punctuation and ordinary numeric values.
		// Escaped strings and larger numbers can still grow the document.
		size := 3
		for i := range outs {
			o := &outs[i]
			size += 288 + len(o.Name) + len(o.Backend) + len(o.Description) + len(o.Make) + len(o.Model) + len(o.Reason)
		}
		// A file write consumes the document synchronously. Keep small
		// inventories on the stack and let escaping grow them as needed.
		if file, ok := out.(*os.File); ok && size <= 4096 {
			var buf [4096]byte
			_, err := file.Write(appendOutputListJSON(buf[:0], outs))
			return err
		}
		_, err := (completeCLIWriter{out}).Write(appendOutputListJSON(make([]byte, 0, size), outs))
		return err
	}
	return nil
}

func appendOutputListJSON(doc []byte, outs []output.Info) []byte {
	doc = append(doc, '[')
	for i := range outs {
		if i != 0 {
			doc = append(doc, ',')
		}
		doc = appendOutputJSON(doc, &outs[i])
	}
	return append(doc, ']', '\n')
}

type scriptRunner struct {
	checkOnly            bool
	checkedSelection     bool
	pointerQueries       int
	pointerSteps         []pointerStep
	lifecycle            *workflow.Lifecycle
	externalLifecycle    bool
	ctx                  context.Context //nolint:containedctx // runner owns command context
	in                   io.Reader
	out                  io.Writer
	pf                   *perfuncted.Session
	openPF               sessionOpener
	selectedWindow       *perfuncted.Window
	pendingActivation    *perfuncted.Window
	waitedActive         *window.Info
	sync                 bool
	scriptFromStdin      bool
	stdinUsed            bool
	snapshot             []byte
	outputLines          plainOutputBuffer
	kwinActionWorkflow   bool
	x11GeometryLookahead *window.X11MoveLookahead
	x11GeometryHints     []x11GeometryHint
}

type x11GeometryHint struct {
	after uint32 // The preceding operation in the bounded file snapshot.
	id    string
}

func scriptFileSize(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("script path must be a regular file")
	}
	return info.Size(), nil
}

func openScriptFile(path string) (*os.File, int64, error) {
	// Let the filesystem resolve the parent, including any symlink before "..".
	dir, name := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, 0, err
	}
	defer root.Close()
	// Opening without blocking lets us reject named pipes before reading them.
	file, err := root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	size, err := scriptFileSize(file)
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	return file, size, nil
}

type scriptOpeners struct {
	input    sessionOpener
	optional func(...perfuncted.Capability) sessionOpener
}

func newScriptOpeners(factory cliOpenFactory, cfg *cliConfig) scriptOpeners {
	return scriptOpeners{
		input: openRequired(factory, cfg, perfuncted.CapabilityInput),
		optional: func(caps ...perfuncted.Capability) sessionOpener {
			return openOptional(factory, cfg, caps...)
		},
	}
}

func runCmd(
	openPF sessionOpener,
	cfg *cliConfig,
	openers ...scriptOpeners,
) *cobra.Command {
	var workflowID string
	var inputOnly, checkOnly bool
	var scoped scriptOpeners
	if len(openers) != 0 {
		scoped = openers[0]
	}
	cmd := &cobra.Command{
		Use:   "run FILE",
		Short: "Run desktop automation commands from a script file or stdin",
		Long: `Run one supported command per line from a regular file, or use '-' for stdin.

Use pf run --check FILE to check script syntax without opening a desktop,
registering a workflow or performing actions. Include --workflow-id to check
controlled input restrictions. This cannot check live targets, permissions,
backend support or separate stdin payloads. Execution still runs line by line. Use --active alone or to narrow a window match.

  type, paste, key TEXT   One operand, or --stdin. Use -- before literal flags.
  move --x X --y Y
  click --x X --y Y [--button N]
  drag --x1 X --y1 Y --x2 X --y2 Y [--button N] [motion options as in pf drag --help]
  scroll up|down|left|right [--clicks N]
  cursor
  window select [MATCH] [--active]    Set the target for later window actions.
  window find [MATCH] [--active] [--one] [--json]
  window wait [MATCH] [--active] [--json] [--until present|absent] [--timeout DURATION]
  window list [--active] [--json]
  window active [--json]
  window activate, close, minimize, maximize, fullscreen, unfullscreen, restore
  window move [--x X] [--y Y]   Set at least one coordinate.
  window resize --w W --h H
  find color RRGGBB --rect X0,Y0,X1,Y1 [--until present|absent] [--timeout DURATION]
  find color RRGGBB --image PNG [--rect X0,Y0,X1,Y1]
  find image FILE... --rect X0,Y0,X1,Y1 [--confidence SCORE] [--until present|absent] [--timeout DURATION]
  find image FILE... --image PNG [--rect X0,Y0,X1,Y1] [--confidence SCORE] [--timeout DURATION]
  find text TEXT --rect X0,Y0,X1,Y1 [--until present|absent] [--timeout DURATION]
  find text TEXT --image FILE [--rect X0,Y0,X1,Y1] [--json]
  find text --extract --rect X0,Y0,X1,Y1 [--json]
  find text --extract --image FILE [--rect X0,Y0,X1,Y1] [--json]
  wait change [--rect X0,Y0,X1,Y1 | --id ID] [--initial HASH]
  wait hash HASH [--rect X0,Y0,X1,Y1] [--timeout DURATION]
  wait match RECT=HASH [RECT=HASH ...] [--timeout DURATION]
  wait stable [--rect X0,Y0,X1,Y1 | --id ID] [--stable N] [--timeout DURATION]
  a11y wait --app APP --role ROLE --name NAME [--until STATE] [--timeout DURATION]
  a11y action [ACTION] --app APP --role ROLE --name NAME [verification options as in pf a11y action --help]
  a11y fill TEXT --app APP --role ROLE --name NAME [verification options as in pf a11y fill --help]
  screen hash [--image PNG] [--rect X0,Y0,X1,Y1]
  screenshot [--active | --rect X0,Y0,X1,Y1] [--out PATH]
  screenshot --background [--active] [--out PATH]
  output list [--json]
  info                   Report session information as JSON.

Use window select 'title=Project Notes' to target a window by exact title.
See 'pf window find --help' for more selectors.
Window wait observes a match without changing the selected target. Use --active
alone or with selectors to wait for keyboard focus. Focus can change afterward.
Find image checks once unless --until is given. It prints the first matching
template or waits silently for all to be absent. A failed search or timeout
stops the script. --check validates syntax without reading template files.
Use --image to search a saved PNG and get coordinates relative to that image.
Find text uses OCR to wait on a screen region or read a saved PNG. An absent
result means OCR found no match and can miss visible text. --check validates
syntax without reading the PNG or starting OCR.
Wait hash prints the matching hash. It defaults to --rect 0,0,100,100.
Use the same --rect with screen hash to get a comparable value.
Wait change prints the first hash that differs from its baseline.
Wait stable prints the hash after consecutive matching samples. It can also
succeed when the pixels were already stable.
Accessibility waits and actions use the same flags and output as their
standalone commands. A failed action or verification stops the script.

Window actions accept --active, --id, --window, or --window-contains to
override the selected target for one command. Use screenshot --active to
capture the focused window regardless of the selected target.
Use screenshot --background to capture only the selected window's pixels
without activating it. Add --active to capture the focused window instead.
Other standalone forms require a separate pf invocation.

Use --workflow-id to expose same-user pause, resume, stop, and status controls:

  pf run task.pf --workflow-id task-1
  pf workflow pause task-1
  pf workflow status task-1 --json
  pf workflow resume task-1
  pf workflow stop task-1

Pause takes effect between script commands; a command already in progress may
finish before status becomes paused. Stop cancels the run context and closes
its Session so owned input cleanup can finish. Stop cannot undo application
changes that already happened. Controlled runs require a script file, reject
type/paste or key --stdin and explicit key-down/key-up syntax; atomic key chords remain
available. Use type -- "--stdin" to type that literal flag. A crash can make the live state unavailable until the stale private
control record is safely recovered by starting another run with the same ID.`,
		Args: cobra.ExactArgs(1),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if !cmd.Flags().Changed("workflow-id") {
				return nil
			}
			if workflowID == "" {
				return errors.New("--workflow-id requires a non-empty ID")
			}
			if args[0] == "-" {
				return errors.New("workflow controls require a script file")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if checkOnly {
				return checkScript(cmd.Context(), args[0], cmd.InOrStdin(), workflowID)
			}
			return runScript(cmd.Context(), args[0], cmd.InOrStdin(), cmd.OutOrStdout(), openPF, cfg, workflowID, inputOnly, scoped)
		},
	}
	cmd.Flags().BoolVar(&checkOnly, "check", false, "check script syntax without executing commands")
	cmd.Flags().StringVar(&workflowID, "workflow-id", "", "explicit ID for same-user workflow control")
	if scoped.input != nil {
		cmd.Flags().BoolVar(&inputOnly, "input-only", false, "open only the input capability for pointer and keyboard scripts")
	}
	return cmd
}

func checkScript(ctx context.Context, path string, in io.Reader, workflowID string) error {
	if workflowID != "" && !sessionregistry.ValidName(workflowID) {
		return errors.New("invalid workflow ID")
	}
	if path == "-" {
		reader, release, err := cancellableInput(ctx, in)
		if err != nil {
			return err
		}
		defer release()
		in = reader
	} else {
		file, _, err := openScriptFile(path)
		if err != nil {
			return err
		}
		defer file.Close()
		in = file
	}
	lifecycle := workflow.New(ctx, "")
	defer lifecycle.Cancel()
	reader := bufio.NewReaderSize(in, bufio.MaxScanTokenSize)
	runner := scriptRunner{ctx: lifecycle.Context(), checkOnly: true, externalLifecycle: workflowID != "", scriptFromStdin: path == "-", in: reader}
	return workflow.Run(reader, lifecycle, runner.exec) //nolint:contextcheck // The lifecycle carries ctx into each script step.
}

// A script that never writes stdout can still run with a closed output.
type scriptOutputError struct{ err error }

func (e scriptOutputError) Write([]byte) (int, error) { return 0, e.err }

//nolint:gocyclo // Keep script source ownership, optional workflow registration and scoped session cleanup in one ordered lifetime.
func runScript(
	ctx context.Context, path string, in io.Reader, out io.Writer,
	openPF sessionOpener, cfg *cliConfig, workflowID string, inputOnly bool,
	scoped scriptOpeners,
) error {
	ctx = contextutil.WithClipboardOwnerReuse(withCLIClipboardOwner(ctx))
	var r io.Reader
	var snapshot []byte
	pointerQueries := 0
	var pointerSteps []pointerStep
	var queriesWithMoves bool
	var startup scriptStartup
	var x11GeometryHints []x11GeometryHint
	if path != "-" {
		f, size, err := openScriptFile(path)
		if err != nil {
			return err
		}
		defer f.Close()
		r = f
		if workflowID == "" && scoped.input != nil {
			scopedStartup := !inputOnly && cfg != nil &&
				!cfg.sync && !cfg.nested &&
				(cfg.inputBackend == "" || cfg.inputBackend == "auto" || cfg.inputBackend == "remote-desktop")
			bufferSize := bufio.MaxScanTokenSize
			if size < int64(bufferSize) {
				bufferSize = int(size) + 1
			}
			// A larger regular file can still use the private X11 geometry
			// connection if its complete contents fit in a bounded snapshot.
			const maxGeometrySnapshot = 256 << 10
			if size >= int64(bufferSize) && size <= maxGeometrySnapshot &&
				scopedStartup && scoped.optional != nil && plainX11Environment() {
				bufferSize = int(size) + 1 // Require EOF beyond the reported size.
			}
			reader := bufio.NewReaderSize(f, bufferSize)
			script, err := reader.Peek(reader.Size())
			if err == nil && reader.Size() < bufio.MaxScanTokenSize {
				// A full peek at size+1 succeeds when the file has grown.
				// Replay the prefix into the usual bounded classification window.
				reader = bufio.NewReaderSize(reader, bufio.MaxScanTokenSize)
				script, err = reader.Peek(reader.Size())
			}
			r = reader
			if errors.Is(err, io.EOF) {
				if len(script) < bufio.MaxScanTokenSize {
					pointerScript := workflow.TrimBOM(script)
					pointerQueries = countPointerQueries(pointerScript)
					if pointerQueries == 0 && plainX11Environment() &&
						(cfg == nil || !cfg.sync && !cfg.nested && cfg.inputBackend != "remote-desktop") {
						pointerSteps, queriesWithMoves = parsePlainPointerSteps(pointerScript)
					}
				}
				if scopedStartup {
					startup, x11GeometryHints = classifyScriptStartup(script, scoped)
					if len(script) >= bufio.MaxScanTokenSize && startup != x11GeometryScript {
						startup = generalScript
					}
					// For explicit portal input, scope only scripts whose
					// complete classification needs no input capability.
					if cfg.inputBackend == "remote-desktop" && (!startup.lazyScoped() || startup&inputScript != 0) {
						startup, x11GeometryHints = generalScript, nil
					}
					if startup != generalScript {
						// Run the complete file that was classified, without reopening it.
						snapshot = script
					}
				}
			}
		}
	}
	var lifecycle *workflow.Lifecycle
	var control *sessionregistry.WorkflowControl
	var err error
	runCtx := ctx //nolint:contextcheck // The lifecycle context below derives from ctx.
	if workflowID != "" {
		lifecycle = workflow.New(ctx, workflowID)
		control, err = sessionregistry.StartWorkflowControl(lifecycle)
		if err != nil {
			lifecycle.Cancel()
			return err
		}
		defer lifecycle.Cancel()
		runCtx = lifecycle.Context()
	}
	out, closeOutput, err := cancellableOutput(runCtx, out)
	if err != nil {
		out = scriptOutputError{err}
	} else {
		defer closeOutput()
	}
	readOnlyPointerScript := pointerQueries > 0
	if (readOnlyPointerScript || len(pointerSteps) > 0) && cfg != nil && cfg.directPointerScript && workflowID == "" {
		if handled, hostErr := runHostPointerScript(ctx, out, pointerQueries, pointerSteps, queriesWithMoves); handled {
			return hostErr
		}
	}
	scopedScript := inputOnly || readOnlyPointerScript || len(pointerSteps) != 0
	opener := openPF
	switch {
	case scopedScript:
		if scoped.input == nil {
			return errors.New("input-only script opener unavailable")
		}
		opener = scoped.input
	case startup.lazyScoped():
		opener = scoped.optional(startup.capabilities()...)
		if startup&inputScript == keyboardScript {
			runCtx = contextutil.WithKeyboardCommandStartup(runCtx)
		}
		if startup == outputListScript {
			runCtx = contextutil.WithOutputListStartup(runCtx)
			runCtx = contextutil.WithOutputListBuffer(runCtx, new(contextutil.OutputRows[output.Info]))
		}
	case startup == kwinStateScript, startup == kwinActionWorkflow:
		opener = scoped.optional(perfuncted.CapabilityWindows)
		runCtx = contextutil.WithKWinMutationIdentity(runCtx)
	case startup == swayStateScript:
		opener = scoped.optional(perfuncted.CapabilityWindows)
		runCtx = contextutil.WithSwayPeerStartup(runCtx)
	case startup == x11GeometryScript:
		opener = scoped.optional(perfuncted.CapabilityWindows)
		runCtx = contextutil.WithX11GeometryScript(runCtx)
	}
	if lifecycle == nil {
		runCtx = contextutil.WithSerialPointerOperations(runCtx)
	}
	if readOnlyPointerScript || queriesWithMoves {
		runCtx = contextutil.WithPointerQueryStartup(runCtx)
	}
	if len(pointerSteps) != 0 {
		runCtx = contextutil.WithPointerMoveStartup(runCtx)
	}
	// Each action waits for an authenticated callback before the next can start.
	if startup == kwinActionWorkflow && lifecycle == nil && contextutil.ProcessExit(ctx) && os.Getenv("GOMAXPROCS") == "" {
		runtime.GOMAXPROCS(1)
	}
	runnerLifecycle := lifecycle
	if path == "-" {
		// Validate stdin before session startup. Wake its reader only once
		// the workflow itself has received the cancellation cause.
		runnerLifecycle = workflow.New(runCtx, "")
		defer runnerLifecycle.Cancel()
		var release func()
		r, release, err = cancellableInput(runnerLifecycle.Context(), in)
		if err != nil {
			return err
		}
		defer release()
	}
	// Defer desktop startup for local validation and saved images, including
	// on streaming stdin. Specialized action sessions need startup up front.
	sr := &scriptRunner{
		lifecycle:         runnerLifecycle,
		externalLifecycle: lifecycle != nil,
		ctx:               runCtx,
		in:                in,
		out:               out,
		openPF:            opener,
		pointerQueries:    pointerQueries,
		pointerSteps:      pointerSteps,
		sync:              cfg != nil && cfg.sync,
		scriptFromStdin:   path == "-",
		snapshot:          snapshot,
		x11GeometryHints:  x11GeometryHints,
	}
	if scopedScript || startup != generalScript && !startup.lazyScoped() {
		if _, err := sr.session(runCtx); err != nil {
			if lifecycle != nil {
				return errors.Join(lifecycle.Finish(err), control.Close())
			}
			return err
		}
	}
	if scopedScript && lifecycle == nil && os.Getenv("GOMAXPROCS") == "" &&
		sr.pf.Capability(perfuncted.CapabilityInput).Backend == "*input.XTestBackend" {
		// Serial X11 scripts benefit from limiting Go execution
		// to one CPU, reducing scheduler work between requests.
		runtime.GOMAXPROCS(1)
		if !contextutil.ProcessExit(ctx) {
			defer runtime.SetDefaultGOMAXPROCS()
		}
	}
	var finishWindowWorkflow func() error
	if startup == kwinActionWorkflow {
		sr.ctx, finishWindowWorkflow = sr.pf.Windows().WithKWinActionScript(runCtx)
		sr.kwinActionWorkflow = finishWindowWorkflow != nil
	}
	runErr := sr.run(r)
	if lifecycle != nil && errors.Is(runErr, os.ErrDeadlineExceeded) && runCtx.Err() != nil {
		runErr = errors.Join(runErr, contextutil.ErrorWithCause(runCtx))
	}
	if finishWindowWorkflow != nil {
		runErr = errors.Join(runErr, finishWindowWorkflow())
	}
	runErr = errors.Join(runErr, sr.pf.Close())
	if lifecycle != nil {
		finalErr := lifecycle.Finish(runErr)
		return errors.Join(finalErr, control.Close())
	}
	return runErr
}

type scriptStartup uint16

const generalScript scriptStartup = 0

const (
	screenReadScript scriptStartup = 1 << iota
	windowReadScript
	outputListScript
	accessibilityScript
	keyboardScript
	pointerInputScript
	clipboardScript
	kwinStateScript
	kwinActionWorkflow
	swayStateScript
	x11GeometryScript

	inputScript = keyboardScript | pointerInputScript
)

// classifyScriptStartup scopes scripts whose commands share a startup policy.
//
//nolint:gocyclo // Startup classification follows the ordered script syntax and records adjacent X11 geometry changes.
func classifyScriptStartup(script []byte, scoped scriptOpeners) (scriptStartup, []x11GeometryHint) {
	windowState := scoped.optional != nil && os.Getenv("WAYLAND_DISPLAY") != "" &&
		(os.Getenv("SWAYSOCK") != "" || strings.EqualFold(os.Getenv("XDG_CURRENT_DESKTOP"), "KDE"))
	x11Geometry := scoped.optional != nil && plainX11Environment()
	startup := generalScript
	kwinActions := 0
	savedImages := false
	var geometryHints []x11GeometryHint
	var previousGeometry uint32
	for lineNo := 1; len(script) != 0; lineNo++ {
		line, rest, _ := bytes.Cut(script, []byte("\n"))
		script = rest
		lineLength := len(line)
		line = workflow.CommandText(line, lineNo)
		if line == nil {
			if lineLength >= bufio.MaxScanTokenSize {
				previousGeometry = 0
			}
			continue
		}
		commandStartup := generalScript
		var geometryID string
		switch {
		case scoped.optional != nil && (string(line) == "output list" || string(line) == "output list --json"):
			commandStartup = outputListScript
		default:
			var fields [8]string
			tokens, err := workflow.SplitShell(string(line), fields[:])
			if err != nil || len(tokens) == 0 {
				return generalScript, nil
			}
			switch {
			case scoped.optional != nil && tokens[0] == "paste":
				commandStartup = keyboardScript | clipboardScript
			case scoped.optional != nil && scriptSelectFile(tokens):
				commandStartup = keyboardScript | clipboardScript | windowReadScript
			case scoped.optional != nil && (tokens[0] == "type" || tokens[0] == "key"):
				commandStartup = keyboardScript
			case scoped.optional != nil && slices.Contains([]string{"cursor", "move", "click", "drag", "scroll"}, tokens[0]):
				commandStartup = pointerInputScript
			case scoped.optional != nil && tokens[0] == "screenshot":
				commandStartup = scriptScreenStartup(tokens[1:])
			case len(tokens) < 2:
				return generalScript, nil
			case scoped.optional != nil && (tokens[0] == "find" || tokens[0] == "screen" && tokens[1] == "hash"):
				if scriptSavedImage(tokens) {
					savedImages = true
					continue
				}
				commandStartup = screenReadScript
				if tokens[0] == "screen" {
					commandStartup = scriptScreenStartup(tokens[2:])
				}
			case scoped.optional != nil && tokens[0] == "wait":
				commandStartup = scriptWaitStartup(tokens)
			case scoped.optional != nil && tokens[0] == "a11y":
				commandStartup = scriptAccessibilityStartup(tokens)
			case scoped.optional != nil && tokens[0] == "output" && tokens[1] == "list":
				if _, _, err := scriptInventoryFlags("output list", tokens[2:]); err == nil {
					commandStartup = outputListScript
				}
			case scoped.optional != nil && tokens[0] == "window":
				commandStartup, geometryID = windowCommandStartup(tokens, x11Geometry, windowState)
			}
		}
		if geometryID != "" && lineLength < bufio.MaxScanTokenSize {
			if previousGeometry != 0 {
				if geometryHints == nil {
					// Reserve only after a real pair. The count is a capacity
					// hint for the remainder of this bounded file snapshot.
					geometryHints = make([]x11GeometryHint, 0, 1+bytes.Count(script, []byte("window ")))
				}
				geometryHints = append(geometryHints, x11GeometryHint{after: previousGeometry, id: geometryID})
			}
			previousGeometry = uint32(lineNo)
		} else {
			previousGeometry = 0
		}
		if commandStartup == kwinStateScript {
			kwinActions++
		}
		if commandStartup == generalScript {
			return generalScript, nil
		}
		if startup != generalScript && startup != commandStartup {
			if !startup.lazyScoped() || !commandStartup.lazyScoped() {
				return generalScript, nil
			}
			startup |= commandStartup
			continue
		}
		startup = commandStartup
	}
	// Saved PNGs need no desktop capabilities. Keep eager actions on the
	// general path so specialized startup cannot run before a local read.
	if savedImages {
		if startup == generalScript {
			return screenReadScript, nil
		}
		if !startup.lazyScoped() {
			return generalScript, nil
		}
	}
	if startup == kwinStateScript && kwinActions > 1 {
		return kwinActionWorkflow, nil
	}
	return startup, geometryHints
}

func (s scriptStartup) lazyScoped() bool {
	const scoped = screenReadScript | inputScript | windowReadScript | outputListScript | clipboardScript | accessibilityScript
	return s != generalScript && s&^scoped == 0
}

func (s scriptStartup) capabilities() []perfuncted.Capability {
	caps := make([]perfuncted.Capability, 0, 6)
	if s&screenReadScript != 0 {
		caps = append(caps, perfuncted.CapabilityScreen)
	}
	if s&inputScript != 0 {
		caps = append(caps, perfuncted.CapabilityInput)
	}
	if s&windowReadScript != 0 {
		caps = append(caps, perfuncted.CapabilityWindows)
	}
	if s&outputListScript != 0 {
		caps = append(caps, perfuncted.CapabilityOutputs)
	}
	if s&clipboardScript != 0 {
		caps = append(caps, perfuncted.CapabilityClipboard)
	}
	if s&accessibilityScript != 0 {
		caps = append(caps, perfuncted.CapabilityAccessibility)
	}
	return caps
}

func scriptAccessibilityStartup(tokens []string) scriptStartup {
	// A selector-shaped argument can be a query value or literal fill text.
	cmd := (&scriptRunner{}).scopedCommand("a11y " + tokens[1])
	if cmd == nil || parseScriptFlags(cmd.Flags(), tokens[2:]) != nil {
		return generalScript
	}
	flags := cmd.Flags()
	if flags.Changed("active") || flags.Changed("window") || flags.Changed("window-contains") || flags.Changed("id") ||
		tokens[1] == "click" && !accessibilityScopeExplicit(cmd) {
		return accessibilityScript | windowReadScript
	}
	return accessibilityScript
}

func scriptWaitStartup(tokens []string) scriptStartup {
	switch tokens[1] {
	case "hash", "match":
		return screenReadScript
	case "stable", "change", "settle":
		return scriptScreenStartup(tokens[2:])
	}
	return generalScript
}

func scriptScreenStartup(args []string) scriptStartup {
	for _, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		if name, ok := strings.CutPrefix(flag, "--"); ok && slices.Contains(screenWindowSelectorFlags, name) {
			return screenReadScript | windowReadScript
		}
	}
	return screenReadScript
}

func scriptSavedImage(tokens []string) bool {
	for _, arg := range tokens[2:] {
		if arg == "--image" || strings.HasPrefix(arg, "--image=") {
			// A flag-shaped argument can be data, including a window title.
			cmd := (&scriptRunner{}).scopedCommand(tokens[0] + " " + tokens[1])
			return cmd != nil && parseScriptFlags(cmd.Flags(), tokens[2:]) == nil && cmd.Flags().Changed("image")
		}
	}
	return false
}

func pasteArgs(tokens []string) ([]string, bool) {
	if tokens[0] == "paste" && len(tokens) > 1 && tokens[1] == "--terminal" {
		return tokens[2:], true
	}
	return tokens[1:], false
}

func windowCommandStartup(tokens []string, x11Geometry, windowState bool) (scriptStartup, string) {
	switch tokens[1] {
	case "list", "active", "find", "wait", "select":
		return windowReadScript, ""
	}
	if x11Geometry {
		return x11GeometryCommandStartup(tokens[1], tokens[2:])
	}
	if !windowState {
		return generalScript, ""
	}
	switch tokens[1] {
	case "close", "minimize", "maximize", "fullscreen", "unfullscreen", "restore":
	default:
		return generalScript, ""
	}
	selector, _, _, err := parseWindowGeometryArgs(tokens[2:], "", "")
	if err != nil || selector.kind != "id" {
		return generalScript, ""
	}
	if exactKWinWindowID(selector.id) {
		return kwinStateScript, ""
	}
	if (tokens[1] == "fullscreen" || tokens[1] == "unfullscreen") && exactSwayWindowID(selector.id) {
		return swayStateScript, ""
	}
	return generalScript, ""
}

func x11GeometryCommandStartup(action string, args []string) (scriptStartup, string) {
	var first, second string
	switch action {
	case "move":
		first, second = "--x", "--y"
	case "resize":
		first, second = "--w", "--h"
	default:
		return generalScript, ""
	}
	selector, a, b, err := parseWindowGeometryArgs(args, first, second)
	if err == nil && a.set && b.set && selector.kind == "id" && canonicalX11WindowID(selector.id) {
		if action == "move" && window.ValidatePosition(a.value, b.value) == nil ||
			action == "resize" && window.ValidateSize(a.value, b.value) == nil {
			return x11GeometryScript, selector.id
		}
		return x11GeometryScript, ""
	}
	return generalScript, ""
}

// countPointerQueries recognizes complete scripts containing only pointer
// reads and comments. Zero selects the general script runner.
func countPointerQueries(script []byte) int {
	count := 0
	for len(script) != 0 {
		line, rest, _ := bytes.Cut(script, []byte("\n"))
		script = rest
		line = bytes.Trim(bytes.TrimSuffix(line, []byte("\r")), " \t")
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		if !bytes.Equal(line, []byte("cursor")) {
			return 0
		}
		count++
	}
	return count
}

type pointerStep struct {
	point image.Point
	query bool
}

// parsePlainPointerSteps recognizes whole scripts in the canonical spelling.
// Other spellings and invalid arguments use the normal line-by-line parser.
func parsePlainPointerSteps(script []byte) (steps []pointerStep, hasQuery bool) {
	for len(script) != 0 {
		line, rest, _ := bytes.Cut(script, []byte("\n"))
		script = rest
		if bytes.Equal(line, []byte("cursor")) {
			steps = append(steps, pointerStep{query: true})
			hasQuery = true
			continue
		}
		coordinates, ok := bytes.CutPrefix(line, []byte("move --x "))
		if !ok {
			return nil, false
		}
		xText, yText, ok := bytes.Cut(coordinates, []byte(" --y "))
		if !ok {
			return nil, false
		}
		x, xErr := strconv.Atoi(string(xText))
		y, yErr := strconv.Atoi(string(yText))
		if xErr != nil || yErr != nil {
			return nil, false
		}
		steps = append(steps, pointerStep{point: image.Pt(x, y)})
	}
	return steps, hasQuery
}

//nolint:gocyclo // The script loop preserves cancellation, workflow checkpoints and command completion ordering.
func (s *scriptRunner) run(r io.Reader) (runErr error) {
	s.stdinUsed = false
	originalCtx := s.ctx
	privateLifecycle := s.lifecycle == nil
	if privateLifecycle {
		s.lifecycle = workflow.New(s.ctx, "")
	}
	lifecycle := s.lifecycle
	s.ctx = lifecycle.Context()
	defer func() {
		if !s.externalLifecycle {
			runErr = lifecycle.Finish(runErr)
		}
		s.ctx = originalCtx
		s.lifecycle = nil
	}()
	// Install lookahead before the serial scope. Deadline reuse requires
	// the exact batch context so derived operations keep their own lifetime.
	if len(s.x11GeometryHints) != 0 {
		s.x11GeometryLookahead = new(window.X11MoveLookahead)
		s.ctx = window.WithX11MoveLookahead(s.ctx, s.x11GeometryLookahead)
	}
	if privateLifecycle && (contextutil.X11GeometryScript(s.ctx) || contextutil.OutputListStartup(s.ctx) ||
		(s.pointerQueries > 1 || len(s.pointerSteps) > 1) && plainX11Environment() &&
			s.pf.Capability(perfuncted.CapabilityInput).Backend == "*input.XTestBackend") {
		ctx, release := contextutil.WithSerialOperationDeadlines(s.ctx)
		defer release()
		s.ctx = ctx
	} else if !s.externalLifecycle || s.pointerQueries > 0 {
		ctx, release := contextutil.WithRepeatedOperations(s.ctx)
		defer release()
		s.ctx = ctx
	}
	if s.pointerQueries > 0 {
		if privateLifecycle {
			return s.runPointerQueries()
		}
		return workflow.RunRepeated(lifecycle, s.pointerQueries, s.writePointerLocation)
	}
	if len(s.pointerSteps) != 0 {
		input := s.pf.Input().WithContext(s.ctx)
		return writePointerSteps(s.ctx, s.out, s.pointerSteps, input.PointerLocation, input.MouseMove, nil)
	}
	if s.snapshot != nil {
		return workflow.RunSnapshot(s.snapshot, lifecycle, s.exec)
	}
	// Use a single buffered reader for script lines and any subsequent
	// type --stdin payload. A Scanner can prefetch the remaining stdin
	// into its private buffer, leaving io.ReadAll(s.in) with no bytes.
	reader := bufio.NewReaderSize(r, bufio.MaxScanTokenSize)
	if s.scriptFromStdin {
		s.in = reader
	}
	return workflow.Run(reader, lifecycle, s.exec)
}

func (s *scriptRunner) runPointerQueries() error {
	// A private run has no status or pause observer. Keep the cancellation
	// boundary and publish each location before issuing the next query.
	input := s.pf.Input().WithContext(s.ctx)
	return writePointerQueries(s.ctx, s.out, s.pointerQueries, input.PointerLocation)
}

//nolint:gocyclo // The serial X11 fast path owns one transport and its cancel/close policy through the complete batch.
func runHostPointerScript(ctx context.Context, out io.Writer, count int, steps []pointerStep, queriesWithMoves bool) (handled bool, err error) {
	policy := perfuncted.DefaultTimeoutPolicy
	start := contextutil.WithSerialPointerOperations(ctx)
	if count > 0 || queriesWithMoves {
		start = contextutil.WithPointerQueryStartup(start)
	}
	if len(steps) > 0 {
		start = contextutil.WithPointerMoveStartup(start)
	}
	startup, stopStartup := context.WithTimeout(start, policy.Startup)
	backend, openErr := input.OpenRuntimeContext(startup, hostX11InputRuntime(), 0, 0)
	startupErr := contextutil.ErrorWithCause(startup)
	stopStartup()
	if backend != nil {
		defer func() {
			closeErr := backend.Close()
			if handled && closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}()
	}
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		return true, ctxErr
	}
	if startupErr != nil {
		return true, startupErr
	}
	x11, ok := backend.(*input.XTestBackend)
	if !ok || openErr != nil {
		return false, nil
	}
	if os.Getenv("GOMAXPROCS") == "" && runtime.GOMAXPROCS(0) != 1 {
		runtime.GOMAXPROCS(1)
		if !contextutil.ProcessExit(ctx) {
			defer runtime.SetDefaultGOMAXPROCS()
		}
	}
	repeated, release := contextutil.WithSerialOperationDeadlines(ctx)
	defer release()
	read := func() (int, int, error) {
		query, op, _ := contextutil.StartSerialOperationDeadline(repeated, policy.Short)
		defer op.Finish(nil)
		x, y, err := x11.PointerLocation(query)
		if cause := contextutil.ErrorWithCause(query); cause != nil {
			return 0, 0, cause
		}
		if err != nil {
			return 0, 0, &perfuncted.OperationError{
				Capability: perfuncted.CapabilityInput,
				Operation:  "pointer-location",
				Err:        err,
			}
		}
		return x, y, nil
	}
	if len(steps) == 0 {
		return true, writePointerQueries(ctx, out, count, read)
	}
	move := func(x, y int) error {
		query, op, _ := contextutil.StartSerialOperationDeadline(repeated, policy.Short)
		defer op.Finish(nil)
		err := x11.MouseMove(query, x, y)
		if cause := contextutil.ErrorWithCause(query); cause != nil {
			return cause
		}
		if err != nil {
			return &perfuncted.OperationError{Capability: perfuncted.CapabilityInput, Operation: "pointer", Err: err}
		}
		return nil
	}
	moveAndRead := func(x, y int) (int, int, bool, error) {
		query, op, _ := contextutil.StartSerialOperationDeadline(repeated, policy.Short)
		defer op.Finish(nil)
		rootX, rootY, handled, err := x11.TryMoveAndReadPointer(query, x, y)
		if !handled {
			return 0, 0, false, nil
		}
		if cause := contextutil.ErrorWithCause(query); cause != nil {
			return 0, 0, true, cause
		}
		if err != nil {
			return 0, 0, true, &perfuncted.OperationError{Capability: perfuncted.CapabilityInput, Operation: "pointer", Err: err}
		}
		return rootX, rootY, true, nil
	}
	return true, writePointerSteps(ctx, out, steps, read, move, moveAndRead)
}

func writePointerSteps(ctx context.Context, out io.Writer, steps []pointerStep, read func() (int, int, error), move func(int, int) error, moveAndRead func(int, int) (int, int, bool, error)) error {
	var line [42]byte
	// parsePlainPointerSteps accepts exactly one command per physical line.
	for i := 0; i < len(steps); i++ {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		step := steps[i]
		if moveAndRead != nil && !step.query && i+1 < len(steps) && steps[i+1].query {
			x, y, handled, err := moveAndRead(step.point.X, step.point.Y)
			if err != nil {
				return fmt.Errorf("script lines %d-%d: %w", i+1, i+2, err)
			}
			if handled {
				i++
				if err := writePointerCoordinates(out, line[:0], x, y); err != nil {
					return scriptLineError(i+1, err)
				}
				continue
			}
		}
		if step.query {
			x, y, err := read()
			if err != nil {
				return scriptLineError(i+1, err)
			}
			if err := writePointerCoordinates(out, line[:0], x, y); err != nil {
				return scriptLineError(i+1, err)
			}
		} else if err := move(step.point.X, step.point.Y); err != nil {
			return scriptLineError(i+1, err)
		}
	}
	return contextutil.ErrorWithCause(ctx)
}

func writePointerQueries(ctx context.Context, out io.Writer, count int, read func() (int, int, error)) error {
	var line [42]byte
	for range count {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		x, y, err := read()
		if err != nil {
			return err
		}
		if err := writePointerCoordinates(out, line[:0], x, y); err != nil {
			return err
		}
	}
	return contextutil.ErrorWithCause(ctx)
}

func scriptLineError(lineNo int, err error) error {
	return fmt.Errorf("script line %d: %w", lineNo, err)
}

func (s *scriptRunner) exec(lineNo int, toks []string) error {
	if len(toks) == 0 {
		return nil
	}
	// Bind the observation to this step only, including shared CLI resolvers.
	if s.waitedActive != nil {
		parent := s.ctx
		s.ctx = context.WithValue(parent, waitedActiveKey{}, s.waitedActive)
		s.waitedActive = nil
		defer func() { s.ctx = parent }()
	}
	if err := s.dispatch(lineNo, toks); err != nil {
		return scriptLineError(lineNo, err)
	}
	return nil
}

func (s *scriptRunner) session(ctx context.Context) (*perfuncted.Session, error) {
	if s.openPF == nil {
		return s.pf, nil
	}
	var err error
	s.pf, err = s.openPF(ctx)
	s.openPF = nil
	return s.pf, err
}

func scriptSelectFile(tokens []string) bool {
	return len(tokens) > 1 && tokens[0] == "input" && tokens[1] == "select-file"
}

func (s *scriptRunner) dispatch(lineNo int, toks []string) error {
	// Observations and semantic actions cannot confirm which window will
	// receive keyboard input. Keep the pending activation check for them.
	switch toks[0] {
	case "type", "paste", "key":
		return s.execInputType(toks)
	case "launch":
		return s.runScopedCommand(s.launchWindowCmd(), toks[1:])
	case "window":
		return s.execWindow(lineNo, toks[1:])
	case "cursor":
		if len(toks) != 1 {
			return errors.New("cursor takes no arguments")
		}
		if s.checkOnly {
			return nil
		}
		return s.writePointerLocation()
	case "screenshot":
		return s.runScopedCommand(s.screenshotCmd(), toks[1:])
	case "input":
		if scriptSelectFile(toks) {
			return s.runScopedCommand(selectFileCmd(nil, nil, nil, s), toks[2:])
		}
	case "find", "a11y", "wait", "screen":
		return s.execScopedCommand(toks)
	case "output":
		return s.execOutput(toks[1:])
	case "info":
		return s.execInfo(toks[1:])
	}
	s.pendingActivation = nil
	switch toks[0] {
	case "drag":
		return s.execDrag(toks[1:])
	case "scroll":
		return s.execScroll(toks[1:])
	case "move", "click":
		return s.execInputPointer(toks)
	default:
		return fmt.Errorf("unknown command %q", toks[0])
	}
}

//nolint:gocyclo // command dispatch mirrors the window subcommand surface
func (s *scriptRunner) execWindow(
	lineNo int,
	toks []string,
) error {
	if len(toks) == 0 {
		return errors.New("missing window subcommand")
	}
	switch toks[0] {
	case "select", "find", "wait":
		return s.matchWindows(toks[0], toks[1:])
	case "list", "active":
		active, asJSON, err := scriptInventoryFlags("window "+toks[0], toks[1:])
		if err != nil || s.checkOnly {
			return err
		}
		if _, err = s.session(s.ctx); err != nil {
			return err
		}
		if toks[0] == "list" {
			return printWindowInventory(s.ctx, s.pf.Windows(), s.out, active, asJSON)
		}
		if asJSON {
			return printActiveWindowInfo(s.ctx, s.pf, s.out)
		}
		t, err := s.pf.Windows().WithContext(s.ctx).ActiveTitle()
		if err != nil {
			return err
		}
		return writeCLIMessage(s.out, t)
	}
	if !s.checkOnly {
		if _, err := s.session(s.ctx); err != nil {
			return err
		}
	}
	switch toks[0] {
	case "activate", "close", "minimize", "maximize", "fullscreen", "unfullscreen", "restore":
		// Unlike window state changes, moving or resizing a window
		// does not supersede the pending keyboard focus check.
		s.pendingActivation = nil
		if s.kwinActionWorkflow && toks[0] != "activate" {
			selector, _, _, err := parseWindowGeometryArgs(toks[1:], "", "")
			if err != nil {
				return err
			}
			if selector.kind == "id" && exactKWinWindowID(selector.id) {
				handled, err := s.pf.Windows().WithContext(s.ctx).KWinActionScriptByID(selector.id, toks[0])
				if err != nil {
					return err
				}
				if handled {
					return s.syncWindows()
				}
			}
			return s.runSelectedWindowAction(toks[0], selector)
		}
		target, err := s.windowTarget(toks[1:])
		if s.checkOnly {
			return err
		}
		if err != nil {
			return err
		}
		return s.runWindowAction(toks[0], target)
	case "move":
		selector, x, y, err := parseWindowGeometryArgs(toks[1:], "--x", "--y")
		if err != nil {
			return err
		}
		if !x.set && !y.set {
			return errors.New("window move requires --x or --y")
		}
		if s.checkOnly {
			if targetErr := s.checkTarget(selector); targetErr != nil {
				return targetErr
			}
			return window.ValidatePosition(x.value, y.value)
		}
		if s.x11GeometryLookahead != nil {
			s.x11GeometryLookahead.SetNext(s.nextGeometryID(lineNo))
		}
		target, err := s.resolveScriptGeometryWindow(selector, x.set && y.set)
		if err != nil {
			return err
		}
		target = target.WithContext(s.ctx)
		moveX, moveY, err := resolveOmittedWindowCoordinates(s.ctx, target, x.value, y.value, !x.set, !y.set)
		if err != nil {
			return err
		}
		err = target.Move(moveX, moveY)
		if s.x11GeometryLookahead != nil && s.x11GeometryLookahead.Used() && errors.Is(err, sessionwindow.ErrIdentityChanged) {
			// The early read became stale before admission. Repeat both
			// checks only after an explicit pre-mutation identity failure.
			target, err = s.resolveScriptGeometryWindow(selector, true)
			if err == nil {
				target = target.WithContext(s.ctx)
				moveX, moveY, err = resolveOmittedWindowCoordinates(s.ctx, target, x.value, y.value, !x.set, !y.set)
				if err == nil {
					err = target.Move(moveX, moveY)
				}
			}
		}
		if err != nil {
			return err
		}
		return s.syncWindows()
	case "resize":
		selector, w, h, err := parseWindowGeometryArgs(toks[1:], "--w", "--h")
		if err != nil {
			return err
		}
		if !w.set || !h.set {
			return errors.New("window resize requires --w and --h")
		}
		if s.checkOnly {
			if targetErr := s.checkTarget(selector); targetErr != nil {
				return targetErr
			}
			return window.ValidateSize(w.value, h.value)
		}
		if s.x11GeometryLookahead != nil {
			s.x11GeometryLookahead.SetNext(s.nextGeometryID(lineNo))
		}
		target, err := s.resolveScriptGeometryWindow(selector, true)
		if err != nil {
			return err
		}
		err = target.WithContext(s.ctx).Resize(w.value, h.value)
		if s.x11GeometryLookahead != nil && s.x11GeometryLookahead.Used() && errors.Is(err, sessionwindow.ErrIdentityChanged) {
			target, err = s.resolveScriptGeometryWindow(selector, true)
			if err == nil {
				err = target.WithContext(s.ctx).Resize(w.value, h.value)
			}
		}
		if err != nil {
			return err
		}
		return s.syncWindows()
	default:
		return fmt.Errorf("unsupported window subcommand %q", toks[0])
	}
}

func (s *scriptRunner) nextGeometryID(line int) string {
	for len(s.x11GeometryHints) != 0 && int(s.x11GeometryHints[0].after) < line {
		s.x11GeometryHints = s.x11GeometryHints[1:]
	}
	if len(s.x11GeometryHints) != 0 && int(s.x11GeometryHints[0].after) == line {
		return s.x11GeometryHints[0].id
	}
	return ""
}

func parseScriptFlags(flags *pflag.FlagSet, args []string) error {
	flags.SetOutput(io.Discard)
	err := flags.Parse(args)
	// Cobra treats ErrHelp as success, skipping the rest of the script.
	if errors.Is(err, pflag.ErrHelp) {
		return errors.New("help flags are not supported in scripts")
	}
	return err
}

func (s *scriptRunner) matchWindows(action string, args []string) error {
	flags := pflag.NewFlagSet("window "+action, pflag.ContinueOnError)
	addActiveWindowFlag(flags, nil)
	var one, jsonOutput bool
	var waitFlags windowWaitFlags
	if action == "wait" {
		waitFlags.bind(flags)
	}
	if action == "find" {
		flags.BoolVar(&one, "one", false, "")
		flags.BoolVar(&jsonOutput, "json", false, "")
	}
	if err := parseScriptFlags(flags, args); err != nil {
		return err
	}
	matches := withActiveMatch(flags.Args(), flags.Changed("active"))
	if len(matches) == 0 {
		return fmt.Errorf("window %s requires a match spec", action)
	}
	match, err := parseWindowMatchArgs(matches)
	if err != nil {
		return err
	}
	if s.checkOnly {
		switch action {
		case "select":
			s.checkedSelection = true
		case "wait":
			_, _, err = waitFlags.durations()
			return err
		}
		return nil
	}
	if action == "wait" {
		return waitFlags.run(s.ctx, s.out, match, s, nil)
	}
	if _, err = s.session(s.ctx); err != nil {
		return err
	}
	if action == "find" {
		return writeWindowFind(s.ctx, s.pf.Windows(), s.out, match, one, jsonOutput)
	}
	return s.selectWindow(match)
}

func (s *scriptRunner) selectWindow(match window.Match) error {
	target, err := s.pf.Windows().WithContext(s.ctx).Find(match)
	if err != nil {
		return err
	}
	if match.Active != nil && *match.Active {
		if err := checkWaitedActive(s.ctx, target); err != nil {
			return err
		}
	}
	s.selectedWindow = target
	return nil
}

func (s *scriptRunner) windowTarget(args []string) (*perfuncted.Window, error) {
	selector, _, _, err := parseWindowGeometryArgs(args, "", "")
	if err != nil {
		return nil, err
	}
	if s.checkOnly {
		return nil, s.checkTarget(selector)
	}
	return s.resolveScriptWindow(selector)
}

func (s *scriptRunner) checkTarget(selector screenWindowSelector) error {
	if selector.kind == "" && !s.checkedSelection {
		return errors.New("window command requires a window selector or a prior window select")
	}
	return nil
}

func (s *scriptRunner) runSelectedWindowAction(action string, selector screenWindowSelector) error {
	target, err := s.resolveScriptWindow(selector)
	if err != nil {
		return err
	}
	return s.runWindowAction(action, target)
}

func (s *scriptRunner) resolveScriptWindow(selector screenWindowSelector) (*perfuncted.Window, error) {
	if selector.kind != "" {
		return resolveScreenWindow(s.ctx, s.pf.Windows(), selector)
	}
	if s.selectedWindow != nil {
		return s.selectedWindow, nil
	}
	return nil, errors.New("window command requires a window selector or a prior window select")
}

func (s *scriptRunner) resolveScriptGeometryWindow(selector screenWindowSelector, bothAxes bool) (*perfuncted.Window, error) {
	if bothAxes && selector.kind == "id" && !contextutil.X11ActivationLookup(s.ctx) &&
		canonicalX11WindowID(selector.id) &&
		s.pf.Capability(perfuncted.CapabilityWindows).Backend == "*window.X11Backend" {
		// Absolute geometry commands only use the handle's checked identity.
		// The mutation still obtains its own fresh identity and frame evidence.
		return resolveScreenWindow(contextutil.WithX11ActivationLookup(s.ctx), s.pf.Windows(), selector)
	}
	return s.resolveScriptWindow(selector)
}

func (s *scriptRunner) runWindowAction(
	action string,
	target *perfuncted.Window,
) error {
	var err error
	switch action {
	case "activate":
		err = target.WithContext(s.ctx).Activate()
	case "close":
		err = target.WithContext(s.ctx).Close()
	case "minimize":
		err = target.WithContext(s.ctx).Minimize()
	case "maximize":
		err = target.WithContext(s.ctx).Maximize()
	case "fullscreen":
		err = target.WithContext(s.ctx).Fullscreen()
	case "unfullscreen":
		err = target.WithContext(s.ctx).Unfullscreen()
	case "restore":
		err = target.WithContext(s.ctx).Restore()
	default:
		return fmt.Errorf("unknown window action %q", action)
	}
	if err != nil {
		return err
	}
	if err := s.syncWindows(); err != nil {
		return err
	}
	if action == "activate" && (target.CachedInfo().Backend == "sway" ||
		s.pf.Capability(perfuncted.CapabilityWindows).Backend == "*window.X11Backend") {
		s.pendingActivation = target
	}
	return nil
}

type geometryAxis struct {
	value int
	set   bool
}

func scriptWindowSelector(flag, value string, hasValue bool) (screenWindowSelector, error) {
	if flag == "--active" {
		if hasValue && value != "true" {
			return screenWindowSelector{}, errors.New("--active requires true")
		}
		return screenWindowSelector{kind: "active"}, nil
	}
	if strings.TrimSpace(value) == "" {
		return screenWindowSelector{}, fmt.Errorf("%s must be nonempty", flag)
	}
	return screenWindowSelector{kind: flag[2:], title: value, id: value}, nil
}

// Move and resize use the same selector grammar with different axis flags.
func parseWindowGeometryArgs(args []string, firstFlag, secondFlag string) (selector screenWindowSelector, first, second geometryAxis, err error) {
	for i := 0; i < len(args); i++ {
		flag, value, hasValue := strings.Cut(args[i], "=")
		axis := flag != "" && (flag == firstFlag || flag == secondFlag)
		switch flag {
		case "--active", "--id", "--window", "--window-contains":
		default:
			if !axis {
				return selector, geometryAxis{}, geometryAxis{}, fmt.Errorf("unknown window option %q", flag)
			}
		}
		if !hasValue && flag != "--active" {
			i++
			if i == len(args) {
				return selector, geometryAxis{}, geometryAxis{}, fmt.Errorf("%s requires a value", flag)
			}
			value = args[i]
		}
		if axis {
			n, parseErr := strconv.Atoi(value)
			if parseErr != nil {
				return selector, geometryAxis{}, geometryAxis{}, parseErr
			}
			if flag == firstFlag {
				first = geometryAxis{value: n, set: true}
			} else {
				second = geometryAxis{value: n, set: true}
			}
			continue
		}
		if selector.kind != "" {
			return selector, geometryAxis{}, geometryAxis{}, errors.New("multiple window selectors")
		}
		selector, err = scriptWindowSelector(flag, value, hasValue)
		if err != nil {
			return selector, geometryAxis{}, geometryAxis{}, err
		}
	}
	return selector, first, second, nil
}

func (s *scriptRunner) writePointerLocation() error {
	if _, err := s.session(s.ctx); err != nil {
		return err
	}
	x, y, err := s.pf.Input().WithContext(s.ctx).PointerLocation()
	if err != nil {
		return err
	}
	var line [42]byte
	return writePointerCoordinates(s.out, line[:0], x, y)
}

func writePointerCoordinates(out io.Writer, line []byte, x, y int) error {
	output := appendCLIPair(line, x, ',', y)
	_, err := (completeCLIWriter{out}).Write(append(output, '\n'))
	return err
}

func (s *scriptRunner) scopedCommand(name string) *cobra.Command {
	switch name {
	case "screen hash":
		return s.screenHashCmd()
	case "find color":
		return findColorCmd(s.session, s)
	case "find image":
		return findTemplateCmd(s.session, s)
	case "find text":
		return findTextCmd(s.session, defaultTextRecognizer, s)
	case "wait stable":
		return waitStableCmd(nil, nil, s)
	case "wait settle":
		return waitSettleCmd(nil, nil, s)
	case "wait change":
		return waitChangeCmd(nil, nil, s)
	case "wait match":
		return waitMatchCmd(nil, s)
	case "wait hash":
		return waitHashCmd(nil, s)
	case "a11y find":
		return accessibilityFindCmd(nil, nil, s)
	case "a11y wait":
		return accessibilityWaitCmd(nil, nil, s)
	case "a11y action":
		return accessibilityActionCmd(nil, nil, s)
	case "a11y click":
		return semanticActionCmd(nil, nil, false, s)
	case "a11y fill":
		return semanticActionCmd(nil, nil, true, s)
	}
	return nil
}

func (s *scriptRunner) execScopedCommand(toks []string) error {
	if len(toks) < 2 {
		return fmt.Errorf("missing %s subcommand", toks[0])
	}
	name := toks[0] + " " + toks[1]
	cmd := s.scopedCommand(name)
	if cmd == nil {
		if toks[0] == "screen" {
			return fmt.Errorf("unsupported screen subcommand %q", toks[1])
		}
		return fmt.Errorf("unsupported script command %q", name)
	}
	return s.runScopedCommand(cmd, toks[2:])
}

func (s *scriptRunner) runScopedCommand(cmd *cobra.Command, args []string) error {
	cmd.SetContext(s.ctx)
	cmd.SetOut(s.out)
	flags := cmd.Flags()
	if err := parseScriptFlags(flags, args); err != nil {
		var missing *pflag.ValueRequiredError
		if (cmd.Use == "hash" || cmd.Use == "screenshot") && errors.As(err, &missing) {
			return fmt.Errorf("--%s requires a value", missing.GetFlag().Name)
		}
		return err
	}
	if err := cmd.ValidateArgs(flags.Args()); err != nil {
		return err
	}
	if err := cmd.ValidateRequiredFlags(); err != nil {
		return err
	}
	return cmd.RunE(cmd, flags.Args())
}

func (s *scriptRunner) prepareInput() error {
	pf, err := s.session(s.ctx)
	if err != nil {
		return err
	}
	return checkInputSync(pf, s.sync)
}

func (s *scriptRunner) execDrag(args []string) error {
	cmd := dragCmd(func(_ *cobra.Command, d pointerDrag) error {
		if s.checkOnly {
			return nil
		}
		if err := s.prepareInput(); err != nil {
			return err
		}
		return d.apply(s.pf.Input().WithContext(s.ctx))
	})
	if err := parseGestureFlags(cmd.Flags(), args); err != nil {
		return err
	}
	if err := cmd.ValidateRequiredFlags(); err != nil {
		return err
	}
	if err := cmd.RunE(cmd, nil); err != nil {
		return err
	}
	return s.syncInput()
}

func (s *scriptRunner) execScroll(args []string) error {
	if len(args) == 0 {
		return errors.New("scroll requires a direction")
	}
	scroll := scrollOperation(args[0]).scoped
	if scroll == nil {
		return fmt.Errorf("unknown scroll direction %q", args[0])
	}
	clicks := defaultScrollClicks
	if len(args) > 1 {
		if len(args) != 3 || args[1] != "--clicks" {
			return errors.New("expected scroll DIRECTION [--clicks N]")
		}
		if err := (*decimalGeometryValue)(&clicks).Set(args[2]); err != nil {
			return err
		}
	}
	if err := input.ValidateScrollClicks(clicks); err != nil {
		return err
	}
	if s.checkOnly {
		return nil
	}
	if err := s.prepareInput(); err != nil {
		return err
	}
	if err := scroll(s.pf.Input().WithContext(s.ctx), clicks); err != nil {
		return err
	}
	return s.syncInput()
}

func parseGestureFlags(flags *pflag.FlagSet, args []string) error {
	for len(args) > 0 {
		name, ok := strings.CutPrefix(args[0], "--")
		if !ok || flags.Lookup(name) == nil {
			return fmt.Errorf("unknown drag option %q", args[0])
		}
		if flags.Changed(name) || len(args) < 2 {
			return fmt.Errorf("%s requires exactly one value", args[0])
		}
		if err := flags.Set(name, args[1]); err != nil {
			return err
		}
		args = args[2:]
	}
	return nil
}

// Explicit coordinates prevent a typo from silently clicking (0,0).
//
//nolint:gocyclo // Distinct input script grammar, capability and per-action dispatch checks are explicit.
func (s *scriptRunner) execInputPointer(toks []string) error {
	kind := toks[0]
	var x, y int
	button := 1
	const (
		seenX = 1 << iota
		seenY
		seenButton
	)
	seen := 0
	for i := 1; i < len(toks); i++ {
		arg := toks[i]
		var bit int
		switch arg {
		case "--x":
			bit = seenX
		case "--y":
			bit = seenY
		case "--button":
			bit = seenButton
			if kind != "click" {
				return errors.New("--button requires click")
			}
		default:
			return fmt.Errorf("unknown input %s option %q", kind, arg)
		}
		if seen&bit != 0 || i+1 == len(toks) {
			return fmt.Errorf("%s requires exactly one value", arg)
		}
		seen |= bit
		i++
		n, err := strconv.Atoi(toks[i])
		if err != nil {
			return fmt.Errorf("%s: %w", arg, err)
		}
		switch arg {
		case "--x":
			x = n
		case "--y":
			y = n
		case "--button":
			button = n
		}
	}
	if seen&(seenX|seenY) != seenX|seenY {
		return fmt.Errorf("input %s requires --x and --y", kind)
	}
	if button < 1 || button > 3 {
		return fmt.Errorf("unsupported mouse button %d", button)
	}
	if s.checkOnly {
		return nil
	}
	if err := s.prepareInput(); err != nil {
		return err
	}
	bundle := s.pf.Input().WithContext(s.ctx)
	var err error
	if kind == "move" {
		err = bundle.MouseMove(x, y)
	} else {
		err = bundle.Click(x, y, button)
	}
	if err != nil {
		return err
	}
	return s.syncInput()
}

// A payload consumes the entire remaining stream. Reading it again could
// turn an exhausted stream into a request to clear a field or clipboard.
func (s *scriptRunner) claimStdin() error {
	if s.externalLifecycle {
		return errors.New("input --stdin is not available with workflow controls")
	}
	if s.stdinUsed {
		return errors.New("only one script command can read --stdin")
	}
	s.stdinUsed = true
	return nil
}

//nolint:gocyclo // Keep literal versus key-sequence validation, target checks and dispatch boundaries visible together.
func (s *scriptRunner) execInputType(toks []string) error {
	args, terminal := pasteArgs(toks)
	stdin := len(args) == 1 && args[0] == "--stdin"
	switch {
	case stdin:
		if err := s.claimStdin(); err != nil {
			return err
		}
		args = nil
	case len(args) > 0 && args[0] == "--":
		args = args[1:]
	case len(args) > 0 && args[0] != "-" && strings.HasPrefix(args[0], "-"):
		return fmt.Errorf("unsupported %s option %q; use -- before literal text", toks[0], args[0])
	}
	if s.checkOnly && stdin && !s.scriptFromStdin {
		return nil
	}
	// A failed session must not consume a pending stdin payload.
	if stdin && !s.checkOnly {
		if _, err := s.session(s.ctx); err != nil {
			return err
		}
	}
	text, err := readKeyboardText(s.ctx, s.in, args, stdin)
	if err != nil {
		return fmt.Errorf("%s: %w", toks[0], err)
	}
	keys := toks[0] == "key"
	if keys && s.externalLifecycle {
		if err := input.ValidateWorkflowKeySend(s.ctx, text); err != nil {
			return fmt.Errorf("workflow input is not safe for interruption: %w", err)
		}
	} else if keys {
		if err := input.ValidateKeySequence(s.ctx, text); err != nil {
			return err
		}
	}
	if s.checkOnly {
		return nil
	}
	if err := s.prepareInput(); err != nil {
		return err
	}
	var activation *perfuncted.Window
	if (s.pendingActivation != nil || waitedActive(s.ctx) != nil) && (text != "" || toks[0] == "paste") {
		// Activation can be asynchronous or focus can change before input.
		// An empty paste still sends a shortcut, unlike empty type and key.
		target, err := s.activeInputTarget(s.ctx, s.pf.Windows())
		s.pendingActivation = nil
		if err != nil {
			return err
		}
		activation = target
	}
	if keys {
		if err := s.pf.Input().WithContext(s.ctx).SendKeys(text); err != nil {
			return err
		}
	} else if toks[0] == "paste" {
		if err := pasteText(s.ctx, s.pf, text, terminal, activation); err != nil {
			return err
		}
	} else if err := s.pf.Input().WithContext(s.ctx).Type(text); err != nil {
		return err
	}
	return keyboardSyncResult(s.syncInput(), toks[0] == "paste" || text != "")
}

func (s *scriptRunner) syncInput() error {
	if !s.sync {
		return nil
	}
	return s.pf.Input().WithContext(s.ctx).Sync()
}

func (s *scriptRunner) syncWindows() error {
	if !s.sync {
		return nil
	}
	return s.pf.Windows().WithContext(s.ctx).Sync()
}

type scriptCaptureFlags struct {
	monitorWindowFlags
	rect image.Rectangle
}

func (f *scriptCaptureFlags) bind(cmd *cobra.Command) {
	f.monitorWindowFlags.bind(cmd)
	// Validate each occurrence before a later value can replace it.
	cmd.Flags().Func("rect", "", func(value string) error {
		var err error
		f.rect, err = parseRect(value)
		return err
	})
}

func (s *scriptRunner) screenHashCmd() *cobra.Command {
	var path string
	var target scriptCaptureFlags
	cmd := &cobra.Command{Use: "hash", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		selector, hasWindow, err := parseScreenWindowSelector(cmd, target.id, target.pid, "")
		if err != nil {
			return err
		}
		if hasWindow && path != "" {
			return errors.New("--image cannot be combined with a window selector")
		}
		if s.checkOnly {
			return nil
		}
		if path != "" {
			return writePNGHash(s.ctx, nil, s.out, path, target.rect)
		}
		pf, err := s.session(s.ctx)
		if err != nil {
			return err
		}
		if hasWindow {
			return writeWindowHashFromSession(s.ctx, s.out, pf, selector, windowHash)
		}
		h, err := pf.Screen().WithContext(s.ctx).GrabRegionHash(target.rect)
		if err != nil {
			return err
		}
		return writeCLIOutput(s.out, "0x%08x\n", h)
	}}
	target.bind(cmd)
	cmd.Flags().Func("image", "", func(value string) error {
		if value == "" || value == "-" {
			return errors.New("--image requires a PNG file in scripts")
		}
		path = value
		return nil
	})
	return cmd
}

func (s *scriptRunner) screenshotCmd() *cobra.Command {
	var target scriptCaptureFlags
	cmd := &cobra.Command{Use: "screenshot", Args: cobra.NoArgs}
	target.bind(cmd)
	flags := cmd.Flags()
	flags.BoolFunc("background", "", func(value string) error {
		if value != "true" {
			return errors.New("--background requires true")
		}
		return nil
	})
	out := "/tmp/pf-grab.png"
	flags.Func("out", "", func(value string) error {
		// A missing path must not turn a selector into a filename and capture the desktop.
		if value == "" {
			return errors.New("--out requires a value")
		}
		switch flag, _, _ := strings.Cut(value, "="); flag {
		case "--active", "--rect", "--out", "--window", "--window-contains", "--id", "--pid", "--background", "--metadata", "--help", "-h":
			return errors.New("--out requires a value (use ./ before a filename that matches a flag)")
		}
		out = value
		return nil
	})
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if flags.ArgsLenAtDash() >= 0 {
			return errors.New("unexpected screenshot argument")
		}
		selector, hasWindow, err := parseScreenWindowSelector(cmd, target.id, target.pid, "")
		if err != nil {
			return err
		}
		background := flags.Changed("background")
		if background && !target.rect.Empty() {
			return errors.New("--rect cannot be combined with --background")
		}
		if background && !hasWindow && s.selectedWindow == nil {
			if err := s.checkTarget(selector); err != nil {
				return err
			}
		}
		if s.checkOnly {
			return nil
		}
		return s.writeScreenshot(out, target.rect, selector, background)
	}
	return cmd
}

func (s *scriptRunner) writeScreenshot(out string, rect image.Rectangle, selector screenWindowSelector, background bool) error {
	if out == "-" {
		if err := refuseBinaryTerminal(s.out); err != nil {
			return err
		}
	}
	if _, err := s.session(s.ctx); err != nil {
		return err
	}
	screen := s.pf.Screen().WithContext(s.ctx)
	if selector.kind != "" || background {
		target, err := s.resolveScriptWindow(selector)
		if err != nil {
			return err
		}
		frame, err := captureScreenshotWindow(screen, target, out, background)
		if err != nil || out != "-" {
			return err
		}
		return capture.EncodePNG(s.ctx, s.out, frame.Image)
	}
	return captureRegionPNG(s.ctx, s.pf, rect, out, s.out)
}

func scriptInventoryFlags(command string, args []string) (active, asJSON bool, err error) {
	for _, arg := range args {
		switch {
		case arg == "--json" && !asJSON:
			asJSON = true
		case command == "window list" && arg == "--active" && !active:
			active = true
		default:
			return false, false, fmt.Errorf("%s takes no arguments", command)
		}
	}
	return active, asJSON, nil
}

func (s *scriptRunner) execOutput(toks []string) error {
	if len(toks) == 0 || toks[0] != "list" {
		return errors.New("unsupported output subcommand")
	}
	_, asJSON, err := scriptInventoryFlags("output list", toks[1:])
	if err != nil || s.checkOnly {
		return err
	}
	if _, err = s.session(s.ctx); err != nil {
		return err
	}
	rows := contextutil.OutputListBuffer[output.Info](s.ctx)
	if rows != nil {
		rows.Unchanged = false
	}
	wins, err := s.pf.Outputs().WithContext(s.ctx).List()
	if err != nil {
		return err
	}
	if asJSON {
		// A changed inventory invalidates the previously formatted plain rows.
		s.outputLines = s.outputLines[:0]
		return writeOutputList(s.out, "json", wins)
	}
	if rows != nil && rows.Unchanged && len(s.outputLines) > 0 {
		_, err = (completeCLIWriter{s.out}).Write(s.outputLines)
		return err
	}
	return s.outputLines.write(s.out, wins, true)
}

func (s *scriptRunner) execInfo(toks []string) error {
	if len(toks) != 0 {
		return errors.New("info takes no arguments")
	}
	if s.checkOnly {
		return nil
	}
	pf, err := s.session(s.ctx)
	if err != nil {
		return err
	}
	report, err := buildInfoReport(s.ctx, pf)
	if err != nil {
		return err
	}
	enc := newCLIJSONEncoder(s.out)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

type infoReport struct {
	Compositor   string                     `json:"compositor"`
	Target       string                     `json:"target"`
	Environment  map[string]string          `json:"environment"`
	Probes       map[string][]probe.Result  `json:"probes"`
	Capabilities map[string]capabilityEntry `json:"capabilities"`
}

type capabilityEntry struct {
	Requested  bool     `json:"requested"`
	Required   bool     `json:"required"`
	Supported  bool     `json:"supported"`
	Backend    string   `json:"backend,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Operations []string `json:"operations,omitempty"`
}

func buildInfoReport(ctx context.Context, session *perfuncted.Session) (infoReport, error) {
	sessionEnv := session.Env()
	runtime := env.FromEnviron(sessionEnv)
	envVars := diagnostic.Environment(sessionEnv)
	kind, probes, err := diagnostic.ProbeDesktop(ctx, runtime)
	if err != nil {
		return infoReport{}, err
	}
	compositorName := kind.String()
	if runtime.Display() == "" && runtime.Get("WAYLAND_DISPLAY") == "" {
		compositorName = "none"
	}
	caps := map[string]capabilityEntry{}
	redact := diagnostic.RoutingRedactor(sessionEnv)

	for _, status := range session.Capabilities() {
		reason := ""
		if status.Failure != nil {
			reason = redact(status.Failure.Error())
		}
		entry := capabilityEntry{
			Requested:  status.Requested,
			Required:   status.Required,
			Supported:  status.Available,
			Backend:    status.Backend,
			Reason:     reason,
			Operations: status.Operations,
		}
		// The backend can connect before the registry can serve requests.
		if status.Capability == perfuncted.CapabilityAccessibility && entry.Supported && runtime.Get("DBUS_SESSION_BUS_ADDRESS") != "" {
			probeCtx, cancel := dbusutil.ProbeContext(ctx)
			err := accessibility.ProbeRegistryContext(probeCtx, runtime)
			cancel()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return infoReport{}, ctxErr
			}
			if err != nil {
				entry.Supported = false
				entry.Operations = nil
				entry.Reason = "could not verify the AT-SPI desktop registry on the target accessibility bus"
			}
		}
		caps[string(status.Capability)] = entry
	}
	return infoReport{
		Compositor:   compositorName,
		Target:       string(session.Target().Kind()),
		Environment:  envVars,
		Probes:       probes,
		Capabilities: caps,
	}, nil
}
