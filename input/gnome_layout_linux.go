package input

import (
	"context"
	"errors"
	"fmt"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

type gnomeLayoutCache struct {
	layout gnomebridge.KeyboardLayout
	keys   map[uint32]eiKeyStroke
}

type gnomeLayoutText struct {
	layout  gnomebridge.KeyboardLayout
	strokes [][]uint32
}

func (b *GnomeNativeBackend) layoutTextBridge(text string) (*gnomebridge.Client, error) {
	if !utf8.ValidString(text) {
		return nil, errors.New("input/gnome-native: text must be valid UTF-8")
	}
	if b == nil {
		return nil, validateGnomeDirectText(text)
	}
	bridge, ok := b.bridge.(*gnomebridge.Client)
	if !ok || b.waylandSocket == "" || !bridge.HasCapability(gnomebridge.CapabilityLayoutText) {
		return nil, validateGnomeDirectText(text)
	}
	for _, r := range text {
		switch r {
		case '\n', '\r', '\t', '\b':
		default:
			if unicode.IsControl(r) {
				return nil, unsupportedError("gnome-native", "direct typing of control characters")
			}
		}
	}
	return bridge, nil
}

// prepareLayoutText runs under the input operation gate after validation.
// Resolve the whole string against one layout revision before issuing input.
func (b *GnomeNativeBackend) prepareLayoutText(ctx context.Context, bridge *gnomebridge.Client, text string) (gnomeLayoutText, error) {
	if len(b.heldKeyMap()) != 0 || b.held.any() {
		return gnomeLayoutText{}, errors.New("input/gnome-native: release held keys before typing layout text")
	}
	layout, err := bridge.GetKeyboardLayout(ctx)
	if err != nil {
		return gnomeLayoutText{}, fmt.Errorf("input/gnome-native: get active keyboard layout: %w", err)
	}
	if b.layoutCache == nil || b.layoutCache.layout != layout {
		keys, keymapErr := gnomeLayoutKeys(ctx, b.waylandSocket, layout)
		if keymapErr != nil {
			return gnomeLayoutText{}, keymapErr
		}
		b.layoutCache = &gnomeLayoutCache{layout: layout, keys: keys}
	}
	strokes, err := gnomeLayoutStrokes(ctx, b.layoutCache.keys, text)
	return gnomeLayoutText{layout: layout, strokes: strokes}, err
}

func gnomeLayoutKeys(ctx context.Context, socket string, layout gnomebridge.KeyboardLayout) (map[uint32]eiKeyStroke, error) {
	raw, err := readGnomeKeymap(ctx, socket, layout.PID)
	if err != nil {
		return nil, fmt.Errorf("input/gnome-native: read Wayland keymap: %w", err)
	}
	var keys map[uint32]eiKeyStroke
	if compiled := newEIKeyboardLayout(ctx, raw); compiled != nil {
		for group, name := range compiled.names {
			if name != layout.Name {
				continue
			}
			if keys != nil {
				return nil, fmt.Errorf("input/gnome-native: ambiguous keyboard layout %q: %w", name, ErrNotSupported)
			}
			keys = compiled.groups[group]
		}
	}
	if keys == nil {
		return nil, fmt.Errorf("input/gnome-native: keyboard layout %q missing from Wayland keymap: %w", layout.Name, ErrNotSupported)
	}
	return keys, nil
}

func gnomeLayoutStrokes(ctx context.Context, keys map[uint32]eiKeyStroke, text string) ([][]uint32, error) {
	strokes := make([][]uint32, 0, utf8.RuneCountInString(text))
	for _, r := range text {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		keyval := uint32(literalKeysym(r))
		switch r {
		case '\n', '\r':
			keyval = 0xff0d
		case '\t':
			keyval = 0xff09
		case '\b':
			keyval = 0xff08
		}
		stroke, ok := keys[keyval]
		if !ok {
			return nil, fmt.Errorf("input/gnome-native: character %U is unavailable in the active keyboard layout: %w", r, ErrNotSupported)
		}
		codes := make([]uint32, 0, len(stroke.mods)+1)
		codes = append(codes, stroke.mods...)
		strokes = append(strokes, append(codes, stroke.code))
	}
	return strokes, nil
}

type gnomeWaylandKeyboard struct{ wl.RawProxy }

func (*gnomeWaylandKeyboard) EventHasFD(opcode uint32) bool { return opcode == 0 }

func readGnomeKeymap(ctx context.Context, socket string, bridgePID uint32) ([]byte, error) {
	filter := wl.RegistryFilter{Interfaces: []string{"wl_seat"}}
	session, err := filter.OpenFDContext(ctx, socket, nil)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	peer, err := session.Ctx.PeerPID()
	if err != nil {
		return nil, err
	}
	if peer != bridgePID {
		return nil, errors.New("GNOME bridge and Wayland peer do not match")
	}
	globals := session.GlobalsSnapshot()
	if len(globals) != 1 {
		return nil, errors.New("expected one GNOME Wayland seat")
	}
	const seatCapabilityKeyboard = 2
	seat := &wl.RawProxy{}
	var capabilities uint32
	seat.OnEvent = func(opcode uint32, _ int, data []byte) {
		if opcode == 0 && len(data) == 4 {
			capabilities = wl.Uint32(data)
		}
	}
	session.Ctx.Register(seat)
	if err := session.Registry.BindContext(ctx, globals[0].Name, "wl_seat", 1, seat.ID()); err != nil {
		return nil, err
	}
	if err := session.SyncContext(ctx); err != nil {
		return nil, err
	}
	if capabilities&seatCapabilityKeyboard == 0 {
		return nil, errors.New("GNOME Wayland seat has no keyboard")
	}
	return receiveGnomeKeymap(ctx, session, seat.ID())
}

func receiveGnomeKeymap(ctx context.Context, session *wl.Session, seatID uint32) ([]byte, error) {
	keyboard := &gnomeWaylandKeyboard{}
	var keymap []byte
	keyboard.OnEvent = func(opcode uint32, fd int, data []byte) {
		if opcode != 0 || fd < 0 {
			return
		}
		defer func() { _ = unix.Close(fd) }()
		keymap = nil
		const keymapFormatXKBV1 = 1
		if len(data) != 8 || wl.Uint32(data) != keymapFormatXKBV1 {
			return
		}
		size := wl.Uint32(data[4:])
		if size > 0 && size <= eiMaximumMessage {
			keymap = readXKBKeymapFile(fd, size)
		}
	}
	session.Ctx.Register(keyboard)
	const getKeyboardOpcode = 1
	var request [12]byte
	wl.PutUint32(request[:], seatID)
	wl.PutUint32(request[4:], uint32(len(request))<<16|getKeyboardOpcode)
	wl.PutUint32(request[8:], keyboard.ID())
	if err := session.Ctx.WriteMsgContext(ctx, request[:], nil); err != nil {
		return nil, err
	}
	if err := session.SyncContext(ctx); err != nil {
		return nil, err
	}
	if len(keymap) == 0 || keymap[len(keymap)-1] != 0 {
		return nil, errors.New("missing or invalid GNOME Wayland keymap")
	}
	return keymap, nil
}
