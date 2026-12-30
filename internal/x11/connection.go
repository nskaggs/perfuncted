package x11

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/composite"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/randr"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/render"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/res"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xtest"
)

// Connection abstracts the minimal xgb/xproto/xtest surface used by backends.
// Methods return cookie interfaces defined in cookies.go so tests can mock them.
type Connection interface {
	Close()
	Sync()
	SyncContext(context.Context) error
	DefaultScreen() *xproto.ScreenInfo
	KeyboardRange() (xproto.Keycode, xproto.Keycode, bool)
	InitRandR() error
	GetScreenResourcesCurrent(Window xproto.Window) RandRScreenResourcesCookie
	GetOutputInfo(Output randr.Output, ConfigTimestamp xproto.Timestamp) RandROutputInfoCookie
	GetCrtcInfo(Crtc randr.Crtc, ConfigTimestamp xproto.Timestamp) RandRCrtcInfoCookie
	GetOutputPrimary(Window xproto.Window) RandROutputPrimaryCookie

	InternAtom(OnlyIfExists bool, NameLen uint16, Name string) InternAtomCookie
	GetProperty(Delete bool, Window xproto.Window, Property, Type xproto.Atom, LongOffset, LongLength uint32) GetPropertyCookie
	GetGeometry(Drawable xproto.Drawable) GetGeometryCookie
	TranslateCoordinates(SrcWindow, DstWindow xproto.Window, SrcX, SrcY int16) TranslateCoordinatesCookie
	QueryTree(Window xproto.Window) QueryTreeCookie
	GetWindowAttributes(Window xproto.Window) GetWindowAttributesCookie
	QueryPointer(Window xproto.Window) QueryPointerCookie
	SendEventChecked(Propagate bool, Destination xproto.Window, EventMask uint32, Event string) SendEventCookie
	SendClientMessage32(destination, window xproto.Window, eventMask uint32, messageType xproto.Atom, data [5]uint32) error
	MapWindowChecked(Window xproto.Window) MapWindowCookie
	ConfigureWindowChecked(Window xproto.Window, ValueMask uint16, ValueList []uint32) ConfigureWindowCookie
	NewID() (uint32, error)
	GetImage(Format byte, Drawable xproto.Drawable, X, Y int16, Width, Height uint16, PlaneMask uint32) GetImageCookie
	FreePixmap(Pixmap xproto.Pixmap) FreePixmapCookie
	InitComposite() error
	NameWindowPixmap(Window xproto.Window, Pixmap xproto.Pixmap) NameWindowPixmapCookie

	// Keyboard / XTest helpers used by input/xtest.go
	GetKeyboardMapping(first xproto.Keycode, count byte) GetKeyboardMappingCookie
	FakeInputChecked(eventType byte, detail byte, time uint32, window xproto.Window, x, y int16, device byte) XTestFakeInputCookie
	InitXTest() error
}

// XgbConnection implements Connection using github.com/nskaggs/perfuncted/v2/internal/third_party/xgb.
type XgbConnection struct {
	interrupt  func()
	conn       *xgb.Conn
	localPID   func() bool
	xkbChecked bool
	xkbOpcode  byte
}

// LaunchPIDKey requests a single launch attribution during an identity-checked
// window refresh. Keep the result separate from the handle's PID metadata.
type LaunchPIDKey struct{}

// LiveClientPID looks up one local X client, never the wildcard client zero.
func (c *XgbConnection) LiveClientPID(id xproto.Window) int32 {
	if id == 0 || c.localPID == nil || !c.localPID() {
		return 0
	}
	spec := res.ClientIdSpec{Client: uint32(id), Mask: res.ClientIdMaskLocalClientPID}
	reply, err := res.QueryClientIds(c.conn, 1, []res.ClientIdSpec{spec}).Reply()
	if err != nil || reply == nil || len(reply.Ids) != 1 {
		return 0
	}
	client := reply.Ids[0]
	if client.Spec.Mask != spec.Mask || len(client.Value) != 1 || int32(client.Value[0]) <= 0 {
		return 0
	}
	// XRes resolves the client's resource range even after this XID dies.
	if attrs, attrErr := c.GetWindowAttributes(id).Reply(); attrErr != nil || attrs == nil {
		return 0
	}
	return int32(client.Value[0])
}

// SetupTimeout is the maximum connection and initialization budget.
const SetupTimeout = 5 * time.Second

// OpenWithSetup bounds X11 authentication and backend initialization. A
// successful connection belongs to the caller independently of ctx.
func OpenWithSetup(ctx context.Context, displayName string, setup func(*XgbConnection) error) (*XgbConnection, error) {
	return openWithSetup(ctx, displayName, setup, xgb.FullBackend)
}

// OpenReplyOnlyRootWithSetup opens a checked connection for root-only clients.
func OpenReplyOnlyRootWithSetup(ctx context.Context, displayName string, setup func(*XgbConnection) error) (*XgbConnection, error) {
	return openWithSetup(ctx, displayName, setup, xgb.ReplyOnlyRootBackend)
}

// OpenInlineWithSetup opens a private X11 connection with caller-side checked replies.
func OpenInlineWithSetup(ctx context.Context, displayName string, setup func(*XgbConnection) error) (*XgbConnection, error) {
	return openWithSetup(ctx, displayName, setup, xgb.InlineBackend)
}

// OpenInlineRootWithSetup opens a private connection for clients needing only root geometry.
func OpenInlineRootWithSetup(ctx context.Context, displayName string, setup func(*XgbConnection) error) (*XgbConnection, error) {
	return openWithSetup(ctx, displayName, setup, xgb.InlineRootBackend)
}

// ProbeDisplay verifies that the selected X11 display is reachable and has a root window.
func ProbeDisplay(ctx context.Context, display string) probe.Result {
	result := probe.Result{Name: "x11"}
	conn, err := OpenInlineRootWithSetup(ctx, display, func(conn *XgbConnection) error {
		if _, ok := conn.DefaultRootGeometry(); !ok {
			return errors.New("missing default screen")
		}
		return nil
	})
	if err != nil {
		result.Reason = err.Error()
		return result
	}
	conn.Close()
	result.Available = true
	result.Selected = true
	result.Reason = "X11 display connected"
	return result
}

func openWithSetup(ctx context.Context, displayName string, setup func(*XgbConnection) error, mode xgb.BackendMode) (*XgbConnection, error) {
	adapter := new(XgbConnection)
	// Preserve shorter caller deadlines across both connection and setup.
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > SetupTimeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, SetupTimeout)
		defer cancel()
	}
	var bind xgb.AbortBinder
	if mode == xgb.InlineRootBackend {
		bind = adapter.bindSerialAbort
	}
	err := xgb.InitDisplay(ctx, displayName, mode, bind, func(c *xgb.Conn) error {
		adapter.conn = c
		if mode == xgb.FullBackend && strings.HasPrefix(displayName, ":") && strings.Count(displayName, ":") == 1 {
			adapter.localPID = sync.OnceValue(func() bool {
				if res.Init(c) != nil {
					return false
				}
				v, err := res.QueryVersion(c, 1, 2).Reply()
				return err == nil && v != nil && v.ServerMajor == 1 && v.ServerMinor >= 2
			})
		}
		return setup(adapter)
	})
	if err == nil {
		return adapter, nil
	}
	if adapter.conn == nil {
		if canceled := ctx.Err(); canceled != nil {
			err = canceled
		}
		return nil, fmt.Errorf("connect to display %q: %w", displayName, err)
	}
	if canceled := ctx.Err(); canceled != nil {
		return nil, fmt.Errorf("initialize display %q: %w", displayName, canceled)
	}
	return nil, err
}

func (c *XgbConnection) Close() {
	c.conn.Close()
}

// Only dedicated commands retain cancellation across setup and queries.
// Publish the interrupt before binding. Cancellation may run before the
// backend initializer has assigned c.conn.
func (c *XgbConnection) bindSerialAbort(ctx context.Context, interrupt func()) bool {
	if !contextutil.ReusesSerialOperationDeadline(ctx) || (!contextutil.X11GeometryChange(ctx) && !contextutil.OutputListStartup(ctx)) {
		return false
	}
	c.interrupt = interrupt
	return contextutil.BindSerialOperationAbort(ctx, c)
}

// Abort interrupts outstanding requests by closing the connection.
func (c *XgbConnection) Abort() {
	if c.interrupt != nil {
		c.interrupt()
		return
	}
	c.conn.Abort()
}

func (c *XgbConnection) Sync() {
	c.conn.Sync()
}

// SyncContext requires a reply to the same GetInputFocus request as xgb.Sync.
// Cancellation during the round trip retires the blocked connection.
func (c *XgbConnection) SyncContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		c.Abort()
		close(interrupted)
	})
	_, err := c.InputFocus()
	// A reply can race with cancellation. Finish any pending abort before
	// the caller admits another operation on this connection.
	if !stop() {
		<-interrupted
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

func (c *XgbConnection) TrackProperties(root xproto.Window, properties ...xproto.Atom) *xgb.PropertyVersion {
	atoms := make([]uint32, len(properties))
	for i, atom := range properties {
		atoms[i] = uint32(atom)
	}
	return c.conn.TrackProperties(uint32(root), atoms...)
}

// SelectRootProperties fences registration before a caller trusts notifications.
func (c *XgbConnection) SelectRootProperties(root xproto.Window) error {
	return c.selectRootEvents(root).Check()
}

func (c *XgbConnection) selectRootEvents(root xproto.Window) xproto.ChangeWindowAttributesCookie {
	return xproto.ChangeWindowAttributesChecked(c.conn, root, xproto.CwEventMask, []uint32{xproto.EventMaskPropertyChange})
}

// ActivationAtoms fences event selection with the atom replies. The caller
// checks current focus after requesting activation, so earlier notifications
// are unnecessary. A refused selection leaves timed verification available.
func (c *XgbConnection) ActivationAtoms(root xproto.Window, list, pid, active, desktop, current *xproto.Atom) (<-chan struct{}, error) {
	selection := c.selectRootEvents(root)
	var ids [5]xproto.Atom
	if err := c.InternAtoms([]string{"_NET_CLIENT_LIST", "_NET_WM_PID", "_NET_ACTIVE_WINDOW", "_NET_WM_DESKTOP", "_NET_CURRENT_DESKTOP"}, ids[:]); err != nil {
		return nil, err
	}
	*list, *pid, *active = ids[0], ids[1], ids[2]
	*desktop, *current = ids[3], ids[4]
	if selection.Check() != nil {
		return nil, nil
	}
	return c.conn.NotifyProperty(uint32(root), uint32(*active)), nil
}

// WatchRootProperties dispatches root property changes until the connection
// closes. This connection must own its events.
func (c *XgbConnection) WatchRootProperties(root xproto.Window, registered func(), changed func(xproto.Atom)) {
	if c.SelectRootProperties(root) != nil {
		return
	}
	registered()
	for {
		event, protocolErr := c.conn.WaitForEvent()
		if event == nil && protocolErr == nil {
			return
		}
		if change, ok := event.(xproto.PropertyNotifyEvent); ok && change.Window == root {
			changed(change.Atom)
		}
	}
}

func (c *XgbConnection) DefaultScreen() *xproto.ScreenInfo {
	roots := c.Setup().Roots
	index := c.conn.DefaultScreen
	if index < 0 || index >= len(roots) {
		return nil
	}
	return &roots[index]
}

func (c *XgbConnection) Setup() *xproto.SetupInfo {
	return xproto.Setup(c.conn)
}

// KeyboardRange reads only the fixed keycode fields from the setup reply.
func (c *XgbConnection) KeyboardRange() (xproto.Keycode, xproto.Keycode, bool) {
	return KeyboardRange(c.conn)
}

// KeyboardRange reads the bounds from a full or selected-screen setup.
func KeyboardRange(conn *xgb.Conn) (xproto.Keycode, xproto.Keycode, bool) {
	if conn.RootHeader != nil {
		bounds := conn.RootKeycodes
		return xproto.Keycode(bounds[0]), xproto.Keycode(bounds[1]), true
	}
	setup := conn.SetupBytes
	if len(setup) < 40 || setup[0] != 1 {
		return 0, 0, false
	}
	return xproto.Keycode(setup[34]), xproto.Keycode(setup[35]), true
}

// DefaultRootGeometry reads the setup fields needed for root-window queries.
func (c *XgbConnection) DefaultRootGeometry() (RootGeometry, bool) {
	return DefaultRootGeometry(c.conn)
}

// DefaultRootGeometry returns the selected root for either setup representation.
func DefaultRootGeometry(conn *xgb.Conn) (RootGeometry, bool) {
	if h := conn.RootHeader; h != nil {
		return rootGeometryFromHeader(h[:]), true
	}
	return ReadRootGeometry(conn.SetupBytes, conn.DefaultScreen)
}

func (c *XgbConnection) InitRandR() error {
	return randr.Init(c.conn)
}

func (c *XgbConnection) GetScreenResourcesCurrent(Window xproto.Window) RandRScreenResourcesCookie {
	return inventoryResourcesCookie{randr.GetScreenResourcesCurrent(c.conn, Window).Cookie}
}

// GetRandRRootSnapshot sends the two independent RandR root requests in one
// write. Their checked cookies retain their individual reply and error types.
func (c *XgbConnection) GetRandRRootSnapshot(root xproto.Window) (RandRScreenResourcesCookie, RandROutputPrimaryCookie) {
	c.conn.ExtLock.RLock()
	opcode, available := c.conn.Extensions["RANDR"]
	c.conn.ExtLock.RUnlock()
	if !available {
		return nil, nil
	}
	var requests [16]byte
	requests[0], requests[1] = opcode, 25 // GetScreenResourcesCurrent
	xgb.Put16(requests[2:], 2)
	xgb.Put32(requests[4:], uint32(root))
	requests[8], requests[9] = opcode, 31 // GetOutputPrimary
	xgb.Put16(requests[10:], 2)
	xgb.Put32(requests[12:], uint32(root))
	if c.conn.IsInline() {
		var replies [2]xgb.InlineReply
		if c.conn.ReadInlineBatch(requests[:], replies[:]) {
			return decodeRandRRoot(&replies)
		}
	}
	cookies := c.conn.NewCheckedReplyBatch(2)
	c.conn.NewRequestBatch(requests[:], cookies)
	return inventoryResourcesCookie{cookies.Cookie(0)}, randr.GetOutputPrimaryCookie{Cookie: cookies.Cookie(1)}
}

func (c *XgbConnection) GetOutputInfo(Output randr.Output, ConfigTimestamp xproto.Timestamp) RandROutputInfoCookie {
	return inventoryOutputCookie{randr.GetOutputInfo(c.conn, Output, ConfigTimestamp).Cookie}
}

const randrDetailLimit = 32

// RandRDetails keeps a checked batch in resource order. An empty batch
// leaves the caller to read valid output and controller IDs individually.
type RandRDetails struct {
	outputs     []inventoryReply[RandROutputInfo]
	crtcs       []inventoryReply[RandRCrtcInfo]
	cookies     xgb.CheckedReplyBatch
	outputCount int
	controllers []randr.Crtc
}

func (r *RandRDetails) Output(index int) RandROutputInfoCookie {
	if uint(index) < uint(r.outputCount) {
		if r.outputs != nil {
			return &r.outputs[index]
		}
		return inventoryOutputCookie{r.cookies.Cookie(index)}
	}
	return nil
}

func (r *RandRDetails) Controller(id randr.Crtc) RandRCrtcInfoCookie {
	if r != nil {
		if i := slices.Index(r.controllers, id); i >= 0 {
			if r.crtcs != nil {
				return &r.crtcs[i]
			}
			return inventoryCrtcCookie{r.cookies.Cookie(r.outputCount + i)}
		}
	}
	return nil
}

// GetRandRDetails sends one group of checked reads using the same
// configuration timestamp. dst must be empty.
func (c *XgbConnection) GetRandRDetails(resources *RandRResources, dst *RandRDetails) {
	count := len(resources.Outputs) + len(resources.Crtcs)
	if len(resources.Outputs) == 0 || count > randrDetailLimit {
		return
	}
	// A single output can overlap its controller query without a fan-out
	// only when the server advertises exactly one controller.
	if len(resources.Outputs) == 1 && len(resources.Crtcs) != 1 {
		return
	}
	c.conn.ExtLock.RLock()
	opcode, available := c.conn.Extensions["RANDR"]
	c.conn.ExtLock.RUnlock()
	if !available {
		return
	}
	requests := make([]byte, 12*count)
	offset := 0
	appendRequest := func(minor byte, id uint32) {
		request := requests[offset:]
		request[0], request[1] = opcode, minor
		xgb.Put16(request[2:], 3)
		xgb.Put32(request[4:], id)
		xgb.Put32(request[8:], uint32(resources.ConfigTimestamp))
		offset += 12
	}
	// A malformed resource list takes the individually validated path,
	// which already handles empty entries and repeated output IDs.
	for i, id := range resources.Outputs {
		if id == 0 || slices.Contains(resources.Outputs[:i], id) {
			return
		}
		appendRequest(9, uint32(id))
	}
	for i, id := range resources.Crtcs {
		if id == 0 || slices.Contains(resources.Crtcs[:i], id) {
			return
		}
		appendRequest(20, uint32(id))
	}
	*dst = RandRDetails{outputCount: len(resources.Outputs), controllers: resources.Crtcs}
	if count <= xgb.InlineReadLimit && c.conn.IsInline() && dst.readInline(c.conn, requests) {
		return
	}
	dst.cookies = c.conn.NewCheckedReplyBatch(count)
	c.conn.NewRequestBatch(requests, dst.cookies)
}

func (c *XgbConnection) GetCrtcInfo(Crtc randr.Crtc, ConfigTimestamp xproto.Timestamp) RandRCrtcInfoCookie {
	return inventoryCrtcCookie{randr.GetCrtcInfo(c.conn, Crtc, ConfigTimestamp).Cookie}
}

// PlainRandRViewport establishes that the CRTC rectangle uses normal
// framebuffer sampling and cannot pan independently of the observed origin.
func (c *XgbConnection) PlainRandRViewport(crtc randr.Crtc) (bool, error) {
	transform := randr.GetCrtcTransform(c.conn, crtc)
	panning := randr.GetPanning(c.conn, crtc)
	tr, err := transform.Reply()
	if err != nil {
		return false, err
	}
	pan, err := panning.Reply()
	if err != nil {
		return false, err
	}
	const unit = 1 << 16
	identity := render.Transform{Matrix11: unit, Matrix22: unit, Matrix33: unit}
	return tr != nil && (!tr.HasTransforms || tr.CurrentTransform == identity) && pan != nil &&
		pan.Status == randr.SetConfigSuccess && pan.Width == 0 && pan.Height == 0, nil
}

func (c *XgbConnection) GetOutputPrimary(Window xproto.Window) RandROutputPrimaryCookie {
	return randr.GetOutputPrimary(c.conn, Window)
}

func (c *XgbConnection) InternAtom(OnlyIfExists bool, NameLen uint16, Name string) InternAtomCookie {
	cookie := xproto.InternAtom(c.conn, OnlyIfExists, NameLen, Name)
	return NewXProtoInternAtomCookie(cookie)
}

// InternAtoms resolves up to 32 names in one checked batch.
func (c *XgbConnection) InternAtoms(names []string, dst []xproto.Atom) error {
	if used, err := xproto.InternAtomsInline(c.conn, names, dst); used {
		return err
	}
	var replies [32]xproto.InternAtomCookie
	xproto.InternAtomBatch(c.conn, names, replies[:len(names)])
	for i, name := range names {
		rep, err := replies[i].Reply()
		if err != nil {
			return fmt.Errorf("intern atom %q: %w", name, err)
		}
		if rep == nil {
			return fmt.Errorf("intern atom %q returned no reply", name)
		}
		dst[i] = rep.Atom
	}
	return nil
}

func (c *XgbConnection) GetProperty(Delete bool, Window xproto.Window, Property, Type xproto.Atom, LongOffset, LongLength uint32) GetPropertyCookie {
	cookie := xproto.GetProperty(c.conn, Delete, Window, Property, Type, LongOffset, LongLength)
	return NewXProtoGetPropertyCookie(cookie)
}

// ReadPropertyPage returns a checked property page starting at a word offset.
func (c *XgbConnection) ReadPropertyPage(read xproto.PropertyRead, offset uint32) (*xproto.GetPropertyReply, error) {
	return xproto.ReadPropertyPage(c.conn, read, offset)
}

// GetProperties issues one bounded batch of checked reads and fills dst in request order.
func (c *XgbConnection) GetProperties(reads []xproto.PropertyRead, dst []GetPropertyCookie) {
	if c.conn.IsInline() && c.readInlineProperties(reads, dst, 0, nil) {
		return
	}
	var cookies [xproto.PropertyReadBatchLimit]xproto.GetPropertyCookie
	xproto.GetPropertyBatch(c.conn, reads, cookies[:len(reads)])
	for i, cookie := range cookies[:len(reads)] {
		dst[i] = NewXProtoGetPropertyCookie(cookie)
	}
}

// GetGeometryAndProperties issues checked property and geometry reads together.
func (c *XgbConnection) GetGeometryAndProperties(drawable xproto.Drawable, reads []xproto.PropertyRead, dst []GetPropertyCookie) GetGeometryCookie {
	var complete xproto.CompletedGeometry
	if c.conn.IsInline() && c.readInlineProperties(reads, dst, drawable, &complete) {
		return complete
	}
	var cookies [xproto.PropertyReadBatchLimit]xproto.GetPropertyCookie
	geometry := xproto.GetGeometryAndProperties(c.conn, drawable, reads, cookies[:len(reads)])
	for i, cookie := range cookies[:len(reads)] {
		dst[i] = NewXProtoGetPropertyCookie(cookie)
	}
	return NewXProtoGetGeometryCookie(geometry)
}

// ReadInlineProperties fills caller-owned property and optional geometry
// results. False means the caller must use the ordinary request path.
func (c *XgbConnection) ReadInlineProperties(drawable xproto.Drawable, reads []xproto.PropertyRead, dst []xproto.CompletedProperty, geometry *xproto.CompletedGeometry) bool {
	return c.conn.IsInline() && xproto.ReadInlineProperties(c.conn, reads, dst, drawable, geometry)
}

func (c *XgbConnection) readInlineProperties(reads []xproto.PropertyRead, dst []GetPropertyCookie, drawable xproto.Drawable, geometry *xproto.CompletedGeometry) bool {
	if len(reads) > xproto.InlinePropertyReadLimit {
		return false
	}
	replies := make([]xproto.CompletedProperty, len(reads))
	if !xproto.ReadInlineProperties(c.conn, reads, replies, drawable, geometry) {
		return false
	}
	for i := range reads {
		dst[i] = &replies[i]
	}
	return true
}

func (c *XgbConnection) ReadWindowBatch(root xproto.Window, reads []xproto.WindowRead, dst []xproto.WindowReadCookies) {
	xproto.ReadWindowBatch(c.conn, root, reads, dst)
}

func (c *XgbConnection) ReadWindowSnapshot(root xproto.Window, roots [2]xproto.PropertyRead, read xproto.WindowRead) ([2]xproto.GetPropertyCookie, xproto.WindowReadCookies) {
	return xproto.ReadWindowSnapshot(c.conn, root, roots, read)
}

func (c *XgbConnection) ReadWindowBounds(root xproto.Window, windows []xproto.Window, dst []xproto.WindowBoundsCookies) {
	xproto.ReadWindowBounds(c.conn, root, windows, dst)
}

func (c *XgbConnection) GetGeometry(Drawable xproto.Drawable) GetGeometryCookie {
	cookie := xproto.GetGeometry(c.conn, Drawable)
	return NewXProtoGetGeometryCookie(cookie)
}

// QueryTree returns the parent and children of Window; children are ordered
// from bottom to top by the X server.
func (c *XgbConnection) QueryTree(Window xproto.Window) QueryTreeCookie {
	return NewXProtoQueryTreeCookie(xproto.QueryTree(c.conn, Window))
}

// ReadRootMembership obtains the advisory property followed by its fallback.
func (c *XgbConnection) ReadRootMembership(root, target xproto.Window, clientList xproto.Atom, limit uint32) (xproto.GetPropertyCookie, xproto.QueryTreeCookie, xproto.GetWindowAttributesCookie) {
	return xproto.ReadRootMembership(c.conn, root, target, clientList, limit)
}

func (c *XgbConnection) GetWindowAttributes(Window xproto.Window) GetWindowAttributesCookie {
	return NewXProtoGetWindowAttributesCookie(xproto.GetWindowAttributes(c.conn, Window))
}

// ReadWindowAttributes fills dst with checked attribute reads in input order.
func (c *XgbConnection) ReadWindowAttributes(windows []xproto.Window, dst []xproto.GetWindowAttributesCookie) {
	xproto.ReadWindowAttributes(c.conn, windows, dst)
}

func (c *XgbConnection) TranslateCoordinates(SrcWindow, DstWindow xproto.Window, SrcX, SrcY int16) TranslateCoordinatesCookie {
	cookie := xproto.TranslateCoordinates(c.conn, SrcWindow, DstWindow, SrcX, SrcY)
	return NewXProtoTranslateCoordinatesCookie(cookie)
}

func (c *XgbConnection) QueryPointer(Window xproto.Window) QueryPointerCookie {
	cookie := xproto.QueryPointer(c.conn, Window)
	return NewXProtoQueryPointerCookie(cookie)
}

// A zeroed XTEST FakeInput request uses CurrentTime and the core device.
func initXTestEvent(request []byte, root xproto.Window, eventType, detail byte) {
	request[1] = 2
	xgb.Put16(request[2:], 9)
	request[4], request[5] = eventType, detail
	xgb.Put32(request[12:], uint32(root))
}

func setXTestCoordinates(request []byte, x, y int16) {
	xgb.Put16(request[24:], uint16(x))
	xgb.Put16(request[26:], uint16(y))
}

func (c *XgbConnection) xtestOpcode() (byte, bool) {
	c.conn.ExtLock.RLock()
	opcode, ok := c.conn.Extensions["XTEST"]
	c.conn.ExtLock.RUnlock()
	return opcode, ok
}

// TryInputTapChecked keeps separate errors for the press and release.
func (c *XgbConnection) TryInputTapChecked(root xproto.Window, press, release, detail byte) (bool, error, error) {
	opcode, ok := c.xtestOpcode()
	if !ok {
		return true, fmt.Errorf("X11: XTEST is not initialized"), nil
	}
	var wire [2*36 + 4]byte
	wire[0], wire[36] = opcode, opcode
	initXTestEvent(wire[:], root, press, detail)
	initXTestEvent(wire[36:], root, release, detail)
	pressErr, releaseErr, used := c.conn.TryCheckVoidPair(wire[:72])
	return used, pressErr, releaseErr
}

// SendInputChecked writes a single XTEST event and its GetInputFocus fence
// together. Each transition remains independently checked before continuing.
func (c *XgbConnection) SendInputChecked(root xproto.Window, eventType, detail byte, x, y int16) error {
	opcode, ok := c.xtestOpcode()
	if !ok {
		return fmt.Errorf("X11: XTEST is not initialized")
	}
	var wire [36 + 4]byte
	wire[0] = opcode
	initXTestEvent(wire[:], root, eventType, detail)
	setXTestCoordinates(wire[:], x, y)
	return c.conn.CheckVoidRequest(wire[:36])
}

// SerialPointer processes one checked move or fresh location query at a time
// on its own authenticated connection.
type SerialPointer struct {
	reader  *xgb.SerialReader
	request [8]byte
	motion  [44]byte
}

func OpenSerialPointer(ctx context.Context, display string, expectedRoot xproto.Window) (*SerialPointer, error) {
	reader, err := xgb.OpenSerialReader(ctx, display)
	if err != nil {
		return nil, err
	}
	root := xproto.Window(reader.RootWindow())
	if root == 0 || (expectedRoot != 0 && root != expectedRoot) {
		_ = reader.Close()
		return nil, fmt.Errorf("X11: pointer display root changed")
	}
	q := &SerialPointer{reader: reader}
	q.request[0] = 38 // QueryPointer
	xgb.Put16(q.request[2:], 2)
	xgb.Put32(q.request[4:], uint32(root))
	initXTestEvent(q.motion[:], root, xproto.MotionNotify, 0)
	return q, nil
}

// Read queries the pointer and reports whether it is on this root.
func (q *SerialPointer) Read(ctx context.Context) (x, y int, sameScreen bool, err error) {
	var reply []byte
	if contextutil.ReusesSerialOperationDeadline(ctx) {
		reply, err = q.reader.ReadRepeatedReply(ctx, q.request[:])
	} else {
		reply, err = q.reader.ReadReply(ctx, q.request[:])
	}
	if err != nil {
		return 0, 0, false, err
	}
	return int(int16(xgb.Get16(reply[16:]))), int(int16(xgb.Get16(reply[18:]))), reply[1] == 1, nil
}

// EnsureXTest resolves and checks the XTEST opcode on this connection.
func (q *SerialPointer) EnsureXTest(ctx context.Context) error {
	if q.motion[0] != 0 {
		return nil
	}
	request := [16]byte{98, 0, 4, 0, 5, 0, 0, 0, 'X', 'T', 'E', 'S', 'T'} // QueryExtension
	reply, err := q.reader.ReadReply(ctx, request[:])
	if err != nil {
		return err
	}
	if reply[8] != 1 || reply[9] < 128 {
		return fmt.Errorf("X11: XTEST unavailable on serial pointer connection")
	}
	q.motion[0] = reply[9]
	return nil
}

func (q *SerialPointer) Move(ctx context.Context, x, y int16) error {
	setXTestCoordinates(q.motion[:], x, y)
	return q.reader.CheckVoid(ctx, q.motion[:36])
}

// MoveAndRead uses QueryPointer as the barrier for the preceding XTEST move.
func (q *SerialPointer) MoveAndRead(ctx context.Context, x, y int16) (int, int, error) {
	setXTestCoordinates(q.motion[:], x, y)
	copy(q.motion[36:], q.request[:])
	reply, err := q.reader.ReadRepeatedReplyAfterVoid(ctx, q.motion[:])
	if err != nil {
		return 0, 0, err
	}
	return int(int16(xgb.Get16(reply[16:]))), int(int16(xgb.Get16(reply[18:]))), nil
}

func (q *SerialPointer) Close() error { return q.reader.Close() }

// Interrupt permanently wakes the private connection, even during a query.
func (q *SerialPointer) Interrupt() { q.reader.Interrupt() }

func (c *XgbConnection) SendEventChecked(Propagate bool, Destination xproto.Window, EventMask uint32, Event string) SendEventCookie {
	cookie := xproto.SendEventChecked(c.conn, Propagate, Destination, EventMask, Event)
	return NewXProtoSendEventCookie(cookie)
}

// SendClientMessage32 sends a checked 32-bit client message to a window and
// waits for the same server fence as a checked SendEvent.
func (c *XgbConnection) SendClientMessage32(destination, window xproto.Window, eventMask uint32, messageType xproto.Atom, data [5]uint32) error {
	var request [48]byte // 44 bytes for SendEvent and four for its fence
	encodeClientMessage32(request[:44], destination, window, eventMask, messageType, data)
	return c.conn.CheckVoidRequest(request[:44])
}

func (c *XgbConnection) SendClientMessage32AndRead(destination, window xproto.Window, eventMask uint32, messageType xproto.Atom, data [5]uint32, reads []xproto.PropertyRead, dst []xproto.CompletedProperty) (bool, error) {
	var request [44]byte
	encodeClientMessage32(request[:], destination, window, eventMask, messageType, data)
	return xproto.SendEventAndReadInlineProperties(c.conn, request, reads, dst)
}

// ResizeAndRead fences a client size change with the next target's identity reads.
func (c *XgbConnection) ResizeAndRead(window xproto.Window, width, height uint32, reads []xproto.PropertyRead, dst []xproto.CompletedProperty) (bool, error) {
	return xproto.ResizeAndReadInlineProperties(c.conn, window, width, height, reads, dst)
}

func encodeClientMessage32(request []byte, destination, window xproto.Window, eventMask uint32, messageType xproto.Atom, data [5]uint32) {
	request[0], request[2] = 25, 11 // SendEvent and request size in four-byte units
	xgb.Put32(request[4:], uint32(destination))
	xgb.Put32(request[8:], eventMask)
	request[12], request[13] = 33, 32 // ClientMessage, 32-bit format
	xgb.Put32(request[16:], uint32(window))
	xgb.Put32(request[20:], uint32(messageType))
	for i, value := range data {
		xgb.Put32(request[24+4*i:], value)
	}
}

// MapWindowChecked sends MapWindow and its server fence in one write.
func (c *XgbConnection) MapWindowChecked(window xproto.Window) MapWindowCookie {
	var request [12]byte
	request[0], request[2] = 8, 2 // MapWindow, two four-byte units
	xgb.Put32(request[4:], uint32(window))
	return completedMutation{c.conn.CheckVoidRequest(request[:8])}
}

type completedMutation struct{ err error }

func (r completedMutation) Check() error { return r.err }

func (c *XgbConnection) ConfigureWindowChecked(Window xproto.Window, ValueMask uint16, ValueList []uint32) ConfigureWindowCookie {
	if c.conn.IsInline() {
		return completedMutation{xproto.CheckConfigureWindow(c.conn, Window, ValueMask, ValueList)}
	}
	cookie := xproto.ConfigureWindowChecked(c.conn, Window, ValueMask, ValueList)
	return NewXProtoConfigureWindowCookie(cookie)
}

func (c *XgbConnection) NewID() (uint32, error) {
	return c.conn.NewId()
}

func (c *XgbConnection) GetImage(Format byte, Drawable xproto.Drawable, X, Y int16, Width, Height uint16, PlaneMask uint32) GetImageCookie {
	cookie := xproto.GetImage(c.conn, Format, Drawable, X, Y, Width, Height, PlaneMask)
	return NewXProtoGetImageCookie(cookie)
}

// ReadImagePayload reads a checked ZPixmap reply through a bounded reader.
func (c *XgbConnection) ReadImagePayload(drawable xproto.Drawable, x, y int16, width, height uint16, visit func(byte, int, io.Reader) error) error {
	return xproto.GetImagePayload(c.conn, xproto.ImageFormatZPixmap, drawable, x, y, width, height, 0xffffffff, visit)
}

func (c *XgbConnection) FreePixmap(Pixmap xproto.Pixmap) FreePixmapCookie {
	// Callers expose Check() as part of the FreePixmapCookie contract.
	// An unchecked XGB cookie always fails Check, even after a successful
	// server-side free; use the checked request so cleanup errors are real.
	cookie := xproto.FreePixmapChecked(c.conn, Pixmap)
	return NewXProtoFreePixmapCookie(cookie)
}

func (c *XgbConnection) InitComposite() error {
	return composite.Init(c.conn)
}

func (c *XgbConnection) NameWindowPixmap(Window xproto.Window, Pixmap xproto.Pixmap) NameWindowPixmapCookie {
	// The public cookie contract requires Check to report server errors.
	// Unchecked Composite cookies fail Check irrespective of wire success.
	cookie := composite.NameWindowPixmapChecked(c.conn, Window, Pixmap)
	return NewXProtoNameWindowPixmapCookie(cookie)
}

// Keyboard / XTest wrappers
func (c *XgbConnection) GetKeyboardMapping(first xproto.Keycode, count byte) GetKeyboardMappingCookie {
	cookie := xproto.GetKeyboardMapping(c.conn, first, count)
	return NewXProtoGetKeyboardMappingCookie(cookie)
}

func (c *XgbConnection) FakeInputChecked(eventType byte, detail byte, time uint32, window xproto.Window, x, y int16, device byte) XTestFakeInputCookie {
	cookie := xtest.FakeInputChecked(c.conn, eventType, detail, time, window, x, y, device)
	return NewXProtoXTestFakeInputCookie(cookie)
}

func (c *XgbConnection) InitXTest() error {
	return xtest.Init(c.conn)
}

// QueryPointerCallerWrite reads the cursor on the existing checked connection.
func (c *XgbConnection) QueryPointerCallerWrite(window xproto.Window) QueryPointerCookie {
	return NewXProtoQueryPointerCookie(xproto.QueryPointerCallerWrite(c.conn, window))
}

func (c *XgbConnection) ReadInlinePointer(ctx context.Context, root xproto.Window) (int, int, bool, bool, error) {
	return c.conn.ReadInlinePointer(ctx, uint32(root))
}

// InternAtomPair submits both requests together and leaves each checked
// result to the caller for ordered cancellation and error handling.
func (c *XgbConnection) InternAtomPair(first, second string) (InternAtomCookie, InternAtomCookie) {
	var pair [2]xproto.InternAtomCookie
	xproto.InternAtomBatch(c.conn, []string{first, second}, pair[:])
	return pair[0], pair[1]
}
