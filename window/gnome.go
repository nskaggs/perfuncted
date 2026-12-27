//go:build linux
// +build linux

package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strconv"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
)

var _ Manager = (*GnomeManager)(nil)

// gnomeShellService is the D-Bus service name for GNOME Shell's Eval interface.
const gnomeShellService = "org.gnome.Shell"

// JavaScript numbers represent integers exactly only through 2^53-1.
const maxGnomeJSSafeInteger = uint64(1<<53 - 1)

// gnomeWindowMissing is returned by a Shell Eval snippet when the handle no
// longer names a window, so callers see ErrWindowNotFound rather than a generic
// script failure.
const gnomeWindowMissing = "__pf_window_missing__"

// GnomeManager implements window management for GNOME Shell via the
// org.gnome.Shell.Eval D-Bus interface.
type GnomeManager struct {
	conn *dbus.Conn
	// Cinnamon and GNOME expose the same Meta.Window operations.
	cinnamonOwner string
	// evalJS runs a Shell Eval snippet. It is a field so the generated script
	// and its outcome contract can be exercised without a session bus.
	evalJS func(context.Context, string) (string, error)
}

// NewGnomeManagerForBus opens a D-Bus connection at addr and verifies that
// org.gnome.Shell.Eval is accessible.
func NewGnomeManagerForBus(addr string) (*GnomeManager, error) {
	return NewGnomeManagerForBusContext(context.Background(), addr)
}

// NewGnomeManagerForBusContext verifies Shell Eval access while honoring ctx
// during session-bus setup and its initial probe.
func NewGnomeManagerForBusContext(ctx context.Context, addr string) (*GnomeManager, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if addr == "" {
		return nil, fmt.Errorf("gnome: session bus unset")
	}
	conn, err := dbusutil.SessionBusAddressContext(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("gnome: session bus: %w", err)
	}
	g := &GnomeManager{conn: conn}
	if err := g.Sync(ctx); err != nil {
		return nil, errors.Join(
			fmt.Errorf("gnome: Shell Eval not available: %w", err),
			conn.Close(),
		)
	}
	return g, nil
}

// eval runs a string-valued snippet in GNOME Shell and decodes its JSON reply.
func (g *GnomeManager) eval(ctx context.Context, js string) (string, error) {
	if g != nil && g.evalJS != nil {
		return g.evalJS(ctx, js)
	}
	ctx = contextutil.Default(ctx)
	if g == nil || g.conn == nil {
		return "", fmt.Errorf("gnome: manager is not initialized")
	}
	destination, path, method := gnomeShellService, dbus.ObjectPath("/org/gnome/Shell"), "org.gnome.Shell.Eval"
	if g.cinnamonOwner != "" {
		destination, path, method = g.cinnamonOwner, "/org/Cinnamon", "org.Cinnamon.Eval"
	}
	obj := g.conn.Object(destination, path)
	call := obj.CallWithContext(ctx, method, 0, js)
	if call.Err != nil {
		return "", call.Err
	}
	var success bool
	var result string
	if err := call.Store(&success, &result); err != nil {
		return "", err
	}
	if !success {
		return "", fmt.Errorf("gnome: eval failed: %s", result)
	}
	var decoded *string
	if err := json.Unmarshal([]byte(result), &decoded); err != nil {
		return "", fmt.Errorf("window/gnome: decode Shell Eval reply: %w", err)
	}
	if decoded == nil {
		return "", fmt.Errorf("window/gnome: Shell Eval returned a null result")
	}
	return *decoded, nil
}

// List returns visible windows reported by GNOME Shell.
func (g *GnomeManager) List(ctx context.Context) ([]Info, error) {
	var out []Info
	for win, err := range g.IterateWindows(ctx) {
		if err != nil {
			return nil, err
		}
		out = append(out, win)
	}
	return out, nil
}

// IterateWindows returns an iterator over all visible top-level windows.
func (g *GnomeManager) IterateWindows(ctx context.Context) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		ctx = contextutil.Default(ctx)
		if err := ctx.Err(); err != nil {
			yield(Info{}, fmt.Errorf("window/gnome: iterate canceled: %w", err))
			return
		}
		const js = `
JSON.stringify(
  global.get_window_actors()
    .filter(a => !a.get_meta_window().is_skip_taskbar())
    .map(a => {
      let w = a.get_meta_window();
      let r = w.get_frame_rect();
      const pid = w.get_pid();
      return {
        id:    w.get_stable_sequence(),
        title: w.get_title() || "",
        class: w.get_wm_class ? (w.get_wm_class() || "") : "",
        pid:   pid > 0 ? pid : Math.max(0, w.get_client_pid?.() || 0),
        appID: w.get_gtk_application_id?.() || "",
        active: w === global.display.get_focus_window(),
        minimized: !!w.minimized,
        maximized: !!(w.maximized_horizontally && w.maximized_vertically),
        fullscreen: !!w.fullscreen,
        x:     r.x,
        y:     r.y,
        w:     r.width,
        h:     r.height
      };
    })
)`
		raw, err := g.eval(ctx, js)
		if ctxErr := ctx.Err(); ctxErr != nil {
			yield(Info{}, fmt.Errorf("window/gnome: iterate canceled: %w", ctxErr))
			return
		}
		if err != nil {
			yield(Info{}, err)
			return
		}
		var entries []struct {
			ID         uint64 `json:"id"`
			Title      string `json:"title"`
			Class      string `json:"class"`
			PID        int32  `json:"pid"`
			AppID      string `json:"appID"`
			Active     bool   `json:"active"`
			Minimized  bool   `json:"minimized"`
			Maximized  bool   `json:"maximized"`
			Fullscreen bool   `json:"fullscreen"`
			X          int    `json:"x"`
			Y          int    `json:"y"`
			W          int    `json:"w"`
			H          int    `json:"h"`
		}
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			yield(Info{}, fmt.Errorf("gnome: list parse: %w", err))
			return
		}
		for _, e := range entries {
			if ctxErr := ctx.Err(); ctxErr != nil {
				yield(Info{}, fmt.Errorf("window/gnome: iterate canceled: %w", ctxErr))
				return
			}
			if !yield(Info{
				ID:         e.ID,
				NativeID:   strconv.FormatUint(e.ID, 10),
				Title:      e.Title,
				Class:      e.Class,
				PID:        e.PID,
				AppID:      e.AppID,
				Active:     e.Active,
				Minimized:  e.Minimized,
				Maximized:  e.Maximized,
				Fullscreen: e.Fullscreen,
				X:          e.X,
				Y:          e.Y,
				W:          e.W,
				H:          e.H,
			}, nil) {
				return
			}
		}
	}
}

// ActiveTitle returns the title of the focused window.
func (g *GnomeManager) ActiveTitle(ctx context.Context) (string, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("window/gnome: active title canceled: %w", err)
	}
	js := `(function(){ let f=global.display.get_focus_window(); return f ? (f.get_title() || "") : ""; })()`
	title, err := g.eval(ctx, js)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", fmt.Errorf("window/gnome: active title canceled: %w", ctxErr)
	}
	return title, err
}

// Close releases the GNOME Shell D-Bus connection.
func (g *GnomeManager) Close() error {
	if g == nil || g.conn == nil {
		return nil
	}
	return g.conn.Close()
}

// Sync verifies that GNOME Shell can still evaluate a read-only probe.
func (g *GnomeManager) Sync(ctx context.Context) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("gnome: sync canceled: %w", err)
	}
	result, err := g.eval(ctx, `"ok"`)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("gnome: sync canceled: %w", ctxErr)
	}
	if err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("window/gnome: unexpected Shell Eval probe result")
	}
	return nil
}

// SupportedOperations returns operations supported by GNOME Shell.
func (g *GnomeManager) SupportedOperations() []string {
	return []string{
		"discover",
		"info",
		"active-title",
		"activate",
		"move",
		"resize",
		"close",
		"minimize",
		"maximize",
		"restore",
		"sync",
	}
}

// --- Handle-based operations ---

func (g *GnomeManager) findWindowByID(id uint64) string {
	return fmt.Sprintf(`global.get_window_actors().map(a=>a.get_meta_window()).find(w=>w.get_stable_sequence()===%d)`, id)
}

func (g *GnomeManager) actOnWindowByID(ctx context.Context, id string, action string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("window/gnome: action canceled: %w", err)
	}
	numeric, err := numericID(id)
	if err != nil {
		return err
	}
	if numeric > maxGnomeJSSafeInteger {
		return fmt.Errorf("window/gnome: numeric id %q exceeds JavaScript safe integer range", id)
	}
	// A missing window is reported with its own marker rather than by throwing
	// text, so a genuine failure of the action itself stays distinguishable from
	// the handle no longer naming a window.
	js := "(function(){ let w=" + g.findWindowByID(numeric) +
		"; if(!w) return " + strconv.Quote(gnomeWindowMissing) + "; " + action + "; return \"ok\"; })()"
	result, err := g.eval(ctx, js)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("window/gnome: action canceled: %w", ctxErr)
	}
	if err != nil {
		return err
	}
	switch result {
	case "ok":
		return nil
	case gnomeWindowMissing:
		return ErrWindowNotFound
	default:
		return fmt.Errorf("window/gnome: unexpected Shell Eval action result %q", result)
	}
}

// ActivateByID focuses the window identified by id.
func (g *GnomeManager) ActivateByID(ctx context.Context, id string) error {
	return g.actOnWindowByID(ctx, id, `w.activate(global.get_current_time())`)
}

// MoveByID positions the window identified by id.
func (g *GnomeManager) MoveByID(ctx context.Context, id string, x, y int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidatePosition(x, y); err != nil {
		return err
	}
	return g.actOnWindowByID(ctx, id, "w.move_frame(true, "+strconv.Itoa(x)+", "+strconv.Itoa(y)+")")
}

// ResizeByID resizes the window identified by id.
func (g *GnomeManager) ResizeByID(ctx context.Context, id string, w, h int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateSize(w, h); err != nil {
		return err
	}
	return g.actOnWindowByID(ctx, id, "w.move_resize_frame(true, w.get_frame_rect().x, w.get_frame_rect().y, "+strconv.Itoa(w)+", "+strconv.Itoa(h)+")")
}

// CloseWindowByID closes the window identified by id.
func (g *GnomeManager) CloseWindowByID(ctx context.Context, id string) error {
	return g.actOnWindowByID(ctx, id, `w.delete(global.get_current_time())`)
}

// MinimizeByID minimizes the window identified by id.
func (g *GnomeManager) MinimizeByID(ctx context.Context, id string) error {
	return g.actOnWindowByID(ctx, id, `w.minimize()`)
}

// MaximizeByID maximizes the window identified by id.
func (g *GnomeManager) MaximizeByID(ctx context.Context, id string) error {
	return g.actOnWindowByID(ctx, id, `w.maximize(3)`)
}

// FullscreenByID reports that GNOME Shell does not expose this operation.
func (g *GnomeManager) FullscreenByID(_ context.Context, _ string) error {
	return ErrNotSupported
}

// UnfullscreenByID reports that GNOME Shell does not expose this operation.
func (g *GnomeManager) UnfullscreenByID(_ context.Context, _ string) error {
	return ErrNotSupported
}

// RestoreByID restores the window identified by id.
func (g *GnomeManager) RestoreByID(ctx context.Context, id string) error {
	return g.actOnWindowByID(ctx, id, `w.unminimize(); w.unmaximize(3)`)
}

// InfoByID returns fresh information for the window identified by id.
func (g *GnomeManager) InfoByID(ctx context.Context, id string) (Info, error) {
	for info, err := range g.IterateWindows(ctx) {
		if err != nil {
			return Info{}, err
		}
		if info.StableID() == id {
			return info, nil
		}
	}
	return Info{}, ErrWindowNotFound
}
