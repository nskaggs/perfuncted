//go:build linux
// +build linux

package input

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/bendahl/uinput"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/keymap"
	oplife "github.com/nskaggs/perfuncted/v2/internal/operation"
	"github.com/nskaggs/perfuncted/v2/internal/util"
)

var _ Inputter = (*UinputBackend)(nil)

// UinputBackend injects keyboard and mouse events via /dev/uinput.
// It is compositor-agnostic and works on X11, XWayland, and all Wayland compositors.
//
// Permission: /dev/uinput typically requires group "input" membership or a udev rule:
//
//	KERNEL=="uinput", GROUP="input", MODE="0660"
//
// Sandboxed environments (Flatpak, Snap) may also block access.
//
// Mouse movement uses a virtual touchpad with absolute axes spanning the
// actual logical pixels [0,width-1] and [0,height-1].
type UinputBackend struct {
	// Logical dimensions assigned to a constructed absolute-axis device.
	// Raw synthetic backends without device dimensions retain their existing
	// test-only behavior; runtime constructors always populate both fields.
	logicalWidth, logicalHeight int32
	// Authoritative only for a compositor-reported, single logical output
	// starting at (0,0). Explicit constructor dimensions are not proof.
	verifiedSingleLogicalOutput bool
	// The kernel accepting events is not proof that the compositor has
	// registered or consumed them. Runtime devices need a bounded settle.
	readyAt      time.Time
	lastDispatch time.Time
	keyInterval  time.Duration
	nextKeyAt    time.Time
	kb           uinput.Keyboard
	touchpad     uinput.TouchPad
	mouse        uinput.Mouse // lazy-initialised on first scroll
	charToRune   map[rune]kernelChar

	// heldMods records which modifier keys the caller is holding through
	// KeyDown. Type sends a combination by pressing modifiers around the key and
	// releasing them afterwards; a modifier the caller already holds must not be
	// released, or the caller's gesture ends partway through.
	heldMu   sync.Mutex
	heldMods uint32
	heldKeys map[int]bool // caller-owned non-modifier holds, serialized with heldMu

	// operations owns admission, active cancellation, and close results.
	operations oplife.Tracker

	// operationGate serializes each complete public input operation so device
	// event writes cannot interleave with another logical operation.
	gateOnce      sync.Once
	operationGate chan struct{}
	// mouseMu owns lazy mouse creation, use, and pointer replacement during
	// teardown. It is separate from lifecycleMu to keep lock ordering clear.
	mouseMu sync.Mutex
}

// uinput has no compositor acknowledgement. Allow bounded discovery and
// consumption time for short-lived devices; never report delivery as verified.
const uinputSettle = 400 * time.Millisecond
const uinputDrain = 100 * time.Millisecond

// Keep event bursts small enough for the compositor and application to consume.
// This is pacing, not an acknowledgement of delivery.
const uinputKeyInterval = 10 * time.Millisecond

var errUinputBackendClosed = errors.New("input/uinput: backend is closed")

var createUinputMouse = uinput.CreateMouse

// Device construction is behind narrow, swappable seams so the real lifetime,
// rollback, and keyboard layout fallback can be exercised without /dev/uinput.
var statUinputDevice = os.Stat
var createUinputKeyboard = uinput.CreateKeyboard
var createUinputTouchpad = uinput.CreateTouchPad
var readUinputKernelMap = buildKernelRuneMap

// kernelChar maps a rune to its evdev keycode and shift requirement
// using the active kernel keymap.
type kernelChar struct {
	keycode int
	shift   bool
}

// NewUinputBackend opens /dev/uinput and creates virtual keyboard and touchpad devices.
// maxX and maxY are the logical screen width and height, not the last pixel
// indices. Evdev axis maxima are inclusive, so each device uses maxX-1/maxY-1.
// Returns an error with a hint when the device exists but permission is denied.
//
// Text typing is layout-independent: the kernel keymap is queried at init to
// determine which evdev keycode + shift state produces each character.
// Falls back to a static US QWERTY map if the kernel keymap is inaccessible.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func NewUinputBackend(maxX, maxY int32) (*UinputBackend, error) {
	if err := validateUinputDimensions(maxX, maxY); err != nil {
		return nil, err
	}
	if _, err := statUinputDevice("/dev/uinput"); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("input/uinput: /dev/uinput not found; kernel module uinput may not be loaded: %w", err)
		}
		return nil, fmt.Errorf("input/uinput: inspect /dev/uinput: %w", err)
	}

	kb, err := createUinputKeyboard("/dev/uinput", []byte("perfuncted-keyboard"))
	if err != nil {
		var rollbackErr error
		if !util.IsNil(kb) {
			if closeErr := kb.Close(); closeErr != nil {
				rollbackErr = fmt.Errorf("input/uinput: close partially created keyboard: %w", closeErr)
			}
		}
		if errors.Is(err, os.ErrPermission) {
			return nil, errors.Join(fmt.Errorf("input/uinput: permission denied opening /dev/uinput; "+
				"add yourself to the 'input' group or create a udev rule: "+
				"KERNEL==\"uinput\", GROUP=\"input\", MODE=\"0660\""), err, rollbackErr)
		}
		return nil, errors.Join(fmt.Errorf("input/uinput: create keyboard: %w", err), rollbackErr)
	}
	if util.IsNil(kb) {
		return nil, errors.New("input/uinput: create keyboard: factory returned nil device")
	}

	tp, err := createUinputTouchpad("/dev/uinput", []byte("perfuncted-touchpad"), 0, maxX-1, 0, maxY-1)
	if err == nil && util.IsNil(tp) {
		err = errors.New("factory returned nil device")
	}
	if err != nil {
		// Partially-created devices are still owned by this constructor, even
		// when a factory returns a device together with an error. Attempt
		// every rollback and retain all failures for the caller.
		createErr := fmt.Errorf("input/uinput: create touchpad: %w", err)
		if !util.IsNil(tp) {
			if closeErr := tp.Close(); closeErr != nil {
				createErr = errors.Join(createErr, fmt.Errorf("input/uinput: close partially created touchpad: %w", closeErr))
			}
		}
		if closeErr := kb.Close(); closeErr != nil {
			createErr = errors.Join(createErr, fmt.Errorf("input/uinput: close keyboard after failed touchpad: %w", closeErr))
		}
		return nil, createErr
	}

	charToRune, err := readUinputKernelMap()
	if err != nil {
		charToRune = qwertyRuneMap()
	}

	return &UinputBackend{kb: kb, touchpad: tp, charToRune: charToRune, logicalWidth: maxX, logicalHeight: maxY, readyAt: time.Now().Add(uinputSettle), keyInterval: uinputKeyInterval}, nil
}

// PointerCoordinateSpace is available only when the runtime established a
// single-output logical coordinate mapping during device creation. Direct
// constructor callers and multimonitor setups cannot assume this mapping.
func (b *UinputBackend) PointerCoordinateSpace(ctx context.Context) (CoordinateSpaceInfo, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return CoordinateSpaceInfo{}, err
	}
	if b == nil || !b.verifiedSingleLogicalOutput {
		return CoordinateSpaceInfo{}, unsupportedError("input/uinput", "pointer coordinate space")
	}
	if b.operations.Closed() {
		return CoordinateSpaceInfo{}, errUinputBackendClosed
	}
	return CoordinateSpaceInfo{Kind: CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1}, nil
}

func (b *UinputBackend) operationGateChannel() chan struct{} {
	b.gateOnce.Do(func() {
		b.operationGate = make(chan struct{}, 1)
		b.operationGate <- struct{}{}
	})
	return b.operationGate
}

func (b *UinputBackend) beginOperation(ctx context.Context) (context.Context, func(), error) {
	if b == nil {
		return nil, nil, errors.New("input/uinput: backend is nil")
	}
	return b.operations.Begin(ctx, errUinputBackendClosed)
}
func (b *UinputBackend) withOperation(ctx context.Context, fn func(context.Context) error) error {
	opCtx, finish, err := b.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer finish()

	gate := b.operationGateChannel()
	select {
	case <-opCtx.Done():
		return opCtx.Err()
	case <-gate:
	}
	defer func() { gate <- struct{}{} }()
	if err := opCtx.Err(); err != nil {
		return err
	}
	if err := sleepContext(opCtx, time.Until(b.readyAt)); err != nil {
		return err
	}
	if !b.readyAt.IsZero() {
		defer func() { b.lastDispatch = time.Now() }()
	}
	// A device can finish its write while the owning request is canceled.
	// Preserve both the device error and the late cancellation; success
	// must not be reported after an operation has lost its lifetime.
	return errors.Join(fn(opCtx), contextOutcome(opCtx))
}

// keyCode maps generic Key identifiers to uinput codes.
// Use internal/keymap to resolve string names — this keeps naming consistent
// across backends.
var keyCode = [...]int{
	keymap.KeyA: uinput.KeyA, keymap.KeyB: uinput.KeyB, keymap.KeyC: uinput.KeyC, keymap.KeyD: uinput.KeyD,
	keymap.KeyE: uinput.KeyE, keymap.KeyF: uinput.KeyF, keymap.KeyG: uinput.KeyG, keymap.KeyH: uinput.KeyH,
	keymap.KeyI: uinput.KeyI, keymap.KeyJ: uinput.KeyJ, keymap.KeyK: uinput.KeyK, keymap.KeyL: uinput.KeyL,
	keymap.KeyM: uinput.KeyM, keymap.KeyN: uinput.KeyN, keymap.KeyO: uinput.KeyO, keymap.KeyP: uinput.KeyP,
	keymap.KeyQ: uinput.KeyQ, keymap.KeyR: uinput.KeyR, keymap.KeyS: uinput.KeyS, keymap.KeyT: uinput.KeyT,
	keymap.KeyU: uinput.KeyU, keymap.KeyV: uinput.KeyV, keymap.KeyW: uinput.KeyW, keymap.KeyX: uinput.KeyX,
	keymap.KeyY: uinput.KeyY, keymap.KeyZ: uinput.KeyZ,
	keymap.Key0: uinput.Key0, keymap.Key1: uinput.Key1, keymap.Key2: uinput.Key2, keymap.Key3: uinput.Key3,
	keymap.Key4: uinput.Key4, keymap.Key5: uinput.Key5, keymap.Key6: uinput.Key6, keymap.Key7: uinput.Key7,
	keymap.Key8: uinput.Key8, keymap.Key9: uinput.Key9,
	keymap.KeySpace:     uinput.KeySpace,
	keymap.KeyEnter:     uinput.KeyEnter,
	keymap.KeyTab:       uinput.KeyTab,
	keymap.KeyBackspace: uinput.KeyBackspace,
	keymap.KeyEscape:    uinput.KeyEsc,
	keymap.KeyCtrl:      uinput.KeyLeftctrl,
	keymap.KeyAlt:       uinput.KeyLeftalt,
	keymap.KeyShift:     uinput.KeyLeftshift,
	keymap.KeySuper:     uinput.KeyLeftmeta,
	keymap.KeyUp:        uinput.KeyUp,
	keymap.KeyDown:      uinput.KeyDown,
	keymap.KeyLeft:      uinput.KeyLeft,
	keymap.KeyRight:     uinput.KeyRight,
	keymap.KeyHome:      uinput.KeyHome,
	keymap.KeyEnd:       uinput.KeyEnd,
	keymap.KeyPageUp:    uinput.KeyPageup,
	keymap.KeyPageDown:  uinput.KeyPagedown,
	keymap.KeyInsert:    uinput.KeyInsert,
	keymap.KeyDelete:    uinput.KeyDelete,
	keymap.KeyF1:        uinput.KeyF1, keymap.KeyF2: uinput.KeyF2, keymap.KeyF3: uinput.KeyF3,
	keymap.KeyF4: uinput.KeyF4, keymap.KeyF5: uinput.KeyF5, keymap.KeyF6: uinput.KeyF6,
	keymap.KeyF7: uinput.KeyF7, keymap.KeyF8: uinput.KeyF8, keymap.KeyF9: uinput.KeyF9,
	keymap.KeyF10: uinput.KeyF10, keymap.KeyF11: uinput.KeyF11, keymap.KeyF12: uinput.KeyF12,
}

func (b *UinputBackend) resolveKey(key string) (int, error) {
	// Physical key names are an ASCII protocol namespace. Unicode case
	// folding aliases characters such as U+0130 (İ) and U+212A (K) to
	// unrelated ASCII keys, which must not authorize keyboard injection.
	for i := 0; i < len(key); i++ {
		if key[i] >= 0x80 {
			return 0, fmt.Errorf("input/uinput: unknown key %q", key)
		}
	}
	if k, ok := keymap.FromString(key); ok && k >= 0 && int(k) < len(keyCode) {
		if code := keyCode[k]; code != 0 {
			return code, nil
		}
	}
	return 0, fmt.Errorf("input/uinput: unknown key %q", key)
}

// KeyDown presses and holds key through uinput.
func (b *UinputBackend) KeyDown(ctx context.Context, key string) error {
	return b.withOperation(ctx, func(context.Context) error {
		if b.kb == nil {
			return unsupportedError("input/uinput", "keyboard device unavailable")
		}
		code, err := b.resolveKey(key)
		if err != nil {
			return err
		}
		if b.keyHeld(code) {
			return fmt.Errorf("input/uinput: keycode %d is already held", code)
		}
		if err := b.kb.KeyDown(code); err != nil {
			return err
		}
		b.markKeyHeld(code)
		return nil
	})
}

// KeyUp releases key through uinput.
func (b *UinputBackend) KeyUp(ctx context.Context, key string) error {
	return b.withOperation(ctx, func(context.Context) error {
		if b.kb == nil {
			return unsupportedError("input/uinput", "keyboard device unavailable")
		}
		code, err := b.resolveKey(key)
		if err != nil {
			return err
		}
		if !b.keyHeld(code) {
			return fmt.Errorf("input/uinput: keycode %d not held", code)
		}
		if err := b.kb.KeyUp(code); err != nil {
			return err
		}
		b.markKeyReleased(code)
		return nil
	})
}

// Type sends text through uinput using the input key syntax.
func (b *UinputBackend) Type(ctx context.Context, s string) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		if contextutil.KeyboardDispatchGuard(ctx) != nil {
			return contextutil.ErrKeyboardRecipientUnverified
		}
		return b.typeContext(ctx, s)
	})
}

// TypeLiteral sends text literally, without interpreting key syntax.
func (b *UinputBackend) TypeLiteral(ctx context.Context, s string) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		if contextutil.KeyboardDispatchGuard(ctx) != nil {
			return contextutil.ErrKeyboardRecipientUnverified
		}
		return b.typeText(ctx, s)
	})
}

// PreflightLiteral validates the current kernel keymap and held keys without
// injecting input.
func (b *UinputBackend) PreflightLiteral(ctx context.Context, s string) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.preflightLiteral(ctx, s)
	})
}

//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (b *UinputBackend) typeContext(ctx context.Context, s string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.kb == nil {
		return unsupportedError("input/uinput", "keyboard device unavailable")
	}
	actions, err := parseKeySendContext(ctx, s)
	if err != nil {
		return err
	}
	// Validate the *entire* command before emitting any keyboard events.
	// Otherwise an unsupported tail leaves unintended text or a shortcut in
	// the focused application even though the requested command failed.
	for _, a := range actions {
		if a.text != "" {
			if err := b.validateTextRunes(a.text); err != nil {
				return err
			}
		}
		if a.key != "" {
			if _, err := b.resolveKey(a.key); err != nil {
				return err
			}
		}
	}
	// Validate caller-owned modifier transitions for the entire batch before
	// typing anything. Chords have temporary holds and do not change this
	// state; explicit down/up actions do.
	if err := b.validateHeldModifierSequence(actions); err != nil {
		return err
	}
	for _, a := range actions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.text != "" {
			if err := b.typeText(ctx, a.text); err != nil {
				return err
			}
			continue
		}
		if a.key == "" {
			continue
		}
		code, err := b.resolveKey(a.key)
		if err != nil {
			return err
		}
		if err := b.waitNextKey(ctx); err != nil {
			return err
		}
		if err := b.typeKeyWithMods(ctx, code, a.down, a.up, a.modifiers); err != nil {
			return err
		}
		b.markKeyDispatched()
	}
	return nil
}

// validateHeldModifierSequence checks the complete batch against the
// modifier holds currently owned by this backend. A stray release at the
// tail must not cause the preceding valid characters to be typed.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (b *UinputBackend) validateHeldModifierSequence(actions []keySend) error {
	b.heldMu.Lock()
	held := b.heldMods
	heldKeys := make(map[int]bool, len(b.heldKeys))
	for code, down := range b.heldKeys {
		heldKeys[code] = down
	}
	b.heldMu.Unlock()
	for _, action := range actions {
		// Text uses KeyPress, which includes a release. A held ordinary
		// key must not be tapped by a later text action in the same batch.
		for _, ch := range action.text {
			if kc, ok := b.charToRune[ch]; ok && heldKeys[kc.keycode] {
				return fmt.Errorf("input/uinput: text keycode %d is already held", kc.keycode)
			}
		}
		if action.key == "" {
			continue
		}
		code, err := b.resolveKey(action.key)
		if err != nil {
			return err
		}
		bit := modifierBit(code)
		if bit == 0 {
			switch {
			case action.up:
				if !heldKeys[code] {
					return fmt.Errorf("input/uinput: keycode %d not held", code)
				}
				delete(heldKeys, code)
			case action.down:
				if heldKeys[code] {
					return fmt.Errorf("input/uinput: keycode %d is already held", code)
				}
				heldKeys[code] = true
			default:
				if heldKeys[code] {
					return fmt.Errorf("input/uinput: keycode %d is already held", code)
				}
			}
			continue
		}
		switch {
		case action.up:
			if held&bit == 0 {
				return fmt.Errorf("input/uinput: modifier keycode %d not held", code)
			}
			held &^= bit
		case action.down:
			if held&bit != 0 {
				return fmt.Errorf("input/uinput: modifier keycode %d is already held", code)
			}
			held |= bit
		default:
			// A tap includes a release and must not consume an explicit
			// modifier hold from an earlier operation in this batch.
			if held&bit != 0 {
				return fmt.Errorf("input/uinput: modifier keycode %d is already held", code)
			}
		}
	}
	return nil
}

// modifierBit returns the held-modifier mask bit for a keycode, or zero for
// a non-modifier key.
func modifierBit(code int) uint32 {
	switch code {
	case uinput.KeyLeftshift:
		return 1 << 0
	case uinput.KeyRightshift:
		return 1 << 1
	case uinput.KeyLeftctrl:
		return 1 << 2
	case uinput.KeyRightctrl:
		return 1 << 3
	case uinput.KeyLeftalt:
		return 1 << 4
	case uinput.KeyRightalt:
		return 1 << 5
	case uinput.KeyLeftmeta:
		return 1 << 6
	case uinput.KeyRightmeta:
		return 1 << 7
	default:
		return 0
	}
}

// modifierHeld reports whether the caller is already holding code.
func (b *UinputBackend) modifierHeld(code int) bool {
	bit := modifierBit(code)
	if bit == 0 {
		return false
	}
	b.heldMu.Lock()
	defer b.heldMu.Unlock()
	return b.heldMods&bit != 0
}

func (b *UinputBackend) markModifierHeld(code int) {
	bit := modifierBit(code)
	if bit == 0 {
		return
	}
	b.heldMu.Lock()
	b.heldMods |= bit
	b.heldMu.Unlock()
}

func (b *UinputBackend) markModifierReleased(code int) {
	bit := modifierBit(code)
	if bit == 0 {
		return
	}
	b.heldMu.Lock()
	b.heldMods &^= bit
	b.heldMu.Unlock()
}

// keyHeld is the common ownership check for direct and typed key sequences.
func (b *UinputBackend) keyHeld(code int) bool {
	if modifierBit(code) != 0 {
		return b.modifierHeld(code)
	}
	b.heldMu.Lock()
	defer b.heldMu.Unlock()
	return b.heldKeys[code]
}

func (b *UinputBackend) markKeyHeld(code int) {
	if modifierBit(code) != 0 {
		b.markModifierHeld(code)
		return
	}
	b.heldMu.Lock()
	if b.heldKeys == nil {
		b.heldKeys = make(map[int]bool)
	}
	b.heldKeys[code] = true
	b.heldMu.Unlock()
}

func (b *UinputBackend) markKeyReleased(code int) {
	if modifierBit(code) != 0 {
		b.markModifierReleased(code)
		return
	}
	b.heldMu.Lock()
	delete(b.heldKeys, code)
	b.heldMu.Unlock()
}

// temporaryModifiers returns the modifiers this operation must press, which is
// the requested set minus the ones the caller is already holding.
func (b *UinputBackend) temporaryModifiers(modKeys []int) []int {
	temporary := make([]int, 0, len(modKeys))
	for _, mk := range modKeys {
		if !b.modifierHeld(mk) {
			temporary = append(temporary, mk)
		}
	}
	return temporary
}

// typeKeyWithMods presses modifier keys, sends the key action, then releases
// modifiers in reverse order. If any step fails, already-pressed modifiers
// are released before the error is returned.
func (b *UinputBackend) typeKeyWithMods(ctx context.Context, code int, down, up bool, mods modifiers) error { //nolint:gocyclo
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}

	// Build ordered list of modifier keycodes.
	var modKeys []int
	if mods.shift {
		modKeys = append(modKeys, uinput.KeyLeftshift)
	}
	if mods.ctrl {
		modKeys = append(modKeys, uinput.KeyLeftctrl)
	}
	if mods.alt {
		modKeys = append(modKeys, uinput.KeyLeftalt)
	}
	if mods.super {
		modKeys = append(modKeys, uinput.KeyLeftmeta)
	}

	// Only the modifiers the caller is not already holding are pressed here, and
	// only those are released afterwards.
	modKeys = b.temporaryModifiers(modKeys)

	// Press modifiers; release any already-pressed ones on failure.
	pressed := 0
	releaseHeld := func() error {
		var cleanupErr error
		for i := pressed - 1; i >= 0; i-- {
			cleanupErr = errors.Join(cleanupErr, b.kb.KeyUp(modKeys[i]))
		}
		return cleanupErr
	}
	fail := func(err error) error {
		return errors.Join(err, releaseHeld())
	}
	for _, mk := range modKeys {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		// KeyDown can write the event before its synchronization fails.
		pressed++
		if err := b.kb.KeyDown(mk); err != nil {
			return fail(err)
		}
	}

	// Send the key.
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	// The explicit down/up syntax has to move the same bookkeeping KeyDown and
	// KeyUp move. Without it a modifier held through Type was invisible to
	// modifierHeld, so the next operation pressed it a second time instead of
	// recognising it was already down.
	switch {
	case up:
		if err := b.kb.KeyUp(code); err != nil {
			return fail(err)
		}
		b.markKeyReleased(code)
	case down:
		if err := b.kb.KeyDown(code); err != nil {
			return fail(errors.Join(err, b.kb.KeyUp(code)))
		}
		b.markKeyHeld(code)
	default:
		if err := b.tapKey(code); err != nil {
			return fail(err)
		}
	}

	// Release modifiers in reverse order.
	var cleanupErr error
	for i := len(modKeys) - 1; i >= 0; i-- {
		cleanupErr = errors.Join(cleanupErr, b.kb.KeyUp(modKeys[i]))
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	return nil
}

// A failed synchronization can follow a delivered press. Tap callers
// preflight ownership before entering this path.
func (b *UinputBackend) tapKey(code int) error {
	if err := b.kb.KeyPress(code); err != nil {
		return errors.Join(err, b.kb.KeyUp(code))
	}
	return nil
}

// releaseShift releases a temporary shift modifier and preserves a preceding
// key error. Keeping this cleanup in one path ensures a failed KeyPress cannot
// strand Shift without reporting the release failure to the caller.
func (b *UinputBackend) releaseShift(err error) error {
	if releaseErr := b.kb.KeyUp(uinput.KeyLeftshift); releaseErr != nil {
		return errors.Join(err, releaseErr)
	}
	return err
}

// typeText types literal text character-by-character using the kernel keymap
// to determine the correct evdev keycode and shift state for each rune.
// This is layout-independent: on AZERTY 'a' is at KEY_Q position, on QWERTY it's KEY_A, etc.

// validateTextRunes rejects unsupported characters without producing a
// partial prefix of input on the virtual keyboard.
func (b *UinputBackend) validateTextRunes(s string) error {
	for _, ch := range s {
		if _, ok := b.charToRune[ch]; !ok {
			return fmt.Errorf("input/uinput: unsupported character %q (not found in kernel keymap)", string(ch))
		}
	}
	return nil
}

func (b *UinputBackend) preflightLiteral(ctx context.Context, s string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.kb == nil {
		return unsupportedError("input/uinput", "keyboard device unavailable")
	}
	if err := b.validateTextRunes(s); err != nil {
		return err
	}
	// TypeLiteral bypasses the parsed-command preflight. Validate the
	// entire literal sequence before injecting any text into the desktop.
	for _, ch := range s {
		if kc := b.charToRune[ch]; b.keyHeld(kc.keycode) {
			return fmt.Errorf("input/uinput: text keycode %d is already held", kc.keycode)
		}
	}
	return ctx.Err()
}

//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (b *UinputBackend) typeText(ctx context.Context, s string) error {
	ctx = contextutil.Default(ctx)
	if err := b.preflightLiteral(ctx, s); err != nil {
		return err
	}
	for _, ch := range s {
		if err := ctx.Err(); err != nil {
			return err
		}
		kc, ok := b.charToRune[ch]
		if !ok {
			return fmt.Errorf("input/uinput: unsupported character %q (not found in kernel keymap)", string(ch))
		}
		if err := b.waitNextKey(ctx); err != nil {
			return err
		}
		// A shift the caller is already holding stays held: it is not pressed
		// again here and must not be released afterwards.
		pressedShift := kc.shift && !b.modifierHeld(uinput.KeyLeftshift)
		if pressedShift {
			if err := b.kb.KeyDown(uinput.KeyLeftshift); err != nil {
				return b.releaseShift(err)
			}
			if err := ctx.Err(); err != nil {
				return b.releaseShift(err)
			}
		}
		if err := b.tapKey(kc.keycode); err != nil {
			if pressedShift {
				return b.releaseShift(err)
			}
			return err
		}
		if pressedShift {
			if err := b.kb.KeyUp(uinput.KeyLeftshift); err != nil {
				return err
			}
		}
		b.markKeyDispatched()
	}
	return nil
}

// ValidatePointerTarget checks whether an absolute point is addressable by the
// current virtual touchpad, without moving the pointer or pressing a button.
func (b *UinputBackend) ValidatePointerTarget(ctx context.Context, x, y int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if b == nil {
		return unsupportedError("input/uinput", "pointer backend unavailable")
	}
	if b.operations.Closed() {
		return errUinputBackendClosed
	}
	if x < -1<<31 || x > 1<<31-1 || y < -1<<31 || y > 1<<31-1 {
		return fmt.Errorf("input/uinput: coordinates (%d,%d) exceed int32 range", x, y)
	}
	if b.logicalWidth < 2 || b.logicalHeight < 2 {
		// Synthetic direct backends cannot assert real screen bounds.
		return unsupportedError("input/uinput", "pointer coordinate bounds unavailable")
	}
	if x < 0 || y < 0 || x >= int(b.logicalWidth) || y >= int(b.logicalHeight) {
		return fmt.Errorf("input/uinput: coordinates (%d,%d) outside logical desktop bounds %dx%d", x, y, b.logicalWidth, b.logicalHeight)
	}
	return nil
}

// MouseMove moves the pointer to absolute coordinates x and y.
func (b *UinputBackend) MouseMove(ctx context.Context, x, y int) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.mouseMove(ctx, x, y)
	})
}

func (b *UinputBackend) mouseMove(ctx context.Context, x, y int) error {
	if err := b.validateMouseMove(ctx, x, y); err != nil {
		return err
	}
	return b.touchpad.MoveTo(int32(x), int32(y))
}

func (b *UinputBackend) validateMouseMove(ctx context.Context, x, y int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.touchpad == nil {
		return unsupportedError("input/uinput", "touchpad device unavailable")
	}
	if b.logicalWidth >= 2 && b.logicalHeight >= 2 {
		if err := b.ValidatePointerTarget(ctx, x, y); err != nil {
			return err
		}
	} else if x < -1<<31 || x > 1<<31-1 || y < -1<<31 || y > 1<<31-1 {
		return fmt.Errorf("input/uinput: coordinates (%d,%d) exceed int32 range", x, y)
	}
	return nil
}

// MouseClick moves to x and y and clicks button.
func (b *UinputBackend) MouseClick(ctx context.Context, x, y, button int) error {
	// Cancellation takes precedence over payload validation.
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := validateMouseButton("input/uinput", button); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		// A middle click needs the lazily-created mouse device, unlike
		// the primary and secondary buttons on the touchpad. Acquire it
		// before moving to avoid a partial click if acquisition fails.
		if button == 2 {
			if err := b.validateMouseMove(ctx, x, y); err != nil {
				return err
			}
			if err := b.withMouse(func(uinput.Mouse) error { return nil }); err != nil {
				return err
			}
		}
		if err := b.mouseMove(ctx, x, y); err != nil {
			return err
		}
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		if err := b.dispatchButtonPress(button); err != nil {
			// Device writes can fail after the press reached the kernel.
			// Best-effort release prevents an uncertain partial press from
			// leaving the physical button held. Retain both failures.
			return errors.Join(err, b.mouseUp(context.WithoutCancel(ctx), button))
		}
		var clickErr error
		if err := sleepContext(ctx, mouseClickHoldDuration); err != nil {
			clickErr = err
		}
		if err := b.mouseUp(context.WithoutCancel(ctx), button); err != nil {
			clickErr = errors.Join(clickErr, err)
		}
		if clickErr != nil {
			return clickErr
		}
		return contextOutcome(ctx)
	})
}

// MouseDown presses button.
func (b *UinputBackend) MouseDown(ctx context.Context, button int) error {
	// Cancellation takes precedence over payload validation.
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := validateMouseButton("input/uinput", button); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.mouseDown(ctx, button)
	})
}

func (b *UinputBackend) mouseDown(ctx context.Context, button int) error {
	if err := validateMouseButton("input/uinput", button); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.dispatchButtonPress(button)
}

func (b *UinputBackend) dispatchButtonPress(button int) error {
	if button != 2 && b.touchpad == nil {
		return unsupportedError("input/uinput", "touchpad device unavailable")
	}
	switch button {
	case 1:
		return b.touchpad.LeftPress()
	case 2:
		return b.withMouse(func(mouse uinput.Mouse) error {
			return mouse.MiddlePress()
		})
	case 3:
		return b.touchpad.RightPress()
	default:
		return validateMouseButton("input/uinput", button)
	}
}

// MouseUp releases button.
func (b *UinputBackend) MouseUp(ctx context.Context, button int) error {
	// Cancellation takes precedence over payload validation.
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := validateMouseButton("input/uinput", button); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.mouseUp(ctx, button)
	})
}

func (b *UinputBackend) mouseUp(ctx context.Context, button int) error {
	if err := validateMouseButton("input/uinput", button); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if button != 2 && b.touchpad == nil {
		return unsupportedError("input/uinput", "touchpad device unavailable")
	}
	switch button {
	case 1:
		return b.touchpad.LeftRelease()
	case 2:
		return b.withMouse(func(mouse uinput.Mouse) error {
			return mouse.MiddleRelease()
		})
	case 3:
		return b.touchpad.RightRelease()
	default:
		return validateMouseButton("input/uinput", button)
	}
}

func (b *UinputBackend) ensureMouseLocked() error {
	if b.closedForMouse() {
		return errUinputBackendClosed
	}
	if b.mouse != nil {
		return nil
	}
	m, err := createUinputMouse("/dev/uinput", []byte("perfuncted-mouse"))
	if err != nil {
		createErr := fmt.Errorf("input/uinput: create mouse for scroll: %w", err)
		// A factory may return an acquired device together with an error.
		// Roll it back even though it was never published to this backend.
		if !util.IsNil(m) {
			if closeErr := m.Close(); closeErr != nil {
				createErr = errors.Join(createErr, fmt.Errorf("input/uinput: close partially created mouse: %w", closeErr))
			}
		}
		return createErr
	}
	if util.IsNil(m) {
		return errors.New("input/uinput: create mouse for scroll: factory returned nil device")
	}
	if b.closedForMouse() {
		if closeErr := m.Close(); closeErr != nil {
			return errors.Join(
				errUinputBackendClosed,
				fmt.Errorf("input/uinput: close mouse after backend close: %w", closeErr),
			)
		}
		return errUinputBackendClosed
	}
	b.mouse = m
	return nil
}

func (b *UinputBackend) closedForMouse() bool {
	return b.operations.Closed()
}

func (b *UinputBackend) withMouse(fn func(uinput.Mouse) error) error {
	b.mouseMu.Lock()
	defer b.mouseMu.Unlock()
	if err := b.ensureMouseLocked(); err != nil {
		return err
	}
	return fn(b.mouse)
}

// ScrollUp scrolls upward by clicks.
func (b *UinputBackend) ScrollUp(ctx context.Context, clicks int) error {
	return b.scrollDirection(ctx, false, -1, clicks)
}

// ScrollDown scrolls downward by clicks.
func (b *UinputBackend) ScrollDown(ctx context.Context, clicks int) error {
	return b.scrollDirection(ctx, false, 1, clicks)
}

// ScrollLeft scrolls left by clicks.
func (b *UinputBackend) ScrollLeft(ctx context.Context, clicks int) error {
	return b.scrollDirection(ctx, true, -1, clicks)
}

// ScrollRight scrolls right by clicks.
func (b *UinputBackend) ScrollRight(ctx context.Context, clicks int) error {
	return b.scrollDirection(ctx, true, 1, clicks)
}

func (b *UinputBackend) scrollDirection(ctx context.Context, horizontal bool, direction, clicks int) error {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if err := validateScrollClicks(clicks); err != nil {
		return err
	}
	if clicks == 0 {
		// Check lifecycle and cancellation without warming a device or
		// recording dispatch for a no-op.
		opCtx, finish, err := b.beginOperation(ctx)
		if err != nil {
			return err
		}
		defer finish()
		return contextOutcome(opCtx)
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.scroll(ctx, horizontal, direction*clicks, clicks)
	})
}

func (b *UinputBackend) scroll(ctx context.Context, horizontal bool, delta, clicks int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateScrollClicks(clicks); err != nil {
		return err
	}
	if clicks == 0 {
		return ctx.Err()
	}
	return b.withMouse(func(mouse uinput.Mouse) error {
		return mouse.Wheel(horizontal, int32(delta))
	})
}

// PointerLocation returns the pointer coordinates when available.
func (b *UinputBackend) PointerLocation(ctx context.Context) (int, int, error) {
	err := b.withOperation(ctx, func(context.Context) error {
		return unsupportedError("input/uinput", "pointer location")
	})
	return 0, 0, err
}

// Close marks the backend closed, waits for admitted operations to finish, and
// releases each uinput device exactly once.
func (b *UinputBackend) Close() error {
	if b == nil {
		return nil
	}
	return b.operations.Close(func() error {
		// Drain the final submitted events before destroying the devices.
		if !b.lastDispatch.IsZero() {
			if remaining := time.Until(b.lastDispatch.Add(uinputDrain)); remaining > 0 {
				time.Sleep(remaining)
			}
		}
		var errs []error
		if b.kb != nil {
			if err := b.kb.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if b.touchpad != nil {
			if err := b.touchpad.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		b.mouseMu.Lock()
		m := b.mouse
		b.mouse = nil
		b.mouseMu.Unlock()
		if m != nil {
			if err := m.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	})
}

// ── Kernel keymap query (layout-independent rune → keycode mapping) ───────────

// kbEntry matches struct kbentry from <linux/kd.h>.
type kbEntry struct {
	table uint8
	index uint8
	value uint16
}

const (
	kdgkbent  = 0x4B46 // KDGKBENT ioctl
	kNormal   = 0x00   // K_NORMTAB
	kShift    = 0x01   // K_SHIFTTAB
	kAltGr    = 0x02   // K_ALTTAB
	kAltShift = 0x03   // K_ALTSHIFTTAB
)

// Kernel keysym types (from <linux/keyboard.h>).
const (
	ktLatin  = 0  // KT_LATIN  — plain ASCII/Latin character
	ktLetter = 11 // KT_LETTER — letter affected by CapsLock
)

// kernelRune extracts a Unicode rune from a kernel keysym value if it
// represents a typeable Latin/letter character, and reports whether the
// extraction succeeded.
func kernelRune(sym uint16) (rune, bool) {
	typ := sym >> 8
	switch typ {
	case ktLatin, ktLetter:
		return rune(sym & 0xFF), true
	}
	return 0, false
}

// buildKernelRuneMap reads the kernel keymap via KDGKBENT ioctl on a virtual
// console device and builds a reverse map from rune → (evdev keycode,
// needsShift). This makes typeText layout-independent: on AZERTY, 'a' maps
// to the KEY_Q evdev code; on QWERTY, 'a' maps to KEY_A.
//
// If no console device is accessible, falls back to the static US QWERTY map.
func buildKernelRuneMap() (map[rune]kernelChar, error) {
	// Try virtual console devices.  We need one the user has read access to.
	// /dev/ttyN for an active VC is typically readable by the user on that VC.
	paths := []string{}
	// Add /dev/tty0 first (current VC), then scan for accessible ttyN.
	paths = append(paths, "/dev/tty0")
	for i := 1; i <= 63; i++ {
		paths = append(paths, fmt.Sprintf("/dev/tty%d", i))
	}

	var f *os.File
	for _, p := range paths {
		if fh, err := os.OpenFile(p, os.O_RDONLY, 0); err == nil {
			// Verify the ioctl actually works on this device.
			ent := kbEntry{table: kNormal, index: 16} // KEY_Q
			_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fh.Fd(), kdgkbent, uintptr(unsafe.Pointer(&ent)))
			if errno == 0 {
				f = fh
				break
			}
			fh.Close()
		}
	}
	if f == nil {
		return nil, fmt.Errorf("no accessible virtual console for KDGKBENT")
	}
	defer f.Close()

	m := make(map[rune]kernelChar)

	// Scan keycodes 0–127 at the normal (unshifted) and shift tables.
	for kc := 0; kc < 128; kc++ {
		for _, table := range []uint8{kNormal, kShift} {
			ent := kbEntry{table: table, index: uint8(kc)}
			_, _, errno := syscall.Syscall(
				syscall.SYS_IOCTL,
				f.Fd(),
				kdgkbent,
				uintptr(unsafe.Pointer(&ent)),
			)
			if errno != 0 {
				continue
			}
			r, ok := kernelRune(ent.value)
			if !ok || r == 0 {
				continue
			}
			// Prefer unshifted entry (first seen wins since we scan kNormal first).
			if _, exists := m[r]; !exists {
				m[r] = kernelChar{
					keycode: kc,
					shift:   table == kShift,
				}
			}
		}
	}

	if len(m) == 0 {
		return nil, fmt.Errorf("KDGKBENT returned no typeable entries")
	}

	return m, nil
}

// qwertyRuneTable is the static US QWERTY rune → keycode fallback used when
// the kernel keymap cannot be queried. The table is built once and shared: it is
// read-only, so callers must not modify it.
var qwertyRuneTable = sync.OnceValue(func() map[rune]kernelChar {
	return map[rune]kernelChar{
		' ':  {uinput.KeySpace, false},
		'\t': {uinput.KeyTab, false},
		'\n': {uinput.KeyEnter, false},
		'0':  {uinput.Key0, false}, '1': {uinput.Key1, false}, '2': {uinput.Key2, false},
		'3': {uinput.Key3, false}, '4': {uinput.Key4, false}, '5': {uinput.Key5, false},
		'6': {uinput.Key6, false}, '7': {uinput.Key7, false}, '8': {uinput.Key8, false},
		'9': {uinput.Key9, false},
		'!': {uinput.Key1, true}, '@': {uinput.Key2, true}, '#': {uinput.Key3, true},
		'$': {uinput.Key4, true}, '%': {uinput.Key5, true}, '^': {uinput.Key6, true},
		'&': {uinput.Key7, true}, '*': {uinput.Key8, true}, '(': {uinput.Key9, true},
		')': {uinput.Key0, true},
		'a': {uinput.KeyA, false}, 'b': {uinput.KeyB, false}, 'c': {uinput.KeyC, false},
		'd': {uinput.KeyD, false}, 'e': {uinput.KeyE, false}, 'f': {uinput.KeyF, false},
		'g': {uinput.KeyG, false}, 'h': {uinput.KeyH, false}, 'i': {uinput.KeyI, false},
		'j': {uinput.KeyJ, false}, 'k': {uinput.KeyK, false}, 'l': {uinput.KeyL, false},
		'm': {uinput.KeyM, false}, 'n': {uinput.KeyN, false}, 'o': {uinput.KeyO, false},
		'p': {uinput.KeyP, false}, 'q': {uinput.KeyQ, false}, 'r': {uinput.KeyR, false},
		's': {uinput.KeyS, false}, 't': {uinput.KeyT, false}, 'u': {uinput.KeyU, false},
		'v': {uinput.KeyV, false}, 'w': {uinput.KeyW, false}, 'x': {uinput.KeyX, false},
		'y': {uinput.KeyY, false}, 'z': {uinput.KeyZ, false},
		'A': {uinput.KeyA, true}, 'B': {uinput.KeyB, true}, 'C': {uinput.KeyC, true},
		'D': {uinput.KeyD, true}, 'E': {uinput.KeyE, true}, 'F': {uinput.KeyF, true},
		'G': {uinput.KeyG, true}, 'H': {uinput.KeyH, true}, 'I': {uinput.KeyI, true},
		'J': {uinput.KeyJ, true}, 'K': {uinput.KeyK, true}, 'L': {uinput.KeyL, true},
		'M': {uinput.KeyM, true}, 'N': {uinput.KeyN, true}, 'O': {uinput.KeyO, true},
		'P': {uinput.KeyP, true}, 'Q': {uinput.KeyQ, true}, 'R': {uinput.KeyR, true},
		'S': {uinput.KeyS, true}, 'T': {uinput.KeyT, true}, 'U': {uinput.KeyU, true},
		'V': {uinput.KeyV, true}, 'W': {uinput.KeyW, true}, 'X': {uinput.KeyX, true},
		'Y': {uinput.KeyY, true}, 'Z': {uinput.KeyZ, true},
		'-': {uinput.KeyMinus, false}, '=': {uinput.KeyEqual, false},
		'[': {uinput.KeyLeftbrace, false}, ']': {uinput.KeyRightbrace, false},
		'\\': {uinput.KeyBackslash, false}, ';': {uinput.KeySemicolon, false},
		'\'': {uinput.KeyApostrophe, false}, '`': {uinput.KeyGrave, false},
		',': {uinput.KeyComma, false}, '.': {uinput.KeyDot, false},
		'/': {uinput.KeySlash, false},
		'_': {uinput.KeyMinus, true}, '+': {uinput.KeyEqual, true},
		'{': {uinput.KeyLeftbrace, true}, '}': {uinput.KeyRightbrace, true},
		'|': {uinput.KeyBackslash, true}, ':': {uinput.KeySemicolon, true},
		'"': {uinput.KeyApostrophe, true}, '~': {uinput.KeyGrave, true},
		'<': {uinput.KeyComma, true}, '>': {uinput.KeyDot, true}, '?': {uinput.KeySlash, true},
	}
})

// qwertyRuneMap returns the shared static US QWERTY rune → keycode table. The
// returned map must not be modified.
func qwertyRuneMap() map[rune]kernelChar {
	return qwertyRuneTable()
}

// These are used only under the operation gate. Pace the next action, never
// delay the completed final key or replay an uncertain dispatch.
func (b *UinputBackend) waitNextKey(ctx context.Context) error {
	return sleepContext(ctx, time.Until(b.nextKeyAt))
}
func (b *UinputBackend) markKeyDispatched() {
	if b.keyInterval > 0 {
		b.nextKeyAt = time.Now().Add(b.keyInterval)
	}
}
