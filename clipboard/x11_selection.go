package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xfixes"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// xclip forks before flushing SetSelectionOwner. Subscribe before launching
// it so an immediate paste need not race the child. Observe only ownership,
// never request the previous contents or consume a one-shot selection.
func (c *extCmdClipboard) publishX11(ctx context.Context, text string) error {
	conn, selection := observeX11Clipboard(ctx, c.x11Display)
	if conn == nil {
		// Preserve helper-only operation on servers without XFIXES.
		return c.runClipboardWriter(ctx, text)
	}
	defer conn.Abort()
	if err := c.runClipboardWriter(ctx, text); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	stop := context.AfterFunc(wait, conn.Abort)
	defer stop()
	for {
		event, err := conn.WaitForEvent()
		if wait.Err() != nil {
			return fmt.Errorf("clipboard set: waiting for X11 ownership: %w", wait.Err())
		}
		if err != nil || event == nil {
			return errors.New("clipboard set: lost X11 ownership notification")
		}
		if change, ok := event.(xfixes.SelectionNotifyEvent); ok && change.Selection == selection && change.Owner != 0 {
			return nil
		}
	}
}

func observeX11Clipboard(ctx context.Context, display string) (*xgb.Conn, xproto.Atom) {
	setup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := xgb.NewConnDisplayRootSetupContext(setup, display)
	if err != nil {
		return nil, 0
	}
	stop := context.AfterFunc(setup, conn.Abort)
	selection := subscribeX11Clipboard(conn)
	if !stop() || selection == 0 {
		conn.Abort()
		return nil, 0
	}
	return conn, selection
}

func subscribeX11Clipboard(conn *xgb.Conn) xproto.Atom {
	screen, ok := x11.DefaultRootGeometry(conn)
	if !ok || xfixes.Init(conn) != nil {
		return 0
	}
	if _, err := xfixes.QueryVersion(conn, 1, 0).Reply(); err != nil {
		return 0
	}
	atom, err := xproto.InternAtom(conn, false, 9, "CLIPBOARD").Reply()
	if err != nil || atom == nil {
		return 0
	}
	if err := xfixes.SelectSelectionInputChecked(conn, screen.Root, atom.Atom, xfixes.SelectionEventMaskSetSelectionOwner).Check(); err != nil {
		return 0
	}
	return atom.Atom
}

// readX11Selection prefers UTF8_STRING and retries an explicit refusal with the
// same UTF8_STRING/STRING order as the xclip reader.
//
//nolint:gocyclo // Selection negotiation owns one temporary X11 requestor and its cleanup across the conversion handshake.
func readX11Selection(ctx context.Context, display string, primary bool) (value string, accepted bool, err error) {
	conn, err := xgb.NewConnDisplayInlineEventContext(ctx, display)
	if err != nil {
		return "", false, err
	}
	defer conn.Abort()

	screen, ok := x11.DefaultRootGeometry(conn)
	if !ok {
		return "", false, errors.New("clipboard X11: missing default screen")
	}
	id, err := conn.NewId()
	if err != nil {
		return "", false, err
	}
	requestor := xproto.Window(id)
	names := []string{"UTF8_STRING", "INCR", "CLIPBOARD"}
	if primary {
		names = names[:2]
	}
	var atoms [3]xproto.Atom
	atoms[2] = xproto.AtomPrimary
	if createErr := xproto.CreatePropertyWindow(conn, requestor, screen.Root, names, atoms[:len(names)]); createErr != nil {
		return "", false, createErr
	}
	target, incr, selection := atoms[0], atoms[1], atoms[2]
	if cancelErr := ctx.Err(); cancelErr != nil {
		return "", false, cancelErr
	}

	value, accepted, err = requestX11Selection(conn, requestor, selection, target, incr)
	if accepted || err != nil {
		return value, accepted, err
	}
	if selectionErr := ctx.Err(); selectionErr != nil {
		return "", false, selectionErr
	}
	// SelectionNotify with no property also covers refused conversions.
	// Ask the server whether there is an owner before reporting it unset.
	owner, ownerErr := xproto.GetSelectionOwner(conn, selection).Reply()
	if ownerErr == nil && owner != nil && owner.Owner == 0 {
		return "", true, ErrSelectionUnset
	}

	// The helper retry previously opened a fresh requestor. Keep that
	// boundary so a late response to the first request cannot satisfy it.
	retryID, err := conn.NewId()
	if err != nil {
		return "", false, err
	}
	retry := xproto.Window(retryID)
	if err := xproto.CreatePropertyWindow(conn, retry, screen.Root, nil, nil); err != nil {
		return "", false, err
	}
	for _, requested := range [...]xproto.Atom{target, xproto.AtomString} {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		value, accepted, err := requestX11Selection(conn, retry, selection, requested, incr)
		if accepted && err == nil && requested == xproto.AtomString {
			value, err = decodeX11SelectionString(value)
		}
		if accepted || err != nil {
			return value, accepted, err
		}
	}
	return "", false, nil
}

// ICCCM STRING is Latin-1. Keep the UTF-8 result within the selection
// byte limit so callers saving clipboard text can also restore it.
func decodeX11SelectionString(value string) (string, error) {
	size := len(value)
	for i := range len(value) {
		if value[i] >= utf8.RuneSelf {
			size++
		}
	}
	if size > maxExternalClipboardBytes {
		return "", x11SelectionTooLarge()
	}
	if size == len(value) {
		return value, nil
	}
	var decoded strings.Builder
	decoded.Grow(size)
	for i := range len(value) {
		decoded.WriteRune(rune(value[i]))
	}
	return decoded.String(), nil
}

func requestX11Selection(conn *xgb.Conn, requestor xproto.Window, selection, target, incr xproto.Atom) (string, bool, error) {
	// The requestor is private to this transfer, so a predefined atom
	// suffices as its property name without allocating another server atom.
	const property = xproto.AtomString
	accepted, err := requestX11SelectionProperty(conn, requestor, selection, target, property)
	if !accepted || err != nil {
		return "", accepted, err
	}
	value, err := readX11SelectionProperty(conn, requestor, property, target, incr)
	return value, true, err
}

func requestX11SelectionProperty(conn *xgb.Conn, requestor xproto.Window, selection, target, property xproto.Atom) (bool, error) {
	xproto.ConvertSelection(conn, requestor, selection, target, property, xproto.TimeCurrentTime)
	for {
		event, err := conn.WaitForEvent()
		if err != nil {
			return true, err
		}
		if event == nil {
			return true, io.EOF
		}
		notify, ok := event.(xproto.SelectionNotifyEvent)
		if !ok || notify.Requestor != requestor || notify.Selection != selection || notify.Target != target {
			continue
		}
		switch notify.Property {
		case xproto.AtomNone:
			return false, nil
		case property:
			return true, nil
		default:
			return true, errors.New("clipboard X11: unexpected selection property")
		}
	}
}

func confirmX11ClipboardPlainText(ctx context.Context, display string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := xgb.NewConnDisplayInlineEventContext(ctx, display)
	if err != nil {
		return fmt.Errorf("clipboard X11: verify selection formats: %w", err)
	}
	defer conn.Abort()

	screen, ok := x11.DefaultRootGeometry(conn)
	if !ok {
		return errors.New("clipboard X11: missing default screen")
	}
	id, err := conn.NewId()
	if err != nil {
		return err
	}
	requestor := xproto.Window(id)
	var atoms [2]xproto.Atom
	if createErr := xproto.CreatePropertyWindow(conn, requestor, screen.Root, []string{"CLIPBOARD", "TARGETS"}, atoms[:]); createErr != nil {
		return createErr
	}
	selection, targets := atoms[0], atoms[1]
	owner, err := xproto.GetSelectionOwner(conn, selection).Reply()
	if err != nil {
		return err
	}
	if owner == nil {
		return errors.New("clipboard X11: could not verify selection owner")
	}
	if owner.Owner == xproto.WindowNone {
		return ctx.Err()
	}

	plain, err := x11SelectionOffersOnlyPlainText(conn, requestor, selection, targets)
	if err != nil {
		return fmt.Errorf("clipboard X11: verify selection formats: %w", err)
	}
	if !plain {
		return errors.New("clipboard X11: temporary write requires a verified plain-text or unset selection")
	}
	// No server grab spans conversion, which needs the current owner to
	// respond. Recheck the owner before the subsequent helper write.
	latest, err := xproto.GetSelectionOwner(conn, selection).Reply()
	if err != nil {
		return err
	}
	if latest == nil || latest.Owner != owner.Owner {
		return errors.New("clipboard X11: selection owner changed while checking formats")
	}
	return ctx.Err()
}

func x11SelectionOffersOnlyPlainText(conn *xgb.Conn, requestor xproto.Window, selection, targets xproto.Atom) (bool, error) {
	const property = xproto.AtomString
	accepted, err := requestX11SelectionProperty(conn, requestor, selection, targets, property)
	if !accepted || err != nil {
		return false, err
	}
	// TARGETS is a list of format atoms. Bound the reply and fail closed
	// when the owner does not supply a complete list.
	const maxTargets = 128
	reply, err := xproto.GetProperty(conn, true, requestor, property, xproto.AtomAtom, 0, maxTargets).Reply()
	if err != nil {
		return false, err
	}
	if reply == nil || reply.Type != xproto.AtomAtom || reply.Format != 32 || reply.BytesAfter != 0 || len(reply.Value)%4 != 0 || len(reply.Value) > 4*maxTargets {
		return false, nil
	}
	var names [maxTargets]xproto.GetAtomNameCookie
	count := len(reply.Value) / 4
	for i := range count {
		atom := xproto.Atom(binary.LittleEndian.Uint32(reply.Value[i*4:]))
		names[i] = xproto.GetAtomName(conn, atom)
	}
	return x11PlainTextTargetNames(names[:count])
}

func x11PlainTextTargetNames(names []xproto.GetAtomNameCookie) (bool, error) {
	plain := false
	for _, cookie := range names {
		name, err := cookie.Reply()
		if err != nil {
			return false, err
		}
		if name == nil {
			return false, nil
		}
		switch name.Name {
		case "TARGETS", "TIMESTAMP", "MULTIPLE", "SAVE_TARGETS":
		case "UTF8_STRING", "STRING", "TEXT", "COMPOUND_TEXT", "text/plain", "text/plain;charset=utf-8":
			plain = true
		default:
			return false, nil
		}
	}
	return plain, nil
}

//nolint:gocyclo // INCR transfer acknowledgement, byte limits, property framing and cancellation are one receive state machine.
func readX11SelectionProperty(conn *xgb.Conn, requestor xproto.Window, property, target, incr xproto.Atom) (string, error) {
	reply, err := getX11SelectionProperty(conn, requestor, property, maxExternalClipboardBytes)
	if err != nil {
		return "", err
	}
	if reply.Type == target && reply.Format == 8 {
		// A normal GetProperty reply owns the entire frame, including a 32-byte
		// header and up to three padding bytes. Transfer ownership only for
		// substantial values with no excess payload. No writer retains the frame.
		if n := len(reply.Value); n >= 4096 && reply.Length == uint32((n+3)/4) {
			return unsafe.String(unsafe.SliceData(reply.Value), n), nil
		}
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
		const streamChunk = (1 << 20) - 32 // The wire header counts toward the streaming threshold.
		if count == 1 && len(pending[0]) >= streamChunk && len(reply.Value) >= streamChunk {
			return readLargeX11Selection(conn, requestor, property, target, pending[0], reply.Value, int(lowerBound))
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
				// Once the transfer has consumed half the limit without a
				// useful size hint, reserve the remaining bounded capacity.
				// Another growth would copy the entire accumulated value.
				if size == received && received >= maxExternalClipboardBytes/2 {
					size = maxExternalClipboardBytes
				}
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

//nolint:gocyclo // Selection event matching, payload bounds and incremental storage are one receive state machine.
func readLargeX11Selection(conn *xgb.Conn, requestor xproto.Window, property, target xproto.Atom, first, second []byte, hint int) (string, error) {
	received := len(first) + len(second)
	// Reserve for another two full chunks and a small tail. Larger transfers
	// need at most one more growth, up to the existing selection limit.
	reserve := min(maxExternalClipboardBytes, max(hint, 2*received+(64<<10)))
	var data []byte
	for {
		event, err := conn.WaitForEvent()
		if err != nil {
			return "", err
		}
		if event == nil {
			return "", io.EOF
		}
		notify, ok := event.(xproto.PropertyNotifyEvent)
		if !ok || notify.Window != requestor || notify.Atom != property || notify.State != xproto.PropertyNewValue {
			continue
		}

		var last bool
		remaining := maxExternalClipboardBytes - received
		chunkErr := xproto.VisitDeletedProperty(conn, requestor, property, uint32((remaining+3)/4), func(header []byte, payload io.Reader) error {
			count := uint64(xgb.Get32(header[16:]))
			wireSize := uint64(xgb.Get32(header[4:])) * 4
			if header[1] != 8 || xproto.Atom(xgb.Get32(header[8:])) != target || count > wireSize {
				return errors.New("clipboard X11: unexpected selection chunk format")
			}
			if xgb.Get32(header[12:]) != 0 || count > uint64(remaining) {
				return x11SelectionTooLarge()
			}
			if count == 0 {
				last = true
				return nil
			}
			total := received + int(count)
			if total > cap(data) {
				next := make([]byte, received, max(reserve, total))
				if data == nil {
					copy(next, first)
					copy(next[len(first):], second)
					first, second = nil, nil
				} else {
					copy(next, data)
				}
				data = next
				reserve = maxExternalClipboardBytes
			}
			data = data[:total]
			_, err := io.ReadFull(payload, data[received:])
			return err
		})
		if chunkErr != nil {
			return "", chunkErr
		}
		if last {
			if data == nil {
				data = append(make([]byte, 0, received), first...)
				data = append(data, second...)
			}
			// The frames and growable storage belong to this request. The
			// returned string leaves no writer to the backing memory.
			return unsafe.String(unsafe.SliceData(data), len(data)), nil
		}
		received = len(data)
	}
}
