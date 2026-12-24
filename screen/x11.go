//go:build linux
// +build linux

package screen

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
)

var _ Screenshotter = (*X11Backend)(nil)

// ErrBackgroundWindowCaptureUnsupported indicates that X11 cannot provide an
// authoritative, already-composited window pixmap for the requested target.
var ErrBackgroundWindowCaptureUnsupported = errors.New("screen/x11: background window capture unsupported")

// ErrBackgroundWindowUnmapped identifies a target window that is not mapped
// and viewable on the X11 screen.
var ErrBackgroundWindowUnmapped = errors.New("screen/x11: target window is unmapped or unviewable")

// WindowPixmapCapture is a target-only X11 window-buffer capture. Visibility
// is conservative: an overlapping mapped top-level window bounding box is
// reported as occluded; exact shaped/translucent coverage is not inferred.
type WindowPixmapCapture struct {
	Image           image.Image
	ScreenRect      image.Rectangle
	Visibility      WindowPixmapVisibility
	Foreground      bool
	ForegroundKnown bool
}

// WindowPixmapVisibility describes what the X11 window tree can establish
// about the target's screen position at capture time.
type WindowPixmapVisibility string

const (
	// WindowPixmapUnobscured means no mapped root-level sibling overlaps the target bounds.
	WindowPixmapUnobscured WindowPixmapVisibility = "unobscured"
	// WindowPixmapOccluded means at least one mapped root-level sibling overlaps the target bounds.
	WindowPixmapOccluded WindowPixmapVisibility = "occluded"
	// WindowPixmapUnknown means visibility could not be established conservatively.
	WindowPixmapUnknown WindowPixmapVisibility = "unknown"
)

type windowTreeConnection interface {
	QueryTree(xproto.Window) x11.QueryTreeCookie
	GetWindowAttributes(xproto.Window) x11.GetWindowAttributesCookie
}

// CaptureWindowPixmap reads the target's own Composite named pixmap. It never
// redirects a window or falls back to a crop of the visible desktop. A
// compositor must already have redirected the mapped target.
func (b *X11Backend) CaptureWindowPixmap(ctx context.Context, stableID string) (WindowPixmapCapture, error) {
	ctx = contextutil.Default(ctx)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return WindowPixmapCapture{}, fmt.Errorf("screen/x11: background capture canceled: %w", err)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return WindowPixmapCapture{}, err
	}
	defer finish()
	if !b.hasComposite {
		return WindowPixmapCapture{}, ErrBackgroundWindowCaptureUnsupported
	}
	tree, ok := b.conn.(windowTreeConnection)
	if !ok {
		return WindowPixmapCapture{}, ErrBackgroundWindowCaptureUnsupported
	}
	parsedID, err := strconv.ParseUint(stableID, 10, 32)
	if err != nil || parsedID == 0 {
		return WindowPixmapCapture{}, fmt.Errorf("screen/x11: invalid stable X11 window ID %q: %w", stableID, ErrBackgroundWindowCaptureUnsupported)
	}
	windowID := xproto.Window(parsedID)

	geometry, rootRect, err := b.targetPixmapGeometry(tree, windowID)
	if err != nil {
		return WindowPixmapCapture{}, err
	}
	width, height := int(geometry.Width), int(geometry.Height)

	frame, released, err := b.requestTargetPixmap(windowID, geometry)
	if err != nil {
		return WindowPixmapCapture{}, err
	}
	defer func() { _ = released.Check() }()

	// These observations follow GetImage on the wire. The replies also
	// fence release of the temporary pixmap without a separate round trip.
	childTree := tree.QueryTree(windowID)
	rootTree := tree.QueryTree(b.root)
	var active x11.GetPropertyCookie
	if b.activeAtom != xproto.AtomNone {
		active = b.conn.GetProperty(false, b.root, b.activeAtom, xproto.AtomWindow, 0, 1)
	}
	data, err := readTargetPixmap(frame, geometry)
	if err != nil {
		return WindowPixmapCapture{}, err
	}

	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return WindowPixmapCapture{}, fmt.Errorf("screen/x11: background capture canceled: %w", err)
	}
	visibility := b.windowPixmapVisibility(ctx, tree, windowID, rootRect, childTree, rootTree)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return WindowPixmapCapture{}, fmt.Errorf("screen/x11: background capture canceled: %w", err)
	}
	foreground, foregroundKnown := readPixmapForeground(active, windowID)
	img := decodeBGRA(data, width, height, width*4)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return WindowPixmapCapture{}, fmt.Errorf("screen/x11: background capture canceled: %w", err)
	}
	return WindowPixmapCapture{
		Image:           img,
		ScreenRect:      rootRect,
		Visibility:      visibility,
		Foreground:      foreground,
		ForegroundKnown: foregroundKnown,
	}, nil
}

func readPixmapForeground(active x11.GetPropertyCookie, target xproto.Window) (bool, bool) {
	if active == nil {
		return false, false
	}
	reply, err := active.Reply()
	if err != nil || reply == nil || reply.Format != 32 || reply.BytesAfter != 0 || len(reply.Value) != 4 {
		return false, false
	}
	focused := xproto.Window(uint32(reply.Value[0]) | uint32(reply.Value[1])<<8 |
		uint32(reply.Value[2])<<16 | uint32(reply.Value[3])<<24)
	return focused == target, true
}

func (b *X11Backend) windowPixmapVisibility(ctx context.Context, tree windowTreeConnection, target xproto.Window, targetRect image.Rectangle, childTree, rootTree x11.QueryTreeCookie) WindowPixmapVisibility {
	rootBounds := image.Rect(0, 0, int(b.screen.WidthInPixels), int(b.screen.HeightInPixels))
	if !targetRect.In(rootBounds) {
		return WindowPixmapUnknown
	}
	rootChild, ok := b.rootChildForPixmap(ctx, tree, target, childTree)
	if !ok {
		return WindowPixmapUnknown
	}
	if rootChild != target {
		// An ancestor had to be discovered after the initial root request.
		rootTree = tree.QueryTree(b.root)
	}
	stack, err := rootTree.Reply()
	if err != nil || stack == nil {
		return WindowPixmapUnknown
	}
	index := -1
	for i, child := range stack.Children {
		if child == rootChild {
			index = i
			break
		}
	}
	if index < 0 {
		return WindowPixmapUnknown
	}
	return b.siblingPixmapVisibility(ctx, tree, stack.Children[index+1:], targetRect)
}

func unsupportedPixmap(reason string, cause error) error {
	wrapped := fmt.Errorf("screen/x11: %s", reason)
	if cause != nil {
		wrapped = errors.Join(wrapped, cause)
	}
	return errors.Join(ErrBackgroundWindowCaptureUnsupported, wrapped)
}

// GrabFullHash returns a CRC32 checksum of the entire screen.
func (b *X11Backend) GrabFullHash(ctx context.Context) (uint32, error) {
	return b.GrabRegionHash(ctx, image.Rectangle{})
}

// GrabRegionHash returns a fast CRC32 hash for the specified rect. It uses
// XGetImage on the requested rectangle to avoid an intermediate image decode.
func (b *X11Backend) GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	var hash uint32
	pixels, _, err := b.readRootPixels(ctx, rect, func(size int, payload io.Reader) error {
		sum := crc32.NewIEEE()
		n, err := io.Copy(sum, payload)
		if err != nil {
			return err
		}
		if n != int64(size) {
			return io.ErrUnexpectedEOF
		}
		hash = sum.Sum32()
		return nil
	})
	if err != nil {
		return 0, err
	}
	if pixels != nil {
		hash = crc32.ChecksumIEEE(pixels)
	}
	return hash, nil
}

// GrabCanonicalHash hashes the opaque RGBA pixels returned by Grab while
// consuming the X11 image in bounded chunks.
func (b *X11Backend) GrabCanonicalHash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	var hash uint32
	pixels, _, err := b.readRootPixels(ctx, rect, func(size int, payload io.Reader) error {
		buffer := make([]byte, x11ImageChunkSize(size))
		for size > 0 {
			chunk := buffer[:min(size, len(buffer))]
			if _, err := io.ReadFull(payload, chunk); err != nil {
				return err
			}
			capture.ConvertPackedBGRA(chunk, chunk)
			hash = crc32.Update(hash, crc32.IEEETable, chunk)
			size -= len(chunk)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if pixels != nil {
		capture.ConvertPackedBGRA(pixels, pixels)
		hash = crc32.ChecksumIEEE(pixels)
	}
	return hash, nil
}

// X11RootHash owns a private X11 connection for root checksums.
type X11RootHash struct {
	backend *X11Backend
	conn    *x11.XgbConnection
}

// OpenX11RootHash opens a private, checked X11 connection for a root checksum.
func OpenX11RootHash(ctx context.Context, display string) (*X11RootHash, error) {
	b, err := openX11RootCapture(ctx, display)
	if err != nil {
		return nil, err
	}
	return &X11RootHash{backend: b, conn: b.privateCaptureConn}, nil
}

func openX11RootCapture(ctx context.Context, display string) (*X11Backend, error) {
	if display == "" {
		display = os.Getenv("DISPLAY")
	}
	b := &X11Backend{display: display}
	conn, err := x11.OpenInlineRootWithSetup(ctx, display, func(conn *x11.XgbConnection) error {
		if err := b.initRoot(conn); err != nil {
			return err
		}
		b.hasComposite = conn.InitComposite() == nil
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("screen/x11: %w", err)
	}
	b.conn = conn
	b.privateCaptureConn = conn
	return b, nil
}

// Hash captures and hashes the region. Canceling an in-flight request closes
// the private connection to interrupt a blocked server reply.
func (h *X11RootHash) Hash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	ctx = contextutil.Default(ctx)
	stop := context.AfterFunc(ctx, h.conn.Abort)
	defer stop()
	return h.backend.GrabCanonicalHash(ctx, rect)
}

// Close releases the private connection.
func (h *X11RootHash) Close() error {
	return h.backend.Close()
}

func (b *X11Backend) compositeDrawableForRoot() (xproto.Drawable, func()) {
	drawable := xproto.Drawable(b.root)
	if b.hasComposite {
		rawID, err := b.conn.NewID()
		if err == nil {
			pid := xproto.Pixmap(rawID)
			if b.conn.NameWindowPixmap(b.root, pid).Check() == nil {
				return xproto.Drawable(pid), func() { _ = b.conn.FreePixmap(pid) } //nolint:errcheck
			}
		}
	}
	return drawable, func() {}
}

// X11Backend captures pixels from an X11 or XWayland display. On composited
// sessions (KDE/GNOME Wayland via XWayland) the root window is
// not directly readable with XGetImage. This backend automatically uses the
// Composite extension (NameWindowPixmap) when available, falling back to a
// direct root-window GetImage for plain X11 sessions.
//
// On Wayland, only X11/XWayland window content is visible through this path;
// native Wayland surfaces require Wayland capture protocols or portals.
type X11Backend struct {
	conn               x11.Connection
	display            string
	root               xproto.Window
	rootID             string
	screen             *xproto.ScreenInfo
	hasComposite       bool
	activeAtom         xproto.Atom
	privateCaptureConn *x11.XgbConnection

	lifecycleMu sync.Mutex
	closed      bool
	active      int
	activeDone  chan struct{}
	closeOnce   sync.Once
}

// NewX11Backend opens a connection to the X11 display specified by displayName
// (e.g. ":0"). Pass an empty string to use the DISPLAY environment variable.
func NewX11Backend(displayName string) (*X11Backend, error) {
	return newX11BackendContext(context.Background(), displayName)
}

func newX11BackendContext(ctx context.Context, displayName string) (*X11Backend, error) {
	if displayName == "" {
		displayName = os.Getenv("DISPLAY")
	}
	b := &X11Backend{display: displayName}
	conn, err := x11.OpenWithSetup(ctx, displayName, func(conn *x11.XgbConnection) error {
		if err := b.initRoot(conn); err != nil {
			return err
		}
		// These two requests are independent. Queue the atom lookup so its
		// reply can arrive while Composite discovery is in flight.
		const activeWindowAtom = "_NET_ACTIVE_WINDOW"
		activeWindow := conn.InternAtom(true, uint16(len(activeWindowAtom)), activeWindowAtom)
		b.hasComposite = conn.InitComposite() == nil
		if active, atomErr := activeWindow.Reply(); atomErr == nil && active != nil {
			b.activeAtom = active.Atom
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("screen/x11: %w", err)
	}
	b.conn = conn
	return b, nil
}

func (b *X11Backend) initRoot(conn *x11.XgbConnection) error {
	root, ok := conn.DefaultRootGeometry()
	if !ok {
		return errors.New("missing default screen")
	}
	b.screen = &xproto.ScreenInfo{Root: root.Root, WidthInPixels: root.Width, HeightInPixels: root.Height, RootDepth: root.Depth}
	b.root = root.Root
	b.rootID = fmt.Sprintf("root:%#x", root.Root)
	return nil
}

// Grab captures the pixels inside rect.
// On composited displays it snapshots the root via NameWindowPixmap so that
// the actual composited framebuffer is captured rather than the bare root pixmap.
func (b *X11Backend) Grab(ctx context.Context, rect image.Rectangle) (image.Image, error) {
	ctx = contextutil.Default(ctx)
	return b.grabRGBA(ctx, rect, contextutil.ScreenWatchCaptureBuffer(ctx))
}

const (
	x11ConversionChunkBytes = 512 << 10
	x11PipelineMinBytes     = 4 * x11ConversionChunkBytes
)

func (b *X11Backend) grabRGBA(ctx context.Context, rect image.Rectangle, buffer *[]byte) (image.Image, error) {
	// Small captures can use the owned reply directly. An omitted rectangle
	// is resolved to the current root dimensions inside readRootPixels.
	var rgba []byte
	var visit func(int, io.Reader) error
	if buffer != nil || rect == (image.Rectangle{}) || rect.Dx()*rect.Dy() >= x11PipelineMinBytes/4 {
		visit = func(size int, payload io.Reader) error {
			if buffer != nil && cap(*buffer) >= size {
				rgba = (*buffer)[:size]
			} else {
				rgba = make([]byte, size)
			}
			return readX11RGBA(payload, rgba)
		}
	}
	pixels, size, err := b.readRootPixels(ctx, rect, visit)
	if err != nil {
		return nil, err
	}
	if pixels != nil {
		capture.ConvertPackedBGRA(pixels, pixels)
		rgba = pixels
	} else if buffer != nil {
		*buffer = rgba
	}
	return &image.RGBA{Pix: rgba, Stride: size.X * 4, Rect: image.Rectangle{Max: size}}, nil
}

// readX11RGBA converts complete chunks while the next part of the same
// checked XGetImage reply is arriving. Each chunk owns disjoint pixels.
func readX11RGBA(payload io.Reader, pixels []byte) error {
	if len(pixels) < x11PipelineMinBytes || runtime.GOMAXPROCS(0) == 1 {
		if _, err := io.ReadFull(payload, pixels); err != nil {
			return err
		}
		capture.ConvertPackedBGRA(pixels, pixels)
		return nil
	}

	ready := make(chan []byte, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for chunk := range ready {
			capture.ConvertPackedBGRA(chunk, chunk)
		}
	}()
	// A short reply must also stop conversion before the caller can reuse
	// the watch buffer.
	defer func() {
		close(ready)
		<-done
	}()
	for len(pixels) > 0 {
		chunk := pixels[:min(len(pixels), x11ConversionChunkBytes)]
		if _, err := io.ReadFull(payload, chunk); err != nil {
			return err
		}
		ready <- chunk
		pixels = pixels[len(chunk):]
	}
	return nil
}

// readRootPixels returns an owned reply, or visits the checked payload in place
// when the native X11 transport and a consumer are available.
//
//nolint:gocyclo // Root capture validates wire layout and cancellation while preserving streaming and fallback paths.
func (b *X11Backend) readRootPixels(ctx context.Context, rect image.Rectangle, visit func(int, io.Reader) error) ([]byte, image.Point, error) {
	ctx = contextutil.Default(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, image.Point{}, fmt.Errorf("screen/x11: capture canceled: %w", ctxErr)
	}
	if rect != (image.Rectangle{}) && rect.Empty() {
		return nil, image.Point{}, fmt.Errorf("screen/x11: invalid empty capture region %v", rect)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return nil, image.Point{}, err
	}
	defer finish()
	if rect.Empty() {
		rect, err = b.rootRect(ctx)
		if err != nil {
			return nil, image.Point{}, err
		}
	}
	if rectErr := validateX11Rect(rect); rectErr != nil {
		return nil, image.Point{}, rectErr
	}
	drawable, free := b.compositeDrawableForRoot()
	defer free()

	x := int16(rect.Min.X)
	y := int16(rect.Min.Y)
	w := uint16(rect.Dx())
	h := uint16(rect.Dy())
	if conn, ok := b.conn.(*x11.XgbConnection); visit != nil && ok {
		readErr := conn.ReadImagePayload(drawable, x, y, w, h, func(depth byte, size int, payload io.Reader) error {
			if layoutErr := validateX11PixelLayout(depth, size, int(w), int(h)); layoutErr != nil {
				return layoutErr
			}
			return visit(size, payload)
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, image.Point{}, fmt.Errorf("screen/x11: capture canceled: %w", ctxErr)
		}
		if readErr != nil {
			return nil, image.Point{}, fmt.Errorf("screen/x11: XGetImage: %w", readErr)
		}
		return nil, rect.Size(), nil
	}
	planeMask := uint32(0xffffffff)

	reply, err := b.conn.GetImage(xproto.ImageFormatZPixmap,
		drawable, x, y, w, h, planeMask).Reply()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, image.Point{}, fmt.Errorf("screen/x11: capture canceled: %w", ctxErr)
	}
	if err != nil {
		return nil, image.Point{}, fmt.Errorf("screen/x11: XGetImage: %w", err)
	}
	if reply == nil {
		return nil, image.Point{}, fmt.Errorf("screen/x11: XGetImage: missing image reply")
	}
	if err := validateX11PixelBuffer(reply, int(w), int(h)); err != nil {
		return nil, image.Point{}, err
	}

	return reply.Data, rect.Size(), nil
}

// GrabVerified checks the live root geometry on both sides of the capture.
func (b *X11Backend) GrabVerified(ctx context.Context, rect image.Rectangle) (find.VerifiedTemplateCapture, error) {
	ctx = contextutil.Default(ctx)
	var img image.Image
	err := b.verifyRootCapture(ctx, rect, func() (err error) {
		img, err = b.grabRGBA(ctx, rect, nil)
		return err
	}, nil)
	if err != nil {
		return find.VerifiedTemplateCapture{}, err
	}
	return find.VerifiedTemplateCapture{Image: img, DesktopRect: rect, PixelScale: 1}, nil
}

const x11SmallChunkBytes = 32 << 10

// A shorter working set suffices for small images. For larger frames
// amortize socket reads over more pixels.
func x11ImageChunkSize(size int) int {
	if size <= 1<<20 {
		return min(size, x11SmallChunkBytes)
	}
	return 128 << 10
}

// SampleVerifiedPixels reads desktop points in order from one verified root capture.
func (b *X11Backend) SampleVerifiedPixels(ctx context.Context, rect image.Rectangle, points []image.Point) ([]color.RGBA, error) {
	ctx = contextutil.Default(ctx)
	if b != nil && b.privateCaptureConn != nil {
		stop := context.AfterFunc(ctx, b.privateCaptureConn.Abort)
		defer stop()
	}
	// A sparse sample spread across a large area still needs one image
	// reply, but only the sampled offsets need to survive the read.
	minPixels := 1 << 20
	if b != nil && b.privateCaptureConn != nil {
		// The private reader streams small replies too. Use it once the
		// image would take at least twice the space of one sample buffer.
		minPixels = 2 * x11SmallChunkBytes / 4
	}
	if b != nil && len(points) > 0 && len(points) <= 64 && rect.Dx()*rect.Dy() >= minPixels && validateX11Rect(rect) == nil {
		if conn, ok := b.conn.(*x11.XgbConnection); ok {
			return b.sampleWideX11Pixels(ctx, conn, rect, points)
		}
	}
	out := make([]color.RGBA, len(points))
	err := b.withVerifiedRootPixels(ctx, rect, func(pixels []byte, size image.Point) error {
		for i, point := range points {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !point.In(rect) {
				return fmt.Errorf("%w: X11 point %v is outside capture region %v", find.ErrUnverifiedCaptureGeometry, point, rect)
			}
			offset := ((point.Y-rect.Min.Y)*size.X + point.X - rect.Min.X) * 4
			out[i] = color.RGBA{R: pixels[offset+2], G: pixels[offset+1], B: pixels[offset], A: 255}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (b *X11Backend) sampleWideX11Pixels(ctx context.Context, conn *x11.XgbConnection, rect image.Rectangle, points []image.Point) ([]color.RGBA, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type sampleOffset struct{ at, index int }
	var storage [64]sampleOffset
	offsets := storage[:len(points)]
	for i, point := range points {
		if !point.In(rect) {
			return nil, fmt.Errorf("%w: X11 point %v is outside capture region %v", find.ErrUnverifiedCaptureGeometry, point, rect)
		}
		offsets[i] = sampleOffset{((point.Y-rect.Min.Y)*rect.Dx() + point.X - rect.Min.X) * 4, i}
	}
	slices.SortFunc(offsets, func(a, b sampleOffset) int { return a.at - b.at })
	out := make([]color.RGBA, len(points))
	err := b.verifyRootCapture(ctx, rect, func() error {
		drawable, free := b.compositeDrawableForRoot()
		defer free()
		err := conn.ReadImagePayload(drawable, int16(rect.Min.X), int16(rect.Min.Y), uint16(rect.Dx()), uint16(rect.Dy()), func(depth byte, size int, payload io.Reader) error {
			if err := validateX11PixelLayout(depth, size, rect.Dx(), rect.Dy()); err != nil {
				return err
			}
			buffer := make([]byte, x11ImageChunkSize(size))
			at := 0
			var pixel [4]byte
			for _, offset := range offsets {
				if offset.at != at-4 {
					if err := discardX11Pixels(payload, buffer, offset.at-at); err != nil {
						return err
					}
					if _, err := io.ReadFull(payload, pixel[:]); err != nil {
						return err
					}
					at = offset.at + 4
				}
				out[offset.index] = color.RGBA{R: pixel[2], G: pixel[1], B: pixel[0], A: 255}
			}
			return discardX11Pixels(payload, buffer, size-at)
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("screen/x11: capture canceled: %w", ctxErr)
		}
		if err != nil {
			return fmt.Errorf("screen/x11: XGetImage: %w", err)
		}
		return nil
	}, nil)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func discardX11Pixels(payload io.Reader, buffer []byte, count int) error {
	for count > 0 {
		step := min(count, len(buffer))
		if _, err := io.ReadFull(payload, buffer[:step]); err != nil {
			return err
		}
		count -= step
	}
	return nil
}

// FindExactColor returns the first exact RGB match in a verified desktop region.
func (b *X11Backend) FindExactColor(ctx context.Context, rect image.Rectangle, target color.RGBA) (image.Point, bool, error) {
	ctx = contextutil.Default(ctx)
	var point image.Point
	found := false
	err := b.withVerifiedRootPixels(ctx, rect, func(pixels []byte, size image.Point) error {
		want := uint32(target.R)<<16 | uint32(target.G)<<8 | uint32(target.B)
		const bytesPerCheck = 128 * 4
		for start := 0; start < len(pixels); start += bytesPerCheck {
			if err := ctx.Err(); err != nil {
				return err
			}
			chunk := pixels[start:min(start+bytesPerCheck, len(pixels))]
			if off := firstExactBGRAPair(chunk, want); off >= 0 {
				index := (start + off) / 4
				point = rect.Min.Add(image.Pt(index%size.X, index/size.X))
				found = true
				return nil
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return image.Point{}, false, err
	}
	return point, found, nil
}

func firstExactBGRAPair(pixels []byte, want uint32) int {
	const rgbMask uint64 = 0x00ffffff_00ffffff
	const overflow uint64 = 1 << 24
	const overflowBits = overflow<<32 | overflow
	pair := uint64(want)<<32 | uint64(want)
	for i := 0; i+8 <= len(pixels); i += 8 {
		differences := (binary.LittleEndian.Uint64(pixels[i:i+8]) ^ pair) & rgbMask
		// Each nonzero RGB difference overflows into its own alpha byte.
		matches := ^(differences + rgbMask) & overflowBits
		if matches != 0 {
			if matches&overflow != 0 {
				return i
			}
			return i + 4
		}
	}
	if len(pixels)%8 == 4 && binary.LittleEndian.Uint32(pixels[len(pixels)-4:])&0xffffff == want {
		return len(pixels) - 4
	}
	return -1
}

// FindTolerantColor returns the first RGB match within tolerance in a verified region.
func (b *X11Backend) FindTolerantColor(ctx context.Context, rect image.Rectangle, target color.RGBA, tolerance int) (image.Point, bool, error) {
	ctx = contextutil.Default(ctx)
	search, err := newBGRAColorRange(target, tolerance)
	if err != nil {
		return image.Point{}, false, err
	}
	var point image.Point
	found := false
	err = b.withVerifiedRootPixels(ctx, rect, func(pixels []byte, size image.Point) error {
		if offset := search.firstMatch(ctx, pixels); offset >= 0 {
			index := offset / 4
			point = rect.Min.Add(image.Pt(index%size.X, index/size.X))
			found = true
		}
		return ctx.Err()
	})
	if err != nil {
		return image.Point{}, false, err
	}
	return point, found, nil
}

func (b *X11Backend) withVerifiedRootPixels(ctx context.Context, rect image.Rectangle, use func([]byte, image.Point) error) error {
	ctx = contextutil.Default(ctx)
	var pixels []byte
	var size image.Point
	return b.verifyRootCapture(ctx, rect, func() (err error) {
		pixels, size, err = b.readRootPixels(ctx, rect, nil)
		return err
	}, func() error { return use(pixels, size) })
}

func (b *X11Backend) verifyRootCapture(ctx context.Context, rect image.Rectangle, capture, use func() error) error {
	if b == nil || b.screen == nil || rect.Empty() {
		return fmt.Errorf("%w: invalid X11 screen or empty region %v", find.ErrUnverifiedCaptureGeometry, rect)
	}
	finish, err := b.beginOperation()
	if err != nil {
		return err
	}
	defer finish()
	before, err := b.rootRect(ctx)
	if err != nil {
		return err
	}
	if !rect.In(before) {
		return fmt.Errorf("%w: X11 region %v is outside screen bounds", find.ErrUnverifiedCaptureGeometry, rect)
	}
	if captureErr := capture(); captureErr != nil {
		return captureErr
	}
	after, err := b.rootRect(ctx)
	if err != nil {
		return err
	}
	if before != after {
		return fmt.Errorf("%w: X11 root geometry changed from %v to %v", find.ErrUnverifiedCaptureGeometry, before, after)
	}
	if use != nil {
		if err := use(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Resolution returns the screen dimensions from the X11 screen info.
func (b *X11Backend) Resolution() (int, int, error) {
	finish, err := b.beginOperation()
	if err != nil {
		return 0, 0, err
	}
	defer finish()
	rect, err := b.rootRect(context.Background())
	return rect.Dx(), rect.Dy(), err
}

// Close closes the X11 connection.
func (b *X11Backend) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		b.lifecycleMu.Lock()
		b.closed = true
		activeDone := b.activeDone
		conn := b.conn
		b.lifecycleMu.Unlock()

		if conn != nil {
			conn.Close()
		}
		if activeDone != nil {
			<-activeDone
		}
	})
	return nil
}

func (b *X11Backend) beginOperation() (func(), error) {
	if b == nil {
		return nil, fmt.Errorf("screen/x11: backend is nil")
	}
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	if b.closed {
		return nil, fmt.Errorf("screen/x11: backend is closed: %w", net.ErrClosed)
	}
	if b.conn == nil || b.screen == nil {
		return nil, fmt.Errorf("screen/x11: backend is not initialized")
	}
	if b.active == 0 {
		b.activeDone = make(chan struct{})
	}
	b.active++

	return sync.OnceFunc(func() {
		b.lifecycleMu.Lock()
		b.active--
		if b.active == 0 {
			close(b.activeDone)
			b.activeDone = nil
		}
		b.lifecycleMu.Unlock()
	}), nil
}

func validateX11PixelBuffer(reply *xproto.GetImageReply, w, h int) error {
	return validateX11PixelLayout(reply.Depth, len(reply.Data), w, h)
}

func validateX11PixelLayout(depth byte, size int, w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("screen/x11: invalid pixel dimensions %dx%d", w, h)
	}
	// The decoder expects eight bits per color channel. A depth-30
	// screen can still use four bytes per pixel with a different layout.
	if depth != 24 && depth != 32 {
		return capability.Unsupported("screen", "x11", fmt.Sprintf("unsupported color depth %d", depth))
	}
	expected := uint64(w) * uint64(h) * 4
	if expected > uint64(size) {
		return fmt.Errorf("screen/x11: short pixel buffer: got %d bytes, want %d", size, expected)
	}
	if expected < uint64(size) {
		return fmt.Errorf("screen/x11: trailing pixel bytes: got %d bytes, want %d", size, expected)
	}
	return nil
}

func validateX11Rect(rect image.Rectangle) error {
	if rect.Empty() {
		return fmt.Errorf("screen/x11: empty capture rectangle")
	}
	if rect.Min.X < -32768 || rect.Min.X > 32767 || rect.Min.Y < -32768 || rect.Min.Y > 32767 {
		return fmt.Errorf("screen/x11: rectangle origin out of range: %v", rect)
	}
	const maxDimension = int(^uint16(0))
	if rect.Max.X > rect.Min.X+maxDimension || rect.Max.Y > rect.Min.Y+maxDimension {
		return fmt.Errorf("screen/x11: rectangle dimensions exceed X11 limits: %v", rect)
	}
	if !validCaptureDimensions(uint64(rect.Dx()), uint64(rect.Dy())) {
		return fmt.Errorf("screen/x11: capture size %dx%d exceeds pixel budget", rect.Dx(), rect.Dy())
	}
	return nil
}

type pixmapWindowBounds struct {
	attributes  x11.GetWindowAttributesCookie
	geometry    x11.GetGeometryCookie
	translation x11.TranslateCoordinatesCookie
}

func (b *X11Backend) requestPixmapBounds(tree windowTreeConnection, windows []xproto.Window, replies []pixmapWindowBounds) {
	if conn, ok := b.conn.(*x11.XgbConnection); ok {
		var cookies [xproto.WindowBoundsBatchLimit]xproto.WindowBoundsCookies
		conn.ReadWindowBounds(b.root, windows, cookies[:len(windows)])
		for i, cookie := range cookies[:len(windows)] {
			replies[i] = pixmapWindowBounds{cookie.Attributes, cookie.Geometry, cookie.Translation}
		}
		return
	}
	for i, id := range windows {
		replies[i] = pixmapWindowBounds{
			attributes:  tree.GetWindowAttributes(id),
			geometry:    b.conn.GetGeometry(xproto.Drawable(id)),
			translation: b.conn.TranslateCoordinates(id, b.root, 0, 0),
		}
	}
}

func (b *X11Backend) targetPixmapGeometry(tree windowTreeConnection, windowID xproto.Window) (*xproto.GetGeometryReply, image.Rectangle, error) {
	var reply [1]pixmapWindowBounds
	b.requestPixmapBounds(tree, []xproto.Window{windowID}, reply[:])
	attrs, err := reply[0].attributes.Reply()
	if err != nil || attrs == nil || attrs.MapState != xproto.MapStateViewable {
		return nil, image.Rectangle{}, errors.Join(ErrBackgroundWindowCaptureUnsupported, ErrBackgroundWindowUnmapped, unsupportedPixmap("target window is not mapped and viewable", err))
	}
	geometry, err := reply[0].geometry.Reply()
	if err != nil || geometry == nil || geometry.Width == 0 || geometry.Height == 0 || geometry.Depth != b.screen.RootDepth {
		return nil, image.Rectangle{}, unsupportedPixmap("target window geometry is unavailable or incompatible", err)
	}
	translated, err := reply[0].translation.Reply()
	if err != nil || translated == nil || !translated.SameScreen {
		return nil, image.Rectangle{}, unsupportedPixmap("target window root coordinates are unavailable", err)
	}
	width, height := int(geometry.Width), int(geometry.Height)
	rootRect := image.Rect(int(translated.DstX), int(translated.DstY), int(translated.DstX)+width, int(translated.DstY)+height)
	if rootRect.Empty() || rootRect.Dx() > 65535 || rootRect.Dy() > 65535 {
		return nil, image.Rectangle{}, ErrBackgroundWindowCaptureUnsupported
	}
	return geometry, rootRect, nil
}

func (b *X11Backend) requestTargetPixmap(windowID xproto.Window, geometry *xproto.GetGeometryReply) (x11.GetImageCookie, x11.FreePixmapCookie, error) {
	if !validCaptureDimensions(uint64(geometry.Width), uint64(geometry.Height)) {
		return nil, nil, fmt.Errorf("screen/x11: background capture size %dx%d exceeds pixel budget: %w", geometry.Width, geometry.Height, ErrBackgroundWindowCaptureUnsupported)
	}
	pixmapID, err := b.conn.NewID()
	if err != nil {
		return nil, nil, fmt.Errorf("screen/x11: allocate target pixmap: %w", err)
	}
	pixmap := xproto.Pixmap(pixmapID)
	named := b.conn.NameWindowPixmap(windowID, pixmap)
	// The X server handles the requests in order. The geometry reply also
	// fences naming the pixmap, while its checked request can report an error.
	pixmapGeometry, err := b.conn.GetGeometry(xproto.Drawable(pixmap)).Reply()
	if nameErr := named.Check(); nameErr != nil {
		return nil, nil, unsupportedPixmap("target has no already-redirected Composite pixmap", nameErr)
	}
	if err != nil || pixmapGeometry == nil || pixmapGeometry.Width != geometry.Width || pixmapGeometry.Height != geometry.Height || pixmapGeometry.Depth != geometry.Depth {
		_ = b.conn.FreePixmap(pixmap).Check()
		return nil, nil, unsupportedPixmap("target pixmap geometry changed or is incompatible", err)
	}
	frame := b.conn.GetImage(xproto.ImageFormatZPixmap, xproto.Drawable(pixmap), 0, 0, geometry.Width, geometry.Height, 0xffffffff)
	return frame, b.conn.FreePixmap(pixmap), nil
}

func readTargetPixmap(frame x11.GetImageCookie, geometry *xproto.GetGeometryReply) ([]byte, error) {
	reply, err := frame.Reply()
	if err != nil || reply == nil || reply.Depth != geometry.Depth {
		if err == nil {
			err = fmt.Errorf("unexpected image depth")
		}
		return nil, fmt.Errorf("screen/x11: read target pixmap: %w", err)
	}
	if err := validateX11PixelBuffer(reply, int(geometry.Width), int(geometry.Height)); err != nil {
		return nil, err
	}
	return reply.Data, nil
}

func (b *X11Backend) rootChildForPixmap(ctx context.Context, tree windowTreeConnection, target xproto.Window, query x11.QueryTreeCookie) (xproto.Window, bool) {
	rootChild := target
	for depth := 0; depth < 64; depth++ {
		if ctx.Err() != nil {
			return 0, false
		}
		reply, err := query.Reply()
		if err != nil || reply == nil || reply.Parent == xproto.WindowNone {
			return 0, false
		}
		if reply.Parent == b.root {
			return rootChild, true
		}
		rootChild = reply.Parent
		query = tree.QueryTree(rootChild)
	}
	return 0, false
}

//nolint:gocyclo // Visibility depends on ordered sibling geometry, stacking and cancellation observations.
func (b *X11Backend) siblingPixmapVisibility(ctx context.Context, tree windowTreeConnection, siblings []xproto.Window, targetRect image.Rectangle) WindowPixmapVisibility {
	const batchSize = xproto.WindowBoundsBatchLimit
	for len(siblings) > 0 {
		if ctx.Err() != nil {
			return WindowPixmapUnknown
		}
		count := min(batchSize, len(siblings))
		var replies [batchSize]pixmapWindowBounds
		b.requestPixmapBounds(tree, siblings[:count], replies[:count])
		for _, reply := range replies[:count] {
			if ctx.Err() != nil {
				return WindowPixmapUnknown
			}
			attrs, err := reply.attributes.Reply()
			if err != nil || attrs == nil {
				return WindowPixmapUnknown
			}
			if attrs.MapState != xproto.MapStateViewable {
				continue
			}
			size, err := reply.geometry.Reply()
			if err != nil || size == nil || size.Width == 0 || size.Height == 0 {
				return WindowPixmapUnknown
			}
			translated, err := reply.translation.Reply()
			if err != nil || translated == nil || !translated.SameScreen {
				return WindowPixmapUnknown
			}
			x, y := int(translated.DstX), int(translated.DstY)
			if image.Rect(x, y, x+int(size.Width), y+int(size.Height)).Overlaps(targetRect) {
				return WindowPixmapOccluded
			}
		}
		siblings = siblings[count:]
	}
	return WindowPixmapUnobscured
}

// CaptureDesktop captures the current X11 root geometry, not the dimensions
// cached at connection setup. A resize during capture invalidates the sample.
func (b *X11Backend) CaptureDesktop(ctx context.Context) (Capture, error) {
	return b.CaptureRegion(ctx, image.Rectangle{})
}

// CaptureRegion captures from the root drawable and rejects an incomplete
// region or a root resize observed during capture.
func (b *X11Backend) CaptureRegion(ctx context.Context, requested image.Rectangle) (Capture, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return Capture{}, err
	}
	finish, err := b.beginOperation()
	if err != nil {
		return Capture{}, err
	}
	defer finish()
	rect, err := b.rootRect(ctx)
	if err != nil {
		return Capture{}, err
	}
	if requested == (image.Rectangle{}) {
		requested = rect
	}
	if requested.Empty() || !requested.In(rect) {
		return Capture{}, fmt.Errorf("screen/x11: capture region lies outside the root drawable: %w", find.ErrUnverifiedCaptureGeometry)
	}
	img, err := b.Grab(ctx, requested)
	if err != nil {
		return Capture{}, err
	}
	after, err := b.rootRect(ctx)
	if err != nil {
		return Capture{}, err
	}
	if after != rect || img.Bounds().Size() != requested.Size() {
		return Capture{}, fmt.Errorf("screen/x11: root geometry changed during capture: %w", find.ErrUnverifiedCaptureGeometry)
	}
	bounds := img.Bounds()
	return captureWithProvenance(img, CaptureProvenance{
		DesktopRect: requested, CoordinateSpace: "x11-root-pixels", SessionID: b.display,
		OutputID: b.rootID, FrameID: captureFrameSequence.Add(1),
		SourceDesktop: requested, SourceFrame: bounds, SourcePixels: bounds, SourceScaleX: 1, SourceScaleY: 1,
	})
}

// rootRect is called within an admitted X11 operation.
func (b *X11Backend) rootRect(ctx context.Context) (image.Rectangle, error) {
	if err := ctx.Err(); err != nil {
		return image.Rectangle{}, err
	}
	reply, err := b.conn.GetGeometry(xproto.Drawable(b.root)).Reply()
	if err != nil {
		return image.Rectangle{}, err
	}
	if err := ctx.Err(); err != nil {
		return image.Rectangle{}, err
	}
	if reply == nil || reply.Width == 0 || reply.Height == 0 {
		return image.Rectangle{}, fmt.Errorf("screen/x11: empty capture rectangle from root geometry: %w", find.ErrUnverifiedCaptureGeometry)
	}
	return image.Rect(0, 0, int(reply.Width), int(reply.Height)), nil
}
