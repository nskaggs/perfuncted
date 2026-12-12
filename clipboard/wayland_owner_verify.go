package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

// Verify the actual source, even when the previous selection contained the
// same bytes. A different device may see the new offer on the same connection.
// If it cannot, use an independent connection without publishing again.
//
//nolint:gocyclo // The selection proof is one ordered protocol transaction, including peer identity and byte equality.
func verifyOwnerSelection(ctx context.Context, session *wl.Session, publisher, observer *clipboardOwnerDevice, source *clipboardOwnerSource) error {
	id, revision := observer.selected[0], observer.revision
	if id != 0 && observer.err == nil && checkOwnerTransfer(ctx, session, id, source) &&
		source.probeServed && !source.canceled && publisher.err == nil && observer.err == nil && revision == observer.revision {
		return nil
	}
	if ctx.Err() != nil || source.canceled || publisher.err != nil || observer.err != nil {
		return errors.Join(errors.New("clipboard owner: selection changed during setup"), ctx.Err())
	}

	pid, err := session.Ctx.PeerPID()
	if err != nil {
		return err
	}
	source.probeIdentity.Store(nil)
	source.probeServed = false
	check, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		defer cancel()
		done <- observeOwnerContents(check, session.Sock, pid, source)
	}()

	for !source.canceled && publisher.err == nil && observer.err == nil && check.Err() == nil {
		if err := session.Ctx.DispatchContext(check); err != nil {
			if check.Err() == nil {
				cancel()
				<-done
				return err
			}
			break
		}
	}
	cancel()
	if !<-done || !source.probeServed || source.canceled || publisher.err != nil || observer.err != nil || ctx.Err() != nil {
		return errors.Join(errors.New("clipboard owner: independent verification failed"), ctx.Err())
	}
	if err := session.Display.RoundTripAfter(ctx, nil, nil); err != nil {
		return err
	}
	if source.canceled || publisher.err != nil || observer.err != nil {
		return errors.New("clipboard owner: selection changed during verification")
	}
	return nil
}

func observeOwnerContents(ctx context.Context, socket string, pid uint32, source *clipboardOwnerSource) bool {
	session, err := wl.NewOwnedFilteredSessionContext(ctx, socket, clipboardRegistryInterfaces[:]...)
	if err != nil {
		return false
	}
	defer session.Close()
	if peer, peerErr := session.Ctx.PeerPID(); peerErr != nil || peer != pid {
		return false
	}
	selection := newWaylandClipboard(session)
	if selection == nil {
		return false
	}
	device, err := selection.openDevice(ctx, session, false)
	if err != nil {
		return false
	}
	offer := device.selectedOffer()
	if offer == nil || !offer.utf8 || offer.alternateType {
		return false
	}
	revision := device.updates
	return checkOwnerTransfer(ctx, session, offer.ID(), source) &&
		revision == device.updates && !device.invalid && !device.finished
}

func checkOwnerTransfer(ctx context.Context, session *wl.Session, offer uint32, source *clipboardOwnerSource) bool {
	// Keep atomic writes on a pipe. Above Linux PIPE_BUF the stream can
	// accept a larger first write while the verifier dispatches the fence.
	open := os.Pipe
	if len(source.data) > 4096 {
		open = openClipboardStream
	}
	var matched bool
	err := receiveWaylandClipboardData(ctx, session.RoundTripUnpublished, offer, waylandClipboardUTF8, open, func(writer *os.File) error {
		var info unix.Stat_t
		if err := unix.Fstat(int(writer.Fd()), &info); err != nil {
			return err
		}
		source.probeIdentity.Store(&clipboardProbeIdentity{device: info.Dev, inode: info.Ino})
		return nil
	}, func(reader *os.File) error {
		matched = waylandClipboardMatches(reader, source.data)
		return nil
	})
	return err == nil && matched
}

// TryVerifiedWaylandOwner handles an exact CLI Set once the authenticated
// compositor registry admits the fast path. Before authorizing publication
// the caller can still use the regular clipboard backend.
//
//nolint:gocyclo // The owner handshake must preserve readiness, publication permission and cleanup order.
func TryVerifiedWaylandOwner(ctx context.Context, rt env.Runtime, text string) (handled bool, result error) {
	socket := rt.SocketPath()
	executable := contextutil.ClipboardOwnerExecutable(ctx)
	if socket == "" || rt.Get("WAYLAND_SOCKET") != "" || executable == "" ||
		(rt.Get("SWAYSOCK") == "" && !strings.EqualFold(rt.Get("XDG_CURRENT_DESKTOP"), "KDE")) ||
		len(text) > maxExternalClipboardBytes || !utf8.ValidString(text) {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	identity, err := os.Stat(socket)
	if err != nil || identity.Mode()&os.ModeSocket == 0 {
		return false, nil
	}
	if _, copyLookupErr := executil.LookPath("wl-copy"); copyLookupErr != nil {
		return false, nil
	}
	if _, pasteLookupErr := executil.LookPath("wl-paste"); pasteLookupErr != nil {
		return false, nil
	}
	owner := &extCmdClipboard{nativeOwnerExecutable: executable, waylandSocket: socket, env: rt.ExecEnv()}
	command, done, ready := owner.startNativeWaylandOwner(ctx, nil, func() {}, "--verify")
	if ready == nil {
		return false, nil
	}
	retain := false
	defer func() {
		_ = ready.Close()
		if cancelErr := ctx.Err(); cancelErr != nil {
			handled, result = true, errors.Join(result, cancelErr)
			retain = false
		}
		if !retain {
			stopClipboardOwner(command, done)
		}
	}()

	check, cancel := waylandReadinessContext(ctx)
	defer cancel()
	deadline, _ := check.Deadline()
	if ready.SetDeadline(deadline) != nil {
		return false, nil
	}
	stop := context.AfterFunc(check, func() { _ = ready.Close() })
	defer stop()
	if checkErr := check.Err(); checkErr != nil {
		return true, checkErr
	}
	if inputErr := sendVerifiedOwnerInput(ready, text); inputErr != nil {
		return false, nil
	}
	var response [1]byte
	if _, responseErr := io.ReadFull(ready, response[:]); responseErr != nil || response[0] != clipboardOwnerPublish {
		return false, nil
	}
	current, err := os.Stat(socket)
	if err != nil || !os.SameFile(identity, current) || check.Err() != nil {
		return false, nil
	}

	// From this point the owner may have mutated the selection. An uncertain
	// confirmation is an error and never triggers an additional publication.
	if _, publishErr := ready.Write([]byte{clipboardOwnerPublish}); publishErr != nil {
		return true, errors.Join(errors.New("clipboard set: authorize native owner"), check.Err(), publishErr)
	}
	if _, ackErr := io.ReadFull(ready, response[:]); ackErr != nil || response[0] != 1 {
		return true, errors.Join(errors.New("clipboard set: native owner did not verify selection"), check.Err(), ackErr)
	}
	current, err = os.Stat(socket)
	if err != nil || !os.SameFile(identity, current) {
		return true, errors.New("clipboard set: compositor socket changed")
	}
	select {
	case <-done:
		return true, errors.New("clipboard set: owner exited during publication")
	default:
	}
	if err := check.Err(); err != nil {
		return true, err
	}
	retain = true
	return true, nil
}

func sendVerifiedOwnerInput(ready *os.File, text string) error {
	const headerSize = verifiedOwnerInputHeaderSize
	var frame [headerSize + 256]byte
	frame[0] = clipboardOwnerConnect
	binary.LittleEndian.PutUint32(frame[1:headerSize], uint32(len(text)))
	if len(text) <= len(frame)-headerSize {
		n := copy(frame[headerSize:], text)
		_, err := ready.Write(frame[:headerSize+n])
		return err
	}
	if _, err := ready.Write(frame[:headerSize]); err != nil {
		return err
	}
	_, err := ready.WriteString(text)
	return err
}
