package x11

import (
	"errors"
	"math"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/randr"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// RandRResources identifies the outputs and controllers at one configuration timestamp.
type RandRResources struct {
	Timestamp       xproto.Timestamp
	ConfigTimestamp xproto.Timestamp
	Crtcs           []randr.Crtc
	Outputs         []randr.Output
	modes           []byte // Validated ModeInfo records from the same reply.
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
	Mode          randr.Mode
	Rotation      uint16
}

// These cookies validate the reply layout and decode only the fields used
// for inventory. The checked request still owns wire and transport errors.
type inventoryResourcesCookie struct{ *xgb.Cookie }
type inventoryOutputCookie struct{ *xgb.Cookie }
type inventoryCrtcCookie struct{ *xgb.Cookie }

var errRandRInventoryReply = errors.New("malformed RandR inventory reply")

type inventoryReply[T any] struct {
	value *T
	err   error
}

func (r *inventoryReply[T]) Reply() (*T, error) { return r.value, r.err }

func (c inventoryResourcesCookie) Reply() (*RandRResources, error) {
	return decodeRandRResources(inventoryFrame(c.Cookie))
}

func inventoryFrame(cookie *xgb.Cookie) ([]byte, []byte, error) {
	buf, err := cookie.Reply()
	if err != nil || buf == nil {
		return nil, nil, err
	}
	if len(buf) < 32 {
		return nil, nil, errRandRInventoryReply
	}
	return buf[:32], buf[32:], nil
}

func decodeRandRResources(buf, payload []byte, err error) (*RandRResources, error) {
	if err != nil || buf == nil {
		return nil, err
	}
	crtcs := int(xgb.Get16(buf[16:]))
	outputs := int(xgb.Get16(buf[18:]))
	modes := int(xgb.Get16(buf[20:]))
	names := int(xgb.Get16(buf[22:]))
	if 4*(crtcs+outputs)+32*modes+xgb.Pad(names) != len(payload) {
		return nil, errRandRInventoryReply
	}
	r := &RandRResources{
		Timestamp:       xproto.Timestamp(xgb.Get32(buf[8:])),
		ConfigTimestamp: xproto.Timestamp(xgb.Get32(buf[12:])),
		Crtcs:           make([]randr.Crtc, crtcs),
		Outputs:         make([]randr.Output, outputs),
	}
	offset := 0
	for i := range r.Crtcs {
		r.Crtcs[i] = randr.Crtc(xgb.Get32(payload[offset:]))
		offset += 4
	}
	for i := range r.Outputs {
		r.Outputs[i] = randr.Output(xgb.Get32(payload[offset:]))
		offset += 4
	}
	r.modes = payload[offset : offset+32*modes]
	return r, nil
}

// RefreshMilliHz returns the nominal rate of the selected RandR mode.
// Scan the existing wire records without allocating a second inventory.
func (r *RandRResources) RefreshMilliHz(id randr.Mode) int {
	if id == 0 {
		return 0
	}
	for modes := r.modes; len(modes) >= 32; modes = modes[32:] {
		if randr.Mode(xgb.Get32(modes)) != id {
			continue
		}
		var mode randr.ModeInfo
		randr.ModeInfoRead(modes, &mode)
		total := int64(mode.Htotal) * int64(mode.Vtotal)
		if total == 0 {
			return 0
		}
		clock := int64(mode.DotClock) * 1000
		if mode.ModeFlags&randr.ModeFlagDoubleScan != 0 {
			total *= 2
		}
		if mode.ModeFlags&randr.ModeFlagInterlace != 0 {
			clock *= 2
		}
		rate := (clock + total/2) / total
		if rate > math.MaxInt32 {
			return 0
		}
		return int(rate)
	}
	return 0
}

func (c inventoryOutputCookie) Reply() (*RandROutputInfo, error) {
	return decodeOutputInfo(inventoryFrame(c.Cookie))
}

func decodeOutputInfo(buf, payload []byte, err error) (*RandROutputInfo, error) {
	if err != nil || buf == nil {
		return nil, err
	}
	if len(payload) < 4 {
		return nil, errRandRInventoryReply
	}
	crtcs := int(xgb.Get16(buf[26:]))
	modes := int(xgb.Get16(buf[28:]))
	clones := int(xgb.Get16(payload))
	names := int(xgb.Get16(payload[2:]))
	start := 4 + 4*(crtcs+modes+clones)
	if start+xgb.Pad(names) != len(payload) {
		return nil, errRandRInventoryReply
	}
	return &RandROutputInfo{
		Status: buf[1], Crtc: randr.Crtc(xgb.Get32(buf[12:])),
		MmWidth: xgb.Get32(buf[16:]), MmHeight: xgb.Get32(buf[20:]),
		Connection: buf[24], Name: payload[start : start+names : start+names],
	}, nil
}

func (c inventoryCrtcCookie) Reply() (*RandRCrtcInfo, error) {
	return decodeCrtcInfo(inventoryFrame(c.Cookie))
}

func decodeCrtcInfo(buf, payload []byte, err error) (*RandRCrtcInfo, error) {
	if err != nil || buf == nil {
		return nil, err
	}
	if 4*(int(xgb.Get16(buf[28:]))+int(xgb.Get16(buf[30:]))) != len(payload) {
		return nil, errRandRInventoryReply
	}
	return &RandRCrtcInfo{
		Status: buf[1], X: int16(xgb.Get16(buf[12:])), Y: int16(xgb.Get16(buf[14:])),
		Width: xgb.Get16(buf[16:]), Height: xgb.Get16(buf[18:]),
		Mode: randr.Mode(xgb.Get32(buf[20:])), Rotation: xgb.Get16(buf[24:]),
	}, nil
}

// Private batches finish on the requesting goroutine. Preserve each
// checked result independently, including a failed primary query.
func decodeRandRRoot(replies *[2]xgb.InlineReply) (RandRScreenResourcesCookie, RandROutputPrimaryCookie) {
	resources := new(inventoryReply[RandRResources])
	resources.value, resources.err = decodeRandRResources(replies[0].Header[:], replies[0].Payload, replies[0].Err)
	primary := &inventoryReply[randr.GetOutputPrimaryReply]{err: replies[1].Err}
	if primary.err == nil {
		b := replies[1].Header[:]
		primary.value = &randr.GetOutputPrimaryReply{
			Sequence: xgb.Get16(b[2:]), Length: xgb.Get32(b[4:]),
			Output: randr.Output(xgb.Get32(b[8:])),
		}
	}
	return resources, primary
}

// Only short, validated batches reach this path. The name slices keep
// their payloads alive without retaining a batch of reply headers.
func (r *RandRDetails) readInline(conn *xgb.Conn, requests []byte) bool {
	var frames [xgb.InlineReadLimit]xgb.InlineReply
	if !conn.ReadInlineBatch(requests, frames[:r.outputCount+len(r.controllers)]) {
		return false
	}
	r.outputs = make([]inventoryReply[RandROutputInfo], r.outputCount)
	for i := range r.outputs {
		f := &frames[i]
		r.outputs[i].value, r.outputs[i].err = decodeOutputInfo(f.Header[:], f.Payload, f.Err)
	}
	r.crtcs = make([]inventoryReply[RandRCrtcInfo], len(r.controllers))
	for i := range r.crtcs {
		f := &frames[r.outputCount+i]
		r.crtcs[i].value, r.crtcs[i].err = decodeCrtcInfo(f.Header[:], f.Payload, f.Err)
	}
	return true
}
