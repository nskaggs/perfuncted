package screen

import "github.com/nskaggs/perfuncted/v2/internal/capturepng"

const (
	capturePNGSignature = capturepng.Signature
	maxCaptureAxis      = capturepng.MaxAxis
	maxCapturePixels    = capturepng.MaxPixels
)

func validCaptureDimensions(width, height uint64) bool {
	return capturepng.ValidDimensions(width, height)
}
