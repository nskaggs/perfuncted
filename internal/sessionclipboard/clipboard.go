// Package sessionclipboard owns the session-scoped clipboard backend.
package sessionclipboard

import (
	"context"

	"github.com/nskaggs/perfuncted/v2/clipboard"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/util"
)

// Owner is private to the module; a session constructs and closes it.
type Owner struct {
	backend clipboard.Clipboard
	gate    capability.Admission
	writes  chan struct{}
}

func New(gate capability.Admission, backend clipboard.Clipboard) *Owner {
	owner := &Owner{gate: gate}
	owner.Install(backend)
	return owner
}

// Install is used only during unpublished session construction.
func (o *Owner) Install(backend clipboard.Clipboard) {
	o.backend = backend
	if backend != nil && o.writes == nil {
		o.writes = make(chan struct{}, 1)
	}
}
func (o *Owner) CheckAvailable(operation string) error {
	if o == nil || o.gate == nil {
		return capability.ErrNilSession
	}
	return o.gate.CheckBackend(operation, o.backend)
}
func (o *Owner) Get(ctx context.Context) (string, error) {
	if err := o.CheckAvailable("get"); err != nil {
		return "", err
	}
	return capability.Read(ctx, o.gate, "clipboard", "get", o.backend.Get)
}
func (o *Owner) GetPrimary(ctx context.Context) (string, error) {
	if err := o.CheckAvailable("get-primary"); err != nil {
		return "", err
	}
	reader, ok := o.backend.(clipboard.PrimaryReader)
	if !ok {
		return "", o.gate.OperationError("get-primary", clipboard.ErrPrimaryUnsupported)
	}
	return capability.Read(ctx, o.gate, "clipboard", "get-primary", reader.GetPrimary)
}

func (o *Owner) Set(ctx context.Context, text string) error {
	return o.SetAndUse(ctx, text, nil)
}

// SetAndUse holds the session's clipboard write slot through an optional
// consumer, keeping another write from changing the staged selection.
func (o *Owner) SetAndUse(ctx context.Context, text string, use func(context.Context) error) error {
	if err := o.CheckAvailable("set"); err != nil {
		return err
	}
	if contextutil.ClipboardRequiresUnsetSelection(ctx) {
		backend, ok := o.backend.(interface{ SupportsClipboardOwnerRelease() bool })
		if !ok || !backend.SupportsClipboardOwnerRelease() {
			return o.gate.OperationError("set", capability.ErrUnsupported)
		}
	}
	writeCtx, cancel := o.gate.BackendContext(ctx)
	defer cancel()
	select {
	case <-writeCtx.Done():
		return writeCtx.Err()
	case o.writes <- struct{}{}:
		defer func() { <-o.writes }()
	}
	if err := capability.Write(writeCtx, o.gate, "clipboard", "set", func(ctx context.Context) error { return o.backend.Set(ctx, text) }); err != nil {
		return err
	}
	if use != nil {
		return use(ctx)
	}
	return nil
}
func (o *Owner) Close() error {
	if o == nil || util.IsNil(o.backend) {
		return nil
	}
	return o.backend.Close()
}
