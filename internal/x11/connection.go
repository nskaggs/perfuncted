package x11

import (
	"context"
	"fmt"
	"time"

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

func NewXgbConnection(displayName string) (*XgbConnection, error) {
	conn, err := xgb.NewConnDisplay(displayName)
	if err != nil {
		return nil, err
	}
	return &XgbConnection{conn: conn}, nil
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

func (c *XgbConnection) GetProperty(Delete bool, Window xproto.Window, Property, Type xproto.Atom, LongOffset, LongLength uint32) GetPropertyCookie {
	cookie := xproto.GetProperty(c.conn, Delete, Window, Property, Type, LongOffset, LongLength)
	return NewXProtoGetPropertyCookie(cookie)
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
