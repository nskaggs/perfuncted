package input

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/bendahl/uinput"
)

// xkbcomp is optional for source-only builders; a real compiled map exercises
// modifier and group semantics beyond synthetic one-level fixtures.
func TestEISCompiledKeyboardLayout(t *testing.T) {
	compiler, err := exec.LookPath("xkbcomp")
	if err != nil {
		t.Skip("xkbcomp unavailable")
	}
	compile := func(symbols string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), compiler, "-w0", "-xkb", "-", "-")
		cmd.Stdin = strings.NewReader(`xkb_keymap { xkb_keycodes { include "evdev+aliases(qwerty)" }; xkb_types { include "complete" }; xkb_compatibility { include "complete" }; xkb_symbols { include "` + symbols + `" }; };`)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("compile keyboard map: %v", err)
		}
		return out
	}
	t.Run("US and German groups", func(t *testing.T) {
		raw := compile("pc+us+de:2+inet(evdev)")
		// The compiled input is still valid when the modifier declaration is
		// formatted with tabs or split over more than one line.
		for _, form := range []struct {
			name string
			raw  []byte
		}{
			{"normal", raw},
			{"alternate whitespace", []byte(strings.ReplaceAll(strings.ReplaceAll(string(raw), "modifier_map Shift", "modifier_map\tShift"), "modifier_map Mod5", "modifier_map\nMod5"))},
		} {
			t.Run(form.name, func(t *testing.T) {
				layout := newEIKeyboardLayout(t.Context(), form.raw)
				if layout == nil || len(layout.groups) != 2 {
					t.Fatalf("map group count: %+v", layout)
				}
				for _, tc := range []struct {
					group    int
					sym      rune
					code     uint32
					modified bool
				}{
					{0, 'y', uinput.KeyY, false}, {1, 'y', uinput.KeyZ, false}, {1, 'z', uinput.KeyY, false},
					{0, 'Y', uinput.KeyY, true}, {1, 'Y', uinput.KeyZ, true}, {1, '€', uinput.KeyE, true},
					{1, '<', 86, false},
				} {
					stroke, ok := layout.groups[tc.group][uint32(literalKeysym(tc.sym))]
					if !ok || stroke.code != tc.code || (len(stroke.mods) > 0) != tc.modified {
						t.Fatalf("group=%d key=%q -> %+v, found=%t, want code %d modified=%t", tc.group, tc.sym, stroke, ok, tc.code, tc.modified)
					}
					if tc.sym == 'Y' && (len(stroke.mods) != 1 || stroke.mods[0] != uinput.KeyLeftshift) {
						t.Fatalf("uppercase Y requires the compiled map's left Shift: %+v", stroke)
					}
					// xkeyboard-config's evdev map on systems using the synthetic
					// LevelThree key maps LVL3=92 (evdev 84) to Mod5, not Right Alt.
					if tc.sym == '€' && strings.Contains(string(raw), "modifier_map Mod5 { <LVL3> };") && strings.Contains(string(raw), "<LVL3> = 92;") &&
						(len(stroke.mods) != 1 || stroke.mods[0] != 84) {
						t.Fatalf("euro uses LevelThree rather than Right Alt: %+v", stroke)
					}
				}
			})
		}
	})
	t.Run("US Right Alt is not AltGr", func(t *testing.T) {
		layout := newEIKeyboardLayout(t.Context(), compile("pc+us+inet(evdev)"))
		if layout == nil || len(layout.groups) != 1 {
			t.Fatal("US map unavailable")
		}
		if _, ok := layout.groups[0][uint32(literalKeysym('€'))]; ok {
			t.Fatal("US map invented an AltGr euro shortcut")
		}
	})
}
