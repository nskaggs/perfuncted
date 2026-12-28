package capture

import "context"

// StreamTarget selects either an output or an exact compositor-issued toplevel.
type StreamTarget struct {
	Output              string
	FocusedOutput       bool
	SessionID, Toplevel string
}

// StreamSource belongs to one session stream. Check runs at handoff.
type StreamSource[T any] interface {
	Capture(context.Context) (T, error)
	Check(context.Context) error
	Close() error
}

// StreamOpener is embedded privately by backends supporting native image
// streams. Only session code can retrieve the factory through the private method.
type StreamOpener[T any] func(context.Context, StreamTarget) (StreamSource[T], error)

func (o StreamOpener[T]) streamOpener() StreamOpener[T] { return o }

// NativeStream returns nil for backends without native image streaming.
func NativeStream[T any](backend any) StreamOpener[T] {
	if b, ok := backend.(interface{ streamOpener() StreamOpener[T] }); ok {
		return b.streamOpener()
	}
	return nil
}
