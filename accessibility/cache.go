package accessibility

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

type cachedSnapshot struct {
	at       time.Time
	snapshot Snapshot
}

// cacheObjectRef and cacheItem mirror the current Cache.GetItems wire shape:
// a((so)(so)(so)iiassusau). Keep these private so protocol details do not leak
// into the public API. A payload that cannot be decoded invalidates the local
// cache and leaves direct reads authoritative.
type cacheObjectRef struct {
	BusName    string
	ObjectPath dbus.ObjectPath
}

type cacheItem struct {
	Object      cacheObjectRef
	Application cacheObjectRef
	Parent      cacheObjectRef
	Index       int32
	ChildCount  int32
	Interfaces  []string
	Name        string
	Role        uint32
	Description string
	States      []uint32
}

type providerCache struct {
	items map[NodeID]cacheItem
	// Complete publication proves one current row per path and records each
	// non-null cached parent in the observed ancestry map.
	ancestryVerified bool
	localChildCounts map[string]int
}

type providerCacheItems map[string]providerCache

func (items providerCacheItems) get(id NodeID) (cacheItem, bool) {
	item, exists := items[id.BusName].items[id]
	return item, exists
}

func (items providerCacheItems) put(id NodeID, item cacheItem) {
	provider := items[id.BusName]
	if provider.items == nil {
		provider.items = make(map[NodeID]cacheItem)
	}
	provider.items[id] = item
	provider.ancestryVerified = false
	provider.localChildCounts = nil
	items[id.BusName] = provider
}

func (items providerCacheItems) remove(id NodeID) {
	provider := items[id.BusName].items
	delete(provider, id)
	if len(provider) == 0 {
		delete(items, id.BusName)
	}
}

func (items providerCacheItems) all() iter.Seq2[NodeID, cacheItem] {
	return func(yield func(NodeID, cacheItem) bool) {
		for _, provider := range items {
			for id, item := range provider.items {
				if !yield(id, item) {
					return
				}
			}
		}
	}
}

func (item cacheItem) nodeID() NodeID {
	return NodeID{BusName: item.Object.BusName, ObjectPath: string(item.Object.ObjectPath), Generation: 1}
}

func (item cacheItem) nodeIDAt(generation uint64) NodeID {
	return NodeID{BusName: item.Object.BusName, ObjectPath: string(item.Object.ObjectPath), Generation: generation, Incarnation: 1}
}

func (b *dbusBackend) children(ctx context.Context, id NodeID) ([]objectRef, error) {
	return b.childrenWithCache(ctx, id, true)
}

func (b *dbusBackend) childrenFresh(ctx context.Context, id NodeID) ([]objectRef, error) {
	return b.childrenWithCache(ctx, id, false)
}

func (b *dbusBackend) childrenWithCache(ctx context.Context, id NodeID, allowCache bool) ([]objectRef, error) {
	if ctx == nil {
		return nil, errors.New("accessibility: nil context")
	}
	// Cached children contain private object handles just like live AT-SPI
	// observations; cancellation must win even when the cache is warm.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if allowCache {
		if cached := b.cachedChildren(id); cached != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return cached, nil
		}
	}
	obj, err := b.object(id)
	if err != nil {
		return nil, err
	}
	return b.finishChildren(id, obj.CallWithContext(ctx, accessibleIface+".GetChildren", 0))
}

func (b *dbusBackend) finishChildren(id NodeID, call *dbus.Call) ([]objectRef, error) {
	var refs []objectRef
	if err := call.Store(&refs); err != nil {
		if isDisconnectedDBusError(err) {
			return nil, fmt.Errorf("accessibility: children %s: %w: %w", id.ObjectPath, ErrDisconnected, err)
		}
		return nil, fmt.Errorf("accessibility: children %s: %w", id.ObjectPath, err)
	}
	if err := b.generationError(id.Generation); err != nil {
		return nil, err
	}
	if err := b.validateHandle(id); err != nil {
		return nil, err
	}
	return b.tagRefs(refs), nil
}

func isDisconnectedDBusError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrDisconnected) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "disconnected") || strings.Contains(msg, "message recipient") || strings.Contains(msg, "no reply")
}

// cachedChildren uses the sorted provider-cache index so each parent lookup is
// constant-time after the index is built for the current cache contents.
func (b *dbusBackend) cachedChildren(id NodeID) []objectRef {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	if !b.cachedChildrenAvailableLocked(id) {
		b.mu.RUnlock()
		return nil
	}
	parent := objectIdentity{busName: id.BusName, objectPath: id.ObjectPath}
	if b.cacheChildrenIndex != nil && b.cacheChildrenIndexGen == id.Generation {
		children := b.completeCachedChildrenLocked(id, parent)
		b.mu.RUnlock()
		return append([]objectRef(nil), children...)
	}
	b.mu.RUnlock()

	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.cachedChildrenAvailableLocked(id) {
		return nil
	}
	if b.cacheChildrenIndex == nil || b.cacheChildrenIndexGen != id.Generation {
		b.cacheChildrenIndex = b.buildCacheChildrenIndexLocked(id.Generation)
		b.cacheChildrenIndexGen = id.Generation
	}
	// Never expose the mutable index storage to a caller. Another observation
	// must retain authoritative child identities even if the caller edits its
	// own result after this lock has been released.
	return append([]objectRef(nil), b.completeCachedChildrenLocked(id, parent)...)
}

func (b *dbusBackend) completeCachedChildrenLocked(id NodeID, parent objectIdentity) []objectRef {
	children := b.cacheChildrenIndex[parent]
	// Providers can enumerate a child live before publishing its cache item.
	// A partial cache list must fall through to Accessible.GetChildren.
	item, ok := b.cachedItemLocked(id)
	if !ok || len(children) != int(item.ChildCount) {
		return nil
	}
	return children
}

func (b *dbusBackend) cachedChildrenAvailableLocked(id NodeID) bool {
	return len(b.cacheItems) > 0 && b.cacheApps[id.BusName] && b.handleCurrentLocked(id)
}

func (b *dbusBackend) buildCacheChildrenIndexLocked(generation uint64) map[objectIdentity][]objectRef {
	type indexedChild struct {
		index int32
		ref   objectRef
	}
	type childRange struct {
		start, length int
	}
	ranges := make(map[objectIdentity]childRange)
	childCount := 0
	for id, item := range b.cacheItems.all() {
		if id.Generation != generation {
			continue
		}
		parent := objectIdentity{busName: item.Parent.BusName, objectPath: string(item.Parent.ObjectPath)}
		span := ranges[parent]
		span.length++
		ranges[parent] = span
		childCount++
	}
	// Count each parent first so its children occupy one exact contiguous range.
	children := make([]indexedChild, childCount)
	next := 0
	for parent, span := range ranges {
		ranges[parent] = childRange{start: next}
		next += span.length
	}
	for id, item := range b.cacheItems.all() {
		if id.Generation != generation {
			continue
		}
		parent := objectIdentity{busName: item.Parent.BusName, objectPath: string(item.Parent.ObjectPath)}
		span := ranges[parent]
		children[span.start+span.length] = indexedChild{
			index: item.Index,
			ref:   objectRef{BusName: item.Object.BusName, ObjectPath: item.Object.ObjectPath},
		}
		span.length++
		ranges[parent] = span
	}
	allRefs := make([]objectRef, childCount)
	index := make(map[objectIdentity][]objectRef, len(ranges))
	for parent, span := range ranges {
		end := span.start + span.length
		ordered := children[span.start:end]
		slices.SortStableFunc(ordered, func(a, b indexedChild) int {
			if order := cmp.Compare(a.index, b.index); order != 0 {
				return order
			}
			return cmp.Compare(a.ref.ObjectPath, b.ref.ObjectPath)
		})
		refs := allRefs[span.start:end:end]
		for i := range ordered {
			refs[i] = ordered[i].ref
		}
		index[parent] = refs
	}
	return index
}

func (b *dbusBackend) loadCache(ctx context.Context, busName string) error { //nolint:gocyclo // cache loading has explicit protocol, generation, and publication guards.
	if ctx == nil {
		return errors.New("accessibility: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if b == nil || strings.TrimSpace(busName) == "" || busName == registryName {
		return ErrUnsupported
	}
	expected := b.Generation()
	b.mu.RLock()
	expectedCacheRevision := b.cacheRevision
	if b.cacheApps[busName] && b.cacheItems != nil {
		b.mu.RUnlock()
		return nil
	}
	access := b.access
	b.mu.RUnlock()
	if access == nil {
		return errors.New("accessibility: bus is closed")
	}
	var items []cacheItem
	call := access.Object(busName, cachePath).CallWithContext(ctx, cacheIface+".GetItems", 0)
	if err := decodeLoadedCache(call, &items); err != nil {
		return fmt.Errorf("accessibility: cache get items for %s: %w", busName, err)
	}
	if err := b.generationError(expected); err != nil {
		return err
	}
	return b.publishLoadedCache(busName, items, expected, expectedCacheRevision)
}

func (b *dbusBackend) publishLoadedCache(busName string, items []cacheItem, expectedGeneration, expectedCacheRevision uint64) error {
	if err := validateLoadedCacheItems(busName, items); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.generation != expectedGeneration || b.closed || b.disconnected {
		return fmt.Errorf("%w: expected %d, current %d: %w", ErrStaleGeneration, expectedGeneration, b.generation, ErrStaleNode)
	}
	if b.cacheRevision != expectedCacheRevision {
		// A signal updated or invalidated this cache while GetItems was in
		// flight. Keep the signal-owned state; the caller can continue with
		// direct AT-SPI reads.
		return nil
	}
	b.replaceCompleteCacheLocked(busName, items)
	return nil
}

func validateLoadedCacheItems(busName string, items []cacheItem) error {
	// Every object in the response belongs to the named provider. Index
	// paths alone, and cross the index only for that provider's parents.
	index := make(map[dbus.ObjectPath]int, len(items))
	var checkedApplication, checkedParent cacheObjectRef
	var checkedApplicationValid, checkedParentValid bool
	for i, item := range items {
		if !checkedApplicationValid || checkedApplication != item.Application {
			checkedApplication, checkedApplicationValid = item.Application, validCacheObjectRef(item.Application)
		}
		if !checkedParentValid || checkedParent != item.Parent {
			checkedParent, checkedParentValid = item.Parent, validCacheParentRef(item.Parent)
		}
		if item.Object.BusName != busName || item.Application.BusName != busName ||
			!validCacheObjectRef(item.Object) || !checkedApplicationValid || !checkedParentValid {
			return fmt.Errorf("accessibility: cache get items for %s returned foreign or malformed identity", busName)
		}
		if _, duplicate := index[item.Object.ObjectPath]; duplicate {
			return fmt.Errorf("accessibility: cache get items for %s returned duplicate object identity %s", busName, item.Object.ObjectPath)
		}
		index[item.Object.ObjectPath] = i
	}
	return validateCacheParentChains(busName, items, index)
}

func validateCacheParentChains(busName string, items []cacheItem, index map[dbus.ObjectPath]int) error {
	// Each parent chain gets a distinct nonzero mark. Encountering a mark
	// from this traversal proves a cycle. Earlier marks are checked chains.
	visited := make([]int, len(items))
	for start := range items {
		if visited[start] != 0 {
			continue
		}
		mark := start + 1
		for current := start; ; {
			if visited[current] == mark {
				return fmt.Errorf("accessibility: cache get items for %s returned cyclic parent identity %s", busName, items[current].Object.ObjectPath)
			}
			if visited[current] != 0 {
				break
			}
			visited[current] = mark
			ref := items[current].Parent
			if ref.BusName != busName {
				break
			}
			parent, exists := index[ref.ObjectPath]
			if !exists {
				break
			}
			current = parent
		}
	}
	return nil
}

func (b *dbusBackend) replaceCompleteCacheLocked(busName string, items []cacheItem) {
	b.cacheChildrenIndex = nil
	if b.cacheItems == nil {
		b.cacheItems = make(providerCacheItems)
	}
	delete(b.cacheItems, busName)
	provider := make(map[NodeID]cacheItem, len(items))
	b.parentCount -= len(b.parents[busName])
	delete(b.parents, busName)
	remaining := maxTrackedObjects - b.parentCount
	var parents map[string]objectIdentity
	var localChildren map[string]int
	if len(items) >= 64 && !b.parentTrackingIncomplete {
		// Small providers can scan their observed ancestry cheaply.
		localChildren = make(map[string]int)
	}
	// The complete response already passed identity and duplicate checks.
	// Build its provider edges directly without looking up each child again.
	for _, item := range items {
		id := b.nodeIDLocked(objectRef(item.Object))
		if id.valid() {
			provider[id] = item
			parent := cacheParentIdentity(item.Parent)
			if parent.valid() {
				if len(parents) >= remaining {
					b.parentTrackingIncomplete = true
					continue
				}
				if parents == nil {
					parents = make(map[string]objectIdentity, min(remaining, len(items)))
				}
				parents[id.ObjectPath] = parent
				if localChildren != nil && parent.busName == busName {
					localChildren[parent.objectPath]++
				}
			}
		}
	}
	b.installProviderCacheLocked(busName, provider, parents, localChildren)
}

func (b *dbusBackend) installProviderCacheLocked(busName string, provider map[NodeID]cacheItem, parents map[string]objectIdentity, localChildren map[string]int) {
	if len(parents) != 0 {
		if b.parents == nil {
			b.parents = make(map[string]map[string]objectIdentity)
		}
		b.parents[busName] = parents
		b.parentCount += len(parents)
	}
	if len(provider) != 0 {
		cache := providerCache{items: provider, ancestryVerified: !b.parentTrackingIncomplete}
		if cache.ancestryVerified {
			cache.localChildCounts = localChildren
		}
		b.cacheItems[busName] = cache
	}
	if b.cacheApps == nil {
		b.cacheApps = make(map[string]bool)
	}
	b.cacheApps[busName] = true
}

func (b *dbusBackend) applyCacheSignal(sig *dbus.Signal) {
	if b == nil || sig == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.applyCacheSignalLocked(sig)
}

func (b *dbusBackend) applyCacheSignalLocked(sig *dbus.Signal) {
	b.cacheChildrenIndex = nil
	if b.cacheItems == nil {
		b.cacheItems = make(providerCacheItems)
	}
	switch {
	case atspiSignal(sig.Name, cacheIface, "AddAccessible"):
		item, ok := cacheItemFromSignal(sig.Body)
		if !ok || item.Object.BusName != sig.Sender {
			b.cacheItems, b.cacheApps, b.cache = nil, nil, nil
			return
		}
		b.applyCacheAddLocked(item)
	case atspiSignal(sig.Name, cacheIface, "RemoveAccessible"):
		ref, ok := cacheObjectRefFromSignal(sig.Body)
		if !ok || ref.BusName != sig.Sender {
			b.cacheItems, b.cacheApps, b.cache = nil, nil, nil
			return
		}
		b.applyCacheRemoveLocked(ref)
	}
	b.cache = nil
}

func (b *dbusBackend) applyCacheAddLocked(item cacheItem) {
	id := b.nodeIDLocked(objectRef{BusName: item.Object.BusName, ObjectPath: item.Object.ObjectPath})
	if b.cacheApps[item.Object.BusName] {
		old, exists := b.cacheItems.get(id)
		if exists && old.Parent != item.Parent {
			b.adjustCachedChildCountLocked(old.Parent, -1)
		}
		if !exists || old.Parent != item.Parent {
			b.adjustCachedChildCountLocked(item.Parent, 1)
		}
	}
	b.cacheItems.put(id, item)
	b.recordParentLocked(item.Object, item.Parent)
}

func (b *dbusBackend) applyCacheRemoveLocked(ref cacheObjectRef) {
	var parent cacheObjectRef
	removedCurrent := false
	provider := b.cacheItems[ref.BusName].items
	for id, item := range provider {
		if id.ObjectPath == string(ref.ObjectPath) {
			// Cache entries can retain obsolete generations or incarnations.
			// Retire every matching entry, but count one removal only for
			// the current child identity, never once per historical entry.
			if b.handleCurrentLocked(id) && !removedCurrent {
				parent = item.Parent
				removedCurrent = true
			}
			delete(provider, id)
		}
	}
	if len(provider) == 0 {
		delete(b.cacheItems, ref.BusName)
	}
	if removedCurrent {
		b.adjustCachedChildCountLocked(parent, -1)
	}
}

func (b *dbusBackend) adjustCachedChildCountLocked(parent cacheObjectRef, delta int64) {
	if !parent.ObjectPath.IsValid() || !b.cacheApps[parent.BusName] {
		return
	}
	parentID := b.nodeIDLocked(objectRef(parent))
	provider := b.cacheItems[parentID.BusName].items
	item, ok := provider[parentID]
	if !ok || item.ChildCount < 0 {
		b.cacheApps[parent.BusName] = false
		b.cacheItems.remove(parentID)
		return
	}
	updated := int64(item.ChildCount) + delta
	if updated < 0 || updated > 1<<31-1 {
		b.cacheApps[parent.BusName] = false
		b.cacheItems.remove(parentID)
		return
	}
	item.ChildCount = int32(updated)
	provider[parentID] = item
}

func (b *dbusBackend) cachedItem(id NodeID) (cacheItem, bool) {
	if b == nil {
		return cacheItem{}, false
	}
	b.mu.RLock()
	if !b.handleCurrentLocked(id) {
		b.mu.RUnlock()
		return cacheItem{}, false
	}
	item, ok := b.cachedItemLocked(id)
	b.mu.RUnlock()
	return item, ok
}

func (b *dbusBackend) cachedItemLocked(id NodeID) (cacheItem, bool) {
	key := id
	if key.Incarnation == 0 {
		key.Incarnation = 1
	}
	provider := b.cacheItems[id.BusName].items
	item, ok := provider[key]
	if !ok && id.Incarnation == 0 {
		item, ok = provider[id]
	}
	return item, ok
}

func decodeLoadedCache(call *dbus.Call, out *[]cacheItem) error {
	if call.Err != nil {
		return call.Err
	}
	if len(call.Body) != 1 {
		return errors.New("invalid AT-SPI cache response body")
	}
	rows, ok := call.Body[0].([][]any)
	if !ok {
		return errors.New("invalid AT-SPI cache response array")
	}
	items := make([]cacheItem, len(rows))
	for i, row := range rows {
		if len(row) != 10 || !decodeLoadedCacheItem(row, &items[i]) {
			return fmt.Errorf("invalid AT-SPI cache row %d", i)
		}
	}
	*out = items
	return nil
}

func decodeLoadedCacheItem(row []any, item *cacheItem) bool {
	var ok [10]bool
	item.Object, ok[0] = decodeLoadedCacheRef(row[0])
	item.Application, ok[1] = decodeLoadedCacheRef(row[1])
	item.Parent, ok[2] = decodeLoadedCacheRef(row[2])
	item.Index, ok[3] = row[3].(int32)
	item.ChildCount, ok[4] = row[4].(int32)
	item.Interfaces, ok[5] = row[5].([]string)
	item.Name, ok[6] = row[6].(string)
	item.Role, ok[7] = row[7].(uint32)
	item.Description, ok[8] = row[8].(string)
	item.States, ok[9] = row[9].([]uint32)
	for _, valid := range ok {
		if !valid {
			return false
		}
	}
	return true
}

func decodeLoadedCacheRef(v any) (cacheObjectRef, bool) {
	fields, ok := v.([]any)
	if !ok || len(fields) != 2 {
		return cacheObjectRef{}, false
	}
	bus, busOK := fields[0].(string)
	path, pathOK := fields[1].(dbus.ObjectPath)
	return cacheObjectRef{BusName: bus, ObjectPath: path}, busOK && pathOK
}
