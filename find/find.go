// Package find provides pixel-pattern scanning and waiting utilities.
// It depends only on the screen.Screenshotter interface and does not import
// any concrete backend. The hash function is pluggable (default: CRC32 IEEE).
package find

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	"reflect"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/util"
	pollpkg "github.com/nskaggs/perfuncted/v2/poll"
)

// ErrNotFound is returned when a pixel pattern or color could not be located.
var ErrNotFound = errors.New("not found")

// ErrInvalidFrame reports pixel metadata that does not describe the buffer it came
// with, so no region of it can be read.
var ErrInvalidFrame = errors.New("frame metadata does not describe the pixel buffer")

// ErrEmptyRegion reports a rectangle that covers no pixels, so there is nothing to
// observe. It is distinct from ErrNotFound: the region was well formed, it simply
// has no area.
var ErrEmptyRegion = errors.New("region covers no pixels")

const (
	locateAnchorFallbackCandidates = 8
	locateAnchorWindowBytes        = 16
)

// Screenshotter is the subset of screen.Screenshotter needed by this package.
type Screenshotter interface {
	Grab(ctx context.Context, rect image.Rectangle) (image.Image, error)
}

// CanonicalHashScreenshotter may be implemented by a backend whose specialized
// hash methods return exactly the same value as PixelHash on the corresponding
// Grab image. The marker is required because a backend-local checksum is not
// interchangeable with the public pixel hash merely because both are 32-bit.
type CanonicalHashScreenshotter interface {
	GrabFullHash(ctx context.Context) (uint32, error)
	GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error)
	CanonicalHashing() bool
}

// Hasher returns a fresh hash.Hash32 for each call. Swap out for stronger
// hashing if CRC32 collisions become a practical concern.
type Hasher func() hash.Hash32

// DefaultHasher uses CRC32 IEEE.
var DefaultHasher Hasher = crc32.NewIEEE

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// Search rows can be very wide, so check within each row as well as at
// its boundary. Pure image helpers use a background context.
func pixelScanCanceled(ctx context.Context, offset int) bool {
	return offset&127 == 0 && ctx.Err() != nil
}

func checkAvailable(sc Screenshotter) error {
	if util.IsNil(sc) {
		return fmt.Errorf("find: screen backend %w", util.ErrNotAvailable)
	}
	return nil
}

func checkImage(img image.Image, operation string) error {
	if util.IsNil(img) {
		return fmt.Errorf("find: %s returned nil image", operation)
	}
	return nil
}

// PixelHash computes a 32-bit hash of all RGBA pixels in img.
// For *image.RGBA images it uses a fast path that reads pixel bytes directly
// from the underlying Pix slice, avoiding per-pixel interface calls and
// colour-model conversions. Non-RGBA images are converted once to RGBA and
// then hashed using the same fast loop.
func PixelHash(img image.Image, newHash Hasher) uint32 {
	if checkImage(img, "hash") != nil {
		return 0
	}
	return pixelHashImage(img, img.Bounds(), newHash)
}

// PixelHashBGRA hashes raw BGRA frame pixels in the same canonical opaque RGBA
// representation as PixelHash. An empty rect hashes the full frame; otherwise
// rect is clipped to the frame bounds before hashing. Invalid or incomplete
// frame data returns the zero hash.
func PixelHashBGRA(data []byte, width, height, stride int, rect image.Rectangle) (uint32, error) {
	frame, ok := bgraFrameBounds(data, width, height, stride)
	if !ok {
		return 0, fmt.Errorf("find: %dx%d stride %d does not describe a %d-byte BGRA frame: %w", width, height, stride, len(data), ErrInvalidFrame)
	}
	if rect.Empty() {
		rect = frame
	} else {
		rect = rect.Intersect(frame)
	}
	if rect.Empty() {
		return 0, fmt.Errorf("find: region %v covers no pixels of a %dx%d frame: %w", rect, frame.Dx(), frame.Dy(), ErrEmptyRegion)
	}
	rowBytes := rect.Dx() * 4
	xOffset := rect.Min.X * 4
	var scratch [4 * 1024]byte
	chunk := scratch[:min(rowBytes, len(scratch))]
	var sum uint32
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		srcStart := y*stride + xOffset
		sum = pixelHashBGRARow(sum, data[srcStart:srcStart+rowBytes], chunk)
	}
	return sum, nil
}

func bgraFrameBounds(data []byte, width, height, stride int) (image.Rectangle, bool) {
	if len(data) == 0 || width <= 0 || height <= 0 || stride <= 0 {
		return image.Rectangle{}, false
	}
	maxInt := int(^uint(0) >> 1)
	if width > maxInt/4 {
		return image.Rectangle{}, false
	}
	rowBytes := width * 4
	if stride < rowBytes {
		return image.Rectangle{}, false
	}
	lastRow := height - 1
	if lastRow > (maxInt-rowBytes)/stride {
		return image.Rectangle{}, false
	}
	if required := lastRow*stride + rowBytes; required > len(data) {
		return image.Rectangle{}, false
	}
	return image.Rect(0, 0, width, height), true
}

func pixelHashBGRARow(sum uint32, data, chunk []byte) uint32 {
	for offset := 0; offset < len(data); offset += len(chunk) {
		row := chunk[:min(len(chunk), len(data)-offset)]
		capture.ConvertPackedBGRA(row, data[offset:offset+len(row)])
		sum = crc32.Update(sum, crc32.IEEETable, row)
	}
	return sum
}

// pixelHashAccumulator uses CRC32's direct update API for the common default
// hash, avoiding the allocation of a hash.Hash32 object on every screenshot
// probe. Callers that supply a custom Hasher keep their exact hash semantics.
type pixelHashAccumulator struct {
	custom          hash.Hash32
	customRequested bool
	sum             uint32
}

func (a *pixelHashAccumulator) write(p []byte) {
	if a.customRequested {
		_, _ = a.custom.Write(p)
	} else {
		a.sum = crc32.Update(a.sum, crc32.IEEETable, p)
	}
}

func (a *pixelHashAccumulator) sum32() uint32 {
	if a.customRequested {
		return a.custom.Sum32()
	}
	return a.sum
}

// writeRGBARows hashes padded/subimage rows without a per-row interface check
// on the default CRC32 path. A malformed short backing buffer returns false.
func (a *pixelHashAccumulator) writeRGBARows(rgba *image.RGBA, b image.Rectangle, rowBytes int) (uint32, bool) {
	if !a.customRequested {
		for y := b.Min.Y; y < b.Max.Y; y++ {
			off := (y-rgba.Rect.Min.Y)*rgba.Stride + (b.Min.X-rgba.Rect.Min.X)*4
			end := off + rowBytes
			if off < 0 || end > len(rgba.Pix) {
				return 0, false
			}
			a.sum = crc32.Update(a.sum, crc32.IEEETable, rgba.Pix[off:end])
		}
		return a.sum, true
	}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		off := (y-rgba.Rect.Min.Y)*rgba.Stride + (b.Min.X-rgba.Rect.Min.X)*4
		end := off + rowBytes
		if off < 0 || end > len(rgba.Pix) {
			return 0, false
		}
		_, _ = a.custom.Write(rgba.Pix[off:end])
	}
	return a.custom.Sum32(), true
}

// pixelHashImage hashes rect from img without creating a subimage for the
// RGBA fast path. Keeping the rectangle in the source image's coordinate
// space lets callers hash compact regions without allocating a temporary
// *image.RGBA for each one.
func pixelHashImage(img image.Image, rect image.Rectangle, newHash Hasher) uint32 {
	// Keep the exported DefaultHasher override functional. When it remains
	// CRC32 IEEE, hash directly without allocating a hash.Hash32 instance.
	// An assigned DefaultHasher still defines the nil-Hasher fallback.
	if newHash == nil && reflect.ValueOf(DefaultHasher).Pointer() != reflect.ValueOf(crc32.NewIEEE).Pointer() {
		newHash = DefaultHasher
	}
	var h pixelHashAccumulator
	if newHash != nil {
		h.customRequested = true
		h.custom = newHash()
	}
	b := rect.Intersect(img.Bounds())

	// Fast path: direct Pix access for *image.RGBA.
	if rgba, ok := img.(*image.RGBA); ok {
		if b.Empty() {
			return h.sum32()
		}
		if _, ok := packedBufferSize(rgba.Rect, rgba.Stride); !ok {
			return 0
		}
		rowBytes, ok := packedRowBytes(b.Dx())
		if !ok {
			return 0
		}
		// Optimization: if the visible rows are contiguous, hash them at once.
		// A full-width subimage can have trailing rows in Pix, so bound the slice
		// to the image's height rather than hashing the entire backing buffer.
		if b == rgba.Rect && rgba.Stride == rowBytes {
			required, _ := packedBufferSize(b, rgba.Stride)
			if len(rgba.Pix) < required {
				return 0
			}
			h.write(rgba.Pix[:required])
			return h.sum32()
		}
		sum, ok := h.writeRGBARows(rgba, b, rowBytes)
		if !ok {
			return 0
		}
		return sum
	}

	// Concrete NRGBA frames can be converted in bounded chunks instead of
	// allocating a second full frame. Custom hashers keep the generic path.
	if nrgba, ok := img.(*image.NRGBA); ok && !h.customRequested {
		return pixelHashNRGBA(nrgba, b)
	}

	// The generic draw path calls At on native NRGBA images. An incomplete
	// capture must fail closed rather than panic while inspecting its pixels.
	if !validPackedImageLayout(img) {
		return 0
	}
	// Convert non-RGBA images to RGBA once and then use the fast contiguous Pix path.
	rgba := image.NewRGBA(b)
	draw.Draw(rgba, b, img, b.Min, draw.Src)
	h.write(rgba.Pix)
	return h.sum32()
}

// GrabHash captures rect from sc and returns the same hash as PixelHash on the
// grabbed image. Keeping this path canonical ensures all backends use the same
// pixel representation, including the default hash.
func GrabHash(ctx context.Context, sc Screenshotter, rect image.Rectangle, newHash Hasher) (uint32, error) {
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return 0, err
	}
	if err := contextErr(ctx); err != nil {
		return 0, err
	}
	value, err := readCaptureHash(ctx, sc, selectedHashBackend(sc, newHash), rect, newHash)
	if ctxErr := contextErr(ctx); ctxErr != nil {
		return 0, ctxErr
	}
	return value, err
}

var errCaptureTimeout = fmt.Errorf("find: capture: %w", context.DeadlineExceeded)

// Bound the backend call, leaving the poll interval and any user predicate
// on the wait's own deadline. A canceled wait can still report its last hash.
func captureSample[T any](ctx context.Context, rect image.Rectangle, grab func(context.Context, image.Rectangle) (T, error)) (T, error) {
	ctx, limit := contextutil.UnwrapScreenWait(ctx)
	if limit == 0 {
		return grab(ctx, rect)
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= limit {
		return grab(ctx, rect)
	}
	attempt, cancel := context.WithTimeoutCause(ctx, limit, errCaptureTimeout)
	defer cancel()
	value, err := grab(attempt, rect)
	// The capture may have expired before a later caller cancellation.
	if errors.Is(context.Cause(attempt), errCaptureTimeout) {
		var zero T
		return zero, errCaptureTimeout
	}
	return value, err
}

// A successfully validated frame yields an observation even when the caller
// has since canceled. Callers decide whether to expose it as diagnostic data.
func grabImageHash(ctx context.Context, sc Screenshotter, rect image.Rectangle, newHash Hasher) (uint32, error) {
	if err := contextErr(ctx); err != nil {
		return 0, err
	}
	img, err := captureSample(ctx, rect, sc.Grab)
	if err != nil {
		return 0, err
	}
	if err := checkImage(img, "grab"); err != nil {
		return 0, err
	}
	if img.Bounds().Empty() || !validPackedImageLayout(img) {
		return 0, fmt.Errorf("find: hash grab returned malformed image: %w", ErrInvalidFrame)
	}
	if !rect.Empty() && (img.Bounds().Dx() != rect.Dx() || img.Bounds().Dy() != rect.Dy()) {
		return 0, fmt.Errorf("find: hash grab returned partial region %v for requested %v: %w", img.Bounds(), rect, ErrInvalidFrame)
	}
	return PixelHash(img, newHash), nil
}

// FirstPixel returns the colour of the top-left pixel of rect captured from sc.
func FirstPixel(ctx context.Context, sc Screenshotter, rect image.Rectangle) (color.RGBA, error) {
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return color.RGBA{}, err
	}
	if err := contextErr(ctx); err != nil {
		return color.RGBA{}, err
	}
	if rect.Empty() {
		return color.RGBA{}, fmt.Errorf("find: first pixel requires a non-empty rectangle")
	}
	region := image.Rectangle{Min: rect.Min, Max: rect.Min.Add(image.Pt(1, 1))}
	img, bounds, _, err := grabPixelRegion(ctx, sc, region)
	if err != nil {
		return color.RGBA{}, fmt.Errorf("find: first pixel: %w", err)
	}
	if err := contextErr(ctx); err != nil {
		return color.RGBA{}, err
	}
	pixel := color.RGBAModel.Convert(img.At(bounds.Min.X, bounds.Min.Y)).(color.RGBA) //nolint:errcheck // color.RGBAModel.Convert always returns color.RGBA
	if err := contextErr(ctx); err != nil {
		return color.RGBA{}, err
	}
	return pixel, nil
}

// Result pairs a hash with the rectangle it was captured from.
type Result struct {
	// Hash is the matching pixel hash.
	Hash uint32
	// Rect is the rectangle that produced Hash.
	Rect image.Rectangle
}

// An expired capture ends the wait without replacing its last observation.
func waitTimeout(ctx context.Context, err error) error {
	if canceled := contextutil.ErrorWithCause(ctx); canceled != nil {
		return canceled
	}
	if errors.Is(err, errCaptureTimeout) {
		return err
	}
	return nil
}

func poll(ctx context.Context, pollDur time.Duration, onCancel uint32, fn func(attempt int) (done bool, result uint32, err error)) (uint32, error) { //nolint:gocyclo
	ctx = contextutil.Default(ctx)
	if pollDur <= 0 {
		attempt := 0
		var t *time.Timer
		for {
			if err := contextErr(ctx); err != nil {
				return onCancel, err
			}
			done, res, err := fn(attempt)
			if err != nil {
				if canceled := waitTimeout(ctx, err); canceled != nil {
					return onCancel, canceled
				}
				return res, err
			}
			if err := contextErr(ctx); err != nil {
				return res, err
			}
			if done {
				return res, nil
			}
			d := pollpkg.AdaptivePoll(attempt, 10*time.Millisecond, 200*time.Millisecond)
			attempt++
			if t == nil {
				t = time.NewTimer(d)
			} else {
				t.Reset(d)
			}
			select {
			case <-ctx.Done():
				t.Stop()
				return res, contextutil.ErrorWithCause(ctx)
			case <-t.C:
				onCancel = res
			}
		}
	}

	// Most fixed-interval waits finish on their first observation. Do not
	// allocate a ticker unless another observation is actually necessary.
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		if err := contextErr(ctx); err != nil {
			return onCancel, err
		}
		done, res, err := fn(0)
		if err != nil {
			if canceled := waitTimeout(ctx, err); canceled != nil {
				return onCancel, canceled
			}
			return res, err
		}
		if err := contextErr(ctx); err != nil {
			return res, err
		}
		if done {
			return res, nil
		}
		if ticker == nil {
			ticker = time.NewTicker(pollpkg.Clamp(pollDur))
		}
		select {
		case <-ctx.Done():
			return res, contextutil.ErrorWithCause(ctx)
		case <-ticker.C:
			onCancel = res
		}
	}
}

// selectedHashBackend resolves canonical support once per wait. The public
// GrabHash fallback remains responsible for custom hashers and other backends.
func selectedHashBackend(sc Screenshotter, newHash Hasher) func(context.Context, image.Rectangle) (uint32, error) {
	if newHash != nil {
		return nil
	}
	// A backend with a native checksum can provide the canonical RGBA hash
	// separately without changing the value returned by its native API.
	if fast, ok := sc.(interface {
		GrabCanonicalHash(context.Context, image.Rectangle) (uint32, error)
	}); ok {
		return fast.GrabCanonicalHash
	}
	fast, ok := sc.(CanonicalHashScreenshotter)
	if !ok || !fast.CanonicalHashing() {
		return nil
	}
	return func(ctx context.Context, rect image.Rectangle) (uint32, error) {
		if rect.Empty() {
			return fast.GrabFullHash(ctx)
		}
		return fast.GrabRegionHash(ctx, rect)
	}
}

func readCaptureHash(ctx context.Context, sc Screenshotter, fast func(context.Context, image.Rectangle) (uint32, error), rect image.Rectangle, newHash Hasher) (uint32, error) {
	if fast != nil {
		return captureSample(ctx, rect, fast)
	}
	return grabImageHash(ctx, sc, rect, newHash)
}

// WaitFor polls rect every poll interval until its pixel hash equals want, or ctx expires.
// On success, it returns the final hash (which equals want). On timeout, it returns
// the last observed hash for debugging.
func WaitFor(ctx context.Context, sc Screenshotter, rect image.Rectangle, want uint32, pollDur time.Duration, newHash Hasher) (uint32, error) {
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return 0, err
	}
	fast := selectedHashBackend(sc, newHash)
	h, err := poll(ctx, pollDur, 0, func(attempt int) (bool, uint32, error) {
		h, err := readCaptureHash(ctx, sc, fast, rect, newHash)
		if err != nil {
			return false, h, err
		}
		if h == want {
			return true, h, nil
		}
		return false, h, nil
	})
	if err != nil {
		if canceled := waitTimeout(ctx, err); canceled != nil {
			return h, fmt.Errorf("find: timeout waiting for hash %08x (last: %08x): %w", want, h, canceled)
		}
		return 0, err
	}
	return h, nil
}

// WaitForChange polls rect every poll interval until its hash differs from initial, or ctx expires.
// It pairs with WaitForNoChange: use WaitForChange to detect when a transition begins,
// then WaitForNoChange to detect when it ends.
func WaitForChange(ctx context.Context, sc Screenshotter, rect image.Rectangle, initial uint32, pollDur time.Duration, newHash Hasher) (uint32, error) {
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return 0, err
	}
	fast := selectedHashBackend(sc, newHash)
	h, err := poll(ctx, pollDur, initial, func(attempt int) (bool, uint32, error) {
		h, err := readCaptureHash(ctx, sc, fast, rect, newHash)
		if err != nil {
			return false, h, err
		}
		if h != initial {
			return true, h, nil
		}
		return false, h, nil
	})
	if err != nil {
		if canceled := waitTimeout(ctx, err); canceled != nil {
			return h, fmt.Errorf("find: timeout waiting for change in rect %v (hash stable at %08x): %w", rect, initial, canceled)
		}
		return 0, err
	}
	return h, nil
}

// WaitForNoChange polls rect every poll interval until its pixel hash is unchanged for
// stable consecutive samples, then returns the stable hash. It is the counterpart to
// WaitForChange: use WaitForChange to detect when a transition begins (e.g. a click
// triggers a page load), then WaitForNoChange to detect when it finishes settling.
//
// stable must be ≥ 1. A value of 5 means the region must look
// identical across five observations (four intervals between samples).
func WaitForNoChange(ctx context.Context, sc Screenshotter, rect image.Rectangle, stable int, poll time.Duration, newHash Hasher) (uint32, error) {
	return WaitForNoChangeFrom(ctx, sc, rect, 0, stable, poll, newHash)
}

// stableStreak folds successive pixel hashes into an "unchanged for N
// consecutive samples" test.
type stableStreak struct {
	last   uint32
	count  int
	stable int
}

func newStableStreak(initial uint32, stable int) stableStreak {
	if stable <= 0 {
		stable = 1
	}
	s := stableStreak{last: initial, stable: stable}
	if initial != 0 {
		s.count = 1
	}
	return s
}

// advance folds one hash into the streak, reporting whether the region has now
// looked unchanged for the required number of samples.
func (s *stableStreak) advance(h uint32) (done bool, last uint32) {
	if s.count == 0 || h != s.last {
		s.last = h
		s.count = 1
	} else {
		s.count++
	}
	return s.count >= s.stable, h
}

// canonicalHashProbe answers polls from a backend that can hash its framebuffer
// in place, which is what keeps a full-screen settle loop from materializing an
// image every poll. It returns nil when the backend cannot do that, so the caller
// falls back to Grab. GrabHash makes the same selection internally; a
// caller-supplied hasher is not interchangeable with a backend-local checksum,
// so it cannot take this path.
func canonicalHashProbe(
	ctx context.Context,
	sc Screenshotter,
	rect image.Rectangle,
	newHash Hasher,
	streak *stableStreak,
) func(int) (bool, uint32, error) {
	if newHash != nil {
		return nil
	}
	fast := selectedHashBackend(sc, newHash)
	if fast == nil {
		return nil
	}
	// An empty rectangle has no pixels to hash, and GrabHash reads it as a request
	// for the whole screen. Letting that through would settle the loop against the
	// full screen while the caller believed it was watching a region, so decline
	// the fast path and let the Grab fallback reject it the way it does for an
	// empty image.
	if rect.Empty() {
		return nil
	}
	return func(int) (bool, uint32, error) {
		// The backend is already known to provide canonical hashes. Avoid
		// repeating availability, type and marker checks on every visual poll.
		h, err := captureSample(ctx, rect, fast)
		if err != nil {
			return false, 0, err
		}
		done, h := streak.advance(h)
		return done, h, nil
	}
}

// Every captured frame can start a stable run, including the first frame
// after a visible change. Use the same region validation as WaitForChange.
func grabHashProbe(ctx context.Context, sc Screenshotter, rect image.Rectangle, newHash Hasher, streak *stableStreak) func(int) (bool, uint32, error) {
	return func(int) (bool, uint32, error) {
		h, err := grabImageHash(ctx, sc, rect, newHash)
		if err != nil {
			return false, h, err
		}
		done, h := streak.advance(h)
		return done, h, nil
	}
}

// WaitForNoChangeFrom is the same as WaitForNoChange but accepts an initial hash
// to avoid the first capture if the caller already knows the current state.
// An initial value of 0 starts an empty streak. Use WaitForNoChangeAfter
// when zero is the hash of a known observation.
func WaitForNoChangeFrom(ctx context.Context, sc Screenshotter, rect image.Rectangle, initial uint32, stable int, pollDur time.Duration, newHash Hasher) (uint32, error) {
	return waitForNoChange(ctx, sc, rect, newStableStreak(initial, stable), false, pollDur, newHash)
}

// WaitForNoChangeAfter counts the observed hash as the first sample, including
// when that hash is zero. For multiple samples the next capture is due at
// the next poll. A single sample still requires a fresh capture immediately.
func WaitForNoChangeAfter(ctx context.Context, sc Screenshotter, rect image.Rectangle, observed uint32, stable int, pollDur time.Duration, newHash Hasher) (uint32, error) {
	streak := stableStreak{last: observed, count: 1, stable: max(1, stable)}
	return waitForNoChange(ctx, sc, rect, streak, stable > 1, pollDur, newHash)
}

func waitForNoChange(ctx context.Context, sc Screenshotter, rect image.Rectangle, streak stableStreak, justObserved bool, pollDur time.Duration, newHash Hasher) (uint32, error) {
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return 0, err
	}
	// An empty rectangle covers no pixels. Backends read it as a request for the
	// whole screen, so a settle loop given one compares full-screen content while
	// the caller believes it is watching a region, and reports that region stable.
	// Neither probe can catch it: the canonical path has nothing to hash and the
	// Grab path gets a full-screen image back, which is not empty. Refuse it here,
	// where the region is still known.
	if rect.Empty() {
		return 0, fmt.Errorf("find: wait-for-no-change region %v covers no pixels: %w", rect, ErrEmptyRegion)
	}
	probe := canonicalHashProbe(ctx, sc, rect, newHash, &streak)
	if probe == nil {
		probe = grabHashProbe(ctx, sc, rect, newHash, &streak)
	}

	h, err := poll(ctx, pollDur, streak.last, func(attempt int) (bool, uint32, error) {
		// The change capture already supplied this poll's observation.
		if justObserved {
			justObserved = false
			return false, streak.last, nil
		}
		return probe(attempt)
	})
	if err != nil {
		if canceled := waitTimeout(ctx, err); canceled != nil {
			return h, fmt.Errorf("find: WaitForNoChange timeout: region still changing after %d/%d stable samples (last hash %08x): %w", streak.count, streak.stable, h, canceled)
		}
		return 0, err
	}
	return h, nil
}

// ScanFor polls multiple regions in round-robin until one matches its expected hash,
// or ctx expires. rects and wants must be the same length; rects[i] is compared against
// wants[i]. Returns the first matching Result. This is useful for monitoring several
// independent UI regions (e.g. button states, dialog presence) simultaneously.
//
// When regions are spatially compact (bounding-box area ≤ 2× their total
// area) and share a capture frame, ScanFor hashes subregions of one capture
// per poll cycle.
func ScanFor(ctx context.Context, sc Screenshotter, rects []image.Rectangle, wants []uint32, poll time.Duration, newHash Hasher) (Result, error) { //nolint:gocyclo
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return Result{}, err
	}
	if len(rects) != len(wants) {
		return Result{}, fmt.Errorf("find: ScanFor: len(rects)=%d != len(wants)=%d", len(rects), len(wants))
	}
	if len(rects) == 0 {
		return Result{}, fmt.Errorf("find: ScanFor: no regions provided")
	}
	for i, r := range rects {
		if r.Empty() {
			return Result{}, fmt.Errorf("find: ScanFor: empty region at index %d: %v", i, r)
		}
	}

	// Compute union bounding box and total individual area.
	bbox := rects[0]
	var totalArea uint64
	areaOK := true
	for _, r := range rects {
		bbox = bbox.Union(r)
		area, ok := rectangleArea(r)
		if !ok || !areaOK || ^uint64(0)-totalArea < area {
			areaOK = false
			continue
		}
		totalArea += area
	}
	bboxArea, bboxAreaOK := rectangleArea(bbox)
	useBbox := len(rects) > 1 && areaOK && bboxAreaOK && totalArea <= ^uint64(0)/2 && bboxArea <= 2*totalArea

	// A match on the first scan is common. Defer timer allocation until a
	// second poll is actually needed so the fast path does not pay for a
	// ticker it will never read.
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()

	for {
		if err := contextErr(ctx); err != nil {
			return Result{}, err
		}
		split := !useBbox
		if useBbox {
			result, separate, err := scanCompact(ctx, sc, bbox, rects, wants, newHash)
			if err != nil || !result.Rect.Empty() {
				return result, err
			}
			split = separate
		}
		if split {
			for i, rect := range rects {
				h, err := GrabHash(ctx, sc, rect, newHash)
				if err != nil {
					return Result{}, err
				}
				if err := contextErr(ctx); err != nil {
					return Result{}, err
				}
				if h == wants[i] {
					return Result{Hash: h, Rect: rect}, nil
				}
			}
		}
		if ticker == nil {
			ticker = time.NewTicker(pollpkg.Clamp(poll))
		}
		select {
		case <-ctx.Done():
			return Result{}, fmt.Errorf("find: timeout scanning %d regions: %w", len(rects), ctx.Err())
		case <-ticker.C:
		}
	}
}

type scanFrame struct {
	image.Image
	toPixels func(image.Rectangle) image.Rectangle
}

func (frame scanFrame) validate(bbox image.Rectangle) error {
	if err := checkImage(frame.Image, "scan grab"); err != nil {
		return err
	}
	bounds := frame.Bounds()
	if bounds.Empty() || !validPackedImageLayout(frame.Image) {
		return fmt.Errorf("find: scan grab returned malformed image: %w", ErrInvalidFrame)
	}
	if frame.toPixels == nil && bounds.Size() != bbox.Size() {
		return fmt.Errorf("find: scan grab returned partial region %v for requested %v: %w", bounds, bbox, ErrInvalidFrame)
	}
	return nil
}

func grabScanFrame(ctx context.Context, sc Screenshotter, bbox image.Rectangle, newHash Hasher) (scanFrame, bool, error) {
	mapped, ok := sc.(interface {
		GrabScanFrame(context.Context, image.Rectangle) (image.Image, func(image.Rectangle) image.Rectangle, error)
	})
	if !ok || newHash != nil {
		img, err := captureSample(ctx, bbox, sc.Grab)
		return scanFrame{Image: img}, false, err
	}
	frame, err := captureSample(ctx, bbox, func(ctx context.Context, rect image.Rectangle) (scanFrame, error) {
		img, toPixels, err := mapped.GrabScanFrame(ctx, rect)
		return scanFrame{Image: img, toPixels: toPixels}, err
	})
	if errors.Is(err, capability.ErrUnsupported) {
		return scanFrame{}, true, nil
	}
	return frame, false, err
}

func scanCompact(ctx context.Context, sc Screenshotter, bbox image.Rectangle, rects []image.Rectangle, wants []uint32, newHash Hasher) (Result, bool, error) {
	frame, separate, err := grabScanFrame(ctx, sc, bbox, newHash)
	if err != nil || separate {
		return Result{}, separate, err
	}
	if err := frame.validate(bbox); err != nil {
		return Result{}, false, err
	}
	bounds := frame.Bounds()
	if err := contextErr(ctx); err != nil {
		return Result{}, false, err
	}
	// Convert a generic frame once before hashing overlapping regions.
	if _, packed := frame.Image.(*image.RGBA); !packed {
		rgba := image.NewRGBA(bounds)
		draw.Draw(rgba, bounds, frame.Image, bounds.Min, draw.Src)
		frame.Image = rgba
	}
	for i, rect := range rects {
		pixels := rect.Sub(bbox.Min).Add(bounds.Min)
		if frame.toPixels != nil {
			pixels = frame.toPixels(rect)
			if pixels.Empty() || !pixels.In(bounds) {
				return Result{}, false, fmt.Errorf("find: scan frame does not cover %v: %w", rect, ErrInvalidFrame)
			}
		}
		hash := pixelHashImage(frame.Image, pixels, newHash)
		if err := contextErr(ctx); err != nil {
			return Result{}, false, err
		}
		if hash == wants[i] {
			return Result{Hash: hash, Rect: rect}, false, nil
		}
	}
	return Result{}, false, nil
}

func rectangleArea(rect image.Rectangle) (uint64, bool) {
	if rect.Empty() {
		return 0, false
	}
	width, height := uint64(rect.Dx()), uint64(rect.Dy())
	if width > ^uint64(0)/height {
		return 0, false
	}
	return width * height, true
}

// Anchor represents an absolute coordinate reference point on the screen.
type Anchor struct {
	// X is the horizontal screen coordinate.
	X, Y int
}

// searchImageBounds accepts desktop-aligned frames, exact crops at any image
// origin, and crops stored at the start of a larger zero-origin buffer.
func searchImageBounds(img image.Image, region image.Rectangle) (image.Rectangle, error) {
	if err := checkImage(img, "search capture"); err != nil {
		return image.Rectangle{}, err
	}
	bounds := img.Bounds()
	if bounds.Empty() || bounds.Dx() <= 0 || bounds.Dy() <= 0 || !validPackedImageLayout(img) {
		return image.Rectangle{}, fmt.Errorf("find: invalid capture layout %v: %w", bounds, ErrInvalidFrame)
	}
	if region.Empty() {
		return bounds, nil
	}
	if region.In(bounds) {
		return region, nil
	}
	if region.Size() == bounds.Size() {
		return bounds, nil
	}
	if bounds.Min == (image.Point{}) && !region.Overlaps(bounds) && region.Dx() > 0 && region.Dy() > 0 &&
		region.Dx() <= bounds.Dx() && region.Dy() <= bounds.Dy() {
		return image.Rectangle{Max: region.Size()}, nil
	}
	return image.Rectangle{}, fmt.Errorf("find: capture %v cannot cover region %v: %w", bounds, region, ErrInvalidFrame)
}

// LocateExactInImage performs an exact byte-for-byte search of reference within src.
// searchArea describes the screen-area that src was captured from, so returned
// coordinates can be translated back to screen space. This avoids the caller
// having to perform a second Grab.
func LocateExactInImage(src image.Image, searchArea image.Rectangle, reference image.Image) (image.Rectangle, error) {
	if err := validateLocateRequest(searchArea, reference, true); err != nil {
		return image.Rectangle{}, err
	}
	return locateExactInImage(context.Background(), src, searchArea, reference)
}

func validateLocateRequest(area image.Rectangle, reference image.Image, limitToDesktopSize bool) error {
	if area.Empty() || area.Dx() <= 0 || area.Dy() <= 0 {
		return fmt.Errorf("find: invalid locate search area %v: %w", area, ErrEmptyRegion)
	}
	if err := checkImage(reference, "locate reference"); err != nil {
		return err
	}
	rb := reference.Bounds()
	if rb.Empty() || rb.Dx() <= 0 || rb.Dy() <= 0 || !validPackedImageLayout(reference) {
		return fmt.Errorf("find: invalid reference layout %v: %w", rb, ErrInvalidFrame)
	}
	if limitToDesktopSize && (rb.Dx() > area.Dx() || rb.Dy() > area.Dy()) {
		return fmt.Errorf("find: reference image larger than search area")
	}
	return nil
}

func locateExactInImage(ctx context.Context, src image.Image, searchArea image.Rectangle, reference image.Image) (image.Rectangle, error) { //nolint:gocyclo
	sb, err := searchImageBounds(src, searchArea)
	if err != nil {
		return image.Rectangle{}, err
	}
	rb := reference.Bounds()

	// Keep the top-left pixel ready for the generic image path.
	refFirst := color.RGBAModel.Convert(reference.At(rb.Min.X, rb.Min.Y)).(color.RGBA) //nolint:errcheck // color.RGBAModel.Convert always returns color.RGBA

	// Fast path: direct Pix access when both images are *image.RGBA.
	srcRGBA, srcOk := src.(*image.RGBA)
	refRGBA, refOk := reference.(*image.RGBA)
	if srcOk && refOk {
		srcRowBytes, srcLayoutOK := packedRowBytes(sb.Dx())
		refRowBytes, refLayoutOK := packedRowBytes(rb.Dx())
		if !srcLayoutOK || !refLayoutOK {
			return image.Rectangle{}, fmt.Errorf("%w: invalid packed image layout", ErrInvalidFrame)
		}
		// Read the reference bytes directly from Pix (avoids color model conversion in inner loop).
		refOff0 := (rb.Min.Y-refRGBA.Rect.Min.Y)*refRGBA.Stride + (rb.Min.X-refRGBA.Rect.Min.X)*4
		if refOff0 >= 0 && refOff0 <= len(refRGBA.Pix)-4 && srcRGBA.Stride >= srcRowBytes && refRGBA.Stride >= refRowBytes {
			refBufferSize, refBufferOK := packedBufferSize(refRGBA.Rect, refRGBA.Stride)
			if !refBufferOK || len(refRGBA.Pix) < refBufferSize {
				return image.Rectangle{}, fmt.Errorf("%w: invalid reference row layout", ErrInvalidFrame)
			}
			anchorRow, anchorStart, anchorLen := 0, 0, 4
			for anchorPass := 0; anchorPass < 2; anchorPass++ {
				reselectAnchor := false
				falseCandidates := 0
				refRowStart := (rb.Min.Y+anchorRow-refRGBA.Rect.Min.Y)*refRGBA.Stride + (rb.Min.X-refRGBA.Rect.Min.X)*4
				refAnchor := refRGBA.Pix[refRowStart+anchorStart : refRowStart+anchorStart+anchorLen]
				for y := sb.Min.Y; y <= sb.Max.Y-rb.Dy(); y++ {
					rowStart := (y+anchorRow-srcRGBA.Rect.Min.Y)*srcRGBA.Stride + (sb.Min.X-srcRGBA.Rect.Min.X)*4
					if rowStart < 0 || rowStart > len(srcRGBA.Pix)-srcRowBytes {
						break
					}
					row := srcRGBA.Pix[rowStart : rowStart+srcRowBytes]
					for from := 0; from < len(row); {
						if err := contextErr(ctx); err != nil {
							return image.Rectangle{}, err
						}
						offset := bytes.Index(row[from:], refAnchor)
						if offset < 0 {
							break
						}
						byteOffset := from + offset
						pixelOffset := byteOffset - anchorStart
						if pixelOffset >= 0 && pixelOffset%4 == 0 {
							x := sb.Min.X + pixelOffset/4
							if x <= sb.Max.X-rb.Dx() {
								if matchAt(ctx, src, reference, x, y) {
									return translateRect(image.Rect(x, y, x+rb.Dx(), y+rb.Dy()), sb.Min, searchArea.Min), nil
								}
								falseCandidates++
								if anchorPass == 0 && falseCandidates == locateAnchorFallbackCandidates {
									candidateStart := rowStart + pixelOffset
									anchorRow, anchorStart, anchorLen = selectLocateAnchor(ctx, refRGBA, rb, refRowBytes, srcRGBA.Pix[candidateStart:candidateStart+4])
									if err := contextErr(ctx); err != nil {
										return image.Rectangle{}, err
									}
									reselectAnchor = anchorRow != 0 || anchorStart != 0 || anchorLen != 4
									if reselectAnchor {
										break
									}
								}
							}
						}
						from = byteOffset + 1
					}
					if reselectAnchor {
						break
					}
				}
				if !reselectAnchor {
					break
				}
			}
			return image.Rectangle{}, fmt.Errorf("%w: exact match", ErrNotFound)
		}
	}

	for y := sb.Min.Y; y <= sb.Max.Y-rb.Dy(); y++ {
		for x := sb.Min.X; x <= sb.Max.X-rb.Dx(); x++ {
			if pixelScanCanceled(ctx, x-sb.Min.X) {
				return image.Rectangle{}, ctx.Err()
			}
			if color.RGBAModel.Convert(src.At(x, y)).(color.RGBA) != refFirst { //nolint:errcheck // color.RGBAModel.Convert always returns color.RGBA
				continue
			}
			if matchAt(ctx, src, reference, x, y) {
				return translateRect(image.Rect(x, y, x+rb.Dx(), y+rb.Dy()), sb.Min, searchArea.Min), nil
			}
		}
	}
	return image.Rectangle{}, fmt.Errorf("%w: exact match", ErrNotFound)
}

// locateAnchorRow favors a detailed row after repeated first-row collisions.
func locateAnchorRow(ctx context.Context, ref *image.RGBA, bounds image.Rectangle, rowBytes int) int {
	if bounds.Dy() <= 1 {
		return 0
	}
	selectedRow, score := 1, -1
	for candidate := 1; candidate < bounds.Dy(); candidate++ {
		rowStart := (bounds.Min.Y+candidate-ref.Rect.Min.Y)*ref.Stride + (bounds.Min.X-ref.Rect.Min.X)*4
		pixels := ref.Pix[rowStart : rowStart+rowBytes]
		candidateScore := 0
		for offset := 4; offset < len(pixels); offset += 4 {
			if pixelScanCanceled(ctx, offset/4-1) {
				return 0
			}
			if pixels[offset] != pixels[offset-4] || pixels[offset+1] != pixels[offset-3] || pixels[offset+2] != pixels[offset-2] || pixels[offset+3] != pixels[offset-1] {
				candidateScore++
			}
		}
		if candidateScore > score {
			selectedRow, score = candidate, candidateScore
		}
	}
	return selectedRow
}

// selectLocateAnchor chooses a detailed reference row and a byte window that
// contrasts with the source pixel at a failed candidate.
func selectLocateAnchor(ctx context.Context, ref *image.RGBA, bounds image.Rectangle, rowBytes int, sourcePixel []byte) (row, start, length int) {
	row = locateAnchorRow(ctx, ref, bounds, rowBytes)
	if ctx.Err() != nil {
		return 0, 0, 0
	}

	rowStart := (bounds.Min.Y+row-ref.Rect.Min.Y)*ref.Stride + (bounds.Min.X-ref.Rect.Min.X)*4
	anchorRow := ref.Pix[rowStart : rowStart+rowBytes]
	length = min(rowBytes, locateAnchorWindowBytes)
	bestScore := -1
	for candidate := 0; candidate <= rowBytes-length; candidate++ {
		if pixelScanCanceled(ctx, candidate) {
			return 0, 0, 0
		}
		contrast := int(anchorRow[candidate]) - int(sourcePixel[candidate%4])
		if contrast < 0 {
			contrast = -contrast
		}
		score := contrast * length
		for i := 1; i < length; i++ {
			if anchorRow[candidate+i] != anchorRow[candidate+i-1] {
				score++
			}
		}
		if score > bestScore {
			start, bestScore = candidate, score
		}
	}
	return row, start, length
}

// LocateExact performs an exact byte-for-byte search of reference within the searchArea.
// The result covers the matched pixels in desktop coordinates. When the
// backend attests the capture scale, the reference is matched in capture
// pixels and the result is rounded outward to cover the desktop area.
func LocateExact(ctx context.Context, sc Screenshotter, searchArea image.Rectangle, reference image.Image) (image.Rectangle, error) {
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return image.Rectangle{}, err
	}
	if err := contextErr(ctx); err != nil {
		return image.Rectangle{}, err
	}
	verified, hasVerified := sc.(VerifiedTemplateScreenshotter)
	if err := validateLocateRequest(searchArea, reference, !hasVerified); err != nil {
		return image.Rectangle{}, err
	}
	if hasVerified {
		return locateExactVerified(ctx, verified, searchArea, reference)
	}
	src, err := sc.Grab(ctx, searchArea)
	if err != nil {
		return image.Rectangle{}, fmt.Errorf("find: locate grab: %w", err)
	}
	if err := contextErr(ctx); err != nil {
		return image.Rectangle{}, err
	}
	match, matchErr := locateExactInImage(ctx, src, searchArea, reference)
	if err := contextErr(ctx); err != nil {
		return image.Rectangle{}, err
	}
	return match, matchErr
}

func locateExactVerified(ctx context.Context, sc VerifiedTemplateScreenshotter, area image.Rectangle, reference image.Image) (image.Rectangle, error) {
	capture, captureErr := sc.GrabVerified(ctx, area)
	if captureErr != nil {
		return image.Rectangle{}, fmt.Errorf("find: locate grab: %w", captureErr)
	}
	if err := contextErr(ctx); err != nil {
		return image.Rectangle{}, err
	}
	if err := capture.ValidateRegion(area); err != nil {
		return image.Rectangle{}, err
	}
	sourceBounds, referenceBounds := capture.Image.Bounds(), reference.Bounds()
	if referenceBounds.Dx() > sourceBounds.Dx() || referenceBounds.Dy() > sourceBounds.Dy() {
		return image.Rectangle{}, fmt.Errorf("find: reference image larger than search area")
	}
	match, err := locateExactInImage(ctx, capture.Image, sourceBounds, reference)
	if ctxErr := contextErr(ctx); ctxErr != nil {
		return image.Rectangle{}, ctxErr
	}
	if err != nil {
		return image.Rectangle{}, err
	}
	offset := match.Sub(sourceBounds.Min)
	scale := capture.PixelScale
	min := image.Pt(offset.Min.X/scale, offset.Min.Y/scale)
	max := image.Pt((offset.Max.X-1)/scale+1, (offset.Max.Y-1)/scale+1)
	return image.Rectangle{Min: area.Min.Add(min), Max: area.Min.Add(max)}, nil
}

// Keep the RGBA hot paths allocation-free and validate the layouts of other
// standard image types before hashing or inspecting pixels.
func validPackedImageLayout(img image.Image) bool {
	switch packed := img.(type) {
	case *image.RGBA:
		size, ok := packedBufferSize(packed.Rect, packed.Stride)
		return ok && len(packed.Pix) >= size
	case *image.NRGBA:
		size, ok := packedBufferSize(packed.Rect, packed.Stride)
		return ok && len(packed.Pix) >= size
	default:
		return capture.ValidateImageLayout(img) == nil
	}
}

func matchAt(ctx context.Context, src, ref image.Image, ox, oy int) bool {
	rb := ref.Bounds()

	if srcRGBA, ok := src.(*image.RGBA); ok {
		if refRGBA, ok := ref.(*image.RGBA); ok {
			return matchPackedAt(ctx, srcRGBA, refRGBA, ox, oy)
		}
	}
	// Slow path: generic image via At() + colour model conversion.
	for y := 0; y < rb.Dy(); y++ {
		for x := 0; x < rb.Dx(); x++ {
			if pixelScanCanceled(ctx, x) {
				return false
			}
			cSrc := color.RGBAModel.Convert(src.At(ox+x, oy+y)).(color.RGBA)             //nolint:errcheck // color.RGBAModel.Convert always returns color.RGBA
			cRef := color.RGBAModel.Convert(ref.At(rb.Min.X+x, rb.Min.Y+y)).(color.RGBA) //nolint:errcheck // color.RGBAModel.Convert always returns color.RGBA
			if cSrc != cRef {
				return false
			}
		}
	}
	return true
}

func matchPackedAt(ctx context.Context, srcRGBA, refRGBA *image.RGBA, ox, oy int) bool {
	rb := refRGBA.Bounds()
	w4, ok := packedRowBytes(rb.Dx())
	if !ok {
		return false
	}
	if _, ok := packedBufferSize(srcRGBA.Rect, srcRGBA.Stride); !ok {
		return false
	}
	if _, ok := packedBufferSize(refRGBA.Rect, refRGBA.Stride); !ok {
		return false
	}
	for y := 0; y < rb.Dy(); y++ {
		if contextErr(ctx) != nil {
			return false
		}
		srcOff := (oy+y-srcRGBA.Rect.Min.Y)*srcRGBA.Stride + (ox-srcRGBA.Rect.Min.X)*4
		refOff := (rb.Min.Y+y-refRGBA.Rect.Min.Y)*refRGBA.Stride + (rb.Min.X-refRGBA.Rect.Min.X)*4
		if srcOff < 0 || srcOff > len(srcRGBA.Pix)-w4 || refOff < 0 || refOff > len(refRGBA.Pix)-w4 {
			return false
		}
		if !bytes.Equal(srcRGBA.Pix[srcOff:srcOff+w4], refRGBA.Pix[refOff:refOff+w4]) {
			return false
		}
	}
	return true
}

func translateRect(r image.Rectangle, fromMin, toMin image.Point) image.Rectangle {
	delta := toMin.Sub(fromMin)
	return r.Add(delta)
}

// PixelFound scans img (which was captured for rect) for the first pixel
// whose colour is within tolerance of target. Returns the absolute screen
// coordinate and true if found.
func PixelFound(img image.Image, rect image.Rectangle, target color.RGBA, tolerance int) (image.Point, bool) {
	scanBounds, err := searchImageBounds(img, rect)
	if err != nil {
		return image.Point{}, false
	}
	return pixelFoundInBounds(context.Background(), img, scanBounds, rect, target, tolerance)
}

func pixelFoundInBounds(ctx context.Context, img image.Image, scanBounds, rect image.Rectangle, target color.RGBA, tolerance int) (image.Point, bool) {
	pointOrigin := rect.Min
	if rect.Empty() {
		pointOrigin = scanBounds.Min
	}

	// Fast path: read directly from Pix for *image.RGBA, avoiding per-pixel
	// At() calls and colour model conversion.
	if rgba, ok := img.(*image.RGBA); ok {
		return scanPackedPixels(ctx, rgba.Pix, rgba.Rect, scanBounds, rgba.Stride, pointOrigin, target, tolerance, false)
	}

	// NRGBA is the native layout returned by several screenshot backends.
	// Scan its Pix buffer directly; calling At and converting through
	// color.RGBAModel allocates for every pixel.
	if nrgba, ok := img.(*image.NRGBA); ok {
		return scanPackedPixels(ctx, nrgba.Pix, nrgba.Rect, scanBounds, nrgba.Stride, pointOrigin, target, tolerance, true)
	}

	// Read premultiplied channels directly to avoid boxing an 8-bit colour.
	for y := scanBounds.Min.Y; y < scanBounds.Max.Y; y++ {
		for x := scanBounds.Min.X; x < scanBounds.Max.X; x++ {
			if pixelScanCanceled(ctx, x-scanBounds.Min.X) {
				return image.Point{}, false
			}
			r, g, b, _ := img.At(x, y).RGBA()
			c := color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8)}
			if colorClose(c, target, tolerance) {
				return image.Pt(pointOrigin.X+(x-scanBounds.Min.X), pointOrigin.Y+(y-scanBounds.Min.Y)), true
			}
		}
	}
	return image.Point{}, false
}

func scanPackedPixels(
	ctx context.Context,
	pix []byte,
	imageBounds image.Rectangle,
	bounds image.Rectangle,
	stride int,
	pointOrigin image.Point,
	target color.RGBA,
	tolerance int,
	straightAlpha bool,
) (image.Point, bool) {
	minRequired, ok := packedBufferSize(imageBounds, stride)
	if !ok || len(pix) < minRequired {
		return image.Point{}, false
	}
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		off := (y-imageBounds.Min.Y)*stride + (bounds.Min.X-imageBounds.Min.X)*4
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if pixelScanCanceled(ctx, x-bounds.Min.X) {
				return image.Point{}, false
			}
			alpha := pix[off+3] // eliminate bounds check
			r, g, b := pix[off], pix[off+1], pix[off+2]
			if straightAlpha && alpha != 255 {
				// NRGBA stores straight-alpha bytes, while the public target
				// and generic image path compare premultiplied color.RGBA.
				r16, g16, b16, _ := (color.NRGBA{R: r, G: g, B: b, A: alpha}).RGBA()
				r, g, b = uint8(r16>>8), uint8(g16>>8), uint8(b16>>8)
			}
			if (tolerance == 0 &&
				r == target.R && g == target.G && b == target.B) ||
				(tolerance != 0 && colorClose(color.RGBA{R: r, G: g, B: b}, target, tolerance)) {
				return image.Pt(pointOrigin.X+(x-bounds.Min.X), pointOrigin.Y+(y-bounds.Min.Y)), true
			}
			off += 4
		}
	}
	return image.Point{}, false
}

func packedRowBytes(width int) (int, bool) {
	if width <= 0 || width > int(^uint(0)>>1)/4 {
		return 0, false
	}
	return width * 4, true
}

func packedBufferSize(bounds image.Rectangle, stride int) (int, bool) {
	if bounds.Empty() || stride < 0 {
		return 0, false
	}
	rowBytes, ok := packedRowBytes(bounds.Dx())
	if !ok || stride < rowBytes {
		return 0, false
	}
	rows := bounds.Dy()
	if rows <= 0 || rows-1 > (int(^uint(0)>>1)-rowBytes)/stride {
		return 0, false
	}
	return (rows-1)*stride + rowBytes, true
}

// FindColor scans rect for the first pixel whose colour is within tolerance of
// target. A backend that verifies capture geometry maps the match into desktop
// coordinates. With an empty rect the result uses the full image's coordinates.
// Tolerance is applied per channel: |r-r'| ≤ tol && |g-g'| ≤ tol && |b-b'| ≤ tol.
//
//nolint:gocyclo // Keep the exact and tolerance scan paths with bounds validation in the measured search routine.
func FindColor(ctx context.Context, sc Screenshotter, rect image.Rectangle, target color.RGBA, tolerance int) (image.Point, error) { //nolint:revive // exported API name is intentional
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return image.Point{}, err
	}
	if err := contextErr(ctx); err != nil {
		return image.Point{}, err
	}
	if tolerance < 0 || tolerance > 255 {
		return image.Point{}, fmt.Errorf("find: invalid tolerance %d (want 0..255)", tolerance)
	}
	if native, ok := sc.(interface {
		FindExactColor(context.Context, image.Rectangle, color.RGBA) (image.Point, bool, error)
	}); ok && tolerance == 0 && !rect.Empty() {
		p, found, err := native.FindExactColor(ctx, rect, target)
		if err != nil {
			return image.Point{}, fmt.Errorf("find: find-color: %w", err)
		}
		return checkedColorResult(ctx, p, found, target, tolerance)
	}
	if tolerance > 0 && !rect.Empty() {
		if native, ok := sc.(interface {
			FindTolerantColor(context.Context, image.Rectangle, color.RGBA, int) (image.Point, bool, error)
		}); ok {
			p, found, err := native.FindTolerantColor(ctx, rect, target, tolerance)
			if err != nil {
				return image.Point{}, fmt.Errorf("find: find-color: %w", err)
			}
			return checkedColorResult(ctx, p, found, target, tolerance)
		}
	}
	img, scanBounds, scale, err := grabPixelRegion(ctx, sc, rect)
	if err != nil {
		return image.Point{}, fmt.Errorf("find: find-color: %w", err)
	}
	if err := contextErr(ctx); err != nil {
		return image.Point{}, err
	}
	p, ok := pixelFoundInBounds(ctx, img, scanBounds, image.Rectangle{}, target, tolerance)
	if ok && !rect.Empty() {
		offset := p.Sub(scanBounds.Min)
		p = rect.Min.Add(image.Pt(offset.X/scale, offset.Y/scale))
	}
	return checkedColorResult(ctx, p, ok, target, tolerance)
}

func checkedColorResult(ctx context.Context, p image.Point, found bool, target color.RGBA, tolerance int) (image.Point, error) {
	if err := contextErr(ctx); err != nil {
		return image.Point{}, err
	}
	if found {
		return p, nil
	}
	return image.Point{}, fmt.Errorf("%w: colour #%02x%02x%02x (tolerance=%d)", ErrNotFound, target.R, target.G, target.B, tolerance)
}

func grabPixelRegion(ctx context.Context, sc Screenshotter, rect image.Rectangle) (image.Image, image.Rectangle, int, error) {
	if verified, ok := sc.(VerifiedTemplateScreenshotter); ok && !rect.Empty() {
		capture, err := captureSample(ctx, rect, verified.GrabVerified)
		if err != nil {
			return nil, image.Rectangle{}, 0, err
		}
		if geometryErr := capture.ValidateRegion(rect); geometryErr != nil {
			return nil, image.Rectangle{}, 0, geometryErr
		}
		bounds, err := searchImageBounds(capture.Image, image.Rectangle{})
		return capture.Image, bounds, capture.PixelScale, err
	}
	img, err := captureSample(ctx, rect, sc.Grab)
	if err != nil {
		return nil, image.Rectangle{}, 0, err
	}
	bounds, err := searchImageBounds(img, rect)
	return img, bounds, 1, err
}

func colorClose(a, b color.RGBA, tol int) bool {
	return abs(int(a.R)-int(b.R)) <= tol &&
		abs(int(a.G)-int(b.G)) <= tol &&
		abs(int(a.B)-int(b.B)) <= tol
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// WaitForLocate polls searchArea every poll interval until reference is found
// via exact pixel matching, or ctx expires. Returns the absolute rectangle
// where the reference was located.
func WaitForLocate(ctx context.Context, sc Screenshotter, searchArea image.Rectangle, reference image.Image, pollDur time.Duration) (image.Rectangle, error) {
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return image.Rectangle{}, err
	}
	var foundRect image.Rectangle
	_, err := poll(ctx, pollDur, 0, func(attempt int) (bool, uint32, error) {
		r, err := LocateExact(ctx, sc, searchArea, reference)
		if err == nil {
			foundRect = r
			return true, 0, nil
		}
		if errors.Is(err, ErrNotFound) {
			return false, 0, nil
		}
		return false, 0, err
	})
	if err != nil {
		if ctx.Err() != nil {
			return image.Rectangle{}, fmt.Errorf("find: timeout waiting to locate reference image: %w", ctx.Err())
		}
		return image.Rectangle{}, err
	}
	return foundRect, nil
}

// regionImage retains a generic capture's color model and pixel precision
// when the provider returns a larger image without SubImage support.
type regionImage struct {
	image.Image
	rect image.Rectangle
}

func (r regionImage) Bounds() image.Rectangle { return r.rect }

func (r regionImage) At(x, y int) color.Color {
	if !image.Pt(x, y).In(r.rect) {
		return color.Transparent
	}
	return r.Image.At(x, y)
}

// WaitForFn polls rect every poll interval until fn returns true for the
// grabbed image, or ctx expires. fn receives ctx and the requested image region
// each iteration so it can respect cancellation and inspect the image with
// any predicate (brightness, color presence, histogram, etc.).
func WaitForFn(ctx context.Context, sc Screenshotter, rect image.Rectangle, fn func(context.Context, image.Image) bool, pollDur time.Duration) (image.Image, error) {
	ctx = contextutil.Default(ctx)
	if err := checkAvailable(sc); err != nil {
		return nil, err
	}
	if fn == nil {
		return nil, fmt.Errorf("find: WaitForFn: nil predicate")
	}
	var foundImg image.Image
	predicateCtx, _ := contextutil.UnwrapScreenWait(ctx)
	_, err := poll(ctx, pollDur, 0, func(attempt int) (bool, uint32, error) {
		img, bounds, _, err := grabPixelRegion(ctx, sc, rect)
		if err != nil {
			return false, 0, err
		}
		if bounds != img.Bounds() {
			if sub, ok := img.(interface {
				SubImage(image.Rectangle) image.Image
			}); ok {
				img = sub.SubImage(bounds)
			} else {
				img = regionImage{Image: img, rect: bounds}
			}
		}
		if err := ctx.Err(); err != nil {
			return false, 0, err
		}
		if fn(predicateCtx, img) {
			foundImg = img
			return true, 0, nil
		}
		return false, 0, nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("find: WaitForFn timeout: predicate never satisfied for rect %v: %w", rect, ctx.Err())
		}
		return nil, err
	}
	return foundImg, nil
}
