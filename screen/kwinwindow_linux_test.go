//go:build linux

package screen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

const testKWinUUID = "{a0123456-1234-5678-9abc-0123456789ab}"

type kwinWindowReply struct {
	dbus.BusObject
	call func(context.Context, string, []any) *dbus.Call
}

func (r kwinWindowReply) CallWithContext(ctx context.Context, method string, _ dbus.Flags, args ...any) *dbus.Call {
	return r.call(ctx, method, args)
}

func TestKWinWindowFrameTransport(t *testing.T) {
	frame := image.Rect(-100, 24, -98, 25)
	for _, tc := range []struct {
		name    string
		scale   float64
		width   uint32
		height  uint32
		stride  uint32
		length  int
		reply   string
		want    error
		message string
	}{
		{name: "raw frame", scale: 1, width: 2, height: 1, stride: 8, length: 8},
		{name: "integer scale", scale: 2, width: 4, height: 2, stride: 16, length: 32},
		{name: "rounded fractional scale", scale: 1.25, width: 3, height: 1, stride: 12, length: 12},
		{name: "clipped scaled frame", scale: 1.25, width: 2, height: 1, stride: 8, want: ErrKWinWindowFrameUnsupported},
		{name: "clipped", scale: 1, width: 1, height: 1, stride: 4, want: ErrKWinWindowFrameUnsupported},
		{name: "nonfinite scale", scale: math.Inf(1), width: 2, height: 1, stride: 8, want: ErrKWinWindowFrameUnsupported},
		{name: "short pipe", scale: 1, width: 2, height: 1, stride: 8, length: 7, message: "short pixel buffer"},
		{name: "trailing bytes", scale: 1, width: 2, height: 1, stride: 8, length: 9, message: "trailing bytes"},
		{name: "oversized frame", scale: 1, width: 2, height: 1, stride: ^uint32(0), message: "raw frame size"},
		{name: "permission denied", reply: kwinShotIface + ".Error.NoAuthorized", want: os.ErrPermission},
		{name: "compositor gone", reply: "org.freedesktop.DBus.Error.NameHasNoOwner", want: ErrKWinWindowFrameUnsupported},
		{name: "window gone", reply: kwinShotIface + ".Error.InvalidWindow", want: ErrWindowCaptureUnmapped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := kwinWindowReply{call: func(_ context.Context, method string, args []any) *dbus.Call {
				if method != kwinShotIface+".CaptureWindow" || len(args) != 3 || args[0] != testKWinUUID {
					t.Fatalf("unexpected call: %s %v", method, args)
				}
				options, ok := args[1].(map[string]dbus.Variant)
				if !ok {
					t.Fatalf("unexpected options type: %T", args[1])
				}
				for key, want := range map[string]bool{"include-decoration": true, "native-resolution": false, "include-shadow": false, "include-cursor": false} {
					if options[key].Value() != want {
						t.Fatalf("%s=%v, want %t", key, options[key], want)
					}
				}
				if tc.reply != "" {
					return &dbus.Call{Err: dbus.Error{Name: tc.reply}}
				}
				fd, ok := args[2].(dbus.UnixFD)
				if !ok {
					t.Fatalf("unexpected descriptor type: %T", args[2])
				}
				if _, err := unix.Write(int(fd), make([]byte, tc.length)); err != nil {
					t.Fatal(err)
				}
				return &dbus.Call{Body: []any{map[string]dbus.Variant{
					"type": dbus.MakeVariant("raw"), "scale": dbus.MakeVariant(tc.scale),
					"width": dbus.MakeVariant(tc.width), "height": dbus.MakeVariant(tc.height),
					"format": dbus.MakeVariant(uint32(5)), "stride": dbus.MakeVariant(tc.stride),
				}}}
			}}
			backend := &KWinShotBackend{owner: ":1.42", transport: &kwinDBusTransport{windowCapture: reply}}
			img, err := backend.CaptureWindowFrame(t.Context(), ":1.42", testKWinUUID, frame)
			switch {
			case tc.want != nil:
				if img != nil || !errors.Is(err, tc.want) {
					t.Fatalf("got %v, %v, want %v", img, err, tc.want)
				}
			case tc.message != "":
				if img != nil || err == nil || !strings.Contains(err.Error(), tc.message) {
					t.Fatalf("got %v, %v, want %q", img, err, tc.message)
				}
			default:
				want := image.Pt(int(tc.width), int(tc.height))
				if err != nil || img == nil || img.Bounds().Size() != want {
					t.Fatalf("got %v, %v, want raster size %v", img, err, want)
				}
			}
		})
	}
}

func TestKWinWindowFrameRejectsNonUUIDAndCancellationBeforeDispatch(t *testing.T) {
	backend := &KWinShotBackend{owner: ":1.42", transport: &kwinDBusTransport{}}
	frame := image.Rect(0, 0, 4, 3)
	for _, owner := range []string{"", ":1.43"} {
		if _, err := backend.CaptureWindowFrame(t.Context(), owner, testKWinUUID, frame); !errors.Is(err, ErrKWinWindowFrameUnsupported) {
			t.Fatalf("capture with mismatched owner %q: %v", owner, err)
		}
	}

	for _, id := range []string{"42", "not-a-window", "00000000-0000-0000-0000-000000000000"} {
		if _, err := backend.CaptureWindowFrame(t.Context(), ":1.42", id, frame); !errors.Is(err, ErrKWinWindowFrameUnsupported) {
			t.Fatalf("UUID %q: %v", id, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := backend.CaptureWindowFrame(ctx, ":1.42", testKWinUUID, frame); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled capture: %v", err)
	}
}

func TestKWinWindowFrameCancellationDuringRead(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	result := map[string]dbus.Variant{
		"type": dbus.MakeVariant("raw"), "scale": dbus.MakeVariant(float64(1)),
		"width": dbus.MakeVariant(uint32(2)), "height": dbus.MakeVariant(uint32(1)),
		"format": dbus.MakeVariant(uint32(5)), "stride": dbus.MakeVariant(uint32(8)),
	}
	img, err := decodeKWinWindowFrame(ctx, read, result, image.Pt(2, 1))
	if img != nil || (!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, os.ErrDeadlineExceeded)) {
		t.Fatalf("blocked read returned %v, %v", img, err)
	}
}

// Older KWin polls POLLOUT before flushing its final buffered QFile chunk.
// Verify the capture transport leaves room for that entire final chunk even
// when a multi-megabyte screenshot repeatedly fills the kernel send buffer.
func TestKWinCaptureStreamBufferedWriter(t *testing.T) {
	r, w, err := newKWinCaptureStream()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const size = 3 << 20
	const tail = 16 << 10
	want := make([]byte, size+tail)
	for i := range want {
		want[i] = byte(i)
	}
	fd := int(w.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	writerDone := make(chan error, 1)
	go func() {
		defer w.Close()
		waitWritable := func() error {
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
				n, err := unix.Poll(fds, 50)
				if errors.Is(err, unix.EINTR) {
					continue
				}
				if err != nil {
					return err
				}
				if n > 0 {
					if fds[0].Revents&unix.POLLOUT == 0 {
						return errors.New("capture socket closed before write")
					}
					return nil
				}
			}
		}
		for offset := 0; offset < size; {
			if err := waitWritable(); err != nil {
				writerDone <- err
				return
			}
			n, err := unix.Write(fd, want[offset:size])
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
				continue
			}
			if err != nil || n <= 0 {
				writerDone <- fmt.Errorf("capture stream write: n=%d err=%w", n, err)
				return
			}
			offset += n
		}
		if err := waitWritable(); err != nil {
			writerDone <- err
			return
		}
		n, err := unix.Write(fd, want[size:])
		if err != nil || n != tail {
			writerDone <- fmt.Errorf("buffered final write: n=%d want=%d err=%w", n, tail, err)
			return
		}
		writerDone <- nil
	}()
	if err := r.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("capture stream truncated or corrupted: got %d bytes, want %d", len(got), len(want))
	}
}
