package xproto

import "github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"

// QueryPointerCallerWrite submits a checked pointer query from the caller.
func QueryPointerCallerWrite(c *xgb.Conn, Window Window) QueryPointerCookie {
	cookie := c.NewCookie(true, true)
	c.WriteCheckedRequest(queryPointerRequest(c, Window), cookie)
	return QueryPointerCookie{cookie}
}
