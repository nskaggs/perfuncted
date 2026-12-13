package input

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

func (b *x11Observer) stateConnection(ctx context.Context) (*xgb.Conn, func(), error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("%w: nil context", ErrInvalidStateQuery)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, ctxErr
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, nil, ErrObservationRevoked
	}
	conn := b.stateStartup
	b.stateStartup = nil
	b.mu.Unlock()
	if conn == nil {
		var err error
		conn, err = openX11State(ctx, b.display)
		if err != nil {
			return nil, nil, err
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		conn.Close()
		return nil, nil, ctxErr
	}
	stopCancel := context.AfterFunc(ctx, conn.Abort)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		stopCancel()
		conn.Abort()
		return nil, nil, ErrObservationRevoked
	}
	if b.stateConns == nil {
		b.stateConns = make(map[*xgb.Conn]struct{})
	}
	b.stateConns[conn] = struct{}{}
	b.mu.Unlock()
	return conn, func() {
		gracefulClose := stopCancel() && ctx.Err() == nil
		if gracefulClose {
			conn.Close()
		} else {
			conn.Abort()
		}
		b.mu.Lock()
		delete(b.stateConns, conn)
		b.mu.Unlock()
	}, nil
}

func (b *x11Observer) stateQueryError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return ErrObservationRevoked
	}
	if errors.Is(err, ErrObservationUnsupported) || errors.Is(err, ErrObservationUnavailable) || errors.Is(err, ErrObservationDenied) {
		return err
	}
	var access xproto.AccessError
	if errors.As(err, &access) {
		return fmt.Errorf("%w: X11 state query: %w", ErrObservationDenied, err)
	}
	return fmt.Errorf("%w: X11 state query: %w", ErrObservationUnavailable, err)
}

func (b *x11Observer) finishStateQuery(ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return ErrObservationRevoked
	}
	return nil
}

func (b *x11Observer) KeyState(ctx context.Context, name string) (StateObservation, error) {
	canonical, symbols, err := normalizeStateKey(name)
	if err != nil {
		return StateObservation{}, err
	}
	conn, closeConn, err := b.stateConnection(ctx)
	if err != nil {
		return StateObservation{}, err
	}
	defer closeConn()
	keys, err := stateKeycodeRange(conn)
	if err != nil {
		return StateObservation{}, b.stateQueryError(ctx, err)
	}
	mapping, bitmap := xproto.QueryKeyboardState(conn, keys.first, keys.count)
	keyboard, err := keys.read(mapping)
	if err != nil {
		return StateObservation{}, b.stateQueryError(ctx, err)
	}
	codes := keyboard.keycodes(symbols)
	if len(codes) == 0 {
		return StateObservation{}, b.stateQueryError(ctx, ErrObservationUnsupported)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return StateObservation{}, ctxErr
	}
	reply, err := bitmap.Reply()
	if err != nil {
		return StateObservation{}, b.stateQueryError(ctx, err)
	}
	if reply == nil {
		return StateObservation{}, ErrObservationUnavailable
	}
	if err := b.finishStateQuery(ctx); err != nil {
		return StateObservation{}, err
	}
	pressed := false
	for _, code := range codes {
		index := int(code) / 8
		if index >= len(reply.Keys) {
			return StateObservation{}, ErrObservationUnavailable
		}
		pressed = pressed || reply.Keys[index]&(1<<uint(code%8)) != 0
	}
	state := StateReleased
	if pressed {
		state = StatePressed
	}
	return StateObservation{
		Kind: "key", Name: canonical, State: state, Provider: "x11-core",
		Provenance: "unknown", ObservedAt: time.Now().UTC(),
	}, nil
}

func (b *x11Observer) LockState(ctx context.Context, name string) (StateObservation, error) {
	canonical, keysym, err := normalizeLockStateName(name)
	if err != nil {
		return StateObservation{}, err
	}
	conn, closeConn, err := b.stateConnection(ctx)
	if err != nil {
		return StateObservation{}, err
	}
	defer closeConn()
	keys, err := stateKeycodeRange(conn)
	if err != nil {
		return StateObservation{}, b.stateQueryError(ctx, err)
	}
	screen, ok := x11.DefaultRootGeometry(conn)
	if !ok {
		return StateObservation{}, ErrObservationUnavailable
	}
	mapping, modifiers, pointer := xproto.QueryLockState(conn, keys.first, keys.count, screen.Root)
	keyboard, err := keys.read(mapping)
	if err != nil {
		return StateObservation{}, b.stateQueryError(ctx, err)
	}
	mask, err := x11LockModifierMask(keyboard, modifiers, canonical, keysym)
	if err != nil {
		return StateObservation{}, b.stateQueryError(ctx, err)
	}
	reply, err := pointer.Reply()
	if err != nil {
		return StateObservation{}, b.stateQueryError(ctx, err)
	}
	if reply == nil {
		return StateObservation{}, ErrObservationUnavailable
	}
	if err := b.finishStateQuery(ctx); err != nil {
		return StateObservation{}, err
	}
	state := StateDisabled
	if reply.Mask&mask != 0 {
		state = StateEnabled
	}
	return StateObservation{
		Kind: "lock", Name: canonical, State: state, Provider: "x11-core",
		Provenance: "unknown", ObservedAt: time.Now().UTC(),
	}, nil
}

func x11LockModifierMask(keyboard x11KeyboardMap, modifiers xproto.GetModifierMappingCookie, name string, keysym xproto.Keysym) (uint16, error) {
	// Resolve all lock symbols from the same keyboard mapping reply. A
	// layout change must not mix old and new keycode assignments.
	requested := keyboard.keycodes([]xproto.Keysym{keysym})
	if len(requested) == 0 {
		return 0, ErrObservationUnsupported
	}
	requestedSet := make(map[xproto.Keycode]bool, len(requested))
	for _, code := range requested {
		requestedSet[code] = true
	}
	otherLocks := make(map[xproto.Keycode]bool)
	for _, lock := range stateLocks {
		if lock.name == name {
			continue
		}
		for _, code := range keyboard.keycodes([]xproto.Keysym{lock.symbol}) {
			otherLocks[code] = true
		}
	}

	mapping, err := modifiers.Reply()
	if err != nil {
		return 0, err
	}
	if mapping == nil || mapping.KeycodesPerModifier == 0 || len(mapping.Keycodes) != int(mapping.KeycodesPerModifier)*8 {
		return 0, ErrObservationUnavailable
	}
	return resolveX11LockModifierMask(mapping, requestedSet, otherLocks)
}

func resolveX11LockModifierMask(
	mapping *xproto.GetModifierMappingReply,
	requestedSet map[xproto.Keycode]bool,
	otherLocks map[xproto.Keycode]bool,
) (uint16, error) {
	if mapping == nil || mapping.KeycodesPerModifier == 0 || len(mapping.Keycodes) != int(mapping.KeycodesPerModifier)*8 {
		return 0, ErrObservationUnavailable
	}
	modifierMasks := [...]uint16{
		xproto.ModMaskShift, xproto.ModMaskLock, xproto.ModMaskControl,
		xproto.ModMask1, xproto.ModMask2, xproto.ModMask3,
		xproto.ModMask4, xproto.ModMask5,
	}
	selected, err := findX11LockModifier(mapping, requestedSet, modifierMasks[:])
	if err != nil {
		return 0, err
	}
	if selected == 0 {
		return 0, ErrObservationUnsupported
	}
	selectedIndex := 0
	for i, mask := range modifierMasks {
		if mask == selected {
			selectedIndex = i
			break
		}
	}
	start := selectedIndex * int(mapping.KeycodesPerModifier)
	for _, code := range mapping.Keycodes[start : start+int(mapping.KeycodesPerModifier)] {
		// QueryPointer reports only the aggregate modifier bit. If any other
		// keycode shares that modifier slot, its pressed state is
		// indistinguishable from the requested lock key and the result would
		// be a false lock-state claim.
		if code != 0 && (otherLocks[code] || !requestedSet[code]) {
			return 0, ErrObservationUnsupported
		}
	}
	return selected, nil
}

func (b *x11Observer) MouseButtonState(ctx context.Context, button int) (StateObservation, error) {
	if err := ValidateMouseButtonStateQuery(button); err != nil {
		return StateObservation{}, err
	}
	conn, closeConn, err := b.stateConnection(ctx)
	if err != nil {
		return StateObservation{}, err
	}
	defer closeConn()
	screen, ok := x11.DefaultRootGeometry(conn)
	if !ok {
		return StateObservation{}, ErrObservationUnavailable
	}
	reply, err := xproto.QueryPointer(conn, screen.Root).Reply()
	if err != nil {
		return StateObservation{}, b.stateQueryError(ctx, err)
	}
	if reply == nil {
		return StateObservation{}, ErrObservationUnavailable
	}
	if err := b.finishStateQuery(ctx); err != nil {
		return StateObservation{}, err
	}
	buttonMask := []uint16{0, xproto.KeyButMaskButton1, xproto.KeyButMaskButton2, xproto.KeyButMaskButton3, xproto.KeyButMaskButton4, xproto.KeyButMaskButton5}[button]
	state := StateReleased
	if reply.Mask&buttonMask != 0 {
		state = StatePressed
	}
	return StateObservation{
		Kind: "button", Name: fmt.Sprintf("%d", button), State: state,
		Provider: "x11-core", Provenance: "unknown", ObservedAt: time.Now().UTC(),
	}, nil
}

type x11KeyboardMap struct {
	first   xproto.Keycode
	stride  int
	symbols []byte
}

func x11KeycodeBounds(conn *xgb.Conn) (xproto.Keycode, xproto.Keycode, error) {
	first, last, ok := x11.KeyboardRange(conn)
	if !ok {
		return 0, 0, ErrObservationUnavailable
	}
	if last < first {
		return 0, 0, ErrObservationUnsupported
	}
	if int(last)-int(first)+1 > 255 {
		return 0, 0, ErrObservationUnavailable
	}
	return first, last, nil
}

type x11KeycodeRange struct {
	first xproto.Keycode
	count byte
}

func stateKeycodeRange(conn *xgb.Conn) (x11KeycodeRange, error) {
	first, last, err := x11KeycodeBounds(conn)
	if err != nil {
		return x11KeycodeRange{}, ErrObservationUnavailable
	}
	return x11KeycodeRange{first: first, count: byte(int(last) - int(first) + 1)}, nil
}

func (keys x11KeycodeRange) read(cookie xproto.GetKeyboardMappingCookie) (x11KeyboardMap, error) {
	raw, err := cookie.Cookie.Reply()
	if err != nil {
		return x11KeyboardMap{}, err
	}
	return keys.decode(raw)
}

// Inspect keysyms directly in the checked GetKeyboardMapping reply. Validate
// both the wire length in four-byte units and the expected row count before use.
func (keys x11KeycodeRange) decode(raw []byte) (x11KeyboardMap, error) {
	if len(raw) < 32 || raw[1] == 0 {
		return x11KeyboardMap{}, ErrObservationUnavailable
	}
	stride := int(raw[1])
	count := int(keys.count) * stride
	if len(raw) != 32+4*count || xgb.Get32(raw[4:]) != uint32(count) {
		return x11KeyboardMap{}, ErrObservationUnavailable
	}
	return x11KeyboardMap{first: keys.first, stride: stride * 4, symbols: raw[32:]}, nil
}

func (m x11KeyboardMap) keycodes(symbols []xproto.Keysym) []xproto.Keycode {
	codes := make([]xproto.Keycode, 0, len(symbols))
	for _, symbol := range symbols {
		var needle [4]byte
		xgb.Put32(needle[:], uint32(symbol))
		for start := 0; start < len(m.symbols); {
			i := bytes.Index(m.symbols[start:], needle[:])
			if i < 0 {
				break
			}
			offset := start + i
			// A byte match can straddle two keysyms. Resume at the next
			// aligned word in that case, keeping overlapping matches.
			start = (offset &^ 3) + 4
			if offset%4 == 0 {
				codes = append(codes, m.first+xproto.Keycode(offset/m.stride))
			}
		}
	}
	return codes
}

func findX11LockModifier(mapping *xproto.GetModifierMappingReply, requestedSet map[xproto.Keycode]bool, modifierMasks []uint16) (uint16, error) {
	var selected uint16
	for modifier, mask := range modifierMasks {
		start := modifier * int(mapping.KeycodesPerModifier)
		for _, code := range mapping.Keycodes[start : start+int(mapping.KeycodesPerModifier)] {
			if requestedSet[code] {
				if selected != 0 && selected != mask {
					return 0, ErrObservationUnsupported
				}
				selected = mask
			}
		}
	}
	return selected, nil
}
