package perfuncted_test

import (
	"bufio"
	"context"
	"errors"
	"image"
	"image/color"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/screen"
)

func TestScreenWatchKWinPhysicalRegionWithoutTopology(t *testing.T) {
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("dbus-daemon is required for the private KWin transport fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	addr := "unix:path=" + testutil.ShortSocketPath(t, "watch-bus")
	bus := exec.CommandContext(ctx, "dbus-daemon", "--session", "--nofork", "--nopidfile", "--address="+addr, "--print-address=1")
	out, err := bus.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := bus.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = bus.Wait() }()
	if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Fatalf("private bus startup: %v", err)
	}
	service, err := dbusutil.ConnectContext(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	reply, err := service.RequestName("org.kde.KWin", dbus.NameFlagDoNotQueue)
	if err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("private KWin name: %v, %v", reply, err)
	}
	if err := service.Export(physicalRegionKWinFixture{}, "/org/kde/KWin/ScreenShot2", "org.kde.KWin.ScreenShot2"); err != nil {
		t.Fatal(err)
	}
	backend, err := screen.NewKWinShotBackendForBusContext(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	session := perfuncted.NewSessionForTesting(backend, nil, nil, nil, nil)
	defer session.Close()
	bundle := session.Screen().WithContext(ctx)
	rect := image.Rect(8, 13, 11, 15)
	watch, err := bundle.Watch(perfuncted.ScreenWatchOptions{Region: rect, IncludePixels: true})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	frame, ok := <-watch.Frames()
	if !ok {
		t.Fatalf("physical region watch ended: %v", watch.Close())
	}
	if frame.ScreenRect != rect || frame.ImageBounds != rect || len(frame.DirtyRects) != 1 || frame.DirtyRects[0] != rect ||
		frame.CoordinateSpace != screen.WatchCoordinateSpaceKWinWorkspacePixels || len(frame.Pixels) != 1 ||
		color.NRGBAModel.Convert(frame.Pixels[0].At(rect.Min.X, rect.Min.Y)) != (color.NRGBA{R: 17, G: 8, B: 13, A: 255}) || frame.Provenance != nil {
		t.Fatalf("unexpected physical frame: %+v", frame)
	}
	if _, err := frame.MappingAfter(nil); err == nil {
		t.Fatal("physical workspace coordinates were accepted as a desktop mapping")
	}
	if _, err := bundle.Capture(rect); !errors.Is(err, find.ErrUnverifiedCaptureGeometry) {
		t.Fatalf("explicit mapped capture with no verified topology: %v", err)
	}
}

type physicalRegionKWinFixture struct{}

func (physicalRegionKWinFixture) CaptureWorkspace(_ map[string]dbus.Variant, fd dbus.UnixFD) (map[string]dbus.Variant, *dbus.Error) {
	file := os.NewFile(uintptr(fd), "kwin-watch-region")
	defer file.Close()
	const side = 24
	var pixels [side * side * 4]byte
	for y := range side {
		for x := range side {
			i := (y*side + x) * 4
			pixels[i], pixels[i+1], pixels[i+2], pixels[i+3] = byte(y), byte(x), 17, 255
		}
	}
	if _, err := file.Write(pixels[:]); err != nil {
		return nil, dbus.MakeFailedError(err)
	}
	return map[string]dbus.Variant{
		"width": dbus.MakeVariant(uint32(side)), "height": dbus.MakeVariant(uint32(side)),
		"stride": dbus.MakeVariant(uint32(4 * side)), "format": dbus.MakeVariant(uint32(4)),
	}, nil
}
