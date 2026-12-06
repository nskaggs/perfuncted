//go:build linux

package screen

import (
	"context"
	"fmt"
	"image"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/output"
)

type x11Resolution struct {
	outputs *output.X11Lister
}

func openX11Resolution(ctx context.Context, display string) (Screenshotter, error) {
	lister, err := output.NewX11ListerContext(ctx, display)
	if err != nil {
		return nil, fmt.Errorf("screen/x11: %w", err)
	}
	return &x11Resolution{outputs: lister}, nil
}

func (*x11Resolution) SupportedOperations() []string { return []string{"resolution"} }

// OutputLister exposes the connection to the resolution command's output capability.
func (b *x11Resolution) OutputLister() output.Lister { return b.outputs }

func (b *x11Resolution) ResolutionWithContext(ctx context.Context) (int, int, error) {
	return b.outputs.RootResolution(ctx)
}

func (*x11Resolution) Grab(context.Context, image.Rectangle) (image.Image, error) {
	return nil, capability.ErrUnsupported
}

func (*x11Resolution) GrabFullHash(context.Context) (uint32, error) {
	return 0, capability.ErrUnsupported
}

func (*x11Resolution) GrabRegionHash(context.Context, image.Rectangle) (uint32, error) {
	return 0, capability.ErrUnsupported
}

func (b *x11Resolution) Close() error {
	return b.outputs.Close()
}
