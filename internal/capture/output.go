package capture

import "context"

// OutputSource belongs to one session stream. Check runs at handoff.
type OutputSource[T any] interface {
	Capture(context.Context) (T, error)
	Check(context.Context) error
	Close() error
}

// OutputOpener is embedded privately by backends supporting native output
// streams. Only session code can retrieve the factory through the private method.
type OutputOpener[T any] func(context.Context, string) (OutputSource[T], error)

func (o OutputOpener[T]) outputOpener() OutputOpener[T] { return o }

// NativeOutput returns nil for backends without native output streaming.
func NativeOutput[T any](backend any) OutputOpener[T] {
	if b, ok := backend.(interface{ outputOpener() OutputOpener[T] }); ok {
		return b.outputOpener()
	}
	return nil
}
