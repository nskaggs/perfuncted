package xproto

import "github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"

// VisitDeletedProperty issues a checked GetProperty with deletion enabled.
// The callback consumes the reply payload before another request can use the stream.
func VisitDeletedProperty(c *xgb.Conn, window Window, property Atom, words uint32, visit xgb.ReplyPayloadVisitor) error {
	request := getPropertyRequest(c, true, window, property, GetPropertyTypeAny, 0, words)
	return c.ReadReplyPayload(request, visit)
}
