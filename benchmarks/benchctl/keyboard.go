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
	if selectErr := xproto.ChangeWindowAttributesChecked(conn, target, xproto.CwEventMask,
		[]uint32{xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease}).Check(); selectErr != nil {
		return failure("setup", selectErr)
	}
	setup := xproto.Setup(conn)
	mapping, err := xproto.GetKeyboardMapping(conn, setup.MinKeycode,
		byte(setup.MaxKeycode-setup.MinKeycode+1)).Reply()
	if err != nil || mapping == nil || mapping.KeysymsPerKeycode == 0 {
		return failure("setup", fmt.Errorf("cannot obtain X11 keymap: %w", err))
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
	if verifyErr := verifyKeyboardInput(conn, root, target, payload, symbols); verifyErr != nil {
		return failure("verification", verifyErr)
	}
	verified := float64(time.Since(start)) / float64(time.Millisecond)
	return emit(receipt{OK: true, Value: &elapsed, Diagnostics: map[string]float64{"verified_ms": verified}})
}

func verifyKeyboardInput(conn *xgb.Conn, root, target xproto.Window, payload string, symbols map[xproto.Keycode]xproto.Keysym) error {
	// Fence the independent observer before inspecting its event queue.
	if _, err := xproto.QueryPointer(conn, root).Reply(); err != nil {
		return err
	}
	for _, character := range payload {
		event, err := nextKeyboardEvent(conn)
		press, ok := event.(xproto.KeyPressEvent)
		if err != nil || !ok || press.Event != target || press.State != 0 || symbols[press.Detail] != xproto.Keysym(character) {
			return fmt.Errorf("invalid press for %q: %v %w", character, event, err)
		}
		event, err = nextKeyboardEvent(conn)
		release, ok := event.(xproto.KeyReleaseEvent)
		if err != nil || !ok || release.Event != target || release.Detail != press.Detail {
			return fmt.Errorf("invalid release for %q: %v %w", character, event, err)
		}
	}
	if event, err := nextKeyboardEvent(conn); event != nil || err != nil {
		return fmt.Errorf("unexpected additional key event: %v %w", event, err)
	}
	return nil
}

func nextKeyboardEvent(conn *xgb.Conn) (xgb.Event, xgb.Error) {
	for {
		event, err := conn.PollForEvent()
		if _, mapping := event.(xproto.MappingNotifyEvent); !mapping || err != nil {
			return event, err
		}
	}
}
