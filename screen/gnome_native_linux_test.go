//go:build linux

package screen

import (
	"context"
	"encoding/binary"
	"errors"
	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"golang.org/x/sys/unix"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGnomeNativeCapturePassesAnonymousTransport(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	backend, provider := newPrivateGnomeNativeCapture(t)
	provider.mu.Lock()
	provider.requireUnlinkedTransport = true
	provider.mu.Unlock()

	if img, err := backend.Grab(t.Context(), image.Rectangle{}); err != nil || img == nil {
		t.Errorf("native capture over an unnamed descriptor: image=%t error=%v", img != nil, err)
	}
	if frame, err := backend.CaptureDesktop(t.Context()); err != nil || frame.Image == nil {
		t.Errorf("verified capture over an unnamed descriptor: image=%t error=%v", frame.Image != nil, err)
	}
	files, err := os.ReadDir(root)
	if err != nil || len(files) != 0 {
		t.Fatalf("capture left transport files behind: %v (%v)", files, err)
	}
}

func TestGnomeVerifiedCaptureRejectsMismatchedPNGHeaderBeforeDecoding(t *testing.T) {
	backend, provider := newPrivateGnomeNativeCapture(t)
	provider.mu.Lock()
	provider.pngHeaderSize = image.Pt(8, 4)
	provider.mu.Unlock()

	frame, err := backend.CaptureDesktop(t.Context())
	if frame.Image != nil || !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
		t.Fatalf("mismatched header returned image=%t error=%v, want rejected geometry", frame.Image != nil, err)
	}
}

func TestGnomeNativeCaptureValidatesGeometryBeforePNGDecoding(t *testing.T) {
	backend, provider := newPrivateGnomeNativeCapture(t)
	provider.mu.Lock()
	provider.pngHeaderSize = image.Pt(8, 4)
	provider.mu.Unlock()

	if img, err := backend.Grab(t.Context(), image.Rectangle{}); img != nil || !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
		t.Errorf("mismatched PNG header returned image=%t error=%v, want rejected geometry", img != nil, err)
	}

	provider.mu.Lock()
	provider.pngHeaderSize = image.Point{}
	provider.logicalWidth = maxCaptureAxis + 1
	provider.invalidPNG = true
	provider.mu.Unlock()
	if img, err := backend.Grab(t.Context(), image.Rectangle{}); img != nil || err == nil || !strings.Contains(err.Error(), "logical capture dimensions") {
		t.Errorf("invalid metadata returned image=%t error=%v, want logical dimension failure before decoding", img != nil, err)
	}
}

type privateGnomeCore struct{}

func (privateGnomeCore) GetProtocolVersion() (uint32, *dbus.Error) {
	return gnomebridge.ProtocolVersion, nil
}
func (privateGnomeCore) GetExtensionVersion() (string, *dbus.Error) {
	return gnomebridge.ExtensionVersion, nil
}
func (privateGnomeCore) GetShellVersion() (string, *dbus.Error) { return "51.0", nil }
func (privateGnomeCore) GetCapabilities() ([]string, *dbus.Error) {
	return []string{gnomebridge.CapabilityScreen}, nil
}

type privateGnomeCapture struct {
	mu                       sync.Mutex
	screenSize               dbus.Variant
	onSize                   func()
	captures                 []string
	reject                   bool
	invalidPNG               bool
	pngHeaderSize            image.Point
	mismatchedGeometry       bool
	requireUnlinkedTransport bool
	logicalWidth             int32
	shiftedRegion            bool
	fractional               bool
}

func (p *privateGnomeCapture) Get(iface, property string) (dbus.Variant, *dbus.Error) {
	if iface != "org.gnome.Shell.Introspect" || property != "ScreenSize" {
		return dbus.Variant{}, dbus.MakeFailedError(errors.New("unexpected property"))
	}
	p.mu.Lock()
	size, onSize := p.screenSize, p.onSize
	p.mu.Unlock()
	if onSize != nil {
		onSize()
	}
	return size, nil
}

func (p *privateGnomeCapture) capture(fd dbus.UnixFD, kind string) (int32, int32, int32, int32, int32, int32, float64, *dbus.Error) {
	p.mu.Lock()
	p.captures = append(p.captures, kind)
	reject, invalid, mismatch, requireUnlinkedTransport := p.reject, p.invalidPNG, p.mismatchedGeometry, p.requireUnlinkedTransport
	logicalWidth, pngHeaderSize, fractional := p.logicalWidth, p.pngHeaderSize, p.fractional
	p.mu.Unlock()
	if reject {
		return 0, 0, 0, 0, 0, 0, 0, dbus.MakeFailedError(errors.New("capture rejected"))
	}
	f := os.NewFile(uintptr(fd), "private-gnome-image")
	defer f.Close()
	if requireUnlinkedTransport {
		var stat unix.Stat_t
		if err := unix.Fstat(int(fd), &stat); err != nil {
			return 0, 0, 0, 0, 0, 0, 0, dbus.MakeFailedError(err)
		}
		if stat.Nlink != 0 {
			return 0, 0, 0, 0, 0, 0, 0, dbus.MakeFailedError(errors.New("screenshot descriptor still has a filesystem link"))
		}
	}
	if pngHeaderSize != (image.Point{}) {
		// Send the PNG prefix only. Geometry must be rejected before any
		// request for the rest of the image.
		var prefix [24]byte
		copy(prefix[:], capturePNGSignature+"\x00\x00\x00\x0dIHDR")
		binary.BigEndian.PutUint32(prefix[16:20], uint32(pngHeaderSize.X))
		binary.BigEndian.PutUint32(prefix[20:24], uint32(pngHeaderSize.Y))
		if _, err := f.Write(prefix[:]); err != nil {
			return 0, 0, 0, 0, 0, 0, 0, dbus.MakeFailedError(err)
		}
	} else if invalid {
		if _, err := f.Write([]byte("bad image")); err != nil {
			return 0, 0, 0, 0, 0, 0, 0, dbus.MakeFailedError(err)
		}
	} else {
		img := image.NewRGBA(image.Rect(0, 0, 4, 4))
		img.SetRGBA(0, 0, color.RGBA{R: 255, A: 255})
		img.SetRGBA(2, 2, color.RGBA{G: 255, A: 255})
		if err := png.Encode(f, img); err != nil {
			return 0, 0, 0, 0, 0, 0, 0, dbus.MakeFailedError(err)
		}
	}

	if mismatch {
		return 0, 0, 2, 2, 1, 1, 2, nil
	}
	if fractional {
		if logicalWidth != 0 {
			return 0, 0, logicalWidth, 3, 4, 4, 1.25, nil
		}
		return 0, 0, 3, 3, 4, 4, 1.25, nil
	}
	if logicalWidth != 0 {
		return 0, 0, logicalWidth, 2, 4, 4, 2, nil
	}
	return 0, 0, 2, 2, 4, 4, 2, nil
}
func (p *privateGnomeCapture) CaptureFull(fd dbus.UnixFD) (int32, int32, int32, int32, int32, int32, float64, *dbus.Error) {
	return p.capture(fd, "full")
}
func (p *privateGnomeCapture) CaptureRegion(fd dbus.UnixFD, x, y, w, h int32) (int32, int32, int32, int32, int32, int32, float64, *dbus.Error) {
	if w <= 0 || h <= 0 {
		return 0, 0, 0, 0, 0, 0, 0, dbus.MakeFailedError(errors.New("invalid requested region"))
	}
	_, _, width, height, pixelWidth, pixelHeight, scale, err := p.capture(fd, "region")
	p.mu.Lock()
	if p.shiftedRegion {
		x++
	}
	p.mu.Unlock()
	return x, y, width, height, pixelWidth, pixelHeight, scale, err
}
func newPrivateGnomeNativeCapture(t *testing.T) (*GnomeNativeScreenBackend, *privateGnomeCapture) {
	t.Helper()
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("private D-Bus server unavailable")
	}
	socketDir, err := os.MkdirTemp("/var/tmp", "pf-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(socketDir); err != nil {
			t.Errorf("remove private D-Bus directory: %v", err)
		}
	})
	address := "unix:path=" + filepath.Join(socketDir, "bus")
	proc := exec.Command("dbus-daemon", "--session", "--nofork", "--address="+address)
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proc.Process.Kill(); _ = proc.Wait() })
	var service *dbus.Conn
	for i := 0; i < 100; i++ {
		service, err = dbusutil.SessionBusAddressContext(context.Background(), address)
		if err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	reply, err := service.RequestName(gnomebridge.BusName, dbus.NameFlagDoNotQueue)
	if err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("register service: reply=%v err=%v", reply, err)
	}
	if lintShadow109 := service.Export(privateGnomeCore{}, dbus.ObjectPath(gnomebridge.ObjectPath), gnomebridge.CoreInterface); lintShadow109 != nil {
		t.Fatal(lintShadow109)
	}
	capture := &privateGnomeCapture{screenSize: dbus.MakeVariant(struct{ W, H int32 }{12, 10})}
	if err := service.Export(capture, "/org/gnome/Shell/Introspect", "org.freedesktop.DBus.Properties"); err != nil {
		t.Fatal(err)
	}
	if lintShadow113 := service.Export(capture, dbus.ObjectPath(gnomebridge.ObjectPath), gnomebridge.ScreenInterface); lintShadow113 != nil {
		t.Fatal(lintShadow113)
	}
	runtime := env.FromEnviron([]string{"DBUS_SESSION_BUS_ADDRESS=" + address})
	backend, err := NewGnomeNativeScreenBackendForRuntimeContext(context.Background(), runtime)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	return backend, capture
}

func TestGnomeNativePrivateBusCaptureIsPixelCorrectAndReleasesOwnedFiles(t *testing.T) {
	b, provider := newPrivateGnomeNativeCapture(t)
	ctx := context.Background()
	full, err := b.Grab(ctx, image.Rectangle{})
	if err != nil {
		t.Fatal(err)
	}
	if full.Bounds() != image.Rect(0, 0, 2, 2) || !isSyntheticPixelColor(full.At(0, 0), 255, 0) || !isSyntheticPixelColor(full.At(1, 1), 0, 255) {
		t.Fatalf("wrong GNOME logical full image: bounds=%v", full.Bounds())
	}
	region, err := b.Grab(ctx, image.Rect(5, 7, 7, 9))
	if err != nil {
		t.Fatal(err)
	}
	if region.Bounds() != image.Rect(0, 0, 2, 2) {
		t.Fatalf("GNOME region geometry changed: %v", region.Bounds())
	}
	fullHash, err := b.GrabFullHash(ctx)
	if err != nil || fullHash != find.PixelHash(full, nil) {
		t.Fatalf("full hash mismatch: %08x %v", fullHash, err)
	}
	regionHash, err := b.GrabRegionHash(ctx, image.Rect(5, 7, 7, 9))
	if err != nil || regionHash != find.PixelHash(region, nil) {
		t.Fatalf("region hash mismatch: %08x %v", regionHash, err)
	}
	w, h, err := b.Resolution()
	if err != nil || w != 2 || h != 2 {
		t.Fatalf("resolution %dx%d %v", w, h, err)
	}
	if !b.CanonicalHashing() {
		t.Fatal("native capture did not advertise canonical pixel hashing")
	}
	provider.mu.Lock()
	counts := len(provider.captures)
	provider.mu.Unlock()
	if counts != 5 {
		t.Fatalf("native bridge capture count = %d, want 5", counts)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if img, err := b.Grab(context.Background(), image.Rectangle{}); err == nil || img != nil {
		t.Fatalf("closed GNOME bridge returned image %v %v", img, err)
	}
}

func TestGnomeNativeRejectsEmptyRegionBeforeSideEffects(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	backend, provider := newPrivateGnomeNativeCapture(t)
	img, err := backend.Grab(context.Background(), image.Rect(5, 7, 5, 9))
	if img != nil || err == nil || !strings.Contains(err.Error(), "invalid empty capture region") {
		t.Fatalf("empty GNOME capture region returned image=%v err=%v", img, err)
	}
	provider.mu.Lock()
	captures := len(provider.captures)
	provider.mu.Unlock()
	if captures != 0 {
		t.Fatalf("invalid GNOME region reached the capture service %d times", captures)
	}
	files, globErr := filepath.Glob(filepath.Join(os.TempDir(), "perfuncted-gnome-capture-*.png"))
	if globErr != nil || len(files) != 0 {
		t.Fatalf("invalid GNOME region created capture files: %v err=%v", files, globErr)
	}
}

func TestGnomeNativePrivateBusDenyAndCorruptCaptureFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deny, corrupt bool
	}{
		{"permission denial", true, false}, {"malformed PNG", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, provider := newPrivateGnomeNativeCapture(t)
			provider.mu.Lock()
			provider.reject = tc.deny
			provider.invalidPNG = tc.corrupt
			provider.mu.Unlock()
			img, err := b.Grab(context.Background(), image.Rectangle{})
			if err == nil || img != nil {
				t.Fatalf("untrusted capture accepted: %v %v", img, err)
			}
		})
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	b, provider := newPrivateGnomeNativeCapture(t)
	if _, err := b.Grab(canceled, image.Rectangle{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled capture accepted: %v", err)
	}
	provider.mu.Lock()
	attempted := len(provider.captures)
	provider.mu.Unlock()
	if attempted != 0 {
		t.Fatal("canceled capture reached GNOME service")
	}
}

func TestGnomeNativeCaptureTemporaryFileRemovedOnSuccessAndFailedDecode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	b, provider := newPrivateGnomeNativeCapture(t)
	if _, err := b.Grab(context.Background(), image.Rectangle{}); err != nil {
		t.Fatal(err)
	}
	if files, err := filepath.Glob(filepath.Join(dir, "perfuncted-gnome-capture-*")); err != nil || len(files) > 0 {
		t.Fatalf("successful GNOME capture left transport files: %v %v", files, err)
	}
	provider.mu.Lock()
	provider.mismatchedGeometry = true
	provider.mu.Unlock()
	if img, err := b.Grab(context.Background(), image.Rectangle{}); err == nil || img != nil {
		t.Fatalf("mismatched provider dimensions accepted: image=%v err=%v", img, err)
	}
	if files, err := filepath.Glob(filepath.Join(dir, "perfuncted-gnome-capture-*")); err != nil || len(files) > 0 {
		t.Fatalf("failed GNOME capture left transport files: %v %v", files, err)
	}
}
func TestGnomeNativeUninitializedBackendAndCanceledHashOperationsFailClosed(t *testing.T) {
	for _, backend := range []*GnomeNativeScreenBackend{nil, {}} {
		if img, err := backend.Grab(context.Background(), image.Rectangle{}); err == nil || img != nil {
			t.Fatalf("missing bridge accepted capture: %v %v", img, err)
		}
		if _, err := backend.GrabFullHash(context.Background()); err == nil {
			t.Fatal("missing bridge accepted full hash")
		}
		if _, err := backend.GrabRegionHash(context.Background(), image.Rect(0, 0, 2, 2)); err == nil {
			t.Fatal("missing bridge accepted region hash")
		}
		if w, h, err := backend.ResolutionWithContext(context.Background()); err == nil || w != 0 || h != 0 {
			t.Fatalf("missing bridge resolution=%dx%d %v", w, h, err)
		}
		if err := backend.Close(); err != nil {
			t.Fatalf("nil bridge close: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	backend, provider := newPrivateGnomeNativeCapture(t)
	if _, err := backend.GrabFullHash(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled hash: %v", err)
	}
	if _, err := backend.GrabRegionHash(ctx, image.Rect(0, 0, 2, 2)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled region hash: %v", err)
	}
	if _, _, err := backend.ResolutionWithContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled resolution: %v", err)
	}
	provider.mu.Lock()
	invocations := len(provider.captures)
	provider.mu.Unlock()
	if invocations != 0 {
		t.Fatal("canceled operations reached screenshot service")
	}
}

func isSyntheticPixelColor(pixel color.Color, red, green uint8) bool {
	rgba, ok := pixel.(color.RGBA)
	return ok && rgba.R == red && rgba.G == green
}

func TestNormalizeGnomeCaptureMapsPixelsToLogicalGeometry(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			src.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), A: 0xff})
		}
	}

	got, err := normalizeGnomeCapture(context.Background(), src, gnomebridge.ScreenCapture{
		Width:       2,
		Height:      2,
		PixelWidth:  4,
		PixelHeight: 4,
		Scale:       2,
	})
	if err != nil {
		t.Fatalf("normalizeGnomeCapture: %v", err)
	}
	if got.Bounds() != image.Rect(0, 0, 2, 2) {
		t.Fatalf("normalized bounds = %v, want 2x2 origin", got.Bounds())
	}
	if got.At(1, 1) != (color.RGBA{R: 2, G: 2, B: 0, A: 0xff}) {
		t.Fatalf("normalized bottom-right pixel = %v, want source pixel (2,2)", got.At(1, 1))
	}
}

type cancelingCaptureImage struct {
	image.Image
	cancel context.CancelFunc
	reads  int
}

func (img *cancelingCaptureImage) At(x, y int) color.Color {
	img.reads++
	img.cancel()
	return img.Image.At(x, y)
}

func TestNormalizeGnomeCaptureStopsResamplingOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("capture request withdrawn")
	frame := &cancelingCaptureImage{
		Image:  image.NewRGBA(image.Rect(0, 0, 8192, 8)),
		cancel: func() { cancel(cause) },
	}
	capture := gnomebridge.ScreenCapture{Width: 4096, Height: 4, PixelWidth: 8192, PixelHeight: 8, Scale: 2}
	got, err := normalizeGnomeCapture(ctx, frame, capture)
	if got != nil || !errors.Is(err, context.Canceled) || !errors.Is(err, cause) || frame.reads == 0 || frame.reads > 128 {
		t.Fatalf("cancelled normalization = image %t, error %v, pixel reads %d", got != nil, err, frame.reads)
	}
}

func TestNormalizeGnomeCaptureRejectsMetadataMismatch(t *testing.T) {
	_, err := normalizeGnomeCapture(context.Background(),
		image.NewRGBA(image.Rect(0, 0, 4, 4)),
		gnomebridge.ScreenCapture{
			Width:       2,
			Height:      2,
			PixelWidth:  3,
			PixelHeight: 4,
			Scale:       2,
		},
	)
	if err == nil {
		t.Fatal("normalizeGnomeCapture accepted mismatched PNG geometry")
	}
}

func TestGnomeNativeRejectsOutOfRangeLogicalCaptureDimensions(t *testing.T) {
	backend, provider := newPrivateGnomeNativeCapture(t)
	provider.mu.Lock()
	// The provider still returns its normal 4x4 PNG. Keep the regression
	// fixture small while exercising the independent logical size check.
	provider.logicalWidth = 65536
	provider.mu.Unlock()
	img, err := backend.Grab(t.Context(), image.Rectangle{})
	if img != nil || err == nil || !strings.Contains(err.Error(), "logical capture dimensions") {
		t.Fatalf("invalid native logical geometry produced pixels=%t err=%v", img != nil, err)
	}
}

func TestGnomeNativeCancellationDuringBoundsQuery(t *testing.T) {
	b, provider := newPrivateGnomeNativeCapture(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("preview stopped")
	release := make(chan struct{})
	defer close(release)
	provider.mu.Lock()
	provider.onSize = func() {
		cancel(cause)
		<-release
	}
	provider.mu.Unlock()
	img, err := b.Grab(ctx, image.Rect(0, 0, 2, 2))
	if img != nil || !errors.Is(err, context.Canceled) || !errors.Is(err, cause) || errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
		t.Errorf("canceled bounds query returned pixels=%t err=%v", img != nil, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.captures) != 0 {
		t.Errorf("captured after cancellation: %v", provider.captures)
	}
}

func TestGnomeNativeRejectsClippedRegionsBeforeCapture(t *testing.T) {
	b, provider := newPrivateGnomeNativeCapture(t)
	edge := image.Rect(10, 8, 12, 10)
	if frame, err := b.CaptureRegion(t.Context(), edge); err != nil || frame.ScreenRect != edge {
		t.Fatalf("capture at desktop edge: %v, %v", frame.ScreenRect, err)
	}
	reject := func(rect image.Rectangle) {
		t.Helper()
		if img, err := b.Grab(t.Context(), rect); img != nil || !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
			t.Errorf("Grab %v returned pixels=%t err=%v", rect, img != nil, err)
		}
		if frame, err := b.CaptureRegion(t.Context(), rect); frame.Image != nil || !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
			t.Errorf("CaptureRegion %v returned pixels=%t err=%v", rect, frame.Image != nil, err)
		}
	}
	for _, origin := range []image.Point{{-1, 0}, {0, -1}, {11, 8}, {10, 9}} {
		reject(image.Rect(0, 0, 2, 2).Add(origin))
	}
	provider.mu.Lock()
	provider.screenSize = dbus.MakeVariant("unknown")
	provider.mu.Unlock()
	reject(edge)
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.captures) != 1 {
		t.Errorf("expected only the exact edge capture, got %v", provider.captures)
	}
}

func TestGnomeNativeRejectsRegionAtDifferentDesktopOrigin(t *testing.T) {
	backend, provider := newPrivateGnomeNativeCapture(t)
	provider.mu.Lock()
	provider.shiftedRegion = true
	provider.mu.Unlock()
	region := image.Rect(5, 7, 7, 9)
	img, err := backend.Grab(t.Context(), region)
	if img != nil || !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
		t.Fatalf("different provider origin returned pixels=%t err=%v", img != nil, err)
	}
	hash, err := backend.GrabRegionHash(t.Context(), region)
	if hash != 0 || !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
		t.Fatalf("different provider origin returned hash=%x err=%v", hash, err)
	}
}

func TestValidateGnomeCaptureRectRejectsWireOverflow(t *testing.T) {
	for _, tc := range []struct {
		name string
		rect image.Rectangle
	}{
		{name: "origin", rect: image.Rect(math.MaxInt32+1, 0, math.MaxInt32+2, 1)},
		{name: "width", rect: image.Rectangle{Min: image.Point{}, Max: image.Point{X: math.MaxInt32 + 1, Y: 1}}},
		{name: "height", rect: image.Rectangle{Min: image.Point{}, Max: image.Point{X: 1, Y: math.MaxInt32 + 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateGnomeCaptureRect(tc.rect); err == nil {
				t.Fatal("capture rectangle exceeded the D-Bus int32 contract without an error")
			}
		})
	}
}

func TestGnomeNativeCaptureDoesNotDispatchWithoutPrivateTransport(t *testing.T) {
	backend, provider := newPrivateGnomeNativeCapture(t)
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", missing)
	for _, rect := range []image.Rectangle{{}, image.Rect(1, 2, 3, 4)} {
		img, err := backend.Grab(context.Background(), rect)
		if img != nil || err == nil || !strings.Contains(err.Error(), "create transport") {
			t.Fatalf("capture %v = (%v, %v), want transport error", rect, img, err)
		}
	}
	provider.mu.Lock()
	captures := len(provider.captures)
	provider.mu.Unlock()
	if captures != 0 {
		t.Fatalf("capture service received %d requests without transport", captures)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("unexpected temporary directory state: %v", err)
	}
}

func TestGnomeNativeDesktopCaptureUsesAttestedCoordinates(t *testing.T) {
	b, provider := newPrivateGnomeNativeCapture(t)
	c, err := b.CaptureDesktop(context.Background())
	if err != nil || c.ScreenRect != image.Rect(0, 0, 2, 2) || c.Image.Bounds().Size() != image.Pt(4, 4) {
		t.Fatalf("desktop provenance: %+v, %v", c, err)
	}
	provider.mu.Lock()
	provider.mismatchedGeometry = true
	provider.mu.Unlock()
	if c, err := b.CaptureDesktop(context.Background()); err == nil || c.Image != nil {
		t.Fatalf("mismatched provenance: %+v, %v", c, err)
	}
}

func TestGnomeNativeCaptureKeepsFractionalProvenance(t *testing.T) {
	b, provider := newPrivateGnomeNativeCapture(t)
	provider.mu.Lock()
	provider.fractional = true
	provider.mu.Unlock()
	region := image.Rect(4, 2, 7, 5)
	capture, err := b.CaptureRegion(t.Context(), region)
	if err != nil {
		t.Fatal(err)
	}
	mapping, ok := capture.Provenance()
	if !ok || mapping.DesktopRect != region || mapping.SourceScaleX != 1.25 || mapping.PixelBounds.Size() != image.Pt(4, 4) {
		t.Fatalf("fractional region provenance: %+v", mapping)
	}
	if _, err := b.GrabVerified(t.Context(), region); !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
		t.Fatalf("integer-only recognition accepted fractional sampling: %v", err)
	}
	provider.mu.Lock()
	provider.logicalWidth = 4
	provider.mu.Unlock()
	if _, err := b.CaptureRegion(t.Context(), image.Rect(4, 2, 8, 5)); !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
		t.Fatalf("four native pixels were accepted for four logical pixels at scale 1.25: %v", err)
	}
}

func TestNormalizeGnomeScaledFramePreservesAlphaAndOrigin(t *testing.T) {
	bounds := image.Rect(-3, 7, 2, 13)
	rgba, nrgba := image.NewRGBA(bounds), image.NewNRGBA(bounds)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			alpha := uint8(255 - (x-bounds.Min.X)*40)
			rgba.SetRGBA(x, y, color.RGBA{R: 40, G: uint8(y), A: alpha})
			nrgba.SetNRGBA(x, y, color.NRGBA{R: 140, G: uint8(y), A: alpha})
		}
	}
	metadata := gnomebridge.ScreenCapture{Width: 2, Height: 3, PixelWidth: 5, PixelHeight: 6, Scale: 2}
	for _, src := range []image.Image{rgba, nrgba, struct{ image.Image }{nrgba}} {
		got, err := normalizeGnomeCapture(t.Context(), src, metadata)
		if err != nil || got == nil {
			t.Fatalf("scaled %T: %v", src, err)
		}
		for y := range int(metadata.Height) {
			for x := range int(metadata.Width) {
				want := color.RGBAModel.Convert(src.At(bounds.Min.X+x*5/2, bounds.Min.Y+y*6/3))
				if pixel := got.At(x, y); pixel != want {
					t.Errorf("scaled %T pixel (%d,%d) = %v, want %v", src, x, y, pixel, want)
				}
			}
		}
	}
}

func BenchmarkNormalizeGnomeScaledFrame(b *testing.B) {
	bounds := image.Rect(0, 0, 3840, 2160)
	opaque, mixed := image.NewRGBA(bounds), image.NewNRGBA(bounds)
	for i := 0; i < len(opaque.Pix); i += 4 {
		opaque.Pix[i], opaque.Pix[i+1], opaque.Pix[i+2], opaque.Pix[i+3] = byte(i/4), 32, 64, 255
		mixed.Pix[i], mixed.Pix[i+1], mixed.Pix[i+2], mixed.Pix[i+3] = byte(i/4), 32, 64, 255
		if i%32 == 0 {
			mixed.Pix[i+3] = 128
		}
	}
	metadata := gnomebridge.ScreenCapture{Width: 1920, Height: 1080, PixelWidth: 3840, PixelHeight: 2160, Scale: 2}
	for _, tc := range []struct {
		name  string
		frame image.Image
	}{
		{"RGBA", opaque},
		{"NRGBA", mixed},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				frame, err := normalizeGnomeCapture(b.Context(), tc.frame, metadata)
				if err != nil || frame == nil || frame.Bounds() != image.Rect(0, 0, 1920, 1080) {
					b.Fatalf("scaled frame could not be normalized: %v", err)
				}
			}
		})
	}
}

func TestGnomeNativeRegionWatchKeepsLogicalSampling(t *testing.T) {
	b, _ := newPrivateGnomeNativeCapture(t)
	rect := image.Rect(3, 7, 5, 9)
	legacy, err := b.Grab(t.Context(), rect)
	if err != nil {
		t.Fatal(err)
	}
	for _, watch := range []contextutil.ScreenWatchTargetKind{contextutil.ScreenWatchRegion, contextutil.ScreenWatchWindow} {
		ctx := contextutil.WithScreenWatchTarget(t.Context(), watch)
		frame, err := b.CaptureRegion(ctx, rect)
		if err != nil {
			t.Fatal(err)
		}
		mapping, valid := frame.Provenance()
		if frame.ScreenRect != rect || frame.Image.Bounds() != legacy.Bounds() ||
			frame.Image.At(1, 1) != legacy.At(1, 1) || !valid ||
			mapping.PixelBounds != legacy.Bounds() || mapping.SourceScaleX != 2 || mapping.SourcePixels.Size() != image.Pt(4, 4) {
			t.Fatalf("watch kind %d returned bounds %v and mapping %+v, want legacy bounds %v and native scale 2", watch, frame.Image.Bounds(), mapping, legacy.Bounds())
		}
	}
}
