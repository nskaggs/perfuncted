package xproto

import "github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"

// PropertyReadBatchLimit bounds the number of pending property replies.
const PropertyReadBatchLimit = 64

type PropertyRead struct {
	Window         Window
	Property, Type Atom
	Length         uint32
}

// GetPropertyBatch issues a bounded batch of checked reads from offset zero.
func GetPropertyBatch(c *xgb.Conn, reads []PropertyRead, dst []GetPropertyCookie) {
	if len(reads) == 0 {
		return
	}
	wire := make([]byte, len(reads)*getPropertyRequestSize)
	cookies := checkedBatch(c, len(reads), PropertyReadBatchLimit)
	encodePropertyReads(wire, reads, dst, cookies)
	c.NewRequestBatch(wire, cookies)
}

// GetGeometryAndProperties sends checked property reads followed by a geometry read.
func GetGeometryAndProperties(c *xgb.Conn, drawable Drawable, reads []PropertyRead, dst []GetPropertyCookie) GetGeometryCookie {
	propertyBytes := len(reads) * getPropertyRequestSize
	wire := make([]byte, propertyBytes+8)
	cookies := checkedBatch(c, len(reads)+1, PropertyReadBatchLimit+1)
	encodePropertyReads(wire, reads, dst, cookies)
	encodeGeometryRead(wire[propertyBytes:], drawable)
	c.NewRequestBatch(wire, cookies)
	return GetGeometryCookie{cookies.Cookie(len(reads))}
}

// CompletedProperty stores a checked result and owns the reply frame through
// the decoded value. Its storage is independent of later inline batches.
type CompletedProperty struct {
	reply GetPropertyReply
	err   error
}

func (r *CompletedProperty) Reply() (*GetPropertyReply, error) {
	if r.err != nil {
		return nil, r.err
	}
	return &r.reply, nil
}

type CompletedGeometry xgb.InlineReply

func (r CompletedGeometry) Reply() (*GetGeometryReply, error) {
	if r.Err != nil {
		return nil, r.Err
	}
	return getGeometryReply(r.Frame), nil
}

const InlinePropertyReadLimit = xgb.InlineReadLimit - 1

// ReadInlineProperties attempts a short batch on the synchronous connection.
// A non-nil geometry requests the drawable's geometry after the properties.
func ReadInlineProperties(c *xgb.Conn, reads []PropertyRead, dst []CompletedProperty, drawable Drawable, geometry *CompletedGeometry) bool {
	if len(reads) > InlinePropertyReadLimit {
		return false
	}
	var request [InlinePropertyReadLimit*getPropertyRequestSize + 8]byte
	var replies [xgb.InlineReadLimit]xgb.InlineReply
	propertyBytes := len(reads) * getPropertyRequestSize
	for i, read := range reads {
		encodeGetPropertyRequest(request[i*getPropertyRequestSize:], false, read.Window, read.Property, read.Type, 0, read.Length)
	}
	size, count := propertyBytes, len(reads)
	if geometry != nil {
		encodeGeometryRead(request[propertyBytes:], drawable)
		size += 8
		count++
	}
	if !c.ReadInlineBatch(request[:size], replies[:count]) {
		return false
	}
	completeProperties(dst[:len(reads)], replies[:len(reads)])
	if geometry != nil {
		*geometry = CompletedGeometry(replies[len(reads)])
	}
	return true
}

// SendEventAndReadInlineProperties fences a checked SendEvent with a bounded
// batch of checked property replies. Read errors belong to their own replies.
func SendEventAndReadInlineProperties(c *xgb.Conn, event [44]byte, reads []PropertyRead, dst []CompletedProperty) (bool, error) {
	const limit = 3
	if len(reads) == 0 || len(reads) > limit {
		return false, nil
	}
	var request [44 + limit*getPropertyRequestSize]byte
	copy(request[:], event[:])
	for i, read := range reads {
		encodeGetPropertyRequest(request[44+i*getPropertyRequestSize:], false, read.Window, read.Property, read.Type, 0, read.Length)
	}
	var replies [limit + 1]xgb.InlineReply
	if !c.ReadInlineBatchAfterVoid(request[:44+len(reads)*getPropertyRequestSize], replies[:1+len(reads)]) {
		return false, nil
	}
	completeProperties(dst[:len(reads)], replies[1:1+len(reads)])
	return true, replies[0].Err
}

func completeProperties(dst []CompletedProperty, replies []xgb.InlineReply) {
	for i := range dst {
		var result CompletedProperty
		result.err = replies[i].Err
		if result.err == nil {
			result.err = decodePropertyReply(replies[i].Frame, &result.reply)
		}
		dst[i] = result
	}
}

func encodeGeometryRead(record []byte, drawable Drawable) {
	record[0] = 14 // GetGeometry
	xgb.Put16(record[2:], 2)
	xgb.Put32(record[4:], uint32(drawable))
}

func encodePropertyReads(wire []byte, reads []PropertyRead, dst []GetPropertyCookie, cookies xgb.CheckedReplyBatch) {
	for i, read := range reads {
		encodeGetPropertyRequest(wire[i*getPropertyRequestSize:], false, read.Window, read.Property, read.Type, 0, read.Length)
		dst[i] = GetPropertyCookie{cookies.Cookie(i)}
	}
}

// InternAtomBatch issues checked intern requests together, creating missing
// atoms in the caller's order.
func InternAtomBatch(c *xgb.Conn, names []string, dst []InternAtomCookie) {
	if len(names) == 0 {
		return
	}
	size := 0
	for _, name := range names {
		size += 8 + xgb.Pad(len(name))
	}
	wire := make([]byte, size)
	cookies := checkedBatch(c, len(names), 32)
	remaining := wire
	for i, name := range names {
		n := encodeInternAtomRequest(remaining, false, uint16(len(name)), name)
		remaining = remaining[n:]
		dst[i] = InternAtomCookie{cookies.Cookie(i)}
	}
	c.NewRequestBatch(wire, cookies)
}

func checkedBatch(c *xgb.Conn, count, limit int) xgb.CheckedReplyBatch {
	if count > limit {
		panic("xproto: reply batch exceeds request limit")
	}
	return c.NewCheckedReplyBatch(count)
}
