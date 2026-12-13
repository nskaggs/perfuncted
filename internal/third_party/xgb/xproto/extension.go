package xproto

import "github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"

// LookupExtension returns the checked reply for a generated extension name.
// Setup waits for this answer before issuing any extension requests.
func LookupExtension(c *xgb.Conn, name string) (*QueryExtensionReply, error) {
	wire := queryExtensionRequest(c, uint16(len(name)), name)
	var replies [1]xgb.InlineReply
	if c.ReadInlineBatch(wire, replies[:]) {
		if err := replies[0].Err; err != nil {
			return nil, err
		}
		return queryExtensionReply(replies[0].Header[:]), nil
	}
	// Earlier cookies still need the dispatcher. A declined inline batch
	// has not submitted the request, so send the same frame exactly once.
	cookie := c.NewCookie(true, true)
	c.WriteCheckedRequest(wire, cookie)
	return (QueryExtensionCookie{cookie}).Reply()
}
