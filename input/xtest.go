//go:build linux
// +build linux

package input

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	xkb "github.com/unxed/xkb-go"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	oplife "github.com/nskaggs/perfuncted/v2/internal/operation"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

var _ Inputter = (*XTestBackend)(nil)

// XTestBackend injects keyboard and mouse events via the X11 XTEST extension.
// It only works on X11 or XWayland sessions. Prefer UinputBackend when available.
type XTestBackend struct {
	conn          x11.Connection
	display       string
	root          xproto.Window
	delay         time.Duration
	scopedPointer *serialPointerLifetime

	// operations owns admission, active cancellation, and close results.
	operations oplife.Tracker

	// operationGate serializes each complete public operation. Composite
	// operations call gate-free helpers so they cannot deadlock by re-entering
	// this boundary.
	operationGateOnce sync.Once
	operationGate     chan struct{}
	heldButtons       uint8                            // guarded by operationGate
	heldKeys          map[xproto.Keycode]bool          // non-modifier holds, guarded by operationGate
	heldNames         map[xproto.Keysym]xproto.Keycode // original codes for logical holds
	persistent        xTestPersistentState             // accessed under operationGate

	// The operation gate owns the optional serial pointer connection.
	openSerialPointer    func(context.Context) (*x11.SerialPointer, error)
	pointerOperationSeen bool
	serialPointer        *x11.SerialPointer

	// keymapMu guards the cached keymap. A failed read is not cached: a transient
	// failure would otherwise leave the backend unable to name any keycode for the
	// rest of the process, so every keystroke failed permanently.
	keymapMu sync.Mutex
	keymap   map[xproto.Keysym]keycodeLevel
	layout   x11.KeyboardLayout

	// heldMods records which modifier keys the caller is holding through
	// KeyDown. A combination presses the modifiers it needs and releases them
	// afterwards, so one the caller already holds must not be released or the
	// caller's gesture ends partway through.
	heldMu   sync.Mutex
	heldMods map[xproto.Keycode]bool

	// modifierMu guards the cached modifier keycode set, which is likewise only
	// cached once it has been built completely.
	modifierMu sync.Mutex
	modCodes   map[xproto.Keycode]bool
}

type keycodeLevel struct {
	keycode xproto.Keycode
	level   uint8
}

// serialPointerLifetime owns shutdown for a scoped X11 pointer
// connection. Its pointer remains available to interrupt a blocked operation
// even if the operation gate has retired the connection after an error.
type serialPointerLifetime struct {
	pointer *x11.SerialPointer
	closing chan struct{}
	closed  atomic.Bool
	move    bool
	query   bool
}

var errXTestBackendClosed = errors.New("input/xtest: backend is closed")
var errEmptyPointerReply = errors.New("input/xtest: empty pointer query reply")

// NewXTestBackend connects to the named X11 display and initialises XTEST.
// Pass an empty string to use the DISPLAY environment variable.
func NewXTestBackend(displayName string) (*XTestBackend, error) {
	return newXTestBackendContext(context.Background(), displayName)
}

func newXTestBackendContext(ctx context.Context, displayName string) (*XTestBackend, error) {
	delay, err := startupPacing(ctx, "PF_X11_INPUT_DELAY")
	if err != nil {
		return nil, err
	}
	var root xproto.Window
	conn, err := x11.OpenInlineRootWithSetup(ctx, displayName, func(conn *x11.XgbConnection) error {
		screen, ok := conn.DefaultRootGeometry()
		if !ok || screen.Root == 0 {
			return errors.New("missing default screen")
		}
		root = screen.Root
		if initErr := conn.InitXTest(); initErr != nil {
			return fmt.Errorf("init XTEST: %w", initErr)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("input/xtest: %w", err)
	}
	// Checked XTEST requests are ordered. Compatibility pacing is opt-in;
	// cancellation and release cleanup remain independent of the delay.
	b := &XTestBackend{conn: conn, display: displayName, root: root, delay: delay}
	if displayName != "" && contextutil.SerialPointerOperations(ctx) {
		authority, home := os.Getenv("XAUTHORITY"), os.Getenv("HOME")
		b.openSerialPointer = func(ctx context.Context) (*x11.SerialPointer, error) {
			if authority != os.Getenv("XAUTHORITY") || home != os.Getenv("HOME") {
				return nil, fmt.Errorf("input/xtest: process X11 authority changed")
			}
			return x11.OpenSerialPointer(ctx, displayName, root)
		}
	}
	return b, nil
}

func newXTestPointerQueryContext(ctx context.Context, display string) (*XTestBackend, error) {
	return newXTestSerialPointerContext(ctx, display, false, true)
}

func newXTestSerialPointerContext(ctx context.Context, display string, move, query bool) (*XTestBackend, error) {
	if _, err := configuredPacing("PF_X11_INPUT_DELAY", 0); err != nil {
		return nil, err
	}
	pointer, err := x11.OpenSerialPointer(ctx, display, 0)
	if err != nil {
		return nil, err
	}
	// QueryPointer is a core X11 request. Negotiate XTEST only when this
	// connection will also dispatch a checked motion request.
	if move {
		if err := pointer.EnsureXTest(ctx); err != nil {
			_ = pointer.Close()
			return nil, err
		}
	}
	return &XTestBackend{
		serialPointer: pointer,
		scopedPointer: &serialPointerLifetime{pointer: pointer, closing: make(chan struct{}), move: move, query: query},
	}, nil
}

func (b *XTestBackend) operationGateChannel() chan struct{} {
	b.operationGateOnce.Do(func() {
		b.operationGate = make(chan struct{}, 1)
		b.operationGate <- struct{}{}
	})
	return b.operationGate
}

func (b *XTestBackend) beginOperation(ctx context.Context) (context.Context, func(), error) {
	if b == nil {
		return nil, nil, errors.New("input/xtest: backend is nil")
	}
	return b.operations.Begin(ctx, errXTestBackendClosed)
}

type xTestOperationKind uint8

const (
	xTestAction xTestOperationKind = iota
	xTestQuery
	xTestButtonTransition
	xTestReleaseHolds
)

func (b *XTestBackend) withOperation(ctx context.Context, fn func(context.Context) error) error {
	return b.runOperation(ctx, xTestAction, fn)
}

func (b *XTestBackend) withQueryOperation(ctx context.Context, fn func(context.Context) error) error {
	return b.runOperation(ctx, xTestQuery, fn)
}

func (b *XTestBackend) runOperation(ctx context.Context, kind xTestOperationKind, fn func(context.Context) error) error { //nolint:gocyclo // Admission, backend retirement and the transition receipt are ordered together.
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		if b != nil && b.scopedPointer != nil && kind != xTestQuery {
			return contextutil.ErrorWithCause(ctx)
		}
		return err
	}
	if b != nil && b.scopedPointer != nil {
		if kind != xTestQuery {
			return unsupportedError("input/xtest", "operation outside the scoped X11 pointer connection")
		}
		return b.withScopedPointer(ctx, fn)
	}
	opCtx, finish, admitErr := b.beginOperation(ctx)
	if admitErr != nil {
		return admitErr
	}
	defer finish()

	gate := b.operationGateChannel()
	if err := contextutil.TakeGate(opCtx, gate); err != nil {
		return err
	}
	defer func() { gate <- struct{}{} }()
	if err := opCtx.Err(); err != nil {
		return err
	}
	// Close can cancel the gate holder before it reaches this queued operation.
	if b.operations.Closed() {
		return errXTestBackendClosed
	}
	if contextutil.PersistentInput(opCtx) {
		if b.persistent.retired.Load() && kind != xTestReleaseHolds {
			return errXTestBackendClosed
		}
		defer b.persistent.begin(opCtx, b.conn)()
	}
	operationErr := fn(opCtx)
	if operationErr == nil && kind == xTestButtonTransition {
		// The checked transition already changed button ownership. The
		// caller needs that receipt to decide whether cleanup is needed.
		return nil
	}
	return errors.Join(operationErr, contextOutcome(opCtx))
}

func (b *XTestBackend) withScopedPointer(ctx context.Context, fn func(context.Context) error) error {
	pointer := b.scopedPointer
	if pointer.closed.Load() {
		return errXTestBackendClosed
	}
	gate := b.operationGateChannel()
	// Sequential callers can take an available gate without registering
	// for cancellation until they reach the actual transport operation.
	select {
	case <-gate:
	default:
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-pointer.closing:
			return context.Canceled
		case <-gate:
		}
	}
	defer func() { gate <- struct{}{} }()
	if pointer.closed.Load() {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := fn(ctx)
	if pointer.closed.Load() {
		return errors.Join(err, context.Canceled, contextOutcome(ctx))
	}
	return errors.Join(err, contextOutcome(ctx))
}

// keysymForName resolves named keys and alphanumerics. A zero result means the
// name is unknown. Printable punctuation is handled separately for input.
func keysymForName(name string) xproto.Keysym {
	if len(name) == 1 {
		c := name[0]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == ' ' {
			return xproto.Keysym(c)
		}
	}
	return namedX11Keysym(name)
}

func namedX11Keysym(name string) xproto.Keysym { //nolint:gocyclo // Declarative keysym alias mapping keeps constant cases allocation-free.
	switch name {
	case "space":
		return 0x20
	case "return", "enter":
		return 0xff0d
	case "tab":
		return 0xff09
	case "backspace":
		return 0xff08
	case "escape", "esc":
		return 0xff1b
	case "up":
		return 0xff52
	case "down":
		return 0xff54
	case "left":
		return 0xff51
	case "right":
		return 0xff53
	case "home":
		return 0xff50
	case "end":
		return 0xff57
	case "page_up", "pageup", "prior":
		return 0xff55
	case "page_down", "pagedown", "next":
		return 0xff56
	case "insert":
		return 0xff63
	case "delete":
		return 0xffff
	case "ctrl", "control", "control_l":
		return 0xffe3
	case "shift", "shift_l":
		return 0xffe1
	case "alt", "alt_l":
		return 0xffe9
	case "super", "meta", "logo", "win", "super_l":
		return 0xffeb
	case "f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9":
		return 0xffbe + xproto.Keysym(name[1]-'1')
	case "f10", "f11", "f12":
		return 0xffc7 + xproto.Keysym(name[2]-'0')
	}
	return 0
}

// isoLevel3ShiftKeysym is ISO_Level3_Shift, the keysym a layout assigns to the
// key that switches to its third level, usually the right Alt. It is a different
// keysym from modeSwitchKeysym even though both serve that role, and a layout may
// map either one.
const isoLevel3ShiftKeysym xproto.Keysym = 0xfe03

// modeSwitchKeysym is Mode_switch, the alternative keysym a layout may map to the
// key that reaches its third level.
const modeSwitchKeysym xproto.Keysym = 0xff7e

// levelModifierCapacity is the number of modifiers a keysym level can require:
// Shift plus the layout's Mode_switch key.
const levelModifierCapacity = 2

// levelModifiers returns the keycodes that must be held to produce a keysym
// found at the given level of the keyboard mapping.
//
// The cached levels are unshifted, Shift, AltGr and AltGr+Shift.
// Treating every level above the first as Shift produced a different
// character on any layout with a third level, so a Euro sign typed on a German
// layout sent Shift+key and delivered whatever Shift yields instead.
//
// That four-slot order is a convention, not a guarantee: the reply reports its own
// keysyms-per-keycode count and a map may hold more slots per keycode, in which
// case a slot beyond the third needs XKB group and level information to name its
// modifiers. Rather than guess a modifier for an unknown slot, a level this
// backend cannot express is reported as unsupported. XTEST can only send
// keycodes, so AltGr has to be applied by pressing the key the layout maps to the
// keysym that switches to it.
func (b *XTestBackend) levelModifiers(level int) ([]xproto.Keycode, error) {
	return b.levelModifiersInto(nil, level)
}

// levelModifiersInto appends levelModifiers' result to dst so a caller typing a
// whole string can reuse one buffer. dst must have room for
// levelModifierCapacity entries; a short one simply grows.
func (b *XTestBackend) levelModifiersInto(dst []xproto.Keycode, level int) ([]xproto.Keycode, error) {
	if level == 0 {
		return dst, nil
	}
	var shift, altGr bool
	switch level {
	case 1:
		shift = true
	case 2:
		altGr = true
	case 3:
		shift, altGr = true, true
	default:
		return dst, fmt.Errorf("input/xtest: keysym level %d needs keyboard-group information this backend does not have; it can only express unshifted, Shift, AltGr and AltGr+Shift", level)
	}
	if shift {
		kc, err := b.keycodeFor("shift")
		if err != nil {
			return dst, err
		}
		dst = append(dst, kc)
	}
	if altGr {
		kc, err := b.altGrKeycode()
		if err != nil {
			return dst, err
		}
		dst = append(dst, kc)
	}
	return dst, nil
}

// altGrKeycode returns the keycode this layout assigns to Mode_switch, or an
// error when the layout has none, in which case a level-three keysym cannot be
// typed and saying so is better than sending the wrong character.
func (b *XTestBackend) altGrKeycode() (xproto.Keycode, error) {
	mapping, err := b.ensureKeymap()
	if err != nil {
		return 0, err
	}
	// Layouts disagree on which keysym switches to the third level. Some map
	// ISO_Level3_Shift, some map Mode_switch, and the two are distinct keysyms, so
	// looking only for the first reported a layout that does have AltGr as having
	// none.
	if kl, ok := mapping[isoLevel3ShiftKeysym]; ok {
		return kl.keycode, nil
	}
	if kl, ok := mapping[modeSwitchKeysym]; ok {
		return kl.keycode, nil
	}
	return 0, fmt.Errorf("input/xtest: layout maps neither ISO_Level3_Shift nor Mode_switch, so keysyms behind AltGr cannot be typed")
}

// keycodeAndLevel looks up a symbol in the active layout. The level selects
// which modifiers must be held; see levelModifiers.
func (b *XTestBackend) keycodeAndLevel(sym xproto.Keysym) (xproto.Keycode, int, error) {
	mapping, err := b.ensureKeymap()
	if err != nil {
		return 0, 0, err
	}
	kl, ok := mapping[sym]
	if !ok {
		return 0, 0, fmt.Errorf("input/xtest: keysym 0x%x not found in keymap", sym)
	}
	return kl.keycode, int(kl.level), nil
}

func (b *XTestBackend) readKeyboardLayout() error {
	conn, live := b.conn.(*x11.XgbConnection)
	if !live {
		return nil
	}
	layout, err := conn.KeyboardLayout()
	// An explicit modifier makes the literal part of a chord. Track
	// our own holds during preflight and dispatch, leaving only externally
	// depressed modifiers (including separate CLI processes) in the snapshot.
	if layout.Map != nil {
		for _, m := range layout.Map.ModMap {
			if b.heldMods[xproto.Keycode(m.Keycode)] {
				layout.Depressed &^= byte(m.Mods)
			}
		}
	}
	b.layout = layout
	return err
}

func (b *XTestBackend) ensureKeymap() (map[xproto.Keysym]keycodeLevel, error) {
	b.keymapMu.Lock()
	defer b.keymapMu.Unlock()
	if b.keymap != nil {
		return b.keymap, nil
	}
	if err := b.readKeyboardLayout(); err != nil {
		return nil, err
	}
	if b.layout.Groups > 1 {
		if b.layout.MapErr != nil {
			return nil, fmt.Errorf("read XKB map for active layout: %w", b.layout.MapErr)
		}
		b.keymap = xkbGroupKeymap(b.layout.Map, b.layout.Group)
		return b.keymap, nil
	}
	first, last, ok := b.conn.KeyboardRange()
	if !ok {
		return nil, errors.New("input/xtest: missing X11 keyboard setup")
	}
	if last < first || int(last)-int(first) >= 255 {
		return nil, fmt.Errorf("input/xtest: invalid keyboard keycode range %d..%d", first, last)
	}
	count := byte(int(last) - int(first) + 1)
	km, err := b.conn.GetKeyboardMapping(first, count).Reply()
	if err != nil {
		// Deliberately not cached. The mapping is re-read on the next call so a
		// transient failure clears itself instead of leaving the backend unable to
		// name a single keycode for the rest of the process.
		return nil, fmt.Errorf("input/xtest: GetKeyboardMapping: %w", err)
	}
	if km == nil {
		return nil, errors.New("input/xtest: empty keyboard mapping reply")
	}
	kpk := int(km.KeysymsPerKeycode)
	if kpk <= 0 {
		return nil, fmt.Errorf("input/xtest: invalid keyboard mapping: keysyms_per_keycode=%d", kpk)
	}
	base := int(first)
	// Empty slots and repeated groups do not add entries. Allow a base
	// and shifted symbol per key initially, growing for richer layouts.
	m := make(map[xproto.Keysym]keycodeLevel, min(len(km.Keysyms), int(count)*2))
	for i, s := range km.Keysyms {
		if s == 0 {
			continue
		}
		level := coreKeyLevel(km.Keysyms, i, kpk)
		candidate := keycodeLevel{keycode: xproto.Keycode(base + i/kpk), level: level}
		// A keysym can appear at several levels and groups. Keeping whichever came
		// first reported a character as untypable when its first occurrence sits at a
		// level this backend cannot express, while a later one is directly
		// typable: a multi-group mapping puts the same symbol at a group-shifted level
		// first. Prefer an expressible level, and the lowest such one.
		if existing, exists := m[s]; exists && !preferKeycodeLevel(candidate, existing) {
			continue
		}
		m[s] = candidate
	}
	addLegacyCharacterAliases(m, km.Keysyms)
	b.keymap = m
	return m, nil
}

func xkbGroupKeymap(km *xkb.X11MapReply, group int) map[xproto.Keysym]keycodeLevel {
	mapping := make(map[xproto.Keysym]keycodeLevel, len(km.KeySyms)*2)
	symbols := addXKBGroupSymbols(mapping, nil, km, group, 0, 0)
	symbols = addXKBGroupSymbols(mapping, symbols, km, group, xkb.ModShift, 1)
	if altGr, mods := xkbGroupAltGr(km, group); mods != 0 {
		mapping[isoLevel3ShiftKeysym] = keycodeLevel{keycode: altGr}
		symbols = addXKBGroupSymbols(mapping, symbols, km, group, mods, 2)
		symbols = addXKBGroupSymbols(mapping, symbols, km, group, mods|xkb.ModShift, 3)
	}
	addLegacyCharacterAliases(mapping, symbols)
	return mapping
}

func xkbGroupAltGr(km *xkb.X11MapReply, group int) (xproto.Keycode, xkb.ModMask) {
	// Start with modifier assignments so an unmapped copy of the keysym
	// cannot hide a usable key. Mode_switch can change groups instead.
	for _, mod := range km.ModMap {
		index := int(mod.Keycode) - int(km.MinKeyCode)
		if mod.Mods == 0 || mod.Mods&xkb.ModShift != 0 || index < 0 || index >= len(km.KeySyms) {
			continue
		}
		sym, _ := xkbGroupSymbol(km.Types, km.KeySyms[index], group, 0)
		if sym == xkb.Keysym(isoLevel3ShiftKeysym) {
			return xproto.Keycode(mod.Keycode), mod.Mods
		}
	}
	return 0, 0
}

func addXKBGroupSymbols(mapping map[xproto.Keysym]keycodeLevel, symbols []xproto.Keysym, km *xkb.X11MapReply, group int, mods xkb.ModMask, level uint8) []xproto.Keysym {
	for index, key := range km.KeySyms {
		sym, _ := xkbGroupSymbol(km.Types, key, group, mods)
		if sym == xkb.KeyNoSymbol {
			continue
		}
		keysym := xproto.Keysym(sym)
		if _, exists := mapping[keysym]; !exists {
			mapping[keysym] = keycodeLevel{keycode: xproto.Keycode(km.MinKeyCode) + xproto.Keycode(index), level: level}
			symbols = append(symbols, keysym)
		}
	}
	return symbols
}

func addLegacyCharacterAliases(mapping map[xproto.Keysym]keycodeLevel, symbols []xproto.Keysym) {
	// Keep the server's original keysyms and also allow literal Unicode
	// lookups for characters exposed by a legacy keysym. On equal levels,
	// prefer the server's explicit Unicode mapping when it has one.
	for _, sym := range symbols {
		ch, ok := legacyX11Characters[sym]
		if !ok {
			continue
		}
		unicodeSym := literalKeysym(ch)
		candidate, present := mapping[sym]
		if !present {
			continue
		}
		if existing, exists := mapping[unicodeSym]; !exists || preferKeycodeLevel(candidate, existing) {
			mapping[unicodeSym] = candidate
		}
	}
}

// XKB pads the core mapping with the second group's first two symbols
// before the additional levels. A common single-layout row is q Q q Q
// at Greek_OMEGA at. Only fold levels in that repeated layout. Matching
// base letters alone can also occur with different AltGr groups.
func coreKeyLevel(symbols []xproto.Keysym, index, width int) uint8 {
	slot := index % width
	start := index - slot
	if width != 7 || (slot != 4 && slot != 5) || start+width > len(symbols) {
		return uint8(slot)
	}
	row := symbols[start : start+width]
	if row[0] != 0 && row[0] == row[2] && row[1] == row[3] && row[4] != 0 && row[4] == row[6] {
		return uint8(slot - 2)
	}
	return uint8(slot)
}

func (b *XTestBackend) keycodeFor(key string) (xproto.Keycode, error) {
	code, _, err := b.namedKeyLevel(key)
	return code, err
}

func xTestNamedKeysym(key string) xproto.Keysym {
	if sym := keysymForName(key); sym != 0 {
		return sym
	}
	if utf8.ValidString(key) && utf8.RuneCountInString(key) == 1 {
		r, _ := utf8.DecodeRuneInString(key)
		if unicode.IsPrint(r) {
			return literalKeysym(r)
		}
	}
	return 0
}

func (b *XTestBackend) namedKeyLevel(key string) (xproto.Keycode, int, error) {
	sym, err := requireXTestKeysym(key)
	if err != nil {
		return 0, 0, err
	}
	return b.keycodeAndLevel(sym)
}

// The keyboard map can change on an existing X11 connection. Keep one
// snapshot per keyboard operation, including its preflight and dispatch.
func (b *XTestBackend) refreshKeyboardMapping() {
	if _, live := b.conn.(*x11.XgbConnection); !live {
		return
	}
	b.keymapMu.Lock()
	b.keymap = nil
	b.keymapMu.Unlock()
	b.modifierMu.Lock()
	b.modCodes = nil
	b.modifierMu.Unlock()
}

func (b *XTestBackend) recordNamedHold(key string, code xproto.Keycode) {
	if b.heldNames == nil {
		b.heldNames = make(map[xproto.Keysym]xproto.Keycode)
	}
	b.heldNames[xTestNamedKeysym(key)] = code
}

// KeyDown presses and holds key through XTEST.
func (b *XTestBackend) KeyDown(ctx context.Context, key string) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		sym := xTestNamedKeysym(key)
		if b.heldNames[sym] != 0 {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/xtest: key %q is already held", key))
		}
		b.refreshKeyboardMapping()
		kc, level, err := b.namedKeyLevel(key)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		if level != 0 {
			return contextutil.InputNotDispatched(ctx, unsupportedError("xtest", "holding a logical key that needs layout modifiers"))
		}
		if isDetachedXTestHold(ctx) {
			return startXTestHold(ctx, b.display, sym, kc)
		}
		if b.modifierHeld(kc) || b.heldKeys[kc] {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/xtest: keycode %d is already held", kc))
		}
		if err := b.keyDownKC(kc); err != nil {
			// The X server may have applied the press despite a failed
			// acknowledgement. Do not retain ownership of a failed hold.
			return errors.Join(err, ctx.Err(), b.keyUpKC(kc))
		}
		b.markKeyHeld(kc)
		b.recordNamedHold(key, kc)
		return nil
	})
}

// KeyUp releases a previously held key.
func (b *XTestBackend) KeyUp(ctx context.Context, key string) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		sym, err := requireXTestKeysym(key)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		if isDetachedXTestHold(ctx) {
			return releaseXTestHold(ctx, b.display, sym)
		}
		kc := b.heldNames[sym]
		if kc == 0 {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/xtest: key %q not held", key))
		}
		if err := b.keyUpKC(kc); err != nil {
			return err
		}
		b.markKeyReleased(kc)
		return nil
	})
}

func requireXTestKeysym(key string) (xproto.Keysym, error) {
	if _, physical, err := evdevKey(key); physical {
		if err != nil {
			return 0, err
		}
		return 0, unsupportedError("xtest", "evdev keycodes on an X11 keyboard")
	}
	sym := xTestNamedKeysym(key)
	if sym == 0 {
		return 0, fmt.Errorf("input/xtest: unknown key %q", key)
	}
	return sym, nil
}

// ReleaseHeldInput releases explicit holds made on this connection.
func (b *XTestBackend) ReleaseHeldInput(ctx context.Context) error {
	return b.runOperation(ctx, xTestReleaseHolds, func(ctx context.Context) error {
		if b.persistent.active {
			return b.releasePersistentHolds(ctx)
		}
		var result error
		for code := range b.heldKeys {
			if err := b.keyUpKC(code); err != nil {
				result = errors.Join(result, err)
			} else {
				b.markKeyReleased(code)
			}
		}
		b.heldMu.Lock()
		for code := range b.heldMods {
			if err := b.keyUpKC(code); err != nil {
				result = errors.Join(result, err)
			} else {
				b.forgetKeyHold(code)
			}
		}
		b.heldMu.Unlock()
		for button := 1; button <= 3; button++ {
			if b.holdsButton(button) {
				if err := b.mouseButton(ctx, xproto.ButtonRelease, button); err != nil {
					result = errors.Join(result, err)
				} else {
					b.heldButtons &^= 1 << button
				}
			}
		}
		return result
	})
}

// Type sends text through XTEST using the input key syntax.
func (b *XTestBackend) Type(ctx context.Context, s string) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		if contextutil.KeyboardDispatchGuard(ctx) == nil {
			b.refreshKeyboardMapping()
			return b.typeContext(ctx, s)
		}
		return b.withExpectedKeyboardRecipient(ctx, s, (*XTestBackend).typeContext)
	})
}

// TypeLiteral sends text literally, without interpreting key syntax.
func (b *XTestBackend) TypeLiteral(ctx context.Context, s string) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		if contextutil.KeyboardDispatchGuard(ctx) == nil {
			b.refreshKeyboardMapping()
			return b.typeText(ctx, s)
		}
		return b.withExpectedKeyboardRecipient(ctx, s, (*XTestBackend).typeText)
	})
}

// PreflightLiteral resolves the current layout without emitting XTEST events.
func (b *XTestBackend) PreflightLiteral(ctx context.Context, s string) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		// Use a bounded setup round trip and a separate cache. The original
		// backend still owns any keys held under its original mapping.
		probe := &XTestBackend{heldKeys: b.heldKeys}
		b.heldMu.Lock()
		probe.heldMods = maps.Clone(b.heldMods)
		b.heldMu.Unlock()
		conn, err := b.openGuardedConnection(ctx, func(conn *x11.XgbConnection) error {
			probe.conn = conn
			_, err := probe.ensureKeymap()
			return err
		})
		if err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
		defer conn.Abort()
		return probe.validateTextKeysyms(ctx, s)
	})
}

func (b *XTestBackend) typeContext(ctx context.Context, s string) error { //nolint:gocyclo
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	actions, err := parseKeySendContext(ctx, s)
	if err != nil {
		return err
	}
	if err := b.validateKeySequence(ctx, actions); err != nil {
		return err
	}
	if err := contextutil.CheckKeyboardDispatch(ctx); err != nil {
		return err
	}
	for _, a := range actions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.text != "" {
			// The whole command has already passed keysym and held-state
			// validation. Keep direct literal/action entry points guarded.
			if err := b.typeValidatedText(ctx, a.text); err != nil {
				return err
			}
		} else if err := b.typeAction(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

func rejectHeldShortcutModifiers(modifiers []xproto.Keycode, heldKeys map[xproto.Keycode]bool) error {
	for _, mod := range modifiers {
		// A caller's existing modifier can be reused without releasing it.
		// A held ordinary key remapped to a modifier cannot be borrowed.
		if heldKeys[mod] {
			return fmt.Errorf("input/xtest: shortcut modifier keycode %d is already held as a key", mod)
		}
	}
	return nil
}

// validateKeySequence checks the complete command and simulates explicit holds
// before dispatch. A tap or literal must not release a key already held by it.
//
//nolint:gocyclo // Text, taps and owned press/release transitions have distinct validation.
func (b *XTestBackend) validateKeySequence(ctx context.Context, actions []keySend) error {
	b.heldMu.Lock()
	heldKeys := make(map[xproto.Keycode]bool, len(b.heldKeys))
	heldMods := make(map[xproto.Keycode]bool, len(b.heldMods))
	maps.Copy(heldKeys, b.heldKeys)
	maps.Copy(heldMods, b.heldMods)
	b.heldMu.Unlock()
	names := make(map[xproto.Keysym]xproto.Keycode, len(b.heldNames))
	maps.Copy(names, b.heldNames)
	var modifiers [4 + levelModifierCapacity]xproto.Keycode
	for _, action := range actions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if action.text != "" {
			if err := b.validateTextWithHolds(ctx, action.text, heldKeys, heldMods); err != nil {
				return err
			}
			continue
		}
		if action.key == "" {
			continue
		}
		code, required, err := b.namedKeyAction(action, modifiers[:0], names)
		if err != nil {
			return err
		}
		if err := rejectHeldShortcutModifiers(required, heldKeys); err != nil {
			return err
		}
		sym := xTestNamedKeysym(action.key)
		if action.up {
			delete(heldKeys, code)
			delete(heldMods, code)
			delete(names, sym)
			continue
		}
		if heldKeys[code] || heldMods[code] {
			return fmt.Errorf("input/xtest: keycode %d is already held", code)
		}
		if action.down {
			if b.modifierCodeSet()[code] {
				heldMods[code] = true
			} else {
				heldKeys[code] = true
			}
			names[sym] = code
		}
	}
	return nil
}

func (b *XTestBackend) namedKeyAction(action keySend, codes []xproto.Keycode, names map[xproto.Keysym]xproto.Keycode) (xproto.Keycode, []xproto.Keycode, error) {
	sym, err := requireXTestKeysym(action.key)
	if err != nil {
		return 0, nil, err
	}
	var kc xproto.Keycode
	var level int
	if action.up {
		kc = names[sym]
		if kc == 0 {
			return 0, nil, fmt.Errorf("input/xtest: key %q not held", action.key)
		}
	} else {
		if action.down && names[sym] != 0 {
			return 0, nil, fmt.Errorf("input/xtest: key %q is already held", action.key)
		}
		kc, level, err = b.keycodeAndLevel(sym)
	}
	if err != nil {
		return 0, nil, err
	}
	if action.down && level != 0 {
		return 0, nil, unsupportedError("xtest", "holding a logical key that needs layout modifiers")
	}
	codes, err = b.temporaryModifierKeycodes(codes, action.modifiers)
	if err != nil || action.up || level == 0 {
		return kc, codes, err
	}
	var layout [levelModifierCapacity]xproto.Keycode
	layoutCodes, err := b.levelModifiersInto(layout[:0], level)
	for _, code := range layoutCodes {
		if !slices.Contains(codes, code) {
			codes = append(codes, code)
		}
	}
	return kc, codes, err
}

func (b *XTestBackend) typeAction(ctx context.Context, a keySend) (err error) { //nolint:gocyclo // modifier and key state transitions are intentionally explicit
	if a.text != "" {
		return b.typeText(ctx, a.text)
	}
	if a.key == "" {
		return nil
	}
	var modifierCodes [4 + levelModifierCapacity]xproto.Keycode
	kc, modKeys, err := b.namedKeyAction(a, modifierCodes[:0], b.heldNames)
	if err != nil {
		return err
	}
	// Only the modifiers the caller is not already holding are pressed here, and
	// only those are released afterwards.
	modKeys = b.temporaryModifiers(modKeys)

	pressedMods := make([]xproto.Keycode, 0, len(modKeys))
	cleanupNeeded := true
	defer func() {
		if !cleanupNeeded {
			return
		}
		for i := len(pressedMods) - 1; i >= 0; i-- {
			err = errors.Join(err, b.keyUpKC(pressedMods[i]))
		}
	}()

	for _, modKey := range modKeys {
		if err := b.keyDownKC(modKey); err != nil {
			// The server may have delivered this temporary modifier
			// even if its acknowledgement failed. Release it before
			// unwinding previously applied modifiers.
			return errors.Join(err, ctx.Err(), b.keyUpKC(modKey))
		}
		pressedMods = append(pressedMods, modKey)
	}

	// Explicit syntax and KeyDown/KeyUp share ownership. Taps and temporary
	// modifiers belong to the current action and do not register a hold.
	switch {
	case a.up:
		if err := b.keyUpKC(kc); err != nil {
			return err
		}
		b.markKeyReleased(kc)
	case a.down:
		if err := b.keyDownKC(kc); err != nil {
			// Compensate for a possibly delivered explicit hold before
			// cleaning up this operation's temporary modifiers.
			return errors.Join(err, ctx.Err(), b.keyUpKC(kc))
		}
		b.markKeyHeld(kc)
		b.recordNamedHold(a.key, kc)
	default:
		if err := b.tapKey(ctx, kc); err != nil {
			return err
		}
	}

	for i := len(pressedMods) - 1; i >= 0; i-- {
		if err := b.keyUpKC(pressedMods[i]); err != nil {
			return err
		}
		pressedMods = pressedMods[:i]
	}
	cleanupNeeded = false
	return nil
}

// modifierCodeSet resolves the keycodes a combination can request for its
// modifiers, so a held modifier is recognised by keycode regardless of which
// name the caller pressed. The layout's Mode_switch key is included because
// levelModifiers applies it to reach keysyms behind AltGr, and an applied
// modifier this set did not know about would be pressed again on every
// character instead of being recognised as already held.
func (b *XTestBackend) modifierCodeSet() map[xproto.Keycode]bool {
	b.modifierMu.Lock()
	defer b.modifierMu.Unlock()
	if b.modCodes != nil {
		return b.modCodes
	}
	// A keymap that could not be read leaves the set unknowable rather than merely
	// incomplete, so nothing is cached and the next call re-reads it. Caching after
	// a failed read made every held modifier invisible for the rest of the process,
	// so a caller's Ctrl was pressed again on every character.
	if _, err := b.ensureKeymap(); err != nil {
		return nil
	}
	// A layout may genuinely map no key for one of these, so a missing modifier is
	// tolerated rather than treated as a failure to retry.
	names := modifierNames(modifiers{shift: true, ctrl: true, alt: true, super: true})
	set := make(map[xproto.Keycode]bool, len(names)+1)
	for _, name := range names {
		if kc, err := b.keycodeFor(name); err == nil {
			set[kc] = true
		}
	}
	// AltGr is optional for the same reason: plenty of layouts map no key to the
	// third level.
	if kc, err := b.altGrKeycode(); err == nil {
		set[kc] = true
	}
	b.modCodes = set
	return b.modCodes
}

// modifierHeld reports whether the caller is already holding this modifier.
func (b *XTestBackend) modifierHeld(kc xproto.Keycode) bool {
	if !b.modifierCodeSet()[kc] {
		return false
	}
	b.heldMu.Lock()
	defer b.heldMu.Unlock()
	return b.heldMods[kc]
}

func (b *XTestBackend) markKeyHeld(kc xproto.Keycode) {
	codes := b.modifierCodeSet()
	b.heldMu.Lock()
	defer b.heldMu.Unlock()
	if b.heldKeys[kc] || b.heldMods[kc] {
		return
	}
	if codes[kc] {
		if b.heldMods == nil {
			b.heldMods = make(map[xproto.Keycode]bool, len(codes))
		}
		b.heldMods[kc] = true
		return
	}
	if b.heldKeys == nil {
		b.heldKeys = make(map[xproto.Keycode]bool)
	}
	b.heldKeys[kc] = true
}

func (b *XTestBackend) markKeyReleased(kc xproto.Keycode) {
	b.heldMu.Lock()
	defer b.heldMu.Unlock()
	b.forgetKeyHold(kc)
}

func (b *XTestBackend) forgetKeyHold(kc xproto.Keycode) {
	delete(b.heldMods, kc)
	delete(b.heldKeys, kc)
	for name, code := range b.heldNames {
		if code == kc {
			delete(b.heldNames, name)
		}
	}
}

// temporaryModifiers returns the modifiers this operation must press, which is
// the requested set minus the ones the caller is already holding.
func (b *XTestBackend) temporaryModifiers(codes []xproto.Keycode) []xproto.Keycode {
	out := make([]xproto.Keycode, 0, len(codes))
	for _, kc := range codes {
		if !b.modifierHeld(kc) {
			out = append(out, kc)
		}
	}
	return out
}

func (b *XTestBackend) temporaryModifierKeycodes(out []xproto.Keycode, mod modifiers) ([]xproto.Keycode, error) {
	var names [4]string
	for _, key := range appendModifierNames(names[:0], mod) {
		kc, err := b.keycodeFor(key)
		if err != nil {
			return nil, err
		}
		out = append(out, kc)
	}
	return out, nil
}

// typeText types literal text character-by-character using the XTEST keysym
// mapping. Each character's keysym is looked up directly in the server's
// GetKeyboardMapping reply, and the modifiers that keysym's level requires are
// applied around it. This is layout-independent: the X server tells us which
// keysyms need which modifiers.
func literalKeysym(ch rune) xproto.Keysym {
	if ch <= 0xff || ch == '€' {
		return xproto.Keysym(ch)
	}
	// Non-Latin-1 Unicode characters use the X11 Unicode namespace.
	return 0x01000000 | xproto.Keysym(ch)
}

// Lock affects literal text, but never changes the identity of a named
// key or adds Shift to a shortcut. Check the actual XKB type before
// changing Shift: Lock need not invert every level of an alphabetic key.
func (b *XTestBackend) literalKey(ch rune, heldModifier bool) (xproto.Keycode, int, error) {
	code, level, err := b.keycodeAndLevel(literalKeysym(ch))
	if err != nil || b.layout.Locked&xproto.ModMaskLock == 0 || heldModifier || b.layout.Depressed != 0 {
		return code, level, err
	}
	if b.layout.MapErr != nil {
		return 0, 0, fmt.Errorf("read locked XKB map: %w", b.layout.MapErr)
	}
	mods := xkb.ModMask(b.layout.Locked)
	if level >= 2 {
		alt, err := b.altGrKeycode()
		if err != nil {
			return 0, 0, err
		}
		for _, m := range b.layout.Map.ModMap {
			if m.Keycode == xkb.Keycode(alt) {
				mods |= m.Mods
			}
		}
	}
	for _, candidate := range [2]int{level, level ^ 1} {
		if lockedKeyMatches(b.layout.Map, code, b.layout.Group, mods|xkb.ModMask(candidate&xproto.ModMaskShift), ch) {
			return code, candidate, nil
		}
	}
	return 0, 0, unsupportedError("xtest", "literal character unavailable with XKB Lock active")
}

func lockedKeyMatches(km *xkb.X11MapReply, code xproto.Keycode, group int, mods xkb.ModMask, ch rune) bool {
	index := int(code) - int(km.MinKeyCode)
	if index < 0 || index >= len(km.KeySyms) {
		return false
	}
	sym, consumed := xkbGroupSymbol(km.Types, km.KeySyms[index], group, mods)
	// Clients may capitalize a lowercase symbol when Lock is unconsumed.
	return (consumed&xproto.ModMaskLock != 0 || !unicode.IsLower(ch)) && xkb.KeysymToUTF32(sym) == ch
}

func xkbGroupSymbol(types []xkb.X11KeyType, key xkb.X11KeySymMap, group int, mods xkb.ModMask) (xkb.Keysym, xkb.ModMask) {
	if key.NumGroups == 1 {
		group = 0
	}
	// The parsed map does not expose the per-key wrap/clamp/redirect policy.
	// Skip sparse multi-group keys rather than guessing their symbol.
	if group >= key.NumGroups || int(key.TypeIndex[group]) >= len(types) {
		return xkb.KeyNoSymbol, 0
	}
	typ := types[key.TypeIndex[group]]
	level := 0
	consumed := typ.Mods
	for _, entry := range typ.Entries {
		if entry.Mods == mods&typ.Mods {
			level = int(entry.Level)
			consumed &^= entry.Preserve
			break
		}
	}
	i := group*key.Width + level
	if level >= key.Width || i >= len(key.Syms) {
		return xkb.KeyNoSymbol, 0
	}
	return key.Syms[i], consumed
}

func (b *XTestBackend) validateTextKeysyms(ctx context.Context, s string) error {
	b.heldMu.Lock()
	defer b.heldMu.Unlock()
	return b.validateTextWithHolds(ctx, s, b.heldKeys, b.heldMods)
}

func (b *XTestBackend) validateTextWithHolds(ctx context.Context, s string, heldKeys, heldMods map[xproto.Keycode]bool) error {
	var scratch [levelModifierCapacity]xproto.Keycode
	for _, ch := range s {
		if err := ctx.Err(); err != nil {
			return err
		}
		code, level, err := b.literalKey(ch, len(heldMods) != 0)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/xtest: typeText character %q: %w", string(ch), err))
		}
		if heldKeys[code] || heldMods[code] {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/xtest: text keycode %d is already held", code))
		}
		required, err := b.levelModifiersInto(scratch[:0], level)
		if err != nil {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/xtest: typeText character %q: %w", string(ch), err))
		}
		if err := rejectHeldShortcutModifiers(required, heldKeys); err != nil {
			return contextutil.InputNotDispatched(ctx, err)
		}
	}
	return nil
}

func (b *XTestBackend) typeText(ctx context.Context, s string) error {
	ctx = contextutil.Default(ctx)
	if err := b.validateTextKeysyms(ctx, s); err != nil {
		return err
	}
	if err := contextutil.CheckKeyboardDispatch(ctx); err != nil {
		return err
	}
	return b.typeValidatedText(ctx, s)
}

// typeValidatedText emits a literal after the caller has checked its whole
// logical command. Only typeContext's batch preflight and typeText call it.
func (b *XTestBackend) typeValidatedText(ctx context.Context, s string) error {
	// One buffer for the whole string, so a long literal does not allocate a
	// modifier slice per character.
	scratch := make([]xproto.Keycode, 0, levelModifierCapacity)
	for _, ch := range s {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := b.typeTextRune(ctx, ch, scratch[:0]); err != nil {
			return err
		}
	}
	return nil
}

func (b *XTestBackend) typeTextRune(ctx context.Context, ch rune, scratch []xproto.Keycode) (err error) {
	kc, level, err := b.literalKey(ch, len(b.heldMods) != 0)
	if err != nil {
		return fmt.Errorf("input/xtest: typeText character %q: %w", string(ch), err)
	}
	if level == 0 {
		return b.tapKey(ctx, kc)
	}
	required, err := b.levelModifiersInto(scratch, level)
	if err != nil {
		return fmt.Errorf("input/xtest: typeText character %q: %w", string(ch), err)
	}
	// Only the modifiers the caller is not already holding are applied here, and
	// only those are released afterwards.
	pressed := make([]xproto.Keycode, 0, len(required))
	// releaseApplied drains what has been pressed, so calling it from an error
	// path and again from the deferred cleanup cannot release a modifier twice.
	releaseApplied := func(join error) error {
		var cleanupErr error
		for i := len(pressed) - 1; i >= 0; i-- {
			cleanupErr = errors.Join(cleanupErr, b.keyUpKC(pressed[i]))
		}
		pressed = pressed[:0]
		return errors.Join(join, cleanupErr)
	}
	for _, mod := range required {
		if b.modifierHeld(mod) {
			continue
		}
		if keyErr := b.keyDownKC(mod); keyErr != nil {
			return releaseApplied(errors.Join(keyErr, ctx.Err(), b.keyUpKC(mod)))
		}
		pressed = append(pressed, mod)
	}

	defer func() {
		if len(pressed) > 0 {
			err = releaseApplied(err)
		}
	}()
	return b.tapKey(ctx, kc)
}

// tapKey always releases before the caller unwinds temporary modifiers.
// Without keyboard pacing the release can accompany the press on the wire.
func (b *XTestBackend) tapKey(ctx context.Context, kc xproto.Keycode) error {
	if err := contextOutcome(ctx); err != nil {
		return err
	}
	if b.delay == 0 {
		if conn, ok := b.conn.(*x11.XgbConnection); ok {
			press, release := b.checkedTap(conn, xproto.KeyPress, xproto.KeyRelease, byte(kc))
			if release != nil {
				return errors.Join(press, release, b.keyUpKC(kc), contextOutcome(ctx))
			}
			return errors.Join(press, contextOutcome(ctx))
		}
	}
	if err := b.keyDownKC(kc); err != nil {
		return errors.Join(err, ctx.Err(), b.keyUpKC(kc))
	}
	if err := sleepContext(ctx, b.delay); err != nil {
		if upErr := b.keyUpKC(kc); upErr != nil {
			return errors.Join(err, upErr)
		}
		return err
	}
	if err := b.keyUpKC(kc); err != nil {
		return errors.Join(err, b.keyUpKC(kc))
	}
	return nil
}

func (b *XTestBackend) checkedTap(conn x11.Connection, pressType, releaseType, detail byte) (error, error) {
	if real, ok := conn.(*x11.XgbConnection); ok {
		if used, press, release := real.TryInputTapChecked(b.root, pressType, releaseType, detail); used {
			if release != nil && b.persistent.active {
				b.persistent.record(pressType, detail, true)
			}
			return press, release
		}
	}
	// Keep both halves checked, using one round trip for an unpaced tap.
	press := conn.FakeInputChecked(pressType, detail, xproto.TimeCurrentTime, b.root, 0, 0, 0)
	release := conn.FakeInputChecked(releaseType, detail, xproto.TimeCurrentTime, b.root, 0, 0, 0)
	conn.Sync()
	pressErr, releaseErr := press.Check(), release.Check()
	if releaseErr != nil && b.persistent.active {
		b.persistent.record(pressType, detail, true)
	}
	return pressErr, releaseErr
}

func (b *XTestBackend) keyDownKC(kc xproto.Keycode) error {
	return b.sendEvent(xproto.KeyPress, byte(kc), 0, 0)
}

func (b *XTestBackend) keyUpKC(kc xproto.Keycode) error {
	return b.sendEvent(xproto.KeyRelease, byte(kc), 0, 0)
}

// ValidatePointerTarget checks whether the XTEST wire format can represent
// the destination without sending input to the X server.
func (b *XTestBackend) ValidatePointerTarget(ctx context.Context, x, y int) error {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if b == nil || b.conn == nil {
		return unsupportedError("input/xtest", "pointer backend unavailable")
	}
	if b.operations.Closed() {
		return errXTestBackendClosed
	}
	return validateXTestCoordinates(x, y)
}

// validateRootTarget rejects coordinates X11 would clamp to the root edge.
// The caller holds the X11 operation lock.
func (b *XTestBackend) validateRootTarget(x, y int) error {
	if err := validateXTestCoordinates(x, y); err != nil {
		return err
	}
	geometry, err := b.conn.GetGeometry(xproto.Drawable(b.root)).Reply()
	if err != nil {
		return err
	}
	if geometry == nil || x < 0 || y < 0 || x >= int(geometry.Width) || y >= int(geometry.Height) {
		return fmt.Errorf("input/xtest: coordinates (%d,%d) are outside the X11 root", x, y)
	}
	return nil
}

func validateXTestCoordinates(x, y int) error {
	if x < -1<<15 || x > 1<<15-1 || y < -1<<15 || y > 1<<15-1 {
		return fmt.Errorf("input/xtest: coordinates (%d,%d) exceed X11 int16 range", x, y)
	}
	return nil
}

// MouseMove moves the pointer to absolute coordinates x and y.
func (b *XTestBackend) MouseMove(ctx context.Context, x, y int) error {
	if b != nil && b.scopedPointer != nil && b.scopedPointer.move {
		return b.withQueryOperation(ctx, func(ctx context.Context) error {
			if err := validateXTestCoordinates(x, y); err != nil {
				return err
			}
			if b.serialPointer == nil {
				return errXTestBackendClosed
			}
			if err := b.serialPointer.Move(ctx, int16(x), int16(y)); err != nil {
				b.closeSerialPointer()
				return err
			}
			return nil
		})
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.mouseMove(ctx, x, y, true)
	})
}

// TryMoveAndReadPointer combines adjacent move and location commands on a
// scoped X11 connection with a shared cancellation lifetime. When handled is
// false, the caller can perform the two ordinary operations separately.
func (b *XTestBackend) TryMoveAndReadPointer(ctx context.Context, x, y int) (rootX, rootY int, handled bool, err error) {
	if b == nil || b.scopedPointer == nil || !b.scopedPointer.move || !b.scopedPointer.query ||
		!contextutil.ReusesSerialOperationDeadline(ctx) {
		return 0, 0, false, nil
	}
	err = b.withScopedPointer(ctx, func(ctx context.Context) error {
		if coordinateErr := validateXTestCoordinates(x, y); coordinateErr != nil {
			return coordinateErr
		}
		if b.serialPointer == nil {
			return errXTestBackendClosed
		}
		var queryErr error
		rootX, rootY, queryErr = b.serialPointer.MoveAndRead(ctx, int16(x), int16(y))
		if queryErr != nil {
			b.closeSerialPointer()
		}
		return queryErr
	})
	if err != nil {
		return 0, 0, true, err
	}
	return rootX, rootY, true, nil
}

func (b *XTestBackend) mouseMove(ctx context.Context, x, y int, allowSerial bool) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateXTestCoordinates(x, y); err != nil {
		return contextutil.InputNotDispatched(ctx, err)
	}
	if allowSerial {
		b.prepareSerialPointer(ctx)
		if b.serialPointer != nil {
			if err := b.serialPointer.EnsureXTest(ctx); err == nil {
				err := b.serialPointer.Move(ctx, int16(x), int16(y))
				if err != nil {
					b.closeSerialPointer()
				}
				return err
			}
			// Extension setup failed before any motion was sent.
			b.closeSerialPointer()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return b.sendEvent(xproto.MotionNotify, 0, int16(x), int16(y))
}

func (b *XTestBackend) sendEvent(eventType, detail byte, x, y int16) (err error) {
	if b.persistent.active {
		defer func() { b.persistent.record(eventType, detail, err == nil) }()
	}
	if conn, ok := b.conn.(*x11.XgbConnection); ok {
		return conn.SendInputChecked(b.root, eventType, detail, x, y)
	}
	return b.conn.FakeInputChecked(eventType, detail, xproto.TimeCurrentTime, b.root, x, y, 0).Check()
}

// MouseClick moves to x and y and clicks button.
func (b *XTestBackend) MouseClick(ctx context.Context, x, y, button int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateMouseButton("input/xtest", button); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.mouseClick(ctx, x, y, button)
	})
}

func (b *XTestBackend) mouseClick(ctx context.Context, x, y, button int) error {
	if b.holdsButton(button) {
		return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/xtest: %w", ErrButtonAlreadyHeld))
	}
	if err := b.mouseMove(ctx, x, y, false); err != nil {
		return err
	}
	return b.pressAndRelease(ctx, button)
}

// MouseClickCurrent clicks without sending a pointer motion event.
func (b *XTestBackend) MouseClickCurrent(ctx context.Context, button int) error {
	if err := validateMouseButton("input/xtest", button); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.pressAndRelease(ctx, button)
	})
}

// MouseClickWindow checks that the destination is inside the target window's
// X11 input tree before moving and again before pressing. check revalidates
// the caller's target and geometry before each check. X11 observation and
// dispatch are separate requests. A core or XI2 grab can route the press
// away from the observed target; successful XTEST dispatch does not confirm
// recipient delivery.
func (b *XTestBackend) MouseClickWindow(ctx context.Context, id string, x, y, button int, check func(context.Context) error) error {
	target, err := strconv.ParseUint(id, 10, 32)
	if err != nil || target == 0 || x < 0 || y < 0 || x > 32767 || y > 32767 || check == nil {
		return fmt.Errorf("input/xtest: invalid window click target %q at %d,%d", id, x, y)
	}
	if err := validateMouseButton("input/xtest", button); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		if b.holdsButton(button) {
			return fmt.Errorf("input/xtest: %w", ErrButtonAlreadyHeld)
		}
		if err := check(ctx); err != nil {
			return err
		}
		if err := b.checkPointWindow(ctx, xproto.Window(target), int16(x), int16(y)); err != nil {
			return err
		}
		if err := b.mouseMove(ctx, x, y, false); err != nil {
			return err
		}
		if err := check(ctx); err != nil {
			return err
		}
		if err := b.checkPointerWindow(ctx, xproto.Window(target), x, y); err != nil {
			return err
		}
		return b.pressAndRelease(ctx, button)
	})
}

func (b *XTestBackend) checkPointerWindow(ctx context.Context, target xproto.Window, x, y int) error {
	reached, err := b.reachesWindow(ctx, target, func(current xproto.Window) (xproto.Window, error) {
		pointer, err := b.conn.QueryPointer(current).Reply()
		if err != nil || pointer == nil || !pointer.SameScreen || int(pointer.RootX) != x || int(pointer.RootY) != y {
			return xproto.WindowNone, fmt.Errorf("input/xtest: pointer destination changed before press: %w", errors.Join(ErrNotSupported, err))
		}
		return pointer.Child, nil
	})
	if err != nil {
		return err
	}
	if !reached {
		return fmt.Errorf("input/xtest: pointer is outside target window %d before press: %w", target, ErrNotSupported)
	}
	return nil
}

func (b *XTestBackend) checkPointWindow(ctx context.Context, target xproto.Window, x, y int16) error {
	reached, err := b.reachesWindow(ctx, target, func(current xproto.Window) (xproto.Window, error) {
		reply, err := b.conn.TranslateCoordinates(b.root, current, x, y).Reply()
		if err != nil || reply == nil || !reply.SameScreen {
			return xproto.WindowNone, err
		}
		return reply.Child, nil
	})
	if err != nil {
		return err
	}
	if !reached {
		return fmt.Errorf("input/xtest: point (%d,%d) does not reach target window %d: %w", x, y, target, ErrNotSupported)
	}
	return nil
}

// reachesWindow follows one provider-reported child at a time. The same
// bound applies to the initial point lookup and the post-move pointer check.
func (b *XTestBackend) reachesWindow(ctx context.Context, target xproto.Window, childAt func(xproto.Window) (xproto.Window, error)) (bool, error) {
	current := b.root
	for range 64 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		child, err := childAt(current)
		if err != nil {
			return false, err
		}
		if child == xproto.WindowNone || child == current {
			break
		}
		if child == target {
			return true, nil
		}
		current = child
	}
	return false, nil
}

func (b *XTestBackend) pressAndRelease(ctx context.Context, button int) error {
	if b.holdsButton(button) {
		return fmt.Errorf("input/xtest: %w", ErrButtonAlreadyHeld)
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	// Once admitted a click must release even if its press is canceled.
	press, release := b.checkedTap(b.conn, xproto.ButtonPress, xproto.ButtonRelease, byte(button))
	if press != nil {
		return errors.Join(press, contextutil.ErrorWithCause(ctx), release)
	}
	return errors.Join(press, contextOutcome(ctx), release)
}

// MouseDown presses button.
func (b *XTestBackend) MouseDown(ctx context.Context, button int) error {
	return b.mouseDown(ctx, button, false, 0, 0)
}

// MouseDownAt moves and presses within one operation. An existing hold
// prevents both the motion and the press.
func (b *XTestBackend) MouseDownAt(ctx context.Context, x, y, button int) error {
	return b.mouseDown(ctx, button, true, x, y)
}

func (b *XTestBackend) mouseDown(ctx context.Context, button int, move bool, x, y int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateMouseButton("input/xtest", button); err != nil {
		return err
	}
	return b.runOperation(ctx, xTestButtonTransition, func(ctx context.Context) error {
		if b.holdsButton(button) {
			return contextutil.InputNotDispatched(ctx, fmt.Errorf("input/xtest: %w", ErrButtonAlreadyHeld))
		}
		if move {
			if err := b.mouseMove(ctx, x, y, false); err != nil {
				return err
			}
		}
		return b.pressMouseButton(ctx, button)
	})
}

func (b *XTestBackend) pressMouseButton(ctx context.Context, button int) error {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if err := b.dispatchMouseButton(xproto.ButtonPress, button); err != nil {
		// The server may have received this press. Release only after an
		// attempted dispatch and preserve both transport results.
		return errors.Join(err, contextutil.ErrorWithCause(ctx), b.dispatchMouseButton(xproto.ButtonRelease, button))
	}
	b.heldButtons |= 1 << button
	return nil
}

func (b *XTestBackend) holdsButton(button int) bool {
	return b.heldButtons&(1<<button) != 0
}

func (b *XTestBackend) mouseButton(ctx context.Context, eventType byte, button int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.dispatchMouseButton(eventType, button)
}

func (b *XTestBackend) dispatchMouseButton(eventType byte, button int) error {
	return b.sendEvent(eventType, byte(button), 0, 0)
}

// MouseUp releases button.
func (b *XTestBackend) MouseUp(ctx context.Context, button int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateMouseButton("input/xtest", button); err != nil {
		return err
	}
	return b.runOperation(ctx, xTestButtonTransition, func(ctx context.Context) error {
		if contextutil.PersistentInput(ctx) && !b.holdsButton(button) {
			return contextutil.InputNotDispatched(ctx, errors.New("input/xtest: button is not held by this input session"))
		}
		if err := b.mouseButton(ctx, xproto.ButtonRelease, button); err != nil {
			return err
		}
		b.heldButtons &^= 1 << button
		return nil
	})
}

// ScrollUp scrolls the mouse wheel up by the given number of notches.
// X11 scroll is button 4 (up) / 5 (down).
func (b *XTestBackend) ScrollUp(ctx context.Context, clicks int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.scroll(ctx, 4, clicks)
	})
}

// ScrollDown scrolls the mouse wheel down by the given number of notches.
func (b *XTestBackend) ScrollDown(ctx context.Context, clicks int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.scroll(ctx, 5, clicks)
	})
}

// ScrollLeft scrolls the mouse wheel left by the given number of notches.
// X11 scroll is button 6 (left) / 7 (right).
func (b *XTestBackend) ScrollLeft(ctx context.Context, clicks int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.scroll(ctx, 6, clicks)
	})
}

// ScrollRight scrolls the mouse wheel right by the given number of notches.
func (b *XTestBackend) ScrollRight(ctx context.Context, clicks int) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateScrollClicks(clicks); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.scroll(ctx, 7, clicks)
	})
}

func (b *XTestBackend) scroll(ctx context.Context, button, clicks int) error {
	for i := 0; i < clicks; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		pressErr, releaseErr := b.checkedTap(b.conn, xproto.ButtonPress, xproto.ButtonRelease, byte(button))
		if releaseErr != nil {
			// The press may already have reached the server. A failed release
			// must not silently strand a held wheel button, even when the
			// caller's context was canceled during the operation. Retry cleanup
			// with a separate short deadline and preserve both errors.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
			cleanupErr := b.mouseButton(cleanupCtx, xproto.ButtonRelease, button)
			cancel()
			return errors.Join(pressErr, releaseErr, cleanupErr)
		}
		if pressErr != nil {
			return pressErr
		}
	}
	return nil
}

// PointerLocation returns the pointer coordinates from XTEST.
func (b *XTestBackend) PointerLocation(ctx context.Context) (int, int, error) {
	var x, y int
	err := b.withQueryOperation(ctx, func(ctx context.Context) error {
		b.prepareSerialPointer(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		x, y, _, err = b.queryPointer(ctx, true)
		if errors.Is(err, errEmptyPointerReply) {
			return err
		}
		if err != nil {
			return fmt.Errorf("input/xtest: query pointer: %w", err)
		}
		return nil
	})
	if err != nil {
		// Coordinates captured by a completed X11 reply must not escape an
		// operation whose caller has since canceled or otherwise failed.
		return 0, 0, err
	}
	return x, y, nil
}

func (b *XTestBackend) queryPointer(ctx context.Context, callerWrite bool) (int, int, bool, error) {
	if b.serialPointer != nil {
		x, y, sameScreen, err := b.serialPointer.Read(ctx)
		if err != nil {
			b.closeSerialPointer()
		}
		return x, y, sameScreen, err
	}
	if b.conn == nil {
		return 0, 0, false, errors.New("pointer query connection is unavailable")
	}
	var cookie x11.QueryPointerCookie
	if connection, ok := b.conn.(*x11.XgbConnection); callerWrite && ok {
		if x, y, same, used, err := connection.ReadInlinePointer(ctx, b.root); used {
			return x, y, same, err
		}
		cookie = connection.QueryPointerCallerWrite(b.root)
	} else {
		cookie = b.conn.QueryPointer(b.root)
	}
	reply, err := cookie.Reply()
	if err != nil {
		return 0, 0, false, err
	}
	if reply == nil {
		return 0, 0, false, errEmptyPointerReply
	}
	return int(reply.RootX), int(reply.RootY), reply.SameScreen, nil
}

func (b *XTestBackend) prepareSerialPointer(ctx context.Context) {
	if b.openSerialPointer == nil {
		return
	}
	if !b.pointerOperationSeen {
		b.pointerOperationSeen = true
		return
	}
	b.serialPointer, _ = b.openSerialPointer(ctx)
	b.openSerialPointer = nil
}

func (b *XTestBackend) closeSerialPointer() {
	if b.serialPointer != nil {
		_ = b.serialPointer.Close()
		b.serialPointer = nil
	}
}

// Sync waits for the X server to process earlier requests on this connection.
func (b *XTestBackend) Sync(ctx context.Context) error {
	return b.withOperation(ctx, func(ctx context.Context) error {
		return b.conn.SyncContext(ctx)
	})
}

// Close releases the X11 connection.
func (b *XTestBackend) Close() error {
	if b == nil {
		return nil
	}
	return b.operations.Close(func() error {
		if pointer := b.scopedPointer; pointer != nil {
			pointer.closed.Store(true)
			close(pointer.closing)
			gate := b.operationGateChannel()
			select {
			case <-gate:
			default:
				// Wake an operation that still owns the transport before
				// waiting for it to release the gate.
				pointer.pointer.Interrupt()
				<-gate
			}
			defer func() { gate <- struct{}{} }()
		}
		b.closeSerialPointer()
		if b.conn != nil {
			b.conn.Close()
		}
		return nil
	})
}

// maxTypableLevel is the highest keysym level levelModifiers can name: unshifted,
// Shift, AltGr and AltGr+Shift.
const maxTypableLevel = 3

// preferKeycodeLevel reports whether candidate describes the keysym's placement
// better than existing does.
func preferKeycodeLevel(candidate, existing keycodeLevel) bool {
	candidateTypable := candidate.level <= maxTypableLevel
	existingTypable := existing.level <= maxTypableLevel
	if candidateTypable != existingTypable {
		return candidateTypable
	}
	return candidate.level < existing.level
}

// ObservePointer reports signed X11 root pixels when the pointer is on this root.
func (b *XTestBackend) ObservePointer(ctx context.Context) (PointerObservation, error) {
	var result PointerObservation
	err := b.withQueryOperation(ctx, func(ctx context.Context) error {
		x, y, sameScreen, err := b.queryPointer(ctx, true)
		if errors.Is(err, errEmptyPointerReply) {
			return unsupportedError("input/xtest", "pointer observation on this root")
		}
		if err != nil {
			return err
		}
		if !sameScreen {
			return unsupportedError("input/xtest", "pointer observation on this root")
		}
		result = PointerObservation{X: x, Y: y, CoordinateSpace: CoordinateSpaceInfo{Kind: PointerCoordinateSpaceRootPixels, ScaleX: 1, ScaleY: 1}, Provider: "x11-root", ObservedAt: time.Now().UTC()}
		return nil
	})
	if err != nil {
		return PointerObservation{}, err
	}
	return result, nil
}

func (b *XTestBackend) keyboardPacing() time.Duration {
	if b == nil {
		return 0
	}
	return b.delay
}

// MouseMoveBy submits a native relative XTEST motion event.
func (b *XTestBackend) MouseMoveBy(ctx context.Context, dx, dy int) error {
	if err := validateXTestCoordinates(dx, dy); err != nil {
		return err
	}
	return b.withOperation(ctx, func(ctx context.Context) error {
		x, y, sameScreen, err := b.queryPointer(ctx, false)
		if err != nil {
			return err
		}
		if !sameScreen {
			return fmt.Errorf("input/xtest: pointer is outside the selected X11 root")
		}
		if err := b.validateRootTarget(x+dx, y+dy); err != nil {
			return err
		}
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		return b.sendEvent(xproto.MotionNotify, 1, int16(dx), int16(dy))
	})
}
