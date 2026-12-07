// Package input provides keyboard and mouse input backends. The runtime
// selector uses compositor injection, XTEST, and uinput according to the
// current session. Callers may instead explicitly select the user-authorized
// RemoteDesktop portal and EIS backend; that path has no fallback. uinput
// requires membership in the "input" group or a udev rule:
//
// KERNEL=="uinput", GROUP="input", MODE="0660"
package input

import (
	"context"
	"errors"
	"fmt"
	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/internal/util"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
	"math"
	"os"
	"reflect"
	"time"
)

// RemoteDesktopOptions controls explicit XDG RemoteDesktop/EIS input. The
// portal presents device consent when a new persistent permission is needed.
type RemoteDesktopOptions struct {
	ParentWindow      string
	PersistPermission bool
}

var newWlVirtualBackend = func(ctx context.Context, sock string) (Inputter, error) {
	return NewWlVirtualBackendContext(ctx, sock)
}

var newUinputBackend = func(maxX, maxY int32) (Inputter, error) {
	return NewUinputBackend(maxX, maxY)
}

var newXTestBackend = func(ctx context.Context, display string) (Inputter, error) {
	return newXTestBackendContext(ctx, display)
}

var newGnomeNativeBackend = func(ctx context.Context, rt env.Runtime) (Inputter, error) {
	return NewGnomeNativeBackendForRuntimeContext(ctx, rt)
}

var statUinput = func() error {
	_, err := os.Stat("/dev/uinput")
	return err
}

// ClipboardPreservingTyper is an optional backend contract. Implementations
// must not read or write the clipboard or fall back to a clipboard paste.
// Unsupported payloads must fail before dispatch.
type ClipboardPreservingTyper interface {
	TypeLiteralPreservingClipboard(context.Context, string) error
}

// TypeLiteralPreservingClipboard uses the explicitly supported non-clipboard
// path only. Unknown or uninitialized backends fail closed.
func TypeLiteralPreservingClipboard(ctx context.Context, backend Inputter, text string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if b, ok := backend.(ClipboardPreservingTyper); ok && !util.IsNil(b) {
		return b.TypeLiteralPreservingClipboard(ctx, text)
	}
	return fmt.Errorf("clipboard-preserving typing unavailable: %w", ErrNotSupported)
}

// ErrNotSupported is returned when the selected input backend cannot perform an operation.
var ErrNotSupported = errors.New("input: operation not supported on this backend")

var (
	// ErrRemoteDesktopUnavailable indicates that the portal or EIS path cannot be opened.
	ErrRemoteDesktopUnavailable = errors.New("input: RemoteDesktop portal or EIS unavailable")
	// ErrRemoteDesktopDenied indicates that the user or portal denied input access.
	ErrRemoteDesktopDenied = errors.New("input: RemoteDesktop permission denied")
	// ErrRemoteDesktopRevoked indicates that an active portal or EIS session ended.
	ErrRemoteDesktopRevoked = errors.New("input: RemoteDesktop permission revoked")
)

func unsupportedError(backend, operation string) error {
	return fmt.Errorf("%s: %s: %w", backend, operation, ErrNotSupported)
}

func validateScrollClicks(clicks int) error {
	if clicks < 0 {
		return fmt.Errorf("input: scroll clicks must be non-negative, got %d", clicks)
	}
	if clicks > maxScrollClicks {
		return fmt.Errorf("input: scroll clicks must be at most %d, got %d", maxScrollClicks, clicks)
	}
	return nil
}

const maxScrollClicks = (1<<31 - 1) / (15 * 256)

// mouseClickHoldDuration is the protocol-required physical button hold
// interval, not an operation deadline; the caller context can cancel it.
const mouseClickHoldDuration = 40 * time.Millisecond

func validateMouseButton(backend string, button int) error {
	if button < 1 || button > 3 {
		return fmt.Errorf("%s: unsupported mouse button %d (only 1=left,2=middle,3=right supported)", backend, button)
	}
	return nil
}

// Inputter injects keyboard and mouse events.
//
// Keyboard methods accept key names ("a", "ctrl", "return", "f5", etc.).
// Type accepts a key syntax: literal text is typed as-is, {keyname} sends
// named keys, modifier+key sends combinations, and {keyname down/up}
// holds/releases a key.
// Mouse methods use screen-absolute coordinates in the selected backend's
// declared coordinate space; PointerCoordinateSpace reports that space when
// the backend can prove it. Button 1=left, 2=middle, 3=right. Scroll methods
// accept a positive click count.
type Inputter interface {
	// KeyDown presses and holds a key.
	KeyDown(ctx context.Context, key string) error
	// KeyUp releases a previously held key.
	KeyUp(ctx context.Context, key string) error
	// Type sends a string as a sequence of key events using key syntax.
	// Literal text must be sent as keyboard input, never via clipboard fallback.
	Type(ctx context.Context, s string) error
	// TypeLiteral sends a string as text without interpreting key syntax.
	// Braces and other key-syntax characters are typed literally. This operation
	// must not access the clipboard or substitute a paste; unsupported text fails.
	TypeLiteral(ctx context.Context, s string) error
	// MouseMove moves the pointer to absolute coordinates (x, y).
	MouseMove(ctx context.Context, x, y int) error
	// Click moves to (x, y) and clicks the given button.
	MouseClick(ctx context.Context, x, y, button int) error
	// MouseDown presses (but does not release) a mouse button.
	MouseDown(ctx context.Context, button int) error
	// MouseUp releases a previously pressed mouse button.
	MouseUp(ctx context.Context, button int) error
	// ScrollUp scrolls the mouse wheel up by the given number of notches.
	ScrollUp(ctx context.Context, clicks int) error
	// ScrollDown scrolls the mouse wheel down by the given number of notches.
	ScrollDown(ctx context.Context, clicks int) error
	// ScrollLeft scrolls the mouse wheel left by the given number of notches.
	ScrollLeft(ctx context.Context, clicks int) error
	// ScrollRight scrolls the mouse wheel right by the given number of notches.
	ScrollRight(ctx context.Context, clicks int) error
	// PointerLocation returns the current pointer location if the backend can query it.
	PointerLocation(ctx context.Context) (x, y int, err error)
	// Close releases all backend resources.
	Close() error
}

// Syncer is implemented by input backends that expose a completion barrier for
// injected events. Only XTEST provides one: virtual-input requests on
// Wayland, portal EIS, and /dev/uinput all return as soon as the event is
// queued, and the GNOME Shell bridge does not expose a barrier either. Callers
// discover support through the capability's advertised operations rather than
// by asserting this interface.
type Syncer interface {
	Sync(ctx context.Context) error
}

// OpenRuntime returns the best available Inputter for rt.
func OpenRuntime(rt env.Runtime, maxX, maxY int32) (Inputter, error) { //nolint:gocyclo
	return OpenRuntimeContext(context.Background(), rt, maxX, maxY)
}

// inputAttempts records why each backend in selection order could not be used.
// Without it a failed open reports only the final fallback, which hides the
// most relevant cause: on GNOME, for example, the compositor-authoritative
// bridge can fail for any number of reasons and the caller would only learn
// that /dev/uinput was inaccessible.
type inputAttempts []error

func (a *inputAttempts) add(label string, err error) {
	if err == nil {
		return
	}
	*a = append(*a, fmt.Errorf("input: %s unavailable: %w", label, err))
}

// join returns the recorded causes together with err, keeping the direct error
// last so a specific message such as the uinput permission hint stays visible.
func (a inputAttempts) join(err error) error {
	if len(a) == 0 {
		return err
	}
	causes := make([]error, 0, len(a)+1)
	causes = append(causes, a...)
	if err != nil {
		causes = append(causes, err)
	}
	return errors.Join(causes...)
}

// usableInputter rejects both nil interfaces and typed nil pointers returned
// by a constructor, which otherwise silently become a "successful" backend.
func usableInputter(b Inputter) bool {
	if b == nil {
		return false
	}
	v := reflect.ValueOf(b)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return !v.IsNil()
	}
	return true
}

// openInputCandidate runs one constructor in selection order. A success returns
// the backend; a failure records why under label and returns the error so the
// caller can continue to the next backend. Cancellation is reported as such
// rather than recorded as a backend failure.
func openInputCandidate(
	ctx context.Context,
	attempts *inputAttempts,
	label string,
	open func() (Inputter, error),
) (Inputter, error) {
	b, err := open()
	if ctx.Err() != nil {
		if usableInputter(b) {
			_ = b.Close()
		}
		return nil, ctx.Err()
	}
	if err == nil && !usableInputter(b) {
		err = fmt.Errorf("constructor returned nil input backend")
	}
	if err == nil {
		return b, nil
	}
	if usableInputter(b) {
		_ = b.Close()
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	attempts.add(label, err)
	return nil, err
}

// OpenRuntimeContext opens the input backend for rt while honoring ctx during
// context-aware transport setup.
func OpenRuntimeContext(ctx context.Context, rt env.Runtime, maxX, maxY int32) (Inputter, error) {
	return openRuntimeContext(ctx, rt, maxX, maxY, false)
}

// OpenPointerRuntimeContext opens input for pointer operations and skips
// creating a Wayland virtual keyboard when the compositor supports it.
func OpenPointerRuntimeContext(ctx context.Context, rt env.Runtime, maxX, maxY int32) (Inputter, error) {
	return openRuntimeContext(ctx, rt, maxX, maxY, true)
}

func openRuntimeContext(ctx context.Context, rt env.Runtime, maxX, maxY int32, pointerOnly bool) (Inputter, error) { //nolint:gocyclo
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Allow forcing a particular backend for debugging in CI/local runs.
	if os.Getenv("PF_FORCE_INPUT") == "uinput" {
		if statErr := statUinput(); statErr == nil {
			b, err := newResolvedUinputBackend(ctx, rt, maxX, maxY)
			if ctxErr := ctx.Err(); ctxErr != nil {
				if b != nil {
					_ = b.Close()
				}
				return nil, ctxErr
			}
			if err == nil {
				return b, nil
			}
			return nil, fmt.Errorf("forced uinput selected: %w", err)
		}
		return nil, fmt.Errorf("forced uinput selected but /dev/uinput not accessible")
	}

	var attempts inputAttempts

	// GNOME's Shell extension has compositor authority and therefore avoids
	// both wlroots-only virtual protocols and host-level uinput permissions.
	inspect := compositor.InspectOwnedRuntimeContext
	if pointerOnly {
		inspect = func(ctx context.Context, rt env.Runtime) (compositor.Session, *wl.Session, error) {
			return compositor.InspectOwnedRuntimeGlobalsContext(ctx, rt, virtualPointerGlobal)
		}
	}
	compositorKind, registry, detectErr := inspect(ctx, rt)
	defer func() {
		if registry != nil {
			_ = registry.Close()
		}
	}()
	if detectErr != nil {
		return nil, detectErr
	}
	if compositorKind == compositor.GNOME {
		b, err := newGnomeNativeBackend(ctx, rt)
		switch {
		case ctx.Err() != nil:
			if usableInputter(b) {
				_ = b.Close()
			}
			return nil, ctx.Err()
		case err == nil && usableInputter(b):
			return b, nil
		case err == nil:
			attempts.add("GNOME Shell bridge input", fmt.Errorf("constructor returned nil backend"))
		case errors.Is(err, gnomebridge.ErrSessionRestartRequired):
			// A restart is the one bridge failure with no alternative: the
			// extension is installed but will not serve this session.
			if usableInputter(b) {
				_ = b.Close()
			}
			return nil, err
		default:
			// A constructor can return a partially acquired backend alongside
			// an error. Release it before trying any fallback backend.
			if usableInputter(b) {
				_ = b.Close()
			}
			attempts.add("GNOME Shell bridge input", err)
		}
	}

	// On Wayland prefer compositor-authorized virtual input, then a valid
	// compositor-wide uinput device. XTEST is an explicitly limited fallback:
	// it can send events to XWayland windows but not native Wayland surfaces.
	// Selection must not report XTEST as full-desktop input when uinput works.
	if sock := rt.SocketPath(); sock != "" {
		if b, err := openInputCandidate(ctx, &attempts, "wl-virtual input", func() (Inputter, error) {
			if registry != nil {
				owned := registry
				registry = nil
				return newWlVirtualFromSession(ctx, owned, pointerOnly)
			}
			if pointerOnly {
				return newWlVirtualForSocket(ctx, sock, true)
			}
			return newWlVirtualBackend(ctx, sock)
		}); err == nil {
			return b, nil
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if statUinput() == nil {
			if b, err := openInputCandidate(ctx, &attempts, "uinput input", func() (Inputter, error) {
				return newResolvedUinputBackend(ctx, rt, maxX, maxY)
			}); err == nil {
				return b, nil
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		if d := rt.Display(); d != "" {
			if b, err := openInputCandidate(ctx, &attempts, "XTEST input (XWayland only)", func() (Inputter, error) {
				return newXTestBackend(ctx, d)
			}); err == nil {
				return b, nil
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		// Exhausted Wayland choices. Avoid opening the same backend twice.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, attempts.join(fmt.Errorf("no backend available for Wayland desktop"))
	}

	// Pure X11 or XWayland: XTest is scoped to the target display.
	if d := rt.Display(); d != "" {
		if b, err := openInputCandidate(ctx, &attempts, "XTEST input", func() (Inputter, error) {
			if rt.Get("WAYLAND_DISPLAY") == "" && rt.Get("WAYLAND_SOCKET") == "" {
				switch {
				case contextutil.PointerMoveStartup(ctx):
					if mover, err := newXTestSerialPointerContext(ctx, d, true, contextutil.PointerQueryStartup(ctx)); err == nil {
						return mover, nil
					}
				case contextutil.PointerQueryStartup(ctx):
					if query, err := newXTestPointerQueryContext(ctx, d); err == nil {
						return query, nil
					}
				}
			}
			return newXTestBackend(ctx, d)
		}); err == nil {
			return b, nil
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}

	// Final fallback: uinput on systems without a Wayland session.
	if statUinput() == nil {
		b, err := newResolvedUinputBackend(ctx, rt, maxX, maxY)
		if ctxErr := ctx.Err(); ctxErr != nil {
			if b != nil {
				_ = b.Close()
			}
			return nil, ctxErr
		}
		if err == nil {
			return b, nil
		}
		// The uinput error carries the permission hint, so it is reported last
		// after the earlier causes.
		return nil, attempts.join(err)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, attempts.join(fmt.Errorf("no backend available (uinput inaccessible, DISPLAY not set)"))
}

// Probe returns availability details for each input backend in the same
// priority order that Open() uses for the current session type.
func Probe() []probe.Result {
	return ProbeRuntime(env.Current())
}

// ProbeRuntime returns availability details for rt.
func ProbeRuntime(rt env.Runtime) []probe.Result {
	return ProbeRuntimeContext(context.Background(), rt)
}

// ProbeRuntimeContext bounds availability checks by ctx.
func ProbeRuntimeContext(ctx context.Context, rt env.Runtime) []probe.Result {
	var results []probe.Result
	kind, err := compositor.DetectRuntimeContext(ctx, rt)
	if err != nil {
		return nil
	}
	if kind == compositor.GNOME {
		results = append(results, checkGnomeNative(ctx, rt))
	}
	if sock := rt.SocketPath(); sock != "" {
		globs := wl.ListGlobalsContext(ctx, sock)
		results = append(results, checkWlVirtualWithGlobs(sock, globs))
		results = append(results, checkUinput())
		if rt.Display() != "" {
			results = append(results, checkXTest(ctx, rt))
		}
		return probe.SelectBest(results)
	}
	results = append(results, []probe.Result{
		checkXTest(ctx, rt),
		checkUinput(),
	}...)
	return probe.SelectBest(results)
}

func checkGnomeNative(ctx context.Context, rt env.Runtime) probe.Result {
	return gnomebridge.ProbeCapabilityContext(ctx, rt, gnomebridge.CapabilityInput)
}

func checkXTest(ctx context.Context, rt env.Runtime) probe.Result {
	r := probe.Result{Name: "xtest"}
	d := rt.Display()
	if d == "" {
		r.Reason = "DISPLAY not set"
		return r
	}
	b, err := newXTestBackend(ctx, d)
	if err != nil {
		r.Reason = fmt.Sprintf("XTEST unavailable on %s: %v", d, err)
		return r
	}
	b.Close()
	r.Available = true
	r.Reason = fmt.Sprintf("XTEST available on %s", d)
	return r
}

func checkWlVirtualWithGlobs(sock string, globs map[string]bool) probe.Result {
	r := probe.Result{Name: "wl-virtual"}
	if globs == nil {
		r.Reason = fmt.Sprintf("connect %s: failed", sock)
		return r
	}
	if !globs["zwlr_virtual_pointer_manager_v1"] {
		r.Reason = "zwlr_virtual_pointer_manager_v1 not advertised"
		return r
	}
	if !globs["zwp_virtual_keyboard_manager_v1"] {
		r.Reason = "zwp_virtual_keyboard_manager_v1 not advertised"
		return r
	}
	r.Available = true
	r.Reason = "zwlr_virtual_pointer_manager_v1 + zwp_virtual_keyboard_manager_v1 available"
	return r
}

func checkUinput() probe.Result { return checkUinputPath("/dev/uinput") }

func checkUinputPath(path string) probe.Result {
	r := probe.Result{Name: "uinput"}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		r.Reason = fmt.Sprintf("%s not found — load the uinput kernel module", path)
		return r
	}
	if err != nil {
		r.Reason = fmt.Sprintf("%s: %v", path, err)
		return r
	}
	if info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice == 0 {
		r.Reason = fmt.Sprintf("%s is not a character device (mode %v)", path, info.Mode())
		return r
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		if os.IsPermission(err) {
			r.Reason = fmt.Sprintf("%s exists (mode %v) but permission denied", path, info.Mode())
		} else {
			r.Reason = fmt.Sprintf("%s open: %v", path, err)
		}
		return r
	}
	// A writable character device is not necessarily the uinput endpoint.
	// Query the kernel uinput protocol before advertising virtual input.
	// UI_GET_VERSION is _IOR('U', 45, unsigned int) on Linux.
	version, protocolErr := unix.IoctlGetInt(int(f.Fd()), 0x8004552d)
	_ = f.Close()
	if protocolErr != nil || version <= 0 {
		r.Reason = fmt.Sprintf("%s does not provide the uinput protocol: version=%d error=%v", path, version, protocolErr)
		return r
	}
	r.Available = true
	r.Reason = fmt.Sprintf("%s accessible (mode %v, uinput protocol version %d)", path, info.Mode(), version)
	return r
}

// MotionOptions selects optional bounded pointer interpolation in backend coordinates.
type MotionOptions struct {
	Duration  time.Duration
	Easing    string  // "", "linear", or "ease-in-out"
	Curve     float64 // perpendicular bend fraction, -0.5..0.5
	Variation int     // seeded coordinate variation in backend units, 0..16
	Seed      uint64
}

const motionMaxDuration = 10 * time.Second

// ValidateMotionOptions checks a motion request before opening an input session.
func ValidateMotionOptions(o MotionOptions) error {
	if o.Duration < 0 || o.Duration > motionMaxDuration {
		return fmt.Errorf("input: duration must be between 0 and %s", motionMaxDuration)
	}
	if o.Easing != "" && o.Easing != "linear" && o.Easing != "ease-in-out" {
		return fmt.Errorf("input: invalid easing %q", o.Easing)
	}
	if math.IsNaN(o.Curve) || math.IsInf(o.Curve, 0) || math.Abs(o.Curve) > .5 {
		return fmt.Errorf("input: invalid curve")
	}
	if o.Variation < 0 || o.Variation > 16 {
		return fmt.Errorf("input: variation must be 0..16")
	}
	return nil
}

// ActionReceipt records a bounded, payload-free result for one input
// operation. Dispatch is unknown when a backend returns an error because the
// operation may have reached the desktop before the error was observed.
type ActionReceipt struct {
	Sequence     uint64    `json:"sequence"`
	Operation    string    `json:"operation"`
	Mechanism    string    `json:"mechanism,omitempty"`
	Dispatch     string    `json:"dispatch"`
	FailureClass string    `json:"failure_class,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	CompletedAt  time.Time `json:"completed_at"`
}
