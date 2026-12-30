package screen

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/swayipc"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"golang.org/x/sys/unix"
)

var errNoSwayMapping = errors.New("screen/wlr: no Sway IPC output mapping")
var errSwayRegionCoverage = fmt.Errorf("no single active output covers the region: %w", find.ErrUnverifiedCaptureGeometry)
var errSwayDesktopLayout = fmt.Errorf("screen/wlr: whole-desktop capture requires exactly one output or a rectangular Sway layout with a shared integer scale: %w", capability.ErrUnsupported)
var errSwayCompositeRegion = fmt.Errorf("screen/wlr: Sway region must have complete, nonoverlapping coverage at one integer scale: %w", find.ErrUnverifiedCaptureGeometry)

// Typical output snapshots fit in this buffer. Larger replies keep the same
// protocol limit and use an exact-size buffer without growing the pool.
const swayOutputReplyBufferSize = 4096

var swayOutputReplyBuffers sync.Pool

func (b *WlrScreencopyBackend) swayCaptureSocket(conn *wl.Context) string {
	if b.swaySocket != "" {
		return b.swaySocket
	}
	return discoverSwaySocket(conn, b.sock)
}

func discoverSwaySocket(conn *wl.Context, waylandSocket string) string {
	pid, err := conn.PeerPID()
	if err != nil || waylandSocket == "" {
		return ""
	}
	path := filepath.Join(filepath.Dir(waylandSocket), fmt.Sprintf("sway-ipc.%d.%d.sock", os.Getuid(), pid))
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		return path
	}
	return ""
}

type swayCaptureOutput struct {
	SessionID   string `json:"-"`
	Name        string
	Active      bool
	Focused     bool
	Scale       float64
	Transform   string
	Rect        struct{ X, Y, Width, Height int32 }
	CurrentMode struct {
		Width, Height int32
	} `json:"current_mode"`
}

func (o swayCaptureOutput) desktopRect() image.Rectangle {
	return image.Rectangle{Min: image.Pt(int(o.Rect.X), int(o.Rect.Y)),
		Max: image.Pt(int(int64(o.Rect.X)+int64(o.Rect.Width)), int(int64(o.Rect.Y)+int64(o.Rect.Height)))}
}

func readSwayOutputs(ctx context.Context, conn *wl.Context, sock string) ([]swayCaptureOutput, error) {
	outputs, err := readSwayOutputSnapshot(ctx, conn, sock)
	// Focus selects a source at startup. It is not part of the layout
	// compared at each frame or before dispatch.
	for i := range outputs {
		outputs[i].Focused = false
	}
	return outputs, err
}

func readSwayOutputSnapshot(ctx context.Context, conn *wl.Context, sock string) ([]swayCaptureOutput, error) {
	pid, err := conn.PeerPID()
	if err != nil {
		return nil, err
	}
	bounded, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	outputs, err := readSwayOutputsForPeer(bounded, sock, pid)
	// Cancellation closes the IPC socket and can surface as a transport error.
	if cancelErr := contextutil.ErrorWithCause(bounded); cancelErr != nil {
		return nil, cancelErr
	}
	return outputs, err
}

func readSwayOutputsForPeer(ctx context.Context, sock string, pid uint32) ([]swayCaptureOutput, error) {
	var dialer net.Dialer
	ipc, err := dialer.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, err
	}
	defer ipc.Close()
	stop := context.AfterFunc(ctx, func() { _ = ipc.Close() })
	defer stop()
	socket, ok := ipc.(*net.UnixConn)
	if !ok {
		return nil, find.ErrUnverifiedCaptureGeometry
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return nil, err
	}
	var peer *unix.Ucred
	if peerErr := raw.Control(func(fd uintptr) {
		peer, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); peerErr != nil {
		return nil, peerErr
	}
	if peer == nil || peer.Pid <= 0 || uint32(peer.Pid) != pid {
		return nil, fmt.Errorf("screen/wlr: Sway IPC and capture have different peers: %w", find.ErrUnverifiedCaptureGeometry)
	}
	outputs, err := querySwayOutputs(ipc)
	if err != nil {
		return nil, err
	}
	session := swayipc.SessionID(pid)
	if session == "" {
		return nil, fmt.Errorf("screen/wlr: missing Sway compositor identity: %w", find.ErrUnverifiedCaptureGeometry)
	}
	for i := range outputs {
		outputs[i].SessionID = session
	}
	return outputs, nil
}

func querySwayOutputs(ipc net.Conn) ([]swayCaptureOutput, error) {
	const getOutputs = 3
	var header [14]byte
	copy(header[:], "i3-ipc")
	binary.LittleEndian.PutUint32(header[10:], getOutputs)
	if count, err := ipc.Write(header[:]); err != nil || count != len(header) {
		if err == nil {
			err = io.ErrShortWrite
		}
		return nil, err
	}
	if _, err := io.ReadFull(ipc, header[:]); err != nil {
		return nil, err
	}
	length := binary.LittleEndian.Uint32(header[6:])
	if string(header[:6]) != "i3-ipc" || binary.LittleEndian.Uint32(header[10:]) != getOutputs || length == 0 || length > 1<<20 {
		return nil, fmt.Errorf("screen/wlr: invalid Sway output reply: %w", find.ErrUnverifiedCaptureGeometry)
	}
	var body []byte
	if length <= swayOutputReplyBufferSize {
		buffer, ok := swayOutputReplyBuffers.Get().(*[swayOutputReplyBufferSize]byte)
		if !ok {
			buffer = new([swayOutputReplyBufferSize]byte)
		}
		defer swayOutputReplyBuffers.Put(buffer)
		body = buffer[:length]
	} else {
		body = make([]byte, length)
	}
	if _, err := io.ReadFull(ipc, body); err != nil {
		return nil, err
	}
	var outputs []swayCaptureOutput
	if err := json.Unmarshal(body, &outputs); err != nil {
		return nil, err
	}
	return activeSwayCaptureOutputs(outputs)
}

func activeSwayCaptureOutputs(outputs []swayCaptureOutput) ([]swayCaptureOutput, error) {
	outputs = slices.DeleteFunc(outputs, func(output swayCaptureOutput) bool { return !output.Active })
	slices.SortFunc(outputs, func(a, b swayCaptureOutput) int { return strings.Compare(a.Name, b.Name) })
	for i, output := range outputs {
		if output.Name == "" || (i > 0 && outputs[i-1].Name == output.Name) || output.desktopRect().Empty() {
			return nil, fmt.Errorf("screen/wlr: invalid or ambiguous Sway output %q: %w", output.Name, find.ErrUnverifiedCaptureGeometry)
		}
	}
	return outputs, nil
}

func selectSwayCaptureOutput(outputs []swayCaptureOutput, region image.Rectangle) (swayCaptureOutput, error) {
	if region.Empty() && len(outputs) == 1 {
		return outputs[0], nil
	}
	var selected swayCaptureOutput
	for _, output := range outputs {
		bounds := output.desktopRect()
		if !region.Overlaps(bounds) {
			continue
		}
		if !region.In(bounds) || selected.Active {
			return swayCaptureOutput{}, fmt.Errorf("screen/wlr: region %v overlaps output boundaries or multiple outputs: %w", region, errSwayRegionCoverage)
		}
		selected = output
	}
	if !selected.Active {
		return selected, fmt.Errorf("screen/wlr: region %v is not on a single active output: %w", region, errSwayRegionCoverage)
	}
	return selected, nil
}

type swayLayoutTarget struct {
	output        swayCaptureOutput
	layout        []swayCaptureOutput
	outputVersion uint64
}

func (g *wlrCaptureGeometry) selectSwayOutput() (swayCaptureOutput, error) {
	if g.layoutTarget == nil {
		return selectSwayCaptureOutput(g.swayLayout, g.requested)
	}
	target := g.layoutTarget
	if err := target.checkLayout(g.swayLayout, g.outputVersion); err != nil {
		return swayCaptureOutput{}, err
	}
	if !g.requested.In(target.output.desktopRect()) {
		return swayCaptureOutput{}, fmt.Errorf("screen/wlr: capture region exceeds selected Sway output: %w", find.ErrUnverifiedCaptureGeometry)
	}
	// Individual points already have unique coverage. Overlap elsewhere in
	// this batch's rectangle does not make the requested samples ambiguous.
	return target.output, nil
}

func (s swayLayoutTarget) checkLayout(layout []swayCaptureOutput, outputVersion uint64) error {
	if s.outputVersion != outputVersion || !slices.Equal(s.layout, layout) {
		return fmt.Errorf("screen/wlr: Sway layout changed during capture: %w", find.ErrUnverifiedCaptureGeometry)
	}
	return nil
}

func (b *WlrScreencopyBackend) captureSwayDesktop(ctx context.Context) (Capture, error) {
	ctx = contextutil.Default(ctx)
	var target swayLayoutTarget
	err := b.withWlrContextContext(ctx, func(conn *wl.Context, operationCtx context.Context) error {
		socket := b.swayCaptureSocket(conn)
		if socket == "" {
			return errWlrSingleOutput
		}
		if err := conn.RoundTripContext(operationCtx); err != nil {
			return err
		}
		var err error
		target.layout, err = readSwayOutputs(operationCtx, conn, socket)
		target.outputVersion = b.desktop.outputInventory
		return err
	})
	if err != nil {
		return Capture{}, err
	}
	return composeSwayCapture(ctx, target, image.Rectangle{}, b.captureMappedFrame)
}

func (b *WlrScreencopyBackend) captureSwayRegion(ctx context.Context, geometry *wlrCaptureGeometry) (Capture, error) {
	target := swayLayoutTarget{layout: geometry.swayLayout, outputVersion: geometry.outputVersion}
	return composeSwayCapture(ctx, target, geometry.requested, b.captureMappedFrame)
}

// Each output contributes a separate frame. Placement is verified against
// the same layout throughout the capture, without promising a common instant.
func composeSwayCapture(ctx context.Context, target swayLayoutTarget, region image.Rectangle, capture func(context.Context, *wlrCaptureGeometry) (Capture, error)) (Capture, error) {
	bounds, scale, err := swayCompositeBounds(target.layout, region)
	if err != nil {
		return Capture{}, err
	}
	if err := ctx.Err(); err != nil {
		return Capture{}, err
	}
	imageBounds := image.Rectangle{Max: bounds.Size().Mul(scale)}
	composite := image.NewRGBA(imageBounds)
	var generation uint64
	for _, output := range target.layout {
		outputBounds := output.desktopRect()
		part := outputBounds.Intersect(bounds)
		if part.Empty() {
			continue
		}
		target.output = output
		// Use the full output for the pinned layout. A native region with
		// unexpected dimensions needs a fresh connection to retry.
		geometry := wlrCaptureGeometry{provenance: true, requested: outputBounds, layoutTarget: &target}
		frame, err := capture(ctx, &geometry)
		if err != nil {
			return Capture{}, err
		}
		if frame.ScreenRect != part {
			frame, err = frame.CropDesktop(part)
			if err != nil {
				return Capture{}, err
			}
		}
		placement := part.Sub(bounds.Min)
		destination := image.Rectangle{Min: placement.Min.Mul(scale), Max: placement.Max.Mul(scale)}
		if frame.Image == nil || frame.Image.Bounds().Size() != destination.Size() || (generation != 0 && generation != geometry.generation) {
			return Capture{}, fmt.Errorf("screen/wlr: Sway desktop changed between output frames: %w", find.ErrUnverifiedCaptureGeometry)
		}
		generation = geometry.generation
		draw.Draw(composite, destination, frame.Image, frame.Image.Bounds().Min, draw.Src)
	}
	if err := ctx.Err(); err != nil {
		return Capture{}, err
	}
	return captureWithProvenance(composite, CaptureProvenance{
		DesktopRect: bounds, CoordinateSpace: "wayland-logical", SessionID: target.layout[0].SessionID,
		Generation: generation, FrameID: captureFrameSequence.Add(1),
		SourceDesktop: bounds, SourceFrame: imageBounds, SourcePixels: imageBounds,
		SourceScaleX: float64(scale), SourceScaleY: float64(scale),
	})
}

func swayCompositeBounds(layout []swayCaptureOutput, region image.Rectangle) (image.Rectangle, int, error) {
	layoutErr := errSwayCompositeRegion
	if region == (image.Rectangle{}) {
		if len(layout) < 2 {
			return image.Rectangle{}, 0, errWlrSingleOutput
		}
		layoutErr = errSwayDesktopLayout
		for _, output := range layout {
			region = region.Union(output.desktopRect())
		}
	}
	if !boundedRect(region) {
		return image.Rectangle{}, 0, layoutErr
	}
	scale := swayCoverageScale(layout, region)
	if scale == 0 || !validCaptureDimensions(uint64(region.Dx())*uint64(scale), uint64(region.Dy())*uint64(scale)) {
		return image.Rectangle{}, 0, layoutErr
	}
	return region, scale, nil
}

// The region is covered exactly when the disjoint intersections add up to
// its area. Outputs outside the region contribute neither coverage nor scale.
func swayCoverageScale(layout []swayCaptureOutput, region image.Rectangle) int {
	var scale float64
	var area int64
	for i, output := range layout {
		rect := output.desktopRect().Intersect(region)
		if rect.Empty() {
			continue
		}
		if scale == 0 {
			scale = output.Scale
			if scale < 1 || scale > maxCaptureAxis || scale != math.Trunc(scale) {
				return 0
			}
		}
		if output.Scale != scale {
			return 0
		}
		for _, previous := range layout[:i] {
			if rect.Overlaps(previous.desktopRect()) {
				return 0
			}
		}
		area += int64(rect.Dx()) * int64(rect.Dy())
	}
	if area != int64(region.Dx())*int64(region.Dy()) {
		return 0
	}
	return int(scale)
}

func sampleSwayOutputPoints(ctx context.Context, rect image.Rectangle, points []image.Point, initial wlrCaptureGeometry,
	sample func(context.Context, image.Rectangle, []image.Point, *wlrCaptureGeometry) ([]color.RGBA, error),
) ([]color.RGBA, error) {
	type outputPoints struct {
		bounds  image.Rectangle
		points  []image.Point
		indices []int
	}
	layout := initial.swayLayout
	batches := make(map[string]*outputPoints)
	for i, point := range points {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !point.In(rect) {
			return nil, fmt.Errorf("%w: Wlr point %v is outside capture region %v", find.ErrUnverifiedCaptureGeometry, point, rect)
		}
		pixel := image.Rectangle{Min: point, Max: point.Add(image.Pt(1, 1))}
		output, err := selectSwayCaptureOutput(layout, pixel)
		if err != nil {
			return nil, err
		}
		batch := batches[output.Name]
		if batch == nil {
			batch = &outputPoints{}
			batches[output.Name] = batch
		}
		batch.bounds = batch.bounds.Union(pixel)
		batch.points = append(batch.points, point)
		batch.indices = append(batch.indices, i)
	}
	result := make([]color.RGBA, len(points))
	var generation uint64
	for _, output := range layout {
		batch := batches[output.Name]
		if batch == nil {
			continue
		}
		geometry := wlrCaptureGeometry{layoutTarget: &swayLayoutTarget{output: output, layout: layout, outputVersion: initial.outputVersion}}
		colors, err := sample(ctx, batch.bounds, batch.points, &geometry)
		if err != nil {
			return nil, err
		}
		if generation != 0 && geometry.generation != generation {
			return nil, fmt.Errorf("screen/wlr: Sway layout changed between output samples: %w", find.ErrUnverifiedCaptureGeometry)
		}
		generation = geometry.generation
		for i, index := range batch.indices {
			result[index] = colors[i]
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func directSwayRegion(rect image.Rectangle, desktop *wlrDesktopGeometry, output swayCaptureOutput) (image.Rectangle, uint32) {
	bounds := output.desktopRect()
	if output.Transform != "normal" || bounds.Min != desktop.position || bounds.Size() != desktop.size || bounds.Empty() {
		return image.Rectangle{}, 0
	}
	mode := image.Pt(int(output.CurrentMode.Width), int(output.CurrentMode.Height))
	scale := mode.X / bounds.Dx()
	if scale <= 0 || float64(scale) != output.Scale {
		return image.Rectangle{}, 0
	}
	return desktop.directRegion(rect, mode, uint32(scale))
}

// Bind alternate output proxies only for mapped captures on a secondary
// output. Legacy captures continue to use the cached primary proxy.
//
//nolint:gocyclo // The proxy bindings and failure cleanup belong to the same operation.
func (b *WlrScreencopyBackend) bindSwayCaptureOutput(ctx context.Context, conn *wl.Context, name string,
	cleanup func() context.Context,
) (*wlRawProxy, *wlrDesktopGeometry, func(), error) {
	if len(b.desktop.outputs) > 32 {
		return nil, nil, nil, fmt.Errorf("screen/wlr: output inventory exceeds binding limit: %w", find.ErrUnverifiedCaptureGeometry)
	}
	type binding struct {
		proxy   *wlRawProxy
		desktop *wlrDesktopGeometry
	}
	var bindings []binding
	var manager, xdgOutput *wlRawProxy
	release := func() { //nolint:contextcheck // Release uses the caller's bounded cleanup context even after capture cancellation.
		for _, proxy := range []*wlRawProxy{xdgOutput, manager} {
			if proxy != nil {
				_ = sendWaylandRequest(cleanup(), conn, proxy.ID(), 0, nil)
				conn.Unregister(proxy)
			}
		}
		for _, entry := range bindings {
			_ = sendWaylandRequest(cleanup(), conn, entry.proxy.ID(), 0, nil) // wl_output.release
			conn.Unregister(entry.proxy)
		}
	}
	selected, err := func() (binding, error) { //nolint:gocyclo // The protocol must establish a unique named output and bind its geometry.
		for global, version := range b.desktop.outputVersions {
			if global == b.desktop.selected || version < 4 {
				continue
			}
			desktop := &wlrDesktopGeometry{selected: global}
			proxy := &wlRawProxy{dispatchFn: func(op uint32, _ int, data []byte) {
				desktop.version++
				if op == 4 {
					desktop.name = wlrOutputName(data)
				}
			}}
			conn.Register(proxy)
			if err := b.desktop.registry.BindContext(ctx, global, "wl_output", 4, proxy.ID()); err != nil {
				conn.Unregister(proxy)
				return binding{}, err
			}
			bindings = append(bindings, binding{proxy, desktop})
		}
		if err := conn.RoundTripContext(ctx); err != nil {
			return binding{}, err
		}
		var selected binding
		for _, entry := range bindings {
			if entry.desktop.name != name {
				continue
			}
			if _, live := b.desktop.outputs[entry.desktop.selected]; !live || selected.proxy != nil {
				return binding{}, find.ErrUnverifiedCaptureGeometry
			}
			selected = entry
		}
		if selected.proxy == nil || b.desktop.manager == 0 {
			return binding{}, find.ErrUnverifiedCaptureGeometry
		}
		manager = &wlRawProxy{}
		conn.Register(manager)
		if err := b.desktop.registry.BindContext(ctx, b.desktop.manager, "zxdg_output_manager_v1", 1, manager.ID()); err != nil {
			conn.Unregister(manager)
			manager = nil
			return binding{}, err
		}
		xdgOutput = &wlRawProxy{dispatchFn: selected.desktop.applyEvent}
		conn.Register(xdgOutput)
		if err := sendWaylandRequest(ctx, conn, manager.ID(), 1, wlUint32Payload(xdgOutput.ID(), selected.proxy.ID())); err != nil {
			conn.Unregister(xdgOutput)
			xdgOutput = nil
			return binding{}, err
		}
		return selected, conn.RoundTripContext(ctx)
	}()
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	return selected.proxy, selected.desktop, release, nil
}

//nolint:gocyclo // Compare the wire raster, compositor layout and connection snapshot before publishing.
func (b *WlrScreencopyBackend) finishSwayCapture(ctx context.Context, conn *wl.Context, desktop *wlrDesktopGeometry, geometry *wlrCaptureGeometry,
	version uint64, pixels []byte, bi bufInfo, yInverted bool, use func([]byte, bufInfo) error,
) error {
	layout, err := readSwayOutputs(ctx, conn, geometry.swaySocket)
	if err != nil {
		return err
	}
	if geometry.layoutTarget != nil {
		if layoutErr := geometry.layoutTarget.checkLayout(layout, b.desktop.outputInventory); layoutErr != nil {
			return layoutErr
		}
	}
	after := geometry.swayOutput
	rect := after.desktopRect()
	width, height := after.CurrentMode.Width, after.CurrentMode.Height
	switch after.Transform {
	case "90", "270", "flipped-90", "flipped-270":
		width, height = height, width
	case "normal", "180", "flipped", "flipped-180":
	default:
		return fmt.Errorf("screen/wlr: unknown output transform %q: %w", after.Transform, find.ErrUnverifiedCaptureGeometry)
	}
	wantWidth, wantHeight := uint32(after.CurrentMode.Width), uint32(after.CurrentMode.Height)
	if !geometry.region.Empty() {
		wantWidth = uint32(geometry.region.Dx()) * geometry.regionScale
		wantHeight = uint32(geometry.region.Dy()) * geometry.regionScale
	}
	_, live := b.desktop.outputs[desktop.selected]
	if !slices.Equal(layout, geometry.swayLayout) || !live || !desktop.hasPosition || desktop.version != version || yInverted ||
		rect.Min != desktop.position || rect.Size() != desktop.size || width <= 0 || height <= 0 ||
		wantWidth != bi.width || wantHeight != bi.height ||
		!validSourceAxis(rect.Dx(), int(width), after.Scale) || !validSourceAxis(rect.Dy(), int(height), after.Scale) {
		return fmt.Errorf("screen/wlr: Sway frame %dx%d does not match %dx%d output %q at scale %g, logical bounds %v: %w",
			bi.width, bi.height, wantWidth, wantHeight, after.Name, after.Scale, rect, find.ErrUnverifiedCaptureGeometry)
	}
	if !slices.Equal(layout, b.swayLayout) {
		b.swayGeneration++
		b.swayLayout = layout
	}
	geometry.outputRect, geometry.generation = rect, b.swayGeneration
	return use(pixels, bi)
}

// Sway screencopy reads the framebuffer in mode orientation. Normalize it to
// desktop orientation before cropping or publishing any mapped pixels.
func decodeSwayOutput(ctx context.Context, pixels []byte, bi bufInfo, transform string, buffer *[]byte) (image.Image, error) {
	if transform == "" || transform == "normal" {
		return decodeBGRAInto(pixels, int(bi.width), int(bi.height), int(bi.stride), buffer), nil
	}
	data, oriented, err := orientSwayPixels(ctx, pixels, bi, transform, buffer, true)
	if err != nil {
		return nil, err
	}
	return &image.RGBA{Pix: data, Stride: int(oriented.stride), Rect: image.Rect(0, 0, int(oriented.width), int(oriented.height))}, nil
}

// orientSwayPixels normalizes transformed BGRA pixels, optionally converting
// them to RGBA for image callers.
func orientSwayPixels(ctx context.Context, pixels []byte, bi bufInfo, transform string, buffer *[]byte, rgba bool) ([]byte, bufInfo, error) {
	w, h := int(bi.width), int(bi.height)
	dstW, dstH := w, h
	switch transform {
	case "90", "270", "flipped-90", "flipped-270":
		dstW, dstH = h, w
	}
	img := checkoutRGBA(image.Rect(0, 0, dstW, dstH), dstW*4, buffer)
	start, xstep, ystep := 0, 4, img.Stride
	switch transform {
	case "90":
		start, xstep, ystep = (dstH-1)*img.Stride, -img.Stride, 4
	case "180":
		start, xstep, ystep = len(img.Pix)-4, -4, -img.Stride
	case "270":
		start, xstep, ystep = (dstW-1)*4, img.Stride, -4
	case "flipped":
		start, xstep = (dstW-1)*4, -4
	case "flipped-90":
		start, xstep, ystep = len(img.Pix)-4, -img.Stride, -4
	case "flipped-180":
		start, ystep = (dstH-1)*img.Stride, -img.Stride
	case "flipped-270":
		xstep, ystep = img.Stride, 4
	default:
		return nil, bufInfo{}, find.ErrUnverifiedCaptureGeometry
	}
	first, last := 0, 2
	if rgba {
		first, last = last, first
	}
	for y := range h {
		if err := ctx.Err(); err != nil {
			return nil, bufInfo{}, err
		}
		row := pixels[y*int(bi.stride):][:w*4]
		for x := range w {
			src := row[x*4:][:4]
			dst := img.Pix[start+y*ystep+x*xstep:][:4]
			dst[0], dst[1], dst[2], dst[3] = src[first], src[1], src[last], 255
		}
	}
	return img.Pix, bufInfo{width: uint32(dstW), height: uint32(dstH), stride: uint32(img.Stride)}, nil
}
