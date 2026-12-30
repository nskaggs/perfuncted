package main

import (
	"github.com/nskaggs/perfuncted/v2/internal/sessionregistry"

	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	diagnostic "github.com/nskaggs/perfuncted/v2/internal/diagnostic"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"github.com/spf13/cobra"
)

func docsCmd(root *cobra.Command) *cobra.Command {
	var dirFlag string
	cmd := &cobra.Command{
		Use:   "docs",
		Short: "Generate markdown documentation for the CLI",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := os.MkdirAll(dirFlag, 0755); err != nil {
				return err
			}
			if err := writeCommandMarkdownTree(root, dirFlag); err != nil {
				return err
			}
			if _, err := os.Stat("/.flatpak-info"); err == nil {
				if err := writeCLIOutput(cmd.ErrOrStderr(), "Flatpak sandbox: generated files are private unless the destination directory was explicitly shared.\n"); err != nil {
					return err
				}
			}
			return writeCLIOutput(cmd.OutOrStdout(), "Documentation generated in %s\n", dirFlag)
		},
	}
	cmd.Flags().StringVarP(&dirFlag, "dir", "d", "./docs-cli", "directory to write markdown files")
	return cmd
}

// ── version ─────────────────────────────────────────────────────────────────────────

// reportedVersion preserves an explicit release stamp, or uses the module
// version embedded by `go install ...@version`. Local builds have no published
// version, but must never print an empty one.
func reportedVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		return resolveVersion("", info.Main.Version)
	}
	return "unknown"
}

func resolveVersion(stamped, moduleVersion string) string {
	if stamped != "" {
		return stamped
	}
	if len(moduleVersion) > 1 && moduleVersion[0] == 'v' && moduleVersion[1] >= '0' && moduleVersion[1] <= '9' {
		return moduleVersion[1:]
	}
	return "unknown"
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeVersion(cmd.OutOrStdout())
		},
	}
}

func writeVersion(out io.Writer) error {
	return writeCLIOutput(out, "pf %s\n  commit:  %s\n  date:    %s\n  builtBy: %s\n", reportedVersion(), commit, date, builtBy)
}

// ── info ────────────────────────────────────────────────────────────────────────────

func infoCmd(
	openPF sessionOpener,
) *cobra.Command {
	var outputFlagJSON bool
	cmd := &cobra.Command{
		Use:     "info",
		Short:   "Display resolved capabilities for this environment",
		Long:    "Display resolved capabilities for this environment. With --input-backend remote-desktop, establish an authorized portal session and list the operations that its EIS devices make available.",
		Example: "  pf info\n  pf --input-backend remote-desktop info --json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mode := cliOutputMode(outputFlagJSON)
			session, err := openPF(withCLIClipboardOwner(cmd.Context()))
			if err != nil {
				return err
			}
			report, err := buildInfoReport(cmd.Context(), session)
			var statuses []perfuncted.CapabilityStatus
			if err == nil && mode != outputModeJSON {
				statuses = session.Capabilities()
			}
			closeErr := session.Close()
			if err != nil {
				return errors.Join(err, closeErr)
			}
			if mode == outputModeJSON {
				enc := newCLIJSONEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return errors.Join(enc.Encode(report), closeErr)
			}
			return errors.Join(writeInfoPlain(cmd.OutOrStdout(), statuses, report), closeErr)
		},
	}
	addJSONFlag(cmd, &outputFlagJSON)
	return cmd
}

// inputBackendWarning does not mistake XTest's available connection to an
// XWayland server for native Wayland desktop control.
func inputBackendWarning(report infoReport) string {
	entry := report.Capabilities["input"]
	if strings.Contains(strings.ToLower(report.Compositor), "wayland") {
		if strings.Contains(entry.Backend, "XTestBackend") {
			return "XTest controls X11/XWayland windows, NOT native Wayland windows; use --input-backend remote-desktop for authorized compositor-wide input"
		}
		if !entry.Supported {
			return "native Wayland input is unavailable in this session; Flatpak may filter privileged compositor input. Where supported, use --input-backend remote-desktop and grant explicit portal authorization"
		}
	}
	return ""
}

func writeInfoPlain(out io.Writer, statuses []perfuncted.CapabilityStatus, report infoReport) error {
	if err := writeCLIMessage(out, "── Environment ────────────────────────────────────"); err != nil {
		return err
	}
	if err := writeInfoEnvironment(out, report); err != nil {
		return err
	}
	if err := writeCLIMessage(out, "\n── Capabilities ────────────────────────────────────"); err != nil {
		return err
	}
	if err := writeInfoCapabilities(out, statuses, report); err != nil {
		return err
	}
	if report.Capabilities["screen"].Backend == "*screen.PortalDBusBackend" {
		if err := writeCLIMessage(out, "  Screenshot portal detected. Run `pf screenshot --out screenshot.png` and respond to any desktop consent prompt."); err != nil {
			return err
		}
	}
	if warning := screenBackendLimitation(report); warning != "" {
		if err := writeCLIOutput(out, "  WARNING: %s\n", warning); err != nil {
			return err
		}
	}
	if warning := inputBackendWarning(report); warning != "" {
		return writeCLIOutput(out, "  WARNING: %s\n", warning)
	}
	return nil
}

func screenBackendLimitation(report infoReport) string {
	status := report.Capabilities["screen"]
	if !status.Supported {
		return ""
	}
	var backend string
	switch status.Backend {
	case "*screen.WlrScreencopyBackend":
		backend = "wlr-screencopy"
	case "*screen.ExtCaptureBackend":
		backend = "ext-image-copy-capture"
	default:
		return ""
	}
	for _, result := range report.Probes["screen"] {
		if result.Name == backend && result.Available {
			return result.Limitation
		}
	}
	return ""
}

func writeInfoEnvironment(out io.Writer, report infoReport) error {
	if err := writeCLIOutput(out, "  Target:           %s\n", report.Target); err != nil {
		return err
	}
	if err := writeCLIOutput(out, "  Compositor:       %s\n", report.Compositor); err != nil {
		return err
	}
	for _, key := range []string{
		"WAYLAND_DISPLAY",
		"DISPLAY",
		"XDG_CURRENT_DESKTOP",
		"XDG_RUNTIME_DIR",
	} {
		value := report.Environment[key]
		if value == "" {
			continue
		}
		if err := writeCLIOutput(out, "  %-18s %s\n", key+":", value); err != nil {
			return err
		}
	}
	return nil
}

func writeInfoCapabilities(out io.Writer, statuses []perfuncted.CapabilityStatus, report infoReport) error {
	for _, status := range statuses {
		entry := report.Capabilities[string(status.Capability)]
		if !entry.Requested {
			if err := writeCLIOutput(out, "  [?] %-10s not probed\n", status.Capability); err != nil {
				return err
			}
			continue
		}
		marker := "[ ]"
		if entry.Supported {
			marker = "[✓]"
		}
		if err := writeCLIOutput(
			out,
			"  %s %-10s backend=%s operations=%s",
			marker,
			status.Capability,
			entry.Backend,
			strings.Join(entry.Operations, ","),
		); err != nil {
			return err
		}
		if entry.Reason != "" {
			if err := writeCLIOutput(out, " failure=%s", entry.Reason); err != nil {
				return err
			}
		}
		if err := writeCLIMessage(out); err != nil {
			return err
		}
	}
	return nil
}

// ── session ───────────────────────────────────────────────────────────────────────────

func sessionCmd() *cobra.Command {
	return sessionCmdWithCleaner(perfuncted.CleanupStaleSessionsContext)
}

func sessionCmdWithCleaner(cleanStaleSessions func(context.Context, time.Duration) error) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "session",
		Short: "Session diagnostics and utilities",
	}
	cmd.AddCommand(
		sessionTypeCmd(),
		sessionCheckCmd(),
		sessionStartCmd(),
		sessionCleanupCmd(cleanStaleSessions),
	)
	cmd.AddCommand(namedCommands()...)
	return cmd
}

func sessionTypeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "type",
		Short: "Print whether the current session is nested or host",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			detection := perfuncted.DetectSession()
			out := cmd.OutOrStdout()
			if err := writeCLIOutput(out, "session: %s\n", detection.Kind); err != nil {
				return err
			}
			if err := writeCLIOutput(out, "  xdg_runtime_dir: %s\n", diagnosticValue(detection.XDGRuntimeDir)); err != nil {
				return err
			}
			if err := writeCLIOutput(out, "  wayland_display: %s\n", diagnostic.WaylandDisplay(detection.WaylandDisplay)); err != nil {
				return err
			}
			return writeCLIOutput(out, "  dbus_address: %s\n", diagnosticValue(detection.DBusAddress))
		},
	}
}

func sessionCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Check display configuration and local automation prerequisites",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeSessionCheck(cmd.OutOrStdout())
		},
	}
}

func writeSessionCheck(out io.Writer) error {
	if err := writeCLIMessage(out, "── Environment Variable Checks ──────────────────"); err != nil {
		return err
	}
	xdg := os.Getenv("XDG_RUNTIME_DIR")
	display := os.Getenv("DISPLAY")
	wd := os.Getenv("WAYLAND_DISPLAY")
	if err := writeRuntimeDirCheck(out, xdg); err != nil {
		return err
	}
	if err := writeWaylandDisplayCheck(out, wd, xdg); err != nil {
		return err
	}
	if err := writeX11DisplayCheck(out, display); err != nil {
		return err
	}
	if display == "" && wd == "" {
		if err := writeCLIMessage(out, "  No desktop display is configured. Run pf from a graphical session or use pf session start --help for an isolated session."); err != nil {
			return err
		}
	}

	if err := writeDBusCheck(out, os.Getenv("DBUS_SESSION_BUS_ADDRESS")); err != nil {
		return err
	}

	if err := writeCLIMessage(out, "\n── System Resource Checks ────────────────────────"); err != nil {
		return err
	}
	if err := writeUinputCheck(out); err != nil {
		return err
	}
	if err := writeCLIMessage(out, "\nRun pf info to see which automation capabilities are available."); err != nil {
		return err
	}
	// A Flatpak sandbox has a separate /tmp and cannot read arbitrary host
	// files. Diagnose that distinction before users lose screenshots/scripts.
	if _, err := os.Stat("/.flatpak-info"); err == nil {
		return writeFlatpakSessionHints(out)
	}
	return nil
}

func writeX11DisplayCheck(out io.Writer, display string) error {
	if display == "" {
		return writeCLIMessage(out, "  [ ] DISPLAY is not set")
	}
	return writeCLIMessage(out, "  [ ] DISPLAY=<set> (configured)")
}

func writeFlatpakSessionHints(out io.Writer) error {
	for _, line := range []string{
		"\n── Flatpak CLI Notes ──────────────────────────────",
		"  Flatpak's /tmp is private. Redirect screenshots to host stdout:",
		"    flatpak run io.github.nskaggs.perfuncted screenshot --rect 0,0,640,480 --out - > screenshot.png",
		"  Pipe scripts: cat task.pf | flatpak run io.github.nskaggs.perfuncted run -",
		"  Read-only host path: flatpak run --filesystem=DIR:ro io.github.nskaggs.perfuncted run SCRIPT",
		"  Writable host path: flatpak run --filesystem=DIR io.github.nskaggs.perfuncted screenshot --out FILE",
		"  Capabilities: flatpak run io.github.nskaggs.perfuncted info --json",
		"  Wayland input authorization: --input-backend remote-desktop (user consent)",
	} {
		if err := writeCLIMessage(out, line); err != nil {
			return err
		}
	}
	return nil
}

func writeRuntimeDirCheck(out io.Writer, runtimeDir string) error {
	if runtimeDir == "" {
		return writeCLIMessage(out, "  [ ] XDG_RUNTIME_DIR is not set")
	}
	info, err := os.Stat(runtimeDir)
	if err == nil && info.IsDir() {
		return writeCLIMessage(out, "  [✓] XDG_RUNTIME_DIR=<set>")
	}
	return writeCLIMessage(out, "  [✗] XDG_RUNTIME_DIR=<set> (not found)")
}

func writeWaylandDisplayCheck(out io.Writer, display, runtimeDir string) error {
	if display == "" {
		return writeCLIMessage(out, "  [ ] WAYLAND_DISPLAY is not set")
	}
	return writeWaylandCheck(out, display, runtimeDir)
}

func writeDBusCheck(out io.Writer, address string) error {
	if address != "" {
		return writeCLIMessage(out, "  [✓] DBUS_SESSION_BUS_ADDRESS=<set>")
	}
	return writeCLIMessage(out, "  [ ] DBUS_SESSION_BUS_ADDRESS is not set")
}

func writeUinputCheck(out io.Writer) error {
	info, err := os.Stat("/dev/uinput")
	if err == nil {
		return writeCLIOutput(out, "  [ ] /dev/uinput present (mode %v)\n", info.Mode())
	}
	return writeCLIOutput(out, "  [✗] /dev/uinput not accessible: %v\n", err)
}

func writeWaylandCheck(out io.Writer, display, runtimeDir string) error {
	sock := wl.ResolveSocketPath(display, runtimeDir)
	display = diagnostic.WaylandDisplay(display)
	if sock == "" {
		return writeCLIOutput(out, "  [✗] WAYLAND_DISPLAY=%s (socket unresolved without XDG_RUNTIME_DIR)\n", display)
	}
	if info, err := os.Stat(sock); err == nil && info.Mode()&os.ModeSocket != 0 {
		return writeCLIOutput(out, "  [✓] WAYLAND_DISPLAY=%s (socket present)\n", display)
	}
	return writeCLIOutput(out, "  [✗] WAYLAND_DISPLAY=%s (socket missing)\n", display)
}

func sessionStartCmd() *cobra.Command {
	return sessionStartCmdWithOpener(func(ctx context.Context, opts ...perfuncted.Option) (*perfuncted.Session, error) {
		return perfuncted.Open(append([]perfuncted.Option{perfuncted.WithStartupContext(ctx), perfuncted.Optional()}, opts...)...) //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
	})
}

// sessionStartCmdWithOpener shares the real command transaction with an
// isolated test session, without starting an actual desktop compositor.
func sessionStartCmdWithOpener(open func(context.Context, ...perfuncted.Option) (*perfuncted.Session, error)) *cobra.Command {
	var startResX, startResY int32
	var startSwayConf, startName string
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start a headless sway session and print env vars",
		Args:  cobra.NoArgs,
		Long: `Start a new isolated headless sway session (dbus, sway, wl-paste)
and print the environment variables needed to connect to it.

The session remains foreground until interrupted or stopped by name.
Start in one terminal: pf session start --name example
In another: eval "$(pf session attach example)"
Then run desktop commands or pf session stop example.
Named sessions are same-user only. Use pf session recover NAME for a
stale reservation after its owner exits, including interrupted publication;
this removes only validated registry artifacts, not desktop processes.
Use session cleanup for orphaned runtimes.`,
		RunE: func(cmd *cobra.Command, _ []string) (retErr error) {
			if startResX <= 0 || startResY <= 0 {
				return fmt.Errorf("%w: --res-x and --res-y must be positive", perfuncted.ErrInvalidArgument)
			}
			cfg := perfuncted.SessionConfig{
				Resolution:     image.Pt(int(startResX), int(startResY)),
				SwayConfigPath: startSwayConf,
			}

			ctx := cmd.Context()
			var cancel context.CancelFunc
			var finished chan error
			var served chan struct{}
			var owner *sessionregistry.Owner
			if cmd.Flags().Changed("name") {
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				var err error
				owner, err = sessionregistry.Reserve(startName)
				if err != nil {
					return err
				}
				defer owner.Close()
			}
			session, err := open(ctx, perfuncted.WithHeadless(cfg))
			if err != nil {
				return err
			}
			diagnostics := diagnosticWriter{cmd.ErrOrStderr()}
			reportStopped := false
			defer func() {
				if cancel != nil {
					cancel()
				}
				closeErr := session.Close()
				if finished != nil {
					finished <- closeErr
					_ = owner.CloseListener()
					<-served
				}
				if closeErr != nil {
					retErr = errors.Join(retErr, closeErr)
				} else if reportStopped {
					retErr = writeCLIMessage(diagnostics, "session: stopped")
				}
			}()
			runtime := sessionregistry.SafeEnv(diagnostic.EnvironmentMap(session.Env()))
			// Only the session owner can verify the socket against its Sway process.
			runtime["SWAYSOCK"] = session.SwaySocket()
			if owner != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := owner.Publish(); err != nil {
					return err
				}
				finished = make(chan error, 1)
				served = make(chan struct{})
				go func() { defer close(served); owner.Serve(ctx, runtime, cancel, finished) }()
			}
			if err := writeSessionStartup(ctx, cmd.OutOrStdout(), diagnostics, runtime); err != nil {
				return err
			}
			<-ctx.Done()
			if err := writeCLIMessage(diagnostics, "\nsession: stopping..."); err != nil {
				return err
			}
			reportStopped = true
			return nil
		},
	}
	cmd.Flags().StringVar(&startName, "name", "", "reserve a named foreground session for same-user attach and stop")
	cmd.Flags().Int32Var(&startResX, "res-x", 1024, "horizontal resolution")
	cmd.Flags().Int32Var(&startResY, "res-y", 768, "vertical resolution")
	cmd.Flags().StringVar(&startSwayConf, "sway-config", "", "path to custom sway config (default: embedded)")
	return cmd
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func writeSessionExports(out io.Writer, runtime map[string]string) error {
	for _, key := range []string{"XDG_RUNTIME_DIR", "WAYLAND_DISPLAY", "DBUS_SESSION_BUS_ADDRESS"} {
		if err := writeCLIOutput(out, "export %s=%s\n", key, shellQuote(runtime[key])); err != nil {
			return err
		}
	}
	// Match the managed session's routing even when sourced from another
	// desktop. In particular, a parent's SWAYSOCK can still be live.
	if err := writeCLIOutput(out, "unset DISPLAY WAYLAND_SOCKET SWAYSOCK HYPRLAND_INSTANCE_SIGNATURE AT_SPI_BUS ATSPI_BUS_ADDRESS AT_SPI_BUS_ADDRESS\nexport XDG_SESSION_TYPE=wayland\nexport XDG_CURRENT_DESKTOP=sway\n"); err != nil {
		return err
	}
	if socket := runtime["SWAYSOCK"]; socket != "" {
		return writeCLIOutput(out, "export SWAYSOCK=%s\n", shellQuote(socket))
	}
	return nil
}

func writeSessionStartup(ctx context.Context, out, diagnosticOut io.Writer, runtime map[string]string) error {
	out, closeOutput, err := cancellableOutput(ctx, out)
	if err != nil {
		return err
	}
	defer closeOutput()
	if err := writeSessionExports(out, runtime); err != nil {
		return err
	}
	if err := writeCLIOutput(diagnosticOut, "session: running (XDG=%s)\n", runtime["XDG_RUNTIME_DIR"]); err != nil {
		return err
	}
	return writeCLIMessage(diagnosticOut, "session: press Ctrl+C to stop")
}

func sessionCleanupCmd(cleanStaleSessions func(context.Context, time.Duration) error) *cobra.Command {
	const minimumCleanupAge = 5 * time.Minute
	var cleanupMaxAge time.Duration
	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Safely clean stale managed session runtimes",
		Long: `Clean stale Perfuncted runtime directories through the library's
ownership-aware cleanup path. Live owner processes are retained, and recorded
child process IDs are only terminated when their XDG runtime directory matches
the stale session being removed. Dead owner PIDs are reaped immediately;
missing owner files retain a five-minute creation grace, while --max-age
governs malformed owner metadata.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cleanupMaxAge < minimumCleanupAge {
				return fmt.Errorf("--max-age must be at least %s", minimumCleanupAge)
			}
			if err := cleanStaleSessions(cmd.Context(), cleanupMaxAge); err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "stale session cleanup pass completed (max age %s)\n", cleanupMaxAge)
		},
	}
	cmd.Flags().DurationVar(&cleanupMaxAge, "max-age", 24*time.Hour, "age threshold for malformed owner metadata (minimum 5m)")
	return cmd
}

func diagnosticValue(value string) string {
	if value == "" {
		return ""
	}
	return "<set>"
}
