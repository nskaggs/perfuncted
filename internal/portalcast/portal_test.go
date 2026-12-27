package portalcast

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/png"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/latest"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestOnlyRequestedPipeWireSource(t *testing.T) {
	v := dbus.MakeVariant
	monitor := stream{23, options{"source_type": v(uint32(1))}}
	window := stream{72, options{"source_type": v(uint32(2)), "pipewire-serial": v(uint64(4294967499))}}
	for _, tc := range []struct {
		mask    uint32
		sources []stream
		want    string
	}{
		{1, []stream{monitor}, "path=23"},
		{2, []stream{window}, "target-object=4294967499"},
		{2, []stream{monitor}, ""},
		{1, []stream{window}, ""},
		{1, []stream{monitor, monitor}, ""},
		{1, nil, ""},
		{1, []stream{{23, options{}}}, ""},
		{1, []stream{{^uint32(0), monitor.Props}}, ""},
		{2, []stream{{72, options{"source_type": v(uint32(2)), "pipewire-serial": v("12")}}}, ""},
	} {
		target, err := pipeWireTarget(options{"streams": v(tc.sources)}, tc.mask)
		if target != tc.want || (err == nil) != (tc.want != "") {
			t.Fatalf("%v: %q %v", tc, target, err)
		}
	}
	if _, err := pipeWireTarget(nil, 1); err == nil {
		t.Fatal("missing streams")
	}
}

func TestPortalEndSignals(t *testing.T) {
	p := portal{owner: ":1.41", path: root + "/session/1_22/our"}
	for _, tc := range []struct {
		sig  *dbus.Signal
		want bool
	}{
		{nil, true},
		{&dbus.Signal{Name: session + ".Closed", Sender: p.owner, Path: p.path}, true},
		{&dbus.Signal{Name: session + ".Closed", Sender: ":1.42", Path: p.path}, false},
		{&dbus.Signal{Name: session + ".Closed", Sender: p.owner, Path: p.path + "other"}, false},
		{&dbus.Signal{Name: busName + ".NameOwnerChanged", Sender: busName, Body: []any{desktop, p.owner, ":1.43"}}, true},
		{&dbus.Signal{Name: busName + ".NameOwnerChanged", Sender: busName, Body: []any{desktop, ":1.43", p.owner}}, false},
	} {
		if p.ended(tc.sig) != tc.want {
			t.Fatal(tc.sig)
		}
	}
}

type stalledPipe struct {
	file    *os.File
	reading chan struct{}
}

func (p stalledPipe) Read(b []byte) (int, error) {
	close(p.reading)
	return p.file.Read(b)
}

func TestRevocationDropsQueuedPixelsAndInterruptsBlockedRead(t *testing.T) {
	var frames bytes.Buffer
	for _, width := range []int{3, 5} {
		if err := png.Encode(&frames, image.NewRGBA(image.Rect(0, 0, width, 2))); err != nil {
			t.Fatal(err)
		}
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Reach the empty pipe only after decoding both complete frames.
	pipe := stalledPipe{r, make(chan struct{})}
	s := Source{pipe: r, frames: bufio.NewReader(io.MultiReader(&frames, pipe))}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	read, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	st := latest.Start(ctx, s.Capture, 0, nil)
	defer st.Close()
	defer w.Close() // Unblock the reader before joining even if cancellation fails.
	select {
	case <-pipe.reading:
	case <-read.Done():
		t.Fatal("did not consume both frames")
	}
	cancel(errClosed)
	select {
	case <-st.Done():
	case <-read.Done():
		t.Fatal("blocked read")
	}
	if _, err := st.Next(read); !errors.Is(err, errClosed) {
		t.Fatal("revoked", err)
	}
}

func TestDeliveryChecksRemoteBeforeDisconnectNotification(t *testing.T) {
	client, bus := net.Pipe()
	defer bus.Close()
	conn, err := dbus.NewConn(client)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	// No background reader or cancellation. The portal bus stays connected.
	s := Source{portal: &portal{conn: conn}, remote: os.NewFile(uintptr(pair[0]), "remote")}
	defer s.remote.Close()
	defer unix.Close(pair[1])
	if err := s.Check(t.Context()); err != nil {
		t.Fatal("live remote", err)
	}
	if err := unix.Shutdown(pair[1], unix.SHUT_RDWR); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(t.Context()); !errors.Is(err, unix.EPIPE) {
		t.Fatal("lost remote", err)
	}
}

func TestRemoteFileRequiresUnixFD(t *testing.T) {
	for _, body := range [][]any{nil, {int32(1)}, {uint32(3)}, {dbus.UnixFD(-1)}, {dbus.UnixFDIndex(0)}} {
		if f, err := remoteFile(body); f != nil || err == nil {
			t.Fatalf("accepted %v", body)
		}
	}
}

func TestCancelPendingRemote(t *testing.T) {
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("requires dbus-daemon")
	}
	ctx, done := context.WithTimeout(t.Context(), 10*time.Second)
	defer done()
	addr := "unix:path=" + testutil.ShortSocketPath(t, "portal")
	cmd := exec.CommandContext(ctx, "dbus-daemon", "--session", "--nofork", "--nopidfile", "--address="+addr, "--print-address=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { done(); _ = cmd.Wait() }()
	if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	connect := func(opts ...dbus.ConnOption) *dbus.Conn {
		conn, err := dbusutil.ConnectContext(ctx, addr, opts...)
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	service := connect()
	defer service.Close()
	file, err := os.CreateTemp(t.TempDir(), "remote")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	fd := dbus.UnixFD(file.Fd())
	requests := make(chan chan struct{})
	method := func(dbus.ObjectPath, options) (dbus.UnixFD, *dbus.Error) {
		release := make(chan struct{})
		select {
		case requests <- release:
			<-release
		case <-ctx.Done():
			return -1, dbus.MakeFailedError(ctx.Err())
		}
		return fd, nil
	}
	if err := service.ExportMethodTable(map[string]any{"OpenPipeWireRemote": method}, root, cast); err != nil {
		t.Fatal(err)
	}
	for i := range 16 {
		p := portal{owner: service.Names()[0], path: root + "/session/test"}
		p.conn = connect(dbus.WithIncomingInterceptor(p.received))
		setup, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() {
			remote, err := p.openRemote(setup)
			if remote != nil {
				_ = remote.Close()
			}
			result <- err
		}()
		select {
		case release := <-requests:
			if i != 15 {
				cancel()
			}
			close(release)
		case <-ctx.Done():
			cancel()
			t.Fatal("did not receive request")
		}
		err := <-result
		cancel()
		_ = p.conn.Close()
		if i != 15 && !errors.Is(err, context.Canceled) {
			t.Fatalf("pending call: %v", err)
		}
		if i == 15 && err != nil {
			t.Fatal(err)
		}
	}
	if count := fixtureFDs(t, file); count != 1 {
		t.Fatalf("got %d remote descriptors, want just the sender", count)
	}
}

func fixtureFDs(t *testing.T, file *os.File) int {
	t.Helper()
	// Count only descriptors for the fixture file, independent of other tests.
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range entries {
		name, _ := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if name == file.Name() {
			count++
		}
	}
	return count
}

// A real bus sends a complete reply. Split it here to cancel after SCM_RIGHTS
// delivery and before godbus has even finished reading the fixed header.
func TestCancelPartialRemoteReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: testutil.ShortSocketPath(t, "split"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	p := portal{owner: ":1.1", path: root + "/session/test"}
	p.conn, err = dbus.Dial("unix:path="+listener.Addr().String(), dbus.WithIncomingInterceptor(p.received))
	if err != nil {
		t.Fatal(err)
	}
	defer p.conn.Close()
	peer, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	deadline, _ := ctx.Deadline()
	if err := peer.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		if err := p.conn.Auth(nil); err != nil {
			result <- err
			return
		}
		remote, err := p.openRemote(ctx)
		if remote != nil {
			_ = remote.Close()
		}
		result <- err
	}()
	reader := bufio.NewReader(peer)
	for _, reply := range []string{"REJECTED EXTERNAL", "OK 0123456789abcdef0123456789abcdef", "AGREE_UNIX_FD", ""} {
		if _, err := reader.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		if reply != "" {
			if _, err := peer.Write([]byte(reply + "\r\n")); err != nil {
				t.Fatal(err)
			}
		}
	}
	call, err := dbus.DecodeMessage(reader)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.CreateTemp(t.TempDir(), "split")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	msg := dbus.Message{Type: dbus.TypeMethodReply, Headers: map[dbus.HeaderField]dbus.Variant{
		dbus.FieldReplySerial: dbus.MakeVariant(call.Serial()),
		dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf(dbus.UnixFD(0))),
		dbus.FieldUnixFDs:     dbus.MakeVariant(uint32(1)),
	}, Body: []any{dbus.UnixFD(file.Fd())}}
	var wire bytes.Buffer
	fds, err := msg.EncodeToWithFDs(&wire, binary.LittleEndian)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := peer.WriteMsgUnix(wire.Next(1), unix.UnixRights(fds...), nil); err != nil {
		t.Fatal(err)
	}
	for fixtureFDs(t, file) != 2 {
		if ctx.Err() != nil {
			t.Fatal("descriptor never arrived")
		}
		runtime.Gosched()
	}
	cancel()
	// Wait for the cancellation wakeup before allowing decoding to finish.
	if _, err := dbus.DecodeMessage(reader); err != nil {
		t.Fatal(err)
	}
	if _, err := wire.WriteTo(peer); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if count := fixtureFDs(t, file); count != 1 {
		t.Fatalf("leaked descriptor: %d", count)
	}
}
