//go:build linux
// +build linux

package screen

import (
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/capturepng"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"golang.org/x/sys/unix"
)

var _ Screenshotter = (*GnomeShellScreenshotBackend)(nil)

// GrabFullHash returns a fast pixel hash of the entire screen.
func (b *GnomeShellScreenshotBackend) GrabFullHash(ctx context.Context) (uint32, error) {
	return b.GrabRegionHash(ctx, image.Rectangle{})
}

// GrabRegionHash returns a fast pixel hash of rect.
func (b *GnomeShellScreenshotBackend) GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	img, err := b.Grab(ctx, rect)
	if err != nil {
		return 0, err
	}
	return capturedPixelHash(ctx, img)
}

const (
	gnomeShellShotDest  = "org.gnome.Shell.Screenshot"
	gnomeShellShotPath  = "/org/gnome/Shell/Screenshot"
	gnomeShellShotIface = "org.gnome.Shell.Screenshot"
)

// GnomeShellScreenshotBackend captures the screen through GNOME Shell's native
// org.gnome.Shell.Screenshot D-Bus service. GNOME Shell restricts this service
// to trusted callers unless the shell is running in unsafe mode.
type GnomeShellScreenshotBackend struct {
	conn *dbus.Conn
	obj  dbus.BusObject
}

// CanonicalHashing reports that GNOME Shell hashes are computed from Grab
// pixels using the public find.PixelHash representation.
func (b *GnomeShellScreenshotBackend) CanonicalHashing() bool { return true }

// NewGnomeShellScreenshotBackendForBus returns a backend for the session bus at
// addr when GNOME Shell's screenshot service is reachable and authorized.
func NewGnomeShellScreenshotBackendForBus(addr string) (*GnomeShellScreenshotBackend, error) {
	return NewGnomeShellScreenshotBackendForBusContext(context.Background(), addr)
}

// NewGnomeShellScreenshotBackendForBusContext verifies screenshot access
// while honoring ctx during session-bus setup and authorization probing.
func NewGnomeShellScreenshotBackendForBusContext(ctx context.Context, addr string) (*GnomeShellScreenshotBackend, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if addr == "" {
		return nil, fmt.Errorf("screen/gnome-shell: D-Bus session unset")
	}
	conn, err := dbusutil.SessionBusAddressContext(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("screen/gnome-shell: D-Bus session: %w", err)
	}
	hasService, err := dbusutil.HasServiceContext(ctx, conn, gnomeShellShotDest)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("screen/gnome-shell: inspect session bus: %w", err), conn.Close())
	}
	if !hasService {
		return nil, errors.Join(
			fmt.Errorf("screen/gnome-shell: %s not on session bus", gnomeShellShotDest),
			conn.Close(),
		)
	}
	b := &GnomeShellScreenshotBackend{
		conn: conn,
		obj:  conn.Object(gnomeShellShotDest, gnomeShellShotPath),
	}
	if _, err := b.Grab(ctx, image.Rect(0, 0, 1, 1)); err != nil {
		return nil, errors.Join(
			fmt.Errorf("screen/gnome-shell: authorization check failed: %w", err),
			conn.Close(),
		)
	}
	return b, nil
}

func newTempScreenshotFile(prefix string) (*os.File, error) {
	f, err := os.CreateTemp("", prefix)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func removeScreenshotIfOwned(path, requestedPath string) error {
	if path == requestedPath {
		return os.Remove(path)
	}
	return nil
}

func openScreenshotFile(path string, flags int) (*os.File, *os.Root, error) {
	path = filepath.Clean(path)
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	f, err := root.OpenFile(filepath.Base(path), flags, 0)
	if err != nil {
		_ = root.Close()
		return nil, nil, err
	}
	return f, root, nil
}

// Grab captures rect using GNOME Shell's native screenshot service. A zero rect
// requests a full-screen capture; a non-empty rect uses ScreenshotArea.
func (b *GnomeShellScreenshotBackend) Grab(ctx context.Context, rect image.Rectangle) (image.Image, error) {
	ctx = contextutil.Default(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("screen/gnome-shell: capture canceled: %w", ctxErr)
	}
	if b == nil || b.conn == nil || b.obj == nil {
		return nil, fmt.Errorf("screen/gnome-shell: backend is not initialized")
	}
	return b.grab(ctx, rect)
}

func (b *GnomeShellScreenshotBackend) grab(ctx context.Context, rect image.Rectangle) (img image.Image, retErr error) {
	if err := validateGnomeCaptureRect(rect); err != nil {
		return nil, err
	}
	tmp, err := newTempScreenshotFile("perfuncted-gnome-*.png")
	if err != nil {
		return nil, fmt.Errorf("screen/gnome-shell: temp file: %w", err)
	}
	path := tmp.Name()
	if closeErr := tmp.Close(); closeErr != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("screen/gnome-shell: close temp file: %w", closeErr)
	}
	defer func() {
		if cleanupErr := removeScreenshotIfOwned(path, path); cleanupErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("screen/gnome-shell: remove transport: %w", cleanupErr))
		}
	}()

	success, used, err := b.captureToPath(ctx, rect, path)
	if err != nil {
		return nil, err
	}

	if !success {
		return nil, fmt.Errorf("screen/gnome-shell: capture failed")
	}
	if used == "" {
		used = path
	}

	// Accept only the transport path we created. The service's returned path
	// must never authorize reading or deleting an unrelated local file.
	if used != path {
		return nil, fmt.Errorf("screen/gnome-shell: compositor returned an unexpected screenshot path")
	}
	return decodeScreenshot(ctx, path)
}

func (b *GnomeShellScreenshotBackend) captureToPath(ctx context.Context, rect image.Rectangle, path string) (bool, string, error) {
	var success bool
	var used string
	method := gnomeShellShotIface + ".Screenshot"
	args := []any{false, false, path}
	if !rect.Empty() {
		method = gnomeShellShotIface + ".ScreenshotArea"
		args = []any{int32(rect.Min.X), int32(rect.Min.Y), int32(rect.Dx()), int32(rect.Dy()), false, path}
	}
	call := b.obj.CallWithContext(ctx, method, 0, args...)
	if call.Err != nil {
		return false, "", fmt.Errorf("screen/gnome-shell: %s: %w", methodName(method), call.Err)
	}
	if err := call.Store(&success, &used); err != nil {
		return false, "", fmt.Errorf("screen/gnome-shell: %s reply: %w", methodName(method), err)
	}
	return success, used, nil
}

func methodName(method string) string {
	if idx := strings.LastIndexByte(method, '.'); idx >= 0 {
		return method[idx+1:]
	}
	return method
}

func decodeScreenshot(ctx context.Context, path string) (img image.Image, retErr error) {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return nil, err
	}
	// A replacement FIFO can block even in open, before it is possible to
	// inspect the descriptor. Open without blocking and accept only a file.
	f, root, err := openScreenshotFile(path, os.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("screen/gnome-shell: open %s: %w", path, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("screen/gnome-shell: close screenshot: %w", closeErr))
		}
		if closeErr := root.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("screen/gnome-shell: close screenshot root: %w", closeErr))
		}
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("screen/gnome-shell: inspect screenshot: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("screen/gnome-shell: screenshot transport must be a regular file")
	}
	img, err = capturepng.Decode(ctx, f)
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, fmt.Errorf("screen/gnome-shell: decode PNG: %w", err)
	}
	return img, nil
}

// Resolution returns the dimensions reported by GNOME Shell.
func (b *GnomeShellScreenshotBackend) Resolution() (int, int, error) {
	img, err := b.Grab(context.Background(), image.Rect(0, 0, 0, 0))
	if err != nil {
		return 0, 0, err
	}
	bounds := img.Bounds()
	return bounds.Dx(), bounds.Dy(), nil
}

// Close releases the GNOME Shell D-Bus connection.
func (b *GnomeShellScreenshotBackend) Close() error {
	if b == nil || b.conn == nil {
		return nil
	}
	return b.conn.Close()
}
