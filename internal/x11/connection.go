package x11

import (
	"context"
	"fmt"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/composite"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/randr"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xtest"
)

// Connection abstracts the minimal xgb/xproto/xtest surface used by backends.
// Methods return cookie interfaces defined in cookies.go so tests can mock them.
type Connection interface {
	Close()
	Sync()
	DefaultScreen() *xproto.ScreenInfo
	Setup() *xproto.SetupInfo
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
	conn *xgb.Conn
}

// OpenWithSetup bounds X11 authentication and backend initialization. A
// successful connection belongs to the caller independently of ctx.
func OpenWithSetup(ctx context.Context, displayName string, setup func(*XgbConnection) error) (*XgbConnection, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := xgb.NewConnDisplaySetupContext(ctx, displayName)
	if err != nil {
		if canceled := ctx.Err(); canceled != nil {
			err = canceled
		}
		return nil, fmt.Errorf("connect to display %q: %w", displayName, err)
	}
	adapter := &XgbConnection{conn: conn}
	stop := context.AfterFunc(ctx, conn.Abort)
	err = setup(adapter)
	stop()
	if canceled := ctx.Err(); canceled != nil {
		err = fmt.Errorf("initialize display %q: %w", displayName, canceled)
	}
	if err != nil {
		conn.Abort()
		return nil, err
	}
	return adapter, nil
}

func (c *XgbConnection) Close() {
	c.conn.Close()
}

// Abort interrupts outstanding requests by closing the connection.
func (c *XgbConnection) Abort() {
	c.conn.Abort()
}

func (c *XgbConnection) Sync() {
	c.conn.Sync()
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

func (c *XgbConnection) InitRandR() error {
	return randr.Init(c.conn)
}

func (c *XgbConnection) GetScreenResourcesCurrent(Window xproto.Window) RandRScreenResourcesCookie {
	return randr.GetScreenResourcesCurrent(c.conn, Window)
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
	resources := c.conn.NewCookie(true, true)
	primary := c.conn.NewCookie(true, true)
	c.conn.NewRequestBatch(requests[:], []*xgb.Cookie{resources, primary})
	return randr.GetScreenResourcesCurrentCookie{Cookie: resources}, randr.GetOutputPrimaryCookie{Cookie: primary}
}

func (c *XgbConnection) GetOutputInfo(Output randr.Output, ConfigTimestamp xproto.Timestamp) RandROutputInfoCookie {
	return randr.GetOutputInfo(c.conn, Output, ConfigTimestamp)
}

func (c *XgbConnection) GetCrtcInfo(Crtc randr.Crtc, ConfigTimestamp xproto.Timestamp) RandRCrtcInfoCookie {
	return randr.GetCrtcInfo(c.conn, Crtc, ConfigTimestamp)
}

func (c *XgbConnection) GetOutputPrimary(Window xproto.Window) RandROutputPrimaryCookie {
	return randr.GetOutputPrimary(c.conn, Window)
}

func (c *XgbConnection) InternAtom(OnlyIfExists bool, NameLen uint16, Name string) InternAtomCookie {
	cookie := xproto.InternAtom(c.conn, OnlyIfExists, NameLen, Name)
	return NewXProtoInternAtomCookie(cookie)
}

// InternAtoms issues at most 32 checked intern requests in one write.
func (c *XgbConnection) InternAtoms(names []string, dst []xproto.InternAtomCookie) {
	xproto.InternAtomBatch(c.conn, names, dst)
}

func (c *XgbConnection) GetProperty(Delete bool, Window xproto.Window, Property, Type xproto.Atom, LongOffset, LongLength uint32) GetPropertyCookie {
	cookie := xproto.GetProperty(c.conn, Delete, Window, Property, Type, LongOffset, LongLength)
	return NewXProtoGetPropertyCookie(cookie)
}

// GetProperties issues one bounded batch of checked reads and fills dst in request order.
func (c *XgbConnection) GetProperties(reads []xproto.PropertyRead, dst []GetPropertyCookie) {
	var cookies [xproto.PropertyReadBatchLimit]xproto.GetPropertyCookie
	xproto.GetPropertyBatch(c.conn, reads, cookies[:len(reads)])
	for i, cookie := range cookies[:len(reads)] {
		dst[i] = NewXProtoGetPropertyCookie(cookie)
	}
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

func (c *XgbConnection) GetWindowAttributes(Window xproto.Window) GetWindowAttributesCookie {
	return NewXProtoGetWindowAttributesCookie(xproto.GetWindowAttributes(c.conn, Window))
}

func (c *XgbConnection) TranslateCoordinates(SrcWindow, DstWindow xproto.Window, SrcX, SrcY int16) TranslateCoordinatesCookie {
	cookie := xproto.TranslateCoordinates(c.conn, SrcWindow, DstWindow, SrcX, SrcY)
	return NewXProtoTranslateCoordinatesCookie(cookie)
}

func (c *XgbConnection) QueryPointer(Window xproto.Window) QueryPointerCookie {
	cookie := xproto.QueryPointer(c.conn, Window)
	return NewXProtoQueryPointerCookie(cookie)
}

// SerialPointer processes one checked move or fresh location query at a time
// on its own authenticated connection.
type SerialPointer struct {
	reader  *xgb.SerialReader
	request [8]byte
	motion  [40]byte
}

func OpenSerialPointer(ctx context.Context, display string, expectedRoot xproto.Window) (*SerialPointer, error) {
	reader, err := xgb.OpenSerialReader(ctx, display)
	if err != nil {
		return nil, err
	}
	var setup xproto.SetupInfo
	xproto.SetupInfoRead(reader.SetupBytes(), &setup)
	index := reader.DefaultScreen()
	if index < 0 || index >= len(setup.Roots) {
		_ = reader.Close()
		return nil, fmt.Errorf("X11: pointer display has no default root")
	}
	root := setup.Roots[index].Root
	if root == 0 || (expectedRoot != 0 && root != expectedRoot) {
		_ = reader.Close()
		return nil, fmt.Errorf("X11: pointer display root changed")
	}
	q := &SerialPointer{reader: reader}
	q.request[0] = 38 // QueryPointer
	xgb.Put16(q.request[2:], 2)
	xgb.Put32(q.request[4:], uint32(root))
	q.motion[1] = 2 // XTEST FakeInput
	xgb.Put16(q.motion[2:], 9)
	q.motion[4] = xproto.MotionNotify
	xgb.Put32(q.motion[12:], uint32(root))
	return q, nil
}

// Read queries the pointer and reports whether it is on this root.
func (q *SerialPointer) Read(ctx context.Context) (x, y int, sameScreen bool, err error) {
	var reply []byte
	if contextutil.ReusesPointerDeadline(ctx) {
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
	xgb.Put16(q.motion[24:], uint16(x))
	xgb.Put16(q.motion[26:], uint16(y))
	return q.reader.CheckVoid(ctx, q.motion[:36])
}

func (q *SerialPointer) Close() error { return q.reader.Close() }

// Interrupt permanently wakes the private connection, even during a query.
func (q *SerialPointer) Interrupt() { q.reader.Interrupt() }

func (c *XgbConnection) SendEventChecked(Propagate bool, Destination xproto.Window, EventMask uint32, Event string) SendEventCookie {
	cookie := xproto.SendEventChecked(c.conn, Propagate, Destination, EventMask, Event)
	return NewXProtoSendEventCookie(cookie)
}

func (c *XgbConnection) MapWindowChecked(Window xproto.Window) MapWindowCookie {
	cookie := xproto.MapWindowChecked(c.conn, Window)
	return NewXProtoMapWindowCookie(cookie)
}

func (c *XgbConnection) ConfigureWindowChecked(Window xproto.Window, ValueMask uint16, ValueList []uint32) ConfigureWindowCookie {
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
