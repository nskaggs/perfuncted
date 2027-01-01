//go:build linux

package window

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

const (
	x11DesktopLimit = 4096
	x11AllDesktops  = ^uint32(0)
)

type x11DesktopState struct {
	prefix  string
	count   uint32
	current uint32
}

func (s x11DesktopState) id(index uint32) string {
	return s.prefix + strconv.FormatUint(uint64(index+1), 10)
}

func (s x11DesktopState) index(id string) (uint32, error) {
	value, hasPrefix := strings.CutPrefix(id, s.prefix)
	position, err := strconv.ParseUint(value, 10, 32)
	if !hasPrefix || err != nil || position == 0 || position > uint64(s.count) || s.id(uint32(position-1)) != id {
		return 0, ErrDesktopNotFound
	}
	return uint32(position - 1), nil
}

func x11DesktopScalar(cookie x11.GetPropertyCookie, propertyType xproto.Atom) (uint32, error) {
	reply, err := cookie.Reply()
	if err != nil {
		return 0, err
	}
	if reply == nil || reply.Type != propertyType || reply.Format != 32 || reply.BytesAfter != 0 || len(reply.Value) != 4 {
		return 0, ErrNotSupported
	}
	return binary.LittleEndian.Uint32(reply.Value), nil
}

func (b *X11Backend) desktopState(ctx context.Context) (x11DesktopState, error) {
	if err := ctx.Err(); err != nil {
		return x11DesktopState{}, err
	}
	if b.atomNetNumberOfDesktops == 0 || b.atomNetCurrentDesktop == 0 || b.atomNetSupportingWMCheck == 0 {
		return x11DesktopState{}, ErrNotSupported
	}
	countReply := b.conn.GetProperty(false, b.root, b.atomNetNumberOfDesktops, xproto.AtomCardinal, 0, 1)
	currentReply := b.conn.GetProperty(false, b.root, b.atomNetCurrentDesktop, xproto.AtomCardinal, 0, 1)
	managerReply := b.conn.GetProperty(false, b.root, b.atomNetSupportingWMCheck, xproto.AtomWindow, 0, 1)
	count, err := x11DesktopScalar(countReply, xproto.AtomCardinal)
	if err != nil {
		return x11DesktopState{}, err
	}
	current, err := x11DesktopScalar(currentReply, xproto.AtomCardinal)
	if err != nil {
		return x11DesktopState{}, err
	}
	manager, err := x11DesktopScalar(managerReply, xproto.AtomWindow)
	if err != nil {
		return x11DesktopState{}, err
	}
	if count == 0 || count > x11DesktopLimit || current >= count || manager == 0 || manager == uint32(b.root) {
		return x11DesktopState{}, fmt.Errorf("window/x11: invalid desktop inventory: %w", ErrNotSupported)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return x11DesktopState{}, ctxErr
	}
	if managerErr := b.validateDesktopManager(xproto.Window(manager)); managerErr != nil {
		return x11DesktopState{}, managerErr
	}
	prefix := fmt.Sprintf("x11:%x/%x/", b.root, manager)
	return x11DesktopState{prefix: prefix, count: count, current: current}, nil
}

func (b *X11Backend) validateDesktopManager(manager xproto.Window) error {
	// The root property can outlive the manager. EWMH requires the supporting
	// window to carry the same property and point to itself.
	cookie := b.conn.GetProperty(false, manager, b.atomNetSupportingWMCheck, xproto.AtomWindow, 0, 1)
	self, err := x11DesktopScalar(cookie, xproto.AtomWindow)
	var gone xproto.WindowError
	if errors.As(err, &gone) {
		return fmt.Errorf("window/x11: desktop manager window disappeared: %w", ErrNotSupported)
	}
	if err != nil {
		return err
	}
	if xproto.Window(self) != manager {
		return fmt.Errorf("window/x11: invalid desktop manager self-reference: %w", ErrNotSupported)
	}
	return nil
}

// ListDesktops lists the X11 window manager's currently defined numbered desktop slots.
func (b *X11Backend) ListDesktops(ctx context.Context) ([]DesktopInfo, error) {
	ctx = contextutil.Default(ctx)
	if err := b.beginOperation(); err != nil {
		return nil, err
	}
	defer b.endOperation()
	state, err := b.desktopState(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	if b.atomNetDesktopNames != 0 && b.atomUTF8String != 0 {
		reply, err := b.conn.GetProperty(false, b.root, b.atomNetDesktopNames, b.atomUTF8String, 0, 16*1024).Reply()
		if err != nil {
			return nil, err
		}
		if reply != nil && reply.Type == b.atomUTF8String && reply.Format == 8 && reply.BytesAfter == 0 {
			names = strings.SplitN(string(reply.Value), "\x00", int(state.count)+1)
		}
	}
	desktops := make([]DesktopInfo, state.count)
	for i := range desktops {
		desktops[i] = DesktopInfo{ID: state.id(uint32(i)), Position: i + 1, Current: uint32(i) == state.current}
		if i < len(names) {
			desktops[i].Name = strings.ToValidUTF8(names[i], "\uFFFD")
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return desktops, nil
}

// SwitchDesktop selects an existing numbered X11 desktop.
func (b *X11Backend) SwitchDesktop(ctx context.Context, id string) error {
	ctx = contextutil.Default(ctx)
	if err := b.beginOperation(); err != nil {
		return err
	}
	defer b.endOperation()
	state, err := b.desktopState(ctx)
	if err != nil {
		return err
	}
	index, err := state.index(id)
	if err != nil {
		return err
	}
	if index == state.current {
		contextutil.RecordDesktopSwitchObservation(ctx)
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return x11MutationResult(ctx, "switch desktop", b.conn.SendClientMessage32(
		b.root, b.root, x11ManagerMask, b.atomNetCurrentDesktop, [5]uint32{index, uint32(xproto.TimeCurrentTime)}))
}

// SetWindowDesktopByID assigns a managed X11 window to an existing desktop.
func (b *X11Backend) SetWindowDesktopByID(ctx context.Context, windowID, desktopID string) error {
	ctx = contextutil.Default(ctx)
	win, err := x11WindowID(windowID)
	if err != nil {
		return err
	}
	if beginErr := b.beginOperation(); beginErr != nil {
		return beginErr
	}
	defer b.endOperation()
	state, err := b.desktopState(ctx)
	if err != nil {
		return err
	}
	index, err := state.index(desktopID)
	if err != nil {
		return err
	}
	if b.atomNetWMDesktop == 0 {
		return ErrNotSupported
	}
	membership, err := b.containsClientWindow(ctx, win, nil, nil, nil)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !membership.found {
		return ErrWindowNotFound
	}
	// Source 2 is an explicit pager or desktop utility request.
	return x11MutationResult(ctx, "set desktop", b.conn.SendClientMessage32(
		b.root, win, x11ManagerMask, b.atomNetWMDesktop, [5]uint32{index, 2}))
}

// DesktopAssignmentInfoByID verifies the identity and assignment of one X11 client.
func (b *X11Backend) DesktopAssignmentInfoByID(ctx context.Context, id string) (Info, error) {
	ctx = contextutil.Default(ctx)
	info, err := b.IdentityByID(ctx, id)
	if err != nil {
		return Info{}, err
	}
	if beginErr := b.beginOperation(); beginErr != nil {
		return Info{}, beginErr
	}
	defer b.endOperation()
	state, err := b.desktopState(ctx)
	if err != nil {
		return Info{}, err
	}
	win := xproto.Window(info.ID)
	index, err := x11DesktopScalar(b.conn.GetProperty(false, win, b.atomNetWMDesktop, xproto.AtomCardinal, 0, 1), xproto.AtomCardinal)
	if err != nil {
		return Info{}, err
	}
	if index == x11AllDesktops {
		info.OnAllDesktops = true
	} else if index < state.count {
		info.DesktopIDs = state.id(index)
	}
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	return info, nil
}
