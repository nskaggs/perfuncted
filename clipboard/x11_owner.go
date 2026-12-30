package clipboard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

// X11OwnerCommand identifies the CLI's private selection owner subprocess.
const X11OwnerCommand = "__x11-clipboard-owner"
const x11DirectOwnerBytes = 128 << 10

func (c *extCmdClipboard) nativeX11SelectionAvailable() bool {
	return c.x11Display != "" && c.x11Authority == os.Getenv("XAUTHORITY") &&
		c.x11Home == os.Getenv("HOME") && os.Getenv("XAUTHLOCALHOSTNAME") == ""
}

func setTemporaryX11(ctx context.Context, display, text string, register func(func())) error {
	if len(text) > x11DirectOwnerBytes || !utf8.ValidString(text) {
		return errors.New("clipboard X11: temporary owner requires UTF-8 text within the direct property limit")
	}
	setup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := xgb.NewConnDisplayRootSetupContext(setup, display)
	if err != nil {
		return err
	}
	retained := false
	defer func() {
		if !retained {
			conn.Abort()
		}
	}()
	stop := context.AfterFunc(setup, conn.Abort)
	defer stop()
	id, atoms, err := createX11Owner(conn, len(text))
	if err != nil {
		return err
	}
	err = x11.GuardedServerSection(setup, conn, func(section context.Context) error {
		owner, ownerErr := xproto.GetSelectionOwner(conn, atoms[0]).Reply()
		if ownerErr != nil {
			return fmt.Errorf("clipboard X11: observe selection owner: %w", ownerErr)
		}
		if owner == nil || owner.Owner != 0 {
			return errors.New("clipboard X11: selection is no longer unset or its absence could not be confirmed")
		}
		if sectionErr := section.Err(); sectionErr != nil {
			return sectionErr
		}
		return acquireX11Selection(conn, id, atoms[0])
	})
	if err != nil {
		return err
	}
	if !stop() || setup.Err() != nil {
		return setup.Err()
	}
	retained = true
	go func() {
		defer conn.Abort()
		_ = serveX11Selection(conn, id, atoms[0], atoms[1], atoms[2], []byte(text))
	}()
	register(func() { releaseTemporaryX11(ctx, conn, id) })
	return nil
}

func releaseTemporaryX11(ctx context.Context, conn *xgb.Conn, id xproto.Window) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	stop := context.AfterFunc(cleanup, conn.Abort)
	defer stop()
	defer conn.Abort()
	// Destroy only our owner window. The checked request fences its release
	// before the caller verifies whichever selection the server now reports.
	_ = xproto.DestroyWindowChecked(conn, id).Check()
}

// TryX11ClipboardOwner uses a checked native owner for a short host command.
// Fall back to the configured helper only before permission to publish.
func TryX11ClipboardOwner(ctx context.Context, executable, text string) (handled bool, result error) {
	if len(text) > x11DirectOwnerBytes || os.Getenv("XAUTHLOCALHOSTNAME") != "" || !utf8.ValidString(text) {
		return false, nil
	}
	path, err := executil.LookPath("xclip")
	// Alternate helper paths can implement different selection behavior.
	if err != nil || (path != "/usr/bin/xclip" && path != "/bin/xclip") {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	owner, control := startNativeClipboardOwner([]string{executable, X11OwnerCommand}, nil, nil)
	if control == nil {
		return false, nil
	}
	defer control.Close()
	keep := false
	defer func() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			handled, result, keep = true, errors.Join(result, ctxErr), false
		}
		finishDirectOwner(ctx, owner, keep)
	}()
	deadline, _ := ctx.Deadline()
	if err := control.SetDeadline(deadline); err != nil {
		return false, nil
	}
	stop := context.AfterFunc(ctx, func() { _ = control.Close() })
	defer stop()
	handled, result = authorizeX11Selection(ctx, control, text)
	if result != nil || !handled {
		return handled, result
	}
	if !directOwnerAlive(owner) {
		return true, errors.New("clipboard X11: owner exited before completing publication")
	}
	keep = true
	return true, nil
}

func authorizeX11Selection(ctx context.Context, control *os.File, text string) (bool, error) {
	if err := sendX11OwnerInput(control, text); err != nil {
		return false, nil
	}
	var receipt [1]byte
	if _, err := io.ReadFull(control, receipt[:]); err != nil || receipt[0] != 1 {
		return false, nil
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if _, err := control.Write(receipt[:]); err != nil {
		return true, fmt.Errorf("clipboard X11: release owner: %w", err)
	}
	if _, err := io.ReadFull(control, receipt[:]); err != nil || receipt[0] != 1 {
		return true, errors.Join(errors.New("clipboard X11: owner did not confirm publication"), err)
	}
	return true, nil
}

// ServeX11ClipboardOwner owns one checked selection on the private CLI
// subprocess until another owner claims it or the X server disconnects.
func ServeX11ClipboardOwner(control *os.File) error {
	defer control.Close()
	if ownerControlMode(control) != os.ModeSocket {
		return errors.New("clipboard X11: private owner control socket required")
	}
	setupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	deadline, _ := setupCtx.Deadline()
	if deadlineErr := control.SetDeadline(deadline); deadlineErr != nil {
		return deadlineErr
	}
	payload, err := readClipboardOwnerFrame(control, x11DirectOwnerBytes)
	if err != nil {
		return err
	}
	conn, err := xgb.NewConnDisplayRootSetupContext(setupCtx, "")
	if err != nil {
		return err
	}
	defer conn.Abort()
	stop := context.AfterFunc(setupCtx, conn.Abort)
	defer stop()
	id, atoms, err := createX11Owner(conn, len(payload))
	if err != nil {
		return err
	}
	if err := waitX11PublishPermission(setupCtx, control); err != nil {
		return err
	}
	if err := acquireX11Selection(conn, id, atoms[0]); err != nil {
		return err
	}
	if !stop() {
		return setupCtx.Err()
	}
	if _, err := control.Write([]byte{1}); err != nil {
		return err
	}
	_ = control.Close()
	return serveX11Selection(conn, id, atoms[0], atoms[1], atoms[2], payload)
}

func createX11Owner(conn *xgb.Conn, size int) (xproto.Window, [3]xproto.Atom, error) {
	names := [...]string{"CLIPBOARD", "TARGETS", "UTF8_STRING"}
	var atoms [len(names)]xproto.Atom
	// The validated setup header gives the server request limit in four-byte units.
	screen, ok := x11.DefaultRootGeometry(conn)
	if !ok || 24+xgb.Pad(size) > int(conn.MaximumRequestLength())*4 {
		return 0, atoms, errors.New("clipboard X11: payload exceeds direct property request limit")
	}
	id, err := xproto.NewWindowId(conn)
	if err != nil {
		return 0, atoms, err
	}
	created := xproto.CreateWindowChecked(conn, 0, id, screen.Root, 0, 0, 1, 1, 0, xproto.WindowClassInputOnly, 0, 0, nil)
	var cookies [len(names)]xproto.InternAtomCookie
	xproto.InternAtomBatch(conn, names[:], cookies[:])
	for i, cookie := range cookies {
		reply, err := cookie.Reply()
		if err != nil || reply == nil || reply.Atom == 0 {
			return 0, atoms, errors.Join(errors.New("clipboard X11: cannot initialize selection atoms"), err)
		}
		atoms[i] = reply.Atom
	}
	return id, atoms, created.Check()
}

func acquireX11Selection(conn *xgb.Conn, id xproto.Window, selection xproto.Atom) error {
	change := xproto.SetSelectionOwnerChecked(conn, id, selection, xproto.TimeCurrentTime)
	owner, err := xproto.GetSelectionOwner(conn, selection).Reply()
	if err != nil {
		return err
	}
	if err := change.Check(); err != nil {
		return err
	}
	if owner == nil || owner.Owner != id {
		return errors.New("clipboard X11: lost selection acquisition")
	}
	return nil
}

func waitX11PublishPermission(ctx context.Context, control *os.File) error {
	var receipt = [1]byte{1}
	if _, err := control.Write(receipt[:]); err != nil {
		return err
	}
	if _, err := io.ReadFull(control, receipt[:]); err != nil || receipt[0] != 1 {
		return errors.Join(errors.New("clipboard X11: publication permission withheld"), err)
	}
	return ctx.Err()
}

func sendX11OwnerInput(control *os.File, text string) error {
	const headerSize = 4
	var frame [headerSize + 256]byte
	xgb.Put32(frame[:], uint32(len(text)))
	if len(text) <= len(frame)-headerSize {
		n := copy(frame[headerSize:], text)
		_, err := control.Write(frame[:headerSize+n])
		return err
	}
	if _, err := control.Write(frame[:headerSize]); err != nil {
		return err
	}
	_, err := control.WriteString(text)
	return err
}

func serveX11Selection(conn *xgb.Conn, id xproto.Window, selection, targets, utf8Atom xproto.Atom, payload []byte) error {
	latin1 := encodeX11SelectionString(payload)
	var advertised [12]byte
	xgb.Put32(advertised[:], uint32(targets))
	xgb.Put32(advertised[4:], uint32(utf8Atom))
	targetBytes := advertised[:8]
	if latin1 != nil {
		xgb.Put32(advertised[8:], uint32(xproto.AtomString))
		targetBytes = advertised[:]
	}
	for {
		event, protocolErr := conn.WaitForEvent()
		if protocolErr != nil {
			return protocolErr
		}
		if event == nil {
			return nil
		}
		switch event := event.(type) {
		case xproto.SelectionClearEvent:
			if event.Owner == id && event.Selection == selection {
				return nil
			}
		case xproto.SelectionRequestEvent:
			if event.Owner == id && event.Selection == selection {
				replyX11Selection(conn, event, targets, utf8Atom, targetBytes, payload, latin1)
			}
		}
	}
}

func replyX11Selection(conn *xgb.Conn, request xproto.SelectionRequestEvent, targets, utf8Atom xproto.Atom, targetBytes, payload, latin1 []byte) {
	property := request.Property
	if property == xproto.AtomNone {
		property = request.Target
	}
	// Keep UTF-8 for existing text consumers. STRING explicitly
	// requests a different encoding and must be lossless.
	format, kind, value, units := byte(8), utf8Atom, payload, uint32(len(payload))
	switch request.Target {
	case targets:
		format, kind, value, units = 32, xproto.AtomAtom, targetBytes, uint32(len(targetBytes)/4)
	case xproto.AtomString:
		kind, value, units = xproto.AtomString, latin1, uint32(len(latin1))
		if latin1 == nil {
			property = xproto.AtomNone
		}
	}
	if property != xproto.AtomNone {
		change := xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, request.Requestor, property, kind, format, units, value)
		if err := change.Check(); err != nil {
			property = xproto.AtomNone
		}
	}
	receipt := xproto.SelectionNotifyEvent{Time: request.Time, Requestor: request.Requestor, Selection: request.Selection, Target: request.Target, Property: property}
	_ = xproto.SendEventChecked(conn, false, request.Requestor, 0, string(receipt.Bytes())).Check()
}

// encodeX11SelectionString returns nil when the text has no lossless ICCCM
// STRING representation. Reuse ASCII payloads and preserve empty selections.
func encodeX11SelectionString(payload []byte) []byte {
	var latin1 []byte
	for offset, char := range string(payload) {
		switch {
		case char == '\t' || char == '\n', char >= ' ' && char <= '~', char >= 0xa0 && char <= 0xff:
		default:
			return nil
		}
		if latin1 == nil {
			if char < utf8.RuneSelf {
				continue
			}
			latin1 = make([]byte, offset, len(payload))
			copy(latin1, payload[:offset])
		}
		latin1 = append(latin1, byte(char))
	}
	if latin1 == nil {
		return payload
	}
	return latin1
}
