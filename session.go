package perfuncted

import (
	"context"
	"errors"
	"fmt"
	"image"
	"slices"
	"sync"
	"time"

	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/clipboard"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/diagnostic"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/motion"
	"github.com/nskaggs/perfuncted/v2/internal/sessionaccessibility"
	"github.com/nskaggs/perfuncted/v2/internal/sessionclipboard"
	"github.com/nskaggs/perfuncted/v2/internal/sessioninput"
	"github.com/nskaggs/perfuncted/v2/internal/sessionoutput"
	"github.com/nskaggs/perfuncted/v2/internal/sessionscreen"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/internal/util"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

// Session is the central orchestrator of perfuncted. It owns all backends and
// manages the desktop session lifecycle.
type sessionCore struct {
	// Screen exposes screen-capture operations for this session.
	screen *screenState
	// Input exposes keyboard and pointer operations for this session.
	input          *inputState
	inputAdmission bundleBase
	// InputObservation observes explicitly requested global shortcuts or buttons.
	inputObservation     *inputObservationState
	observationAdmission bundleBase
	// Windows exposes window discovery and control for this session.
	windows *windowBundleState
	// Outputs exposes display-output discovery for this session.
	outputs         *outputState
	outputAdmission bundleBase
	// Clipboard exposes clipboard access for this session.
	clipboard          *clipboardState
	clipboardAdmission bundleBase
	// Accessibility exposes AT-SPI semantic queries and typed automation for this session.
	accessibility *accessibilityState

	config          SessionConfig
	startupObserver StartupPhaseObserver
	portalInput     *input.RemoteDesktopOptions
	pointerInput    bool
	timeoutInput    TimeoutPolicy
	hasTimeoutInput bool
	targetKind      TargetKind
	env             env.Runtime
	tracer          *diagnostic.Tracer
	infra           *sessionInfra
	capabilities    capabilityTable
	capabilitiesMu  sync.RWMutex

	ctx    context.Context //nolint:containedctx // session owns this context
	cancel context.CancelFunc

	lifecycleMu   sync.Mutex
	closed        bool
	apps          []*applicationState
	screenWatches sync.WaitGroup

	closeOnce sync.Once
	closeErr  error

	hubOnce               sync.Once
	waitWindowOnce        sync.Once
	waitAccessibilityOnce sync.Once
	hubMu                 sync.RWMutex
	hub                   *invalidationHub
}

func (s *sessionCore) initLifetime() {
	ctx, cancel := context.WithCancelCause(context.Background())
	s.ctx = ctx
	s.cancel = func() { cancel(ErrSessionClosed) }
}

// Open creates a new Session, resolving backends and optionally starting
// an isolated desktop session.
func openSession(ctx context.Context, opts ...Option) (*sessionCore, error) {
	if ctx == nil {
		return nil, fmt.Errorf("perfuncted: open: %w: nil context", ErrInvalidArgument)
	}

	cfg, err := parseOpenOptions(opts)
	if err != nil {
		return nil, err
	}
	return openConfiguredSession(ctx, cfg)
}

func parseOpenOptions(opts []Option) (openConfig, error) {
	cfg := openConfig{
		target: targetSelection{kind: TargetHost},
	}
	for _, option := range opts {
		if option != nil {
			if err := option(&cfg); err != nil {
				return openConfig{}, err
			}
		}
	}
	return cfg, nil
}

func openConfiguredSession(ctx context.Context, cfg openConfig) (*sessionCore, error) {
	if cfg.target.kind == TargetHeadless && cfg.target.config.Resolution == (image.Point{}) {
		cfg.target.config.Resolution = image.Pt(1024, 768)
	}
	timeoutInput := cfg.target.config.Timeouts
	cfg.target.config.Timeouts = cfg.target.config.Timeouts.WithDefaults()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s := &sessionCore{
		config:          cfg.target.config,
		startupObserver: cfg.startupObserver,
		portalInput:     cfg.portalInput,
		pointerInput:    cfg.pointerInput,
		timeoutInput:    timeoutInput,
		hasTimeoutInput: true,
	}
	s.initLifetime()

	if cfg.trace {
		s.tracer = diagnostic.NewTracer(cfg.traceOut, cfg.logger, cfg.traceDelay)
	}

	wantAccessibility := cfg.requests[accessibilityIndex] != unrequested
	if err := s.resolveRuntime(ctx, cfg.target, wantAccessibility); err != nil {
		s.cancel()
		return nil, err
	}

	if err := s.initializeCapabilities(ctx, cfg); err != nil {
		closeErr := s.Close() //nolint:contextcheck // Close owns its shutdown contexts
		return nil, errors.Join(err, closeErr)
	}
	if err := ctx.Err(); err != nil {
		closeErr := s.Close() //nolint:contextcheck // Close owns its shutdown contexts
		return nil, errors.Join(err, closeErr)
	}

	// Backend support for these five facades is fixed during initialization.
	// The accessibility backend can reopen and is intentionally excluded.
	s.cacheResolvedBundleOperations()
	return s, nil
}

func (s *sessionCore) resolveRuntime(ctx context.Context, target targetSelection, wantAccessibility bool) error {
	runStaleCleanup := func() error {
		cleanupCtx, cancel := context.WithTimeout(
			ctx,
			target.config.Timeouts.WithDefaults().Startup,
		)
		defer cancel()
		return s.runStartupPhase(cleanupCtx, StartupPhaseStaleSessionCleanup, func() error {
			return CleanupStaleSessionsContext(cleanupCtx, 24*time.Hour)
		})
	}

	switch target.kind {
	case TargetHost:
		s.env = env.Current()
	case TargetExplicit:
		s.env = env.FromEnviron(target.target.Env())
	case TargetHeadless:
		if err := runStaleCleanup(); err != nil {
			return err
		}
		var infra *sessionInfra
		err := s.runStartupPhase(ctx, StartupPhaseManagedRuntimeSetup, func() error {
			var startErr error
			infra, startErr = s.startSession(ctx, sessionModeHeadless, target.config, wantAccessibility)
			return startErr
		})
		if err != nil {
			return err
		}
		s.infra = infra
		s.env = env.Current().WithSession(infra.xdgDir, infra.wlDisplay, infra.dbusAddr).WithAccessibilityBus(infra.atspiAddr)
	case TargetNested:
		if err := runStaleCleanup(); err != nil {
			return err
		}
		var infra *sessionInfra
		err := s.runStartupPhase(ctx, StartupPhaseManagedRuntimeSetup, func() error {
			var startErr error
			infra, startErr = s.startSession(ctx, sessionModeNested, target.config, wantAccessibility)
			return startErr
		})
		if err != nil {
			return err
		}
		s.infra = infra
		s.env = env.Current().WithSession(infra.xdgDir, infra.wlDisplay, infra.dbusAddr).WithAccessibilityBus(infra.atspiAddr)
	default:
		return fmt.Errorf("perfuncted: unknown target kind %q", target.kind)
	}
	s.targetKind = target.kind
	return nil
}

func (s *sessionCore) initializeCapabilities(ctx context.Context, cfg openConfig) error {
	if cfg.implicitCapabilities {
		ctx = contextutil.WithNoninteractiveStartup(ctx)
	}
	s.screen = newScreenState(s.bundleBase(CapabilityScreen), nil)
	s.inputAdmission = s.bundleBase(CapabilityInput)
	s.input = newInputState(&s.inputAdmission, nil)
	s.observationAdmission = s.bundleBase(CapabilityInputObservation)
	s.inputObservation = newObservationState(&s.observationAdmission, nil)
	s.windows = newWindowState(s.bundleBase(CapabilityWindows), nil)
	s.outputAdmission = s.bundleBase(CapabilityOutputs)
	s.outputs = newOutputState(&s.outputAdmission, nil)
	s.clipboardAdmission = s.bundleBase(CapabilityClipboard)
	s.clipboard = newClipboardState(&s.clipboardAdmission, nil)
	s.accessibility = newAccessibilityState(s.bundleBase(CapabilityAccessibility), newAccessibilityBackendOwner(s))

	for i, capability := range allCapabilities[:] {
		request := cfg.requests[i]
		s.capabilities[i] = CapabilityStatus{
			Capability: capability,
			Requested:  request != unrequested,
			Required:   request == capabilityRequired,
		}
	}

	for i, capability := range allCapabilities[:] {
		if err := ctx.Err(); err != nil {
			return err
		}
		status := s.capabilities[i]
		if !status.Requested {
			continue
		}
		phase := capabilityStartupPhase(capability)
		var backend any
		err := s.runStartupPhase(ctx, phase, func() error {
			var openErr error
			backend, openErr = s.openCapabilityContext(ctx, capability)
			return openErr
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			status.Failure = errors.Join(ErrUnavailable, err)
			if cfg.implicitCapabilities {
				status.Failure = fmt.Errorf("%w; use Require or Optional to explicitly select this capability if setup or consent is needed", status.Failure)
			}
		}
		status.Available = err == nil
		if err == nil {
			status.Backend = fmt.Sprintf("%T", backend)
			status.Operations = supportedOperations(capability, backend)
			status.Diagnostics = backendDiagnostics(backend)
		}
		s.capabilities[i] = status
		if err != nil && status.Required {
			return &CapabilityError{
				Capability: capability,
				Operation:  "open",
				Err:        status.Failure,
			}
		}
	}

	return nil
}

func supportedOperations(capability Capability, backend any) []string {
	if reporter, ok := backend.(interface {
		SupportedOperations() []string
	}); ok {
		return slices.Clone(reporter.SupportedOperations())
	}
	ops := capabilityOperations(capability)
	if capability == CapabilityClipboard {
		if _, ok := backend.(clipboard.PrimaryReader); !ok {
			ops = slices.DeleteFunc(ops, func(op string) bool { return op == "get-primary" })
		}
	}
	return ops
}

func backendDiagnostics(backend any) []string {
	if reporter, ok := backend.(interface{ Diagnostics() []string }); ok {
		return slices.Clone(reporter.Diagnostics())
	}
	return nil
}

// cacheResolvedBundleOperations binds immutable backend support to the
// per-capability facades before the session becomes visible to callers.
func (s *sessionCore) cacheResolvedBundleOperations() {
	s.screen.cacheOperations(s.capabilities[screenIndex].Operations)
	s.inputAdmission.cacheOperations(s.capabilities[inputIndex].Operations)
	s.windows.cacheOperations(s.capabilities[windowsIndex].Operations)
	s.outputAdmission.cacheOperations(s.capabilities[outputsIndex].Operations)
	s.clipboardAdmission.cacheOperations(s.capabilities[clipboardIndex].Operations)
	// The testing constructor predates the optional observation facade.
	if s.inputObservation != nil {
		s.observationAdmission.cacheOperations(s.capabilities[observationIndex].Operations)
	}
}

func (s *sessionCore) bundleBase(capability Capability) bundleBase {
	return bundleBase{
		session:    s,
		capability: capability,
	}
}

func (s *sessionCore) isClosed() bool {
	if s == nil {
		return true
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	return s.closed || s.ctx == nil
}

func (s *sessionCore) ensureOpen() error {
	if s.isClosed() {
		return ErrSessionClosed
	}
	return nil
}

// requireKeyboardPacing rejects providers that cannot honor a requested delay
// rather than silently dispatching with their usual timing.
func requireKeyboardPacing(backend input.Inputter) (input.Inputter, error) {
	switch backend.(type) {
	case *input.XTestBackend, *input.WlVirtualBackend:
		return backend, nil
	default:
		err := fmt.Errorf("explicit keyboard delay is supported only by X11 XTEST and wlroots virtual keyboard: %w", ErrUnsupported)
		if backend != nil {
			err = errors.Join(err, backend.Close())
		}
		return nil, err
	}
}

func (s *sessionCore) openCapability(capability Capability) (any, error) {
	return s.openCapabilityContext(context.Background(), capability)
}

func (s *sessionCore) openCapabilityContext(ctx context.Context, capability Capability) (any, error) { //nolint:contextcheck // capability setup derives the effective startup policy.
	switch capability {
	case CapabilityScreen:
		return openCapabilityBackend(
			ctx, s.Timeouts().Startup, capability,
			func(ctx context.Context) (screen.Screenshotter, error) { return openScreen(ctx, s.env) },
			func(backend screen.Screenshotter) { configureScreenBackendTimeout(backend, s.Timeouts().Medium) },
			func(backend screen.Screenshotter) { s.screen.install(backend) },
		)
	case CapabilityInput:
		var maxX, maxY int32
		if s.config.Resolution != (image.Point{}) {
			maxX, maxY = int32(s.config.Resolution.X), int32(s.config.Resolution.Y)
		}
		return openCapabilityBackend(
			ctx, s.Timeouts().Startup, capability,
			func(ctx context.Context) (input.Inputter, error) {
				_, paced := contextutil.InputKeyDelay(ctx)
				if s.portalInput != nil {
					if paced {
						return nil, fmt.Errorf("explicit keyboard delay is not supported by remote-desktop input: %w", ErrUnsupported)
					}
					return openRemoteDesktopInput(ctx, s.env, *s.portalInput)
				}
				if s.pointerInput {
					return input.OpenPointerRuntimeContext(ctx, s.env, maxX, maxY)
				}
				backend, openErr := openInput(ctx, s.env, maxX, maxY)
				if openErr != nil || !paced {
					return backend, openErr
				}
				return requireKeyboardPacing(backend)
			},
			nil,
			func(backend input.Inputter) { s.input.Install(backend) },
		)
	case CapabilityInputObservation:
		return openCapabilityBackend(
			ctx, s.Timeouts().Startup, capability,
			func(ctx context.Context) (input.Observer, error) { return input.OpenObserver(ctx, s.env) },
			nil,
			func(backend input.Observer) { s.inputObservation.Install(backend) },
		)
	case CapabilityWindows:
		return openCapabilityBackend(
			ctx, s.Timeouts().Startup, capability,
			func(ctx context.Context) (window.Manager, error) { return openWindow(ctx, s.env) },
			nil,
			func(backend window.Manager) { s.windows.install(backend) },
		)
	case CapabilityOutputs:
		return openCapabilityBackend(
			ctx, s.Timeouts().Startup, capability,
			func(ctx context.Context) (output.Lister, error) {
				if reader, ok := s.screen.backend().(interface{ OutputLister() output.Lister }); ok {
					return reader.OutputLister(), nil
				}
				return openOutput(ctx, s.env)
			},
			nil,
			func(backend output.Lister) { s.outputs.Install(backend) },
		)
	case CapabilityClipboard:
		return openCapabilityBackend(
			ctx, s.Timeouts().Startup, capability,
			func(ctx context.Context) (clipboard.Clipboard, error) { return openClipboard(ctx, s.env) },
			nil,
			func(backend clipboard.Clipboard) { s.clipboard.Install(backend) },
		)
	case CapabilityAccessibility:
		return openCapabilityBackend(
			ctx, s.Timeouts().Startup, capability,
			func(ctx context.Context) (accessibility.Backend, error) { return openAccessibility(ctx, s.env) },
			nil,
			func(backend accessibility.Backend) { s.accessibility.installBackend(backend) },
		)
	default:
		return nil, fmt.Errorf("unknown capability %q", capability)
	}
}

// Close releases all backends and tears down any managed session infrastructure.
func (s *sessionCore) Close() error {
	if s == nil {
		return nil
	}
	// Once waits for teardown and publishes the same result to every caller.
	s.closeOnce.Do(func() {
		s.closeErr = s.close()
	})
	return s.closeErr
}

func (s *sessionCore) close() error {
	s.lifecycleMu.Lock()
	s.closed = true
	apps := s.apps
	s.apps = nil
	s.lifecycleMu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}

	var errs []error
	collect := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	for i := len(apps) - 1; i >= 0; i-- {
		collect(s.stopApplication(apps[i]))
	}
	if s.screen != nil {
		collect(s.screen.close())
	}
	if s.input != nil {
		collect(s.input.Close())
	}
	if s.inputObservation != nil {
		collect(s.inputObservation.Close())
	}
	if s.windows != nil {
		collect(s.windows.close())
	}
	if s.outputs != nil {
		collect(s.outputs.Close())
	}
	if s.clipboard != nil {
		collect(s.clipboard.Close())
	}
	if s.accessibility != nil {
		collect(s.accessibility.close())
	}

	// Cancellation and backend closure have revoked every admitted watch.
	// Join producers before returning or tearing down the desktop.
	s.screenWatches.Wait()

	if s.infra != nil {
		collect(s.infra.stop())
	}

	return errors.Join(errs...)
}

type capabilityTable [len(allCapabilities)]CapabilityStatus

// Has reports whether the session provides the given capability.
func (s *sessionCore) Has(cap Capability) bool {
	i := capabilityIndex(cap)
	if s == nil || i < 0 || s.isClosed() {
		return false
	}
	s.capabilitiesMu.RLock()
	available := s.capabilities[i].Available
	s.capabilitiesMu.RUnlock()
	return available
}

// Capability returns the immutable resolution status for cap.
func (s *sessionCore) Capability(cap Capability) CapabilityStatus {
	if s == nil {
		return CapabilityStatus{
			Capability: cap,
			Failure:    ErrNilSession,
		}
	}
	i := capabilityIndex(cap)
	if i < 0 {
		return CapabilityStatus{Capability: cap}
	}
	s.capabilitiesMu.RLock()
	status := s.capabilities[i]
	s.capabilitiesMu.RUnlock()
	status.Capability = cap
	return status.clone()
}

// Capabilities returns every capability's immutable resolution status.
func (s *sessionCore) Capabilities() []CapabilityStatus {
	statuses := make([]CapabilityStatus, len(allCapabilities))
	if s != nil {
		s.capabilitiesMu.RLock()
		copy(statuses, s.capabilities[:])
		s.capabilitiesMu.RUnlock()
	}
	var count int
	for i, cap := range allCapabilities[:] {
		status := &statuses[i]
		status.Capability = cap
		if s == nil {
			status.Failure = ErrNilSession
		}
		count += len(status.Operations) + len(status.Diagnostics)
	}
	// Limit each view to its own length so appending cannot change a sibling.
	values := make([]string, count)
	clone := func(src []string) []string {
		if src == nil {
			return nil
		}
		n := copy(values, src)
		dst := values[:n:n]
		values = values[n:]
		return dst
	}
	for i := range statuses {
		status := &statuses[i]
		status.Operations = clone(status.Operations)
		status.Diagnostics = clone(status.Diagnostics)
	}
	return statuses
}

// Timeouts returns the effective timing policy used by this session. The
// returned value is a copy and can be safely modified by the caller.
func (s *sessionCore) Timeouts() TimeoutPolicy {
	if s == nil {
		return DefaultTimeoutPolicy
	}
	return s.config.Timeouts.WithDefaults()
}

// Target returns the exact immutable desktop target.
func (s *sessionCore) Target() DesktopTarget {
	if s == nil || s.targetKind == "" {
		return DesktopTarget{}
	}
	return DesktopTarget{kind: s.targetKind, env: s.env.EnvList()}
}

// Env returns a copy of the process environment that routes child processes to
// the Session's target.
func (s *sessionCore) Env() []string {
	if s == nil {
		return []string{}
	}
	return s.env.EnvList()
}

// pastePacingAllowance accounts only for the explicit paste chord.
func (s *sessionCore) pastePacingAllowance() time.Duration {
	return contextutil.KeyboardPacingAllowance(s.input.Handle().KeyboardPacing(), "{ctrl+v}")
}

// Paste sets the clipboard and dispatches a paste chord. It requires both
// clipboard and input capabilities and never substitutes literal typing.
func (s *sessionCore) Paste(ctx context.Context, text string) (result error) {
	if s == nil {
		return ErrNilSession
	}
	if ctx == nil {
		return fmt.Errorf("perfuncted: paste: %w: nil context", ErrInvalidArgument)
	}
	if err := s.ensureOpen(); err != nil {
		return err
	}
	// A canceled paste must never dispatch desktop input to a backend that
	// may not independently enforce the caller's cancellation.
	if err := ctx.Err(); err != nil {
		return err
	}
	// A backend can acknowledge dispatch after cancellation. Never publish
	// that late acknowledgement as a successful paste.
	defer func() {
		if err := ctx.Err(); err != nil {
			result = err
		}
	}()
	if !s.Has(CapabilityClipboard) {
		return s.clipboardAdmission.unavailable("paste")
	}
	return s.pasteWithInputContext(ctx, text, s.input)
}

// XDG returns the resolved XDG runtime directory for the session.
func (s *sessionCore) XDG() string {
	if s == nil {
		return ""
	}
	return s.env.Get("XDG_RUNTIME_DIR")
}

// DBusAddress returns the session D-Bus bus address.
func (s *sessionCore) DBusAddress() string {
	if s == nil {
		return ""
	}
	return s.env.Get("DBUS_SESSION_BUS_ADDRESS")
}

// WaylandDisplay returns the session Wayland display name.
func (s *sessionCore) WaylandDisplay() string {
	if s == nil {
		return ""
	}
	return s.env.Get("WAYLAND_DISPLAY")
}

// X11Display returns the session X11 display string.
func (s *sessionCore) X11Display() string {
	if s == nil {
		return ""
	}
	return s.env.Display()
}

//nolint:contextcheck // capability setup derives the effective startup policy.
func openCapabilityBackend[T any](
	parent context.Context,
	timeout time.Duration,
	capability Capability,
	open func(context.Context) (T, error),
	configure func(T),
	install func(T),
) (T, error) {
	// Capability setup inherits caller cancellation and also has a bounded
	// startup policy so direct-call backend fallbacks cannot extend Open forever.
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	// An expired startup must never open an unnecessary desktop connection.
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}

	backend, err := open(ctx)
	// Providers may ignore cancellation and return a successful backend after
	// permission to start has expired. Preserve the caller's authority and
	// close any partially acquired resource rather than installing it.
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	backend, err = validateBackend(capability, backend, err)
	if err == nil {
		if configure != nil {
			configure(backend)
		}
		// Configuration may finish at the same time startup is canceled.
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		} else {
			install(backend)
		}
	}
	closeFailedBackend(backend, err)
	// Cancellation closes the partially acquired resource above. Do not
	// return a now-closed backend handle to callers as a usable result.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		var zero T
		return zero, err
	}
	return backend, err
}

func configureScreenBackendTimeout(backend any, timeout time.Duration) {
	if backend == nil {
		return
	}
	if configurable, ok := backend.(interface{ SetCaptureTimeout(time.Duration) }); ok {
		configurable.SetCaptureTimeout(timeout)
	}
}

func validateBackend[T any](capability Capability, backend T, err error) (T, error) {
	if err == nil && util.IsNil(backend) {
		err = nilBackendError(capability)
	}
	return backend, err
}

func nilBackendError(capability Capability) error {
	return fmt.Errorf("perfuncted: %s backend returned nil: %w", capability, ErrUnavailable)
}

func closeFailedBackend(backend any, openErr error) {
	if openErr == nil || util.IsNil(backend) {
		return
	}
	if closer, ok := backend.(interface{ Close() error }); ok {
		_ = closer.Close()
	}
}

func (s *sessionCore) supportsCapabilityOperation(c Capability, operation string) bool {
	i := capabilityIndex(c)
	if i < 0 {
		return false
	}
	s.capabilitiesMu.RLock()
	defer s.capabilitiesMu.RUnlock()
	return s.capabilities[i].Supports(operation)
}

// Session is the lifecycle authority for a privately owned desktop session.
// Copying the wrapper aliases the same core; Close is shared by all copies.
type Session struct {
	core  *sessionCore
	scope operationScope
}

func (s *Session) coreState() *sessionCore {
	if s == nil {
		return nil
	}
	if s.core == nil {
		return &sessionCore{}
	}
	return s.core
}

func wrapSession(s *sessionCore) *Session {
	if s == nil {
		return nil
	}
	return &Session{core: s}
}

// Open opens a desktop session. Without explicit capability selection it
// attempts common noninteractive capabilities on a best-effort basis.
// Require and Optional replace that set; observation and accessibility are opt-in.
func Open(opts ...Option) (*Session, error) {
	cfg, err := parseOpenOptions(opts)
	if err != nil {
		return nil, err
	}
	if !cfg.capabilitiesSelected {
		cfg.implicitCapabilities = true
		for _, i := range [...]int{inputIndex, screenIndex, windowsIndex, outputsIndex, clipboardIndex} {
			cfg.requests[i] = capabilityOptional
		}
	}
	parent := contextutil.Default(cfg.startupContext)
	if parent.Err() != nil {
		return nil, contextutil.ErrorWithCause(parent)
	}
	ctx, cancel := context.WithTimeout(parent, cfg.target.config.Timeouts.WithDefaults().Startup)
	defer cancel()
	s, err := openConfiguredSession(ctx, cfg)
	return wrapSession(s), err
}

// Close releases all backends and tears down any managed session infrastructure.
func (s *Session) Close() error {
	return s.coreState().Close()
}

// Has reports whether the session provides the given capability.
func (s *Session) Has(cap Capability) bool {
	return s.coreState().Has(cap)
}

// Capability returns the immutable resolution status for cap.
func (s *Session) Capability(cap Capability) CapabilityStatus {
	return s.coreState().Capability(cap)
}

// Capabilities returns every capability's immutable resolution status.
func (s *Session) Capabilities() []CapabilityStatus {
	return s.coreState().Capabilities()
}

// Timeouts returns the effective timing policy used by this session. The
// returned value is a copy and can be safely modified by the caller.
func (s *Session) Timeouts() TimeoutPolicy {
	return s.coreState().Timeouts()
}

// Target returns the exact immutable desktop target.
func (s *Session) Target() DesktopTarget {
	return s.coreState().Target()
}

// Env returns a copy of the process environment that routes child processes to
// the Session's target.
func (s *Session) Env() []string {
	return s.coreState().Env()
}

// XDG returns the resolved XDG runtime directory for the session.
func (s *Session) XDG() string {
	return s.coreState().XDG()
}

// DBusAddress returns the session D-Bus bus address.
func (s *Session) DBusAddress() string {
	return s.coreState().DBusAddress()
}

// WaylandDisplay returns the session Wayland display name.
func (s *Session) WaylandDisplay() string {
	return s.coreState().WaylandDisplay()
}

// X11Display returns the session X11 display string.
func (s *Session) X11Display() string {
	return s.coreState().X11Display()
}

type bundleBase struct {
	session    *sessionCore
	capability Capability

	// Fixed capabilities are resolved before Open returns and never change.
	// This immutable view avoids locking capability metadata on every input,
	// screen and window call. Accessibility deliberately remains dynamic.
	resolvedOperations []string
	operationsResolved bool
}

// backendContext gives each bounded backend operation the session's effective
// policy while retaining an earlier caller deadline or cancellation cause.
// Long-lived event streams intentionally do not use this helper: their
// lifetime belongs to the caller's context.
func (b *bundleBase) backendContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx != nil && ctx.Value(scopeDeadlineKey{}) == true {
		return ctx, func() {}
	}
	ctx = contextutil.Default(ctx)
	if b == nil || b.session == nil {
		return ctx, func() {}
	}
	if timeout <= 0 {
		timeout = b.session.Timeouts().Medium
	}
	// A caller deadline already earlier than the backend limit needs no
	// child cancellation context. This is especially useful for frequent
	// screen hash polls under one shared page-readiness deadline.
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= timeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func (b *bundleBase) tracer() *diagnostic.Tracer {
	if b == nil || b.session == nil {
		return nil
	}
	return b.session.tracer
}

func (b *bundleBase) traceAction(ctx context.Context, component, format string, args ...any) {
	b.tracer().Tracef(ctx, component, format, args...)
}

func (b *bundleBase) unavailable(operation string) error {
	if b == nil || b.session == nil {
		return ErrNilSession
	}
	err := ErrUnavailable
	if failure := b.session.Capability(b.capability).Failure; failure != nil {
		err = errors.Join(ErrUnavailable, failure)
	}
	return &CapabilityError{
		Capability: b.capability,
		Operation:  operation,
		Err:        err,
	}
}

// cacheOperations binds the immutable status slice rather than cloning it.
// Session owns the data; public Capability returns independent snapshots.
// It must run before the session is published and never after.
func (b *bundleBase) cacheOperations(operations []string) {
	b.resolvedOperations = operations
	b.operationsResolved = true
}

func (b *bundleBase) checkAvailable(operation string, available bool) error {
	if b == nil {
		return b.unavailable(operation)
	}
	if b.session == nil {
		return ErrNilSession
	}
	if b.session.isClosed() {
		return ErrSessionClosed
	}
	if !available {
		return b.unavailable(operation)
	}
	// Non-accessibility backends have a fixed operation contract once the
	// session opens; check the prevalidated list without locking the session.
	// Accessibility can reopen or disconnect and must use the live status.
	// Manually assembled test bundles without a cached list also use live data.
	var supported bool
	if b.operationsResolved && b.capability != CapabilityAccessibility {
		supported = slices.Contains(b.resolvedOperations, operation)
	} else {
		supported = b.session.supportsCapabilityOperation(b.capability, operation)
	}
	if !supported {
		return &CapabilityError{
			Capability: b.capability,
			Operation:  operation,
			Err:        ErrUnsupported,
		}
	}
	return nil
}

func (b *bundleBase) checkBackend(operation string, backend any) error {
	return b.checkAvailable(operation, !util.IsNil(backend))
}

func closeBackend[T interface{ Close() error }](backend T) error {
	if util.IsNil(backend) {
		return nil
	}
	return backend.Close()
}

func matchesOperationError(err error, targets ...error) bool {
	for _, target := range targets {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (b *bundleBase) operationError(operation string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if matchesOperationError(err, input.ErrObservationUnsupported, input.ErrNotSupported, window.ErrNotSupported, accessibility.ErrUnsupported, accessibility.ErrUnsupportedCorrelation) {
		err = errors.Join(ErrUnsupported, err)
	}
	if matchesOperationError(err, input.ErrInvalidObservationFilter, input.ErrInvalidStateQuery, window.ErrInvalidArgument) {
		err = errors.Join(ErrInvalidArgument, err)
	}
	if errors.Is(err, clipboard.ErrPrimaryUnsupported) {
		err = errors.Join(ErrUnsupported, err)
	}
	var unsupported capability.UnsupportedError
	if errors.As(err, &unsupported) {
		err = errors.Join(ErrUnsupported, err)
	}
	if matchesOperationError(err, gnomebridge.ErrUnavailable, clipboard.ErrNoClipboardTool, util.ErrNotAvailable) {
		err = errors.Join(ErrUnavailable, err)
	}
	return &OperationError{
		Capability: b.capability,
		Operation:  operation,
		Err:        err,
	}
}

// bundleAdmission adapts the existing session admission policy without
// exposing an entire session or mutable authority to semantic owners.
type bundleAdmission struct{ base *bundleBase }

func (a bundleAdmission) CheckBackend(op string, backend any) error {
	return a.base.checkBackend(op, backend)
}
func (a bundleAdmission) BackendContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return a.base.backendContext(ctx, a.base.session.Timeouts().Medium)
}
func (a bundleAdmission) ScreenWaitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return contextutil.WithScreenWait(ctx, a.base.session.Timeouts().Medium)
}
func (a bundleAdmission) Trace(ctx context.Context, component, op string) {
	a.base.tracer().TraceOperation(ctx, component, op)
}
func (a bundleAdmission) EnsureOpen() error { return a.base.session.ensureOpen() }
func (a bundleAdmission) OperationError(op string, err error) error {
	return a.base.operationError(op, err)
}

// These aliases are private implementation references, not additional public contracts.
type clipboardState = sessionclipboard.Owner
type outputState = sessionoutput.Owner

func newClipboardState(base *bundleBase, backend clipboard.Clipboard) *clipboardState {
	return sessionclipboard.New(bundleAdmission{base}, backend)
}
func newOutputState(base *bundleBase, backend output.Lister) *outputState {
	return sessionoutput.New(bundleAdmission{base}, backend)
}

func (s *sessionCore) pasteWithInputContext(
	ctx context.Context,
	text string,
	input *inputState,
) error {
	if input == nil {
		if s.clipboard == nil {
			return (&bundleBase{}).unavailable("paste")
		}
		return s.clipboardAdmission.unavailable("paste")
	}
	if err := input.CheckAvailable("keyboard"); err != nil {
		return err
	}
	return s.clipboard.SetAndUse(ctx, text, func(ctx context.Context) error {
		// The caller can revoke permission after the clipboard write succeeds.
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if err := contextutil.CheckPasteDispatch(ctx); err != nil {
			return err
		}
		return input.Type(ctx, "{ctrl+v}")
	})
}

type inputState = sessioninput.Owner
type inputHandle = sessioninput.Handle

type motionPoint = motion.Point

const inputReceiptHistoryLimit = sessioninput.ReceiptHistoryLimit

// Input and screen share the same private composition adapter.

func (a bundleAdmission) InputContext(ctx context.Context, extra time.Duration) (context.Context, context.CancelFunc) {
	// A scoped caller already owns the deadline. Avoid resolving the session's
	// default timeout policy on every input operation inside that scope.
	if ctx != nil && ctx.Value(scopeDeadlineKey{}) == true {
		return ctx, func() {}
	}
	return a.base.backendContext(ctx, contextutil.AddTimeoutAllowance(a.base.session.Timeouts().Short, extra))
}
func (a bundleAdmission) Tracef(ctx context.Context, component, format string, args ...any) {
	a.base.traceAction(ctx, component, format, args...)
}
func (a bundleAdmission) Mechanism() string {
	if a.base == nil || a.base.session == nil {
		return ""
	}
	return a.base.session.Capability(CapabilityInput).Backend
}
func newInputState(base *bundleBase, backend input.Inputter) *inputState {
	return sessioninput.New(bundleAdmission{base}, backend)
}

type inputObservationState = sessioninput.ObservationOwner
type observationHandle = sessioninput.ObservationHandle

func (a bundleAdmission) AfterClose(cancel func()) func() bool {
	return context.AfterFunc(a.base.session.ctx, cancel)
}
func newObservationState(base *bundleBase, backend input.Observer) *inputObservationState {
	return sessioninput.NewObservation(bundleAdmission{base}, backend)
}

type screenHandle = sessionscreen.Handle
type screenState struct {
	screenHandle
	owner *sessionscreen.Owner
	bundleBase
}

func newScreenState(base bundleBase, backend screen.Screenshotter) *screenState {
	s := &screenState{bundleBase: base}
	s.install(backend)
	return s
}
func (s *screenState) install(backend screen.Screenshotter) {
	if s.owner == nil {
		s.owner = sessionscreen.New(bundleAdmission{&s.bundleBase}, backend)
		s.screenHandle = s.owner.Handle()
		return
	}
	s.owner.Install(backend)
}
func (s *screenState) backend() screen.Screenshotter {
	if s == nil {
		return nil
	}
	return s.owner.Backend()
}
func (s *screenState) close() error {
	if s == nil {
		return nil
	}
	return s.owner.Close()
}
func (s *screenState) checkAvailable(operation string) error {
	if s == nil {
		return ErrNilSession
	}
	return s.owner.CheckAvailable(operation)
}
func (s *screenState) traceAction(ctx context.Context, format string, args ...any) {
	if s != nil {
		s.bundleBase.traceAction(ctx, "screen", format, args...)
	}
}
func (s *screenState) savePNG(ctx context.Context, img image.Image, path string) error {
	return s.owner.SavePNG(ctx, img, path)
}

type windowHandle = sessionwindow.Handle
type windowBundleState struct {
	events windowEventFanout
	windowHandle
	owner *sessionwindow.Owner
	bundleBase
}

func newWindowState(base bundleBase, backend window.Manager) *windowBundleState {
	b := &windowBundleState{bundleBase: base}
	b.owner = sessionwindow.New(bundleAdmission{&b.bundleBase}, backend)
	b.windowHandle = b.owner.Handle()
	return b
}
func (b *windowBundleState) backend() window.Manager {
	if b == nil {
		return nil
	}
	return b.owner.Backend()
}
func (b *windowBundleState) install(backend window.Manager) { b.owner.Install(backend) }
func (b *windowBundleState) close() error {
	if b == nil {
		return nil
	}
	b.events.close()
	return b.owner.Close()
}
func (b *windowBundleState) checkAvailable(operation string) error {
	if b == nil {
		return ErrNilSession
	}
	return b.owner.CheckAvailable(operation)
}

type accessibilityBackendOwner = sessionaccessibility.Owner

// The adapter participates in the real session lifecycle lock. No public
// handle exposes it or can manufacture a generation publication.
type accessibilityAdmission struct{ session *sessionCore }

func newAccessibilityBackendOwner(s *sessionCore) *accessibilityBackendOwner {
	if s == nil {
		return sessionaccessibility.New(nil)
	}
	return sessionaccessibility.New(accessibilityAdmission{s})
}
func (a accessibilityAdmission) Context() context.Context { return a.session.ctx }
func (a accessibilityAdmission) IsClosed() bool           { return a.session.isClosed() }
func (a accessibilityAdmission) LockPublication() (func(), error) {
	s := a.session
	s.lifecycleMu.Lock()
	if s.closed || s.ctx == nil {
		s.lifecycleMu.Unlock()
		return nil, ErrSessionClosed
	}
	return s.lifecycleMu.Unlock, nil
}
func (a accessibilityAdmission) NotifyWaiters() { a.session.notifyWaiters() }
func (a accessibilityAdmission) MarkUnavailable(cause error) {
	s := a.session
	s.capabilitiesMu.Lock()
	defer s.capabilitiesMu.Unlock()
	status := s.capabilities[accessibilityIndex]
	status.Available = false
	status.Failure = errors.Join(ErrUnavailable, cause)
	s.capabilities[accessibilityIndex] = status
}
func (a accessibilityAdmission) DescribeBackend(backend accessibility.Backend) sessionaccessibility.Status {
	return sessionaccessibility.Status{Backend: fmt.Sprintf("%T", backend), Operations: slices.Clone(supportedOperations(CapabilityAccessibility, backend)), Diagnostics: backendDiagnostics(backend)}
}
func (a accessibilityAdmission) PublishStatus(dynamic sessionaccessibility.Status) {
	s := a.session
	s.capabilitiesMu.Lock()
	defer s.capabilitiesMu.Unlock()
	status := s.capabilities[accessibilityIndex]
	status.Available = true
	status.Failure = nil
	status.Backend = dynamic.Backend
	status.Operations = dynamic.Operations
	status.Diagnostics = dynamic.Diagnostics
	s.capabilities[accessibilityIndex] = status
}

// ScreenBundle is a non-owning session-bound screen handle.
type ScreenBundle struct {
	scope operationScope
	state *screenState
}

// InputBundle is a non-owning session-bound injection handle.
type InputBundle struct {
	handle inputHandle
	scope  operationScope
}

// InputObservationBundle is a separately authorized observation handle.
type InputObservationBundle struct {
	handle observationHandle
	scope  operationScope
}

// WindowBundle is a non-owning session-bound discovery/control handle.
type WindowBundle struct {
	scope operationScope
	state *windowBundleState
}

// OutputBundle is a non-owning session-bound output discovery handle.
type OutputBundle struct {
	state *outputState
	scope operationScope
}

// ClipboardBundle is a non-owning session-bound clipboard handle.
type ClipboardBundle struct {
	state *clipboardState
	scope operationScope
}

// AccessibilityBundle is a non-owning session-bound semantic automation handle.
type AccessibilityBundle struct {
	scope operationScope
	state *accessibilityState
}

// Screen returns the screen capability handle.
func (s *Session) Screen() ScreenBundle {
	if s == nil || s.core == nil {
		return ScreenBundle{}
	}
	if s.core.screen == nil {
		return ScreenBundle{}
	}
	return ScreenBundle{state: s.core.screen, scope: s.operationScope()}
}

// Input returns the keyboard and pointer injection handle.
func (s *Session) Input() InputBundle {
	if s == nil || s.core == nil {
		return InputBundle{}
	}
	return InputBundle{handle: s.core.input.Handle(), scope: s.operationScope()}
}

// InputObservation returns the independent input observation handle.
func (s *Session) InputObservation() InputObservationBundle {
	if s == nil || s.core == nil {
		return InputObservationBundle{}
	}
	return InputObservationBundle{handle: s.core.inputObservation.Handle(), scope: s.operationScope()}
}

// Windows returns the window discovery and control handle.
func (s *Session) Windows() WindowBundle {
	if s == nil || s.core == nil {
		return WindowBundle{}
	}
	if s.core.windows == nil {
		return WindowBundle{}
	}
	return WindowBundle{state: s.core.windows, scope: s.operationScope()}
}

// Outputs returns the output discovery handle.
func (s *Session) Outputs() OutputBundle {
	if s == nil || s.core == nil {
		return OutputBundle{}
	}
	return OutputBundle{state: s.core.outputs, scope: s.operationScope()}
}

// Clipboard returns the clipboard handle.
func (s *Session) Clipboard() ClipboardBundle {
	if s == nil || s.core == nil {
		return ClipboardBundle{}
	}
	return ClipboardBundle{state: s.core.clipboard, scope: s.operationScope()}
}

// Accessibility returns the semantic accessibility handle.
func (s *Session) Accessibility() AccessibilityBundle {
	if s == nil || s.core == nil {
		return AccessibilityBundle{}
	}
	if s.core.accessibility == nil {
		return AccessibilityBundle{}
	}
	return AccessibilityBundle{state: s.core.accessibility, scope: s.operationScope()}
}
