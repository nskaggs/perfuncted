//go:build linux

package screen

import (
	"bytes"
	"context"
	"errors"
	"image"
	"os"
	"syscall"
	"testing"

	"github.com/godbus/dbus/v5"
)

// The fixture writes through the same Unix-pipe boundary as KWin, but does not
// connect to D-Bus or a desktop. Both revisions consume identical workspace
// bytes and call CaptureArea with the identical requested ROI.
type performanceKWinPipe struct {
	dbus.BusObject
	data     []byte
	metadata map[string]dbus.Variant
	done     chan error
}

func (p *performanceKWinPipe) CallWithContext(_ context.Context, method string, _ dbus.Flags, args ...any) *dbus.Call {
	if method != kwinShotIface+".CaptureWorkspace" || len(args) != 2 {
		return &dbus.Call{Err: errors.New("expected native workspace capture")}
	}
	options, ok := args[0].(map[string]dbus.Variant)
	if !ok || options["native-resolution"].Value() != true {
		return &dbus.Call{Err: errors.New("missing native-resolution option")}
	}
	fd, ok := args[1].(dbus.UnixFD)
	if !ok {
		return &dbus.Call{Err: errors.New("missing capture descriptor")}
	}
	duplicate, err := syscall.Dup(int(fd))
	if err != nil {
		return &dbus.Call{Err: err}
	}
	writer := os.NewFile(uintptr(duplicate), "performance-kwin-pipe")
	p.done = make(chan error, 1)
	done := p.done
	go func() {
		_, writeErr := writer.Write(p.data)
		closeErr := writer.Close()
		done <- errors.Join(writeErr, closeErr)
	}()
	return &dbus.Call{Body: []any{p.metadata}}
}

func BenchmarkPerformanceKWinROI(b *testing.B) {
	for _, tc := range []struct {
		name string
		size image.Point
	}{
		{"FullHD-400x300", image.Pt(1920, 1080)},
		{"4K-400x300", image.Pt(3840, 2160)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			stride := tc.size.X*4 + 32
			data := make([]byte, stride*tc.size.Y)
			for i := range data {
				data[i] = byte(i*17 + i/13)
			}
			metadata := map[string]dbus.Variant{
				"width":  dbus.MakeVariant(uint32(tc.size.X)),
				"height": dbus.MakeVariant(uint32(tc.size.Y)),
				"stride": dbus.MakeVariant(uint32(stride)),
				"format": dbus.MakeVariant(uint32(4)),
			}
			roi := image.Rect(320, 240, 720, 540)
			ref, err := performanceOriginalKWinRegion(data, image.Rectangle{}, metadata, image.Rectangle{})
			if err != nil {
				b.Fatal(err)
			}
			want := cropImage(ref, roi)
			wantR, wantG, wantB, wantA := want.At(roi.Min.X, roi.Min.Y).RGBA()
			fixture := &performanceKWinPipe{data: data, metadata: metadata}
			transport := &kwinDBusTransport{kwin: fixture}
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := transport.CaptureArea(context.Background(), roi)
				if err != nil {
					b.Fatal(err)
				}
				if writeErr := <-fixture.done; writeErr != nil {
					b.Fatal(writeErr)
				}
				if got.Bounds() != want.Bounds() {
					b.Fatalf("bounds=%v want=%v", got.Bounds(), want.Bounds())
				}
				r, g, bl, a := got.At(roi.Min.X, roi.Min.Y).RGBA()
				if r != wantR || g != wantG || bl != wantB || a != wantA {
					b.Fatal("ROI pixel changed")
				}
			}
		})
	}
}

func BenchmarkKWinAuthorizationProbe(b *testing.B) {
	const width, height = 3840, 2160
	for _, tc := range []struct {
		name string
		roi  image.Rectangle
		want image.Point
	}{
		{"workspace decode", image.Rectangle{}, image.Pt(width, height)},
		{"one-pixel decode", image.Rect(0, 0, 1, 1), image.Pt(1, 1)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			fixture := &performanceKWinPipe{
				data: make([]byte, width*height*4),
				metadata: map[string]dbus.Variant{
					"width":  dbus.MakeVariant(uint32(width)),
					"height": dbus.MakeVariant(uint32(height)),
					"stride": dbus.MakeVariant(uint32(width * 4)),
					"format": dbus.MakeVariant(uint32(kwinARGB32Premultiplied)),
				},
			}
			transport := &kwinDBusTransport{kwin: fixture}
			b.ReportAllocs()
			for b.Loop() {
				var img image.Image
				var err error
				if tc.roi.Empty() {
					img, err = transport.CaptureActiveScreen(b.Context())
				} else {
					img, err = transport.CaptureArea(b.Context(), tc.roi)
				}
				if writeErr := <-fixture.done; writeErr != nil {
					b.Fatal(writeErr)
				}
				if err != nil || img.Bounds().Size() != tc.want {
					b.Fatalf("probe image=%v error=%v, want %v", img, err, tc.want)
				}
			}
		})
	}
}

func BenchmarkKWinPremultipliedFrame(b *testing.B) {
	bounds := image.Rect(0, 0, 1920, 1080)
	for _, mixed := range []bool{false, true} {
		name := "opaque"
		if mixed {
			name = "mixed-alpha"
		}
		b.Run(name, func(b *testing.B) {
			data := make([]byte, bounds.Dx()*bounds.Dy()*4)
			for i := 0; i < len(data); i += 4 {
				data[i], data[i+1], data[i+2], data[i+3] = 8, 12, 16, 255
				if mixed && i%32 == 0 {
					data[i+3] = 128
				}
			}
			metadata := map[string]dbus.Variant{
				"format": dbus.MakeVariant(uint32(kwinARGB32Premultiplied)),
			}
			b.ReportAllocs()
			for b.Loop() {
				img, err := decodeKWinRawPixelsStream(b.Context(), bytes.NewReader(data), bounds, metadata, image.Rectangle{})
				if err != nil || img == nil || img.Bounds() != bounds {
					b.Fatalf("premultiplied frame dimensions or decode failed: %v", err)
				}
			}
		})
	}
}
