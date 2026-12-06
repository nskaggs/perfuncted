package xproto

import (
	"context"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
)

// InternAtomsSerial interns short, known atom names in a single request batch.
func InternAtomsSerial(ctx context.Context, reader *xgb.SerialReader, names []string) ([]Atom, error) {
	var requests []byte
	for _, name := range names {
		requests = append(requests, internAtomRequest(nil, false, uint16(len(name)), name)...)
	}
	atoms := make([]Atom, len(names))
	err := reader.ReadFixedBatch(ctx, requests, len(names), func(i int, reply []byte) {
		atoms[i] = internAtomReply(reply).Atom
	})
	return atoms, err
}

// GetPropertySerial reads a property with the same bounds as the request.
func GetPropertySerial(ctx context.Context, reader *xgb.SerialReader, win Window, property, atomType Atom, words uint16) (*GetPropertyReply, error) {
	request := getPropertyRequest(nil, false, win, property, atomType, 0, uint32(words))
	reply, err := reader.ReadPayloadReply(ctx, request, int(words)*4)
	if err != nil {
		return nil, err
	}
	return getPropertyReply(reply)
}
