//go:build linux
// +build linux

package input

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/keymap"
	oplife "github.com/nskaggs/perfuncted/v2/internal/operation"
)

var _ Inputter = (*GnomeNativeBackend)(nil)

var errGnomeNativeBackendClosed = errors.New("input/gnome-native: backend is closed")

// gnomeBridge is the GNOME Shell bridge surface this backend uses. Isolating it
// from *gnomebridge.Client lets the key and text paths be exercised without a
// session bus.
type gnomeBridge interface {
	Key(ctx context.Context, keyval uint32, pressed bool) error
	Text(ctx context.Context, text string) error
	PointerMove(ctx context.Context, x, y int32) error
	PointerButton(ctx context.Context, button uint32, pressed bool) error
	PointerLocation(ctx context.Context) (int, int, error)
	Scroll(ctx context.Context, axis string, amount float64) error
	Close() error
}

// GnomeNativeBackend resolves the public input syntax in Go and sends only
// primitive key/pointer notifications through the GNOME bridge.
type GnomeNativeBackend struct {
	bridge        gnomeBridge
	waylandSocket string
	layoutCache   *gnomeLayoutCache
	// Keep the exported backend comparable as in v2.0.0, while retaining
	// a zero-value-ready, per-backend operation lifecycle.
	operationsOnce sync.Once
	operations     *oplife.Tracker
	// held records which modifiers the caller is holding through KeyDown. A
	// combination presses the modifiers it needs and releases them afterwards,
	// so one the caller already holds must not be released or the caller's
	// gesture ends partway through. It is read and written only inside an
	// operation, which the gate serializes.
	held          modifiers
	explicitHolds *gnomeExplicitKeyHolds
	buttons       uint8
	gateOnce      sync.Once
	gate          chan struct{}
}

type gnomeExplicitKeyHolds struct{ keys map[uint32]string }

func (b *GnomeNativeBackend) heldKeyMap() map[uint32]string {
	if b.explicitHolds != nil {
		return b.explicitHolds.keys
	}
	return nil
}

var gnomeSpecialKeyvals = [...]uint32{
	keymap.KeySpace:     0x20,
	keymap.KeyEnter:     0xff0d,
	keymap.KeyTab:       0xff09,
	keymap.KeyBackspace: 0xff08,
	keymap.KeyEscape:    0xff1b,
	keymap.KeyCtrl:      0xffe3,
	keymap.KeyAlt:       0xffe9,
	keymap.KeyShift:     0xffe1,
	keymap.KeySuper:     0xffeb,
	keymap.KeyUp:        0xff52,
	keymap.KeyDown:      0xff54,
	keymap.KeyLeft:      0xff51,
	keymap.KeyRight:     0xff53,
	keymap.KeyHome:      0xff50,
	keymap.KeyEnd:       0xff57,
	keymap.KeyPageUp:    0xff55,
	keymap.KeyPageDown:  0xff56,
	keymap.KeyInsert:    0xff63,
	keymap.KeyDelete:    0xffff,
}

func gnomeNamedKeyval(k keymap.Key) (uint32, bool) {
	switch {
	case k >= keymap.KeyA && k <= keymap.KeyZ:
		return uint32('a' + int(k-keymap.KeyA)), true
	case k >= keymap.Key0 && k <= keymap.Key9:
		return uint32('0' + int(k-keymap.Key0)), true
	case k >= keymap.KeyF1 && k <= keymap.KeyF12:
		return 0xffbe + uint32(k-keymap.KeyF1), true
	default:
		if k < 0 || int(k) >= len(gnomeSpecialKeyvals) {
			return 0, false
		}
		keyval := gnomeSpecialKeyvals[k]
		return keyval, keyval != 0
	}
}

// NewGnomeNativeBackendForRuntime connects to GNOME's bundled virtual-input
// adapter.
func NewGnomeNativeBackendForRuntime(rt env.Runtime) (*GnomeNativeBackend, error) {
	return NewGnomeNativeBackendForRuntimeContext(context.Background(), rt)
}

// NewGnomeNativeBackendForRuntimeContext connects to GNOME's bundled
// virtual-input adapter while honoring ctx during capability negotiation.
func NewGnomeNativeBackendForRuntimeContext(ctx context.Context, rt env.Runtime) (*GnomeNativeBackend, error) {
	ctx = contextutil.Default(ctx)
	bridge, err := gnomebridge.ConnectForCapability(ctx, rt, gnomebridge.CapabilityInput)
	if err != nil {
		return nil, fmt.Errorf("input/gnome-native: %w", err)
	}
	return &GnomeNativeBackend{bridge: bridge, waylandSocket: rt.SocketPath()}, nil
}

func (b *GnomeNativeBackend) operationTracker() *oplife.Tracker {
	b.operationsOnce.Do(func() { b.operations = &oplife.Tracker{} })
	return b.operations
}

func (b *GnomeNativeBackend) operation(ctx context.Context, fn func(context.Context) error) error {
	ctx = contextutil.Default(ctx)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if b == nil || b.bridge == nil {
		return fmt.Errorf("input/gnome-native: backend is not initialised")
	}
	opCtx, finish, err := b.operationTracker().Begin(ctx, errGnomeNativeBackendClosed)
	if err != nil {
		return err
	}
	defer finish()
	b.gateOnce.Do(func() { b.gate = make(chan struct{}, 1) })
	select {
	case <-opCtx.Done():
		return contextutil.ErrorWithCause(opCtx)
	case b.gate <- struct{}{}:
	}
	defer func() { <-b.gate }()
	if ctxErr := contextutil.ErrorWithCause(opCtx); ctxErr != nil {
		return ctxErr
	}

	// GNOME may complete a D-Bus call after the caller has canceled. Preserve
	// both cancellation and the provider's result.
	err = fn(opCtx)
	return errors.Join(err, contextutil.ErrorWithCause(opCtx))
}

func gnomeKeyval(key string) (uint32, error) {
	if _, physical, err := evdevKey(key); physical {
		if err != nil {
			return 0, err
		}
		return 0, unsupportedError("gnome-native", "physical keycodes through the GNOME keysym bridge")
	}
	if !utf8.ValidString(key) {
		return 0, fmt.Errorf("input/gnome-native: key must be valid UTF-8")
	}
	if k, ok := keymap.FromString(key); ok {
		if keyval, ok := gnomeNamedKeyval(k); ok {
			return keyval, nil
		}
	}
	if len([]rune(key)) == 1 {
		runeValue := []rune(key)[0]
		if runeValue >= 0x20 && runeValue <= 0x10ffff {
			if runeValue < 0x100 {
				return uint32(runeValue), nil
			}
			return uint32(runeValue) | 0x01000000, nil
		}
	}
	return 0, fmt.Errorf("input/gnome-native: unknown key %q", key)
}

// KeyDown presses a named key through GNOME Shell.
func (b *GnomeNativeBackend) KeyDown(ctx context.Context, key string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	keyval, err := gnomeKeyval(key)
	if err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return b.operation(ctx, func(ctx context.Context) error {
		_, alreadyHeld := b.heldKeyMap()[keyval]
		if err := b.recordKeyDown(ctx, keyval, key); err != nil {
			return err
		}
		if err := b.bridge.Key(ctx, keyval, true); err != nil {
			if !alreadyHeld && errors.Is(err, contextutil.ErrInputNotDispatched) {
				delete(b.heldKeyMap(), keyval)
			}
			return err
		}
		updateHeldModifier(&b.held, key, true)
		return nil
	})
}

func (b *GnomeNativeBackend) recordKeyDown(ctx context.Context, keyval uint32, key string) error {
	const maxHeldKeys = 64
	if contextutil.PersistentInput(ctx) {
		if _, held := b.heldKeyMap()[keyval]; held {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/gnome-native: key %q is already held", key))
		}
		if len(b.heldKeyMap()) >= maxHeldKeys {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/gnome-native: input session cannot hold more than %d keys", maxHeldKeys))
		}
	}
	// The bridge can deliver the key before returning an error.
	b.rememberKeyHold(keyval, key)
	return nil
}

func (b *GnomeNativeBackend) rememberKeyHold(keyval uint32, key string) {
	if b.explicitHolds == nil {
		b.explicitHolds = &gnomeExplicitKeyHolds{keys: make(map[uint32]string)}
	}
	b.explicitHolds.keys[keyval] = key
}

// KeyUp releases a named key through GNOME Shell.
func (b *GnomeNativeBackend) KeyUp(ctx context.Context, key string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	keyval, err := gnomeKeyval(key)
	if err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return b.operation(ctx, func(ctx context.Context) error {
		if _, held := b.heldKeyMap()[keyval]; !held && contextutil.PersistentInput(ctx) {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/gnome-native: key %q is not held by this input session", key))
		}
		if err := b.bridge.Key(ctx, keyval, false); err != nil {
			return err
		}
		delete(b.heldKeyMap(), keyval)
		updateHeldModifier(&b.held, key, false)
		return nil
	})
}

// Type sends key syntax through GNOME Shell virtual input.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (b *GnomeNativeBackend) Type(ctx context.Context, text string) error {
	return b.operation(ctx, func(ctx context.Context) (err error) {
		if !utf8.ValidString(text) {
			return fmt.Errorf("input/gnome-native: input must be valid UTF-8")
		}
		actions, err := parseKeySendContext(ctx, text)
		if err != nil {
			return err
		}
		plan, err := b.planKeySequence(ctx, actions)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		// A layout dispatch checks the guard immediately before its own RPC.
		if plan.strokes[0] == nil {
			if checkErr := contextutil.CheckKeyboardDispatch(ctx); checkErr != nil {
				return checkErr
			}
		}
		// pressedByCall tracks only the modifiers this call brought down, so an
		// error releases those and never a modifier the caller already held.
		pressedByCall := modifiers{}
		dispatched := false
		defer func() {
			if err != nil && pressedByCall.any() {
				err = errors.Join(err, b.releaseModifierKeys(ctx, gnomeModifierKeyvals(pressedByCall)))
				// The keys are up again, so the bookkeeping has to say so. Leaving a
				// modifier recorded as held made the next call skip pressing it
				// because it believed the key was already down.
				clearHeldModifiers(&b.held, pressedByCall)
				pressedByCall = modifiers{}
			}
			if dispatched && errors.Is(err, contextutil.ErrInputNotDispatched) {
				err = errors.Join(contextutil.ErrInputEffectsPossible, err)
			}
		}()
		for index, action := range actions {
			if contextErr := ctx.Err(); contextErr != nil {
				return contextErr
			}
			strokes := plan.strokes[index]
			if strokes != nil {
				if actionErr := plan.bridge.TypeLayoutText(ctx, plan.keymap.layout, strokes); actionErr != nil {
					return actionErr
				}
			} else if actionErr := b.typeAction(ctx, action, &b.held, &pressedByCall); actionErr != nil {
				return actionErr
			}
			dispatched = true
		}
		return nil
	})
}

//nolint:gocyclo // Explicit hold, modifier ownership and key validation precede all dispatch.
func (b *GnomeNativeBackend) planKeySequence(ctx context.Context, actions []keySend) (gnomeKeySequence, error) {
	plan := gnomeKeySequence{bridge: b.nativeLayoutBridge()}
	futureHeld := b.held
	heldKeys := maps.Clone(b.heldKeyMap())
	// A caller's existing holds prevent taking an unmodified layout snapshot.
	startsHeld := futureHeld.any() || len(heldKeys) > 0
	guarded := contextutil.KeyboardDispatchGuard(ctx) != nil
	for index, action := range actions {
		layoutAvailable := plan.bridge != nil && !startsHeld && !futureHeld.any() && len(heldKeys) == 0
		if action.text != "" {
			if !layoutAvailable || gnomeDirectText(action.text) {
				if err := validateGnomeDirectText(action.text); err != nil {
					return plan, err
				}
				continue
			}
			if _, err := b.layoutTextBridge(action.text); err != nil {
				return plan, err
			}
			if err := plan.addLayoutText(ctx, b, index, action.text); err != nil {
				return plan, err
			}
			continue
		}
		if text := action.unicodeTapText(); layoutAvailable && text != "" {
			if err := plan.addLayoutText(ctx, b, index, text); err != nil {
				return plan, err
			}
			continue
		}
		keyval, err := gnomeKeyval(action.key)
		if err != nil {
			return plan, err
		}
		heldModifier := modifierIsHeld(futureHeld, action.key)
		if action.up && len(gnomeModifierBits(action.key)) != 0 && !heldModifier {
			return plan, fmt.Errorf("input/gnome-native: modifier %q is not held", action.key)
		}
		if !action.up && !action.down {
			if guarded && heldKeys[keyval] != "" {
				return plan, fmt.Errorf("input/gnome-native: cannot tap held key %q", action.key)
			}
			if heldModifier {
				return plan, fmt.Errorf("input/gnome-native: cannot tap held modifier %q", action.key)
			}
		}
		if action.up {
			delete(heldKeys, keyval)
		}
		if action.down && len(gnomeModifierBits(action.key)) == 0 {
			if heldKeys == nil {
				heldKeys = make(map[uint32]string)
			}
			heldKeys[keyval] = action.key
		}
		if action.up || action.down {
			updateHeldModifier(&futureHeld, action.key, action.down)
		}
	}
	return plan, nil
}

// TypeLiteral sends direct keyboard input, without interpreting key syntax or
// modifying the clipboard. Unsupported text is rejected before dispatch.
func (b *GnomeNativeBackend) TypeLiteral(ctx context.Context, text string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	direct := gnomeDirectText(text)
	var layoutBridge *gnomebridge.Client
	if !direct {
		var err error
		if layoutBridge, err = b.layoutTextBridge(text); err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
	}
	return b.operation(ctx, func(ctx context.Context) error {
		if !direct {
			plan, err := b.prepareLayoutText(ctx, layoutBridge, text)
			if err != nil {
				return contextutil.InputNotDispatched(ctx, err)
			}
			return layoutBridge.TypeLayoutText(ctx, plan.layout, plan.strokes)
		}
		if contextutil.PersistentInput(ctx) || contextutil.KeyboardDispatchGuard(ctx) != nil {
			if err := b.validateLiteralHolds(ctx); err != nil {
				return err
			}
		}
		if err := contextutil.CheckKeyboardDispatch(ctx); err != nil {
			return err
		}
		return b.directText(ctx, text)
	})
}

// PreflightLiteral checks the bridge's direct-typing repertoire and held keys
// before the first independently guarded unit can dispatch.
func (b *GnomeNativeBackend) PreflightLiteral(ctx context.Context, text string) error {
	if err := contextutil.Default(ctx).Err(); err != nil {
		return err
	}
	direct := gnomeDirectText(text)
	var layoutBridge *gnomebridge.Client
	if !direct {
		var err error
		if layoutBridge, err = b.layoutTextBridge(text); err != nil {
			return err
		}
	}
	return b.operation(ctx, func(ctx context.Context) error {
		if direct {
			return b.validateLiteralHolds(ctx)
		}
		_, err := b.prepareLayoutText(ctx, layoutBridge, text)
		return err
	})
}

func (b *GnomeNativeBackend) validateLiteralHolds(ctx context.Context) error {
	for _, key := range b.heldKeyMap() {
		if len(gnomeModifierBits(key)) == 0 {
			return contextutil.InputNotDispatched(ctx, errors.New("input/gnome-native: literal typing requires releasing held non-modifier keys"))
		}
	}
	return nil
}

func validateGnomeDirectText(text string) error {
	if !utf8.ValidString(text) {
		return fmt.Errorf("input/gnome-native: text must be valid UTF-8")
	}
	if !gnomeDirectText(text) {
		return fmt.Errorf("input/gnome-native: direct typing does not support this text; use explicit paste if appropriate: %w", ErrNotSupported)
	}
	return nil
}

func (b *GnomeNativeBackend) directText(ctx context.Context, text string) error {
	return b.bridge.Text(ctx, text)
}

func gnomeDirectText(text string) bool {
	for i := 0; i < len(text); i++ {
		r := text[i]
		if (r < 0x20 && r != '\n' && r != '\r' && r != '\t' && r != '\b') || r > 0x7e {
			return false
		}
	}
	return true
}

func (m modifiers) any() bool {
	return m.ctrl || m.alt || m.shift || m.super
}

func (b *GnomeNativeBackend) typeAction(
	ctx context.Context,
	action keySend,
	held *modifiers,
	pressedByCall *modifiers,
) error {
	if action.text != "" {
		return b.directText(ctx, action.text)
	}
	keyval, err := gnomeKeyval(action.key)
	if err != nil {
		return err
	}
	// Only the modifiers the caller is not already holding are pressed here, and
	// only those are released afterwards.
	modifierKeys := b.temporaryModifierKeyvals(action.modifiers, *held)
	pressed := make([]uint32, 0, len(modifierKeys))
	for _, modifierKey := range modifierKeys {
		// A failed bridge call can have applied this temporary modifier.
		pressed = append(pressed, modifierKey)
		if keyErr := b.bridge.Key(ctx, modifierKey, true); keyErr != nil {
			return errors.Join(keyErr, b.releaseModifierKeys(ctx, pressed))
		}
	}
	actionErr := b.sendPrimaryKey(ctx, action, keyval, *held)
	err = errors.Join(actionErr, b.releaseModifierKeys(ctx, pressed))
	if err == nil && (action.down || action.up) {
		// A duplicate down for a key the caller already holds acquires nothing, so
		// recording it as this call's would make the error path release a hold it
		// never took. The physical key was already down either way, so the held set
		// is updated unconditionally.
		alreadyHeld := modifierIsHeld(*held, action.key)
		updateHeldModifier(held, action.key, action.down)
		if action.down {
			if !alreadyHeld {
				updateHeldModifier(pressedByCall, action.key, true)
			}
		} else {
			// A key this call brought up is no longer its own to release.
			updateHeldModifier(pressedByCall, action.key, false)
		}
	}
	return err
}

func (b *GnomeNativeBackend) sendPrimaryKey(ctx context.Context, action keySend, keyval uint32, held modifiers) error {
	if action.up {
		if err := b.bridge.Key(ctx, keyval, false); err != nil {
			return err
		}
		delete(b.heldKeyMap(), keyval)
		return nil
	}
	_, explicit := b.heldKeyMap()[keyval]
	owned := !explicit && !modifierIsHeld(held, action.key)
	err := b.bridge.Key(ctx, keyval, true)
	if err == nil && !action.down {
		err = b.bridge.Key(ctx, keyval, false)
	}
	if err == nil && action.down && len(gnomeModifierBits(action.key)) == 0 {
		b.rememberKeyHold(keyval, action.key)
	}
	if err != nil && owned {
		err = errors.Join(err, b.releaseModifierKeys(ctx, []uint32{keyval}))
	}
	return err
}

// modifierIsHeld reports whether the held set already contains the modifier a key
// name resolves to.
func modifierIsHeld(held modifiers, key string) bool {
	for _, bit := range gnomeModifierBits(key) {
		switch bit {
		case modifierShift:
			if held.shift {
				return true
			}
		case modifierCtrl:
			if held.ctrl {
				return true
			}
		case modifierAlt:
			if held.alt {
				return true
			}
		case modifierSuper:
			if held.super {
				return true
			}
		}
	}
	return false
}

// clearHeldModifiers drops the named modifiers from the held set, for the error
// path where the keys have just been released.
func clearHeldModifiers(held *modifiers, released modifiers) {
	if held == nil {
		return
	}
	if released.ctrl {
		held.ctrl = false
	}
	if released.alt {
		held.alt = false
	}
	if released.shift {
		held.shift = false
	}
	if released.super {
		held.super = false
	}
}

// temporaryModifierKeyvals returns the keyvals for the modifiers a combination
// must press, which is the requested set minus the ones already held.
func (b *GnomeNativeBackend) temporaryModifierKeyvals(mod modifiers, held modifiers) []uint32 {
	requested := modifiers{
		shift: mod.shift && !held.shift,
		ctrl:  mod.ctrl && !held.ctrl,
		alt:   mod.alt && !held.alt,
		super: mod.super && !held.super,
	}
	return gnomeModifierKeyvals(requested)
}

// updateHeldModifier records or clears the modifier a key name resolved to.
//
// The identity comes from the resolved keyval rather than the spelling, because
// the keymap accepts several names for the same modifier: "control_l",
// "shift_l", "alt_l", "super_l" and any casing all resolve to the modifier they
// name. Switching on the raw string missed those, so a modifier held by the
// caller under one spelling was invisible and a later combination released it.
func updateHeldModifier(held *modifiers, key string, down bool) {
	if held == nil {
		return
	}
	for _, bit := range gnomeModifierBits(key) {
		switch bit {
		case modifierCtrl:
			held.ctrl = down
		case modifierAlt:
			held.alt = down
		case modifierShift:
			held.shift = down
		case modifierSuper:
			held.super = down
		}
	}
}

// The modifier identities a key name can resolve to.
const (
	modifierShift = 1 << iota
	modifierCtrl
	modifierAlt
	modifierSuper
)

// gnomeModifierBits reports which modifier a key name resolves to, or none when it
// is not one of the modifiers this backend holds.
func gnomeModifierBits(key string) []uint {
	var bits []uint
	resolved, ok := keymap.FromString(key)
	if !ok {
		return nil
	}
	// FromString canonicalizes every accepted spelling, including the _l forms and
	// any casing, to one key per physical modifier.
	switch resolved {
	case keymap.KeyShift:
		bits = append(bits, modifierShift)
	case keymap.KeyCtrl:
		bits = append(bits, modifierCtrl)
	case keymap.KeyAlt:
		bits = append(bits, modifierAlt)
	case keymap.KeySuper:
		bits = append(bits, modifierSuper)
	}
	return bits
}

func gnomeModifierKeyvals(mod modifiers) []uint32 {
	keys := make([]uint32, 0, 4)
	if mod.shift {
		keys = append(keys, gnomeSpecialKeyvals[keymap.KeyShift])
	}
	if mod.ctrl {
		keys = append(keys, gnomeSpecialKeyvals[keymap.KeyCtrl])
	}
	if mod.alt {
		keys = append(keys, gnomeSpecialKeyvals[keymap.KeyAlt])
	}
	if mod.super {
		keys = append(keys, gnomeSpecialKeyvals[keymap.KeySuper])
	}
	return keys
}

func (b *GnomeNativeBackend) releaseModifierKeys(ctx context.Context, keys []uint32) error {
	if len(keys) == 0 {
		return nil
	}
	// Modifier release is best-effort cleanup after the primary operation.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	var cleanupErr error
	for i := len(keys) - 1; i >= 0; i-- {
		if err := b.bridge.Key(cleanupCtx, keys[i], false); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

// ValidatePointerTarget checks the GNOME pointer protocol's coordinate range
// without sending an input request to the bridge.
func (b *GnomeNativeBackend) ValidatePointerTarget(ctx context.Context, x, y int) error {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if b == nil || b.bridge == nil {
		return unsupportedError("input/gnome-native", "pointer backend unavailable")
	}
	if b.operationTracker().Closed() {
		return errGnomeNativeBackendClosed
	}
	return validateGnomeCoordinates(x, y)
}

// MouseMove moves the pointer to absolute global logical screen coordinates.
func (b *GnomeNativeBackend) MouseMove(ctx context.Context, x, y int) error {
	return b.operation(ctx, func(ctx context.Context) error {
		if err := validateGnomeCoordinates(x, y); err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		return b.bridge.PointerMove(ctx, int32(x), int32(y))
	})
}

// PointerCoordinateSpace reports GNOME's global logical screen coordinates.
// Mutter's virtual-input bridge uses the same logical space as GNOME window
// geometry and screenshot requests; browser devicePixelRatio is not involved.
func (b *GnomeNativeBackend) PointerCoordinateSpace(ctx context.Context) (CoordinateSpaceInfo, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return CoordinateSpaceInfo{}, err
	}
	if b == nil || b.bridge == nil {
		return CoordinateSpaceInfo{}, unsupportedError("input/gnome-native", "pointer coordinate space")
	}
	if b.operationTracker().Closed() {
		return CoordinateSpaceInfo{}, errGnomeNativeBackendClosed
	}
	return CoordinateSpaceInfo{Kind: CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1}, nil
}

func validateGnomeCoordinates(x, y int) error {
	if x < -1<<31 || x > 1<<31-1 || y < -1<<31 || y > 1<<31-1 {
		return fmt.Errorf("input/gnome-native: coordinates (%d,%d) exceed int32 range", x, y)
	}
	return nil
}

func gnomeButton(button int) (uint32, error) {
	if err := validateMouseButton("input/gnome-native", button); err != nil {
		return 0, err
	}
	switch button {
	case 1:
		return 1, nil
	case 2:
		return 2, nil
	default:
		return 3, nil
	}
}

// MouseDown presses a mouse button.
func (b *GnomeNativeBackend) MouseDown(ctx context.Context, button int) error {
	return b.mouseDown(ctx, 0, 0, button, false)
}

// MouseDownAt validates ownership before moving or pressing.
func (b *GnomeNativeBackend) MouseDownAt(ctx context.Context, x, y, button int) error {
	return b.mouseDown(ctx, x, y, button, true)
}

func (b *GnomeNativeBackend) mouseDown(ctx context.Context, x, y, button int, move bool) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	buttonCode, err := gnomeButton(button)
	if err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return b.operation(ctx, func(ctx context.Context) error {
		persistent := contextutil.PersistentInput(ctx)
		if persistent {
			if b.buttons&(1<<buttonCode) != 0 {
				return contextutil.InputNotDispatched(ctx, ErrButtonAlreadyHeld)
			}
		}
		if move {
			if err := validateGnomeCoordinates(x, y); err != nil {
				return contextutil.InputNotDispatched(ctx, err)
			}
			if err := b.bridge.PointerMove(ctx, int32(x), int32(y)); err != nil {
				return err
			}
		}
		err := b.bridge.PointerButton(ctx, buttonCode, true)
		if persistent && !errors.Is(err, contextutil.ErrInputNotDispatched) {
			b.buttons |= 1 << buttonCode
		}
		if move && err != nil {
			if errors.Is(err, contextutil.ErrInputNotDispatched) {
				return errors.Join(contextutil.ErrInputEffectsPossible, err)
			}
			cleanupErr := releaseMouseButton(ctx, func(cleanupCtx context.Context) error {
				return b.releaseButton(cleanupCtx, buttonCode)
			})
			return errors.Join(contextutil.ErrInputEffectsPossible, err, cleanupErr)
		}
		return err
	})
}

// MouseUp releases a mouse button.
func (b *GnomeNativeBackend) MouseUp(ctx context.Context, button int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	buttonCode, err := gnomeButton(button)
	if err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	return b.operation(ctx, func(ctx context.Context) error {
		if b.buttons&(1<<buttonCode) == 0 && contextutil.PersistentInput(ctx) {
			return contextutil.InputNotDispatched(ctx, errors.New("input/gnome-native: button is not held by this input session"))
		}
		if err := b.bridge.PointerButton(ctx, buttonCode, false); err != nil {
			return err
		}
		if contextutil.PersistentInput(ctx) {
			b.buttons &^= 1 << buttonCode
		}
		return nil
	})
}

// ReleaseHeldInput releases the explicit keys and buttons owned by this bridge
// client without changing its authorization or closing the bridge.
func (b *GnomeNativeBackend) ReleaseHeldInput(ctx context.Context) error {
	return b.operation(ctx, func(ctx context.Context) error {
		var result error
		keys := b.heldKeyMap()
		for keyval, key := range keys {
			if len(gnomeModifierBits(key)) != 0 {
				continue
			}
			if err := b.bridge.Key(ctx, keyval, false); err != nil {
				result = errors.Join(result, err)
			} else {
				delete(keys, keyval)
			}
		}
		for keyval, key := range keys {
			if len(gnomeModifierBits(key)) == 0 {
				continue
			}
			if err := b.bridge.Key(ctx, keyval, false); err != nil {
				result = errors.Join(result, err)
			} else {
				delete(keys, keyval)
				updateHeldModifier(&b.held, key, false)
			}
		}
		for button := uint32(1); button <= 3; button++ {
			if b.buttons&(1<<button) == 0 {
				continue
			}
			if err := b.bridge.PointerButton(ctx, button, false); err != nil {
				result = errors.Join(result, err)
			} else {
				b.buttons &^= 1 << button
			}
		}
		return result
	})
}

// MouseClick moves to a location and clicks a mouse button.
func (b *GnomeNativeBackend) MouseClick(ctx context.Context, x, y, button int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	buttonCode, err := gnomeButton(button)
	if err != nil {
		return err
	}
	return b.operation(ctx, func(ctx context.Context) error {
		if b.buttons&(1<<buttonCode) != 0 && contextutil.PersistentInput(ctx) {
			return contextutil.InputNotDispatched(ctx, ErrButtonAlreadyHeld)
		}
		if err := validateGnomeCoordinates(x, y); err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		if err := b.bridge.PointerMove(ctx, int32(x), int32(y)); err != nil {
			return err
		}
		release := func(cleanupCtx context.Context) error {
			return b.releaseButton(cleanupCtx, buttonCode)
		}
		pressErr := b.bridge.PointerButton(ctx, buttonCode, true)
		if errors.Is(pressErr, contextutil.ErrInputNotDispatched) {
			return errors.Join(contextutil.ErrInputEffectsPossible, pressErr)
		}
		if contextutil.PersistentInput(ctx) {
			b.buttons |= 1 << buttonCode
		}
		if pressErr != nil {
			// The bridge may deliver the press before reporting an error.
			// Release with an independently bounded context even when the
			// failed write also canceled the calling operation.
			return errors.Join(contextutil.ErrInputEffectsPossible, pressErr, releaseMouseButton(ctx, release))
		}
		if err := sleepContext(ctx, mouseClickHoldDuration); err != nil {
			return errors.Join(contextutil.ErrInputEffectsPossible, err, releaseMouseButton(ctx, release))
		}
		if err := releaseMouseButton(ctx, release); err != nil {
			return errors.Join(contextutil.ErrInputEffectsPossible, err)
		}
		return nil
	})
}

func (b *GnomeNativeBackend) releaseButton(ctx context.Context, code uint32) error {
	err := b.bridge.PointerButton(ctx, code, false)
	if err == nil && contextutil.PersistentInput(ctx) {
		b.buttons &^= 1 << code
	}
	return err
}

// releaseMouseButton completes a click cleanup even when the operation context
// is canceled. A pressed button must never be left stuck because the caller's
// deadline expired during the hold or immediately before release.
func releaseMouseButton(ctx context.Context, release func(context.Context) error) error {
	ctx = contextutil.Default(ctx)
	// Clipboard/input cleanup must run after cancellation but remains bounded.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	return errors.Join(ctx.Err(), release(cleanupCtx))
}

func (b *GnomeNativeBackend) scroll(ctx context.Context, axis string, clicks int, sign float64) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return err
	}
	return b.operation(ctx, func(ctx context.Context) error {
		if clicks == 0 {
			return nil
		}
		return b.bridge.Scroll(ctx, axis, sign*float64(clicks))
	})
}

// ScrollUp scrolls vertically by the requested number of notches.
func (b *GnomeNativeBackend) ScrollUp(ctx context.Context, clicks int) error {
	return b.scroll(ctx, "vertical", clicks, -1)
}

// ScrollDown scrolls vertically by the requested number of notches.
func (b *GnomeNativeBackend) ScrollDown(ctx context.Context, clicks int) error {
	return b.scroll(ctx, "vertical", clicks, 1)
}

// ScrollLeft scrolls horizontally by the requested number of notches.
func (b *GnomeNativeBackend) ScrollLeft(ctx context.Context, clicks int) error {
	return b.scroll(ctx, "horizontal", clicks, -1)
}

// ScrollRight scrolls horizontally by the requested number of notches.
func (b *GnomeNativeBackend) ScrollRight(ctx context.Context, clicks int) error {
	return b.scroll(ctx, "horizontal", clicks, 1)
}

// PointerLocation returns the current pointer location.
func (b *GnomeNativeBackend) PointerLocation(ctx context.Context) (int, int, error) {
	var x, y int
	err := b.operation(ctx, func(ctx context.Context) error {
		var err error
		x, y, err = b.bridge.PointerLocation(ctx)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return x, y, nil
}

// Close releases the GNOME bridge connection.
func (b *GnomeNativeBackend) Close() error {
	if b == nil || b.bridge == nil {
		return nil
	}
	return b.operationTracker().Close(b.bridge.Close)
}

// ObservePointer reports the GNOME compositor's global logical pointer coordinates.
func (b *GnomeNativeBackend) ObservePointer(ctx context.Context) (PointerObservation, error) {
	x, y, err := b.PointerLocation(ctx)
	if err != nil {
		return PointerObservation{}, err
	}
	return PointerObservation{X: x, Y: y, CoordinateSpace: CoordinateSpaceInfo{Kind: CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1}, Provider: "gnome-native", ObservedAt: time.Now().UTC()}, nil
}
