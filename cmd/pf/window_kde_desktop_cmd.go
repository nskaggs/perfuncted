package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
)

//nolint:gocyclo // Registration of independent desktop subcommands contributes branches to the command factory.
func desktopCmd(openPF sessionOpener) *cobra.Command {
	root := &cobra.Command{Use: "desktop", Short: "Inspect and change compositor virtual desktops"}
	format := "plain"
	list := &cobra.Command{Use: "list", Short: "List virtual desktops with their stable IDs", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeDesktopInventory(cmd.Context(), openPF, cmd.OutOrStdout(), format)
		},
	}
	list.Flags().StringVar(&format, "output", "plain", "plain|json")
	var verify bool
	switchTo := &cobra.Command{Use: "switch <desktop-id>", Short: "Switch to a virtual desktop by stable ID",
		Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			return switchVirtualDesktop(cmd.Context(), openPF, cmd.OutOrStdout(), args[0], verify)
		},
	}
	switchTo.Flags().BoolVar(&verify, "verify", true, "confirm current desktop changed")
	root.AddCommand(list, switchTo)
	return root
}

func switchVirtualDesktop(ctx context.Context, openPF sessionOpener, out io.Writer, id string, verify bool) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("desktop ID must not be blank")
	}
	pf, err := openPF(contextutil.WithVirtualDesktopStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	return switchDesktopAndVerify(ctx, out, id, verify, func(opCtx context.Context) error {
		return pf.Windows().WithContext(opCtx).SwitchDesktop(id) //nolint:contextcheck // The scoped handle already binds the caller context.
	}, func(opCtx context.Context) ([]window.DesktopInfo, error) {
		return pf.Windows().WithContext(opCtx).ListDesktops() //nolint:contextcheck // The scoped handle already binds the caller context.
	})
}

func switchDesktopAndVerify(ctx context.Context, out io.Writer, id string, verify bool, selectDesktop func(context.Context) error, list func(context.Context) ([]window.DesktopInfo, error)) error {
	switchCtx := ctx
	var observed func() bool
	if verify {
		switchCtx, observed = contextutil.WithDesktopSwitchObservation(ctx)
	}
	if err := selectDesktop(switchCtx); err != nil {
		return err
	}
	if verify && !observed() {
		err := waitForKWinState(ctx, func(pollCtx context.Context) (bool, error) {
			desktops, lookupErr := list(pollCtx)
			if lookupErr != nil {
				return false, lookupErr
			}
			for _, d := range desktops {
				if d.ID == id {
					return d.Current, nil
				}
			}
			return false, window.ErrDesktopNotFound
		})
		if err != nil {
			return fmt.Errorf("virtual desktop switch verification: %w", err)
		}
	}
	return writeCLIOutput(out, "switched to desktop %s\n", id)
}

func writeDesktopInventory(ctx context.Context, openPF sessionOpener, out io.Writer, format string) error {
	if format != "plain" && format != "json" {
		return fmt.Errorf("unknown output format %q", format)
	}
	pf, err := openPF(contextutil.WithVirtualDesktopStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close()                                              //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	desktops, err := pf.Windows().WithContext(ctx).ListDesktops() //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return err
	}
	return emitDesktopInventory(out, format, desktops)
}

func emitDesktopInventory(out io.Writer, format string, desktops []window.DesktopInfo) error {
	if format == "json" {
		return newCLIJSONEncoder(out).Encode(desktops)
	}
	for _, d := range desktops {
		if err := writeCLIOutput(out, "%d\t%t\t%s\t%s\n", d.Position, d.Current, d.ID, d.Name); err != nil {
			return err
		}
	}
	return nil
}

func runHostKWinDesktop(ctx context.Context, out io.Writer, format, id string) (bool, error) {
	if format == "" && strings.TrimSpace(id) == "" {
		return true, fmt.Errorf("desktop ID must not be blank")
	}
	ctx = contextutil.Default(ctx)
	policy := perfuncted.DefaultTimeoutPolicy
	startup, stop := context.WithTimeout(contextutil.WithVirtualDesktopStartup(ctx), policy.Startup)
	backend, err := window.OpenRuntimeContext(startup, env.Current())
	startupErr := contextutil.ErrorWithCause(startup)
	stop()
	if backend != nil {
		defer backend.Close()
	}
	if startupErr != nil {
		return true, startupErr
	}
	if err != nil {
		return true, &perfuncted.CapabilityError{Capability: perfuncted.CapabilityWindows, Operation: "open", Err: errors.Join(perfuncted.ErrUnavailable, err)}
	}
	kwin, ok := backend.(*window.KWinScriptManager)
	if !ok {
		return false, nil
	}
	list := func(parent context.Context) ([]window.DesktopInfo, error) {
		query, cancel := context.WithTimeout(parent, policy.Medium)
		defer cancel()
		rows, err := kwin.ListDesktops(query)
		return rows, desktopOperationResult(query, "list-desktops", err)
	}
	if format != "" {
		rows, err := list(ctx)
		if err != nil {
			return true, err
		}
		return true, emitDesktopInventory(out, format, rows)
	}
	return true, switchDesktopAndVerify(ctx, out, id, true, func(parent context.Context) error {
		query, cancel := context.WithTimeout(parent, policy.Medium)
		defer cancel()
		return desktopOperationResult(query, "switch-desktop", kwin.SwitchDesktop(query, id))
	}, list)
}

func desktopOperationResult(ctx context.Context, operation string, err error) error {
	if err != nil {
		err = &perfuncted.OperationError{Capability: perfuncted.CapabilityWindows, Operation: operation, Err: err}
	}
	return errors.Join(contextutil.ErrorWithCause(ctx), err)
}

func waitForKWinState(ctx context.Context, probe func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		ok, err := probe(ctx)
		if err != nil {
			return errors.Join(contextutil.ErrorWithCause(ctx), err)
		}
		if ok {
			// A positive compositor observation does not authorize success
			// after the caller has canceled the verification request.
			if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
				return ctxErr
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return contextutil.ErrorWithCause(ctx)
		case <-ticker.C:
		}
	}
}

func writeActiveWindowInfo(ctx context.Context, openPF sessionOpener, out io.Writer) error {
	pf, err := openPF(contextutil.WithKWinWindowCommandStartup(ctx))
	if err != nil {
		return err
	}
	defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	active := true
	handles, err := pf.Windows().WithContext(ctx).List(window.Match{Active: &active}) //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return err
	}
	if len(handles) != 1 {
		return fmt.Errorf("expected one active window, found %d: %w", len(handles), window.ErrWindowNotFound)
	}
	if pf.Capability(perfuncted.CapabilityWindows).Backend == "*window.KWinScriptManager" {
		// KWin's discovery snapshot contains the complete state.
		// A second inventory could describe a window after it lost focus.
		if ctxErr209 := ctx.Err(); ctxErr209 != nil {
			return ctxErr209
		}
		return newCLIJSONEncoder(out).Encode(handles[0].CachedInfo())
	}
	info, err := handles[0].WithContext(ctx).Info() //nolint:contextcheck // The scoped handle already binds the caller context.
	if err != nil {
		return err
	}
	return newCLIJSONEncoder(out).Encode(info)
}

//nolint:gocyclo // Each GUI subcommand has independent validation and explicit fail-closed capability handling.
func kdeWindowExtraCommands(openPF sessionOpener) []*cobra.Command {
	state := &cobra.Command{Use: "active-info", Short: "Show compositor state of the active window as JSON", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return writeActiveWindowInfo(cmd.Context(), openPF, cmd.OutOrStdout())
		},
	}
	cursor := &cobra.Command{Use: "cursor", Short: "Query actual compositor cursor coordinates", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			x, y, err := pf.Windows().WithContext(cmd.Context()).CursorPosition()
			if err != nil {
				return err
			}
			return writeCLIOutput(cmd.OutOrStdout(), "%d,%d\n", x, y)
		},
	}
	var verifySet bool
	setDesktop := &cobra.Command{Use: "set-desktop <window-title> <desktop-id>",
		Short: "Move a window to an existing virtual desktop",
		Args:  cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(args[0]) == "" || strings.TrimSpace(args[1]) == "" {
				return fmt.Errorf("title and desktop ID must not be empty")
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			handle, err := findWindowByTitle(cmd.Context(), pf.Windows(), args[0])
			if err != nil {
				return err
			}
			id := handle.ID().String()
			if moveErr := pf.Windows().WithContext(cmd.Context()).SetWindowDesktopByID(id, args[1]); moveErr != nil {
				return moveErr
			}
			if verifySet {
				err = waitForKWinState(cmd.Context(), func(ctx context.Context) (bool, error) {
					info, lookupErr := handle.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
					if lookupErr != nil {
						return false, lookupErr
					}
					for _, d := range strings.Split(info.DesktopIDs, ",") {
						if d == args[1] {
							return true, nil
						}
					}
					return false, nil
				})
				if err != nil {
					return fmt.Errorf("window desktop assignment verification: %w", err)
				}
			}
			return writeCLIOutput(cmd.OutOrStdout(), "moved window %s to desktop %s\n", id, args[1])
		},
	}
	setDesktop.Flags().BoolVar(&verifySet, "verify", true, "verify assigned window desktop")

	newStacking := func(above bool) *cobra.Command {
		label := "keep-below"
		if above {
			label = "keep-above"
		}
		var verify bool
		c := &cobra.Command{Use: label + " <window-title> <on|off>", Short: "Change KWin window stacking state",
			Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
				var on bool
				switch strings.ToLower(args[1]) {
				case "on":
					on = true
				case "off":
					on = false
				default:
					return fmt.Errorf("state must be on or off")
				}
				pf, err := openPF(cmd.Context())
				if err != nil {
					return err
				}
				defer pf.Close()
				handle, err := findWindowByTitle(cmd.Context(), pf.Windows(), args[0])
				if err != nil {
					return err
				}
				id := handle.ID().String()
				if above {
					err = pf.Windows().WithContext(cmd.Context()).SetKeepAboveByID(id, on)
				} else {
					err = pf.Windows().WithContext(cmd.Context()).SetKeepBelowByID(id, on)
				}
				if err != nil {
					return err
				}
				if verify {
					err = waitForKWinState(cmd.Context(), func(ctx context.Context) (bool, error) {
						info, lookupErr := handle.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
						if lookupErr != nil {
							return false, lookupErr
						}
						if above {
							return info.KeepAbove == on, nil
						}
						return info.KeepBelow == on, nil
					})
					if err != nil {
						return fmt.Errorf("%s verification: %w", label, err)
					}
				}
				return writeCLIOutput(cmd.OutOrStdout(), "%s %s: %s\n", label, strconv.FormatBool(on), id)
			},
		}
		c.Flags().BoolVar(&verify, "verify", true, "verify updated stacking state")
		return c
	}
	shade := &cobra.Command{Use: "shade <window-title> <on|off>", Short: "Toggle true KWin titlebar shading where supported",
		Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
			var on bool
			switch strings.ToLower(args[1]) {
			case "on":
				on = true
			case "off":
				on = false
			default:
				return fmt.Errorf("shade state must be on or off")
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			target, err := findWindowByTitle(cmd.Context(), pf.Windows(), args[0])
			if err != nil {
				return err
			}
			id := target.ID().String()
			if err := pf.Windows().WithContext(cmd.Context()).SetShadeByID(id, on); err != nil {
				return err
			}
			if err := waitForKWinState(cmd.Context(), func(ctx context.Context) (bool, error) {
				info, err := target.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
				if err != nil {
					return false, err
				}
				return info.Shaded == on, nil
			}); err != nil {
				return fmt.Errorf("shade verification: %w", err)
			}
			return writeCLIOutput(cmd.OutOrStdout(), "shade %t: %s\n", on, id)
		},
	}
	return append([]*cobra.Command{state, cursor, setDesktop, newStacking(true), newStacking(false), shade}, kdeTileCommands(openPF)...)
}

func kdeTileCommands(openPF sessionOpener) []*cobra.Command {
	var x, y int
	tile := &cobra.Command{
		Use:   "tile <window-title>",
		Short: "Place a window in an existing KWin custom tile at a compositor-logical point",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(args[0]) == "" {
				return fmt.Errorf("window title cannot be blank")
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			handle, err := findWindowByTitle(cmd.Context(), pf.Windows(), args[0])
			if err != nil {
				return err
			}
			id := handle.ID().String()
			err = pf.Windows().WithContext(cmd.Context()).TileWindowByID(id, x, y)
			if err != nil {
				return err
			}
			if err = waitForKWinState(cmd.Context(), func(ctx context.Context) (bool, error) {
				info, readErr := handle.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
				if readErr != nil {
					return false, readErr
				}
				return info.Tiled, nil
			}); err != nil {
				return fmt.Errorf("native window tiling not confirmed: %w", err)
			}
			return writeCLIOutput(cmd.OutOrStdout(), "tiled window %s at %d,%d\n", id, x, y)
		},
	}
	tile.Flags().IntVar(&x, "x", 0, "global logical X within desired native tile")
	tile.Flags().IntVar(&y, "y", 0, "global logical Y within desired native tile")
	float := &cobra.Command{
		Use:   "float <window-title>",
		Short: "Remove a window from native KWin tiling, restoring floating behavior",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(args[0]) == "" {
				return fmt.Errorf("window title cannot be blank")
			}
			pf, err := openPF(cmd.Context())
			if err != nil {
				return err
			}
			defer pf.Close()
			handle, err := findWindowByTitle(cmd.Context(), pf.Windows(), args[0])
			if err != nil {
				return err
			}
			id := handle.ID().String()
			err = pf.Windows().WithContext(cmd.Context()).FloatWindowByID(id)
			if err != nil {
				return err
			}
			if err = waitForKWinState(cmd.Context(), func(ctx context.Context) (bool, error) {
				info, readErr := handle.WithContext(ctx).Info() //nolint:contextcheck // The caller context is bound explicitly by the scoped API.
				if readErr != nil {
					return false, readErr
				}
				return !info.Tiled, nil
			}); err != nil {
				return fmt.Errorf("native window floating not confirmed: %w", err)
			}
			return writeCLIOutput(cmd.OutOrStdout(), "floating window %s\n", id)
		},
	}
	return []*cobra.Command{tile, float}
}

var _ perfuncted.WindowBundle
