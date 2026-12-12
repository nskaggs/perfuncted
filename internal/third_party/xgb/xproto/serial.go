package xproto

import (
	"context"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
)

// InternAtomsSerial interns names into caller-owned storage in one checked batch.
func InternAtomsSerial(ctx context.Context, reader *xgb.SerialReader, names []string, atoms []Atom) error {
	size := 0
	for _, name := range names {
		size += 8 + xgb.Pad(len(name))
	}
	requests := make([]byte, size)
	remaining := requests
	for _, name := range names {
		remaining = remaining[encodeInternAtomRequest(remaining, false, uint16(len(name)), name):]
	}
	return reader.ReadFixedBatch(ctx, requests, len(names), func(i int, reply []byte) {
		atoms[i] = Atom(xgb.Get32(reply[8:]))
	})
}

// SerialPropertyRequest is reusable storage for one serialized GetProperty.
type SerialPropertyRequest [getPropertyRequestSize]byte

// Read reads a property with the same bounds as the request.
// The value borrows the private reader’s frame until its next request.
func (request *SerialPropertyRequest) Read(ctx context.Context, reader *xgb.SerialReader, win Window, property, atomType Atom, words uint16) (GetPropertyReply, error) {
	encodeGetPropertyRequest(request[:], false, win, property, atomType, 0, uint32(words))
	reply, err := reader.ReadPayloadReply(ctx, request[:], int(words)*4)
	if err != nil {
		return GetPropertyReply{}, err
	}
	var decoded GetPropertyReply
	if err := decodePropertyReply(reply, &decoded); err != nil {
		return GetPropertyReply{}, err
	}
	return decoded, nil
}
