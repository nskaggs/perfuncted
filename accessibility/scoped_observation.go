package accessibility

import (
	"context"
	"slices"

	"github.com/godbus/dbus/v5"
)

// ObserveActionNode checks the previously observed target and its ancestry
// without traversing unrelated branches. A zero node with known=true proves
// the target was detached from its original parent under the same root.
func (b *dbusBackend) ObserveActionNode(ctx context.Context, root NodeID, baseline Node, opts SnapshotOptions) (Node, bool, error) {
	opts = opts.normalized()
	path, revision := b.actionNodePath(root, baseline, opts.MaxDepth)
	if len(path) == 0 {
		return Node{}, false, nil
	}
	parent := NodeID{}
	for i, id := range path {
		if i > 0 {
			present, err := b.observeChild(ctx, parent, id, opts.MaxNodes)
			if err != nil {
				return Node{}, false, err
			}
			if !present {
				if id != baseline.ID {
					return Node{}, false, nil
				}
				return Node{}, true, b.validateScopedObservation(ctx, path[:i], revision)
			}
		}
		if opts.VisibleOnly && i > 0 && id != baseline.ID {
			state, err := b.ReadNodeState(ctx, id)
			if err != nil || !opts.includesNode(state, i) {
				return Node{}, false, nil
			}
		}
		parent = id
	}
	if err := b.validateHandle(baseline.ID); err != nil {
		return Node{}, false, err
	}
	node, err := b.readNodeFresh(ctx, baseline.ID, baseline.Parent, opts.MaxTextBytes, opts.AllowSensitive)
	if err != nil {
		return Node{}, false, err
	}
	if !opts.includesNode(node, len(path)-1) {
		return Node{}, false, nil
	}
	return node, true, b.validateScopedObservation(ctx, path, revision)
}

func (b *dbusBackend) actionNodePath(root NodeID, baseline Node, limit int) ([]NodeID, uint64) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.handleCurrentLocked(root) || baseline.ID.Generation != root.Generation {
		return nil, 0
	}
	target := baseline.ID
	path := []NodeID{target}
	for id := baseline.Parent; target != root && len(path) <= limit; {
		if id.BusName != root.BusName || !id.valid() || !b.handleCurrentLocked(id) || slices.Contains(path, id) {
			return nil, 0
		}
		path = append(path, id)
		if id == root {
			break
		}
		parent := b.parents[id.BusName][id.ObjectPath]
		id = NodeID{BusName: parent.busName, ObjectPath: parent.objectPath, Generation: root.Generation, Incarnation: b.incarnations[parent]}
		if id.Incarnation == 0 {
			id.Incarnation = 1
		}
	}
	if path[len(path)-1] != root {
		return nil, 0
	}
	slices.Reverse(path)
	return path, b.observationRevision
}

func (b *dbusBackend) observeChild(ctx context.Context, parent, child NodeID, limit int) (bool, error) {
	var count int32
	if err := b.property(ctx, parent, accessibleIface, "ChildCount", &count); err != nil {
		return false, err
	}
	if count < 0 || int(count) > limit {
		return false, ErrIncompleteSnapshot
	}
	children, err := b.childrenFresh(ctx, parent)
	if err != nil {
		return false, err
	}
	if len(children) != int(count) {
		return false, ErrIncompleteSnapshot
	}
	seen := make(map[objectRef]struct{}, len(children))
	for _, ref := range children {
		if ref.null() || !ref.ObjectPath.IsValid() {
			return false, ErrIncompleteSnapshot
		}
		if _, duplicate := seen[ref]; duplicate {
			return false, ErrIncompleteSnapshot
		}
		seen[ref] = struct{}{}
	}
	ref := objectRef{BusName: child.BusName, ObjectPath: dbus.ObjectPath(child.ObjectPath)}
	_, present := seen[ref]
	return present && b.validateHandle(child) == nil, nil
}

func (b *dbusBackend) validateScopedObservation(ctx context.Context, path []NodeID, revision uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if revision != b.observationRevision {
		return ErrObservationChanged
	}
	for _, id := range path {
		if !b.handleCurrentLocked(id) {
			return ErrStaleNode
		}
	}
	return nil
}
