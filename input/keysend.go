// Package input provides keyboard and mouse injection backends.
//
// The Type method accepts a human-readable key syntax:
//
//   - Literal text is typed character-by-character (layout-independent).
//   - {keyname} sends a named key: {enter}, {tab}, {escape}, {f1}, {ctrl}, etc.
//   - {keyname down} holds a key down; {keyname up} releases it.
//   - {modifier+key} sends a key combination with named modifiers:
//     ctrl+, alt+, shift+, super+ (or meta+)
//   - {ctrl+shift+t}    → Ctrl+Shift+T
//   - {alt+shift+left}  → Alt+Shift+Left
//   - {ctrl down}v{ctrl up} — holds Ctrl, taps V, releases Ctrl
//   - Examples:
//     Type("hello world")          → types "hello world"
//     Type("{enter}")              → presses Enter
//     Type("{ctrl+s}")             → Ctrl+S
//     Type("{ctrl+shift+left}")    → Ctrl+Shift+Left
package input

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/keymap"
)

// keySend represents a parsed key-send action produced by parseKeySend.
type keySend struct {
	// text is literal text to type (no special keys).
	text string
	// key is a named key to press (e.g. "enter", "f1", "ctrl").
	// Mutually exclusive with text.
	key string
	// down is true for an explicit key-down action.
	// When both down and up are false, the action is a tap (press+release).
	down bool
	// up is true for an explicit key-up action.
	up bool
	// modifiers to apply to this key.
	modifiers modifiers
}

type modifiers struct {
	ctrl  bool
	alt   bool
	shift bool
	super bool
}

// unicodeTapText identifies a standalone character that guarded typing can
// handle as a literal, including keys with different names across backends.
func (action keySend) unicodeTapText() string {
	if action.up || action.down || action.modifiers.any() {
		return ""
	}
	r, size := utf8.DecodeRuneInString(action.key)
	if size != len(action.key) || size < 2 || !unicode.IsPrint(r) {
		return ""
	}
	return action.key
}

// Named keys have a bounded grammar. Very large braced expressions cannot
// be valid keys and must not cause unbounded work after scanning a closing brace.
const maxKeyExpressionBytes = 256

// parseKeySend parses a human-readable key string into a sequence of keySend
// actions. Each action is either literal text to type or a named key to
// press/release.
// Literal text is returned as elements with a .text field. Braced expressions
// {keyname}, {keyname down/up}, or {mod+key} are returned with the .key field.
func parseKeySend(input string) ([]keySend, error) {
	return parseKeySendContext(context.Background(), input)
}

// ValidateWorkflowKeySend rejects explicit key holds in controlled workflows.
// A sequence can be interrupted after key-down and before key-up, so even a
// syntactically balanced sequence is unsafe when stop can cancel its operation.
// Atomic chords remain supported because each backend owns their cleanup.
func ValidateWorkflowKeySend(ctx context.Context, sequence string) error {
	ctx = contextutil.Default(ctx)
	actions, err := parseKeySendContext(ctx, sequence)
	if err != nil {
		return err
	}
	for _, action := range actions {
		if action.down || action.up {
			return errors.New("input: explicit key holds are not supported in controlled workflows; use an atomic key chord")
		}
	}
	return ctx.Err()
}

func parseKeySendContext(ctx context.Context, input string) ([]keySend, error) {
	return parseKeySendActions(ctx, input, nil, true)
}

// parseKeySendActions can check syntax without retaining actions, or append
// them to storage supplied by a caller that will dispatch them immediately.
func parseKeySendActions(ctx context.Context, input string, sends []keySend, collect bool) ([]keySend, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input == "" {
		return nil, nil
	}
	for i := 0; i < len(input); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if input[i] == '{' {
			end, err := indexByteContext(ctx, input[i:], '}')
			if err != nil {
				return nil, err
			}
			if end == -1 {
				return nil, fmt.Errorf("input: unclosed brace at offset %d", i)
			}
			expr := input[i+1 : i+end]
			if len(expr) > maxKeyExpressionBytes {
				return nil, fmt.Errorf("input: key expression exceeds %d bytes", maxKeyExpressionBytes)
			}
			ks, err := parseBraced(expr)
			if err != nil {
				return nil, err
			}
			if collect {
				sends = append(sends, ks)
			}
			i += end + 1
		} else {
			next, err := indexByteContext(ctx, input[i:], '{')
			if err != nil {
				return nil, err
			}
			if next == -1 {
				next = len(input) - i
			}
			if collect {
				sends = append(sends, keySend{text: input[i : i+next]})
			}
			i += next
		}
	}
	return sends, ctx.Err()
}

func indexByteContext(ctx context.Context, text string, needle byte) (int, error) {
	const chunk = 32 * 1024
	for offset := 0; offset < len(text); offset += chunk {
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		end := min(offset+chunk, len(text))
		if i := strings.IndexByte(text[offset:end], needle); i >= 0 {
			return offset + i, nil
		}
	}
	return -1, ctx.Err()
}

func lowerKeySyntax(value string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, value)
}

func parseBraced(expr string) (keySend, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return keySend{}, fmt.Errorf("empty key name in braces")
	}
	lower := lowerKeySyntax(expr)

	// Check for {keyname down} / {keyname up}
	down := false
	up := false
	name := lower
	if strings.HasSuffix(lower, " down") {
		name = strings.TrimSuffix(lower, " down")
		name = strings.TrimSpace(name)
		down = true
	} else if strings.HasSuffix(lower, " up") {
		name = strings.TrimSuffix(lower, " up")
		name = strings.TrimSpace(name)
		up = true
	}

	// Check for modifier+key syntax: ctrl+s, ctrl+shift+t, alt+f4, etc.
	if name != "+" && strings.Contains(name, "+") {
		return parseCombo(name, down, up)
	}

	return keySend{
		key:  name,
		down: down,
		up:   up,
	}, nil
}

// parseCombo parses a braced expression containing "+" separators like
// "ctrl+s", "ctrl+shift+t", "alt+f4", "shift+left".
func parseCombo(name string, down, up bool) (keySend, error) {
	if !strings.Contains(name, "+") {
		return keySend{}, fmt.Errorf("invalid key combo %q", name)
	}
	var mod modifiers
	remaining := name
	for {
		separator := strings.IndexByte(remaining, '+')
		// A plus at the end of the chord is the key itself.
		if separator == -1 || remaining == "+" {
			if remaining == "" {
				return keySend{}, fmt.Errorf("empty key in combo %q", name)
			}
			if isModifierName(remaining) {
				return keySend{}, fmt.Errorf("combo %q ends with a modifier; add a non-modifier key", name)
			}
			return keySend{key: remaining, down: down, up: up, modifiers: mod}, nil
		}
		p := strings.TrimSpace(remaining[:separator])
		switch p {
		case "ctrl", "control":
			mod.ctrl = true
		case "alt":
			mod.alt = true
		case "shift":
			mod.shift = true
		case "super", "meta", "win", "logo":
			mod.super = true
		default:
			return keySend{}, fmt.Errorf("unknown modifier %q in combo %q", p, name)
		}
		remaining = strings.TrimSpace(remaining[separator+1:])
	}
}

func isModifierName(s string) bool {
	key, ok := keymap.FromString(s)
	return ok && keymap.IsModifier(key)
}

// ValidateKeySequence checks the syntax accepted by Type without dispatching
// input. It honors ctx and does not check backend support for named keys.
func ValidateKeySequence(ctx context.Context, sequence string) error {
	if ctx == nil {
		return errors.New("input: nil context")
	}
	if _, err := parseKeySendActions(ctx, sequence, nil, false); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("input: invalid key sequence")
	}
	return nil
}

// AtomicKeySequences preflights a targeted sequence and returns its independent
// dispatch units. It accepts portable key names and chords with printable
// ASCII symbols. Explicit holds are rejected so focus can be checked between
// units without leaving keys held.
func AtomicKeySequences(ctx context.Context, sequence string) ([]string, error) {
	return atomicKeySequences(ctx, sequence, false)
}

// AtomicKeySequencesWithLiteralTaps also represents standalone Unicode taps
// as literals. Use it when the caller preflights those literals before dispatch.
func AtomicKeySequencesWithLiteralTaps(ctx context.Context, sequence string) ([]string, error) {
	return atomicKeySequences(ctx, sequence, true)
}

func atomicKeySequences(ctx context.Context, sequence string, literalTaps bool) ([]string, error) {
	ctx = contextutil.Default(ctx)
	actions, err := parseKeySendContext(ctx, sequence)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("input: invalid key sequence")
	}
	result := make([]string, 0, len(actions))
	for _, action := range actions {
		if action.down || action.up {
			return nil, errors.New("input: targeted sendkeys does not support explicit key holds")
		}
		if action.key == "" {
			result = append(result, action.text)
			continue
		}
		if literalTaps {
			if literal := action.unicodeTapText(); literal != "" {
				result = append(result, literal)
				continue
			}
		}
		symbolChord := action.modifiers.any() && len(action.key) == 1 && action.key[0] >= '!' && action.key[0] <= '~'
		if _, ok := keymap.FromString(action.key); !ok && !symbolChord {
			return nil, errors.New("input: targeted sendkeys requires portable named keys")
		}
		var chord strings.Builder
		chord.WriteByte('{')
		if action.modifiers.ctrl {
			chord.WriteString("ctrl+")
		}
		if action.modifiers.alt {
			chord.WriteString("alt+")
		}
		if action.modifiers.shift {
			chord.WriteString("shift+")
		}
		if action.modifiers.super {
			chord.WriteString("super+")
		}
		chord.WriteString(action.key)
		chord.WriteByte('}')
		result = append(result, chord.String())
	}
	return result, ctx.Err()
}
