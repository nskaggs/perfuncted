package main

import (
	"context"
	"fmt"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

func sampleX11Keyboard(ctx context.Context, f fixture, workload, tool, bin string) error {
	command, payload := "key", "a"
	if workload == "keyboard-type" {
		command, payload = "type", "the quick brown fox jumps over logs"
	}
	conn, root, err := native(ctx, f)
	if err != nil {
		return failure("setup", err)
	}
	defer conn.Close()
	target := xproto.Window(f.Window)
	if err := xproto.ChangeWindowAttributesChecked(conn, target, xproto.CwEventMask,
		[]uint32{xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease}).Check(); err != nil {
		return failure("setup", err)
	}
	setup := xproto.Setup(conn)
	mapping, err := xproto.GetKeyboardMapping(conn, setup.MinKeycode,
		byte(setup.MaxKeycode-setup.MinKeycode+1)).Reply()
	if err != nil || mapping == nil || mapping.KeysymsPerKeycode == 0 {
		return failure("setup", fmt.Errorf("cannot obtain X11 keymap: %v", err))
	}
	symbols := make(map[xproto.Keycode]xproto.Keysym)
	width := int(mapping.KeysymsPerKeycode)
	for i := 0; i < len(mapping.Keysyms); i += width {
		symbols[setup.MinKeycode+xproto.Keycode(i/width)] = mapping.Keysyms[i]
	}
	args := []string{command, payload}
	switch tool {
	case "pf":
		if command == "key" {
			args[1] = "{" + payload + "}"
		}
	case "xdotool":
		args = []string{command, "--delay", "0", payload}
	default:
		return failure("setup", fmt.Errorf("unknown keyboard tool %q", tool))
	}
	start := time.Now()
	_, err = run(ctx, bin, args...)
	elapsed := float64(time.Since(start)) / float64(time.Millisecond)
	if err != nil {
		return failure("verification", err)
	}
	// Fence the independent observer before inspecting its event queue.
	if _, err := xproto.QueryPointer(conn, root).Reply(); err != nil {
		return failure("verification", err)
	}
	for _, character := range payload {
		event, err := nextKeyboardEvent(conn)
		press, ok := event.(xproto.KeyPressEvent)
		if err != nil || !ok || press.Event != target || press.State != 0 || symbols[press.Detail] != xproto.Keysym(character) {
			return failure("verification", fmt.Errorf("invalid press for %q: %v %v", character, event, err))
		}
		event, err = nextKeyboardEvent(conn)
		release, ok := event.(xproto.KeyReleaseEvent)
		if err != nil || !ok || release.Event != target || release.Detail != press.Detail {
			return failure("verification", fmt.Errorf("invalid release for %q: %v %v", character, event, err))
		}
	}
	if event, err := nextKeyboardEvent(conn); event != nil || err != nil {
		return failure("verification", fmt.Errorf("unexpected additional key event: %v %v", event, err))
	}
	verified := float64(time.Since(start)) / float64(time.Millisecond)
	return emit(receipt{OK: true, Value: &elapsed, Diagnostics: map[string]float64{"verified_ms": verified}})
}

func nextKeyboardEvent(conn *xgb.Conn) (xgb.Event, xgb.Error) {
	for {
		event, err := conn.PollForEvent()
		if _, mapping := event.(xproto.MappingNotifyEvent); !mapping || err != nil {
			return event, err
		}
	}
}
