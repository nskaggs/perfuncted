// Package contextutil contains implementation-only context helpers.
package contextutil

import (
	"context"
	"errors"
	"image"
	"io"
	"sync/atomic"
	"time"
)

// Default returns ctx when non-nil and a background context otherwise.
func Default(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// WithTimeoutFallback bounds direct calls that do not carry a deadline while
// leaving a caller or session deadline authoritative when one is present.
func WithTimeoutFallback(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx = Default(ctx)
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

// ErrorWithCause keeps the standard cancellation/deadline category
// while retaining a caller-supplied cancellation cause for diagnostics.
func ErrorWithCause(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	err := ctx.Err()
	if err == nil {
		return nil
	}
	cause := context.Cause(ctx)
	if cause == nil {
		return err
	}
	if errors.Is(cause, err) {
		return cause
	}
	return errors.Join(err, cause)
}

// Writer checks ctx before each chunk and rejects incomplete writes. A write
// already in progress remains owned by dst.
func Writer(ctx context.Context, dst io.Writer) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		if err := ErrorWithCause(ctx); err != nil {
			return 0, err
		}
		n, err := dst.Write(p)
		if err == nil && n != len(p) {
			return n, io.ErrShortWrite
		}
		return n, err
	})
}

type writerFunc func([]byte) (int, error)

func (write writerFunc) Write(p []byte) (int, error) { return write(p) }

// Reader checks ctx before handing each read to src. The caller owns
// interrupting a read that is already in progress.
func Reader(ctx context.Context, src io.Reader) io.Reader {
	return readerFunc(func(p []byte) (int, error) {
		if err := ErrorWithCause(ctx); err != nil {
			return 0, err
		}
		return src.Read(p)
	})
}

type readerFunc func([]byte) (int, error)

func (read readerFunc) Read(p []byte) (int, error) { return read(p) }

type processExitKey struct{}

// WithProcessExit marks an operation whose process exits after cleanup.
func WithProcessExit(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), processExitKey{}, true)
}

// ProcessExit reports whether cleanup is followed by process exit.
func ProcessExit(ctx context.Context) bool {
	return ctx != nil && ctx.Value(processExitKey{}) == true
}

// noninteractiveStartupKey carries only a restriction on implicit backend
// acquisition. It cannot grant access to a provider or alter operation policy.
type noninteractiveStartupKey struct{}

// WithNoninteractiveStartup forbids provisioning and consent-sensitive
// fallback during implicit session capability acquisition.
func WithNoninteractiveStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), noninteractiveStartupKey{}, true)
}

// NoninteractiveStartup reports whether startup is restricted to existing,
// noninteractive resources.
func NoninteractiveStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(noninteractiveStartupKey{}) == true
}

type serialPointerOperationsKey struct{}

// WithSerialPointerOperations enables a private X11 request/reply connection for
// repeated pointer operations in an uncontrolled input script.
func WithSerialPointerOperations(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), serialPointerOperationsKey{}, true)
}

func SerialPointerOperations(ctx context.Context) bool {
	return ctx != nil && ctx.Value(serialPointerOperationsKey{}) == true
}

type virtualDesktopStartupKey struct{}

type swayActivationObservationKey struct{}

func WithSwayActivationObservation(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), swayActivationObservationKey{}, true)
}

func SwayActivationObservation(ctx context.Context) bool {
	return ctx != nil && ctx.Value(swayActivationObservationKey{}) == true
}

type swayCloseVerificationDeadlineKey struct{}

func WithSwayCloseVerificationDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(Default(ctx), swayCloseVerificationDeadlineKey{}, deadline)
}

func SwayCloseVerificationDeadline(ctx context.Context) (time.Time, bool) {
	deadline, ok := Default(ctx).Value(swayCloseVerificationDeadlineKey{}).(time.Time)
	return deadline, ok
}

// WithVirtualDesktopStartup scopes window startup to a virtual desktop command.
func WithVirtualDesktopStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), virtualDesktopStartupKey{}, true)
}

func VirtualDesktopStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(virtualDesktopStartupKey{}) == true
}

type clipboardCommandStartupKey struct{}

// WithClipboardCommandStartup scopes acquisition to one clipboard command.
func WithClipboardCommandStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), clipboardCommandStartupKey{}, true)
}

// ClipboardCommandStartup reports whether acquisition is scoped to one clipboard command.
func ClipboardCommandStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(clipboardCommandStartupKey{}) == true
}

type inputKeyDelayKey struct{}

// WithInputKeyDelay scopes an explicit keyboard pacing override to input startup.
func WithInputKeyDelay(ctx context.Context, delay time.Duration) context.Context {
	return context.WithValue(Default(ctx), inputKeyDelayKey{}, delay)
}

// AddTimeoutAllowance adds intentional work to a deadline budget without
// overflowing time.Duration. An explicit caller deadline still caps the context.
func AddTimeoutAllowance(base, extra time.Duration) time.Duration {
	const maxDuration = time.Duration(1<<63 - 1)
	if extra > 0 && base > maxDuration-extra {
		return maxDuration
	}
	return base + extra
}

// KeyboardPacingAllowance bounds the intentional key holds and inter-key
// sleeps on both supported backends. Each byte accounts for at most one key
// tap, and wlroots can sleep twice per tap. Using bytes also bounds key syntax.
func KeyboardPacingAllowance(delay time.Duration, text string) time.Duration {
	if delay <= 0 || delay > time.Second {
		return 0
	}
	const maxDuration = time.Duration(1<<63 - 1)
	perByte := 2 * delay
	if uint64(len(text)) > uint64(maxDuration/perByte) {
		return maxDuration
	}
	return time.Duration(len(text)) * perByte
}

// InputKeyDelay distinguishes an explicit zero override from no override.
func InputKeyDelay(ctx context.Context) (time.Duration, bool) {
	delay, ok := Default(ctx).Value(inputKeyDelayKey{}).(time.Duration)
	return delay, ok
}

type keyboardCommandStartupKey struct{}

// WithKeyboardCommandStartup scopes virtual input setup to one keyboard command.
func WithKeyboardCommandStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), keyboardCommandStartupKey{}, true)
}

func KeyboardCommandStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(keyboardCommandStartupKey{}) == true
}

type clipboardOwnerExecutableKey struct{}
type clipboardSetStartupKey struct{}

func WithClipboardSetStartup(ctx context.Context, value string) context.Context {
	return context.WithValue(Default(ctx), clipboardSetStartupKey{}, value)
}

func ClipboardSetStartup(ctx context.Context) (string, bool) {
	value, ok := Default(ctx).Value(clipboardSetStartupKey{}).(string)
	return value, ok
}

// WithClipboardOwnerExecutable identifies the CLI executable that can serve
// Wayland clipboard data after its parent command returns.
func WithClipboardOwnerExecutable(ctx context.Context, path string) context.Context {
	return context.WithValue(Default(ctx), clipboardOwnerExecutableKey{}, path)
}

func ClipboardOwnerExecutable(ctx context.Context) string {
	path, _ := Default(ctx).Value(clipboardOwnerExecutableKey{}).(string)
	return path
}

type pointerQueryStartupKey struct{}

// WithPointerQueryStartup requests pointer reads in a scoped input connection.
func WithPointerQueryStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), pointerQueryStartupKey{}, true)
}

// PointerQueryStartup reports whether the scoped connection needs pointer reads.
func PointerQueryStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(pointerQueryStartupKey{}) == true
}

type pointerMoveStartupKey struct{}

// WithPointerMoveStartup requests checked moves in a scoped input connection.
func WithPointerMoveStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), pointerMoveStartupKey{}, true)
}

func PointerMoveStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(pointerMoveStartupKey{}) == true
}

type outputListStartupKey struct{}

// WithOutputListStartup scopes Wayland output discovery to a single CLI list.
func WithOutputListStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), outputListStartupKey{}, true)
}

func OutputListStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(outputListStartupKey{}) == true
}

type screenResolutionStartupKey struct{}

// WithScreenResolutionStartup marks a CLI session that only reads dimensions.
func WithScreenResolutionStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), screenResolutionStartupKey{}, true)
}

func ScreenResolutionStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(screenResolutionStartupKey{}) == true
}

type screenHashStartupKey struct{}

// WithScreenHashStartup identifies the first hash request of a CLI operation.
func WithScreenHashStartup(ctx context.Context, region image.Rectangle) context.Context {
	return context.WithValue(Default(ctx), screenHashStartupKey{}, &region)
}

// ScreenHashStartup returns the region and identity of that request.
func ScreenHashStartup(ctx context.Context) *image.Rectangle {
	request, _ := Default(ctx).Value(screenHashStartupKey{}).(*image.Rectangle)
	return request
}

type screenHashWaitKey struct{}

// WithScreenHashWaitStartup identifies a CLI wait that resamples one region.
func WithScreenHashWaitStartup(ctx context.Context, region image.Rectangle) context.Context {
	return context.WithValue(WithScreenHashStartup(ctx, region), screenHashWaitKey{}, true)
}

// ScreenHashWaitStartup reports whether the startup hash belongs to a wait.
func ScreenHashWaitStartup(ctx context.Context) bool {
	return Default(ctx).Value(screenHashWaitKey{}) == true
}

type screenGrabStartupKey struct{}

// WithScreenGrabStartup identifies the first capture of a CLI operation.
func WithScreenGrabStartup(ctx context.Context, region image.Rectangle) context.Context {
	return context.WithValue(Default(ctx), screenGrabStartupKey{}, &region)
}

// ScreenGrabStartup returns the region and identity of that request.
func ScreenGrabStartup(ctx context.Context) *image.Rectangle {
	request, _ := Default(ctx).Value(screenGrabStartupKey{}).(*image.Rectangle)
	return request
}

type inputStateStartupKey struct{}

// WithInputStateStartup marks a CLI session opened for one input state query.
func WithInputStateStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), inputStateStartupKey{}, true)
}

func InputStateStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(inputStateStartupKey{}) == true
}

type windowDiscoveryStartupKey struct{}

// WithWindowDiscoveryStartup marks a CLI session that immediately discovers
// windows and refreshes the selected identities before acting or reporting.
func WithWindowDiscoveryStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), windowDiscoveryStartupKey{}, true)
}

func WindowDiscoveryStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(windowDiscoveryStartupKey{}) == true
}

type swayPeerStartupKey struct{}

// WithSwayPeerStartup permits the scoped CLI to authenticate Sway discovery
// by comparing the IPC and Wayland socket peers.
func WithSwayPeerStartup(ctx context.Context) context.Context {
	return context.WithValue(WithWindowDiscoveryStartup(ctx), swayPeerStartupKey{}, true)
}

func SwayPeerStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(swayPeerStartupKey{}) == true
}

type activeTitleStartupKey struct{}

// WithActiveTitleStartup scopes window initialization to one CLI title query.
func WithActiveTitleStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), activeTitleStartupKey{}, true)
}

func ActiveTitleStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(activeTitleStartupKey{}) == true
}

type kwinWindowCommandStartupKey struct{}

// WithKWinWindowCommandStartup marks a CLI operation that calls the KWin
// interface it needs directly, without a separate startup probe.
func WithKWinWindowCommandStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), kwinWindowCommandStartupKey{}, true)
}

func KWinWindowCommandStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(kwinWindowCommandStartupKey{}) == true
}

type kwinWindowReadStartupKey struct{}

// WithKWinWindowReadStartup enables startup by authenticating the KWin Wayland peer.
func WithKWinWindowReadStartup(ctx context.Context) context.Context {
	return context.WithValue(WithKWinWindowCommandStartup(ctx), kwinWindowReadStartupKey{}, true)
}

func KWinWindowReadStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(kwinWindowReadStartupKey{}) == true
}

type kwinGeometryMutationKey struct{}

func WithKWinGeometryMutation(ctx context.Context) context.Context {
	return context.WithValue(WithKWinWindowReadStartup(ctx), kwinGeometryMutationKey{}, true)
}

func KWinGeometryMutation(ctx context.Context) bool {
	return ctx != nil && ctx.Value(kwinGeometryMutationKey{}) == true
}

type x11GeometryLookupKey struct{}

// WithX11GeometryLookup scopes the CLI lookup to verified identity, title,
// and frame geometry.
func WithX11GeometryLookup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), x11GeometryLookupKey{}, true)
}

func X11GeometryLookup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(x11GeometryLookupKey{}) == true
}

type x11ActivationLookupKey struct{}

// WithX11ActivationLookup marks a one-shot command whose handle only needs
// native identity and focus state.
func WithX11ActivationLookup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), x11ActivationLookupKey{}, true)
}

func X11ActivationLookup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(x11ActivationLookupKey{}) == true
}

type kwinGeometryInfoKey struct{}

// WithKWinGeometryInfo scopes an ID lookup to its caption and frame geometry.
func WithKWinGeometryInfo(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), kwinGeometryInfoKey{}, true)
}

func KWinGeometryInfo(ctx context.Context) bool {
	return ctx != nil && ctx.Value(kwinGeometryInfoKey{}) == true
}

type desktopSwitchObservationKey struct{}

// WithDesktopSwitchObservation records whether the backend verified this switch.
func WithDesktopSwitchObservation(ctx context.Context) (context.Context, func() bool) {
	var observed atomic.Bool
	return context.WithValue(Default(ctx), desktopSwitchObservationKey{}, &observed), observed.Load
}

// DesktopSwitchObservationRequested reports whether the caller can consume the
// backend's verification of the selected desktop.
func DesktopSwitchObservationRequested(ctx context.Context) bool {
	return ctx.Value(desktopSwitchObservationKey{}) != nil
}

// RecordDesktopSwitchObservation records an authoritative current desktop reply.
func RecordDesktopSwitchObservation(ctx context.Context) {
	if observed, ok := ctx.Value(desktopSwitchObservationKey{}).(*atomic.Bool); ok {
		observed.Store(true)
	}
}

type pasteDispatchGuardKey struct{}

// WithPasteDispatchGuard binds a private pre-dispatch check to a paste. It
// runs after clipboard publication while the session still owns its write slot.
func WithPasteDispatchGuard(ctx context.Context, guard func(context.Context) error) context.Context {
	return context.WithValue(Default(ctx), pasteDispatchGuardKey{}, guard)
}

// CheckPasteDispatch runs the optional guard without changing ordinary paste.
func CheckPasteDispatch(ctx context.Context) error {
	if guard, ok := Default(ctx).Value(pasteDispatchGuardKey{}).(func(context.Context) error); ok && guard != nil {
		return guard(ctx)
	}
	return nil
}
