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

type screenWait struct {
	context.Context //nolint:containedctx // Implements context.Context only for the duration of a screen wait.
	limit           time.Duration
}

// WithScreenWait keeps the wait's deadline across polls and bounds each
// capture separately when the wait can outlast a single backend call.
func WithScreenWait(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := WithTimeoutFallback(ctx, limit)
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) > limit {
		ctx = &screenWait{ctx, limit}
	}
	return ctx, cancel
}

// UnwrapScreenWait keeps the capture limit local to this wait. Predicates
// and nested operations inherit only the original deadline and cancellation.
func UnwrapScreenWait(ctx context.Context) (context.Context, time.Duration) {
	if wait, ok := ctx.(*screenWait); ok {
		return wait.Context, wait.limit
	}
	return ctx, 0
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

type activeAccessibilityWindowKey struct{}

// WithActiveAccessibilityWindow requires a bound accessibility window to stay active during an action.
func WithActiveAccessibilityWindow(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), activeAccessibilityWindowKey{}, true)
}

// ActiveAccessibilityWindow reports whether the action requires the bound window to stay active.
func ActiveAccessibilityWindow(ctx context.Context) bool {
	return ctx != nil && ctx.Value(activeAccessibilityWindowKey{}) == true
}

type defaultActionVerifierKey struct{}

// WithDefaultActionVerifier checks the bound target after action metadata is read.
func WithDefaultActionVerifier(ctx context.Context, verify func(context.Context) error) context.Context {
	return context.WithValue(Default(ctx), defaultActionVerifierKey{}, verify)
}

// DefaultActionVerifier returns the final check for a guarded default action.
func DefaultActionVerifier(ctx context.Context) func(context.Context) error {
	verify, _ := Default(ctx).Value(defaultActionVerifierKey{}).(func(context.Context) error)
	return verify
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

type kwinCloseVerificationStartKey struct{}

// WithKWinCloseVerificationStart supplies the verification deadline after KWin
// acknowledges the request, so the caller and backend share one time budget.
func WithKWinCloseVerificationStart(ctx context.Context, start func() time.Time) context.Context {
	return context.WithValue(Default(ctx), kwinCloseVerificationStartKey{}, start)
}

func KWinCloseVerificationStart(ctx context.Context) func() time.Time {
	start, _ := Default(ctx).Value(kwinCloseVerificationStartKey{}).(func() time.Time)
	return start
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

// WithKeyboardCommandStartup scopes virtual input setup to commands that only need keyboard input.
func WithKeyboardCommandStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), keyboardCommandStartupKey{}, true)
}

func KeyboardCommandStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(keyboardCommandStartupKey{}) != nil
}

type guardedKeyboardStartup struct{}

type keyboardDispatchGuardKey struct{}

type inputSessionKey struct{}

// ErrInputNotDispatched marks a request that failed before issuing native input.
var ErrInputNotDispatched = errors.New("native input was not dispatched")

// ErrInputEffectsPossible overrides a subordinate predispatch rejection when
// an earlier part of the same request could already have affected the desktop.
var ErrInputEffectsPossible = errors.New("earlier native input effects are possible")

func InputNotDispatched(ctx context.Context, err error) error {
	if ctx != nil && PersistentInput(ctx) {
		return errors.Join(ErrInputNotDispatched, err)
	}
	return err
}

// WithPersistentInput marks input requests whose explicit releases must be
// backed by an earlier hold in the same backend.
func WithPersistentInput(ctx context.Context) context.Context {
	return context.WithValue(ctx, inputSessionKey{}, true)
}

func PersistentInput(ctx context.Context) bool {
	return ctx.Value(inputSessionKey{}) == true
}

// WithKeyboardDispatchGuard installs a check for the backend to run after
// admission, readiness and any initial pacing, before sending a guarded unit.
func WithKeyboardDispatchGuard(ctx context.Context, guard func(context.Context) error) context.Context {
	return context.WithValue(ctx, keyboardDispatchGuardKey{}, guard)
}

type portalNeutralKeyboardKey struct{}

// WithPortalNeutralKeyboard requires neutral modifiers before EIS key dispatch.
// Only the first field shortcut can allow a connection with no observation yet.
func WithPortalNeutralKeyboard(ctx context.Context, allowUnobserved bool) context.Context {
	return context.WithValue(ctx, portalNeutralKeyboardKey{}, allowUnobserved)
}

// PortalNeutralKeyboard reports whether a portal key operation requires neutral
// modifiers and whether its caller permits the first unobserved shortcut.
func PortalNeutralKeyboard(ctx context.Context) (required, allowUnobserved bool) {
	allowUnobserved, required = ctx.Value(portalNeutralKeyboardKey{}).(bool)
	return required, allowUnobserved
}

type windowCorrelationVerifierKey struct{}

// WithWindowCorrelationVerifier allows a fresh AT-SPI focus tie to be checked
// against the managed window before it becomes a usable scope.
func WithWindowCorrelationVerifier(ctx context.Context, verify func(context.Context) error) context.Context {
	return context.WithValue(ctx, windowCorrelationVerifierKey{}, verify)
}

func WindowCorrelationVerifier(ctx context.Context) func(context.Context) error {
	verify, _ := ctx.Value(windowCorrelationVerifierKey{}).(func(context.Context) error)
	return verify
}

type locatorInvalidationKey struct{}

type focusedLocatorKey struct{}

// WithFocusedLocator limits a fresh locator read to focus discovery. Text
// selectors still need complete text evidence even on nonmatching controls.
func WithFocusedLocator(ctx context.Context, needsText bool) context.Context {
	return context.WithValue(ctx, focusedLocatorKey{}, needsText)
}

func FocusedLocator(ctx context.Context) (needsText, enabled bool) {
	needsText, enabled = ctx.Value(focusedLocatorKey{}).(bool)
	return needsText, enabled
}

// WithLocatorInvalidation lets a fresh traversal notice a pending change
// without consuming the event that the locator needs for its retry decision.
func WithLocatorInvalidation(ctx context.Context, pending func() bool) context.Context {
	return context.WithValue(ctx, locatorInvalidationKey{}, pending)
}

// LocatorInvalidated reports whether the caller will discard this traversal.
func LocatorInvalidated(ctx context.Context) bool {
	pending, _ := ctx.Value(locatorInvalidationKey{}).(func() bool)
	return pending != nil && pending()
}

type keyboardRecipientKey struct{}
type keyboardAttemptKey struct{}

var ErrKeyboardRecipientUnverified = errors.New("native keyboard recipient could not be verified")

// KeyboardRecipient carries the observed native identity to dispatch backends
// that can bind their connection or verify the server's actual focus.
type KeyboardRecipient struct {
	Backend, SessionID, NativeID, AppID, Class string
	PID                                        int32
}

func WithKeyboardRecipient(ctx context.Context, recipient KeyboardRecipient) context.Context {
	return context.WithValue(ctx, keyboardRecipientKey{}, recipient)
}

func ExpectedKeyboardRecipient(ctx context.Context) KeyboardRecipient {
	recipient, _ := ctx.Value(keyboardRecipientKey{}).(KeyboardRecipient)
	return recipient
}

func WithKeyboardDispatchAttempt(ctx context.Context, mark func()) context.Context {
	return context.WithValue(ctx, keyboardAttemptKey{}, mark)
}

func KeyboardDispatchGuard(ctx context.Context) func(context.Context) error {
	guard, _ := ctx.Value(keyboardDispatchGuardKey{}).(func(context.Context) error)
	return guard
}

func CheckKeyboardDispatch(ctx context.Context) error {
	guard := KeyboardDispatchGuard(ctx)
	if guard == nil {
		return nil
	}
	if err := guard(ctx); err != nil {
		return err
	}
	if mark, ok := ctx.Value(keyboardAttemptKey{}).(func()); ok {
		mark()
	}
	return nil
}

// WithGuardedKeyboardStartup completes virtual keyboard readiness before the
// caller observes focus for its first dispatch.
func WithGuardedKeyboardStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), keyboardCommandStartupKey{}, guardedKeyboardStartup{})
}

func GuardedKeyboardStartup(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, guarded := ctx.Value(keyboardCommandStartupKey{}).(guardedKeyboardStartup)
	return guarded
}

type standalonePointerActionKey struct{}

// WithStandalonePointerAction marks a short-lived CLI click or scroll that needs recipient
// readiness when creating the first pointer on a seat.
func WithStandalonePointerAction(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), standalonePointerActionKey{}, true)
}

func StandalonePointerAction(ctx context.Context) bool {
	return Default(ctx).Value(standalonePointerActionKey{}) == true
}

type clipboardOwnerExecutableKey struct{}
type clipboardOwnerReleaseKey struct{}
type clipboardSetStartupKey struct{}
type clipboardOwnerReuseKey struct{}
type clipboardPlainTextWriteKey struct{}

// WithClipboardPlainTextWrite guards a temporary write on backends that
// can check the current selection formats before replacement.
func WithClipboardPlainTextWrite(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), clipboardPlainTextWriteKey{}, true)
}

func ClipboardPlainTextWrite(ctx context.Context) bool {
	return Default(ctx).Value(clipboardPlainTextWriteKey{}) == true
}

type clipboardOwnerRelease struct {
	register     func(func())
	requireUnset bool
}

// WithClipboardOwnerRelease assigns a successful temporary Wayland owner to
// the caller. The caller must release it after clipboard cleanup.
func WithClipboardOwnerRelease(ctx context.Context, register func(release func())) context.Context {
	return context.WithValue(Default(ctx), clipboardOwnerReleaseKey{}, clipboardOwnerRelease{register: register})
}

// WithTemporaryClipboardOwnerForUnsetSelection requires confirmation of an
// unset selection before staging and hands the temporary owner to the caller.
func WithTemporaryClipboardOwnerForUnsetSelection(ctx context.Context, register func(release func())) context.Context {
	return context.WithValue(Default(ctx), clipboardOwnerReleaseKey{}, clipboardOwnerRelease{register: register, requireUnset: true})
}

func ClipboardOwnerRelease(ctx context.Context) func(func()) {
	owner, _ := Default(ctx).Value(clipboardOwnerReleaseKey{}).(clipboardOwnerRelease)
	return owner.register
}

func ClipboardRequiresUnsetSelection(ctx context.Context) bool {
	owner, _ := Default(ctx).Value(clipboardOwnerReleaseKey{}).(clipboardOwnerRelease)
	return owner.requireUnset
}

// WithClipboardOwnerReuse keeps a native Wayland publisher available across
// the sequential clipboard operations of one script.
func WithClipboardOwnerReuse(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), clipboardOwnerReuseKey{}, true)
}

func ClipboardOwnerReuse(ctx context.Context) bool {
	return Default(ctx).Value(clipboardOwnerReuseKey{}) == true
}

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

type outputListBufferKey struct{}

// OutputRows stores the last inventory consumed by a serial script. Only an
// exact match with the previous inventory may set Unchanged.
type OutputRows[T any] struct {
	Rows      []T
	Unchanged bool
}

// WithOutputListBuffer lends rows to serial inventories. Each result is
// consumed in full before the next list may overwrite its storage.
func WithOutputListBuffer[T any](ctx context.Context, rows *OutputRows[T]) context.Context {
	return context.WithValue(ctx, outputListBufferKey{}, rows)
}

func OutputListBuffer[T any](ctx context.Context) *OutputRows[T] {
	if ctx == nil {
		return nil
	}
	rows, _ := ctx.Value(outputListBufferKey{}).(*OutputRows[T])
	return rows
}

type screenResolutionStartupKey struct{}

// WithScreenResolutionStartup marks a CLI session that only reads dimensions.
func WithScreenResolutionStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), screenResolutionStartupKey{}, true)
}

func ScreenResolutionStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(screenResolutionStartupKey{}) == true
}

type screenWholeDesktopKey struct{}

// WithScreenWholeDesktop identifies a command requesting every output.
func WithScreenWholeDesktop(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), screenWholeDesktopKey{}, true)
}

// ScreenWholeDesktop reports whether a partial desktop result must be refused.
func ScreenWholeDesktop(ctx context.Context) bool {
	return Default(ctx).Value(screenWholeDesktopKey{}) == true
}

type screenPointsStartupKey struct{}

// WithScreenPointsStartup identifies a CLI session scoped to checked point sampling.
func WithScreenPointsStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), screenPointsStartupKey{}, true)
}

// ScreenPointsStartup reports whether the session needs only point sampling.
func ScreenPointsStartup(ctx context.Context) bool {
	return Default(ctx).Value(screenPointsStartupKey{}) == true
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

type screenVerifiedGrabStartupKey struct{}

// WithScreenVerifiedGrabStartup identifies a CLI's first geometry-checked capture.
func WithScreenVerifiedGrabStartup(ctx context.Context, region image.Rectangle) context.Context {
	return context.WithValue(Default(ctx), screenVerifiedGrabStartupKey{}, &region)
}

// ScreenVerifiedGrabStartup returns the region and identity of that request.
func ScreenVerifiedGrabStartup(ctx context.Context) *image.Rectangle {
	request, _ := Default(ctx).Value(screenVerifiedGrabStartupKey{}).(*image.Rectangle)
	return request
}

type borrowedScreenWatchFrameKey struct{}

// WithBorrowedScreenWatchFrame allows a synchronous encoder to read a capture
// or its crops. The consumer must neither mutate the pixels nor retain the images.
func WithBorrowedScreenWatchFrame(ctx context.Context) context.Context {
	return context.WithValue(ctx, borrowedScreenWatchFrameKey{}, true)
}

func BorrowedScreenWatchFrame(ctx context.Context) bool {
	return ctx.Value(borrowedScreenWatchFrameKey{}) == true
}

type screenWatchTargetKey struct{}

// ScreenWatchTargetKind identifies the source of a watched region.
type ScreenWatchTargetKind uint8

const (
	ScreenWatchRegion ScreenWatchTargetKind = iota + 1
	ScreenWatchWindow
)

// WithScreenWatchTarget preserves the observation semantics of the source.
func WithScreenWatchTarget(ctx context.Context, kind ScreenWatchTargetKind) context.Context {
	return context.WithValue(ctx, screenWatchTargetKey{}, kind)
}

func ScreenWatchTarget(ctx context.Context) ScreenWatchTargetKind {
	kind, _ := Default(ctx).Value(screenWatchTargetKey{}).(ScreenWatchTargetKind)
	return kind
}

type screenWatchCaptureBufferKey struct{}

// WithScreenWatchCaptureBuffer lends an exclusive buffer for one root
// capture. The caller retains it until both comparison and encoding finish.
func WithScreenWatchCaptureBuffer(ctx context.Context, buffer *[]byte) context.Context {
	return context.WithValue(ctx, screenWatchCaptureBufferKey{}, buffer)
}

func ScreenWatchCaptureBuffer(ctx context.Context) *[]byte {
	buffer, _ := ctx.Value(screenWatchCaptureBufferKey{}).(*[]byte)
	return buffer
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

type kwinInventorySnapshotKey struct{}

// WithKWinInventorySnapshot requests the CLI inventory from one atomic KWin observation.
func WithKWinInventorySnapshot(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), kwinInventorySnapshotKey{}, true)
}

// KWinInventorySnapshot reports whether the caller uses an atomic inventory.
func KWinInventorySnapshot(ctx context.Context) bool {
	return ctx != nil && ctx.Value(kwinInventorySnapshotKey{}) == true
}

type kwinMutationIdentityKey struct{}

func WithKWinMutationIdentity(ctx context.Context) context.Context {
	return context.WithValue(WithKWinWindowReadStartup(ctx), kwinMutationIdentityKey{}, true)
}

func KWinMutationIdentity(ctx context.Context) bool {
	return ctx != nil && ctx.Value(kwinMutationIdentityKey{}) == true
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

type launchGridKey struct{}

// WithLaunchGrid lets a synchronous resize report the alternate outer size
// implied by an X11 client's resize increments. The backend never retains dst.
func WithLaunchGrid(ctx context.Context, dst *image.Point) context.Context {
	return context.WithValue(ctx, launchGridKey{}, dst)
}

func LaunchGrid(ctx context.Context) *image.Point {
	dst, _ := ctx.Value(launchGridKey{}).(*image.Point)
	return dst
}

type x11ActivationStartupKey struct{}

// WithX11ActivationStartup scopes a private connection to a single verified
// activation by canonical X11 ID. It needs only identity and focus state.
func WithX11ActivationStartup(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), x11ActivationStartupKey{}, true)
}

func X11ActivationStartup(ctx context.Context) bool {
	return ctx != nil && ctx.Value(x11ActivationStartupKey{}) == true
}

type x11ActivationLookupKey struct{}

// Geometry workflows also need activation lookup. Store their additional
// requirements on the same context node, preserving any enclosing scope.
type x11LookupFlags uint8

const (
	lookupActivation x11LookupFlags = 1 << iota
	lookupGeometryChange
	lookupGeometryScript
)

func x11Lookup(ctx context.Context) x11LookupFlags {
	if ctx == nil {
		return 0
	}
	f, _ := ctx.Value(x11ActivationLookupKey{}).(x11LookupFlags)
	return f
}

func withX11Lookup(ctx context.Context, extra x11LookupFlags) context.Context {
	return context.WithValue(Default(ctx), x11ActivationLookupKey{}, x11Lookup(ctx)|lookupActivation|extra)
}

// WithX11ActivationLookup marks a one-shot command whose handle only needs
// native identity and focus state.
func WithX11ActivationLookup(ctx context.Context) context.Context {
	return withX11Lookup(ctx, 0)
}

func X11ActivationLookup(ctx context.Context) bool {
	return x11Lookup(ctx)&lookupActivation != 0
}

// WithX11GeometryChange scopes a private connection to one checked move
// or resize. No later operation needs root property notifications.
func WithX11GeometryChange(ctx context.Context) context.Context {
	return withX11Lookup(ctx, lookupGeometryChange)
}

func X11GeometryChange(ctx context.Context) bool {
	return x11Lookup(ctx)&lookupGeometryChange != 0
}

// WithX11GeometryScript marks a completely classified, serial workflow of
// checked geometry operations. Movement requires the window manager atoms.
func WithX11GeometryScript(ctx context.Context) context.Context {
	return withX11Lookup(ctx, lookupGeometryScript)
}

func X11GeometryScript(ctx context.Context) bool {
	return x11Lookup(ctx)&lookupGeometryScript != 0
}

type kwinGeometryInfoKey struct{}

// WithKWinGeometryInfo scopes an ID lookup to its caption and frame geometry.
func WithKWinGeometryInfo(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), kwinGeometryInfoKey{}, true)
}

func KWinGeometryInfo(ctx context.Context) bool {
	return ctx != nil && ctx.Value(kwinGeometryInfoKey{}) == true
}

type kwinStackingInfoKey struct{}

// WithKWinStackingInfo limits the next window refresh to identity and stacking.
func WithKWinStackingInfo(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), kwinStackingInfoKey{}, true)
}

func KWinStackingInfo(ctx context.Context) bool {
	return ctx != nil && ctx.Value(kwinStackingInfoKey{}) == true
}

type desktopAssignmentInfoKey struct{}

// WithDesktopAssignmentInfo limits the refresh to identity and assigned desktops.
func WithDesktopAssignmentInfo(ctx context.Context) context.Context {
	return context.WithValue(Default(ctx), desktopAssignmentInfoKey{}, true)
}

func DesktopAssignmentInfo(ctx context.Context) bool {
	return ctx != nil && ctx.Value(desktopAssignmentInfoKey{}) == true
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

type pasteDispatchKey struct{}

// WithPasteDispatch routes the paste chord through guarded keyboard dispatch
// after clipboard publication while the session still owns its write slot.
func WithPasteDispatch(ctx context.Context, dispatch func(context.Context, string) error) context.Context {
	return context.WithValue(Default(ctx), pasteDispatchKey{}, dispatch)
}

// PasteDispatch returns the optional guarded paste dispatcher.
func PasteDispatch(ctx context.Context) func(context.Context, string) error {
	dispatch, _ := Default(ctx).Value(pasteDispatchKey{}).(func(context.Context, string) error)
	return dispatch
}

// TakeGate waits for the token or cancellation. Callers must recheck ctx
// after taking the token, since cancellation can race either receive.
func TakeGate(ctx context.Context, gate <-chan struct{}) error {
	// Avoid creating the context's Done channel for uncontended calls.
	select {
	case <-gate:
		return nil
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-gate:
		return nil
	}
}
