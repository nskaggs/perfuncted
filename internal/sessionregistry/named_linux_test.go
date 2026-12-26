package sessionregistry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNamedRecovery(t *testing.T) {
	for _, tc := range []string{"empty", "partial", "published", "active", "live", "mismatch", "pid-reuse", "malformed", "unknown", "symlink", "hardlink", "fifo"} {
		t.Run(tc, func(t *testing.T) {
			o := namedTestReserve(t)
			path := namedFDPath(o.dir, "record")
			rec := o.record
			rec.PID = 2147483647
			writeRecord := func() {
				t.Helper()
				data, _ := json.Marshal(rec)
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			target := t.TempDir() + "/target"
			if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "partial":
				if err := os.WriteFile(namedFDPath(o.dir, "record.tmp"), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "published":
				writeRecord()
			case "live":
				rec = o.record
				writeRecord()
			case "mismatch":
				rec.Name = "wrong"
				writeRecord()
			case "pid-reuse":
				// The current test process stands in for the unrelated live
				// process that inherited the recorded owner's PID.
				rec = o.record
				rec.Start = "1"
				if rec.Start == o.record.Start {
					rec.Start = "2"
				}
				writeRecord()
			case "malformed":
				if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "unknown":
				writeRecord()
				if err := os.WriteFile(namedFDPath(o.dir, "unknown"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(target, path); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := unix.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc != "active" {
				if err := unix.Flock(int(o.dir.Fd()), unix.LOCK_UN); err != nil {
					t.Fatal(err)
				}
			}
			err := Recover(o.root, o.record.Name)
			wantOK := tc == "empty" || tc == "partial" || tc == "published" || tc == "pid-reuse"
			if (err == nil) != wantOK {
				t.Fatalf("recover: %v, want success %v", err, wantOK)
			}
			var st unix.Stat_t
			err = unix.Fstatat(int(o.root.Fd()), o.record.Name, &st, unix.AT_SYMLINK_NOFOLLOW)
			if wantOK && !errors.Is(err, unix.ENOENT) || !wantOK && err != nil {
				t.Fatalf("reservation state: %v", err)
			}
			if tc == "pid-reuse" {
				start, err := namedProcStart(rec.PID)
				if err != nil || start != o.record.Start {
					t.Fatalf("unrelated process identity changed: %q, %v", start, err)
				}
				// The name must be immediately reusable.
				replacement, err := Reserve(o.record.Name)
				if err != nil {
					t.Fatalf("reserve recovered name: %v", err)
				}
				replacement.Close()
			}
			data, err := os.ReadFile(target)
			if err != nil || string(data) != "keep" {
				t.Fatal("external target changed")
			}
			for _, entry := range []string{"record.tmp", "unknown"} {
				_ = unix.Unlinkat(int(o.dir.Fd()), entry, 0)
			}
		})
	}
}

func TestNamedRegistryRejectsInvalidNameBeforeFilesystemAccess(t *testing.T) {
	const name = "invalid name"
	path := t.TempDir()
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := OpenDir(unix.AT_FDCWD, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Call(t.Context(), root, name, "inspect"); err == nil || !strings.Contains(err.Error(), "invalid session name") {
		t.Errorf("invalid name reached lookup: %v", err)
	}
	owner, err := ReserveIn(root, name)
	if owner != nil || err == nil || !strings.Contains(err.Error(), "invalid session name") {
		t.Errorf("invalid name reached reservation: owner=%v err=%v", owner != nil, err)
	}
	if entries, err := os.ReadDir(path); err != nil || len(entries) != 0 {
		t.Errorf("invalid name modified the registry: entries=%v err=%v", entries, err)
	}
	if owner != nil {
		owner.Close()
	}
	if _, err := root.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("reservation did not release its registry handle: %v", err)
	}
}

func TestNamedOwnerClosePreservesReplacementControlArtifact(t *testing.T) {
	registry := t.TempDir()
	if err := os.Chmod(registry, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := OpenDir(unix.AT_FDCWD, registry)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := ReserveIn(root, "capture-session")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.Publish(); err != nil {
		t.Fatal(err)
	}
	reservation := filepath.Join(registry, "capture-session")
	endpoint := filepath.Join(reservation, "control")
	if err := os.Rename(endpoint, filepath.Join(reservation, "old-control")); err != nil {
		t.Fatal(err)
	}
	const replacement = "a replacement owned by a different lifecycle"
	if err := os.WriteFile(endpoint, []byte(replacement), 0600); err != nil {
		t.Fatal(err)
	}
	owner.Close()
	got, err := os.ReadFile(endpoint)
	if err != nil || string(got) != replacement {
		t.Fatalf("session cleanup removed or modified the replacement: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(reservation, "record")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session cleanup retained its own record: %v", err)
	}
}

func TestNamedSessionUnsafeRecords(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "fifo", "pid-reuse"} {
		t.Run(kind, func(t *testing.T) {
			o := namedTestReserve(t)
			path := namedFDPath(o.dir, "record")
			target := t.TempDir() + "/target"
			if err := os.WriteFile(target, []byte("untouched"), 0600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink":
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(target, path); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := unix.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			case "pid-reuse":
				r := o.record
				r.Start = "0"
				data, _ := json.Marshal(r)
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := Call(ctx, o.root, o.record.Name, "stop"); err == nil {
				t.Fatal("unsafe stop accepted")
			}
			data, err := os.ReadFile(target)
			if err != nil || string(data) != "untouched" {
				t.Fatal("target changed")
			}
		})
	}
}

func TestNamedSessionDuplicateRace(t *testing.T) {
	seed := namedTestReserve(t)
	name := seed.record.Name + "x"
	var wg sync.WaitGroup
	results := make(chan *Owner, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := Reserve(name)
			if err == nil {
				results <- o
			}
		}()
	}
	wg.Wait()
	close(results)
	count := 0
	for o := range results {
		count++
		o.Close()
	}
	if count != 1 {
		t.Fatalf("got %d winners", count)
	}
}

func TestNamedSessionIsolation(t *testing.T) {
	a, b := namedTestReserve(t), namedTestReserve(t)
	if a.record.ID == b.record.ID {
		t.Fatal("duplicate IDs")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	doneA, doneB := make(chan error, 1), make(chan error, 1)
	start := func(o *Owner, suffix string, finished chan error) chan struct{} {
		t.Helper()
		if err := o.Publish(); err != nil {
			t.Fatal(err)
		}
		c, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			o.Serve(c, SafeEnv(map[string]string{"XDG_RUNTIME_DIR": "/tmp/" + suffix, "WAYLAND_DISPLAY": "wayland-1", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/tmp/" + suffix + "/bus", "SECRET": "never-export"}), stop, finished)
		}()
		t.Cleanup(func() { stop(); o.listener.Close(); <-done })
		return done
	}
	aDone := start(a, "a", doneA)
	_ = start(b, "b", doneB)
	for _, o := range []*Owner{a, b} {
		r, err := Call(ctx, o.root, o.record.Name, "attach")
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(r)
		if len(r.Environment) != 3 || strings.Contains(string(data), "SECRET") || strings.Contains(string(data), "never-export") {
			t.Fatalf("unsafe environment: %s", data)
		}
	}
	stopped := make(chan error, 1)
	go func() {
		r, err := Call(ctx, a.root, a.record.Name, "stop")
		if err == nil && r.State != "stopped" {
			err = os.ErrInvalid
		}
		stopped <- err
	}()
	select {
	case err := <-stopped:
		t.Fatalf("early stop result: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	doneA <- nil
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	<-aDone
	r, err := Call(ctx, b.root, b.record.Name, "attach")
	if err != nil || r.Environment["XDG_RUNTIME_DIR"] != "/tmp/b" {
		t.Fatalf("other owner affected: %+v %v", r, err)
	}
}

type observedNamedContext struct {
	context.Context
	admitted chan struct{}
	once     sync.Once
}

func (ctx *observedNamedContext) Err() error {
	err := ctx.Context.Err()
	ctx.once.Do(func() { close(ctx.admitted) })
	return err
}

func TestNamedSessionRejectsAttachCompletedAfterOwnerCancellation(t *testing.T) {
	owner := namedTestReserve(t)
	if err := owner.Publish(); err != nil {
		t.Fatal(err)
	}
	parent, cancel := context.WithCancel(context.Background())
	ctx := &observedNamedContext{Context: parent, admitted: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		owner.Serve(ctx, map[string]string{"WAYLAND_DISPLAY": "synthetic-private-display"}, cancel, nil)
	}()
	t.Cleanup(func() {
		cancel()
		_ = owner.CloseListener()
		<-done
	})
	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: namedFDPath(owner.dir, "control"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.admitted:
	case <-time.After(time.Second):
		t.Fatal("named owner did not accept the connection")
	}
	cancel()
	// Shutdown may close the connection before the late request arrives.
	if err := json.NewEncoder(client).Encode(namedRequest{owner.record.ID, "attach"}); err != nil && !errors.Is(err, unix.EPIPE) && !errors.Is(err, unix.ECONNRESET) {
		t.Fatal(err)
	}
	data, err := io.ReadAll(client)
	if len(data) != 0 || (err != nil && !errors.Is(err, unix.ECONNRESET)) {
		t.Fatalf("canceled owner returned attach data %q, err=%v", data, err)
	}
}

func TestNamedSessionServesInspectWhileAnotherClientIsStillWriting(t *testing.T) {
	owner := namedTestReserve(t)
	if err := owner.Publish(); err != nil {
		t.Fatal(err)
	}
	parent, cancel := context.WithCancel(context.Background())
	ctx := &observedNamedContext{Context: parent, admitted: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		owner.Serve(ctx, nil, cancel, nil)
	}()
	t.Cleanup(func() {
		cancel()
		_ = owner.CloseListener()
		<-done
	})
	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: namedFDPath(owner.dir, "control"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	select {
	case <-ctx.admitted:
	case <-time.After(time.Second):
		t.Fatal("named owner did not admit the first client")
	}

	inspectCtx, cancelInspect := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancelInspect()
	reply, err := Call(inspectCtx, owner.root, owner.record.Name, "inspect")
	if err != nil || reply.State != "ready" {
		t.Fatalf("inspect while first client is writing: reply=%+v err=%v", reply, err)
	}
	// Keep the first client open. Shutdown should interrupt its read
	// instead of waiting for the one-second request deadline.
	cancel()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("idle client delayed named session shutdown")
	}
}

func namedTestReserve(t *testing.T) *Owner {
	t.Helper()
	var id [8]byte
	// Derive a valid unique name from a temporary basename.
	d, err := os.MkdirTemp("", "pf134-")
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(d)
	_ = id
	name := d[strings.LastIndex(d, "/")+1:]
	o, err := Reserve(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Close)
	return o
}

func TestListCanReuseRegistryAndHonorsCancellation(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := OpenDir(unix.AT_FDCWD, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Mkdir(namedFDPath(root, "example"), 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		replies, err := List(context.Background(), root)
		if err != nil || len(replies) != 1 || replies[0].Name != "example" || replies[0].State != "unavailable" {
			t.Errorf("list %d = %+v, %v", i+1, replies, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if replies, err := List(ctx, root); !errors.Is(err, context.Canceled) || replies != nil {
		t.Errorf("canceled list = %+v, %v", replies, err)
	}
}

func TestControlClientsRejectUnterminatedStopReplies(t *testing.T) {
	for _, operation := range []string{"session", "workflow"} {
		t.Run(operation, func(t *testing.T) {
			owner := namedTestReserve(t)
			if err := owner.Publish(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				conn, err := owner.listener.AcceptUnix()
				if err != nil {
					done <- err
					return
				}
				defer conn.Close()
				var request namedRequest
				if err := json.NewDecoder(conn).Decode(&request); err != nil {
					done <- err
					return
				}
				var raw string
				if operation == "session" {
					raw = fmt.Sprintf(`{"id":%q,"name":%q,"state":"stopped"}`, owner.record.ID, owner.record.Name)
				} else {
					raw = fmt.Sprintf(`{"id":%q,"state":"stopped","accepted":true}`, owner.record.Name)
				}
				_, err = io.WriteString(conn, raw)
				done <- err
			}()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var err error
			if operation == "session" {
				_, err = Call(ctx, owner.root, owner.record.Name, "stop")
			} else {
				_, err = CallWorkflow(ctx, owner.root, owner.record.Name, "stop")
			}
			if sendErr := <-done; sendErr != nil {
				t.Fatal(sendErr)
			}
			if !errors.Is(err, io.EOF) {
				t.Fatalf("unterminated stop reply returned %v, want EOF", err)
			}
		})
	}
}

func TestNamedSessionAcceptsOnlyCompleteControlFrames(t *testing.T) {
	owner := namedTestReserve(t)
	if err := owner.Publish(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		owner.Serve(ctx, nil, cancel, nil)
	}()
	defer func() {
		_ = owner.CloseListener()
		<-done
	}()

	prefix := fmt.Sprintf(`{"ID":%q,"Operation":"inspect"`, owner.record.ID)
	for name, frame := range map[string]string{
		"trailing data":     prefix + "}{}\n",
		"missing delimiter": prefix + "}",
		"unknown field":     prefix + `,"Unexpected":true}` + "\n",
		"duplicate field":   prefix + `,"operation":"inspect"}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			dialer := net.Dialer{}
			socket, err := dialer.DialContext(ctx, "unix", namedFDPath(owner.dir, "control"))
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			if err := socket.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(socket, frame); err != nil {
				t.Fatal(err)
			}
			unixSocket, ok := socket.(*net.UnixConn)
			if !ok {
				t.Fatalf("unexpected socket type %T", socket)
			}
			if err := unixSocket.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			reply, err := io.ReadAll(socket)
			if err != nil || len(reply) != 0 {
				t.Fatalf("malformed frame returned %q, %v", reply, err)
			}
		})
	}
	got, err := Call(ctx, owner.root, owner.record.Name, "inspect")
	if err != nil || got.State != "ready" {
		t.Fatalf("properly framed request returned %+v, %v", got, err)
	}
}
