// KWin.ScreenShot2 backend for KDE Plasma Wayland.
//
// org.kde.KWin.ScreenShot2.CaptureArea writes raw pixel data to a Unix pipe
// passed as an fd argument. No portal, no user-consent dialog — this is a
// trusted compositor API on KDE and the lowest available layer for screen
// capture (below KWin there is only DRM, which KWin owns).
//go:build linux
// +build linux

package screen

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
)

var _ Screenshotter = (*KWinShotBackend)(nil)

const (
	kwinShotDest  = "org.kde.KWin"
	kwinShotPath  = "/org/kde/KWin/ScreenShot2"
	kwinShotIface = "org.kde.KWin.ScreenShot2"

	// kwinPipeDrainTimeout bounds direct captures that provide no deadline.
	kwinPipeDrainTimeout = 30 * time.Second
)

type kwinShotTransport interface {
	CaptureArea(context.Context, image.Rectangle) (image.Image, error)
	CaptureActiveScreen(context.Context) (image.Image, error)
}

// KWinShotBackend captures the screen via org.kde.KWin.ScreenShot2.
type KWinShotBackend struct {
	transport kwinShotTransport
}

// CanonicalHashing reports that KWin hashes are computed from Grab pixels.
func (b *KWinShotBackend) CanonicalHashing() bool { return true }

type kwinDBusTransport struct {
	conn *dbus.Conn
	kwin dbus.BusObject
}

// NewKWinShotBackendForBus opens a KWin screenshot backend on the session bus
// at addr and verifies that the caller is authorized to capture the screen.
func NewKWinShotBackendForBus(addr string) (*KWinShotBackend, error) {
	return NewKWinShotBackendForBusContext(context.Background(), addr)
}

// NewKWinShotBackendForBusContext verifies KWin screenshot authorization on
// the session bus while honoring ctx during connection and probe capture.
func NewKWinShotBackendForBusContext(ctx context.Context, addr string) (*KWinShotBackend, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if addr == "" {
		return nil, fmt.Errorf("screen/kwin: D-Bus session unset")
	}
	conn, err := dbusutil.SessionBusAddressContext(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("screen/kwin: D-Bus session: %w", err)
	}
	hasService, err := dbusutil.HasServiceContext(ctx, conn, kwinShotDest)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("screen/kwin: inspect session bus: %w", err), conn.Close())
	}
	if !hasService {
		return nil, errors.Join(
			fmt.Errorf("screen/kwin: %s not on session bus", kwinShotDest),
			conn.Close(),
		)
	}
	obj := conn.Object(kwinShotDest, kwinShotPath)
	b := &KWinShotBackend{transport: &kwinDBusTransport{conn: conn, kwin: obj}}
	// Probe grab: verify the process has screenshot authorization.
	// KDE Plasma checks the calling executable against the installed
	// desktop application declaration; the compositor decides authorization.
	if _, err := b.Grab(ctx, image.Rectangle{}); err != nil {
		return nil, errors.Join(
			fmt.Errorf("screen/kwin: authorization check failed: %w", err),
			conn.Close(),
		)
	}
	return b, nil
}

// Grab captures a physical-pixel region. An empty rect requests the full
// workspace capture path. KWin writes pixel data to a Unix pipe; the D-Bus reply
// carries format metadata in an a{sv}. We close our write-end copy after the
// synchronous call returns (KWin has already written + closed its dup'd copy
// by then), then drain the read end.
func (b *KWinShotBackend) Grab(ctx context.Context, rect image.Rectangle) (image.Image, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rect != (image.Rectangle{}) && rect.Empty() {
		return nil, fmt.Errorf("screen/kwin: invalid empty capture region %v", rect)
	}
	if b == nil || b.transport == nil {
		return nil, fmt.Errorf("screen/kwin: backend not initialised")
	}
	var img image.Image
	var err error
	if rect.Empty() {
		img, err = b.transport.CaptureActiveScreen(ctx)
	} else {
		img, err = b.transport.CaptureArea(ctx, rect)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return requireCapturedImage("screen/kwin", img)
}

// GrabFullHash returns a pixel hash of the native workspace.
func (b *KWinShotBackend) GrabFullHash(ctx context.Context) (uint32, error) {
	return b.GrabRegionHash(ctx, image.Rectangle{})
}

// GrabRegionHash computes the canonical CRC32 fingerprint of captured pixels.
func (b *KWinShotBackend) GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	if rect != (image.Rectangle{}) && rect.Empty() {
		return 0, fmt.Errorf("screen/kwin: invalid empty capture region %v", rect)
	}
	img, err := b.Grab(ctx, rect)
	if err != nil {
		return 0, err
	}
	return find.PixelHash(img, nil), nil
}

func (t *kwinDBusTransport) CaptureArea(ctx context.Context, rect image.Rectangle) (image.Image, error) {
	if rect.Empty() {
		return nil, fmt.Errorf("screen/kwin: empty rectangle")
	}
	if err := validateKWinRect(rect); err != nil {
		return nil, err
	}
	// Preserve native workspace capture, but carry the ROI to the decoder so
	// raw frames do not need a full decoded image just to return a small crop.
	return t.capturePixels(ctx, kwinShotIface+".CaptureWorkspace", image.Rectangle{}, rect)
}

func validateKWinRect(rect image.Rectangle) error {
	if rect.Min.X < -1<<31 || rect.Min.X > 1<<31-1 {
		return fmt.Errorf("screen/kwin: rectangle x origin %d does not fit int32", rect.Min.X)
	}
	if rect.Min.Y < -1<<31 || rect.Min.Y > 1<<31-1 {
		return fmt.Errorf("screen/kwin: rectangle y origin %d does not fit int32", rect.Min.Y)
	}
	if rect.Max.X <= rect.Min.X || int64(rect.Max.X) > int64(rect.Min.X)+int64(^uint32(0)) {
		return fmt.Errorf("screen/kwin: rectangle width does not fit uint32")
	}
	if rect.Max.Y <= rect.Min.Y || int64(rect.Max.Y) > int64(rect.Min.Y)+int64(^uint32(0)) {
		return fmt.Errorf("screen/kwin: rectangle height does not fit uint32")
	}
	return nil
}

func (t *kwinDBusTransport) CaptureActiveScreen(ctx context.Context) (image.Image, error) {
	return t.capture(ctx, kwinShotIface+".CaptureWorkspace", image.Rectangle{})
}

func (t *kwinDBusTransport) capture(ctx context.Context, method string, rect image.Rectangle, args ...any) (image.Image, error) {
	return t.capturePixels(ctx, method, rect, image.Rectangle{}, args...)
}

func (t *kwinDBusTransport) capturePixels(ctx context.Context, method string, rect, region image.Rectangle, args ...any) (image.Image, error) {
	ctx, cancel := context.WithTimeout(contextutil.Default(ctx), kwinPipeDrainTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("screen/kwin: capture canceled: %w", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("screen/kwin: pipe: %w", err)
	}
	defer r.Close()

	callArgs := append(append(make([]any, 0, len(args)+2), args...), map[string]dbus.Variant{"native-resolution": dbus.MakeVariant(true)}, dbus.UnixFD(w.Fd()))
	var results map[string]dbus.Variant
	call := t.kwin.CallWithContext(ctx, method, 0, callArgs...)
	// Close our copy now; KWin received its own via SCM_RIGHTS and has already
	// written + closed its copy by the time Call() returns (it's synchronous).
	closeErr := w.Close()

	if call.Err != nil {
		return nil, errors.Join(fmt.Errorf("screen/kwin: %s: %w", method, call.Err), closeErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("screen/kwin: close capture pipe: %w", closeErr)
	}
	if storeErr := call.Store(&results); storeErr != nil {
		return nil, fmt.Errorf("screen/kwin: store results: %w", storeErr)
	}

	return decodeKWinPipeImage(ctx, r, rect, results, region)
}

func kwinPipeDrainContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return contextutil.WithTimeoutFallback(ctx, kwinPipeDrainTimeout)
}

func drainKWinPipe(ctx context.Context, r *os.File) ([]byte, error) {
	drainCtx, release, err := prepareKWinPipeRead(ctx, r)
	if err != nil {
		return nil, err
	}
	defer release()

	data, err := io.ReadAll(r)
	if err != nil {
		if drainErr := drainCtx.Err(); drainErr != nil {
			return nil, drainErr
		}
	}
	return data, err
}

func prepareKWinPipeRead(ctx context.Context, r *os.File) (context.Context, func(), error) {
	drainCtx, cancel := kwinPipeDrainContext(ctx)
	deadline, _ := drainCtx.Deadline()
	if err := r.SetReadDeadline(deadline); err != nil {
		cancel()
		return nil, nil, fmt.Errorf("pipe deadline: %w", err)
	}

	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(drainCtx, func() {
		_ = r.SetReadDeadline(time.Now())
		close(cancelDone)
	})
	release := func() {
		if !stopCancel() {
			<-cancelDone
		}
		cancel()
	}
	return drainCtx, release, nil
}

func decodeKWinPipeImage(ctx context.Context, r *os.File, rect image.Rectangle, results map[string]dbus.Variant, region image.Rectangle) (image.Image, error) {
	readCtx, release, err := prepareKWinPipeRead(ctx, r)
	if err != nil {
		return nil, err
	}
	defer release()
	img, err := decodeKWinPixelsStream(readCtx, r, rect, results, region)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("screen/kwin: read pipe: %w", err)
	}
	return img, err
}

func decodeKWinPixelsStream(ctx context.Context, source io.Reader, rect image.Rectangle, results map[string]dbus.Variant, region image.Rectangle) (image.Image, error) {
	reader := bufio.NewReader(source)
	isPNG, err := isKWinPNG(ctx, reader)
	if err != nil {
		return nil, err
	}
	if isPNG {
		img, err := decodeKWinPNGCrop(ctx, reader, region)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return img, err
	}
	return decodeKWinRawPixelsStream(ctx, reader, rect, results, region)
}

func isKWinPNG(ctx context.Context, reader *bufio.Reader) (bool, error) {
	header, err := reader.Peek(len(capturePNGSignature))
	if err == nil {
		return string(header) == capturePNGSignature, nil
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil
	}
	return false, kwinPipeReadError(ctx, err)
}

type kwinRawPixelLayout struct {
	width    int
	height   int
	stride   int
	required uint64
	isRGBA   bool
}

func parseKWinRawPixelLayout(rect image.Rectangle, results map[string]dbus.Variant) (kwinRawPixelLayout, error) {
	w, h := kwinImageSize(rect, results)
	stride := w * 4
	if sv, ok := results["stride"]; ok {
		if s, ok := sv.Value().(uint32); ok && s > 0 {
			stride = int(s)
		}
	}
	if w <= 0 || h <= 0 {
		return kwinRawPixelLayout{}, fmt.Errorf("screen/kwin: invalid pixel dimensions %dx%d", w, h)
	}
	rowBytes := uint64(w) * 4
	if stride <= 0 || uint64(stride) < rowBytes {
		return kwinRawPixelLayout{}, fmt.Errorf("screen/kwin: invalid pixel stride %d for width %d", stride, w)
	}
	if uint64(h) > ^uint64(0)/uint64(stride) {
		return kwinRawPixelLayout{}, fmt.Errorf("screen/kwin: pixel buffer size overflows for %dx%d (stride=%d)", w, h, stride)
	}
	required := uint64(h) * uint64(stride)
	if required > uint64(^uint(0)>>1) {
		return kwinRawPixelLayout{}, fmt.Errorf("screen/kwin: pixel buffer size overflows for %dx%d (stride=%d)", w, h, stride)
	}
	isRGBA := false
	if fv, ok := results["format"]; ok {
		if f, ok := fv.Value().(uint32); ok && f == 17 {
			isRGBA = true
		}
	}
	return kwinRawPixelLayout{width: w, height: h, stride: stride, required: required, isRGBA: isRGBA}, nil
}

func decodeKWinRawPixelsStream(ctx context.Context, reader io.Reader, rect image.Rectangle, results map[string]dbus.Variant, region image.Rectangle) (image.Image, error) {
	layout, err := parseKWinRawPixelLayout(rect, results)
	if err != nil {
		return nil, err
	}
	full := image.Rect(0, 0, layout.width, layout.height)
	decoded := full
	if !region.Empty() && region.In(full) {
		decoded = region
	}
	img := image.NewNRGBA(decoded)
	var consumed uint64
	if layout.isRGBA && decoded == full && layout.stride == img.Stride {
		if err := readKWinPixelsExact(ctx, reader, img.Pix, &consumed, layout.required, layout.stride); err != nil {
			return nil, err
		}
	} else if err := readKWinPixelRows(ctx, reader, img, decoded, layout, &consumed); err != nil {
		return nil, err
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		return nil, kwinPipeReadError(ctx, err)
	}
	return cropKWinPixels(img, region)
}

func readKWinPixelRows(ctx context.Context, reader io.Reader, img *image.NRGBA, decoded image.Rectangle, layout kwinRawPixelLayout, consumed *uint64) error {
	rowBytes := decoded.Dx() * 4
	var row []byte
	if !layout.isRGBA {
		row = make([]byte, rowBytes)
	}
	leftBytes := uint64(decoded.Min.X) * 4
	tailBytes := uint64(layout.stride) - uint64(decoded.Max.X)*4
	var discardBuffer []byte
	if decoded.Min.Y > 0 || decoded.Max.Y < layout.height || leftBytes > 0 || tailBytes > 0 {
		discardBuffer = make([]byte, min(layout.stride, 32<<10))
	}
	if err := discardKWinPixelsExact(ctx, reader, uint64(decoded.Min.Y)*uint64(layout.stride), discardBuffer, consumed, layout.required, layout.stride); err != nil {
		return err
	}
	for y := decoded.Min.Y; y < decoded.Max.Y; y++ {
		if err := discardKWinPixelsExact(ctx, reader, leftBytes, discardBuffer, consumed, layout.required, layout.stride); err != nil {
			return err
		}
		if err := readKWinPixelRow(ctx, reader, img, decoded, y, layout, row, consumed); err != nil {
			return err
		}
		if err := discardKWinPixelsExact(ctx, reader, tailBytes, discardBuffer, consumed, layout.required, layout.stride); err != nil {
			return err
		}
	}
	return discardKWinPixelsExact(ctx, reader, uint64(layout.height-decoded.Max.Y)*uint64(layout.stride), discardBuffer, consumed, layout.required, layout.stride)
}

func readKWinPixelRow(ctx context.Context, reader io.Reader, img *image.NRGBA, decoded image.Rectangle, y int, layout kwinRawPixelLayout, row []byte, consumed *uint64) error {
	dstStart := img.PixOffset(decoded.Min.X, y)
	dst := img.Pix[dstStart : dstStart+decoded.Dx()*4]
	if layout.isRGBA {
		return readKWinPixelsExact(ctx, reader, dst, consumed, layout.required, layout.stride)
	}
	if err := readKWinPixelsExact(ctx, reader, row, consumed, layout.required, layout.stride); err != nil {
		return err
	}
	for x := 0; x < len(row); x += 4 {
		dst[x], dst[x+1], dst[x+2], dst[x+3] = row[x+2], row[x+1], row[x], row[x+3]
	}
	return nil
}

func readKWinPixelsExact(ctx context.Context, reader io.Reader, dst []byte, consumed *uint64, required uint64, stride int) error {
	n, err := io.ReadFull(reader, dst)
	*consumed += uint64(n)
	if err != nil {
		return kwinPixelReadError(ctx, err, *consumed, required, stride)
	}
	return nil
}

func discardKWinPixelsExact(ctx context.Context, reader io.Reader, count uint64, buffer []byte, consumed *uint64, required uint64, stride int) error {
	for count > 0 {
		n := min(uint64(len(buffer)), count)
		if err := readKWinPixelsExact(ctx, reader, buffer[:int(n)], consumed, required, stride); err != nil {
			return err
		}
		count -= n
	}
	return nil
}

func kwinPixelReadError(ctx context.Context, err error, consumed, required uint64, stride int) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("screen/kwin: short pixel buffer: got %d bytes, want %d (stride=%d)", consumed, required, stride)
	}
	return kwinPipeReadError(ctx, err)
}

func kwinPipeReadError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return fmt.Errorf("screen/kwin: read pipe: %w", err)
}

// decodeKWinPixels decodes raw pixel data from the KWin ScreenShot2 pipe.
// A PNG signature selects PNG decoding; other data uses the native raw format.
//
// QImage format constants used for raw path:
//
//	17 = Format_RGBA8888  → bytes: R, G, B, A
//	 4 = Format_ARGB32    → bytes on LE: B, G, R, A  (default GPU framebuffer)
func decodeKWinPixels(data []byte, rect image.Rectangle, results map[string]dbus.Variant) (image.Image, error) {
	return decodeKWinPixelsRegion(data, rect, results, image.Rectangle{})
}

// A nonempty region is decoded directly only when fully inside a valid raw
// frame. PNG and partially clipped crops retain their existing crop semantics.
func decodeKWinPixelsRegion(data []byte, rect image.Rectangle, results map[string]dbus.Variant, region image.Rectangle) (image.Image, error) { //nolint:gocyclo // raw pixel decoding has format-specific validation branches
	if bytes.HasPrefix(data, []byte(capturePNGSignature)) {
		return decodeKWinPNGCrop(context.Background(), bytes.NewReader(data), region)
	}

	w, h := kwinImageSize(rect, results)
	stride := w * 4
	if sv, ok := results["stride"]; ok {
		if s, ok := sv.Value().(uint32); ok && s > 0 {
			stride = int(s)
		}
	}

	// QImage::Format_RGBA8888 = 17 stores R,G,B,A in byte order.
	// All other common formats (Format_ARGB32 = 4) store B,G,R,A on LE.
	isRGBA := false
	if fv, ok := results["format"]; ok {
		if f, ok := fv.Value().(uint32); ok && f == 17 {
			isRGBA = true
		}
	}

	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("screen/kwin: invalid pixel dimensions %dx%d", w, h)
	}
	rowBytes := uint64(w) * 4
	if stride <= 0 || uint64(stride) < rowBytes {
		return nil, fmt.Errorf("screen/kwin: invalid pixel stride %d for width %d", stride, w)
	}
	required := uint64(h) * uint64(stride)
	if required > uint64(len(data)) {
		return nil, fmt.Errorf("screen/kwin: short pixel buffer: got %d bytes, want %d (stride=%d)", len(data), required, stride)
	}

	// Validate the complete compositor buffer above, even if the requested
	// ROI's bytes happen to be present in an otherwise truncated frame.
	full := image.Rect(0, 0, w, h)
	decoded := full
	if !region.Empty() && region.In(full) {
		decoded = region
	}
	img := image.NewNRGBA(decoded)
	if isRGBA && decoded == full && stride == img.Stride {
		copy(img.Pix, data[:h*stride])
		return cropKWinPixels(img, region)
	}
	for y := decoded.Min.Y; y < decoded.Max.Y; y++ {
		start := y*stride + decoded.Min.X*4
		srcRow := data[start : start+decoded.Dx()*4]
		dstStart := img.PixOffset(decoded.Min.X, y)
		dstRow := img.Pix[dstStart : dstStart+decoded.Dx()*4]
		if isRGBA {
			copy(dstRow, srcRow)
		} else {
			for x := 0; x < len(srcRow); x += 4 {
				dstRow[x] = srcRow[x+2]   // R ← B
				dstRow[x+1] = srcRow[x+1] // G ← G
				dstRow[x+2] = srcRow[x]   // B ← R
				dstRow[x+3] = srcRow[x+3] // A ← A
			}
		}
	}
	return cropKWinPixels(img, region)
}

func decodeKWinPNGCrop(ctx context.Context, source io.Reader, region image.Rectangle) (image.Image, error) {
	img, err := decodeCapturePNG(ctx, source)
	if err != nil {
		return nil, fmt.Errorf("screen/kwin: decode PNG: %w", err)
	}
	return cropKWinPixels(img, region)
}

func cropKWinPixels(img image.Image, region image.Rectangle) (image.Image, error) {
	if region.Empty() {
		return img, nil
	}
	if region.Intersect(img.Bounds()).Empty() {
		return nil, fmt.Errorf("screen/kwin: region outside captured workspace")
	}
	if region == img.Bounds() {
		return requireCapturedImage("screen/kwin", img)
	}
	return requireCapturedImage("screen/kwin", cropImage(img, region))
}

func kwinImageSize(rect image.Rectangle, results map[string]dbus.Variant) (w, h int) {
	w, h = rect.Dx(), rect.Dy()
	if results == nil {
		return w, h
	}
	if sv, ok := results["width"]; ok {
		if s, ok := sv.Value().(uint32); ok && s > 0 {
			w = int(s)
		}
	}
	if sv, ok := results["height"]; ok {
		if s, ok := sv.Value().(uint32); ok && s > 0 {
			h = int(s)
		}
	}
	return w, h
}

// Resolution returns the native workspace dimensions.
func (b *KWinShotBackend) Resolution() (int, int, error) {
	img, err := b.Grab(context.Background(), image.Rectangle{})
	if err != nil {
		return 0, 0, err
	}
	bounds := img.Bounds()
	return bounds.Dx(), bounds.Dy(), nil
}

// Close closes the D-Bus connection held by the backend.
func (b *KWinShotBackend) Close() error {
	if b == nil || b.transport == nil {
		return nil
	}
	if t, ok := b.transport.(*kwinDBusTransport); ok && t.conn != nil {
		return t.conn.Close()
	}
	return nil
}
