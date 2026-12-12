package xproto

import (
	"io"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
)

// GetImagePayload sends a checked GetImage without materializing the image.
func GetImagePayload(c *xgb.Conn, format byte, drawable Drawable, x, y int16, width, height uint16, mask uint32, visit func(depth byte, size int, payload io.Reader) error) error {
	return c.ReadReplyPayload(getImageRequest(c, format, drawable, x, y, width, height, mask), func(header []byte, payload io.Reader) error {
		return visit(header[1], int(xgb.Get32(header[4:]))*4, payload)
	})
}
