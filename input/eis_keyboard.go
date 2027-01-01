package input

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
	xkb "github.com/unxed/xkb-go"
	"golang.org/x/sys/unix"

	"github.com/nskaggs/perfuncted/v2/internal/keymap"
)

// Linux's evdev namespace is distinct from XKB keycodes and keysyms.
const evdevKeyMax = 0x2ff

func evdevKey(name string) (uint32, bool, error) {
	number, physical := strings.CutPrefix(name, "evdev:")
	if !physical {
		return 0, false, nil
	}
	code, err := strconv.ParseUint(number, 10, 16)
	if err != nil || code == 0 || code > evdevKeyMax {
		return 0, true, fmt.Errorf("input: invalid evdev key %q", name)
	}
	return uint32(code), true, nil
}

type eiKeyStroke struct {
	code uint32
	mods []uint32
	mask xkb.ModMask
}

func (stroke eiKeyStroke) appendModifierTransitions(transitions []uint32) []uint32 {
	switch stroke.mask {
	case 0:
		return transitions
	case xkb.ModShift | xkb.ModMod5:
		return append(transitions, uint32(xkb.ModShift), uint32(stroke.mask), uint32(xkb.ModShift), 0)
	default:
		return append(transitions, uint32(stroke.mask), 0)
	}
}

type eiKeyboardLayout struct {
	names  []string
	groups []map[uint32]eiKeyStroke
}

// The compiled XKB map describes which physical code implements a keysym.
// libei uses Linux evdev codes, eight below the corresponding XKB codes.
func newEIKeyboardLayout(ctx context.Context, raw []byte) *eiKeyboardLayout {
	if len(raw) == 0 {
		return nil
	}
	kb, err := xkb.NewContext(ctx, xkb.ContextNoDefaultIncludes).NewKeymapFromString(bytes.TrimSuffix(raw, []byte{0}), xkb.KeymapFormatTextV1)
	if err != nil || kb.NumGroups() > 4 || kb.MaxKeycode() < kb.MinKeycode() {
		return nil
	}
	result := &eiKeyboardLayout{
		names:  make([]string, kb.NumGroups()),
		groups: make([]map[uint32]eiKeyStroke, kb.NumGroups()),
	}
	state := kb.NewState()
	for group := range result.groups {
		result.names[group] = kb.GroupName(xkb.Group(group))
		state.UpdateMask(0, 0, 0, 0, 0, xkb.Group(group))
		shift := eiLayoutModifier(kb, state, raw, "Shift", 0xffe1, 0xffe2)
		altGr := eiLayoutModifier(kb, state, raw, "Mod5", uint32(isoLevel3ShiftKeysym))
		symbols := make(map[uint32]eiKeyStroke)
		for _, level := range []struct {
			mask xkb.ModMask
			mods []uint32
		}{
			{0, nil},
			{xkb.ModShift, []uint32{shift}},
			{xkb.ModMod5, []uint32{altGr}},
			{xkb.ModShift | xkb.ModMod5, []uint32{shift, altGr}},
		} {
			if eiMissingModifier(level.mods) {
				continue
			}
			state.UpdateMask(level.mask, 0, 0, 0, 0, xkb.Group(group))
			for code := max(kb.MinKeycode(), 9); code <= min(kb.MaxKeycode(), evdevKeyMax+8); code++ {
				sym := state.KeyGetOneSym(code)
				if sym == xkb.KeyNoSymbol {
					continue
				}
				entry := eiKeyStroke{code: uint32(code - 8), mods: level.mods, mask: level.mask}
				addEIKeySymbol(symbols, uint32(sym), entry)
				if r := xkb.KeysymToUTF32(sym); r >= ' ' {
					addEIKeySymbol(symbols, uint32(literalKeysym(r)), entry)
				}
			}
		}
		result.groups[group] = symbols
	}
	return result
}

func eiMissingModifier(mods []uint32) bool {
	for _, mod := range mods {
		if mod == 0 {
			return true
		}
	}
	return false
}

func addEIKeySymbol(symbols map[uint32]eiKeyStroke, sym uint32, stroke eiKeyStroke) {
	if _, present := symbols[sym]; !present {
		symbols[sym] = stroke
	}
}

var eiModifierMaps = regexp.MustCompile(`(?m)^\s*modifier_map\s+(Shift|Mod5)\s*\{([^{}]*)\};`)
var eiModifierKeyName = regexp.MustCompile(`<([^<>]+)>`)

// Require a modifier assignment in the transmitted map as well as the
// corresponding keysym. In particular, Right Alt is not always AltGr.
func eiLayoutModifier(kb *xkb.Keymap, state *xkb.State, raw []byte, mod string, syms ...uint32) uint32 {
	for _, assignment := range eiModifierMaps.FindAllSubmatch(raw, -1) {
		if string(assignment[1]) != mod {
			continue
		}
		for _, key := range eiModifierKeyName.FindAllSubmatch(assignment[2], -1) {
			code := kb.KeyByName(string(key[1]))
			if code <= 8 || code > evdevKeyMax+8 {
				continue
			}
			for _, sym := range syms {
				if uint32(state.KeyGetOneSym(code)) == sym {
					return uint32(code - 8)
				}
			}
		}
	}
	return 0
}

const physicalKeyIdentityBit = 1 << 31

func namedKeyIdentity(key string) (uint32, error) {
	if key == " " {
		return ' ', nil
	}
	key = strings.TrimSpace(key)
	if code, physical, err := evdevKey(strings.ToLower(key)); physical {
		return physicalKeyIdentityBit | code, err
	}
	if utf8.ValidString(key) && utf8.RuneCountInString(key) == 1 {
		r, _ := utf8.DecodeRuneInString(key)
		if r >= ' ' && r != 0x7f {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			return uint32(literalKeysym(r)), nil
		}
	}
	if named, ok := keymap.FromString(key); ok {
		if sym, ok := gnomeNamedKeyval(named); ok {
			return sym, nil
		}
	}
	return 0, fmt.Errorf("input: unknown key %q", key)
}

func (s *eiSender) resolveKey(key string, id, group uint32) (eiKeyStroke, error) {
	if id&physicalKeyIdentityBit != 0 {
		return eiKeyStroke{code: id &^ physicalKeyIdentityBit}, nil
	}
	if s.layout == nil || group >= uint32(len(s.layout.groups)) {
		return eiKeyStroke{}, unsupportedError("remote-desktop", "named keyboard input without an authoritative keymap")
	}
	if stroke, ok := s.layout.groups[group][id]; ok {
		return stroke, nil
	}
	return eiKeyStroke{}, fmt.Errorf("input/remote-desktop: key %q is unavailable in the active keyboard layout", key)
}

// A keyboard may expose several XKB groups before the server has sent a
// modifiers event. Older KWin versions only forward modifier changes after
// the EIS keyboard exists. Its layout query is authoritative for that
// connection only when the D-Bus owner is the actual EIS socket peer.
func (b *RemoteDesktopBackend) currentKeyboardGroup(ctx context.Context, actions []keySend) uint32 {
	group := b.sender.keyboardGroup()
	if group != eiUnknownGroup || b.sender.layout == nil {
		return group
	}
	if len(b.sender.layout.groups) == 1 {
		return 0
	}
	for _, action := range actions {
		if action.key == "" || action.up && action.modifiers == (modifiers{}) {
			continue
		}
		_, physical, _ := evdevKey(action.key)
		if !physical || action.modifiers != (modifiers{}) {
			return b.kwinKeyboardGroup(ctx)
		}
	}
	return group
}

func (b *RemoteDesktopBackend) kwinKeyboardGroup(ctx context.Context) uint32 {
	if b.portal.conn == nil {
		return eiUnknownGroup
	}
	raw, err := b.sender.client.conn.SyscallConn()
	if err != nil {
		return eiUnknownGroup
	}
	var peer *unix.Ucred
	var socketErr error
	err = raw.Control(func(fd uintptr) {
		peer, socketErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil || socketErr != nil || peer == nil || peer.Pid <= 0 {
		return eiUnknownGroup
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	bus := b.portal.conn.BusObject()
	var owner string
	if err := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, "org.kde.keyboard").Store(&owner); err != nil {
		return eiUnknownGroup
	}
	var pid uint32
	if err := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetConnectionUnixProcessID", 0, owner).Store(&pid); err != nil || pid != uint32(peer.Pid) {
		return eiUnknownGroup
	}
	var group uint32
	if err := b.portal.conn.Object(owner, "/Layouts").CallWithContext(ctx, "org.kde.KeyboardLayouts.getLayout", dbus.FlagNoAutoStart).Store(&group); err != nil {
		return eiUnknownGroup
	}
	return group
}
