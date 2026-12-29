package sessionwindow

import (
	"context"
	"errors"
	"fmt"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/util"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
	"github.com/nskaggs/perfuncted/v2/window"
	"sync"
)

// WindowBundle is the session-bound window discovery and control facade.
type ownerState struct {
	backend window.Manager
	gate    capability.BoundedAuthority
}

func (b *ownerState) checkAvailable(operation string) error {
	if b == nil {
		return capability.ErrNilSession
	}
	if b.gate == nil {
		return capability.ErrNilSession
	}
	return b.gate.CheckBackend(operation, b.backend)
}

func (b *ownerState) close() error {
	if b == nil {
		return nil
	}
	if util.IsNil(b.backend) {
		return nil
	}
	return b.backend.Close()
}

// Sync refreshes pending window-backend state when supported.
func (b *ownerState) Sync(ctx context.Context) error {
	if err := b.checkAvailable("sync"); err != nil {
		return err
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	type syncer interface {
		Sync(context.Context) error
	}
	if backend, ok := b.backend.(syncer); ok {
		err := backend.Sync(ctx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(ctxErr, err)
		}
		if openErr := b.gate.EnsureOpen(); openErr != nil {
			return openErr
		}
		return b.gate.OperationError("sync", err)
	}
	return b.gate.OperationError("sync", capability.ErrUnsupported)
}

// ActiveTitle returns the title of the focused window.
func (b *ownerState) ActiveTitle(ctx context.Context) (string, error) {
	if err := b.checkAvailable("active-title"); err != nil {
		return "", err
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	title, err := b.backend.ActiveTitle(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if openErr := b.gate.EnsureOpen(); openErr != nil {
		return "", openErr
	}
	return title, b.gate.OperationError("active-title", err)
}

// Events returns the bounded, lossy stream of window lifecycle and focus
// notifications when the selected backend provides one. Events may be
// dropped, including lifecycle and focus events, if the consumer is slow.
// Refresh authoritative state with List or Window.Info after receiving an
// event. The channel closes when the session closes or the backend stops.
// Event subscription setup is performed during backend initialization under
// the session startup policy; the returned stream is caller-owned and has no
// artificial expiry.
func (b *ownerState) Events() (<-chan window.Event, error) {
	if err := b.checkAvailable("events"); err != nil {
		return nil, err
	}
	source, ok := b.backend.(window.EventSource)
	if !ok {
		return nil, b.gate.OperationError("events", window.ErrNotSupported)
	}
	return source.WindowEvents(), nil
}

// ListDesktops lists compositor-owned virtual desktops when supported.
// On KDE it returns stable desktop IDs that can be used for switching and
// assigning windows. Other backends fail explicitly rather than inventing IDs.
func (b *ownerState) ListDesktops(ctx context.Context) ([]window.DesktopInfo, error) {
	if err := b.checkAvailable("list-desktops"); err != nil {
		return nil, err
	}
	backend, ok := b.backend.(interface {
		ListDesktops(context.Context) ([]window.DesktopInfo, error)
	})
	if !ok {
		return nil, b.gate.OperationError("list-desktops", window.ErrNotSupported)
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	desktops, err := backend.ListDesktops(ctx)
	if err != nil {
		wrapped := b.gate.OperationError("list-desktops", err)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errors.Join(ctxErr, wrapped)
		}
		return nil, wrapped
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.gate.EnsureOpen(); err != nil {
		return nil, err
	}
	return desktops, nil
}

// SwitchDesktop selects one existing compositor-native virtual desktop.
func (b *ownerState) SwitchDesktop(ctx context.Context, id string) error {
	if err := b.checkAvailable("switch-desktop"); err != nil {
		return err
	}
	backend, ok := b.backend.(interface {
		SwitchDesktop(context.Context, string) error
	})
	if !ok {
		return b.gate.OperationError("switch-desktop", window.ErrNotSupported)
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.mutationResult(ctx, "switch-desktop", backend.SwitchDesktop(ctx, id))
}

// SetWindowDesktopByID moves a window to one existing virtual desktop.
func (b *ownerState) SetWindowDesktopByID(ctx context.Context, id, desktopID string) error {
	if err := b.checkAvailable("set-window-desktop"); err != nil {
		return err
	}
	backend, ok := b.backend.(interface {
		SetWindowDesktopByID(context.Context, string, string) error
	})
	if !ok {
		return b.gate.OperationError("set-window-desktop", window.ErrNotSupported)
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.mutationResult(ctx, "set-window-desktop", backend.SetWindowDesktopByID(ctx, id, desktopID))
}

// SetKeepAboveByID changes KWin's compositor-owned stacking state.
func (b *ownerState) SetKeepAboveByID(ctx context.Context, id string, on bool) error {
	if err := b.checkAvailable("keep-above"); err != nil {
		return err
	}
	backend, ok := b.backend.(interface {
		SetKeepAboveByID(context.Context, string, bool) error
	})
	if !ok {
		return b.gate.OperationError("keep-above", window.ErrNotSupported)
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.mutationResult(ctx, "keep-above", backend.SetKeepAboveByID(ctx, id, on))
}

// SetKeepBelowByID changes KWin's compositor-owned stacking state.
func (b *ownerState) SetKeepBelowByID(ctx context.Context, id string, on bool) error {
	if err := b.checkAvailable("keep-below"); err != nil {
		return err
	}
	backend, ok := b.backend.(interface {
		SetKeepBelowByID(context.Context, string, bool) error
	})
	if !ok {
		return b.gate.OperationError("keep-below", window.ErrNotSupported)
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.mutationResult(ctx, "keep-below", backend.SetKeepBelowByID(ctx, id, on))
}

// CursorPosition reads the compositor's actual pointer position. This is
// separate from input injection: uinput and EIS cannot query cursor location.
func (b *ownerState) CursorPosition(ctx context.Context) (int, int, error) {
	if err := b.checkAvailable("cursor-position"); err != nil {
		return 0, 0, err
	}
	backend, ok := b.backend.(interface {
		CursorPosition(context.Context) (int, int, error)
	})
	if !ok {
		return 0, 0, b.gate.OperationError("cursor-position", window.ErrNotSupported)
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	x, y, err := backend.CursorPosition(ctx)
	if err != nil {
		wrapped := b.gate.OperationError("cursor-position", err)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, errors.Join(ctxErr, wrapped)
		}
		return 0, 0, wrapped
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if err := b.gate.EnsureOpen(); err != nil {
		return 0, 0, err
	}
	return x, y, nil
}

// SetShadeByID changes true KWin titlebar shading only where supported.
// It never emulates the feature with minimization or window opacity.
func (b *ownerState) SetShadeByID(ctx context.Context, id string, on bool) error {
	if err := b.checkAvailable("shade-when-supported"); err != nil {
		return err
	}
	backend, ok := b.backend.(interface {
		SetShadeByID(context.Context, string, bool) error
	})
	if !ok {
		return b.gate.OperationError("shade-when-supported", window.ErrNotSupported)
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.mutationResult(ctx, "shade-when-supported", backend.SetShadeByID(ctx, id, on))
}

// TileWindowByID assigns the native KWin custom tile containing an absolute
// compositor-logical position. Backends without native tiling fail explicitly.
func (b *ownerState) TileWindowByID(ctx context.Context, id string, x, y int) error {
	if err := b.checkAvailable("tile-window"); err != nil {
		return err
	}
	backend, ok := b.backend.(interface {
		TileWindowByID(context.Context, string, int, int) error
	})
	if !ok {
		return b.gate.OperationError("tile-window", window.ErrNotSupported)
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.mutationResult(ctx, "tile-window", backend.TileWindowByID(ctx, id, x, y))
}

// FloatWindowByID removes a window from its native KWin tile.
func (b *ownerState) FloatWindowByID(ctx context.Context, id string) error {
	if err := b.checkAvailable("float-window"); err != nil {
		return err
	}
	backend, ok := b.backend.(interface {
		FloatWindowByID(context.Context, string) error
	})
	if !ok {
		return b.gate.OperationError("float-window", window.ErrNotSupported)
	}
	ctx, cancel := b.gate.BackendContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.mutationResult(ctx, "float-window", backend.FloatWindowByID(ctx, id))
}

// mutationResult does not acknowledge a window or desktop mutation after
// its caller has withdrawn authorization or its owning session has closed.
// Preserve concurrent backend errors for diagnosis rather than hiding them.
func (b *ownerState) mutationResult(ctx context.Context, operation string, backendErr error) error {
	result := b.gate.OperationError(operation, backendErr)
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		return errors.Join(ctxErr, b.gate.EnsureOpen(), result)
	}
	if sessionErr := b.gate.EnsureOpen(); sessionErr != nil {
		return errors.Join(sessionErr, result)
	}
	return result
}

// Title returns the latest title observed through Info or discovery.
func (w *Target) Title() string {
	if w == nil {
		return ""
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.snapshot == nil {
		return w.initial.Title
	}
	return w.snapshot.Title
}

// CachedInfo returns the last authoritative window metadata used to create or
// refresh this handle. It does not query the window manager. Callers that need
// current geometry or focus state should use Info; callers crossing into
// another semantic subsystem during a compositor stall can use this bounded
// snapshot without issuing a second discovery request.
func (w *Target) CachedInfo() window.Info {
	if w == nil {
		return window.Info{}
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.snapshot == nil {
		return w.initial
	}
	return *w.snapshot
}

// Info refreshes and returns authoritative window state.
func (w *Target) Info(ctx context.Context) (window.Info, error) {
	backend, err := w.backend("info")
	if err != nil {
		return window.Info{}, err
	}
	ctx, cancel := w.owner.gate.BackendContext(ctx)
	defer cancel()
	info, err := w.readCurrentInfo(ctx, backend, "info")
	if err != nil {
		return window.Info{}, err
	}
	w.mu.Lock()
	if w.snapshot != nil {
		*w.snapshot = info
	} else if info != w.initial {
		w.snapshot = new(window.Info)
		*w.snapshot = info
	}
	w.mu.Unlock()
	return info, nil
}

// Active checks focus while retaining the target's stable identity proof.
func (w *Target) Active(ctx context.Context) (bool, error) {
	if contextutil.X11ActivationLookup(ctx) {
		backend, err := w.backend("info")
		if err != nil {
			return false, err
		}
		if x11, ok := backend.(*window.X11Backend); ok {
			backendCtx, cancel := w.owner.gate.BackendContext(ctx)
			defer cancel()
			info, err := w.readAndValidateIdentity(backendCtx, x11.FocusIdentityByID, "info")
			return info.Active, err
		}
	}
	info, err := w.Info(ctx)
	return info.Active, err
}

func (w *Target) readCurrentInfo(ctx context.Context, backend window.IDManager, operation string) (window.Info, error) {
	if x11, ok := backend.(*window.X11Backend); ok && contextutil.X11GeometryLookup(ctx) {
		return w.readAndValidateIdentity(ctx, x11.GeometryInfoByID, operation)
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok && contextutil.KWinStackingInfo(ctx) {
		return w.readAndValidateIdentity(ctx, kwin.StackingInfoByID, operation)
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok && contextutil.KWinDesktopAssignmentInfo(ctx) {
		return w.readAndValidateIdentity(ctx, kwin.DesktopAssignmentInfoByID, operation)
	}
	return w.readAndValidateIdentity(ctx, backend.InfoByID, operation)
}

func (w *Target) readAndValidateIdentity(ctx context.Context, read func(context.Context, string) (window.Info, error), operation string) (window.Info, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return window.Info{}, ctxErr
	}
	info, err := read(ctx, w.initial.NativeID)
	// A backend may acknowledge a read after caller cancellation. Do not
	// expose private window data or mutate the cached handle in that case.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return window.Info{}, ctxErr
	}
	if sessionErr := w.owner.gate.EnsureOpen(); sessionErr != nil {
		return window.Info{}, sessionErr
	}
	if err != nil {
		return window.Info{}, w.owner.gate.OperationError(operation, err)
	}
	if !SameIdentity(info, w.initial) {
		return window.Info{}, ErrIdentityChanged
	}
	info.NativeID = w.initial.NativeID
	return info, nil
}

func (w *Target) backend(operation string) (window.IDManager, error) {
	if w == nil || w.owner == nil {
		return nil, capability.ErrNilSession
	}
	if err := w.owner.checkAvailable(operation); err != nil {
		return nil, err
	}
	backend, ok := w.owner.backend.(window.IDManager)
	if !ok {
		return nil, w.owner.gate.OperationError(
			operation,
			fmt.Errorf(
				"perfuncted: window backend does not support stable handles: %w",
				window.ErrNotSupported,
			),
		)
	}
	return backend, nil
}

func (w *Target) mutate(ctx context.Context, backend window.IDManager, operation string, apply func(context.Context) error) error {
	ctx, cancel := w.owner.gate.BackendContext(ctx)
	defer cancel()
	// A native identifier can be reused after discovery. Confirm that it
	// still addresses the selected window before sending a mutation.
	read := backend.InfoByID
	if identity, ok := backend.(*window.X11Backend); ok {
		read = identity.IdentityByID
	}
	if _, err := w.readAndValidateIdentity(ctx, read, operation); err != nil {
		return err
	}
	return w.owner.mutationResult(ctx, operation, apply(ctx))
}

// Activate focuses the window.
func (w *Target) Activate(ctx context.Context) error {
	backend, err := w.backend("activate")
	if err != nil {
		return err
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok {
		return w.mutateMatchingKWin(ctx, "activate", kwin.ActivateMatchingWindow)
	}
	return w.mutate(ctx, backend, "activate", func(ctx context.Context) error {
		return backend.ActivateByID(ctx, w.initial.NativeID)
	})
}

func (w *Target) mutateMatchingKWin(ctx context.Context, operation string, apply func(context.Context, window.Info) (bool, error)) error {
	ctx, cancel := w.owner.gate.BackendContext(ctx)
	defer cancel()
	matched, err := apply(ctx, w.initial)
	if mutationErr := w.owner.mutationResult(ctx, operation, err); mutationErr != nil {
		return mutationErr
	}
	if !matched {
		return ErrIdentityChanged
	}
	return nil
}

func (w *Target) mutateMatchingGeometry(ctx context.Context, operation string, apply func(context.Context) error) error {
	ctx, cancel := w.owner.gate.BackendContext(ctx)
	defer cancel()
	return w.owner.mutationResult(ctx, operation, apply(ctx))
}

// Bind validation at the concrete call site. Neither backend retains the
// callback or the target after the checked mutation returns.
func (w *Target) geometryValidator(ctx context.Context) func(window.Info) error {
	return func(info window.Info) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.owner.gate.EnsureOpen(); err != nil {
			return err
		}
		if !SameIdentity(info, w.initial) {
			return ErrIdentityChanged
		}
		return nil
	}
}

// Move positions the window at x and y. Negative coordinates are valid for a
// monitor left of or above the primary one; a coordinate no backend can carry
// is rejected with ErrInvalidArgument.
//
//nolint:dupl // Keep position validation distinct from size validation before selecting the native mutation.
func (w *Target) Move(ctx context.Context, x int, y int) error {
	backend, err := w.backend("move")
	if err != nil {
		return err
	}
	if err := window.ValidatePosition(x, y); err != nil {
		return w.owner.gate.OperationError("move", err)
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok {
		return w.mutateMatchingKWin(ctx, "move", func(ctx context.Context, expected window.Info) (bool, error) {
			return kwin.MoveMatchingWindow(ctx, expected, x, y)
		})
	}
	if sway, ok := backend.(*window.SwayManager); ok {
		return w.mutateMatchingGeometry(ctx, "move", func(ctx context.Context) error {
			return sway.MoveWindowIf(ctx, w.initial.NativeID, x, y, w.geometryValidator(ctx))
		})
	}
	if x11, ok := backend.(*window.X11Backend); ok {
		return w.mutateMatchingGeometry(ctx, "move", func(ctx context.Context) error {
			return x11.MoveWindowIf(ctx, w.initial.NativeID, x, y, w.geometryValidator(ctx))
		})
	}
	return w.mutate(ctx, backend, "move", func(ctx context.Context) error {
		return backend.MoveByID(ctx, w.initial.NativeID, x, y)
	})
}

// Resize changes the window size to width by height. Both edges must be
// positive and within the geometry range every backend can represent; anything
// else is rejected with ErrInvalidArgument rather than sent to a compositor that
// would truncate it.
//
//nolint:dupl // Keep size validation distinct from position validation before selecting the native mutation.
func (w *Target) Resize(
	ctx context.Context,
	width int,
	height int,
) error {
	backend, err := w.backend("resize")
	if err != nil {
		return err
	}
	if err := window.ValidateSize(width, height); err != nil {
		return w.owner.gate.OperationError("resize", err)
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok {
		return w.mutateMatchingKWin(ctx, "resize", func(ctx context.Context, expected window.Info) (bool, error) {
			return kwin.ResizeMatchingWindow(ctx, expected, width, height)
		})
	}
	if sway, ok := backend.(*window.SwayManager); ok {
		return w.mutateMatchingGeometry(ctx, "resize", func(ctx context.Context) error {
			return sway.ResizeWindowIf(ctx, w.initial.NativeID, width, height, w.geometryValidator(ctx))
		})
	}
	if x11, ok := backend.(*window.X11Backend); ok {
		return w.mutateMatchingGeometry(ctx, "resize", func(ctx context.Context) error {
			return x11.ResizeWindowIf(ctx, w.initial.NativeID, width, height, w.geometryValidator(ctx))
		})
	}
	return w.mutate(ctx, backend, "resize", func(ctx context.Context) error {
		return backend.ResizeByID(ctx, w.initial.NativeID, width, height)
	})
}

// Close requests that the window close.
func (w *Target) Close(ctx context.Context) error {
	backend, err := w.backend("close")
	if err != nil {
		return err
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok {
		return w.mutateMatchingKWin(ctx, "close", kwin.CloseMatchingWindow)
	}
	if sway, ok := backend.(*window.SwayManager); ok {
		backendCtx522, cancel := w.owner.gate.BackendContext(ctx)
		defer cancel()
		err := sway.CloseWindowIf(backendCtx522, w.initial.NativeID, func(info window.Info) error {
			if err := w.owner.gate.EnsureOpen(); err != nil {
				return err
			}
			if !SameIdentity(info, w.initial) {
				return ErrIdentityChanged
			}
			return nil
		})
		return w.owner.mutationResult(backendCtx522, "close", err)
	}
	return w.mutate(ctx, backend, "close", func(ctx context.Context) error {
		return backend.CloseWindowByID(ctx, w.initial.NativeID)
	})
}

// Minimize minimizes the window.
func (w *Target) Minimize(ctx context.Context) error {
	backend, err := w.backend("minimize")
	if err != nil {
		return err
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok {
		return w.mutateMatchingKWin(ctx, "minimize", kwin.MinimizeMatchingWindow)
	}
	return w.mutate(ctx, backend, "minimize", func(ctx context.Context) error {
		return backend.MinimizeByID(ctx, w.initial.NativeID)
	})
}

// Maximize maximizes the window.
func (w *Target) Maximize(ctx context.Context) error {
	backend, err := w.backend("maximize")
	if err != nil {
		return err
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok {
		return w.mutateMatchingKWin(ctx, "maximize", kwin.MaximizeMatchingWindow)
	}
	return w.mutate(ctx, backend, "maximize", func(ctx context.Context) error {
		return backend.MaximizeByID(ctx, w.initial.NativeID)
	})
}

// Fullscreen makes the window occupy the screen.
func (w *Target) Fullscreen(ctx context.Context) error {
	return w.setFullscreen(ctx, true)
}

// Unfullscreen restores the window from fullscreen mode.
func (w *Target) Unfullscreen(ctx context.Context) error {
	return w.setFullscreen(ctx, false)
}

func (w *Target) setFullscreen(ctx context.Context, enabled bool) error {
	backend, err := w.backend("fullscreen")
	if err != nil {
		return err
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok {
		return w.mutateMatchingKWin(ctx, "fullscreen", func(ctx context.Context, expected window.Info) (bool, error) {
			return kwin.SetMatchingWindowFullscreen(ctx, expected, enabled)
		})
	}
	if sway, ok := backend.(*window.SwayManager); ok {
		backendCtx, cancel := w.owner.gate.BackendContext(ctx)
		defer cancel()
		err := sway.SetFullscreenIf(backendCtx, w.initial.NativeID, enabled, func(info window.Info) error {
			if err := backendCtx.Err(); err != nil {
				return err
			}
			if err := w.owner.gate.EnsureOpen(); err != nil {
				return err
			}
			if !SameIdentity(info, w.initial) {
				return ErrIdentityChanged
			}
			return nil
		})
		return w.owner.mutationResult(backendCtx, "fullscreen", err)
	}
	return w.mutate(ctx, backend, "fullscreen", func(ctx context.Context) error {
		if enabled {
			return backend.FullscreenByID(ctx, w.initial.NativeID)
		}
		return backend.UnfullscreenByID(ctx, w.initial.NativeID)
	})
}

// Restore returns the window to its normal state.
func (w *Target) Restore(ctx context.Context) error {
	backend, err := w.backend("restore")
	if err != nil {
		return err
	}
	if kwin, ok := backend.(*window.KWinScriptManager); ok {
		return w.mutateMatchingKWin(ctx, "restore", kwin.RestoreMatchingWindow)
	}
	return w.mutate(ctx, backend, "restore", func(ctx context.Context) error {
		return backend.RestoreByID(ctx, w.initial.NativeID)
	})
}

type Owner struct{ *ownerState }
type Handle struct{ *ownerState }

func New(gate capability.BoundedAuthority, backend window.Manager) *Owner {
	return &Owner{&ownerState{gate: gate, backend: backend}}
}
func (o *Owner) Handle() Handle {
	if o == nil {
		return Handle{}
	}
	return Handle{o.ownerState}
}
func (o *Owner) Install(backend window.Manager) { o.backend = backend }
func (o *Owner) Backend() window.Manager {
	if o == nil {
		return nil
	}
	return o.backend
}
func (o *Owner) Close() error {
	if o == nil {
		return nil
	}
	return o.close()
}
func (o *Owner) CheckAvailable(op string) error {
	if o == nil {
		return capability.ErrNilSession
	}
	return o.checkAvailable(op)
}

// Target owns its cache and immutable native binding; root retains the
// session-identity proof used when coordinating other capabilities.
type Target struct {
	owner    *ownerState
	mu       sync.RWMutex
	initial  window.Info
	snapshot *window.Info // Allocated on the first refresh that changes the discovery snapshot.
}

// Target returns a fresh value for embedding in a handle. Never copy it after first use.
func (o *Owner) Target(info window.Info) Target {
	info.NativeID = info.StableID()
	return Target{owner: o.ownerState, initial: info}
}

func (o *Owner) discoveryLister(ctx context.Context, match window.Match) func(context.Context) ([]window.Info, error) {
	list := o.backend.List
	if sway, ok := o.backend.(*window.SwayManager); ok && contextutil.WindowDiscoveryStartup(ctx) {
		list = sway.InitialWindowList
	} else if x11, ok := o.backend.(*window.X11Backend); ok && match.TitleContains != "" {
		list = func(ctx context.Context) ([]window.Info, error) {
			return x11.ListByTitle(ctx, match.TitleContains)
		}
	} else if match.Active != nil && *match.Active {
		if backend, ok := o.backend.(interface {
			ListActive(context.Context) ([]window.Info, error)
		}); ok {
			list = backend.ListActive
		}
	}
	return list
}

// Discover binds matches directly to the caller's handle type. The result is
// released to the caller only after the final context and session checks.
func Discover[T any](ctx context.Context, o *Owner, match window.Match, bind func(window.Info) T) ([]T, error) {
	if err := match.Validate(); err != nil {
		return nil, errors.Join(capability.ErrInvalidArgument, err)
	}
	if err := o.CheckAvailable("discover"); err != nil {
		return nil, err
	}
	ctx, cancel := o.gate.BackendContext(ctx)
	defer cancel()
	list := o.discoveryLister(ctx, match)
	infos, err := list(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if sessionErr := o.gate.EnsureOpen(); sessionErr != nil {
		return nil, sessionErr
	}
	if err != nil {
		return nil, o.gate.OperationError("discover", err)
	}
	// Only unfiltered discovery knows the exact number of handles up front.
	// A narrow selection should not keep the full inventory's capacity.
	targets := []T{}
	if match == (window.Match{}) {
		targets = make([]T, len(infos))
		for i := range infos {
			targets[i] = bind(infos[i])
		}
	} else {
		matches := match.Matches
		if match.TitleContains != "" && len(infos) > 1 {
			matches = window.CompileMatch(match).Matches
		}
		for i := range infos {
			if matches(infos[i]) {
				targets = append(targets, bind(infos[i]))
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := o.gate.EnsureOpen(); err != nil {
		return nil, err
	}
	return targets, nil
}
func (w *Target) Native() string {
	if w == nil {
		return ""
	}
	return w.initial.NativeID
}

// InitialInfo returns the immutable discovery evidence for this handle.
func (w *Target) InitialInfo() window.Info {
	if w == nil {
		return window.Info{}
	}
	return w.initial
}

// ErrIdentityChanged is the stable-handle identity failure.
var ErrIdentityChanged = errors.New("perfuncted: selected window identity changed")

// LaunchPID supplies process-group evidence after the launcher exits. Only
// an identity-checked refresh of a matching X11 window can fill a missing PID.
func LaunchPID(ctx context.Context, info window.Info, match window.Match, requireGroup bool, refresh func(context.Context) (window.Info, error)) int32 {
	if !requireGroup || info.PID != 0 || info.ID == 0 || info.Backend != "" {
		return info.PID
	}
	var pid int32
	fresh, err := refresh(context.WithValue(ctx, x11.LaunchPIDKey{}, &pid))
	if err != nil || !match.Matches(fresh) {
		return 0
	}
	return pid
}

// SameIdentity compares immutable application and native identity evidence.
func SameIdentity(a, b window.Info) bool {
	return a.StableID() == b.StableID() && a.PID == b.PID && a.AppID == b.AppID && a.Class == b.Class &&
		a.KWinOwner == b.KWinOwner && a.SessionID == b.SessionID
}
