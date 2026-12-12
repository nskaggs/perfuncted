package x11

import (
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// RootGeometry is the root window, pixel size and depth of a setup screen.
type RootGeometry struct {
	Root          xproto.Window
	Width, Height uint16
	Depth         byte
}

// ReadRootGeometry reads one screen from a successful X11 setup reply without
// allocating its pixmap formats, allowed depths, or visuals.
func ReadRootGeometry(setup []byte, screen int) (RootGeometry, bool) {
	const (
		setupHeader  = 40
		pixmapFormat = 8
		screenHeader = 40
		depthHeader  = 8
		visual       = 24
	)
	if len(setup) < setupHeader || setup[0] != 1 || screen < 0 || screen >= int(setup[28]) {
		return RootGeometry{}, false
	}
	vendorLength := int(xgb.Get16(setup[24:]))
	paddedVendorLength := (vendorLength + 3) &^ 3
	offset := setupHeader + paddedVendorLength + int(setup[29])*pixmapFormat
	for index := 0; ; index++ {
		if len(setup)-offset < screenHeader {
			return RootGeometry{}, false
		}
		header := setup[offset : offset+screenHeader]
		if index == screen {
			return rootGeometryFromHeader(header), true
		}
		offset += screenHeader
		for range int(header[39]) {
			if len(setup)-offset < depthHeader {
				return RootGeometry{}, false
			}
			offset += depthHeader + int(xgb.Get16(setup[offset+2:]))*visual
		}
	}
}

func rootGeometryFromHeader(header []byte) RootGeometry {
	return RootGeometry{
		Root:   xproto.Window(xgb.Get32(header)),
		Width:  xgb.Get16(header[20:]),
		Height: xgb.Get16(header[22:]),
		Depth:  header[38],
	}
}
