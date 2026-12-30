package keymap

import (
	"slices"
	"strings"
)

// Key is a generic key identifier shared by input backends.
type Key int

const (
	KeyUnknown Key = iota
	KeyA
	KeyB
	KeyC
	KeyD
	KeyE
	KeyF
	KeyG
	KeyH
	KeyI
	KeyJ
	KeyK
	KeyL
	KeyM
	KeyN
	KeyO
	KeyP
	KeyQ
	KeyR
	KeyS
	KeyT
	KeyU
	KeyV
	KeyW
	KeyX
	KeyY
	KeyZ
	Key0
	Key1
	Key2
	Key3
	Key4
	Key5
	Key6
	Key7
	Key8
	Key9

	KeySpace
	KeyEnter
	KeyTab
	KeyBackspace
	KeyEscape
	KeyCtrl
	KeyAlt
	KeyShift
	KeySuper
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyHome
	KeyEnd
	KeyPageUp
	KeyPageDown
	KeyInsert
	KeyDelete
	KeyF1
	KeyF2
	KeyF3
	KeyF4
	KeyF5
	KeyF6
	KeyF7
	KeyF8
	KeyF9
	KeyF10
	KeyF11
	KeyF12
)

type keyAlias struct {
	name string
	key  Key
}

// namedAliases is ordered by name so lookup can use static data.
var namedAliases = [...]keyAlias{
	{"alt", KeyAlt},
	{"alt_l", KeyAlt},
	{"backspace", KeyBackspace},
	{"control", KeyCtrl},
	{"control_l", KeyCtrl},
	{"ctrl", KeyCtrl},
	{"delete", KeyDelete},
	{"down", KeyDown},
	{"end", KeyEnd},
	{"enter", KeyEnter},
	{"esc", KeyEscape},
	{"escape", KeyEscape},
	{"home", KeyHome},
	{"insert", KeyInsert},
	{"left", KeyLeft},
	{"logo", KeySuper},
	{"meta", KeySuper},
	{"next", KeyPageDown},
	{"page_down", KeyPageDown},
	{"page_up", KeyPageUp},
	{"pagedown", KeyPageDown},
	{"pageup", KeyPageUp},
	{"prior", KeyPageUp},
	{"return", KeyEnter},
	{"right", KeyRight},
	{"shift", KeyShift},
	{"shift_l", KeyShift},
	{"space", KeySpace},
	{"super", KeySuper},
	{"super_l", KeySuper},
	{"tab", KeyTab},
	{"up", KeyUp},
	{"win", KeySuper},
}

// FromString maps a canonical key name to Key.
func FromString(s string) (Key, bool) {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return KeyUnknown, false
		}
	}
	s = strings.ToLower(s)
	if len(s) == 1 {
		switch c := s[0]; {
		case c >= 'a' && c <= 'z':
			return KeyA + Key(c-'a'), true
		case c >= '0' && c <= '9':
			return Key0 + Key(c-'0'), true
		}
	}
	if key, ok := functionKey(s); ok {
		return key, true
	}
	index, found := slices.BinarySearchFunc(namedAliases[:], s, func(alias keyAlias, name string) int {
		return strings.Compare(alias.name, name)
	})
	if !found {
		return KeyUnknown, false
	}
	return namedAliases[index].key, true
}

func functionKey(s string) (Key, bool) {
	if len(s) < 2 || s[0] != 'f' {
		return KeyUnknown, false
	}
	switch {
	case len(s) == 2 && s[1] >= '1' && s[1] <= '9':
		return KeyF1 + Key(s[1]-'1'), true
	case len(s) == 3 && s[1] == '1' && s[2] >= '0' && s[2] <= '2':
		return KeyF10 + Key(s[2]-'0'), true
	default:
		return KeyUnknown, false
	}
}

// IsModifier reports whether k is a modifier key.
func IsModifier(k Key) bool {
	switch k {
	case KeyCtrl, KeyAlt, KeyShift, KeySuper:
		return true
	}
	return false
}
