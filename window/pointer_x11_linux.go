package window

import (
	"context"
	"encoding/binary"
	"fmt"
	"strconv"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// UnderPointer follows the X server's hit path through reparenting frames.
// A frame alone cannot identify a client. Never search its other children.
func (b *X11Backend) UnderPointer(ctx context.Context) (Info, error) {
	if err := b.beginOperation(); err != nil {
		return Info{}, err
	}
	defer b.endOperation()
	// Ordinary enumeration may fall back to unmanaged root children.
	ids := make(map[xproto.Window]bool)
	present, err := b.visitClientList(ctx, nil, nil, func(page []byte, _ uint32) {
		for len(page) > 0 {
			ids[xproto.Window(binary.LittleEndian.Uint32(page))] = true
			page = page[4:]
		}
	})
	delete(ids, xproto.WindowNone)
	if err != nil {
		return Info{}, err
	}
	if !present {
		return Info{}, fmt.Errorf("pointer selection requires _NET_CLIENT_LIST: %w", ErrNotSupported)
	}
	hit, err := b.pointerClient(ctx, ids)
	if err != nil {
		return Info{}, err
	}
	if err := b.checkPointerClient(hit); err != nil {
		return Info{}, err
	}
	return b.InfoByID(ctx, strconv.FormatUint(uint64(hit), 10))
}

func (b *X11Backend) pointerClient(ctx context.Context, ids map[xproto.Window]bool) (xproto.Window, error) {
	var hit xproto.Window
	var x, y int16
	node := b.root
	for depth := 0; node != 0; depth++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if depth >= 64 {
			return 0, fmt.Errorf("pointer path too deep: %w", ErrNotSupported)
		}
		r, err := b.conn.QueryPointer(node).Reply()
		if err != nil {
			return 0, err
		}
		if r == nil || !r.SameScreen || r.Root != b.root || depth > 0 && (r.RootX != x || r.RootY != y) {
			return 0, fmt.Errorf("unstable pointer path: %w", ErrNotSupported)
		}
		x, y, node = r.RootX, r.RootY, r.Child
		if ids[node] {
			if hit != 0 {
				return 0, fmt.Errorf("multiple clients on pointer path: %w", ErrWindowAmbiguous)
			}
			hit = node
		}
	}
	if hit == 0 {
		return 0, ErrWindowNotFound
	}
	return hit, nil
}

func (b *X11Backend) checkPointerClient(id xproto.Window) error {
	a, err := b.conn.GetWindowAttributes(id).Reply()
	if err != nil {
		return err
	}
	if a == nil || a.Class != xproto.WindowClassInputOutput || a.OverrideRedirect || a.MapState != xproto.MapStateViewable {
		return ErrNotSupported
	}
	return b.checkPointerType(id)
}

func (b *X11Backend) checkPointerType(id xproto.Window) error {
	const kind = "_NET_WM_WINDOW_TYPE"
	const normal = "_NET_WM_WINDOW_TYPE_NORMAL"
	atom, err := b.conn.InternAtom(true, uint16(len(kind)), kind).Reply()
	if err != nil {
		return err
	}
	if atom == nil || atom.Atom == 0 {
		return ErrNotSupported
	}
	prop, err := b.conn.GetProperty(false, id, atom.Atom, xproto.AtomAtom, 0, 1).Reply()
	if err != nil {
		return err
	}
	if prop == nil || prop.Type != xproto.AtomAtom || prop.Format != 32 || len(prop.Value) != 4 {
		return fmt.Errorf("cannot verify X11 window type: %w", ErrNotSupported)
	}
	want, err := b.conn.InternAtom(true, uint16(len(normal)), normal).Reply()
	if err != nil {
		return err
	}
	if want == nil || want.Atom == 0 || uint32(want.Atom) != binary.LittleEndian.Uint32(prop.Value) {
		return fmt.Errorf("pointer is not on a normal X11 client: %w", ErrNotSupported)
	}
	return nil
}
