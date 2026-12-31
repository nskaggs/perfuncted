package input

// wlKeyboard implements zwp_virtual_keyboard_v1 — a pure-Go keyboard that
// uploads a custom XKB keymap for each operation. Each key (Unicode codepoint
// or named key) is assigned its own keycode slot, making this layout-independent.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/keymap"
	"github.com/nskaggs/perfuncted/v2/internal/shmutil"
	"github.com/nskaggs/perfuncted/v2/internal/swayipc"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

// Fixed keycode assignments. XKB keycodes start at 8 (X11 convention).
// Modifier keys occupy 8–11; named keys 12–36; dynamic Unicode starts at 37.
// Insert reserves the final XKB slot to keep existing Unicode keycodes stable.
const (
	kcShift   uint32 = 8
	kcCtrl    uint32 = 9
	kcAlt     uint32 = 10
	kcSuper   uint32 = 11
	kcReturn  uint32 = 12
	kcEscape  uint32 = 13
	kcTab     uint32 = 14
	kcBksp    uint32 = 15
	kcDelete  uint32 = 16
	kcHome    uint32 = 17
	kcEnd     uint32 = 18
	kcPgUp    uint32 = 19
	kcPgDown  uint32 = 20
	kcLeft    uint32 = 21
	kcRight   uint32 = 22
	kcUp      uint32 = 23
	kcDown    uint32 = 24
	kcF1      uint32 = 25 // F1–F12: keycodes 25–36
	kcInsert  uint32 = 255
	kcDynBase uint32 = 37 // first dynamic Unicode slot
	kcDynMax  uint32 = 255
)

const maxDynamicKeySlots = kcInsert - kcDynBase

// XKB modifier bitmask values (standard X11 modifier indices).
const (
	modShift   uint32 = 1
	modControl uint32 = 4
	modMod1    uint32 = 8  // Alt
	modMod4    uint32 = 64 // Super/Meta
)

const xkbFormatTextV1 = 1

const acceleratorRunes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

const printableRunes = acceleratorRunes + " !\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~"

type wlLiteralLayout struct {
	runes  string
	keymap string
	slots  map[rune]uint32
}

type wlKeyboard struct {
	ctx           wl.Ctx
	kbd           *wl.RawProxy
	mods          uint32            // currently depressed modifier bitmask
	keyDelay      time.Duration     // optional hold/inter-key pacing, fixed at creation
	held          map[string]uint32 // non-modifier held keys: canonical name → keycode
	pendingUp     uint32            // failed compensation for the current persistent request
	warmupPending bool
	createRequest []byte
	waitEnter     func(context.Context) error
	startupSeat   atomic.Uint32
	literalLayout *wlLiteralLayout // fixed literal layout, without held keys or modifiers
	// lastKeymap caches the most recently uploaded keymap text to avoid
	// re-uploading identical keymaps repeatedly.
	// lastMu protects lastKeymap.
	lastMu     sync.Mutex
	lastKeymap string
}

// newWlKeyboard binds zwp_virtual_keyboard_manager_v1 and creates a virtual
// keyboard. seatID is the wl_registry name of the wl_seat (required by protocol).
func newWlKeyboard(cancel context.Context, ctx *wl.Context, registry *wl.Registry, mgrID, mgrVer, seatID uint32) (*wlKeyboard, error) {
	delay, err := startupPacing(cancel, "PF_WAYLAND_KEY_DELAY")
	if err != nil {
		return nil, err
	}
	k := &wlKeyboard{ctx: ctx, held: make(map[string]uint32), keyDelay: delay}
	k.warmupPending = contextutil.KeyboardCommandStartup(cancel)
	seat := &wl.RawProxy{}
	if k.warmupPending {
		// The initial capabilities event from this bind precedes any
		// update caused by creating our virtual keyboard. Once the seat
		// reports no keyboard, keep the settling delay for this command.
		seat.OnEvent = func(opcode uint32, _ int, data []byte) {
			const keyboardCapability = 1 << 1
			if opcode == 0 && len(data) == 4 {
				if wl.Uint32(data)&keyboardCapability == 0 {
					k.startupSeat.Store(startupSeatWithoutKeyboard)
				} else {
					k.startupSeat.CompareAndSwap(startupSeatUnknown, startupSeatWithKeyboard)
				}
			}
		}
	}
	ctx.Register(seat)
	if err := registry.BindContext(cancel, seatID, "wl_seat", 1, seat.ID()); err != nil {
		return nil, fmt.Errorf("bind wl_seat: %w", err)
	}

	mgr := &wl.RawProxy{}
	ctx.Register(mgr)
	if err := registry.BindContext(cancel, mgrID, "zwp_virtual_keyboard_manager_v1", min(mgrVer, 1), mgr.ID()); err != nil {
		return nil, fmt.Errorf("bind virtual keyboard manager: %w", err)
	}

	k.kbd = &wl.RawProxy{}
	ctx.Register(k.kbd)

	// create_virtual_keyboard(seat, id): opcode 0, size 16
	var buf [16]byte
	wl.PutUint32(buf[0:], mgr.ID())
	wl.PutUint32(buf[4:], 16<<16) // size=16, opcode=0
	wl.PutUint32(buf[8:], seat.ID())
	wl.PutUint32(buf[12:], k.kbd.ID())
	if k.warmupPending {
		// A device created without a map can expose NO_KEYMAP followed
		// by modifiers to a new receiver. Submit both in one write.
		k.createRequest = buf[:]
		if err := k.uploadKeymap(cancel, xkbModsOnly()); err != nil {
			return nil, fmt.Errorf("create virtual keyboard: %w", err)
		}
		return k, nil
	}
	if err := ctx.WriteMsgContext(cancel, buf[:], nil); err != nil {
		return nil, fmt.Errorf("create virtual keyboard: %w", err)
	}

	if err := k.warmupContext(cancel); err != nil {
		return nil, fmt.Errorf("keyboard warmup: %w", err)
	}
	return k, nil
}

var errKeyboardWarmupSync = errors.New("keyboard warmup round-trip")

const (
	startupSeatUnknown uint32 = iota
	startupSeatWithoutKeyboard
	startupSeatWithKeyboard
)

func (k *wlKeyboard) warmupContext(ctx context.Context) error {
	return k.warmupWithKeymap(ctx, xkbModsOnly())
}

func (k *wlKeyboard) warmupWithKeymap(ctx context.Context, keymap string) error {
	if err := k.uploadKeymap(ctx, keymap); err != nil {
		return err
	}
	// Wait for the compositor to process the keymap without injecting a key
	// into the focused application's input stream.
	if wire, ok := k.ctx.(*wl.Context); ok {
		if err := wire.RoundTripContext(ctx); err != nil {
			return fmt.Errorf("%w: %w", errKeyboardWarmupSync, err)
		}
		if k.warmupPending && k.startupSeat.Load() == startupSeatWithoutKeyboard && k.waitEnter != nil {
			return k.waitEnter(ctx)
		}
		// The display reply covers compositor processing. Give clients
		// time to attach if the seat did not already have a keyboard.
		if !k.warmupPending || k.startupSeat.Load() != startupSeatWithKeyboard {
			return sleepContext(ctx, 2*time.Millisecond)
		}
	}
	return ctx.Err()
}

// uploadKeymapAndRestoreMods uploads a keymap and re-sends the current modifier
// state. Compositors (including sway/wlroots) reset the modifier state when a
// new keymap is installed, so any held modifiers (e.g. Ctrl) must be
// re-declared after every upload.
func (k *wlKeyboard) uploadKeymapAndRestoreMods(ctx context.Context, keymap string) error {
	if recipient := contextutil.ExpectedKeyboardRecipient(ctx); recipient.Backend == "sway" {
		if err := k.checkSwayKeyboardPeer(recipient.SessionID); err != nil {
			return err
		}
	}
	if k.warmupPending {
		// Wait for the command's map before sending its requested keys.
		if err := k.warmupWithKeymap(ctx, keymap); err != nil {
			k.lastMu.Lock()
			k.lastKeymap = ""
			k.lastMu.Unlock()
			return errors.Join(fmt.Errorf("keyboard warmup: %w", err), k.restoreHeldModifiersAfterKeymap(ctx))
		}
		k.warmupPending = false
	}
	if err := k.uploadKeymapContext(ctx, keymap, true); err != nil {
		return errors.Join(err, k.restoreHeldModifiersAfterKeymap(ctx))
	}
	if k.mods != 0 {
		if err := k.sendModifiers(ctx); err != nil {
			return errors.Join(err, k.restoreHeldModifiersAfterKeymap(ctx))
		}
	}
	return contextutil.CheckKeyboardDispatch(ctx)
}

func (k *wlKeyboard) checkSwayKeyboardPeer(expected string) error {
	conn, ok := k.ctx.(*wl.Context)
	if ok && expected != "" {
		if pid, err := conn.PeerPID(); err == nil && swayipc.SessionID(pid) == expected {
			return nil
		}
	}
	return fmt.Errorf("input/wl-virtual: keyboard compositor does not match the expected Sway session: %w", contextutil.ErrKeyboardRecipientUnverified)
}

// applyTempMods adds the modifier bits that are not already held and sends
// the modifier state. It returns only the bits it added so cleanup cannot
// release a modifier that was held before the temporary action started.
func (k *wlKeyboard) applyTempMods(ctx context.Context, modBitmask uint32) (uint32, error) {
	added := modBitmask &^ k.mods
	if added == 0 {
		return 0, nil
	}
	k.mods |= added
	if err := k.sendModifiers(ctx); err != nil {
		// A failed write may already have reached the compositor. Restore
		// the previously held mask on the wire, independent of cancellation.
		k.mods &^= added
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
		cleanupErr := k.sendModifiers(cleanupCtx)
		cancel()
		return 0, errors.Join(err, ctx.Err(), cleanupErr)
	}
	return added, nil
}

// clearTempMods removes modBitmask from k.mods and sends the update.
func (k *wlKeyboard) clearTempMods(ctx context.Context, modBitmask uint32) error {
	if modBitmask == 0 {
		return nil
	}
	k.mods &^= modBitmask
	return k.sendModifiers(ctx)
}

// clearTempModsAfterFailure restores the caller's held mask after a failed action.
func (k *wlKeyboard) clearTempModsAfterFailure(ctx context.Context, modBitmask uint32) error {
	if modBitmask == 0 {
		return nil
	}
	k.mods &^= modBitmask
	return k.restoreModifiers(ctx)
}

func (k *wlKeyboard) restoreHeldModifiersAfterKeymap(ctx context.Context) error {
	if k.mods == 0 {
		return nil
	}
	return k.restoreModifiers(ctx)
}

func (k *wlKeyboard) restoreModifiers(ctx context.Context) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	return k.sendModifiers(cleanupCtx)
}

// normalizeSendkeys preserves the original spelling of a held key while
// resolving later aliases to the same physical key. It also covers holds
// established earlier in this batch, before any compositor writes occur.
func (k *wlKeyboard) normalizeSendkeys(actions []keySend) []keySend {
	firstKey := slices.IndexFunc(actions, func(action keySend) bool { return action.text == "" })
	if firstKey < 0 {
		return actions
	}
	actions = slices.Clone(actions)
	owners := make(map[uint32]string)
	for key := range k.held {
		if code, _, named := namedKey(key); named && code > kcSuper {
			owners[code] = key
		}
	}
	for i := firstKey; i < len(actions); i++ {
		a := &actions[i]
		if a.text != "" {
			continue
		}
		// A named Space and a literal space share held-key ownership.
		if strings.EqualFold(a.key, "space") {
			a.key = " "
			continue
		}
		code, _, named := namedKey(a.key)
		if !named || code <= kcSuper {
			continue
		}
		if original, held := owners[code]; held {
			a.key = original
		}
		if a.up {
			delete(owners, code)
		} else if a.down {
			owners[code] = a.key
		}
	}
	return actions
}

func (k *wlKeyboard) heldNamedAlias(key string) string {
	code, _, named := namedKey(key)
	if !named || code <= kcSuper {
		return key
	}
	for original := range k.held {
		if heldCode, _, heldNamed := namedKey(original); heldNamed && heldCode == code {
			return original
		}
	}
	return key
}

// validateSendkeysSequence simulates held-key transitions without changing
// compositor state or allocating a keymap. Actual transport failures remain
// handled at dispatch time with the existing best-effort key cleanup.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (k *wlKeyboard) validateSendkeysSequence(actions []keySend) error {
	held := make(map[string]bool, len(k.held))
	for key := range k.held {
		held[key] = true
	}
	mods := k.mods
	for _, action := range actions {
		if action.text != "" {
			if !utf8.ValidString(action.text) {
				return fmt.Errorf("keyboard: text must be valid UTF-8")
			}
			// Literal text is injected through the same Wayland keycodes as
			// explicitly held characters. Tapping one would release the
			// caller's held key even though this action is only text.
			for _, r := range action.text {
				if held[string(r)] {
					return fmt.Errorf("keyboard: key %q is already held", string(r))
				}
			}
			continue
		}
		if _, physical, err := evdevKey(action.key); physical {
			if err != nil {
				return err
			}
			return unsupportedError("wlroots", "physical keycodes on a synthetic keymap")
		}
		if !utf8.ValidString(action.key) {
			return fmt.Errorf("keyboard: key must be valid UTF-8")
		}
		_, _, named := namedKey(action.key)
		if !named && utf8.RuneCountInString(action.key) != 1 {
			return fmt.Errorf("keyboard: unknown key %q", action.key)
		}
		bit := uint32(0)
		if named {
			bit = modBit(action.key)
		}
		if action.up {
			if bit != 0 {
				if mods&bit == 0 {
					return fmt.Errorf("keyboard: key %q not held", action.key)
				}
				mods &^= bit
			} else {
				if !held[action.key] {
					return fmt.Errorf("keyboard: key %q not held", action.key)
				}
				delete(held, action.key)
			}
			continue
		}
		if action.down {
			if (bit != 0 && mods&bit != 0) || (bit == 0 && held[action.key]) {
				return fmt.Errorf("keyboard: key %q is already held", action.key)
			}
			if bit != 0 {
				mods |= bit
			} else {
				held[action.key] = true
			}
			continue
		}
		// An ordinary tap sends key-down followed by key-up. Preserve both
		// previously held and earlier-in-batch holds before any keymap upload.
		if bit != 0 && mods&bit != 0 || bit == 0 && held[action.key] {
			return fmt.Errorf("keyboard: key %q is already held", action.key)
		}
	}
	return nil
}

// sendkeys processes a sequence of parsed keySend actions with a single
// keymap upload. This avoids the modifier-state-reset problem that occurs
// when pressing multiple keys via separate pressKey calls (each uploads a
// new keymap, which resets compositor modifier state).
//
// Text and key actions are executed in the order they appear in the input,
// so "Hello{enter}" types "Hello" before pressing Enter.
func (k *wlKeyboard) sendkeys(ctx context.Context, actions []keySend) error {
	return k.sendkeysMode(ctx, actions, false)
}

func (k *wlKeyboard) sendkeysMode(ctx context.Context, actions []keySend, validateOnly bool) error { //nolint:gocyclo
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(actions) == 0 {
		return nil
	}
	actions = k.normalizeSendkeys(actions)
	// Guarded literals arrive one grapheme at a time. Use a fixed printable
	// layout so paths and sentences need no keymap switch at each separator.
	baseRunes := acceleratorRunes
	stableLiteral := !validateOnly && !k.warmupPending && len(k.held) == 0 && k.mods == 0 &&
		len(actions) == 1 && actions[0].text != ""
	if stableLiteral && contextutil.KeyboardDispatchGuard(ctx) != nil && layoutContains(printableRunes, actions[0].text) {
		baseRunes = printableRunes
	} else {
		stableLiteral = stableLiteral && layoutContains(baseRunes, actions[0].text)
	}
	if stableLiteral && k.literalLayout != nil && k.literalLayout.runes == baseRunes {
		if err := k.uploadKeymapAndRestoreMods(ctx, k.literalLayout.keymap); err != nil {
			return err
		}
		return k.sendLiteralText(ctx, actions[0].text, k.literalLayout.slots)
	}
	// First pass: collect all unique runes from text actions and all named
	// keycodes so we can build a single keymap that covers everything.
	var allRunes []rune
	seenRunes := make(map[rune]bool)
	var shiftedLiterals map[rune]bool
	shiftHeld := k.mods&modShift != 0
	for _, a := range actions {
		if a.text != "" {
			for _, r := range a.text {
				if shiftHeld && unicode.IsLower(r) {
					if shiftedLiterals == nil {
						shiftedLiterals = make(map[rune]bool)
					}
					shiftedLiterals[r] = true
				}
				if !seenRunes[r] {
					seenRunes[r] = true
					allRunes = append(allRunes, r)
				}
			}
			continue
		}
		if _, _, ok := namedKey(a.key); ok {
			if modBit(a.key) == modShift && (a.down || a.up) {
				shiftHeld = a.down
			}
			continue
		}
		for _, r := range a.key {
			if !seenRunes[r] {
				seenRunes[r] = true
				allRunes = append(allRunes, r)
			}
		}
	}
	// A key held by an earlier call must remain mapped to its original
	// scancode until release. Include it even if this command only types
	// unrelated characters; replacing the keymap must not orphan that key.
	heldNames := make([]string, 0, len(k.held))
	for key := range k.held {
		heldNames = append(heldNames, key)
	}
	sort.Strings(heldNames)
	for _, key := range heldNames {
		if _, _, named := namedKey(key); named {
			continue
		}
		r, size := utf8.DecodeRuneInString(key)
		if size != len(key) || r == utf8.RuneError && size == 1 {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: invalid held character %q", key))
		}
		if !seenRunes[r] {
			seenRunes[r] = true
			allRunes = append(allRunes, r)
		}
	}
	// Keep common accelerator keys at stable XKB keycodes across calls.
	// Remapping the same keycode from e.g. 'a' to 'v' between Type("abc")
	// and Type("{ctrl+v}") makes GTK3 miss its own keyboard bindings.
	// Preserve the full dynamic-slot capacity for unusual Unicode-heavy input.
	stableRunes := make([]rune, 0, len(baseRunes)+len(allRunes))
	seenStable := make(map[rune]bool, len(baseRunes)+len(allRunes))
	for _, r := range baseRunes {
		stableRunes = append(stableRunes, r)
		seenStable[r] = true
	}
	for _, r := range allRunes {
		if !seenStable[r] {
			stableRunes = append(stableRunes, r)
			seenStable[r] = true
		}
	}
	// Name order is stable even if the held map is traversed by Go in a
	// different order. All held named keys must be defined in the new map.
	var namedOrder []string
	seenNamed := make(map[string]bool)
	for _, a := range actions {
		if a.text != "" {
			continue
		}
		if _, _, named := namedKey(a.key); named && modBit(a.key) == 0 && !seenNamed[a.key] {
			namedOrder = append(namedOrder, a.key)
			seenNamed[a.key] = true
		}
	}
	for _, key := range heldNames {
		if _, _, named := namedKey(key); named && modBit(key) == 0 && !seenNamed[key] {
			namedOrder = append(namedOrder, key)
			seenNamed[key] = true
		}
	}
	if len(stableRunes)+len(namedOrder) <= int(maxDynamicKeySlots) {
		allRunes = stableRunes
	}
	if len(allRunes) > int(maxDynamicKeySlots) {
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: key sequence has %d unique characters, max %d dynamic slots", len(allRunes), maxDynamicKeySlots))
	}

	// Reserve the original slots before assigning any new characters. In
	// particular a named held key previously at K099 must not be overwritten
	// by the first non-ASCII character in a later batch.
	heldSlots := make(map[uint32]string, len(k.held))
	runeSlots := make(map[rune]uint32, len(allRunes))
	namedSlots := make(map[string]uint32, len(namedOrder))
	for _, key := range heldNames {
		slot := k.held[key]
		if slot < 8 || slot > kcDynMax {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: invalid held slot %d for %q", slot, key))
		}
		if other, occupied := heldSlots[slot]; occupied && other != key {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: held keys %q and %q share slot %d", other, key, slot))
		}
		heldSlots[slot] = key
		if _, _, named := namedKey(key); named {
			namedSlots[key] = slot
		} else {
			r, _ := utf8.DecodeRuneInString(key)
			runeSlots[r] = slot
		}
	}
	// Validate stale held slot ownership first, before validating whether
	// an action would tap an already-held key. An invalid cached keymap must
	// be reported as corruption rather than masked by an ownership error.
	// Both validations precede keymap uploads and compositor messages.
	if err := k.validateSendkeysSequence(actions); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	nextSlot := kcDynBase
	maxSlot := kcSuper
	takeSlot := func() (uint32, error) {
		for nextSlot < kcInsert {
			slot := nextSlot
			nextSlot++
			if _, reserved := heldSlots[slot]; reserved {
				continue
			}
			return slot, nil
		}
		return 0, fmt.Errorf("keyboard: key sequence exceeds %d dynamic slots", maxDynamicKeySlots)
	}
	// Generate XKB definitions only after all allocation succeeds, before
	// touching the compositor or changing persistent held-key bookkeeping.
	var kc, sym strings.Builder
	kc.WriteString(xkbModKeycodes())
	sym.WriteString(xkbModSymbols())
	// A fresh one-shot keyboard only needs symbols it will actually send.
	// Still reserve every accelerator's slot so used keycodes match the
	// general keymap, including the slots assigned to non-ASCII runes.
	literalCommand := k.warmupPending && len(actions) == 1 && actions[0].text != "" && len(k.held) == 0 && k.mods == 0
	for _, r := range allRunes {
		slot, ok := runeSlots[r]
		if !ok {
			var err error
			slot, err = takeSlot()
			if err != nil {
				return contextutil.InputNotDispatched(ctx, err)
			}
			runeSlots[r] = slot
		}
		if slot > maxSlot {
			maxSlot = slot
		}
		if literalCommand && !seenRunes[r] {
			continue
		}
		fmt.Fprintf(&kc, "    <K%03d> = %d;\n", slot, slot)
		writeXKBCharacter(&sym, slot, r, unicode.IsLower(r))
	}
	for _, key := range namedOrder {
		slot, ok := namedSlots[key]
		if !ok {
			var err error
			slot, err = takeSlot()
			if err != nil {
				return contextutil.InputNotDispatched(ctx, err)
			}
			namedSlots[key] = slot
		}
		if slot > maxSlot {
			maxSlot = slot
		}
		_, symbol, _ := namedKey(key)
		fmt.Fprintf(&kc, "    <K%03d> = %d;\n", slot, slot)
		fmt.Fprintf(&sym, "    key <K%03d> { [ %s ] };\n", slot, symbol)
	}

	literalSlots := runeSlots
	if len(shiftedLiterals) != 0 {
		literalSlots = maps.Clone(runeSlots)
		for _, r := range allRunes {
			if !shiftedLiterals[r] {
				continue
			}
			slot, err := takeSlot()
			if err != nil {
				return contextutil.InputNotDispatched(ctx, err)
			}
			maxSlot = max(maxSlot, slot)
			literalSlots[r] = slot
			fmt.Fprintf(&kc, "    <K%03d> = %d;\n", slot, slot)
			writeXKBCharacter(&sym, slot, r, false)
		}
	}
	if validateOnly {
		return ctx.Err()
	}
	keymapText := xkbBuild(maxSlot, kc.String(), sym.String())
	if stableLiteral {
		k.literalLayout = &wlLiteralLayout{runes: baseRunes, keymap: keymapText, slots: runeSlots}
	}
	if err := k.uploadKeymapAndRestoreMods(ctx, keymapText); err != nil {
		return err
	}
	if wire, ok := k.ctx.(*wl.Context); ok && literalCommand && k.keyDelay == 0 && !contextutil.PersistentInput(ctx) {
		return k.typeLiteralBatches(ctx, wire, actions[0].text, runeSlots)
	}

	type keyAction struct {
		key  string
		down bool
		up   bool
		mod  modifiers
	}

	// Second pass: execute actions in order — text and keys interleaved.
	for _, a := range actions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.text != "" {
			if err := k.sendLiteralText(ctx, a.text, literalSlots); err != nil {
				return err
			}
			continue
		}

		// The complete action slice was validated before keymap upload, so the
		// execution state matches the simulated held-key transitions.
		ka := keyAction{key: a.key, down: a.down, up: a.up, mod: a.modifiers}

		// Press temporary modifier keys first.
		modBitmask := uint32(0)
		if ka.mod.ctrl {
			modBitmask |= modControl
		}
		if ka.mod.alt {
			modBitmask |= modMod1
		}
		if ka.mod.shift {
			modBitmask |= modShift
		}
		if ka.mod.super {
			modBitmask |= modMod4
		}

		tempMods, err := k.applyTempMods(ctx, modBitmask)
		if err != nil {
			return err
		}

		if kc, _, ok := namedKey(ka.key); ok {
			if bit := modBit(ka.key); bit != 0 {
				// This key is itself a modifier.
				switch {
				case ka.up:
					if err := k.sendKey(ctx, kc, 0); err != nil {
						keyCleanupErr := k.cleanupModifierKey(ctx, kc, bit)
						return errors.Join(err, keyCleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
					k.mods &^= bit
					if err := k.sendModifiers(ctx); err != nil {
						// The modifier is still down on the compositor, so the bookkeeping has to keep saying so.
						k.mods |= bit
						keyCleanupErr := k.cleanupModifierKey(ctx, kc, bit)
						return errors.Join(err, keyCleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
				case ka.down:
					if err := k.sendKey(ctx, kc, 1); err != nil {
						cleanupErr := k.cleanupSendKey(ctx, kc)
						return errors.Join(err, ctx.Err(), cleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
					k.mods |= bit
					if err := k.sendModifiers(ctx); err != nil {
						// The key-down may have reached the compositor before its modifier state update failed.
						k.mods &^= bit
						keyCleanupErr := k.cleanupModifierKey(ctx, kc, bit)
						return errors.Join(err, keyCleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
				default:
					if err := k.sendKey(ctx, kc, 1); err != nil {
						// The failed modifier tap may already be depressed.
						cleanupErr := k.cleanupSendKey(ctx, kc)
						return errors.Join(err, ctx.Err(), cleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
					k.mods |= bit
					if err := k.sendModifiers(ctx); err != nil {
						// The key-down may have reached the compositor before its modifier state update failed.
						k.mods &^= bit
						keyCleanupErr := k.cleanupModifierKey(ctx, kc, bit)
						return errors.Join(err, keyCleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
					if err := k.sendKey(ctx, kc, 0); err != nil {
						keyCleanupErr := k.cleanupModifierKey(ctx, kc, bit)
						return errors.Join(err, keyCleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
					k.mods &^= bit
					if err := k.sendModifiers(ctx); err != nil {
						// The modifier is still down on the compositor, so the bookkeeping has to keep saying so.
						k.mods |= bit
						keyCleanupErr := k.cleanupModifierKey(ctx, kc, bit)
						return errors.Join(err, keyCleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
				}
			} else {
				// Named non-modifier key.
				slot := namedSlots[ka.key]
				switch {
				case ka.up:
					heldSlot := k.held[ka.key]
					if err := k.sendKey(ctx, heldSlot, 0); err != nil {
						return errors.Join(err, k.clearTempModsAfterFailure(ctx, tempMods))
					}
					delete(k.held, ka.key)
				case ka.down:
					if err := k.sendKey(ctx, slot, 1); err != nil {
						cleanupErr := k.cleanupSendKey(ctx, slot)
						return errors.Join(err, ctx.Err(), cleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
					k.held[ka.key] = slot
				default:
					if err := k.sendKey(ctx, slot, 1); err != nil {
						cleanupErr := k.cleanupSendKey(ctx, slot)
						return errors.Join(err, ctx.Err(), cleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
					if err := sleepContext(ctx, k.keyDelay); err != nil {
						// The key-down may already have reached the compositor;
						// cleanup cannot depend on the canceled operation context.
						upErr := k.cleanupSendKey(ctx, slot)
						return errors.Join(err, upErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
					if err := k.sendKey(ctx, slot, 0); err != nil {
						upErr := k.cleanupSendKey(ctx, slot)
						return errors.Join(err, upErr, k.clearTempModsAfterFailure(ctx, tempMods))
					}
				}
			}
		} else {
			// Preflight guarantees a single character here.
			r, _ := utf8.DecodeRuneInString(ka.key)
			slot := runeSlots[r]
			switch {
			case ka.up:
				heldSlot := k.held[ka.key]
				if err := k.sendKey(ctx, heldSlot, 0); err != nil {
					return errors.Join(err, k.clearTempModsAfterFailure(ctx, tempMods))
				}
				delete(k.held, ka.key)
			case ka.down:
				if err := k.sendKey(ctx, slot, 1); err != nil {
					cleanupErr := k.cleanupSendKey(ctx, slot)
					return errors.Join(err, ctx.Err(), cleanupErr, k.clearTempModsAfterFailure(ctx, tempMods))
				}
				k.held[ka.key] = slot
			default:
				if err := k.tap(ctx, slot); err != nil {
					return errors.Join(err, k.clearTempModsAfterFailure(ctx, tempMods))
				}
				if err := sleepContext(ctx, k.keyDelay); err != nil {
					return errors.Join(err, k.clearTempModsAfterFailure(ctx, tempMods))
				}
			}
		}

		// Release temporary modifiers.
		if err := k.clearTempMods(ctx, tempMods); err != nil {
			return errors.Join(err, k.clearTempModsAfterFailure(ctx, tempMods))
		}
	}

	return nil
}

func layoutContains(layout, text string) bool {
	for i := range len(text) {
		if strings.IndexByte(layout, text[i]) < 0 {
			return false
		}
	}
	return true
}

func (k *wlKeyboard) sendLiteralText(ctx context.Context, text string, slots map[rune]uint32) error {
	for _, r := range text {
		if err := k.tap(ctx, slots[r]); err != nil {
			return err
		}
		if err := sleepContext(ctx, k.keyDelay); err != nil {
			return err
		}
	}
	return nil
}

// pressKey presses and holds a key. For modifier keys the compositor's modifier
// state is updated via the modifiers request. For other keys the keycode is
// stored for later release via releaseKey.
func (k *wlKeyboard) pressNamedKey(ctx context.Context, key string, kc uint32, sym string) error {
	if err := k.uploadKeymapAndRestoreMods(ctx, xkbWithNamed(kc, sym)); err != nil {
		return err
	}
	if err := k.sendKey(ctx, kc, 1); err != nil {
		// The compositor may have accepted key-down despite the transport error.
		return errors.Join(err, ctx.Err(), k.cleanupSendKey(ctx, kc))
	}
	if bit := modBit(key); bit != 0 {
		previousMods := k.mods
		k.mods |= bit
		if err := k.sendModifiers(ctx); err != nil {
			k.mods = previousMods
			return errors.Join(err, k.cleanupSendKey(ctx, kc))
		}
		return nil
	}
	k.held[key] = kc
	return nil
}

func (k *wlKeyboard) pressKey(ctx context.Context, key string) error {
	ctx = contextutil.Default(ctx)
	if _, physical, err := evdevKey(key); physical {
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		return contextutil.InputNotDispatched(ctx, unsupportedError("wlroots", "physical keycodes on a synthetic keymap"))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.EqualFold(key, "space") {
		key = " "
	}
	if !utf8.ValidString(key) {
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: key must be valid UTF-8"))
	}
	// Modifier holds are tracked in mods, not held. They must be checked
	// even when no ordinary key is held (the direct one-key fast path).
	if bit := modBit(key); bit != 0 && k.mods&bit != 0 {
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: key %q is already held", key))
	}
	// KeyDown is also a logical sequence. An existing held key reserves its
	// physical XKB slot; uploading a standalone one-key map can silently
	// reinterpret that pressed key as the new one.
	if len(k.held) > 0 {
		if _, held := k.held[k.heldNamedAlias(key)]; held {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: key %q is already held", key))
		}
		return k.sendkeys(ctx, []keySend{{key: key, down: true}})
	}
	if kc, sym, ok := namedKey(key); ok {
		return k.pressNamedKey(ctx, key, kc, sym)
	}
	// Single-character non-named key.
	runes := []rune(key)
	if len(runes) != 1 {
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: cannot hold multi-character key %q", key))
	}
	if err := k.uploadKeymapAndRestoreMods(ctx, xkbWithRunes(runes)); err != nil {
		return err
	}
	if err := k.sendKey(ctx, kcDynBase, 1); err != nil {
		return errors.Join(err, ctx.Err(), k.cleanupSendKey(ctx, kcDynBase))
	}
	k.held[key] = kcDynBase
	return nil
}

// Keep the active keymap and modifiers in effect until all ordinary keys
// have been released at their original slots.
func (k *wlKeyboard) releaseHolds(ctx context.Context) error {
	keys := make([]string, 0, len(k.held))
	for key := range k.held {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Compare(k.held[a], k.held[b]) })
	var result error
	if k.pendingUp != 0 {
		if err := k.sendKey(ctx, k.pendingUp, 0); err != nil {
			result = err
		} else {
			k.pendingUp = 0
		}
	}
	for _, key := range keys {
		if err := k.sendKey(ctx, k.held[key], 0); err != nil {
			result = errors.Join(result, err)
		} else {
			delete(k.held, key)
		}
	}
	for _, key := range []string{"shift", "ctrl", "alt", "super"} {
		if k.mods&modBit(key) != 0 {
			result = errors.Join(result, k.releaseKey(ctx, key))
		}
	}
	return result
}

// releaseKey releases a previously pressed key. Returns an error if the key
// is not currently held, catching bugs where callers release keys they never
// pressed.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (k *wlKeyboard) releaseKey(ctx context.Context, key string) error {
	ctx = contextutil.Default(ctx)
	if _, physical, err := evdevKey(key); physical {
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		return contextutil.InputNotDispatched(ctx, unsupportedError("wlroots", "physical keycodes on a synthetic keymap"))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.EqualFold(key, "space") {
		key = " "
	}
	key = k.heldNamedAlias(key)
	// Modifiers are tracked as a bitset rather than entries in held. Refuse
	// an unmatched release before emitting anything to the compositor.
	if bit := modBit(key); bit != 0 && k.mods&bit == 0 {
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: key %q not held", key))
	}
	// KeyUp must use the slot active during KeyDown, not a fresh standalone
	// map that assigns a different code. Restore held modifiers as well.
	if slot, held := k.held[key]; held {
		kc, _, named := namedKey(key)
		if len(k.held) > 1 || k.mods != 0 || (named && slot != kc) || (!named && slot != kcDynBase) {
			return k.sendkeys(ctx, []keySend{{key: key, up: true}})
		}
	}
	if kc, sym, ok := namedKey(key); ok {
		return k.releaseNamedKey(ctx, key, kc, sym)
	}
	// Single-character held key.
	runes := []rune(key)
	if len(runes) != 1 {
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: cannot release multi-character key %q", key))
	}
	if _, held := k.held[key]; !held {
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: key %q not held", key))
	}
	if err := k.uploadKeymap(ctx, xkbWithRunes(runes)); err != nil {
		return err
	}
	if err := k.sendKey(ctx, kcDynBase, 0); err != nil {
		return err
	}
	delete(k.held, key)
	return nil
}

// releaseNamedKey keeps the wire key-up, modifier mask rollback, and held
// key bookkeeping together for a previously validated named key.
func (k *wlKeyboard) releaseNamedKey(ctx context.Context, key string, kc uint32, sym string) error {
	// Ensure the keymap still defines this keycode (another upload may have
	// replaced it). Modifier keycodes (8–11) are always in every keymap.
	if kc > kcSuper {
		if _, held := k.held[key]; !held {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("keyboard: key %q not held", key))
		}
		if err := k.uploadKeymap(ctx, xkbWithNamed(kc, sym)); err != nil {
			return err
		}
	}
	if err := k.sendKey(ctx, kc, 0); err != nil {
		return err
	}
	if bit := modBit(key); bit != 0 {
		previousMods := k.mods
		k.mods &^= bit
		if err := k.sendModifiers(ctx); err != nil {
			k.mods = previousMods
			return err
		}
		return nil
	}
	delete(k.held, key)
	return nil
}

// ── Protocol messages ─────────────────────────────────────────────────────────

func (k *wlKeyboard) uploadKeymap(ctx context.Context, text string) error {
	return k.uploadKeymapContext(ctx, text, false)
}

func (k *wlKeyboard) uploadKeymapContext(ctx context.Context, text string, syncMap bool) error {
	// Hold the lock for the entire upload to prevent concurrent duplicate
	// uploads from multiple goroutines using the same wlKeyboard instance.
	k.lastMu.Lock()
	defer k.lastMu.Unlock()
	if k.lastKeymap == text {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	data := text + "\x00"
	// The complete keymap is written before passing the file to Wayland.
	// Writing the data also sets the size of the initially empty file.
	f, err := shmutil.CreateFile(0)
	if err != nil {
		return fmt.Errorf("keyboard shm: %w", err)
	}
	if _, err := f.WriteString(data); err != nil {
		return errors.Join(fmt.Errorf("keyboard shm write: %w", err), f.Close())
	}
	var buf [16 + 12]byte // keymap request and optional display sync
	request := buf[:16]
	wl.PutUint32(buf[0:], k.kbd.ID())
	wl.PutUint32(buf[4:], 16<<16) // size=16, opcode=0 (keymap)
	wl.PutUint32(buf[8:], xkbFormatTextV1)
	wl.PutUint32(buf[12:], uint32(len(data)))
	rights := syscall.UnixRights(int(f.Fd()))
	if k.createRequest != nil {
		request = append(k.createRequest, request...)
		k.createRequest = nil
	}
	// A transport or callback error can arrive after the compositor has
	// received the request. Do not reuse the previous cached keymap then.
	k.lastKeymap = ""
	var uploadErr error
	if wire, ok := k.ctx.(*wl.Context); ok && syncMap {
		// Establish that the compositor processed the new keymap before
		// sending key events whose meaning depends on it.
		uploadErr = wl.NewDisplay(wire).RoundTripAfter(ctx, request, rights)
	} else {
		uploadErr = k.ctx.WriteMsgContext(ctx, request, rights)
	}
	if uploadErr != nil {
		return errors.Join(uploadErr, f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("keyboard shm close: %w", err)
	}
	k.lastKeymap = text
	return nil
}

func (k *wlKeyboard) sendKey(ctx context.Context, keycode, state uint32) error {
	if keycode < 8 {
		return fmt.Errorf("keyboard: keycode %d is below the XKB base", keycode)
	}
	if state > 1 {
		return fmt.Errorf("keyboard: invalid key state %d", state)
	}
	var buf [20]byte
	k.encodeKey(buf[:], keycode, state, uint32(time.Now().UnixMilli()))
	return k.ctx.WriteMsgContext(ctx, buf[:], nil)
}

func (k *wlKeyboard) encodeKey(buf []byte, keycode, state, timestamp uint32) {
	wl.PutUint32(buf[0:], k.kbd.ID())
	wl.PutUint32(buf[4:], 20<<16|1) // opcode 1 = key
	wl.PutUint32(buf[8:], timestamp)
	wl.PutUint32(buf[12:], keycode-8) // XKB keycode → evdev scancode
	wl.PutUint32(buf[16:], state)
}

func (k *wlKeyboard) sendModifiers(ctx context.Context) error {
	var buf [24]byte
	wl.PutUint32(buf[0:], k.kbd.ID())
	wl.PutUint32(buf[4:], 24<<16|2) // opcode 2 = modifiers
	wl.PutUint32(buf[8:], k.mods)   // mods_depressed
	// mods_latched, mods_locked, group all 0
	return k.ctx.WriteMsgContext(ctx, buf[:], nil)
}

func (k *wlKeyboard) tap(ctx context.Context, keycode uint32) error {
	ctx = contextutil.Default(ctx)
	if err := contextOutcome(ctx); err != nil {
		return err
	}
	if wire, ok := k.ctx.(*wl.Context); ok && k.keyDelay == 0 && keycode >= 8 {
		// Queue one complete tap at a time. The wire closes on partial
		// writes, and cancellation still stops before the next key.
		timestamp := uint32(time.Now().UnixMilli())
		var buf [40]byte
		k.encodeKey(buf[:20], keycode, 1, timestamp)
		k.encodeKey(buf[20:], keycode, 0, timestamp)
		if err := wire.WriteMsgContext(ctx, buf[:], nil); err != nil {
			return errors.Join(err, ctx.Err(), k.cleanupSendKey(ctx, keycode))
		}
		return nil
	}
	if err := k.sendKey(ctx, keycode, 1); err != nil {
		// The compositor may have applied the press before reporting a
		// transport failure. Release on an independent bounded context.
		return errors.Join(err, ctx.Err(), k.cleanupSendKey(ctx, keycode))
	}
	if err := sleepContext(ctx, k.keyDelay); err != nil {
		return errors.Join(err, k.cleanupSendKey(ctx, keycode))
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, k.cleanupSendKey(ctx, keycode))
	}
	if err := k.sendKey(ctx, keycode, 0); err != nil {
		return errors.Join(err, k.cleanupSendKey(ctx, keycode))
	}
	return nil
}

func (k *wlKeyboard) typeLiteralBatches(ctx context.Context, wire *wl.Context, text string, slots map[rune]uint32) error {
	// On an unpaced one-shot device, queue up to eight complete taps per
	// write. A full write releases every key. A partial write closes the
	// connection, which releases the device and any interrupted press.
	var batch [8 * 40]byte
	used := 0
	for _, r := range text {
		timestamp := uint32(time.Now().UnixMilli())
		slot := slots[r]
		k.encodeKey(batch[used:used+20], slot, 1, timestamp)
		k.encodeKey(batch[used+20:used+40], slot, 0, timestamp)
		used += 40
		if used == len(batch) {
			if err := wire.WriteMsgContext(ctx, batch[:], nil); err != nil {
				return err
			}
			used = 0
		}
	}
	if used != 0 {
		return wire.WriteMsgContext(ctx, batch[:used], nil)
	}
	return nil
}

// cleanupSendKey releases a key with a bounded independent context. Cleanup
// must still be attempted when the operation context was canceled after the
// press was sent.
func (k *wlKeyboard) cleanupSendKey(ctx context.Context, keycode uint32) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	err := k.sendKey(cleanupCtx, keycode, 0)
	if err != nil && contextutil.PersistentInput(ctx) {
		// A persistent request stops on the first failed tap. The session
		// releases it before admitting another operation to the backend.
		k.pendingUp = keycode
	}
	return err
}

func (k *wlKeyboard) cleanupModifierKey(ctx context.Context, keycode, bit uint32) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	if err := k.cleanupSendKey(ctx, keycode); err != nil {
		return err
	}
	previousMods := k.mods
	k.mods &^= bit
	if err := k.sendModifiers(cleanupCtx); err != nil {
		k.mods = previousMods
		if contextutil.PersistentInput(ctx) {
			k.mods |= bit
		}
		return err
	}
	return nil
}

// ── XKB keymap generation ─────────────────────────────────────────────────────

// xkbModsOnly returns a keymap containing only the four modifier keys.
func xkbModsOnly() string {
	return xkbBuild(kcSuper, xkbModKeycodes(), xkbModSymbols())
}

// xkbWithRunes returns a keymap with the modifier block plus one slot per rune.
func xkbWithRunes(runes []rune) string {
	if len(runes) == 0 {
		return xkbModsOnly()
	}
	max := kcDynBase + uint32(len(runes)) - 1
	var kc, sym strings.Builder
	kc.WriteString(xkbModKeycodes())
	sym.WriteString(xkbModSymbols())
	for i, r := range runes {
		slot := kcDynBase + uint32(i)
		fmt.Fprintf(&kc, "    <K%03d> = %d;\n", slot, slot)
		writeXKBCharacter(&sym, slot, r, unicode.IsLower(r))
	}
	return xkbBuild(max, kc.String(), sym.String())
}

// xkbWithNamed returns a keymap with the modifier block plus one named key.
// For modifier keycodes (8–11) it returns xkbModsOnly (they are already there).
func xkbWithNamed(kc uint32, sym string) string {
	if kc <= kcSuper {
		return xkbModsOnly()
	}
	keycodes := xkbModKeycodes() + fmt.Sprintf("    <KNAM> = %d;\n", kc)
	symbols := xkbModSymbols() + fmt.Sprintf("    key <KNAM> { [ %s ] };\n", sym)
	return xkbBuild(kc, keycodes, symbols)
}

// A braced logical letter responds to Shift. Literal text keeps its exact
// symbol in a one-level slot even when a modifier is held by the caller.
func writeXKBCharacter(symbols *strings.Builder, slot uint32, r rune, shiftable bool) {
	if shiftable {
		fmt.Fprintf(symbols, "    key <K%03d> { type=\"TWO_LEVEL\", [ %s, %s ] };\n", slot, xkbKeysym(r), xkbKeysym(unicode.ToUpper(r)))
	} else {
		fmt.Fprintf(symbols, "    key <K%03d> { [ %s ] };\n", slot, xkbKeysym(r))
	}
}

func xkbBuild(maximum uint32, keycodes, symbols string) string {
	return "xkb_keymap {\n  xkb_keycodes \"perfuncted\" {\n    minimum = 8;\n    maximum = " + strconv.FormatUint(uint64(maximum), 10) + ";\n" + keycodes + "  };\n  xkb_types \"perfuncted\" {\n    type \"ONE_LEVEL\" {\n      modifiers = none;\n      map[none] = Level1;\n      level_name[Level1] = \"Any\";\n    };\n    type \"TWO_LEVEL\" {\n      modifiers = Shift;\n      map[None] = Level1;\n      map[Shift] = Level2;\n    };\n  };\n  xkb_compatibility \"perfuncted\" {\n    interpret Shift_L+AnyOf(all) {\n      action = SetMods(modifiers=Shift);\n    };\n    interpret Control_L+AnyOf(all) {\n      action = SetMods(modifiers=Control);\n    };\n    interpret Alt_L+AnyOf(all) {\n      action = SetMods(modifiers=Mod1);\n    };\n    interpret Super_L+AnyOf(all) {\n      action = SetMods(modifiers=Mod4);\n    };\n  };\n  xkb_symbols \"perfuncted\" {\n" + symbols + "  };\n};"
}

func xkbModKeycodes() string {
	return "    <LFSH> = 8;\n    <LCTL> = 9;\n    <LALT> = 10;\n    <LWIN> = 11;\n"
}

func xkbModSymbols() string {
	return "    key <LFSH> { [ Shift_L ] };\n    key <LCTL> { [ Control_L ] };\n    key <LALT> { [ Alt_L ] };\n    key <LWIN> { [ Super_L ] };\n"
}

// xkbKeysym returns the XKB keysym name for a rune: "U" + uppercase hex codepoint.
func xkbKeysym(r rune) string {
	switch {
	case r >= 'a' && r <= 'z':
		return string(r)
	case r >= 'A' && r <= 'Z':
		return string(r)
	case r >= '0' && r <= '9':
		return string(r)
	case r == ' ':
		return "space"
	}
	return fmt.Sprintf("U%04X", r)
}

// ── Lookup tables ─────────────────────────────────────────────────────────────

// namedKey maps a key name to its fixed keycode and XKB keysym string.
func namedKey(key string) (kc uint32, sym string, ok bool) { //nolint:gocyclo
	if k, found := keymap.FromString(key); found {
		switch k {
		case keymap.KeyShift:
			return kcShift, "Shift_L", true
		case keymap.KeyCtrl:
			return kcCtrl, "Control_L", true
		case keymap.KeyAlt:
			return kcAlt, "Alt_L", true
		case keymap.KeySuper:
			return kcSuper, "Super_L", true
		case keymap.KeyEnter:
			return kcReturn, "Return", true
		case keymap.KeyEscape:
			return kcEscape, "Escape", true
		case keymap.KeyTab:
			return kcTab, "Tab", true
		case keymap.KeyBackspace:
			return kcBksp, "BackSpace", true
		case keymap.KeyDelete:
			return kcDelete, "Delete", true
		case keymap.KeyInsert:
			return kcInsert, "Insert", true
		case keymap.KeyHome:
			return kcHome, "Home", true
		case keymap.KeyEnd:
			return kcEnd, "End", true
		case keymap.KeyPageUp:
			return kcPgUp, "Prior", true
		case keymap.KeyPageDown:
			return kcPgDown, "Next", true
		case keymap.KeyLeft:
			return kcLeft, "Left", true
		case keymap.KeyRight:
			return kcRight, "Right", true
		case keymap.KeyUp:
			return kcUp, "Up", true
		case keymap.KeyDown:
			return kcDown, "Down", true
		case keymap.KeyF1:
			return kcF1, "F1", true
		case keymap.KeyF2:
			return kcF1 + 1, "F2", true
		case keymap.KeyF3:
			return kcF1 + 2, "F3", true
		case keymap.KeyF4:
			return kcF1 + 3, "F4", true
		case keymap.KeyF5:
			return kcF1 + 4, "F5", true
		case keymap.KeyF6:
			return kcF1 + 5, "F6", true
		case keymap.KeyF7:
			return kcF1 + 6, "F7", true
		case keymap.KeyF8:
			return kcF1 + 7, "F8", true
		case keymap.KeyF9:
			return kcF1 + 8, "F9", true
		case keymap.KeyF10:
			return kcF1 + 9, "F10", true
		case keymap.KeyF11:
			return kcF1 + 10, "F11", true
		case keymap.KeyF12:
			return kcF1 + 11, "F12", true
		}
	}
	return 0, "", false
}

// modBit returns the XKB modifier bitmask for a modifier key name, or 0.
func modBit(key string) uint32 {
	if k, found := keymap.FromString(key); found {
		if keymap.IsModifier(k) {
			switch k {
			case keymap.KeyShift:
				return modShift
			case keymap.KeyCtrl:
				return modControl
			case keymap.KeyAlt:
				return modMod1
			case keymap.KeySuper:
				return modMod4
			}
		}
	}
	return 0
}
