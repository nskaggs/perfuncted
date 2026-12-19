package sessioninput

import (
	"context"
	"github.com/nskaggs/perfuncted/v2/input"
)

func (b *state) ReleaseHeldInput(ctx context.Context) error {
	if err := b.admitInput(ctx, "release held input"); err != nil {
		return err
	}
	releaser, ok := b.backend.(interface{ ReleaseHeldInput(context.Context) error })
	if !ok {
		return b.gate.OperationError("release held input", input.ErrNotSupported)
	}
	operationCtx, cancel := b.operationContext(ctx)
	defer cancel()
	return b.gate.OperationError("release held input", releaser.ReleaseHeldInput(operationCtx))
}
