// cmd/pf is a thin CLI wrapper over the perfuncted library.
// Each command group maps to a bundle (Screen, Input, Window); subcommands
// map to bundle methods. All backend setup — including nested-session detection
// — flows through perfuncted.Open(), keeping the CLI and library in sync.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

type cliConfig struct {
	nested                  bool
	traceActions            bool
	traceDelay              time.Duration
	sync                    bool
	inputBackend            string
	rememberInputPermission bool
	pointerInput            bool
	directPointerScript     bool
	required                []perfuncted.Capability
	optional                []perfuncted.Capability
}

type sessionOpener func(context.Context) (*perfuncted.Session, error)

type cliOpenFactory func(*cliConfig) sessionOpener

// Coordinate and dimension messages are single writes, even with a prefix.
func appendCLIPair(line []byte, a int, separator byte, b int) []byte {
	line = strconv.AppendInt(line, int64(a), 10)
	return strconv.AppendInt(append(line, separator), int64(b), 10)
}

func writeCLIPair(out io.Writer, line []byte, a int, separator byte, b int) error {
	line = append(appendCLIPair(line, a, separator, b), '\n')
	return writeCLILine(out, line)
}

func writeCLILine(out io.Writer, line []byte) error {
	// File.Write reports short writes itself and does not retain the buffer.
	if f, ok := out.(*os.File); ok {
		_, err := f.Write(line)
		return err
	}
	_, err := (completeCLIWriter{out}).Write(bytes.Clone(line))
	return err
}

func writeCLIOutput(w io.Writer, format string, args ...any) error {
	_, err := fmt.Fprintf(completeCLIWriter{w}, format, args...)
	return err
}

func writeCLIOutputContext(ctx context.Context, out io.Writer, format string, args ...any) error {
	out, closeOutput, err := cancellableOutput(ctx, out)
	if err != nil {
		return err
	}
	defer closeOutput()
	if err := writeCLIOutput(out, format, args...); err != nil {
		return errors.Join(err, contextutil.ErrorWithCause(ctx))
	}
	return nil
}

// Diagnostics can be written after cancellation. Bound each pipe write
// independently so a stalled reader cannot hold up shutdown.
type diagnosticWriter struct{ out io.Writer }

func (w diagnosticWriter) Write(data []byte) (int, error) {
	pipe, err := openOutputPipe(w.out)
	if err != nil {
		file, ok := w.out.(*os.File)
		if !ok {
			return 0, err
		}
		return writeInheritedDiagnostic(file, data)
	}
	if pipe == nil {
		return w.out.Write(data)
	}
	defer pipe.Close()
	return deadlinePipe{file: pipe}.Write(data)
}

// An inherited pipe can remain writable when procfs cannot reopen it.
// Splice from a private pipe to request nonblocking writes without changing
// the inherited descriptor or racing another writer after a readiness check.
func writeInheritedDiagnostic(file *os.File, data []byte) (int, error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var written int
	if controlErr := raw.Control(func(fd uintptr) {
		written, err = spliceDiagnostic(fd, data)
	}); controlErr != nil {
		return 0, controlErr
	}
	return written, err
}

func spliceDiagnostic(fd uintptr, data []byte) (int, error) {
	flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
	if err != nil {
		return 0, err
	}
	// Splice preserves the source pipe's packet boundaries.
	var fds [2]int
	if pipeErr := unix.Pipe2(fds[:], unix.O_CLOEXEC|unix.O_NONBLOCK|flags&unix.O_DIRECT); pipeErr != nil {
		return 0, pipeErr
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])
	n, err := unix.Write(fds[1], data)
	if err != nil || n == 0 {
		return 0, err
	}
	moved, err := unix.Splice(fds[0], nil, int(fd), nil, n, unix.SPLICE_F_NONBLOCK)
	if err != nil {
		return 0, err
	}
	if int(moved) != len(data) {
		return int(moved), io.ErrShortWrite
	}
	return int(moved), nil
}

func writeCLIMessage(w io.Writer, args ...any) error {
	_, err := fmt.Fprintln(completeCLIWriter{w}, args...)
	return err
}

func newCLIJSONEncoder(w io.Writer) *json.Encoder {
	return json.NewEncoder(completeCLIWriter{w})
}

// Command output must report incomplete records as a write failure.
type completeCLIWriter struct{ io.Writer }

func (w completeCLIWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	if err == nil && n != len(data) {
		return n, io.ErrShortWrite
	}
	return n, err
}

func defaultOpenPFFactory(cfg *cliConfig) sessionOpener {
	return func(ctx context.Context) (*perfuncted.Session, error) {
		opts := make([]perfuncted.Option, 0, 10)
		opts = append(opts, perfuncted.WithStartupContext(ctx), perfuncted.Optional())
		if cfg.nested {
			opts = append(opts, perfuncted.WithNested(perfuncted.SessionConfig{}))
		}
		if len(cfg.required) > 0 {
			opts = append(opts, perfuncted.Require(cfg.required...))
		}
		optional := cfg.optional
		if cfg.inputBackend == "remote-desktop" {
			// Portal input is required by definition and must not also be
			// requested as optional by broad info/diagnostic commands.
			optional = make([]perfuncted.Capability, 0, len(cfg.optional))
			for _, cap := range cfg.optional {
				if cap != perfuncted.CapabilityInput {
					optional = append(optional, cap)
				}
			}
		}
		if len(optional) > 0 {
			opts = append(opts, perfuncted.Optional(optional...))
		}
		if cfg.traceActions || cfg.traceDelay > 0 {
			opts = append(opts, perfuncted.WithTrace(true), perfuncted.WithTraceOut(os.Stderr))
		}
		if cfg.traceDelay > 0 {
			opts = append(opts, perfuncted.WithTraceDelay(cfg.traceDelay))
		}
		if cfg.pointerInput {
			opts = append(opts, perfuncted.WithPointerInputStartup())
		}
		switch cfg.inputBackend {
		case "", "auto":
			if cfg.rememberInputPermission {
				return nil, fmt.Errorf("--remember-input-permission requires --input-backend remote-desktop")
			}
		case "remote-desktop":
			opts = append(opts, perfuncted.WithRemoteDesktopInput(input.RemoteDesktopOptions{PersistPermission: cfg.rememberInputPermission}))
		default:
			return nil, fmt.Errorf("unknown --input-backend %q (supported: auto, remote-desktop)", cfg.inputBackend)
		}
		return perfuncted.Open(opts...) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	}
}

func openRequired(
	factory cliOpenFactory,
	cfg *cliConfig,
	capabilities ...perfuncted.Capability,
) sessionOpener {
	return func(ctx context.Context) (*perfuncted.Session, error) {
		scoped := *cfg
		scoped.required = append([]perfuncted.Capability(nil), capabilities...)
		scoped.optional = nil
		return factory(&scoped)(ctx)
	}
}

// openRequiredOptional probes one additional capability alongside the required ones.
func openRequiredOptional(
	factory cliOpenFactory,
	cfg *cliConfig,
	optional perfuncted.Capability,
	required ...perfuncted.Capability,
) sessionOpener {
	return func(ctx context.Context) (*perfuncted.Session, error) {
		scoped := *cfg
		scoped.required = required
		scoped.optional = []perfuncted.Capability{optional}
		return factory(&scoped)(ctx)
	}
}

func openOptional(
	factory cliOpenFactory,
	cfg *cliConfig,
	capabilities ...perfuncted.Capability,
) sessionOpener {
	return func(ctx context.Context) (*perfuncted.Session, error) {
		scoped := *cfg
		scoped.required = nil
		scoped.optional = append([]perfuncted.Capability(nil), capabilities...)
		return factory(&scoped)(ctx)
	}
}

func openAllOptional(factory cliOpenFactory, cfg *cliConfig) sessionOpener {
	return openOptional(factory, cfg,
		perfuncted.CapabilityScreen,
		perfuncted.CapabilityInput,
		perfuncted.CapabilityWindows,
		perfuncted.CapabilityOutputs,
		perfuncted.CapabilityClipboard,
		perfuncted.CapabilityAccessibility,
	)
}

func newRootCmd(openPFFactory cliOpenFactory) *cobra.Command {
	return newRootCmdForGroup(openPFFactory, "")
}

// Keep the configuration local when an exact command only checks tracing.
func cliEnvironmentConfig() *cliConfig {
	actions, delay := traceEnvironment()
	return &cliConfig{traceActions: actions, traceDelay: delay}
}

func traceEnvironment() (bool, time.Duration) {
	actions := envBool(os.Getenv("PF_TRACE_ACTIONS"))
	if raw := os.Getenv("PF_TRACE_DELAY"); raw != "" {
		if delay, err := time.ParseDuration(raw); err == nil && delay > 0 {
			return actions, delay
		}
	}
	return actions, 0
}

// newRootCmdForGroup builds the same command tree for the selected exact
// command path without allocating unrelated command flags. Discovery,
// root help, completion, documentation and ambiguous invocations use the full tree.
func newRootCmdForGroup(openPFFactory cliOpenFactory, group string) *cobra.Command {
	cfg := cliEnvironmentConfig()

	root := &cobra.Command{
		Use:               "pf",
		Short:             "perfuncted — screen automation CLI",
		DisableAutoGenTag: true,
		SilenceUsage:      true,
		SilenceErrors:     true,
	}
	// Shell completion requests always use the full command tree.
	root.CompletionOptions.DisableDefaultCmd = group != ""
	root.PersistentFlags().BoolVar(&cfg.nested, "nested", false,
		"start and target a new nested Wayland session")
	root.PersistentFlags().BoolVar(&cfg.traceActions, "trace-actions", cfg.traceActions,
		"print each API action to stderr as it runs")
	root.PersistentFlags().DurationVar(&cfg.traceDelay, "trace-delay", cfg.traceDelay,
		"pause after each trace entry until the delay expires or the action is canceled")
	root.PersistentFlags().BoolVar(&cfg.sync, "sync", false,
		"sync after observable mutating commands when supported")
	root.PersistentFlags().StringVar(&cfg.inputBackend, "input-backend", "auto", "input backend: auto or remote-desktop (authorized Wayland portal/EIS)")
	root.PersistentFlags().BoolVar(&cfg.rememberInputPermission, "remember-input-permission", false, "request persistent authorization for remote-desktop input")

	screenOpen := openRequired(
		openPFFactory,
		cfg,
		perfuncted.CapabilityScreen,
	)
	screenWindowOpen := openRequired(
		openPFFactory,
		cfg,
		perfuncted.CapabilityScreen,
		perfuncted.CapabilityWindows,
	)
	inputWindowOpen := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput, perfuncted.CapabilityWindows)
	inputOutputOpen := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput, perfuncted.CapabilityOutputs)
	inputDialogOpen := openRequiredOptional(openPFFactory, cfg, perfuncted.CapabilityClipboard, perfuncted.CapabilityInput, perfuncted.CapabilityWindows)
	inputObserverOpen := openRequired(openPFFactory, cfg, perfuncted.CapabilityInputObservation)
	inputOpen := openRequired(
		openPFFactory,
		cfg,
		perfuncted.CapabilityInput,
	)
	windowOpen := openRequired(
		openPFFactory,
		cfg,
		perfuncted.CapabilityWindows,
	)
	outputOpen := openRequired(
		openPFFactory,
		cfg,
		perfuncted.CapabilityOutputs,
	)
	clipboardOpen := openRequired(
		openPFFactory,
		cfg,
		perfuncted.CapabilityClipboard,
	)
	accessibilityOpen := openRequired(
		openPFFactory,
		cfg,
		perfuncted.CapabilityAccessibility,
	)
	accessibilityWindowOpen := openRequired(
		openPFFactory,
		cfg,
		perfuncted.CapabilityAccessibility,
		perfuncted.CapabilityWindows,
	)
	allOpen := openAllOptional(openPFFactory, cfg)
	add := func(name string, build func() *cobra.Command) {
		if group == "" || group == name {
			root.AddCommand(build())
		}
	}
	add("screen", func() *cobra.Command {
		return screenCmd(screenOpen, openRequiredOptional(openPFFactory, cfg, perfuncted.CapabilityOutputs, perfuncted.CapabilityScreen), screenWindowOpen, openOptional(openPFFactory, cfg, perfuncted.CapabilityScreen))
	})
	add("cursor", func() *cobra.Command { return inputLocationCmd(inputOpen, inputWindowOpen, windowOpen) })
	pointerOpen := func(ctx context.Context) (*perfuncted.Session, error) {
		scoped := *cfg
		scoped.pointerInput = true
		return openRequired(openPFFactory, &scoped, perfuncted.CapabilityInput)(ctx)
	}
	// The pointer must be sampled before a portal can move it.
	lookup := func(ctx context.Context) (*perfuncted.Session, error) {
		scoped := *cfg
		scoped.inputBackend, scoped.rememberInputPermission = "", false
		return openRequired(openPFFactory, &scoped, perfuncted.CapabilityWindows)(ctx)
	}
	switch {
	case group == "scroll":
		root.AddCommand(scrollCmd(inputActionOpener(pointerOpen, cfg), cfg))
	case group != "cursor" && group != "key" && isInputCommandGroup(group):
		commands := inputCmd(inputOpen, cfg, inputWindowOpen, inputOutputOpen, inputDialogOpen, inputObserverOpen, pointerOpen)
		for _, command := range commands.Commands() {
			if command.Name() != "cursor" && (group == "" || group == command.Name()) {
				commands.RemoveCommand(command)
				root.AddCommand(command)
			}
		}
	}
	add("key", func() *cobra.Command {
		return keyboardTextCmd(inputActionOpener(inputOpen, cfg), inputActionOpener(inputWindowOpen, cfg), lookup, inputCommandSync(cfg), true)
	})
	add("type", func() *cobra.Command {
		return keyboardTextCmd(inputActionOpener(inputOpen, cfg), inputActionOpener(inputWindowOpen, cfg), nil, inputCommandSync(cfg), false)
	})
	add("paste", func() *cobra.Command {
		open := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput, perfuncted.CapabilityClipboard)
		guarded := openRequired(openPFFactory, cfg, perfuncted.CapabilityInput, perfuncted.CapabilityClipboard, perfuncted.CapabilityWindows)
		return inputPasteCmd(inputActionOpener(open, cfg), inputActionOpener(guarded, cfg), cfg)
	})
	if name, ok := strings.CutPrefix(group, "window "); ok {
		root.AddCommand(windowCmdForOperation(windowOpen, cfg, name))
	}
	add("window", func() *cobra.Command {
		cmd := windowCmd(windowOpen, cfg)
		cmd.AddCommand(windowUnderPointerCmd(lookup))
		return cmd
	})
	add("launch", func() *cobra.Command { return windowLaunchCmd(windowOpen, cfg, startWindowProcess) })
	add("desktop", func() *cobra.Command { return desktopCmd(windowOpen) })
	add("output", func() *cobra.Command { return outputCmd(outputOpen) })
	add("screenshot", func() *cobra.Command { return screenshotCmd(screenOpen, screenWindowOpen) })
	add("wait", func() *cobra.Command { return visualWaitCmd(screenOpen, screenWindowOpen) })
	add("find", func() *cobra.Command { return findCmd(screenOpen) })
	add("run", func() *cobra.Command {
		return runCmd(allOpen, cfg, scriptOpeners{
			input:  inputOpen,
			window: openOptional(openPFFactory, cfg, perfuncted.CapabilityWindows),
			output: openOptional(openPFFactory, cfg, perfuncted.CapabilityOutputs),
			paste:  openOptional(openPFFactory, cfg, perfuncted.CapabilityInput, perfuncted.CapabilityClipboard),
		})
	})
	add("workflow", workflowCmd)
	add("clipboard", func() *cobra.Command { return clipboardCmd(clipboardOpen) })
	if group == "a11y find" {
		root.AddCommand(accessibilityFindGroup(accessibilityOpen, accessibilityWindowOpen))
	}
	add("a11y", func() *cobra.Command { return accessibilityCmd(accessibilityOpen, accessibilityWindowOpen) })
	add("info", func() *cobra.Command { return infoCmd(allOpen) })
	add("session", sessionCmd)
	add("docs", func() *cobra.Command { return docsCmd(root) })
	add("version", versionCmd)
	add("update", updateCmd)
	requireKnownSubcommands(root)
	return root
}

// Cobra shows help and succeeds for an unknown operand on a non-runnable
// command group. Keep bare group help, but fail on removed or mistyped commands.
func requireKnownSubcommands(parent *cobra.Command) {
	for _, command := range parent.Commands() {
		if !command.HasSubCommands() {
			continue
		}
		if !command.Runnable() {
			command.Args = cobra.NoArgs
			command.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
		}
		requireKnownSubcommands(command)
	}
}

func envBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func isInputCommandGroup(group string) bool {
	switch group {
	case "", "input", "key", "move", "click", "drag", "scroll", "cursor":
		return true
	default:
		return false
	}
}
