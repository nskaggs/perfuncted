package input

import "github.com/nskaggs/perfuncted/v2/internal/capability"

func supportedOperations(pointerLocation, coordinateSpace bool, additionalExclusions ...string) []string {
	exclude := append([]string(nil), additionalExclusions...)
	if !pointerLocation {
		exclude = append(exclude, "pointer-location")
	}
	if !coordinateSpace {
		exclude = append(exclude, "pointer-coordinate-space")
	}
	return capability.Operations("input", exclude...)
}

// SupportedOperations reports operations that are executable by the selected
// backend. It is consumed by the parent Session when publishing capability
// status; it is not a second dispatch table.
func (b *XTestBackend) SupportedOperations() []string {
	if b != nil && b.scopedPointer != nil {
		pointer := b.scopedPointer
		switch {
		case pointer.move && pointer.query:
			return []string{"pointer", "pointer-location"}
		case pointer.move:
			return []string{"pointer"}
		default:
			return []string{"pointer-location"}
		}
	}
	return append(supportedOperations(true, false), "release held input")
}

// SupportedOperations reports operations that are executable by the selected
// backend. uinput cannot query the current pointer location, and writing to
// /dev/uinput offers no completion barrier, so this backend omits sync.
func (b *UinputBackend) SupportedOperations() []string {
	return supportedOperations(false, b != nil && b.verifiedSingleLogicalOutput, "sync")
}

// SupportedOperations reports operations that are executable by the selected
// backend. The virtual Wayland backend cannot query the current pointer, and a
// virtual-input request offers no completion barrier, so this backend omits
// sync.
func (b *WlVirtualBackend) SupportedOperations() []string {
	if b != nil && b.pointerOnly {
		return supportedOperations(false, true, "sync", "keyboard", "type-literal")
	}
	if b != nil && b.keyboardOnly {
		return []string{"keyboard", "type-literal"}
	}
	return append(supportedOperations(false, true, "sync"), "release held input")
}

// SupportedOperations reports the input surface provided by the GNOME Shell
// virtual-device backend. Mutter does not expose a completion barrier for
// virtual-input tasks, so this backend deliberately omits sync.
func (b *GnomeNativeBackend) SupportedOperations() []string {
	return append(capability.Operations("input", "sync"), "release held input")
}
