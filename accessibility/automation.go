package accessibility

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

func (b *dbusBackend) mutation(ctx context.Context, id NodeID, iface, method string, args ...any) error {
	if err := mutationContext(ctx, method); err != nil {
		return err
	}
	if b != nil && b.callOverride != nil {
		if err := b.validateHandle(id); err != nil {
			return err
		}
		_, err := b.callOverride(ctx, id, iface+"."+method, args)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return normalizeMutationError(iface, method, err)
	}
	obj, err := b.object(id)
	if err != nil {
		return err
	}
	call := obj.CallWithContext(ctx, iface+"."+method, 0, args...)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if call.Err != nil {
		return normalizeMutationError(iface, method, call.Err)
	}
	return nil
}

func (b *dbusBackend) mutationBool(ctx context.Context, id NodeID, iface, method string, args ...any) error {
	if err := mutationContext(ctx, method); err != nil {
		return err
	}
	if b != nil && b.callOverride != nil {
		if err := b.validateHandle(id); err != nil {
			return err
		}
		result, err := b.callOverride(ctx, id, iface+"."+method, args)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if normalizedErr := normalizeMutationError(iface, method, err); normalizedErr != nil {
			return normalizedErr
		}
		accepted, ok := result.(bool)
		if !ok {
			return fmt.Errorf("accessibility: %s.%s returned malformed result %T", iface, method, result)
		}
		if !accepted {
			return ErrMutationRejected
		}
		return nil
	}
	obj, err := b.object(id)
	if err != nil {
		return err
	}
	var accepted bool
	call := obj.CallWithContext(ctx, iface+"."+method, 0, args...)
	err = call.Store(&accepted)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return normalizeMutationError(iface, method, err)
	}
	if !accepted {
		return ErrMutationRejected
	}
	return nil
}

func mutationContext(ctx context.Context, method string) error {
	if ctx == nil {
		return fmt.Errorf("accessibility: %s: nil context", method)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func normalizeMutationError(iface, method string, err error) error {
	if err == nil {
		return nil
	}
	// godbus renders the error body as text when present. Use the D-Bus
	// error name so an empty or translated body cannot hide the capability.
	busErr, ok := errors.AsType[dbus.Error](err)
	if !ok {
		if pointer, found := errors.AsType[*dbus.Error](err); found && pointer != nil {
			busErr = *pointer
		}
	}
	switch busErr.Name {
	case "org.freedesktop.DBus.Error.UnknownMethod",
		"org.freedesktop.DBus.Error.UnknownInterface",
		"org.freedesktop.DBus.Error.NotSupported":
		return fmt.Errorf("%w: %s.%s", ErrUnsupported, iface, method)
	}
	return fmt.Errorf("accessibility: %s.%s: %w", iface, method, err)
}

// actionMetadataWire mirrors the localized fields returned by Action.GetActions.
type actionMetadataWire struct {
	LocalizedName string
	Description   string
	KeyBinding    string
}

func (b *dbusBackend) actionMetadata(ctx context.Context, id NodeID) ([]Action, error) {
	if err := mutationContext(ctx, "GetActions"); err != nil {
		return nil, err
	}
	var wire []actionMetadataWire
	if b != nil && b.callOverride != nil {
		if err := b.validateHandle(id); err != nil {
			return nil, err
		}
		result, err := b.callOverride(ctx, id, actionIface+".GetActions", nil)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if normalizedErr := normalizeMutationError(actionIface, "GetActions", err); normalizedErr != nil {
			return nil, normalizedErr
		}
		var ok bool
		wire, ok = result.([]actionMetadataWire)
		if !ok {
			return nil, fmt.Errorf("accessibility: %s.GetActions returned malformed result %T", actionIface, result)
		}
	} else {
		if _, err := b.object(id); err != nil {
			return nil, err
		}
		if err := b.call(ctx, id, actionIface+".GetActions", nil, &wire); err != nil {
			return nil, normalizeMutationError(actionIface, "GetActions", err)
		}
	}
	return convertActionMetadata(wire), nil
}

func convertActionMetadata(wire []actionMetadataWire) []Action {
	actions := make([]Action, len(wire))
	for i, action := range wire {
		actions[i] = Action{
			Index:         int32(i),
			LocalizedName: action.LocalizedName,
			Description:   action.Description,
			KeyBinding:    action.KeyBinding,
		}
	}
	return actions
}

func (b *dbusBackend) actionName(ctx context.Context, id NodeID, index int32) (string, error) {
	if err := mutationContext(ctx, "GetName"); err != nil {
		return "", err
	}
	if b != nil && b.callOverride != nil {
		if err := b.validateHandle(id); err != nil {
			return "", err
		}
		result, err := b.callOverride(ctx, id, actionIface+".GetName", []any{index})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if normalizedErr := normalizeMutationError(actionIface, "GetName", err); normalizedErr != nil {
			return "", normalizedErr
		}
		name, ok := result.(string)
		if !ok {
			return "", fmt.Errorf("accessibility: %s.GetName returned malformed result %T", actionIface, result)
		}
		return name, nil
	}
	if _, err := b.object(id); err != nil {
		return "", err
	}
	var name string
	if err := b.call(ctx, id, actionIface+".GetName", []any{index}, &name); err != nil {
		return "", normalizeMutationError(actionIface, "GetName", err)
	}
	return name, nil
}

func (b *dbusBackend) InvokeAction(ctx context.Context, id NodeID, index int32) error {
	actions, err := b.actionMetadata(ctx, id)
	if err != nil {
		return err
	}
	if index < 0 || int(index) >= len(actions) {
		return fmt.Errorf("%w: %d", ErrInvalidAction, index)
	}
	return b.dispatchAction(ctx, id, actions[index])
}

// InvokeActionByName selects one action from a single metadata read, invokes
// its stable index, and returns the exact selected metadata.
func (b *dbusBackend) InvokeActionByName(ctx context.Context, id NodeID, name string) (Action, error) {
	actions, err := b.actionMetadata(ctx, id)
	if err != nil {
		return Action{}, err
	}
	want := strings.TrimSpace(name)
	if want == "" {
		return Action{}, ErrNotFound
	}
	var chosen Action
	found := false
	readCtx := ctx
	if len(actions) > 1 && b.callOverride == nil {
		var cancel context.CancelFunc
		readCtx, cancel = context.WithCancel(ctx)
		defer cancel()
	}
	b.visitActionNames(readCtx, id, actions, func(action *Action, machineName string, nameErr error) bool {
		if nameErr != nil {
			err = fmt.Errorf("accessibility: retrieve machine-readable action name at index %d: %w", action.Index, nameErr)
			return false
		}
		if strings.EqualFold(strings.TrimSpace(machineName), want) {
			if found {
				err = fmt.Errorf("%w: action %q", ErrAmbiguous, want)
				return false
			}
			chosen = *action
			chosen.Name = machineName
			found = true
		}
		return true
	})
	if err != nil {
		return Action{}, err
	}
	if !found {
		return Action{}, ErrNotFound
	}
	// Invoke the index selected from this metadata read. Re-reading actions
	// could select a different operation if the provider changes between calls.
	if err := b.dispatchAction(ctx, id, chosen); err != nil {
		// Canceled actions cannot publish selected provider metadata. For
		// ordinary dispatch failures, preserve the chosen action so callers
		// can diagnose which operation was attempted.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Action{}, err
		}
		return chosen, err
	}
	return chosen, nil
}

func (b *dbusBackend) InvokeDefaultAction(ctx context.Context, id NodeID) (Action, error) {
	actions, err := b.actionMetadata(ctx, id)
	if err != nil {
		return Action{}, err
	}
	if len(actions) == 0 {
		return Action{}, fmt.Errorf("%w: target exposes no AT-SPI actions", ErrUnsupported)
	}
	chosen := actions[0]
	chosen.Name, err = b.actionName(ctx, id, chosen.Index)
	if err != nil {
		return Action{}, fmt.Errorf("accessibility: retrieve machine-readable action name at index %d: %w", chosen.Index, err)
	}
	if verify := contextutil.DefaultActionVerifier(ctx); verify != nil {
		if err := verify(ctx); err != nil {
			return Action{}, &ActionInvocationError{Dispatch: DispatchNotSent, Err: err}
		}
	}
	if err := b.dispatchAction(ctx, id, chosen); err != nil {
		// Canceled actions cannot publish selected provider metadata. For
		// ordinary dispatch failures, preserve the chosen action so callers
		// can diagnose which operation was attempted.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Action{}, err
		}
		return chosen, err
	}
	return chosen, nil
}

func (b *dbusBackend) dispatchAction(ctx context.Context, id NodeID, chosen Action) error {
	if err := mutationContext(ctx, "DoAction"); err != nil {
		return &ActionInvocationError{Dispatch: DispatchNotSent, Err: err}
	}
	if b != nil && b.callOverride != nil {
		if err := b.validateHandle(id); err != nil {
			return &ActionInvocationError{Action: chosen, Dispatch: DispatchNotSent, Err: err}
		}
		result, err := b.callOverride(ctx, id, actionIface+".DoAction", []any{chosen.Index})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return &ActionInvocationError{Dispatch: DispatchUnknown, Err: ctxErr}
		}
		if normalizedErr := normalizeMutationError(actionIface, "DoAction", err); normalizedErr != nil {
			return &ActionInvocationError{Action: chosen, Dispatch: DispatchUnknown, Err: normalizedErr}
		}
		accepted, ok := result.(bool)
		if !ok {
			err := fmt.Errorf("accessibility: %s.DoAction returned malformed result %T", actionIface, result)
			return &ActionInvocationError{Action: chosen, Dispatch: DispatchUnknown, Err: err}
		}
		if !accepted {
			return &ActionInvocationError{Action: chosen, Dispatch: DispatchRejected, Err: ErrMutationRejected}
		}
		return nil
	}
	obj, err := b.object(id)
	if err != nil {
		return &ActionInvocationError{Action: chosen, Dispatch: DispatchNotSent, Err: err}
	}
	call := obj.CallWithContext(ctx, actionIface+".DoAction", 0, chosen.Index)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &ActionInvocationError{Dispatch: DispatchUnknown, Err: ctxErr}
	}
	if call.Err != nil {
		normalizedErr := normalizeMutationError(actionIface, "DoAction", call.Err)
		return &ActionInvocationError{Action: chosen, Dispatch: DispatchUnknown, Err: normalizedErr}
	}
	var accepted bool
	err = call.Store(&accepted)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &ActionInvocationError{Dispatch: DispatchUnknown, Err: ctxErr}
	}
	if err != nil {
		err = normalizeMutationError(actionIface, "DoAction", err)
		return &ActionInvocationError{Action: chosen, Dispatch: DispatchUnknown, Err: err}
	}
	if !accepted {
		return &ActionInvocationError{Action: chosen, Dispatch: DispatchRejected, Err: ErrMutationRejected}
	}
	return nil
}

func (b *dbusBackend) GrabFocus(ctx context.Context, id NodeID) error {
	return b.mutationBool(ctx, id, componentIface, "GrabFocus")
}

func (b *dbusBackend) ScrollTo(ctx context.Context, id NodeID, scrollType ScrollType) error {
	if err := mutationContext(ctx, "ScrollTo"); err != nil {
		return err
	}
	if scrollType > ScrollAnyWhere {
		return fmt.Errorf("accessibility: invalid scroll type %d", scrollType)
	}
	return b.mutationBool(ctx, id, componentIface, "ScrollTo", uint32(scrollType))
}

func (b *dbusBackend) ScrollToPoint(ctx context.Context, id NodeID, coordType CoordType, x, y int) error {
	if err := mutationContext(ctx, "ScrollToPoint"); err != nil {
		return err
	}
	if coordType > CoordTypeParent {
		return fmt.Errorf("accessibility: invalid coordinate type %d", coordType)
	}
	if x < -2147483648 || x > 2147483647 || y < -2147483648 || y > 2147483647 {
		return fmt.Errorf("accessibility: scroll coordinates out of range")
	}
	return b.mutationBool(ctx, id, componentIface, "ScrollToPoint", uint32(coordType), int32(x), int32(y))
}

func (b *dbusBackend) SetPosition(ctx context.Context, id NodeID, x, y int, coordType CoordType) error {
	if err := mutationContext(ctx, "SetPosition"); err != nil {
		return err
	}
	if coordType > CoordTypeParent {
		return fmt.Errorf("accessibility: invalid coordinate type %d", coordType)
	}
	if x < -2147483648 || x > 2147483647 || y < -2147483648 || y > 2147483647 {
		return fmt.Errorf("accessibility: position coordinates out of range")
	}
	return b.mutationBool(ctx, id, componentIface, "SetPosition", int32(x), int32(y), uint32(coordType))
}

func (b *dbusBackend) SetSize(ctx context.Context, id NodeID, width, height int) error {
	if err := mutationContext(ctx, "SetSize"); err != nil {
		return err
	}
	if width < 0 || width > 2147483647 || height < 0 || height > 2147483647 {
		return fmt.Errorf("accessibility: size out of range")
	}
	return b.mutationBool(ctx, id, componentIface, "SetSize", int32(width), int32(height))
}

func (b *dbusBackend) SetExtents(ctx context.Context, id NodeID, x, y, width, height int, coordType CoordType) error {
	if err := mutationContext(ctx, "SetExtents"); err != nil {
		return err
	}
	if coordType > CoordTypeParent {
		return fmt.Errorf("accessibility: invalid coordinate type %d", coordType)
	}
	if x < -2147483648 || x > 2147483647 || y < -2147483648 || y > 2147483647 || width < 0 || width > 2147483647 || height < 0 || height > 2147483647 {
		return fmt.Errorf("accessibility: extents out of range")
	}
	return b.mutationBool(ctx, id, componentIface, "SetExtents", int32(x), int32(y), int32(width), int32(height), uint32(coordType))
}

func (b *dbusBackend) SetValue(ctx context.Context, id NodeID, value float64) error {
	if err := mutationContext(ctx, "SetValue"); err != nil {
		return err
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("accessibility: value must be finite")
	}
	if b != nil && b.callOverride != nil {
		if err := b.validateHandle(id); err != nil {
			return err
		}
		_, err := b.callOverride(ctx, id, propertiesIface+".Set", []any{valueIface, "CurrentValue", dbus.MakeVariant(value)})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return normalizeMutationError(valueIface, "CurrentValue", err)
	}
	obj, err := b.object(id)
	if err != nil {
		return err
	}
	call := obj.CallWithContext(ctx, propertiesIface+".Set", 0, valueIface, "CurrentValue", dbus.MakeVariant(value))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return normalizeMutationError(valueIface, "CurrentValue", call.Err)
}

func (b *dbusBackend) SetTextContents(ctx context.Context, id NodeID, text string) error {
	if err := mutationContext(ctx, "SetTextContents"); err != nil {
		return err
	}
	if err := validateATSPIMutationText(text); err != nil {
		return err
	}
	return b.mutationBool(ctx, id, editableTextIface, "SetTextContents", text)
}

func validateATSPIMutationText(text string) error {
	if !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0 {
		return fmt.Errorf("accessibility: text must be valid UTF-8 without NUL bytes")
	}
	return nil
}

func (b *dbusBackend) InsertText(ctx context.Context, id NodeID, offset int32, text string) error {
	if err := mutationContext(ctx, "InsertText"); err != nil {
		return err
	}
	if offset < 0 {
		return fmt.Errorf("accessibility: invalid text offset %d", offset)
	}
	if err := validateATSPIMutationText(text); err != nil {
		return err
	}
	byteLen := len(text)
	if byteLen > 2147483647 {
		return fmt.Errorf("accessibility: text too long for AT-SPI signed length field (%d bytes)", byteLen)
	}
	wireLen := byteLen
	if byteLen != len([]rune(text)) && b != nil && b.callOverride == nil {
		if toolkit, err := b.toolkitForNode(ctx, id); err == nil {
			wireLen = insertTextWireLength(text, toolkit)
		}
	}
	return b.mutationBool(ctx, id, editableTextIface, "InsertText", offset, text, int32(wireLen))
}

func insertTextWireLength(text, toolkit string) int {
	byteLen := len(text)
	if byteLen == len([]rune(text)) || !strings.EqualFold(strings.TrimSpace(toolkit), "qt") {
		return byteLen
	}
	return len(utf16.Encode([]rune(text)))
}

func (b *dbusBackend) DeleteText(ctx context.Context, id NodeID, start, end int32) error {
	if err := mutationContext(ctx, "DeleteText"); err != nil {
		return err
	}
	if err := validTextRange(start, end); err != nil {
		return err
	}
	return b.mutationBool(ctx, id, editableTextIface, "DeleteText", start, end)
}

func (b *dbusBackend) CopyText(ctx context.Context, id NodeID, start, end int32) error {
	if err := mutationContext(ctx, "CopyText"); err != nil {
		return err
	}
	if err := validTextRange(start, end); err != nil {
		return err
	}
	return b.mutation(ctx, id, editableTextIface, "CopyText", start, end)
}

func (b *dbusBackend) CutText(ctx context.Context, id NodeID, start, end int32) error {
	if err := mutationContext(ctx, "CutText"); err != nil {
		return err
	}
	if err := validTextRange(start, end); err != nil {
		return err
	}
	return b.mutationBool(ctx, id, editableTextIface, "CutText", start, end)
}

func validTextRange(start, end int32) error {
	if start < 0 || end < start {
		return fmt.Errorf("accessibility: invalid text range %d:%d", start, end)
	}
	return nil
}

func (b *dbusBackend) PasteText(ctx context.Context, id NodeID, position int32) error {
	if err := mutationContext(ctx, "PasteText"); err != nil {
		return err
	}
	if position < 0 {
		return fmt.Errorf("accessibility: invalid paste position %d", position)
	}
	return b.mutationBool(ctx, id, editableTextIface, "PasteText", position)
}

func (b *dbusBackend) SetCaretOffset(ctx context.Context, id NodeID, offset int32) error {
	if err := mutationContext(ctx, "SetCaretOffset"); err != nil {
		return err
	}
	if offset < 0 {
		return fmt.Errorf("accessibility: invalid caret offset %d", offset)
	}
	return b.mutationBool(ctx, id, textIface, "SetCaretOffset", offset)
}

func (b *dbusBackend) SetTextSelection(ctx context.Context, id NodeID, selection, start, end int32) error {
	if err := mutationContext(ctx, "SetTextSelection"); err != nil {
		return err
	}
	if selection < 0 || start < 0 || end < 0 {
		return fmt.Errorf("accessibility: invalid text selection indices (selection=%d, start=%d, end=%d)", selection, start, end)
	}
	if end < start {
		return fmt.Errorf("accessibility: text selection end %d before start %d", end, start)
	}
	return b.mutationBool(ctx, id, textIface, "SetSelection", selection, start, end)
}

func (b *dbusBackend) AddTextSelection(ctx context.Context, id NodeID, start, end int32) error {
	if err := mutationContext(ctx, "AddTextSelection"); err != nil {
		return err
	}
	if start < 0 || end < 0 {
		return fmt.Errorf("accessibility: invalid text selection range (start=%d, end=%d)", start, end)
	}
	if end < start {
		return fmt.Errorf("accessibility: text selection end %d before start %d", end, start)
	}
	return b.mutationBool(ctx, id, textIface, "AddSelection", start, end)
}

func (b *dbusBackend) RemoveTextSelection(ctx context.Context, id NodeID, selection int32) error {
	if err := mutationContext(ctx, "RemoveTextSelection"); err != nil {
		return err
	}
	if selection < 0 {
		return fmt.Errorf("accessibility: invalid selection index %d", selection)
	}
	return b.mutationBool(ctx, id, textIface, "RemoveSelection", selection)
}

type documentTextSelectionWire struct {
	StartObject   objectRef
	StartOffset   int32
	EndObject     objectRef
	EndOffset     int32
	StartIsActive bool
}

// SetTextSelections uses the AT-SPI 2.52 Document wire shape
// a((so)i(so)ib). The provider validates that both endpoints are descendants
// of the document; this layer rejects malformed or stale endpoint handles
// before their raw D-Bus references are encoded.
func (b *dbusBackend) SetTextSelections(ctx context.Context, id NodeID, selections []DocumentTextSelection) error {
	if err := mutationContext(ctx, "SetTextSelections"); err != nil {
		return err
	}
	if err := b.validateHandle(id); err != nil {
		return err
	}
	if len(selections) == 0 {
		return fmt.Errorf("accessibility: document selections list must not be empty")
	}
	wire := make([]documentTextSelectionWire, len(selections))
	for i, selection := range selections {
		if err := b.validateHandle(selection.StartObject); err != nil {
			return fmt.Errorf("accessibility: document selection %d start: %w", i, err)
		}
		if err := b.validateHandle(selection.EndObject); err != nil {
			return fmt.Errorf("accessibility: document selection %d end: %w", i, err)
		}
		if selection.StartOffset < 0 || selection.EndOffset < 0 {
			return fmt.Errorf("accessibility: document selection %d has negative offset", i)
		}
		// Offsets are local to a Text object. Within the same object a
		// selection's end must not precede its start; across distinct
		// objects their numeric offsets cannot be ordered locally.
		if selection.StartObject == selection.EndObject && selection.EndOffset < selection.StartOffset {
			return fmt.Errorf("accessibility: document selection %d end offset before start", i)
		}
		wire[i] = documentTextSelectionWire{
			StartObject:   objectRef{BusName: selection.StartObject.BusName, ObjectPath: dbus.ObjectPath(selection.StartObject.ObjectPath)},
			StartOffset:   selection.StartOffset,
			EndObject:     objectRef{BusName: selection.EndObject.BusName, ObjectPath: dbus.ObjectPath(selection.EndObject.ObjectPath)},
			EndOffset:     selection.EndOffset,
			StartIsActive: selection.StartIsActive,
		}
	}
	return b.mutationBool(ctx, id, documentIface, "SetTextSelections", wire)
}

func (b *dbusBackend) SelectChild(ctx context.Context, id NodeID, index int32) error {
	if err := mutationContext(ctx, "SelectChild"); err != nil {
		return err
	}
	if index < 0 {
		return fmt.Errorf("accessibility: invalid child index %d", index)
	}
	return b.mutationBool(ctx, id, selectionIface, "SelectChild", index)
}

func (b *dbusBackend) DeselectChild(ctx context.Context, id NodeID, index int32) error {
	if err := mutationContext(ctx, "DeselectChild"); err != nil {
		return err
	}
	if index < 0 {
		return fmt.Errorf("accessibility: invalid child index %d", index)
	}
	return b.mutationBool(ctx, id, selectionIface, "DeselectChild", index)
}

func (b *dbusBackend) SelectAll(ctx context.Context, id NodeID) error {
	return b.mutationBool(ctx, id, selectionIface, "SelectAll")
}

func (b *dbusBackend) ClearSelection(ctx context.Context, id NodeID) error {
	return b.mutationBool(ctx, id, selectionIface, "ClearSelection")
}

func (b *dbusBackend) DeselectSelectedChild(ctx context.Context, id NodeID) error {
	return b.mutationBool(ctx, id, selectionIface, "DeselectSelectedChild", int32(0))
}

func (b *dbusBackend) SelectRow(ctx context.Context, id NodeID, row int32) error {
	if err := mutationContext(ctx, "SelectRow"); err != nil {
		return err
	}
	if row < 0 {
		return fmt.Errorf("accessibility: invalid row index %d", row)
	}
	return b.mutationBool(ctx, id, tableIface, "AddRowSelection", row)
}

func (b *dbusBackend) DeselectRow(ctx context.Context, id NodeID, row int32) error {
	if err := mutationContext(ctx, "DeselectRow"); err != nil {
		return err
	}
	if row < 0 {
		return fmt.Errorf("accessibility: invalid row index %d", row)
	}
	return b.mutationBool(ctx, id, tableIface, "RemoveRowSelection", row)
}

func (b *dbusBackend) SelectColumn(ctx context.Context, id NodeID, column int32) error {
	if err := mutationContext(ctx, "SelectColumn"); err != nil {
		return err
	}
	if column < 0 {
		return fmt.Errorf("accessibility: invalid column index %d", column)
	}
	return b.mutationBool(ctx, id, tableIface, "AddColumnSelection", column)
}

func (b *dbusBackend) DeselectColumn(ctx context.Context, id NodeID, column int32) error {
	if err := mutationContext(ctx, "DeselectColumn"); err != nil {
		return err
	}
	if column < 0 {
		return fmt.Errorf("accessibility: invalid column index %d", column)
	}
	return b.mutationBool(ctx, id, tableIface, "RemoveColumnSelection", column)
}

var _ Automation = (*dbusBackend)(nil)
