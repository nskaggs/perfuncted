package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

// Publish and verify under the same interrupt as the private setup.
// Detach it before handing the live connection back to the owner.
func publishVerifiedOwner(op *wl.UnpublishedOperation, session *wl.Session, requests []byte, publisher, observer *clipboardOwnerDevice, source *clipboardOwnerSource) (err error) {
	defer func() {
		op.Stop()
		if canceled := op.Err(); canceled != nil {
			err = canceled
		}
	}()
	if err := session.RoundTripUnpublished(op, requests, nil); err != nil {
		return err
	}
	if publisher.err != nil {
		return publisher.err
	}
	if source.canceled {
		return errors.New("clipboard owner: selection was replaced during setup")
	}
	return verifyOwnerSelection(op, session, publisher, observer, source)
}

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
	session, err := clipboardGlobals.OpenContext(ctx, socket)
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
	open := openClipboardPipe
	if len(source.data) > 4096 {
		open = openClipboardStream
	}
	return matchClipboardOffer(ctx, session, offer, open, func(writer int) error {
		var info unix.Stat_t
		if err := unix.Fstat(writer, &info); err != nil {
			return err
		}
		source.probeIdentity.Store(&clipboardProbeIdentity{device: info.Dev, inode: info.Ino})
		return nil
	}, source.data)
}

// TryVerifiedWaylandOwner handles an exact CLI Set once the authenticated
// compositor registry admits the fast path. Before authorizing publication
// the caller can still use the regular clipboard backend.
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
	identity := wl.IdentifySocket(socket)
	if identity == nil {
		return false, nil
	}
	return tryVerifiedWaylandOwner(ctx, socket, identity, executable, rt.ExecEnvWithDefault("GOMAXPROCS", "1"), text)
}

//nolint:gocyclo // The owner handshake must preserve readiness, publication permission and cleanup order.
func tryVerifiedWaylandOwner(ctx context.Context, socket string, identity *wl.SocketIdentity, executable string, environment []string, text string) (handled bool, result error) {
	if !identity.Matches(socket) {
		return false, nil
	}
	args := []string{executable, WaylandOwnerCommand, socket, "--verify"}
	process, ready := startNativeClipboardOwner(args, environment, nil)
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
		finishDirectOwner(ctx, process, retain)
	}()

	// Direct publication has no child reaper to cancel a separate wait.
	check, cancel := contextutil.WithTimeoutFallback(ctx, time.Second)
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
	if !identity.Matches(socket) || check.Err() != nil {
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
	if !identity.Matches(socket) {
		return true, errors.New("clipboard set: compositor socket changed")
	}
	if !directOwnerAlive(process) {
		return true, errors.New("clipboard set: owner exited during publication")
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
