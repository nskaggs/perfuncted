package input

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// ErrInvalidStateQuery reports a malformed or unsupported state selector.
var ErrInvalidStateQuery = errors.New("input state: invalid query")

// StateValue reports the observed state of a key, lock or button.
type StateValue string

const (
	// StatePressed means the key or button is currently held.
	StatePressed StateValue = "pressed"
	// StateReleased means the key or button is currently not held.
	StateReleased StateValue = "released"
	// StateEnabled means the named lock mode is active.
	StateEnabled StateValue = "enabled"
	// StateDisabled means the named lock mode is inactive.
	StateDisabled StateValue = "disabled"
	// StateUnknown means the provider cannot determine the current state.
	StateUnknown StateValue = "unknown"
)

// StateObservation is one fresh, on-demand X11 state query. X11 core state is
// logical aggregate state and may include XTest-generated events, so this API
// never claims that the state came from a physical human-operated device.
type StateObservation struct {
	Kind       string     `json:"kind"`
	Name       string     `json:"name"`
	State      StateValue `json:"state"`
	Provider   string     `json:"provider"`
	Provenance string     `json:"provenance"`
	ObservedAt time.Time  `json:"observed_at"`
}

// StateReader is an optional on-demand state surface. Inputter remains an
// injection-only interface; backends that cannot observe state do not
// implement StateReader.
type StateReader interface {
	KeyState(context.Context, string) (StateObservation, error)
	LockState(context.Context, string) (StateObservation, error)
	MouseButtonState(context.Context, int) (StateObservation, error)
}

func stateKeysyms(name string) []xproto.Keysym { //nolint:gocyclo // The switch is a declarative mapping of distinct X11 key names.
	switch name {
	case "shift":
		return []xproto.Keysym{0xffe1, 0xffe2}
	case "ctrl", "control":
		return []xproto.Keysym{0xffe3, 0xffe4}
	case "alt":
		return []xproto.Keysym{0xffe9, 0xffea}
	case "super", "meta", "win":
		return []xproto.Keysym{0xffeb, 0xffec}
	case "shift_l", "leftshift":
		return []xproto.Keysym{0xffe1}
	case "shift_r", "rightshift":
		return []xproto.Keysym{0xffe2}
	case "ctrl_l", "control_l", "leftctrl":
		return []xproto.Keysym{0xffe3}
	case "ctrl_r", "control_r", "rightctrl":
		return []xproto.Keysym{0xffe4}
	case "alt_l", "leftalt":
		return []xproto.Keysym{0xffe9}
	case "alt_r", "rightalt":
		return []xproto.Keysym{0xffea}
	case "super_l", "leftsuper":
		return []xproto.Keysym{0xffeb}
	case "super_r", "rightsuper":
		return []xproto.Keysym{0xffec}
	case "capslock", "caps_lock":
		return []xproto.Keysym{0xffe5}
	case "numlock", "num_lock":
		return []xproto.Keysym{0xff7f}
	case "scrolllock", "scroll_lock":
		return []xproto.Keysym{0xff14}
	}
	return nil
}

var stateLocks = [...]struct {
	name   string
	symbol xproto.Keysym
}{
	{"capslock", 0xffe5},
	{"numlock", 0xff7f},
	{"scrolllock", 0xff14},
}

func normalizeStateKey(name string) (string, []xproto.Keysym, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || strings.ContainsRune(name, '\x00') {
		return "", nil, fmt.Errorf("%w: key name must be non-empty", ErrInvalidStateQuery)
	}
	if symbols := stateKeysyms(name); symbols != nil {
		return name, symbols, nil
	}
	if symbol := keysymForName(name); symbol != 0 {
		return name, []xproto.Keysym{symbol}, nil
	}
	return "", nil, fmt.Errorf("%w: unsupported key name %q", ErrInvalidStateQuery, name)
}

// ValidateKeyStateQuery rejects malformed names without opening an observer.
func ValidateKeyStateQuery(name string) error {
	_, _, err := normalizeStateKey(name)
	return err
}

func normalizeLockStateName(name string) (string, xproto.Keysym, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.ReplaceAll(name, "_", "")
	for _, lock := range stateLocks {
		if name == lock.name {
			return name, lock.symbol, nil
		}
	}
	return "", 0, fmt.Errorf("%w: unsupported lock state %q", ErrInvalidStateQuery, name)
}

// ValidateLockStateQuery rejects unsupported lock names before opening an observer.
func ValidateLockStateQuery(name string) error {
	_, _, err := normalizeLockStateName(name)
	return err
}

// ValidateMouseButtonStateQuery accepts core X11 buttons with defined masks.
func ValidateMouseButtonStateQuery(button int) error {
	if button < 1 || button > 5 {
		return fmt.Errorf("%w: X11 mouse button must be in [1,5]", ErrInvalidStateQuery)
	}
	return nil
}
