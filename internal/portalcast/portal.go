// Package portalcast opens one user-selected ScreenCast source on a private
// session bus connection. It never asks for input or restore permissions.
package portalcast

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
)

const (
	desktop = "org.freedesktop.portal.Desktop"
	root    = "/org/freedesktop/portal/desktop"
	cast    = "org.freedesktop.portal.ScreenCast"
	request = "org.freedesktop.portal.Request"
	session = "org.freedesktop.portal.Session"
	busName = "org.freedesktop.DBus"
)

type options = map[string]dbus.Variant

type portal struct {
	closing atomic.Bool
	conn    *dbus.Conn
	owner   string
	path    dbus.ObjectPath
	signals chan *dbus.Signal
}

func (p *portal) object() dbus.BusObject { return p.conn.Object(p.owner, root) }

// Open scopes the chooser to setup. Once approved, the source remains live
// until the producer stops or the portal withdraws the session.
func Open(setup context.Context, rt env.Runtime, kind string, cancel context.CancelCauseFunc) (*Source, error) {
	var mask uint32
	switch kind {
	case "monitor":
		mask = 1
	case "window":
		mask = 2
	default:
		return nil, errors.New("invalid portal source type")
	}
	bin, err := exec.LookPath("gst-launch-1.0")
	if err != nil {
		return nil, fmt.Errorf("screen portal requires gst-launch-1.0: %w", capability.ErrUnsupported)
	}
	addr := rt.Get("DBUS_SESSION_BUS_ADDRESS")
	if addr == "" {
		return nil, fmt.Errorf("screen portal needs a session bus: %w", capability.ErrUnsupported)
	}
	p := &portal{signals: make(chan *dbus.Signal, 8)}
	conn, err := dbusutil.ConnectContext(setup, addr, dbus.WithIncomingInterceptor(p.received))
	if err != nil {
		return nil, err
	}
	if !conn.SupportsUnixFDs() {
		_ = conn.Close()
		return nil, fmt.Errorf("ScreenCast requires Unix descriptor passing: %w", capability.ErrUnsupported)
	}
	p.conn = conn
	remote, target, err := p.selectSource(setup, mask)
	if err != nil {
		p.close(setup)
		return nil, err
	}
	defer remote.Close()
	source, err := p.start(bin, rt, remote, target, cancel)
	if err != nil {
		p.close(setup)
		return nil, err
	}
	return source, nil
}

func (p *portal) selectSource(ctx context.Context, mask uint32) (*os.File, string, error) {
	if err := p.bind(ctx); err != nil {
		return nil, "", err
	}
	token := "pf" + rand.Text()
	result, err := p.call(ctx, "CreateSession", options{"session_handle_token": dbus.MakeVariant(token)})
	if err != nil {
		return nil, "", err
	}
	path, ok := result["session_handle"].Value().(string)
	if !ok || path != p.handle("session", token) {
		return nil, "", errors.New("unexpected ScreenCast session handle")
	}
	p.path = dbus.ObjectPath(path)
	if _, err = p.call(ctx, "SelectSources", options{"types": dbus.MakeVariant(mask), "multiple": dbus.MakeVariant(false)}, p.path); err != nil {
		return nil, "", err
	}
	result, err = p.call(ctx, "Start", options{}, p.path, "")
	if err != nil {
		return nil, "", err
	}
	target, err := pipeWireTarget(result, mask)
	if err != nil {
		return nil, "", err
	}
	remote, err := p.openRemote(ctx)
	return remote, target, err
}

// godbus reads ancillary descriptors before the rest of a message. Close
// from the reader only after decoding, while the pending call still owns
// its reply. Closing from a cancellation goroutine could strand a descriptor.
func (p *portal) received(*dbus.Message) {
	if p.closing.Load() {
		_ = p.conn.Close()
	}
}

func (p *portal) openRemote(ctx context.Context) (*os.File, error) {
	stop := context.AfterFunc(ctx, func() {
		p.closing.Store(true)
		// Wake the reader even if the portal never answers. GetId is handled
		// by the bus itself and cannot overtake a partially received reply.
		p.conn.BusObject().GoWithContext(context.WithoutCancel(ctx), busName+".GetId", 0, nil)
	})
	defer stop()
	call := p.object().CallWithContext(context.WithoutCancel(ctx), cast+".OpenPipeWireRemote", 0, p.path, options{})
	var remote *os.File
	err := call.Err
	if err == nil {
		remote, err = remoteFile(call.Body)
	}
	if ctx.Err() != nil {
		if remote != nil {
			_ = remote.Close()
		}
		return nil, context.Cause(ctx)
	}
	return remote, err
}

func remoteFile(body []any) (*os.File, error) {
	if len(body) == 1 {
		if fd, ok := body[0].(dbus.UnixFD); ok && fd >= 0 {
			return os.NewFile(uintptr(fd), "portal-pipewire"), nil
		}
	}
	for _, value := range body {
		if fd, ok := value.(dbus.UnixFD); ok && fd >= 0 {
			_ = os.NewFile(uintptr(fd), "unexpected-portal-fd").Close()
		}
	}
	return nil, errors.New("invalid portal PipeWire descriptor")
}

func (p *portal) bind(ctx context.Context) error {
	// Activate the service before pinning the unique owner for all requests.
	// GNOME can advertise zero during startup. SelectSources restricts the
	// choice and Start must confirm the exact type before opening the remote.
	if err := p.conn.Object(desktop, root).CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, cast, "AvailableSourceTypes").Err; err != nil {
		return fmt.Errorf("ScreenCast portal unavailable: %w: %w", capability.ErrUnsupported, err)
	}
	p.conn.Signal(p.signals)
	if err := p.conn.AddMatchSignalContext(ctx, dbus.WithMatchSender(busName), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, desktop)); err != nil {
		return err
	}
	if err := p.conn.BusObject().CallWithContext(ctx, busName+".GetNameOwner", 0, desktop).Store(&p.owner); err != nil {
		return err
	}
	for _, iface := range []string{request, session} {
		if err := p.conn.AddMatchSignalContext(ctx, dbus.WithMatchSender(p.owner), dbus.WithMatchInterface(iface), dbus.WithMatchPathNamespace(root)); err != nil {
			return err
		}
	}
	return nil
}

func (p *portal) handle(kind, token string) string {
	sender := strings.ReplaceAll(strings.TrimPrefix(p.conn.Names()[0], ":"), ".", "_")
	return root + "/" + kind + "/" + sender + "/" + token
}

func (p *portal) ended(sig *dbus.Signal) bool {
	if sig == nil {
		return true
	}
	if sig.Sender == busName && sig.Name == busName+".NameOwnerChanged" && len(sig.Body) == 3 {
		return sig.Body[0] == desktop && sig.Body[1] == p.owner
	}
	return sig.Sender == p.owner && sig.Name == session+".Closed" && sig.Path == p.path
}

var errClosed = errors.New("ScreenCast portal session ended")

func (p *portal) call(ctx context.Context, method string, opts options, args ...any) (options, error) {
	token := "pf" + rand.Text()
	opts["handle_token"] = dbus.MakeVariant(token)
	expected := dbus.ObjectPath(p.handle("request", token))
	var path dbus.ObjectPath
	if err := p.object().CallWithContext(ctx, cast+"."+method, 0, append(args, opts)...).Store(&path); err != nil {
		if ctx.Err() != nil {
			p.closeHandle(ctx, expected, request)
		}
		return nil, err
	}
	if path != expected {
		return nil, errors.New("unexpected ScreenCast request handle")
	}
	for {
		select {
		case <-ctx.Done():
			p.closeHandle(ctx, path, request)
			return nil, context.Cause(ctx)
		case sig := <-p.signals:
			if p.ended(sig) {
				return nil, errClosed
			}
			if sig.Sender != p.owner || sig.Path != path || sig.Name != request+".Response" {
				continue
			}
			if len(sig.Body) != 2 {
				return nil, errors.New("malformed ScreenCast response")
			}
			code, valid := sig.Body[0].(uint32)
			result, ok := sig.Body[1].(options)
			if !valid || !ok {
				return nil, errors.New("invalid ScreenCast response")
			}
			if code != 0 {
				return nil, fmt.Errorf("ScreenCast %s cancelled or denied (response %d)", method, code)
			}
			return result, nil
		}
	}
}

func (p *portal) closeHandle(parent context.Context, path dbus.ObjectPath, iface string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), time.Second)
	defer cancel()
	p.conn.Object(p.owner, path).CallWithContext(ctx, iface+".Close", 0)
}

func (p *portal) close(ctx context.Context) error {
	if p.path != "" {
		p.closeHandle(ctx, p.path, session)
	}
	return p.conn.Close()
}

type stream struct {
	Node  uint32
	Props options
}

func pipeWireTarget(result options, mask uint32) (string, error) {
	var streams []stream
	if result["streams"].Signature().String() != "a(ua{sv})" || dbus.Store([]any{result["streams"].Value()}, &streams) != nil || len(streams) != 1 || streams[0].Props["source_type"].Value() != mask {
		return "", errors.New("ScreenCast requires one authorized source of the requested type")
	}
	s := streams[0]
	if serial, ok := s.Props["pipewire-serial"]; ok {
		id, ok := serial.Value().(uint64)
		if !ok || id == 0 {
			return "", errors.New("invalid PipeWire serial")
		}
		return "target-object=" + strconv.FormatUint(id, 10), nil
	}
	if s.Node == 0 || s.Node == ^uint32(0) {
		return "", errors.New("invalid PipeWire node")
	}
	return "path=" + strconv.FormatUint(uint64(s.Node), 10), nil
}
