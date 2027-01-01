package input

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/bendahl/uinput"
	"github.com/nskaggs/perfuncted/v2/internal/keymap"
	"golang.org/x/sys/unix"
)

func syntheticRemoteLayout() *eiKeyboardLayout {
	group := make(map[uint32]eiKeyStroke)
	for name, code := range keyCode {
		if sym, ok := gnomeNamedKeyval(keymap.Key(name)); ok && code != 0 {
			group[sym] = eiKeyStroke{code: uint32(code)}
		}
	}
	for r, entry := range qwertyRuneMap() {
		if r < ' ' || r > '~' {
			continue
		}
		stroke := eiKeyStroke{code: uint32(entry.keycode)}
		if entry.shift {
			stroke.mods = []uint32{uinput.KeyLeftshift}
		}
		group[uint32(r)] = stroke
	}
	return &eiKeyboardLayout{groups: []map[uint32]eiKeyStroke{group}}
}

func syntheticRemoteKeyCode(name string) (uint32, error) {
	id, err := namedKeyIdentity(name)
	if err != nil {
		return 0, err
	}
	sender := &eiSender{layout: syntheticRemoteLayout()}
	stroke, err := sender.resolveKey(name, id, 0)
	return stroke.code, err
}

func TestRemoteDesktopKeyMapAbsentAllowsOnlyPhysicalInput(t *testing.T) {
	sender := &eiSender{keyboard: 5, keyboardDev: 6}
	b := &RemoteDesktopBackend{sender: sender}
	if plans, err := b.planKeyActions([]keySend{{key: "evdev:86"}, {key: "y"}}, 0); plans != nil || !errors.Is(err, ErrNotSupported) {
		t.Fatalf("layoutless logical input: plans=%v err=%v", plans, err)
	}
	plans, err := b.planKeyActions([]keySend{{key: "evdev:86"}}, 0)
	if err != nil || len(plans) != 1 || plans[0].code != 86 {
		t.Fatalf("explicit ISO key: plans=%v err=%v", plans, err)
	}
}

func TestRemoteDesktopReleaseUsesOriginalCodeAfterGroupChange(t *testing.T) {
	b, peer := newWireObservedRemoteDesktop(t)
	kb := syntheticRemoteLayout()
	german := map[uint32]eiKeyStroke{'y': {code: uinput.KeyZ}, 'z': {code: uinput.KeyY}}
	kb.groups = append(kb.groups, german)
	b.sender.layout = kb
	b.sender.modifiers.Store(&eiKeyboardModifiers{group: 0})
	ctx := t.Context()
	frame := func(wantCode, wantState uint32) {
		t.Helper()
		event, err := readSyntheticEISFrame(peer)
		if err != nil || event.object != b.sender.keyboard || len(event.body) != 8 {
			t.Fatalf("keyboard event: %v, %v", event, err)
		}
		if code, state := binary.NativeEndian.Uint32(event.body[:4]), binary.NativeEndian.Uint32(event.body[4:]); code != wantCode || state != wantState {
			t.Fatalf("keyboard event %d/%d, want %d/%d", code, state, wantCode, wantState)
		}
		if _, err := readSyntheticEISFrame(peer); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.KeyDown(ctx, "Y"); err != nil {
		t.Fatal(err)
	}
	frame(uinput.KeyY, 1)
	b.sender.modifiers.Store(&eiKeyboardModifiers{group: 1})
	if err := b.Type(ctx, "{y up}{y}"); err != nil {
		t.Fatal(err)
	}
	frame(uinput.KeyY, 0)
	frame(uinput.KeyZ, 1)
	frame(uinput.KeyZ, 0)
}

func writeSyntheticEIKeyboard(conn *net.UnixConn, object uint64, before, after []byte) error {
	var keycodes, symbols strings.Builder
	for sym, stroke := range syntheticRemoteLayout().groups[0] {
		if len(stroke.mods) != 0 {
			continue
		}
		fmt.Fprintf(&keycodes, "<K%d> = %d;\n", stroke.code, stroke.code+8)
		fmt.Fprintf(&symbols, "key <K%d> { [ %#x ] };\n", stroke.code, sym)
	}
	raw := fmt.Sprintf("xkb_keymap { xkb_keycodes \"test\" { minimum=8; maximum=255;\n%s }; xkb_types \"test\" { type \"ONE_LEVEL\" { modifiers=None; }; }; xkb_compatibility \"test\" {}; xkb_symbols \"test\" {\n%s }; };\x00", &keycodes, &symbols)
	fd, err := unix.MemfdCreate("pf-eis-test-keymap", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), "pf-eis-test-keymap")
	defer file.Close()
	if _, err := file.WriteString(raw); err != nil {
		return err
	}
	body := append(eiU32(1), eiU32(uint32(len(raw)))...)
	stream := append([]byte(nil), before...)
	stream = append(stream, eiRequest(object, 1, body)...)
	stream = append(stream, after...)
	_, _, err = conn.WriteMsgUnix(stream, unix.UnixRights(fd), nil)
	return err
}

func TestEISKeyboardKeymapRejectsShortFileAndClosesDescriptor(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "keymap")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	fd, err := unix.Dup(int(file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	const keyboard = eiServerIDFloor + 7
	event := eiMessage{object: keyboard, opcode: 1, body: append(eiU32(1), eiU32(100)...)}
	pending := []int{fd}
	if err := event.readKeymap(map[uint64]bool{keyboard: true}, &pending); err != nil {
		t.Fatal(err)
	}
	if event.keymap != nil || len(pending) != 0 {
		t.Fatalf("truncated map accepted: %v, queued descriptors %v", event.keymap, pending)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatalf("received descriptor still open: %v", err)
	}
}
