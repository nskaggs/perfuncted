package xproto

import "github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"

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
		record[0] = 14 // GetGeometry
		xgb.Put16(record[2:], 2)
		xgb.Put32(record[4:], uint32(read.Window))
		record[8] = 40 // TranslateCoordinates
		xgb.Put16(record[10:], 4)
		xgb.Put32(record[12:], uint32(read.Window))
		xgb.Put32(record[16:], uint32(root))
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
