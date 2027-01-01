package perfuncted

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"

	"github.com/nskaggs/perfuncted/v2/window"
)

var (
	// ErrWindowNotFound indicates that no window satisfies a match.
	ErrWindowNotFound = window.ErrWindowNotFound
	// ErrWindowAmbiguous indicates that a match satisfies multiple windows.
	ErrWindowAmbiguous = window.ErrWindowAmbiguous
	// ErrApplicationExited indicates that an application exited before the
	// requested window appeared.
	ErrApplicationExited = errors.New("application exited before window appeared")
)

// WindowID is an opaque identifier scoped to the Session that created it.
type WindowID struct {
	session *sessionCore
	native  string
}

// String returns the native identifier represented by id.
func (id WindowID) String() string {
	return id.native
}

// windowState binds a domain target to the original session for cross-capability
// operations. The target owns its own cache; no public wrapper is retained.
type windowState struct {
	id WindowID
	sessionwindow.Target
}

func (w *windowState) ID() WindowID {
	if w == nil {
		return WindowID{}
	}
	return w.id
}
func (w *windowState) Title() string                                 { return w.target().Title() }
func (w *windowState) CachedInfo() window.Info                       { return w.target().CachedInfo() }
func (w *windowState) Info(ctx context.Context) (window.Info, error) { return w.target().Info(ctx) }
func (w *windowState) Activate(ctx context.Context) error            { return w.target().Activate(ctx) }
func (w *windowState) Move(ctx context.Context, x, y int) error      { return w.target().Move(ctx, x, y) }
func (w *windowState) Resize(ctx context.Context, width, height int) error {
	return w.target().Resize(ctx, width, height)
}
func (w *windowState) Close(ctx context.Context) error        { return w.target().Close(ctx) }
func (w *windowState) Minimize(ctx context.Context) error     { return w.target().Minimize(ctx) }
func (w *windowState) Maximize(ctx context.Context) error     { return w.target().Maximize(ctx) }
func (w *windowState) Fullscreen(ctx context.Context) error   { return w.target().Fullscreen(ctx) }
func (w *windowState) Unfullscreen(ctx context.Context) error { return w.target().Unfullscreen(ctx) }
func (w *windowState) Restore(ctx context.Context) error      { return w.target().Restore(ctx) }

func (w *windowState) target() *sessionwindow.Target {
	if w == nil {
		return nil
	}
	return &w.Target
}
func (b *windowBundleState) List(ctx context.Context, match window.Match) ([]*windowState, error) {
	if b == nil {
		return nil, ErrNilSession
	}
	return sessionwindow.Discover(ctx, b.owner, match, b.window)
}
func (b *windowBundleState) window(info window.Info) *windowState {
	w := &windowState{Target: b.owner.Target(info)}
	w.id = WindowID{session: b.session, native: w.Native()}
	return w
}

// WaitClosed waits until the authoritative backend no longer reports w.
func (w *windowState) WaitClosed(ctx context.Context, options ...WaitOption) error {
	if w == nil || w.id.session == nil {
		return ErrNilSession
	}
	return w.id.session.Wait(ctx, windowClosed(w), options...)
}

// Find returns exactly one matching window.
func (b *windowBundleState) Find(
	ctx context.Context,
	match window.Match,
) (*windowState, error) {
	windows, err := b.List(ctx, match)
	if err != nil {
		return nil, err
	}
	switch len(windows) {
	case 0:
		return nil, b.operationError("discover", fmt.Errorf("%s: %w", match.String(), ErrWindowNotFound))
	case 1:
		return windows[0], nil
	default:
		return nil, b.operationError(
			"discover",
			fmt.Errorf(
				"%s matched %d windows: %w",
				match.String(),
				len(windows),
				ErrWindowAmbiguous,
			),
		)
	}
}

// Wait waits for match to identify exactly one window.
func (b *windowBundleState) Wait(
	ctx context.Context,
	match window.Match,
	options ...WaitOption,
) (*windowState, error) {
	if b == nil || b.session == nil {
		return nil, ErrNilSession
	}
	if err := validateWindowMatch(match); err != nil {
		return nil, err
	}
	var matched *windowState
	condition := sessionCondition(
		"window "+match.String(),
		func(ctx context.Context, _ *sessionCore) (bool, error) {
			candidates, err := b.List(ctx, match)
			if err != nil || len(candidates) != 1 {
				return false, err
			}
			matched = candidates[0]
			return true, nil
		},
		CapabilityWindows,
	)
	if err := b.session.Wait(ctx, condition, options...); err != nil {
		return nil, err
	}
	return matched, nil
}

// WaitForWindow waits for a window belonging to the application's process
// group. When the backend has no PID data, match must identify one window.
func (a *applicationState) WaitForWindow(
	ctx context.Context,
	match window.Match,
) (*windowState, error) {
	if a == nil || a.session == nil {
		return nil, ErrNilSession
	}
	if err := validateWindowMatch(match); err != nil {
		return nil, err
	}
	var matched *windowState
	condition := sessionCondition(
		"application window "+match.String(),
		func(ctx context.Context, _ *sessionCore) (bool, error) {
			exited, err := a.windowWaitStatus()
			if err != nil {
				return false, err
			}
			candidates, err := a.session.windows.List(ctx, match)
			if err != nil {
				return false, err
			}
			owned := make([]*windowState, 0, len(candidates))
			hasPID := false
			for _, candidate := range candidates {
				pid := sessionwindow.LaunchPID(ctx, candidate.CachedInfo(), match, exited, candidate.Info)
				if pid > 0 {
					hasPID = true
					if a.proc.ContainsPID(pid) {
						owned = append(owned, candidate)
					}
				}
			}
			if hasPID {
				candidates = owned
			}
			if len(candidates) != 1 {
				return false, nil
			}
			leaderExited, err := a.windowWaitStatus()
			if err != nil {
				return false, err
			}
			// A successful launcher may leave a live GUI child in its group.
			// Once reaped, accept only a window with verified group membership.
			if leaderExited && !hasPID {
				return false, nil
			}
			matched = candidates[0]
			return true, nil
		},
		CapabilityWindows,
	)
	if err := a.session.Wait(ctx, condition); err != nil {
		return nil, err
	}
	return matched, nil
}

func (a *applicationState) windowWaitStatus() (leaderExited bool, err error) {
	if !a.Exited() {
		return false, nil
	}
	if a.err != nil || !a.proc.GroupAlive() {
		return true, ErrApplicationExited
	}
	return true, nil
}

// Window is a detached, non-owning handle to a stable session-bound target.
type Window struct {
	state *windowState
	scope operationScope
}

func (w *Window) privateState() *windowState {
	if w == nil {
		return nil
	}
	return w.state
}

func wrapWindow(w *windowState, scope operationScope) *Window {
	if w == nil {
		return nil
	}
	return &Window{state: w, scope: scope}
}

// ID returns the opaque session-scoped identifier.
func (w *Window) ID() WindowID {
	return w.privateState().ID()
}

// Title returns the latest title observed through Info or discovery.
func (w *Window) Title() string {
	return w.privateState().Title()
}

// CachedInfo returns the last authoritative window metadata used to create or
// refresh this handle. It does not query the window manager. Callers that need
// current geometry or focus state should use Info; callers crossing into
// another semantic subsystem during a compositor stall can use this bounded
// snapshot without issuing a second discovery request.
func (w *Window) CachedInfo() window.Info {
	return w.privateState().CachedInfo()
}

// List returns every window satisfying match.
func (s WindowBundle) listContext(
	ctx context.Context,
	match window.Match,
) ([]*Window, error) {
	if s.state == nil {
		return nil, ErrNilSession
	}
	return sessionwindow.Discover(ctx, s.state.owner, match, func(info window.Info) *Window {
		return wrapWindow(s.state.window(info), s.scope)
	})
}

// GeometryByID reports the frame bounds of a uniquely identified window in
// backend coordinates.
func (s WindowBundle) GeometryByID(id string) (_ image.Rectangle, err error) {
	// A canonical KWin UUID already names the requested frame. Other IDs
	// still go through the resolver, which also supports numeric aliases.
	if backend, ok := s.state.backend().(*window.KWinScriptManager); ok &&
		len(id) == 38 && id[0] == '{' && id[37] == '}' {
		ctx, op, beginErr := s.operationScope().begin(scopeMedium, 0)
		if beginErr != nil {
			return image.Rectangle{}, beginErr
		}
		defer op.Finish(&err)
		if availableErr := s.state.checkAvailable("discover"); availableErr != nil {
			return image.Rectangle{}, availableErr
		}
		ctx, cancel := (bundleAdmission{&s.state.bundleBase}).BackendContext(ctx)
		defer cancel()
		bounds, readErr := backend.GeometryByID(ctx, id)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return image.Rectangle{}, ctxErr
		}
		if sessionErr := s.state.session.ensureOpen(); sessionErr != nil {
			return image.Rectangle{}, sessionErr
		}
		if errors.Is(readErr, ErrWindowNotFound) {
			return image.Rectangle{}, fmt.Errorf("window id %q: %w", id, ErrWindowNotFound)
		}
		return bounds, s.state.operationError("discover", readErr)
	}

	target, err := s.ResolveID(id, true)
	if err != nil {
		return image.Rectangle{}, err
	}
	info, err := target.Info()
	if err != nil {
		return image.Rectangle{}, err
	}
	return image.Rect(info.X, info.Y, info.X+info.W, info.Y+info.H), nil
}

// WatchInfo emits the initial window list and each subsequent changed list.
// Backend notifications wake the watch early. The interval controls periodic
// refreshes for changes the backend does not report.
//
//nolint:gocyclo // Snapshot, notification, refresh and termination share one observation loop.
func (s WindowBundle) WatchInfo(match window.Match, includeGeometry bool, interval time.Duration, emit func([]window.Info) error) error {
	if s.scope.core == nil {
		return ErrNilSession
	}
	if interval <= 0 || emit == nil {
		return fmt.Errorf("window watch requires a positive refresh interval and an output callback: %w", ErrInvalidArgument)
	}
	ctx, _, err := s.scope.begin(scopeStream, 0)
	if err != nil {
		return err
	}
	core := s.scope.core
	var events <-chan window.Event
	if _, ok := s.state.backend().(window.EventSource); ok {
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		events, err = s.WithContext(streamCtx).Events()
		if err != nil && !errors.Is(err, ErrUnsupported) && !errors.Is(err, ErrUnavailable) {
			return err
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var last []window.Info
	haveSnapshot := false
	for {
		if err := core.waitState(ctx); err != nil {
			return err
		}
		epoch := core.waitChangesFor(waitWindowSource)
		wins, err := s.ListInfo(match, includeGeometry)
		if err != nil && !errors.Is(err, window.ErrWindowNotFound) {
			return err
		}
		if err == nil {
			if match != (window.Match{}) {
				wins = slices.DeleteFunc(wins, func(info window.Info) bool { return !match.Matches(info) })
			}
			if !haveSnapshot || !slices.Equal(wins, last) {
				if err := core.waitState(ctx); err != nil {
					return err
				}
				last, haveSnapshot = slices.Clone(wins), true
				if err := emit(wins); err != nil {
					return err
				}
			}
		}
		select {
		case <-ctx.Done():
			return contextutil.ErrorWithCause(ctx)
		case <-core.ctx.Done():
			return ErrSessionClosed
		case <-waitEpochDone(epoch):
		case _, open := <-events:
			if !open {
				events = nil
			}
		case <-ticker.C:
		}
	}
}

// ListInfo refreshes the windows matched at discovery and reports their current
// metadata in discovery order. A missing or replaced window fails the read.
// Geometry is omitted when includeGeometry is false.
func (s WindowBundle) ListInfo(match window.Match, includeGeometry bool) ([]window.Info, error) {
	if backend, ok := s.state.backend().(*window.KWinScriptManager); ok {
		if match == (window.Match{}) && contextutil.KWinInventorySnapshot(s.scope.ctx) {
			return s.refreshWindowList(backend.List, nil, includeGeometry)
		}
		return s.refreshKWinWindowSelection(backend, match, includeGeometry)
	}
	if match == (window.Match{}) {
		switch backend := s.state.backend().(type) {
		case *window.X11Backend:
			read := backend.List
			if !includeGeometry {
				read = backend.ListMetadata
			}
			return s.refreshWindowList(backend.ListIdentities, read, includeGeometry)
		case *window.SwayManager:
			return s.refreshWindowList(backend.InitialWindowList, backend.List, includeGeometry)
		case *window.GnomeNativeManager:
			return s.refreshWindowList(backend.List, backend.List, includeGeometry)
		}
	}
	handles, err := s.List(match)
	if err != nil {
		return nil, err
	}
	if len(handles) > 1 {
		if backend, ok := s.state.backend().(*window.SwayManager); ok {
			// Share one fresh observation while retaining the identity of
			// every handle returned by discovery.
			discover := func(context.Context) ([]window.Info, error) {
				discovered := make([]window.Info, len(handles))
				for i, handle := range handles {
					discovered[i] = handle.CachedInfo()
				}
				return discovered, nil
			}
			return s.refreshWindowList(discover, backend.List, includeGeometry)
		}
	}
	return readWindowHandleInfos(handles, includeGeometry)
}

func readWindowHandleInfos(handles []*Window, includeGeometry bool) ([]window.Info, error) {
	infos := make([]window.Info, 0, len(handles))
	for _, handle := range handles {
		info, err := handle.Info()
		if err != nil {
			return nil, err
		}
		if !includeGeometry {
			omitWindowGeometry(&info)
		}
		infos = append(infos, info)
	}
	return infos, nil
}

func (s WindowBundle) refreshKWinWindowSelection(backend *window.KWinScriptManager, match window.Match, includeGeometry bool) (_ []window.Info, err error) {
	if validateErr := match.Validate(); validateErr != nil {
		return nil, errors.Join(ErrInvalidArgument, validateErr)
	}
	ctx, op, err := s.operationScope().begin(scopeMedium, 0)
	if err != nil {
		return nil, err
	}
	defer op.Finish(&err)
	if err := s.state.checkAvailable("discover"); err != nil {
		return nil, err
	}
	ctx, cancel := (bundleAdmission{&s.state.bundleBase}).BackendContext(ctx)
	defer cancel()
	discovered := make([]window.Info, 0)
	activeOnly := match.Active != nil && *match.Active
	current, readErr := backend.RefreshWindowSelection(ctx, activeOnly, func(infos []window.Info) ([]string, error) {
		if err := s.windowSnapshotError(ctx, "discover", nil); err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(infos))
		for _, info := range infos {
			if match.Matches(info) {
				discovered = append(discovered, info)
				ids = append(ids, info.StableID())
			}
		}
		if len(ids) != 0 {
			return ids, s.state.checkAvailable("info")
		}
		return ids, nil
	})
	if err := s.windowSnapshotError(ctx, "info", readErr); err != nil {
		return nil, err
	}
	return s.reconcileWindowSnapshots(ctx, discovered, current, includeGeometry)
}

func (s WindowBundle) refreshWindowList(discover, read func(context.Context) ([]window.Info, error), includeGeometry bool) (_ []window.Info, err error) {
	ctx, op, err := s.operationScope().begin(scopeMedium, 0)
	if err != nil {
		return nil, err
	}
	defer op.Finish(&err)
	if availableErr366 := s.state.checkAvailable("discover"); availableErr366 != nil {
		return nil, availableErr366
	}
	ctx, cancel := (bundleAdmission{&s.state.bundleBase}).BackendContext(ctx)
	defer cancel()
	discovered, err := discover(ctx)
	if snapshotErr := s.windowSnapshotError(ctx, "discover", err); snapshotErr != nil {
		return nil, snapshotErr
	}
	if len(discovered) == 0 {
		return []window.Info{}, nil
	}
	if read == nil {
		if !includeGeometry {
			for i := range discovered {
				omitWindowGeometry(&discovered[i])
			}
		}
		return discovered, s.windowSnapshotError(ctx, "discover", nil)
	}
	if availableErr378 := s.state.checkAvailable("info"); availableErr378 != nil {
		return nil, availableErr378
	}

	// Reuse a fresh authoritative snapshot across the selected handles and
	// keep their membership and identity checks in discovery order.
	current, err := read(ctx)
	if snapshotErr385 := s.windowSnapshotError(ctx, "info", err); snapshotErr385 != nil {
		return nil, snapshotErr385
	}
	return s.reconcileWindowSnapshots(ctx, discovered, current, includeGeometry)
}

func (s WindowBundle) reconcileWindowSnapshots(ctx context.Context, discovered, current []window.Info, includeGeometry bool) ([]window.Info, error) {
	byID := make(map[string]window.Info, len(current))
	for _, info := range current {
		byID[info.StableID()] = info
	}
	for i, earlier := range discovered {
		info, ok := byID[earlier.StableID()]
		if !ok {
			return nil, s.state.operationError("info", ErrWindowNotFound)
		}
		if !sessionwindow.SameIdentity(info, earlier) {
			return nil, sessionwindow.ErrIdentityChanged
		}
		if !includeGeometry {
			omitWindowGeometry(&info)
		}
		discovered[i] = info
	}
	if err := s.windowSnapshotError(ctx, "info", nil); err != nil {
		return nil, err
	}
	return discovered, nil
}

func omitWindowGeometry(info *window.Info) {
	info.X, info.Y, info.W, info.H = 0, 0, 0, 0
	info.FrameGeometry, info.ClientGeometry = window.Geometry{}, window.Geometry{}
}

func (s WindowBundle) windowSnapshotError(ctx context.Context, operation string, readErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.state.session.ensureOpen(); err != nil {
		return err
	}
	return s.state.operationError(operation, readErr)
}

// ResolveID selects the exact native identifier, with a numeric alias fallback.
// When unique is true, more than one matching native or numeric ID is an error.
//
//nolint:gocyclo // Exact-ID discovery uses backend-specific snapshots and revalidation before constructing a stable handle.
func (s WindowBundle) ResolveID(id string, unique bool) (_ *Window, err error) {
	if id == "" {
		return nil, fmt.Errorf("window ID must be non-empty: %w", window.ErrInvalidArgument)
	}
	ctx, op, err := s.operationScope().begin(scopeMedium, 0)
	if err != nil {
		return nil, err
	}
	defer op.Finish(&err)

	base := 10
	if len(id) >= 2 && id[0] == '0' && strings.ContainsRune("xXoObB", rune(id[1])) {
		base = 0
	}
	number, numberErr := strconv.ParseUint(id, base, 64)
	var readClient func(context.Context, string) (window.Info, error)
	switch backend := s.state.backend().(type) {
	case *window.X11Backend:
		// X11 has one canonical decimal native ID per client. Read only the
		// requested client, with the same membership proof as enumeration.
		if numberErr == nil && number > 0 && number <= math.MaxUint32 {
			readClient = backend.InfoByID
			if contextutil.X11GeometryLookup(ctx) || contextutil.X11ActivationLookup(ctx) {
				readClient = backend.IdentityByID
			}
		}
	case *window.KWinScriptManager:
		// Opaque KWin IDs cannot have a numeric alias. Keep the existing
		// inventory resolution for callers passing numeric IDs.
		if numberErr != nil {
			readClient = backend.InfoByID
			if contextutil.KWinMutationIdentity(ctx) {
				readClient = backend.GeometryMutationInfoByID
			} else if contextutil.KWinGeometryInfo(ctx) {
				readClient = backend.GeometryInfoByID
			}
		}
	case *window.SwayManager:
		// Sway exposes one positive numeric ID per window. Its direct
		// lookup checks the full tree for duplicates, including aliases.
		if numberErr == nil && number > 0 && number <= math.MaxInt64 {
			readClient = func(ctx context.Context, _ string) (window.Info, error) {
				if contextutil.WindowDiscoveryStartup(ctx) {
					return backend.InitialWindowByID(ctx, number)
				}
				return window.FindByID(ctx, backend, number)
			}
		}
	}
	if readClient != nil {
		if availableErr467 := s.state.checkAvailable("discover"); availableErr467 != nil {
			return nil, availableErr467
		}
		info, readErr := readClient(ctx, id)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if sessionErr := s.state.session.ensureOpen(); sessionErr != nil {
			return nil, sessionErr
		}
		if errors.Is(readErr, ErrWindowNotFound) {
			return nil, fmt.Errorf("window id %q: %w", id, ErrWindowNotFound)
		}
		if readErr != nil {
			return nil, s.state.operationError("discover", readErr)
		}
		return wrapWindow(s.state.window(info), s.scope), nil
	}

	wins, err := s.listContext(ctx, window.Match{})
	if err != nil {
		return nil, err
	}
	// Exact native IDs take priority across the entire snapshot. An opaque
	// native ID such as "010" must not be shadowed by a numeric alias for 10
	// that happens to appear earlier in the listing.
	var found *Window
	for _, win := range wins {
		if win.ID().String() == id {
			if !unique {
				return win, nil
			}
			if found != nil {
				return nil, fmt.Errorf("window id %q: %w", id, window.ErrWindowAmbiguous)
			}
			found = win
		}
	}
	if found != nil {
		return found, nil
	}
	if numberErr == nil && number != 0 {
		for _, win := range wins {
			if win.CachedInfo().ID == number {
				if !unique {
					return win, nil
				}
				if found != nil {
					return nil, fmt.Errorf("window id %q: %w", id, window.ErrWindowAmbiguous)
				}
				found = win
			}
		}
	}
	if found != nil {
		return found, nil
	}
	return nil, fmt.Errorf("window id %q: %w", id, window.ErrWindowNotFound)
}

// ActivateID resolves and requests focus for the native ID. It returns the
// selected window and whether the compositor observed focus during the
// request. When no focus was observed, use the returned window to wait for it.
//
//nolint:gocyclo // Activation and observation must preserve the selected stable identity and session authorization.
func (s WindowBundle) ActivateID(id string) (_ *Window, focused bool, err error) {
	var requestActivate func(context.Context, string) (window.Info, error)
	var reportsFocus bool
	switch backend := s.state.backend().(type) {
	case *window.KWinScriptManager:
		if len(id) == 38 && id[0] == '{' && id[37] == '}' {
			requestActivate, reportsFocus = backend.ActivateWindowByID, true
		}
	case *window.SwayManager:
		native, parseErr := strconv.ParseInt(id, 10, 64)
		if parseErr == nil && native > 0 && id == strconv.FormatInt(native, 10) {
			requestActivate = backend.RequestActivateByID
			if contextutil.SwayActivationObservation(s.scope.ctx) {
				reportsFocus = true
				requestActivate = func(ctx context.Context, id string) (window.Info, error) {
					before, after, activateErr := backend.RequestAndObserveActivateByID(ctx, id)
					if activateErr == nil && !sessionwindow.SameIdentity(before, after) {
						activateErr = sessionwindow.ErrIdentityChanged
					}
					return after, activateErr
				}
			}
		}
	}
	if requestActivate != nil {
		return s.requestActivateID(id, reportsFocus, requestActivate)
	}
	target, err := s.ResolveID(id, false)
	if err != nil {
		return nil, false, err
	}
	if err := target.Activate(); err != nil {
		return nil, false, err
	}
	return target, false, nil
}

// ActivateIDInSession requests focus for the native ID issued by the specified
// Sway session. The returned window can be used to verify the observed focus.
func (s WindowBundle) ActivateIDInSession(id, expectedSession string) (*Window, error) {
	backend, ok := s.state.backend().(*window.SwayManager)
	if !ok {
		return nil, fmt.Errorf("session-bound activation requires Sway: %w", ErrUnsupported)
	}
	target, _, err := s.requestActivateID(id, false, func(ctx context.Context, id string) (window.Info, error) {
		return backend.RequestActivateByIDInSession(ctx, id, expectedSession)
	})
	return target, err
}

func (s WindowBundle) requestActivateID(id string, reportsFocus bool, request func(context.Context, string) (window.Info, error)) (_ *Window, focused bool, err error) {
	ctx, op, err := s.operationScope().begin(scopeMedium, 0)
	if err != nil {
		return nil, false, err
	}
	defer op.Finish(&err)
	if err := s.state.checkAvailable("activate"); err != nil {
		return nil, false, err
	}
	info, activationErr := request(ctx, id)
	if errors.Is(activationErr, ErrWindowNotFound) {
		activationErr = fmt.Errorf("window id %q: %w", id, activationErr)
	}
	if err := s.windowSnapshotError(ctx, "activate", activationErr); err != nil {
		return nil, false, err
	}
	return wrapWindow(s.state.window(info), s.scope), reportsFocus && info.Active, nil
}

// WithKWinCloseScript scopes exact-ID close requests to one authenticated KWin
// script. A nil finish function indicates the current backend cannot reuse it.
func (s WindowBundle) WithKWinCloseScript(ctx context.Context) (context.Context, func() error) {
	if s.state != nil {
		if backend, ok := s.state.backend().(*window.KWinScriptManager); ok {
			return backend.WithCloseScript(ctx)
		}
	}
	return ctx, nil
}

// WithKWinActionScript scopes serial KWin state changes and closes to one authenticated
// script. Finish the workflow before closing the session.
func (s WindowBundle) WithKWinActionScript(ctx context.Context) (context.Context, func() error) {
	if s.state != nil {
		if backend, ok := s.state.backend().(*window.KWinScriptManager); ok {
			return backend.WithActionScript(ctx)
		}
	}
	return ctx, nil
}

// KWinActionScriptByID applies an exact-ID action within a KWin window
// script. It reports false when the workflow cannot handle the request.
func (s WindowBundle) KWinActionScriptByID(id, action string) (handled bool, err error) {
	if s.state == nil {
		return false, ErrNilSession
	}
	backend, ok := s.state.backend().(*window.KWinScriptManager)
	if !ok {
		return false, nil
	}
	ctx, op, err := s.operationScope().begin(scopeMedium, 0)
	if err != nil {
		return false, err
	}
	defer op.Finish(&err)
	if availabilityErr := s.state.checkAvailable(action); availabilityErr != nil {
		return false, availabilityErr
	}
	ctx, cancel := (bundleAdmission{&s.state.bundleBase}).BackendContext(ctx)
	defer cancel()
	handled, err = backend.ActionScriptByID(ctx, id, action)
	if errors.Is(err, ErrWindowNotFound) {
		return handled, fmt.Errorf("window id %q: %w", id, err)
	}
	return handled, s.windowSnapshotError(ctx, action, err)
}

// CloseID resolves a window ID and requests a graceful close, returning the
// selected handle for callers that want to wait for disappearance.
func (s WindowBundle) CloseID(id string) (*Window, error) {
	target, _, err := s.closeID(id, false)
	return target, err
}

// CloseIDObserved requests a graceful close and reports whether the backend
// verified disappearance during the request. The handle can wait for slower closes.
func (s WindowBundle) CloseIDObserved(id string) (*Window, bool, error) {
	return s.closeID(id, true)
}

//nolint:gocyclo // Close dispatch and observed close outcomes retain the same verified window identity and cancellation boundary.
func (s WindowBundle) closeID(id string, observe bool) (_ *Window, closed bool, err error) {
	if s.state == nil {
		return nil, false, ErrNilSession
	}
	var requestClose func(context.Context, string) (window.Info, error)
	var requestObserved func(context.Context, string) (window.Info, bool, error)
	switch backend := s.state.backend().(type) {
	case *window.KWinScriptManager:
		if len(id) == 38 && id[0] == '{' && id[37] == '}' {
			if observe {
				requestObserved = backend.RequestAndObserveCloseByID
			} else {
				requestClose = backend.RequestCloseByID
			}
		}
	case *window.SwayManager:
		native, parseErr := strconv.ParseInt(id, 10, 64)
		if parseErr == nil && native > 0 && id == strconv.FormatInt(native, 10) {
			if observe {
				requestObserved = backend.RequestAndObserveCloseByID
			} else {
				requestClose = backend.RequestCloseByID
			}
		}
	}
	if requestClose != nil || requestObserved != nil {
		ctx, op, beginErr := s.operationScope().begin(scopeMedium, 0)
		if beginErr != nil {
			return nil, false, beginErr
		}
		defer op.Finish(&err)
		if availableErr622 := s.state.checkAvailable("close"); availableErr622 != nil {
			return nil, false, availableErr622
		}
		ctx, cancel := (bundleAdmission{&s.state.bundleBase}).BackendContext(ctx)
		defer cancel()
		var info window.Info
		var closeErr error
		if requestObserved != nil {
			info, closed, closeErr = requestObserved(ctx, id)
		} else {
			info, closeErr = requestClose(ctx, id)
		}
		if errors.Is(closeErr, ErrWindowNotFound) {
			closeErr = fmt.Errorf("window id %q: %w", id, closeErr)
		}
		if snapshotErr637 := s.windowSnapshotError(ctx, "close", closeErr); snapshotErr637 != nil {
			return nil, false, snapshotErr637
		}
		return wrapWindow(s.state.window(info), s.scope), closed, nil
	}
	target, err := s.ResolveID(id, false)
	if err != nil {
		return nil, false, err
	}
	if err := target.Close(); err != nil {
		return nil, false, err
	}
	return target, false, nil
}

// Find returns exactly one matching window.
func (s WindowBundle) findContext(
	ctx context.Context,
	match window.Match,
) (*Window, error) {
	v, err := s.state.Find(ctx, match)
	return wrapWindow(v, s.scope), err
}

// Wait waits for match to identify exactly one window.
func (s WindowBundle) waitContext(
	ctx context.Context,
	match window.Match,
	options ...WaitOption,
) (*Window, error) {
	v, err := s.state.Wait(ctx, match, options...)
	return wrapWindow(v, s.scope), err
}

func validateWindowMatch(match window.Match) error {
	if err := match.Validate(); err != nil {
		return errors.Join(ErrInvalidArgument, err)
	}
	return nil
}

// WaitActive waits until this window is observed active. It does not activate
// the window or promise that focus remains held after the observation.
func (w *Window) WaitActive(options ...WaitOption) (err error) {
	if w == nil || w.state == nil || w.state.id.session == nil {
		return ErrNilSession
	}
	ctx, op, err := w.operationScope().begin(scopeShort, 0)
	if err != nil {
		return err
	}
	defer op.Finish(&err)
	config := waitConfig{interval: w.state.id.session.Timeouts().Poll}
	for _, option := range options {
		if option != nil {
			if err := option(&config); err != nil {
				return err
			}
		}
	}
	return w.state.waitActive(ctx, config.interval)
}

func (w *windowState) waitActive(ctx context.Context, poll time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var changes <-chan struct{}
	if contextutil.X11ActivationLookup(ctx) {
		if x11, ok := w.id.session.windows.backend().(*window.X11Backend); ok {
			changes = x11.FocusChanges()
		}
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		active, err := w.target().Active(ctx)
		if err != nil {
			return err
		}
		if active {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, open := <-changes:
			if !open {
				changes = nil
			}
		case <-ticker.C:
		}
	}
}

// UnderPointer selects the window at the pointer without changing focus.
// KWin must report a normal managed window. Native X11 requires an EWMH
// client with an explicit normal type on the server pointer path.
// An inherited WAYLAND_SOCKET cannot be matched to the desktop backend.
// Moving the pointer later does not retarget the handle.
func (s WindowBundle) UnderPointer() (_ *Window, err error) {
	if s.state == nil {
		return nil, ErrNilSession
	}
	ctx, op, err := s.operationScope().begin(scopeMedium, 0)
	if err != nil {
		return nil, err
	}
	defer op.Finish(&err)
	if availableErr := s.state.checkAvailable("discover"); availableErr != nil {
		return nil, availableErr
	}
	if s.state.session.env.Get("WAYLAND_SOCKET") != "" {
		return nil, fmt.Errorf("cannot verify pointer target with inherited WAYLAND_SOCKET: %w", ErrUnsupported)
	}
	if _, x := s.state.backend().(*window.X11Backend); x && !s.state.session.nativeX11Windows() {
		return nil, fmt.Errorf("XWayland cannot identify a desktop pointer target: %w", ErrUnsupported)
	}
	backend, ok := s.state.backend().(interface {
		UnderPointer(context.Context) (window.Info, error)
	})
	if !ok {
		return nil, fmt.Errorf("window under pointer: %w", ErrUnsupported)
	}
	info, err := backend.UnderPointer(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, s.state.operationError("discover", err)
	}
	if err := s.state.session.ensureOpen(); err != nil {
		return nil, err
	}
	return wrapWindow(s.state.window(info), s.scope), nil
}
