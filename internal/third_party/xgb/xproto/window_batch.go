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
	Geometry    GetGeometryCookie
	Translation TranslateCoordinatesCookie
	Properties  [6]GetPropertyCookie
}

// WindowAttributesBatchLimit bounds the pending replies of a root-child scan.
const WindowAttributesBatchLimit = 96

// ReadWindowAttributes sends checked attribute requests in input order.
func ReadWindowAttributes(c *xgb.Conn, windows []Window, dst []GetWindowAttributesCookie) {
	const recordSize = 8
	var storage [WindowAttributesBatchLimit]*xgb.Cookie
	cookies := storage[:len(windows)]
	c.NewCheckedReplyBatch(cookies)
	wire := make([]byte, len(windows)*recordSize)
	for i, window := range windows {
		encodeWindowAttributes(wire[i*recordSize:], window)
		dst[i] = GetWindowAttributesCookie{cookies[i]}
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
	reply, err := cook.Cookie.Reply()
	if err != nil {
		return false, err
	}
	// The fixed-size core reply includes 12 bytes after the 32-byte header.
	if len(reply) < 44 {
		return false, errors.New("missing or truncated client window attributes")
	}
	return xgb.Get16(reply[12:14]) == WindowClassInputOutput &&
		reply[26] == MapStateViewable && reply[27] != 1, nil
}

// ReadRootMembership sends the advisory list followed by the fallback tree
// and target attributes. Only use the latter replies if the list is absent.
func ReadRootMembership(c *xgb.Conn, root, target Window, clientList Atom, limit uint32) (GetPropertyCookie, QueryTreeCookie, GetWindowAttributesCookie) {
	var cookies [3]*xgb.Cookie
	c.NewCheckedReplyBatch(cookies[:])
	wire := make([]byte, getPropertyRequestSize+16)
	encodeGetPropertyRequest(wire, false, root, clientList, AtomWindow, 0, limit)
	tree := wire[getPropertyRequestSize:]
	tree[0] = 15 // QueryTree
	xgb.Put16(tree[2:], 2)
	xgb.Put32(tree[4:], uint32(root))
	encodeWindowAttributes(tree[8:], target)
	c.NewRequestBatch(wire, cookies[:])
	return GetPropertyCookie{cookies[0]}, QueryTreeCookie{cookies[1]}, GetWindowAttributesCookie{cookies[2]}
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
	var storage [WindowBoundsBatchLimit * 3]*xgb.Cookie
	cookies := storage[:len(windows)*3]
	c.NewCheckedReplyBatch(cookies)
	wire := make([]byte, len(windows)*recordSize)
	for i, window := range windows {
		record := wire[i*recordSize:]
		encodeWindowAttributes(record, window)
		encodeWindowGeometryAndTranslation(record[8:], window, root)
		base := i * 3
		dst[i] = WindowBoundsCookies{
			Attributes:  GetWindowAttributesCookie{cookies[base]},
			Geometry:    GetGeometryCookie{cookies[base+1]},
			Translation: TranslateCoordinatesCookie{cookies[base+2]},
		}
	}
	c.NewRequestBatch(wire, cookies)
}

// ReadWindowBatch sends checked geometry, translation and property requests
// together, preserving the caller's record and property order.
func ReadWindowBatch(c *xgb.Conn, root Window, reads []WindowRead, dst []WindowReadCookies) {
	const properties = 6
	const recordSize = 8 + 16 + properties*getPropertyRequestSize
	var storage [WindowReadBatchLimit * (2 + properties)]*xgb.Cookie
	cookies := storage[:len(reads)*(2+properties)]
	c.NewCheckedReplyBatch(cookies)
	wire := make([]byte, len(reads)*recordSize)
	for i, read := range reads {
		record := wire[i*recordSize:]
		encodeWindowGeometryAndTranslation(record, read.Window, root)
		base := i * (2 + properties)
		dst[i].Geometry = GetGeometryCookie{cookies[base]}
		dst[i].Translation = TranslateCoordinatesCookie{cookies[base+1]}
		for j, prop := range read.Properties {
			encodeGetPropertyRequest(record[24+j*getPropertyRequestSize:], false, read.Window, prop.Property, prop.Type, 0, prop.Length)
			dst[i].Properties[j] = GetPropertyCookie{cookies[base+2+j]}
		}
	}
	c.NewRequestBatch(wire, cookies)
}

// ReadWindowSnapshot sends the root membership and focus reads with a single
// client's geometry and properties. All replies use checked request cookies.
func ReadWindowSnapshot(c *xgb.Conn, root Window, roots [2]PropertyRead, read WindowRead) ([2]GetPropertyCookie, WindowReadCookies) {
	const geometryBytes = 24
	var cookies [2 + 2 + 6]*xgb.Cookie
	c.NewCheckedReplyBatch(cookies[:])
	wire := make([]byte, geometryBytes+(len(roots)+len(read.Properties))*getPropertyRequestSize)
	var rootReplies [len(roots)]GetPropertyCookie
	for i, property := range roots {
		encodeGetPropertyRequest(wire[i*getPropertyRequestSize:], false, root, property.Property, property.Type, 0, property.Length)
		rootReplies[i] = GetPropertyCookie{cookies[i]}
	}
	record := wire[len(roots)*getPropertyRequestSize:]
	encodeWindowGeometryAndTranslation(record, read.Window, root)
	result := WindowReadCookies{
		Geometry:    GetGeometryCookie{cookies[len(roots)]},
		Translation: TranslateCoordinatesCookie{cookies[len(roots)+1]},
	}
	for i, property := range read.Properties {
		encodeGetPropertyRequest(record[geometryBytes+i*getPropertyRequestSize:], false, read.Window, property.Property, property.Type, 0, property.Length)
		result.Properties[i] = GetPropertyCookie{cookies[len(roots)+2+i]}
	}
	c.NewRequestBatch(wire, cookies[:])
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
