package x11

import (
	"errors"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/randr"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// RandRResources identifies the outputs and controllers at one configuration timestamp.
type RandRResources struct {
	ConfigTimestamp xproto.Timestamp
	Crtcs           []randr.Crtc
	Outputs         []randr.Output
}

// RandROutputInfo describes the current connection and controller of an output.
type RandROutputInfo struct {
	Status     byte
	Crtc       randr.Crtc
	MmWidth    uint32
	MmHeight   uint32
	Connection byte
	// Name is backed by the completed reply frame, which belongs to this reply.
	Name []byte
}

// RandRCrtcInfo describes the current drawable rectangle of a controller.
type RandRCrtcInfo struct {
	Status        byte
	X, Y          int16
	Width, Height uint16
}

// These cookies validate the reply layout and decode only the fields used
// for inventory. The checked request still owns wire and transport errors.
type inventoryResourcesCookie struct{ *xgb.Cookie }
type inventoryOutputCookie struct{ *xgb.Cookie }
type inventoryCrtcCookie struct{ *xgb.Cookie }

var errRandRInventoryReply = errors.New("malformed RandR inventory reply")

func (c inventoryResourcesCookie) Reply() (*RandRResources, error) {
	buf, err := c.Cookie.Reply()
	if err != nil || buf == nil {
		return nil, err
	}
	if len(buf) < 32 {
		return nil, errRandRInventoryReply
	}
	crtcs := int(xgb.Get16(buf[16:]))
	outputs := int(xgb.Get16(buf[18:]))
	modes := int(xgb.Get16(buf[20:]))
	names := int(xgb.Get16(buf[22:]))
	if 32+4*(crtcs+outputs)+32*modes+xgb.Pad(names) != len(buf) {
		return nil, errRandRInventoryReply
	}
	r := &RandRResources{
		ConfigTimestamp: xproto.Timestamp(xgb.Get32(buf[12:])),
		Crtcs:           make([]randr.Crtc, crtcs),
		Outputs:         make([]randr.Output, outputs),
	}
	offset := 32
	for i := range r.Crtcs {
		r.Crtcs[i] = randr.Crtc(xgb.Get32(buf[offset:]))
		offset += 4
	}
	for i := range r.Outputs {
		r.Outputs[i] = randr.Output(xgb.Get32(buf[offset:]))
		offset += 4
	}
	return r, nil
}

func (c inventoryOutputCookie) Reply() (*RandROutputInfo, error) {
	buf, err := c.Cookie.Reply()
	if err != nil || buf == nil {
		return nil, err
	}
	if len(buf) < 36 {
		return nil, errRandRInventoryReply
	}
	crtcs := int(xgb.Get16(buf[26:]))
	modes := int(xgb.Get16(buf[28:]))
	clones := int(xgb.Get16(buf[32:]))
	names := int(xgb.Get16(buf[34:]))
	start := 36 + 4*(crtcs+modes+clones)
	if start+xgb.Pad(names) != len(buf) {
		return nil, errRandRInventoryReply
	}
	return &RandROutputInfo{
		Status: buf[1], Crtc: randr.Crtc(xgb.Get32(buf[12:])),
		MmWidth: xgb.Get32(buf[16:]), MmHeight: xgb.Get32(buf[20:]),
		Connection: buf[24], Name: buf[start : start+names : start+names],
	}, nil
}

func (c inventoryCrtcCookie) Reply() (*RandRCrtcInfo, error) {
	buf, err := c.Cookie.Reply()
	if err != nil || buf == nil {
		return nil, err
	}
	if len(buf) < 32 || 32+4*(int(xgb.Get16(buf[28:]))+int(xgb.Get16(buf[30:]))) != len(buf) {
		return nil, errRandRInventoryReply
	}
	return &RandRCrtcInfo{
		Status: buf[1], X: int16(xgb.Get16(buf[12:])), Y: int16(xgb.Get16(buf[14:])),
		Width: xgb.Get16(buf[16:]), Height: xgb.Get16(buf[18:]),
	}, nil
}
