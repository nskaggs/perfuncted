package accessibility

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/godbus/dbus/v5"
)

const rolePasswordText = 40 // ATSPI_ROLE_PASSWORD_TEXT
const stateSetWords = 2     // AT-SPI encodes a 64-bit state set in two uint32 values.

func (b *dbusBackend) readNode(ctx context.Context, id, parent NodeID, maxText int, allowSensitive bool) (Node, error) {
	return b.readNodeWithCache(ctx, id, parent, maxText, allowSensitive, true, nil)
}

func (b *dbusBackend) readNodeFresh(ctx context.Context, id, parent NodeID, maxText int, allowSensitive bool) (Node, error) {
	return b.readNodeWithCache(ctx, id, parent, maxText, allowSensitive, false, nil)
}

// ReadNodeState reads the exact node's current AT-SPI state without metadata or cache reads.
func (b *dbusBackend) ReadNodeState(ctx context.Context, id NodeID) (Node, error) {
	if ctx == nil {
		return Node{}, errors.New("accessibility: nil context")
	}
	if err := ctx.Err(); err != nil {
		return Node{}, err
	}
	var states []uint32
	if err := b.call(ctx, id, accessibleIface+".GetState", nil, &states); err != nil {
		return Node{}, err
	}
	if err := ctx.Err(); err != nil {
		return Node{}, err
	}
	if err := b.validateHandle(id); err != nil {
		return Node{}, err
	}
	if len(states) != stateSetWords {
		return Node{}, ErrIncompleteSnapshot
	}
	node := Node{ID: id}
	b.applyStates(states, &node)
	if contains(node.States, "defunct") || contains(node.States, "stale") {
		return Node{}, ErrStaleNode
	}
	return node, nil
}

type snapshotChildrenRead struct {
	options   *SnapshotOptions
	depth     int
	call      *dbus.Call
	metadata  nodeMetadataReads
	next      objectRef
	seen      map[NodeID]struct{}
	following prefetchedNodeMetadata
}

type prefetchedNodeMetadata struct {
	id    NodeID
	reads nodeMetadataReads
}

func (b *dbusBackend) readNodeWithCache(ctx context.Context, id, parent NodeID, maxText int, allowSensitive, allowCache bool, children *snapshotChildrenRead) (Node, error) { //nolint:gocyclo // cached and fresh reads share one node assembly and redaction invariant.
	if ctx == nil {
		return Node{}, errors.New("accessibility: nil context")
	}
	if err := ctx.Err(); err != nil {
		return Node{}, err
	}
	expected := id.Generation
	if _, err := b.object(id); err != nil {
		return Node{}, err
	}
	node := Node{ID: id, Parent: parent}
	var item cacheItem
	var found bool
	if allowCache {
		item, found = b.cachedItem(id)
	}
	if found {
		node.Name = item.Name
		node.Description = item.Description
		node.ChildCount = int(maxInt32(item.ChildCount))
		node.RoleID = item.Role
		node.Role = roleName(item.Role)
		node.Interfaces = append([]string(nil), item.Interfaces...)
		b.applyStates(item.States, &node)
	} else {
		var reads nodeMetadataReads
		if children != nil {
			reads = children.metadata
		}
		if err := b.readNodeMetadata(ctx, id, &node, !allowCache, reads); err != nil {
			return Node{}, err
		}
	}
	var attributes *dbus.Call
	var optional nodeOptionalReads
	if !allowCache {
		object, err := b.object(id)
		if err != nil {
			return Node{}, err
		}
		// Start independent attribute, relation, and action reads before
		// waiting for component extents or bounded text.
		attributes = object.GoWithContext(ctx, accessibleIface+".GetAttributes", 0, nil)
		if len(node.Interfaces) > 0 {
			optional.relations = object.GoWithContext(ctx, accessibleIface+".GetRelationSet", 0, nil)
		}
		if b.callOverride == nil && contains(node.Interfaces, actionIface) {
			optional.actions = object.GoWithContext(ctx, actionIface+".GetActions", 0, nil)
		}
		// The walker already knows whether it will read this list. Start it
		// alongside node details and consume it in traversal order.
		if children != nil && node.ChildCount > 0 && !children.options.skipRole(node.Role) &&
			children.options.includesNode(node, children.depth) {
			children.call = object.GoWithContext(ctx, accessibleIface+".GetChildren", 0, nil)
		}
		if children != nil && node.ChildCount == 0 && !children.next.null() && children.next.BusName == id.BusName {
			nextID := b.refID(children.next)
			_, visited := children.seen[nextID]
			if !visited && nextID.Generation == id.Generation {
				// Failed submission falls back to the normal visit and its
				// diagnostics. Only core metadata is requested ahead of time.
				if reads, err := b.beginNodeMetadata(ctx, nextID); err == nil {
					children.following = prefetchedNodeMetadata{id: nextID, reads: reads}
				}
			}
		}
	}
	b.readNodeComponent(ctx, id, node.Interfaces, &node)
	redact := !allowSensitive && b.shouldRedactNodeContent(ctx, id, &node, found)
	if !redact {
		if err := b.readNodeText(ctx, id, node.Interfaces, maxText, !allowCache, &node); err != nil && !allowCache {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s: %v", textIface, err))
		}
	}
	if attributes != nil {
		if err := storeNodeCall(<-attributes.Done, &node.Attributes); err != nil {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s.GetAttributes: %v", accessibleIface, err))
		}
	} else {
		_ = b.call(ctx, id, accessibleIface+".GetAttributes", nil, &node.Attributes)
	}
	if redact {
		redactSensitiveNode(&node)
	}
	b.readNodeOptional(ctx, id, node.Interfaces, &node, optional)
	// Best-effort provider reads intentionally collect warnings, but caller
	// cancellation is not a recoverable missing property: publishing a
	// partially observed node would misrepresent it as a fresh observation.
	if err := ctx.Err(); err != nil {
		return Node{}, err
	}
	if err := b.generationError(expected); err != nil {
		return Node{}, err
	}
	if err := b.validateHandle(id); err != nil {
		return Node{}, err
	}
	return node, nil
}

const (
	nodeNameIndex = iota
	nodeDescriptionIndex
	nodeChildCountIndex
	nodeRoleIndex
	nodeInterfacesIndex
	nodeStateIndex
)

var nodeMetadataFields = [...]string{
	nodeNameIndex:        "Name",
	nodeDescriptionIndex: "Description",
	nodeChildCountIndex:  "ChildCount",
	nodeRoleIndex:        "GetRole",
	nodeInterfacesIndex:  "GetInterfaces",
	nodeStateIndex:       "GetState",
}

type nodeMetadataReads [len(nodeMetadataFields)]*dbus.Call

// Keep the full child topology for focus discovery, including descendants
// of unfocused containers. Only a definite nonmatch can omit other fields.
func (b *dbusBackend) readFocusCandidate(ctx context.Context, id, parent NodeID, needsText bool) (Node, error) {
	obj, err := b.object(id)
	if err != nil {
		return Node{}, err
	}
	count := obj.GoWithContext(ctx, propertiesIface+".Get", 0, nil, accessibleIface, "ChildCount")
	state := obj.GoWithContext(ctx, accessibleIface+".GetState", 0, nil)
	var interfaces *dbus.Call
	if needsText {
		interfaces = obj.GoWithContext(ctx, accessibleIface+".GetInterfaces", 0, nil)
	}
	var children int32
	var words []uint32
	if err := storeNodeMetadataCall(<-count.Done, nodeChildCountIndex, &children); err != nil {
		return Node{}, fmt.Errorf("%w: ChildCount: %w", ErrIncompleteSnapshot, err)
	}
	if err := storeNodeMetadataCall(<-state.Done, nodeStateIndex, &words); err != nil {
		return Node{}, fmt.Errorf("%w: GetState: %w", ErrIncompleteSnapshot, err)
	}
	node := Node{ID: id, Parent: parent, ChildCount: int(children)}
	b.applyStates(words, &node)
	if interfaces != nil {
		if err := storeNodeMetadataCall(<-interfaces.Done, nodeInterfacesIndex, &node.Interfaces); err != nil {
			return Node{}, fmt.Errorf("%w: GetInterfaces: %w", ErrIncompleteSnapshot, err)
		}
	}
	return node, b.validateHandle(id)
}

func (b *dbusBackend) beginNodeMetadata(ctx context.Context, id NodeID) (nodeMetadataReads, error) {
	// These metadata reads are independent. Role and interface information
	// must be collected before deciding whether to request node content.
	object, err := b.object(id)
	if err != nil {
		if stale := b.generationError(id.Generation); stale != nil {
			return nodeMetadataReads{}, stale
		}
		return nodeMetadataReads{}, err
	}
	var reads nodeMetadataReads
	for i, field := range nodeMetadataFields {
		if err := ctx.Err(); err != nil {
			return nodeMetadataReads{}, err
		}
		if i <= nodeChildCountIndex {
			reads[i] = object.GoWithContext(ctx, propertiesIface+".Get", 0, nil, accessibleIface, field)
		} else {
			reads[i] = object.GoWithContext(ctx, accessibleIface+"."+field, 0, nil)
		}
	}
	return reads, nil
}

func (b *dbusBackend) readNodeMetadata(ctx context.Context, id NodeID, node *Node, warn bool, reads nodeMetadataReads) error {
	if reads[0] == nil {
		var err error
		reads, err = b.beginNodeMetadata(ctx, id)
		if err != nil {
			return err
		}
	}
	var childCount int32
	var role uint32
	var interfaces []string
	var states []uint32
	out := [...]any{&node.Name, &node.Description, &childCount, &role, &interfaces, &states}
	var succeeded [len(reads)]bool
	for i, read := range reads {
		call := <-read.Done
		field := nodeMetadataFields[i]
		err := storeNodeMetadataCall(call, i, out[i])
		succeeded[i] = err == nil
		if warn && err != nil && i != nodeDescriptionIndex {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s.%s: %v", accessibleIface, field, err))
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.generationError(id.Generation); err != nil {
		return err
	}
	node.ChildCount = int(maxInt32(childCount))
	if succeeded[nodeRoleIndex] {
		node.RoleID, node.Role = role, roleName(role)
	}
	if succeeded[nodeInterfacesIndex] {
		node.Interfaces = interfaces
	}
	if succeeded[nodeStateIndex] {
		b.applyStates(states, node)
	}
	return nil
}

func storeNodeMetadataCall(call *dbus.Call, index int, out any) error {
	if index <= nodeChildCountIndex {
		var value dbus.Variant
		if err := storeNodeCall(call, &value); err != nil {
			return err
		}
		if err := decodeNodeProperty(value, accessibleIface, nodeMetadataFields[index], out); err != nil {
			return err
		}
		if count, ok := out.(*int32); index == nodeChildCountIndex && ok && *count < 0 {
			return fmt.Errorf("%w: negative child count", ErrIncompleteSnapshot)
		}
		return nil
	}
	if err := storeNodeCall(call, out); err != nil {
		return err
	}
	if states, ok := out.(*[]uint32); index == nodeStateIndex && ok && len(*states) != stateSetWords {
		return fmt.Errorf("%w: expected %d state words, got %d", ErrIncompleteSnapshot, stateSetWords, len(*states))
	}
	return nil
}

func (b *dbusBackend) shouldRedactNodeContent(ctx context.Context, id NodeID, node *Node, cached bool) bool {
	if node.RoleID == rolePasswordText {
		return true
	}
	if !contains(node.Interfaces, textIface) && !contains(node.Interfaces, valueIface) {
		return false
	}
	if cached {
		// Cache metadata can predate a change to password mode. The text and
		// value requests that follow read the provider's current content.
		var role uint32
		if err := b.call(ctx, id, accessibleIface+".GetRole", nil, &role); err != nil {
			return true
		}
		node.RoleID, node.Role = role, roleName(role)
	}
	return node.RoleID == 0 || node.RoleID == rolePasswordText
}

func maxInt32(value int32) int32 {
	if value < 0 {
		return 0
	}
	return value
}

func redactSensitiveNode(node *Node) {
	if node == nil {
		return
	}
	node.Redacted = true
	node.Text = ""
	// Value.Current can itself be sensitive (for example a password or
	// protected spin control). Mutation permission is intentionally separate
	// from reading this field.
	node.Value = nil
	for key := range node.Attributes {
		lower := strings.ToLower(key)
		if lower == "value" || strings.Contains(lower, "text") || strings.Contains(lower, "password") || strings.Contains(lower, "secret") || strings.Contains(lower, "protected") {
			delete(node.Attributes, key)
		}
	}
}

func (b *dbusBackend) applyStates(states []uint32, node *Node) {
	for word, bits := range states {
		for bit := uint32(0); bit < 32; bit++ {
			if bits&(uint32(1)<<bit) == 0 {
				continue
			}
			state := uint32(word*32) + bit
			if name := stateName(state); name != "" {
				node.States = append(node.States, name)
			}
			switch state {
			case 8, 24: // ENABLED or SENSITIVE. GTK4 reports only SENSITIVE.
				node.Enabled = true
			case 12:
				node.Focused = true
			case 25:
				node.Showing = true
			case 30:
				node.Visible = true
			}
		}
	}
}

func (b *dbusBackend) readNodeComponent(ctx context.Context, id NodeID, interfaces []string, node *Node) {
	// AT-SPI screen extents are meaningful only for showing, visible components.
	if !node.Showing || !node.Visible || !contains(interfaces, componentIface) {
		return
	}
	var extents struct{ X, Y, Width, Height int32 }
	if err := b.call(ctx, id, componentIface+".GetExtents", []any{uint32(0)}, &extents); err != nil {
		return
	}
	if extents.Width <= 0 || extents.Height <= 0 {
		return
	}
	node.Bounds = Rect{X: int(extents.X), Y: int(extents.Y), Width: int(extents.Width), Height: int(extents.Height)}
	node.HasBounds = true
}

func (b *dbusBackend) readNodeText(ctx context.Context, id NodeID, interfaces []string, maxText int, fresh bool, node *Node) error {
	if !contains(interfaces, textIface) {
		return nil
	}
	var chars int32
	if err := b.property(ctx, id, textIface, "CharacterCount", &chars); err != nil {
		return err
	}
	if chars < 0 {
		return fmt.Errorf("%w: negative text character count", ErrIncompleteSnapshot)
	}
	if chars == 0 {
		return nil
	}
	if maxText <= 0 {
		maxText = defaultMaxText
	}
	// A bounded GetText reply may be a valid UTF-8 prefix but it is not
	// complete provider evidence. Preserve that truncation even when the
	// returned prefix itself fits the byte limit exactly.
	providerTruncated := chars > int32(maxText)
	if providerTruncated {
		chars = int32(maxText)
	}
	if err := b.call(ctx, id, textIface+".GetText", []any{int32(0), chars}, &node.Text); err != nil {
		return err
	}
	if node.Text == "" {
		return fmt.Errorf("%w: empty text with a positive character count", ErrIncompleteSnapshot)
	}
	var bytesTruncated bool
	node.Text, bytesTruncated = truncateUTF8(node.Text, maxText)
	node.TextTruncated = providerTruncated || bytesTruncated
	if fresh && !node.TextTruncated {
		// A field may grow between the count and the bounded range read.
		// That makes an otherwise valid prefix unsafe as a complete value.
		var after int32
		if err := b.property(ctx, id, textIface, "CharacterCount", &after); err != nil {
			return err
		}
		if after != chars {
			return fmt.Errorf("%w: text character count changed during read", ErrIncompleteSnapshot)
		}
	}
	return nil
}

type nodeOptionalReads struct {
	relations *dbus.Call
	actions   *dbus.Call
}

type nodePropertyRead struct {
	iface, name string
	call        *dbus.Call
}

func finishNodeProperty(read nodePropertyRead, lookupErr error, target any) error {
	if lookupErr != nil {
		return lookupErr
	}
	var variant dbus.Variant
	if err := storeNodeCall(<-read.call.Done, &variant); err != nil {
		return err
	}
	return decodeNodeProperty(variant, read.iface, read.name, target)
}

// readNodeOptional performs best-effort reads for the optional AT-SPI
// interfaces advertised by GetInterfaces. Every field is independent: a
// provider that implements only part of an interface must not make the whole
// node unreadable.
func (b *dbusBackend) readNodeOptional(ctx context.Context, id NodeID, interfaces []string, node *Node, pending nodeOptionalReads) { //nolint:gocyclo // each optional interface is intentionally isolated.
	relations := pending.relations
	var relationErr error
	hasSelection := contains(interfaces, selectionIface)
	hasTable := contains(interfaces, tableIface)
	hasDocument := contains(interfaces, documentIface)
	var storage [5]nodePropertyRead
	properties := storage[:0]
	if hasSelection {
		properties = append(properties, nodePropertyRead{iface: selectionIface, name: "NSelectedChildren"})
	}
	if hasTable {
		properties = append(properties,
			nodePropertyRead{iface: tableIface, name: "NRows"},
			nodePropertyRead{iface: tableIface, name: "NColumns"})
	}
	if hasDocument {
		properties = append(properties,
			nodePropertyRead{iface: documentIface, name: "CurrentPageNumber"},
			nodePropertyRead{iface: documentIface, name: "PageCount"})
	}
	var documentLocale *dbus.Call
	var propertyErr error
	if (relations == nil && len(interfaces) > 0) || len(properties) > 0 {
		object, lookupErr := b.object(id)
		if relations == nil {
			relationErr = lookupErr
		}
		if relations == nil && lookupErr == nil {
			// Relations are independent of the optional interface reads below.
			relations = object.GoWithContext(ctx, accessibleIface+".GetRelationSet", 0, nil)
		}
		propertyErr = lookupErr
		if lookupErr == nil {
			if hasDocument {
				documentLocale = object.GoWithContext(ctx, documentIface+".GetLocale", 0, nil)
			}
			for i := range properties {
				prop := &properties[i]
				prop.call = object.GoWithContext(ctx, propertiesIface+".Get", 0, nil, prop.iface, prop.name)
			}
		}
	}
	if !node.Redacted && contains(interfaces, valueIface) {
		b.readNodeValue(ctx, id, node)
	}
	if contains(interfaces, actionIface) {
		if actions, err := b.finishNodeActionMetadata(ctx, id, pending.actions); err == nil {
			node.Actions = actions
			b.readNodeActionNames(ctx, id, node)
		} else {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s.GetActions: %v", actionIface, err))
		}
	}
	if hasSelection {
		var count int32
		selectionErr := finishNodeProperty(properties[0], propertyErr, &count)
		properties = properties[1:]
		if selectionErr == nil {
			node.Selection = &SelectionInfo{SelectedChildCount: maxInt32(count)}
		} else {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s.NSelectedChildren: %v", selectionIface, selectionErr))
		}
	}
	if hasTable {
		var rows, columns int32
		rowsErr := finishNodeProperty(properties[0], propertyErr, &rows)
		columnsErr := finishNodeProperty(properties[1], propertyErr, &columns)
		properties = properties[2:]
		if rowsErr == nil || columnsErr == nil {
			node.Table = &TableInfo{Rows: maxInt32(rows), Columns: maxInt32(columns)}
		}
		if rowsErr != nil {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s.NRows: %v", tableIface, rowsErr))
		}
		if columnsErr != nil {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s.NColumns: %v", tableIface, columnsErr))
		}
	}
	if hasDocument {
		document := new(DocumentInfo)
		got := documentLocale != nil && storeNodeCall(<-documentLocale.Done, &document.Locale) == nil
		for i, target := range [...]any{&document.CurrentPageNumber, &document.PageCount} {
			if finishNodeProperty(properties[i], propertyErr, target) == nil {
				got = true
			}
		}
		if got {
			node.Document = document
		} else {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s: no readable document metadata", documentIface))
		}
	}
	if relations != nil {
		relationErr = b.readNodeRelations(<-relations.Done, node)
	}
	if relationErr != nil {
		node.Warnings = append(node.Warnings, fmt.Sprintf("%s.GetRelationSet: %v", accessibleIface, relationErr))
	}
}

func (b *dbusBackend) readNodeActionNames(ctx context.Context, id NodeID, node *Node) {
	b.visitActionNames(ctx, id, node.Actions, func(action *Action, name string, err error) bool {
		if err != nil {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s.GetName(%d): %v", actionIface, action.Index, err))
		} else {
			action.Name = name
		}
		return true
	})
}

// visitActionNames reads indexed names and delivers them in metadata order.
// Callers that can stop early supply a context they cancel on return.
func (b *dbusBackend) visitActionNames(ctx context.Context, id NodeID, actions []Action, visit func(*Action, string, error) bool) {
	if len(actions) < 2 || b.callOverride != nil {
		for i := range actions {
			action := &actions[i]
			name, err := b.actionName(ctx, id, action.Index)
			if !visit(action, name, err) {
				return
			}
		}
		return
	}
	// Bound the pending reads even if a provider exposes many actions.
	var calls [8]*dbus.Call
	for offset := 0; offset < len(actions); offset += len(calls) {
		batch := actions[offset:min(offset+len(calls), len(actions))]
		object, err := b.object(id)
		if err != nil {
			for i := range batch {
				if !visit(&batch[i], "", err) {
					return
				}
			}
			continue
		}
		for i, action := range batch {
			calls[i] = object.GoWithContext(ctx, actionIface+".GetName", 0, nil, action.Index)
		}
		for i := range batch {
			var name string
			err := storeNodeCall(<-calls[i].Done, &name)
			if !visit(&batch[i], name, normalizeMutationError(actionIface, "GetName", err)) {
				return
			}
		}
	}
}

func (b *dbusBackend) finishNodeActionMetadata(ctx context.Context, id NodeID, pending *dbus.Call) ([]Action, error) {
	if pending == nil {
		return b.actionMetadata(ctx, id)
	}
	var wire []actionMetadataWire
	if err := storeNodeCall(<-pending.Done, &wire); err != nil {
		return nil, normalizeMutationError(actionIface, "GetActions", err)
	}
	return convertActionMetadata(wire), nil
}

func (b *dbusBackend) readNodeRelations(call *dbus.Call, node *Node) error {
	var relations []struct {
		RelationType uint32
		Targets      []objectRef
	}
	if err := storeNodeCall(call, &relations); err != nil {
		return err
	}
	for _, relation := range relations {
		name := relationName(relation.RelationType)
		if name == "" || len(relation.Targets) == 0 {
			continue
		}
		if node.Relations == nil {
			node.Relations = make(map[string][]NodeID)
		}
		for _, target := range relation.Targets {
			if !target.null() {
				node.Relations[name] = append(node.Relations[name], b.refID(target))
			}
		}
	}
	return nil
}

func (b *dbusBackend) readNodeValue(ctx context.Context, id NodeID, node *Node) {
	value := &ValueInfo{}
	if err := b.propertyFloat(ctx, id, valueIface, "CurrentValue", &value.Current); err != nil {
		node.Warnings = append(node.Warnings, fmt.Sprintf("%s.CurrentValue: %v", valueIface, err))
		return
	}
	fields := [...]struct {
		name   string
		target *float64
		call   *dbus.Call
	}{{name: "MinimumValue", target: &value.Minimum}, {name: "MaximumValue", target: &value.Maximum}, {name: "MinimumIncrement", target: &value.MinimumIncrement}}
	object, lookupErr := b.object(id)
	// Once CurrentValue is readable, the remaining range properties are
	// independent. Collect their results in the original warning order.
	for i := range fields {
		if lookupErr == nil {
			fields[i].call = object.GoWithContext(ctx, propertiesIface+".Get", 0, nil, valueIface, fields[i].name)
		}
	}
	for _, field := range fields {
		err := lookupErr
		if field.call != nil {
			err = storeFloatProperty(<-field.call.Done, valueIface, field.name, field.target)
		}
		if err != nil {
			node.Warnings = append(node.Warnings, fmt.Sprintf("%s.%s: %v", valueIface, field.name, err))
		}
	}
	node.Value = value
}

func (b *dbusBackend) propertyFloat(ctx context.Context, id NodeID, iface, name string, out *float64) error {
	obj, err := b.object(id)
	if err != nil {
		return err
	}
	return storeFloatProperty(obj.CallWithContext(ctx, propertiesIface+".Get", 0, iface, name), iface, name, out)
}

func storeFloatProperty(call *dbus.Call, iface, name string, out *float64) error {
	var variant dbus.Variant
	if err := storeNodeCall(call, &variant); err != nil {
		return err
	}
	switch value := variant.Value().(type) {
	case float64:
		*out = value
	case float32:
		*out = float64(value)
	case int32:
		*out = float64(value)
	case uint32:
		*out = float64(value)
	default:
		return fmt.Errorf("accessibility: property %s.%s has type %T", iface, name, value)
	}
	return nil
}

func (b *dbusBackend) call(ctx context.Context, id NodeID, method string, args []any, out any) error {
	obj, err := b.object(id)
	if err != nil {
		return err
	}
	if args == nil {
		args = []any{}
	}
	return storeNodeCall(obj.CallWithContext(ctx, method, 0, args...), out)
}

func storeNodeCall(call *dbus.Call, out any) error {
	err := call.Store(out)
	if err != nil && isDisconnectedDBusError(err) {
		return fmt.Errorf("%w: %w", ErrDisconnected, err)
	}
	return err
}

func (b *dbusBackend) property(ctx context.Context, id NodeID, iface, name string, out any) error {
	var variant dbus.Variant
	if err := b.call(ctx, id, propertiesIface+".Get", []any{iface, name}, &variant); err != nil {
		return err
	}
	return decodeNodeProperty(variant, iface, name, out)
}

func decodeNodeProperty(variant dbus.Variant, iface, name string, out any) error {
	value := variant.Value()
	switch dst := out.(type) {
	case *string:
		v, ok := value.(string)
		if !ok {
			return fmt.Errorf("accessibility: property %s.%s has type %T", iface, name, value)
		}
		*dst = v
	case *int32:
		v, ok := value.(int32)
		if !ok {
			return fmt.Errorf("accessibility: property %s.%s has type %T", iface, name, value)
		}
		*dst = v
	case *objectRef:
		if err := dbus.Store([]any{value}, dst); err != nil {
			return fmt.Errorf("accessibility: property %s.%s: %w", iface, name, err)
		}
	default:
		return fmt.Errorf("accessibility: unsupported property destination %T", out)
	}
	return nil
}

func contains(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func roleName(role uint32) string {
	// Keep this table aligned with the AT-SPI/ATK role enum. Firefox publishes
	// the Browser Console through the cache path, so callers do not always get
	// the provider's GetRoleName string. In particular, section (85) and
	// landmark (110) are used to bound console prompt discovery around the
	// large output subtree.
	roles := map[uint32]string{
		2:                "alert",
		7:                "check-box",
		8:                "check-menu-item",
		11:               "combo-box",
		16:               "dialog",
		19:               "file-chooser",
		20:               "filler",
		23:               "frame",
		25:               "html-container",
		28:               "internal-frame",
		29:               "label",
		31:               "list",
		32:               "list-item",
		33:               "menu",
		34:               "menu-bar",
		35:               "menu-item",
		37:               "page-tab",
		38:               "page-tab-list",
		39:               "panel",
		rolePasswordText: "password-text",
		41:               "popup-menu",
		42:               "progress-bar",
		43:               "button",
		44:               "radio-button",
		45:               "radio-menu-item",
		51:               "slider",
		52:               "spin-button",
		53:               "split-pane",
		56:               "table-cell",
		57:               "table-column-header",
		61:               "text",
		62:               "toggle-button",
		63:               "tool-bar",
		65:               "tree",
		67:               "unknown",
		69:               "window",
		73:               "paragraph",
		75:               "application",
		78:               "embedded",
		79:               "entry",
		82:               "document-frame",
		83:               "heading",
		84:               "page",
		85:               "section",
		88:               "link",
		95:               "web-document",
		98:               "list-box",
		99:               "grouping",
		106:              "audio",
		110:              "landmark",
		129:              "push-button",
		130:              "switch",
	}
	if name, ok := roles[role]; ok {
		return name
	}
	return fmt.Sprintf("role-%d", role)
}

func stateName(state uint32) string {
	// AtspiStateType defines bit positions, including positions in the
	// second 32-bit word. Ignore the invalid and last-defined sentinels.
	states := [...]string{
		1: "active", 2: "armed", 3: "busy", 4: "checked", 5: "collapsed",
		6: "defunct", 7: "editable", 8: "enabled", 9: "expandable", 10: "expanded",
		11: "focusable", 12: "focused", 13: "has-tooltip", 14: "horizontal", 15: "iconified",
		16: "modal", 17: "multi-line", 18: "multiselectable", 19: "opaque", 20: "pressed",
		21: "resizable", 22: "selectable", 23: "selected", 24: "sensitive", 25: "showing",
		26: "single-line", 27: "stale", 28: "transient", 29: "vertical", 30: "visible",
		31: "manages-descendants", 32: "indeterminate", 33: "required", 34: "truncated", 35: "animated",
		36: "invalid-entry", 37: "supports-autocompletion", 38: "selectable-text", 39: "is-default", 40: "visited",
		41: "checkable", 42: "has-popup", 43: "read-only",
	}
	if state >= uint32(len(states)) {
		return ""
	}
	return states[state]
}

func relationName(relation uint32) string {
	// Keep the wire values from AtspiRelationType. NULL and the deprecated
	// EXTENDED placeholder (9) do not describe a concrete relationship.
	relations := [...]string{
		1: "label-for", 2: "labelled-by", 3: "controller-for", 4: "controlled-by",
		5: "member-of", 6: "tooltip-for", 7: "node-child-of", 8: "node-parent-of",
		10: "flows-to", 11: "flows-from", 12: "subwindow-of", 13: "embeds",
		14: "embedded-by", 15: "popup-for", 16: "parent-window-of", 17: "description-for",
		18: "described-by", 19: "details", 20: "details-for", 21: "error-message", 22: "error-for",
	}
	if relation >= uint32(len(relations)) {
		return ""
	}
	return relations[relation]
}
