package xproto

import (
	"errors"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
)

// WindowReadBatchLimit bounds pending replies for one full inventory group.
const WindowReadBatchLimit = 6

type WindowRead struct {
	Window     Window
	Properties [6]PropertyRead
}

type WindowReadCookies struct {
	Attributes  GetWindowAttributesCookie
	Geometry    GetGeometryCookie
	Translation TranslateCoordinatesCookie
	Properties  [6]GetPropertyCookie
}

// WindowAttributesBatchLimit bounds the pending replies of a root-child scan.
const WindowAttributesBatchLimit = 96

// ReadWindowAttributes sends checked attribute requests in input order.
func ReadWindowAttributes(c *xgb.Conn, windows []Window, dst []GetWindowAttributesCookie) {
	const recordSize = 8
	cookies := checkedBatch(c, len(windows), WindowAttributesBatchLimit)
	wire := make([]byte, len(windows)*recordSize)
	for i, window := range windows {
		encodeWindowAttributes(wire[i*recordSize:], window)
		dst[i] = GetWindowAttributesCookie{cookies.Cookie(i)}
	}
	c.NewRequestBatch(wire, cookies)
}

func encodeWindowAttributes(record []byte, window Window) {
	record[0] = 3 // GetWindowAttributes
	xgb.Put16(record[2:], 2)
	xgb.Put32(record[4:], uint32(window))
}

// IsMappedClient reads only the eligibility fields of a checked attributes reply.
func (cook GetWindowAttributesCookie) IsMappedClient() (bool, error) {
	reply, err := cook.checkedAttributes()
	if err != nil {
		return false, err
	}
	return xgb.Get16(reply[12:14]) == WindowClassInputOutput &&
		reply[26] == MapStateViewable && reply[27] != 1, nil
}

// CheckedReply decodes the fixed-size core attributes reply after validating its length.
func (cook GetWindowAttributesCookie) CheckedReply() (*GetWindowAttributesReply, error) {
	reply, err := cook.checkedAttributes()
	if err != nil {
		return nil, err
	}
	return getWindowAttributesReply(reply), nil
}

func (cook GetWindowAttributesCookie) checkedAttributes() ([]byte, error) {
	reply, err := cook.Cookie.Reply()
	if err != nil {
		return nil, err
	}
	// The fixed-size core reply includes 12 bytes after the 32-byte header.
	if len(reply) < 44 {
		return nil, errors.New("missing or truncated client window attributes")
	}
	return reply, nil
}

// ReadRootMembership sends the advisory list followed by the fallback tree
// and target attributes. Only use the latter replies if the list is absent.
func ReadRootMembership(c *xgb.Conn, root, target Window, clientList Atom, limit uint32) (GetPropertyCookie, QueryTreeCookie, GetWindowAttributesCookie) {
	cookies := c.NewCheckedReplyBatch(3)
	wire := make([]byte, getPropertyRequestSize+16)
	encodeGetPropertyRequest(wire, false, root, clientList, AtomWindow, 0, limit)
	tree := wire[getPropertyRequestSize:]
	tree[0] = 15 // QueryTree
	xgb.Put16(tree[2:], 2)
	xgb.Put32(tree[4:], uint32(root))
	encodeWindowAttributes(tree[8:], target)
	c.NewRequestBatch(wire, cookies)
	return GetPropertyCookie{cookies.Cookie(0)}, QueryTreeCookie{cookies.Cookie(1)}, GetWindowAttributesCookie{cookies.Cookie(2)}
}

// WindowBoundsBatchLimit bounds three checked reads per selected window.
const WindowBoundsBatchLimit = 8

type WindowBoundsCookies struct {
	Attributes  GetWindowAttributesCookie
	Geometry    GetGeometryCookie
	Translation TranslateCoordinatesCookie
}

// ReadWindowBounds sends attributes, geometry and translation in stack order.
func ReadWindowBounds(c *xgb.Conn, root Window, windows []Window, dst []WindowBoundsCookies) {
	const recordSize = 32
	cookies := checkedBatch(c, len(windows)*3, WindowBoundsBatchLimit*3)
	wire := make([]byte, len(windows)*recordSize)
	for i, window := range windows {
		record := wire[i*recordSize:]
		encodeWindowAttributes(record, window)
		encodeWindowGeometryAndTranslation(record[8:], window, root)
		base := i * 3
		dst[i] = WindowBoundsCookies{
			Attributes:  GetWindowAttributesCookie{cookies.Cookie(base)},
			Geometry:    GetGeometryCookie{cookies.Cookie(base + 1)},
			Translation: TranslateCoordinatesCookie{cookies.Cookie(base + 2)},
		}
	}
	c.NewRequestBatch(wire, cookies)
}

// ReadWindowBatch sends checked attributes, geometry, translation and property requests
// together, preserving the caller's record and property order.
func ReadWindowBatch(c *xgb.Conn, root Window, reads []WindowRead, dst []WindowReadCookies) {
	const properties = 6
	const windowBytes = 8 + 8 + 16
	const recordSize = windowBytes + properties*getPropertyRequestSize
	cookies := checkedBatch(c, len(reads)*(3+properties), WindowReadBatchLimit*(3+properties))
	wire := make([]byte, len(reads)*recordSize)
	for i, read := range reads {
		record := wire[i*recordSize:]
		encodeWindowAttributes(record, read.Window)
		encodeWindowGeometryAndTranslation(record[8:], read.Window, root)
		base := i * (3 + properties)
		dst[i].Attributes = GetWindowAttributesCookie{cookies.Cookie(base)}
		dst[i].Geometry = GetGeometryCookie{cookies.Cookie(base + 1)}
		dst[i].Translation = TranslateCoordinatesCookie{cookies.Cookie(base + 2)}
		for j, prop := range read.Properties {
			encodeGetPropertyRequest(record[windowBytes+j*getPropertyRequestSize:], false, read.Window, prop.Property, prop.Type, 0, prop.Length)
			dst[i].Properties[j] = GetPropertyCookie{cookies.Cookie(base + 3 + j)}
		}
	}
	c.NewRequestBatch(wire, cookies)
}

// ReadWindowSnapshot sends the root membership and focus reads with a single
// client's attributes, geometry and properties. All replies use checked request cookies.
func ReadWindowSnapshot(c *xgb.Conn, root Window, roots [2]PropertyRead, read WindowRead) ([2]GetPropertyCookie, WindowReadCookies) {
	const windowBytes = 8 + 8 + 16
	cookies := c.NewCheckedReplyBatch(len(roots) + 3 + len(read.Properties))
	wire := make([]byte, windowBytes+(len(roots)+len(read.Properties))*getPropertyRequestSize)
	var rootReplies [len(roots)]GetPropertyCookie
	for i, property := range roots {
		encodeGetPropertyRequest(wire[i*getPropertyRequestSize:], false, root, property.Property, property.Type, 0, property.Length)
		rootReplies[i] = GetPropertyCookie{cookies.Cookie(i)}
	}
	record := wire[len(roots)*getPropertyRequestSize:]
	encodeWindowAttributes(record, read.Window)
	encodeWindowGeometryAndTranslation(record[8:], read.Window, root)
	result := WindowReadCookies{
		Attributes:  GetWindowAttributesCookie{cookies.Cookie(len(roots))},
		Geometry:    GetGeometryCookie{cookies.Cookie(len(roots) + 1)},
		Translation: TranslateCoordinatesCookie{cookies.Cookie(len(roots) + 2)},
	}
	for i, property := range read.Properties {
		encodeGetPropertyRequest(record[windowBytes+i*getPropertyRequestSize:], false, read.Window, property.Property, property.Type, 0, property.Length)
		result.Properties[i] = GetPropertyCookie{cookies.Cookie(len(roots) + 3 + i)}
	}
	c.NewRequestBatch(wire, cookies)
	return rootReplies, result
}

func encodeWindowGeometryAndTranslation(record []byte, window, root Window) {
	record[0] = 14 // GetGeometry
	xgb.Put16(record[2:], 2)
	xgb.Put32(record[4:], uint32(window))
	record[8] = 40 // TranslateCoordinates
	xgb.Put16(record[10:], 4)
	xgb.Put32(record[12:], uint32(window))
	xgb.Put32(record[16:], uint32(root))
}
