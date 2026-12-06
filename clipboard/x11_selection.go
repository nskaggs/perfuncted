package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// readX11Selection claims only UTF8_STRING conversions. After conversion is
// requested, only an explicit refusal permits a second request via the helper.
//
//nolint:gocyclo // Selection negotiation owns one temporary X11 requestor and its cleanup across the conversion handshake.
func readX11Selection(ctx context.Context, display string, primary bool) (value string, accepted bool, err error) {
	conn, err := xgb.NewConnDisplayContext(ctx, display)
	if err != nil {
		return "", false, err
	}
	defer conn.Abort()

	setup := xproto.Setup(conn)
	if conn.DefaultScreen < 0 || conn.DefaultScreen >= len(setup.Roots) {
		return "", false, errors.New("clipboard X11: missing default screen")
	}
	root := setup.Roots[conn.DefaultScreen].Root
	id, err := conn.NewId()
	if err != nil {
		return "", false, err
	}
	requestor := xproto.Window(id)
	create := xproto.CreateWindowChecked(conn, 0, requestor, root, 0, 0, 1, 1, 0,
		xproto.WindowClassInputOnly, 0, xproto.CwEventMask, []uint32{xproto.EventMaskPropertyChange})
	utf8 := xproto.InternAtom(conn, false, 11, "UTF8_STRING")
	incremental := xproto.InternAtom(conn, false, 4, "INCR")
	selection := xproto.Atom(xproto.AtomPrimary)
	if !primary {
		reply, atomErr := xproto.InternAtom(conn, false, 9, "CLIPBOARD").Reply()
		if atomErr != nil {
			return "", false, atomErr
		}
		selection = reply.Atom
	}
	target, err := utf8.Reply()
	if err != nil {
		return "", false, err
	}
	incr, err := incremental.Reply()
	if err != nil {
		return "", false, err
	}
	if err := create.Check(); err != nil {
		return "", false, err
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}

	// The requestor is private to this transfer, so a predefined atom
	// suffices as its property name without allocating another server atom.
	const property = xproto.AtomString
	xproto.ConvertSelection(conn, requestor, selection, target.Atom, property, xproto.TimeCurrentTime)
	for {
		event, err := conn.WaitForEvent()
		if err != nil {
			return "", true, err
		}
		if event == nil {
			return "", true, io.EOF
		}
		notify, ok := event.(xproto.SelectionNotifyEvent)
		if !ok || notify.Requestor != requestor || notify.Selection != selection || notify.Target != target.Atom {
			continue
		}
		switch notify.Property {
		case xproto.AtomNone:
			return "", false, nil
		case property:
			value, err := readX11SelectionProperty(conn, requestor, property, target.Atom, incr.Atom)
			return value, true, err
		default:
			return "", true, errors.New("clipboard X11: unexpected selection property")
		}
	}
}

//nolint:gocyclo // INCR transfer acknowledgement, byte limits, property framing and cancellation are one receive state machine.
func readX11SelectionProperty(conn *xgb.Conn, requestor xproto.Window, property, target, incr xproto.Atom) (string, error) {
	reply, err := getX11SelectionProperty(conn, requestor, property, maxExternalClipboardBytes)
	if err != nil {
		return "", err
	}
	if reply.Type == target && reply.Format == 8 {
		return string(reply.Value), nil
	}
	if reply.Type != incr || reply.Format != 32 || (len(reply.Value) != 0 && len(reply.Value) != 4) {
		return "", fmt.Errorf("clipboard X11: unexpected selection format (type %d, format %d, length %d)",
			reply.Type, reply.Format, len(reply.Value))
	}
	// Some owners start INCR with an empty marker and provide no lower bound.
	var lowerBound uint32
	if len(reply.Value) == 4 {
		lowerBound = binary.LittleEndian.Uint32(reply.Value)
	}
	if lowerBound > maxExternalClipboardBytes {
		return "", x11SelectionTooLarge()
	}
	// GetProperty deleted the INCR marker. The owner now supplies chunks,
	// waiting for each deletion before writing the next one.
	var text strings.Builder
	var pending [8][]byte
	var count, received int
	for {
		event, eventErr := conn.WaitForEvent()
		if eventErr != nil {
			return "", eventErr
		}
		if event == nil {
			return "", io.EOF
		}
		notify, ok := event.(xproto.PropertyNotifyEvent)
		if !ok || notify.Window != requestor || notify.Atom != property || notify.State != xproto.PropertyNewValue {
			continue
		}
		reply, err := getX11SelectionProperty(conn, requestor, property, maxExternalClipboardBytes-received)
		if err != nil {
			return "", err
		}
		if reply.Type != target || reply.Format != 8 {
			return "", errors.New("clipboard X11: unexpected selection chunk format")
		}
		last := len(reply.Value) == 0
		received += len(reply.Value)
		if count > 0 && (last || count == len(pending)) {
			// Keep common transfers in their reply buffers until the final
			// size is known. Bound retained frames when an owner sends many
			// tiny chunks, then stream any remaining data into the builder.
			size := received
			if !last {
				size = max(size, int(lowerBound))
			}
			text.Grow(size)
			for i := range count {
				text.Write(pending[i])
				pending[i] = nil
			}
			count = 0
		}
		if last {
			return text.String(), nil
		}
		if text.Len() == 0 {
			pending[count] = reply.Value
			count++
		} else {
			text.Write(reply.Value)
		}
	}
}

func getX11SelectionProperty(conn *xgb.Conn, requestor xproto.Window, property xproto.Atom, remaining int) (*xproto.GetPropertyReply, error) {
	units := uint32((remaining + 3) / 4)
	reply, err := xproto.GetProperty(conn, true, requestor, property, xproto.GetPropertyTypeAny, 0, units).Reply()
	if err != nil {
		return nil, err
	}
	if reply == nil {
		return nil, errors.New("clipboard X11: missing selection property reply")
	}
	if reply.BytesAfter != 0 || len(reply.Value) > remaining {
		return nil, x11SelectionTooLarge()
	}
	return reply, nil
}

func x11SelectionTooLarge() error {
	return fmt.Errorf("clipboard selection exceeds %d bytes: %w", maxExternalClipboardBytes, executil.ErrOutputLimit)
}
