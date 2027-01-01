package accessibility

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

func (b *dbusBackend) Snapshot(ctx context.Context, root NodeID, opts SnapshotOptions) (Snapshot, error) { //nolint:gocyclo // bounded retry, cache, traversal, and publication are one transaction.
	if ctx == nil {
		return Snapshot{}, errors.New("accessibility: nil context")
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if err := b.connected(); err != nil {
		return Snapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	needsText, focusOnly := contextutil.FocusedLocator(ctx)
	focusOnly = focusOnly && opts.Fresh && opts.MaxTotalBytes == 0 && len(opts.SkipRoles) == 0 && !opts.VisibleOnly
	opts = opts.normalized()
	requestedRoot := root
	for attempt := 0; attempt < 2; attempt++ {
		root = requestedRoot
		if root == (NodeID{}) {
			if !opts.AllowDesktopRoot {
				return Snapshot{}, fmt.Errorf("%w: Snapshot requires an application, window, or root handle", ErrScope)
			}
			root = b.desktop()
		} else if !root.valid() {
			return Snapshot{}, fmt.Errorf("%w: invalid snapshot root", ErrScope)
		}
		if err := b.validateHandle(root); err != nil {
			return Snapshot{}, err
		}
		expectedGeneration := root.Generation
		b.mu.RLock()
		expectedObservation := b.observationRevision
		b.mu.RUnlock()
		if !opts.Fresh && root.BusName != registryName {
			if err := b.loadCache(ctx, root.BusName); err != nil && errors.Is(err, ErrStaleGeneration) {
				return Snapshot{}, err
			}
		}
		key := snapshotKey(root, opts)
		now := time.Now()
		b.mu.RLock()
		if entry, ok := b.cache[key]; !opts.Fresh && ok && now.Sub(entry.at) < cacheTTL && entry.snapshot.Generation == expectedGeneration {
			snapshot := cloneSnapshot(entry.snapshot)
			b.mu.RUnlock()
			if err := ctx.Err(); err != nil {
				return Snapshot{}, err
			}
			return snapshot, nil
		}
		b.mu.RUnlock()
		initialNodes := min(opts.MaxNodes, 1024)
		if opts.Fresh {
			initialNodes = min(initialNodes, 16)
		}
		walker := snapshotWalker{
			backend:   b,
			focusOnly: focusOnly,
			needsText: needsText,
			opts:      opts,
			snapshot: Snapshot{
				Nodes: make([]Node, 0, initialNodes),
			},
			seen: make(map[NodeID]struct{}, initialNodes),
		}
		rootNode, err := walker.walk(ctx, root)
		if errors.Is(err, ErrStaleGeneration) || errors.Is(walker.err, ErrStaleGeneration) {
			if requestedRoot == (NodeID{}) {
				continue
			}
			return Snapshot{}, err
		}
		if walker.err != nil {
			return Snapshot{}, walker.err
		}
		if err != nil && (ctx.Err() != nil || len(walker.snapshot.Nodes) == 0) {
			return Snapshot{}, err
		}
		walker.snapshot.Root = rootNode
		walker.snapshot.CapturedAt = now
		walker.snapshot.Generation = expectedGeneration
		walker.snapshot.Source = "at-spi"
		walker.snapshot.ProviderErrors = walker.providerErrors
		if generationErr := b.generationError(expectedGeneration); generationErr != nil {
			if requestedRoot == (NodeID{}) {
				continue
			}
			return Snapshot{}, generationErr
		}
		// A cached read can race with a provider filling its cache. Retry
		// against the same explicit handle while it is still valid.
		retryObservation := requestedRoot == (NodeID{}) || (!opts.Fresh && attempt == 0)
		if observationErr := b.observationChangesError(expectedObservation, root, walker.snapshot, opts.Fresh); observationErr != nil {
			if retryObservation {
				continue
			}
			return Snapshot{}, observationErr
		}
		// Fresh nodes own their decoded fields. Cache publication below
		// still copies them before handing the response to the caller.
		// Keep large walks on the indexed sizing path.
		result := walker.snapshot
		if len(result.Nodes) > 0 {
			result.Root = result.Nodes[0]
		}
		if opts.Fresh && len(result.Nodes) > 0 && len(result.Nodes) <= 32 && snapshotJSONSize(result) <= opts.MaxTotalBytes {
			result.Nodes = result.Nodes[:len(result.Nodes):len(result.Nodes)]
		} else {
			result, err = boundSnapshotResponse(result, opts.MaxTotalBytes)
			if err != nil {
				return Snapshot{}, err
			}
		}
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		if focusOnly {
			// Validate the observation but never cache a partial set of fields.
			key = ""
		}
		if err := b.publishSnapshot(key, expectedGeneration, expectedObservation, root, opts.Fresh, result); err != nil {
			if requestedRoot == (NodeID{}) && errors.Is(err, ErrStaleGeneration) {
				continue
			}
			if retryObservation && errors.Is(err, ErrObservationChanged) {
				continue
			}
			return Snapshot{}, err
		}
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		return result, nil
	}
	return Snapshot{}, fmt.Errorf("%w: bounded retry exhausted", ErrStaleGeneration)
}

func snapshotKey(root NodeID, opts SnapshotOptions) string {
	// Cache keys are built on a small stack buffer rather than allocating a
	// temporary string for each number and joining the pieces afterward.
	// Keep the exact separator and bool encoding used by existing cache keys.
	var storage [192]byte
	key := storage[:0]
	key = append(key, root.BusName...)
	key = append(key, 0)
	key = append(key, root.ObjectPath...)
	key = append(key, 0)
	key = strconv.AppendUint(key, root.Generation, 10)
	key = append(key, 0)
	key = strconv.AppendUint(key, effectiveIncarnation(root), 10)
	for _, value := range [...]int{opts.MaxDepth, opts.MaxNodes, opts.MaxTextBytes, opts.MaxTotalBytes} {
		key = append(key, 0)
		key = strconv.AppendInt(key, int64(value), 10)
	}
	for _, value := range [...]bool{opts.VisibleOnly, opts.AllowSensitive, opts.AllowDesktopRoot} {
		key = append(key, 0)
		key = strconv.AppendBool(key, value)
	}
	key = append(key, 0)
	// Roles may contain commas (or other separators). Length-prefix every
	// element to prevent distinct traversal policies sharing cached snapshots.
	for _, role := range opts.SkipRoles {
		key = strconv.AppendInt(key, int64(len(role)), 10)
		key = append(key, ':')
		key = append(key, role...)
		key = append(key, 0)
	}
	return string(key)
}

func (b *dbusBackend) generationError(expected uint64) error {
	current := b.Generation()
	if current == expected {
		return nil
	}
	return fmt.Errorf("%w: expected %d, current %d: %w", ErrStaleGeneration, expected, current, ErrStaleNode)
}

func (b *dbusBackend) publishSnapshot(key string, expectedGeneration, expectedObservation uint64, root NodeID, fresh bool, snapshot Snapshot) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.disconnected {
		return ErrDisconnected
	}
	if b.generation != expectedGeneration {
		return fmt.Errorf("%w: expected %d, current %d: %w", ErrStaleGeneration, expectedGeneration, b.generation, ErrStaleNode)
	}
	if !b.handleCurrentLocked(root) {
		return ErrStaleNode
	}
	if err := b.observationChangesErrorLocked(expectedObservation, root, snapshot, fresh); err != nil {
		return err
	}
	if key == "" {
		return nil
	}
	if b.cache == nil {
		b.cache = make(map[string]cachedSnapshot)
	}
	b.cache[key] = cachedSnapshot{at: snapshot.CapturedAt, snapshot: cloneSnapshot(snapshot)}
	return nil
}

func (b *dbusBackend) observationChangesError(expected uint64, root NodeID, snapshot Snapshot, fresh bool) error {
	if b == nil {
		return ErrDisconnected
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.observationChangesErrorLocked(expected, root, snapshot, fresh)
}

func (b *dbusBackend) observationChangesErrorLocked(expected uint64, root NodeID, snapshot Snapshot, fresh bool) error {
	if expected == b.observationRevision {
		return nil
	}
	if expected < b.observationFloor {
		return fmt.Errorf("%w: event history for revision %d is no longer complete", ErrObservationChanged, expected)
	}
	nodes := make(map[objectIdentity]Node, len(snapshot.Nodes)+1)
	for _, node := range snapshot.Nodes {
		nodes[objectIdentity{busName: node.ID.BusName, objectPath: node.ID.ObjectPath}] = node
	}
	if snapshot.Root.ID.valid() {
		nodes[objectIdentity{busName: snapshot.Root.ID.BusName, objectPath: snapshot.Root.ID.ObjectPath}] = snapshot.Root
	}
	rootID := objectIdentity{busName: root.BusName, objectPath: root.ObjectPath}
	for change := range b.observationChangesAfterLocked(expected) {
		if err := observationChangeError(change, rootID, rootID, snapshot.Root.Role, nodes, fresh); err != nil {
			return err
		}
	}
	return nil
}

func observationChangeError(change observationChange, rootID, root objectIdentity, rootRole string, nodes map[objectIdentity]Node, fresh bool) error { //nolint:gocyclo // each signal type has a distinct fail-closed relevance rule.
	if change.unknown {
		return fmt.Errorf("%w: signal identity could not be established", ErrObservationChanged)
	}
	if change.cacheAdd {
		return cacheAdditionError(change, rootID, nodes, fresh)
	}
	if change.cacheRemove || change.childrenRemove {
		return cacheRemovalError(change, root, nodes)
	}
	if _, relevant := nodes[change.node]; relevant {
		return fmt.Errorf("%w: provider state changed for an observed object", ErrObservationChanged)
	}
	if atspiSignal(change.kind, eventWindowIface, "Create") &&
		(root.busName == registryName || (rootRole == "application" && change.node.busName == root.busName)) {
		return fmt.Errorf("%w: window creation could add a semantic match to the observed scope", ErrObservationChanged)
	}
	return nil
}

func cacheAdditionError(change observationChange, rootID objectIdentity, nodes map[objectIdentity]Node, fresh bool) error {
	added, addedInScope := nodes[change.node]
	parent, parentInScope := nodes[change.parent]
	if !addedInScope && !parentInScope {
		// Distinct application buses are outside an application or window
		// snapshot. Within the same app, object paths are opaque, so unknown
		// ancestry cannot establish that an addition belongs to another window.
		if rootID.busName != registryName && change.node.busName != rootID.busName {
			return nil
		}
		return fmt.Errorf("%w: cache addition ancestry is unknown within the observed scope", ErrObservationChanged)
	}
	if !fresh {
		return fmt.Errorf("%w: accessibility cache changed during a cached snapshot", ErrObservationChanged)
	}
	if !addedInScope || !parentInScope {
		return fmt.Errorf("%w: new child or parent was not present in the fresh snapshot", ErrObservationChanged)
	}
	if (objectIdentity{busName: added.Parent.BusName, objectPath: added.Parent.ObjectPath}) != change.parent ||
		!containsObjectIdentity(parent.Children, change.node) || !cacheNodeMatchesItem(added, change.cacheItem) {
		return fmt.Errorf("%w: new object ancestry was not established by the fresh snapshot", ErrObservationChanged)
	}
	return nil
}

func containsObjectIdentity(ids []NodeID, want objectIdentity) bool {
	for _, id := range ids {
		if id.BusName == want.busName && id.ObjectPath == want.objectPath {
			return true
		}
	}
	return false
}

func cacheNodeMatchesItem(node Node, item cacheItem) bool {
	if node.Name != item.Name || node.Description != item.Description || node.RoleID != item.Role || node.ChildCount != int(maxInt32(item.ChildCount)) {
		return false
	}
	if !sameStringSet(node.Interfaces, item.Interfaces) {
		return false
	}
	states := make([]string, 0, len(item.States))
	for word, bits := range item.States {
		for bit := uint32(0); bit < 32; bit++ {
			if bits&(uint32(1)<<bit) != 0 {
				if name := stateName(uint32(word*32) + bit); name != "" {
					states = append(states, name)
				}
			}
		}
	}
	return sameStringSet(node.States, states)
}

func sameStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	counts := make(map[string]int, len(left))
	for _, value := range left {
		counts[value]++
	}
	for _, value := range right {
		counts[value]--
	}
	for _, count := range counts {
		if count != 0 {
			return false
		}
	}
	return true
}

func cacheRemovalError(change observationChange, root objectIdentity, nodes map[objectIdentity]Node) error {
	_, removedInScope := nodes[change.node]
	_, parentInScope := nodes[change.parent]
	_, removedChildInScope := nodes[change.removedChild]
	if removedInScope || parentInScope || removedChildInScope || (!change.parent.valid() && change.node.busName == root.busName) {
		return fmt.Errorf("%w: object removal intersected the fresh snapshot", ErrObservationChanged)
	}
	return nil
}

func (b *dbusBackend) applicationResolutionChangesError(expected uint64, desktop NodeID, observed []Node) error {
	if b == nil {
		return ErrDisconnected
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if expected == b.observationRevision {
		return nil
	}
	if expected < b.observationFloor {
		return fmt.Errorf("%w: event history for revision %d is no longer complete", ErrObservationChanged, expected)
	}
	desktopIdentity := objectIdentity{busName: desktop.BusName, objectPath: desktop.ObjectPath}
	apps := make(map[objectIdentity]struct{}, len(observed))
	appBuses := make(map[string]struct{}, len(observed))
	for _, node := range observed {
		identity := objectIdentity{busName: node.ID.BusName, objectPath: node.ID.ObjectPath}
		apps[identity] = struct{}{}
		appBuses[identity.busName] = struct{}{}
	}
	for change := range b.observationChangesAfterLocked(expected) {
		if change.unknown {
			return fmt.Errorf("%w: signal identity could not be established", ErrObservationChanged)
		}
		if change.node == desktopIdentity || change.parent == desktopIdentity {
			return fmt.Errorf("%w: desktop application list changed during fresh resolution", ErrObservationChanged)
		}
		if _, ok := apps[change.node]; ok {
			return fmt.Errorf("%w: application identity changed during fresh resolution", ErrObservationChanged)
		}
		if _, ok := apps[change.removedChild]; ok {
			return fmt.Errorf("%w: application was removed during fresh resolution", ErrObservationChanged)
		}
		if change.cacheRemove && !change.parent.valid() {
			if _, relevant := appBuses[change.node.busName]; relevant {
				return fmt.Errorf("%w: removed cache object ancestry is unknown within the observed application", ErrObservationChanged)
			}
		}
	}
	return nil
}

func (b *dbusBackend) windowResolutionChangesError(expected uint64, desktop NodeID, apps []Application, observedCandidates []Node) error {
	if b == nil {
		return ErrDisconnected
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if expected == b.observationRevision {
		return nil
	}
	if expected < b.observationFloor {
		return fmt.Errorf("%w: event history for revision %d is no longer complete", ErrObservationChanged, expected)
	}
	nodes := make(map[objectIdentity]Node, len(apps)+len(observedCandidates)+1)
	for _, app := range apps {
		nodes[objectIdentity{busName: app.ID.BusName, objectPath: app.ID.ObjectPath}] = app.Node
	}
	for _, node := range observedCandidates {
		nodes[objectIdentity{busName: node.ID.BusName, objectPath: node.ID.ObjectPath}] = node
	}
	desktopIdentity := objectIdentity{busName: desktop.BusName, objectPath: desktop.ObjectPath}
	for change := range b.observationChangesAfterLocked(expected) {
		if err := windowResolutionChangeError(change, desktopIdentity, apps, nodes); err != nil {
			return err
		}
	}
	return nil
}

func windowResolutionChangeError(change observationChange, desktop objectIdentity, apps []Application, nodes map[objectIdentity]Node) error {
	if change.unknown {
		return fmt.Errorf("%w: signal identity could not be established", ErrObservationChanged)
	}
	if change.node == desktop || change.parent == desktop {
		return fmt.Errorf("%w: desktop application list changed during fresh window resolution", ErrObservationChanged)
	}
	for _, app := range apps {
		appIdentity := objectIdentity{busName: app.ID.BusName, objectPath: app.ID.ObjectPath}
		if err := observationChangeError(change, appIdentity, appIdentity, "application", nodes, true); err != nil {
			return err
		}
	}
	if change.childrenRemove {
		if _, ok := nodes[change.removedChild]; ok {
			return fmt.Errorf("%w: removed window intersects the fresh resolution", ErrObservationChanged)
		}
	}
	return nil
}

func boundSnapshotResponse(snapshot Snapshot, maxBytes int) (Snapshot, error) {
	// The size search reads source nodes; trimming and returned projections use owned slices.
	if len(snapshot.Nodes) > 0 {
		snapshot.Root = snapshot.Nodes[0]
	}
	if maxBytes <= 0 {
		return cloneSnapshotResponse(snapshot), nil
	}
	nodeSizes, prefixNodeSizes := snapshotNodeSizeIndex(snapshot.Nodes)
	rootSize := snapshotRootJSONSize(snapshot, nodeSizes)
	if snapshotJSONSizeFromParts(snapshot, rootSize, prefixNodeSizes[len(snapshot.Nodes)], len(snapshot.Nodes), snapshot.Nodes == nil) <= maxBytes {
		return cloneSnapshotResponse(snapshot), nil
	}
	snapshot.Truncated = true
	snapshot.TruncationReasons = append([]string(nil), snapshot.TruncationReasons...)
	snapshot.TruncationReasons = appendUnique(snapshot.TruncationReasons, fmt.Sprintf("max total bytes %d", maxBytes))
	baseSize := snapshotJSONBaseSize(snapshot)
	snapshot, nodeSizes = boundSnapshotNodes(snapshot, nodeSizes, maxBytes)
	if len(snapshot.Nodes) > 0 {
		snapshot.Root = snapshot.Nodes[0]
	}
	rebuildSnapshotPrefixSizes(prefixNodeSizes, nodeSizes)
	rootSize = snapshotRootJSONSize(snapshot, nodeSizes)
	if snapshotJSONSizeFromBase(baseSize, rootSize, prefixNodeSizes[len(snapshot.Nodes)], len(snapshot.Nodes), snapshot.Nodes == nil) <= maxBytes {
		return cloneSnapshotResponse(snapshot), nil
	}

	originalRoot := snapshot.Root.ID
	snapshot = projectSnapshotPrefixWithinBudget(snapshot, nodeSizes, prefixNodeSizes, baseSize, maxBytes, originalRoot)
	if snapshotJSONSize(snapshot) > maxBytes {
		return minimumSnapshotResponse(snapshot, originalRoot, maxBytes)
	}
	return snapshot, nil
}

func snapshotNodeSizeIndex(nodes []Node) ([]int, []int) {
	nodeSizes := make([]int, len(nodes))
	prefixNodeSizes := make([]int, len(nodes)+1)
	for i, node := range nodes {
		nodeSizes[i] = estimateNodeJSONSize(node)
		prefixNodeSizes[i+1] = addJSONSize(prefixNodeSizes[i], nodeSizes[i])
	}
	return nodeSizes, prefixNodeSizes
}

func snapshotRootJSONSize(snapshot Snapshot, nodeSizes []int) int {
	if len(snapshot.Nodes) > 0 {
		return nodeSizes[0]
	}
	return estimateNodeJSONSize(snapshot.Root)
}

func cloneSnapshotResponse(snapshot Snapshot) Snapshot {
	snapshot.Nodes = cloneSnapshotNodes(snapshot.Nodes)
	if len(snapshot.Nodes) > 0 {
		snapshot.Root = snapshot.Nodes[0]
	} else {
		snapshot.Root = cloneSnapshotRoot(snapshot.Root)
	}
	return snapshot
}

func boundSnapshotNodes(snapshot Snapshot, nodeSizes []int, maxBytes int) (Snapshot, []int) {
	var boundedNodes []Node
	for i := range snapshot.Nodes {
		if nodeSizes[i]+60 <= maxBytes {
			continue
		}
		if boundedNodes == nil {
			boundedNodes = append([]Node(nil), snapshot.Nodes...)
		}
		boundedNodes[i] = boundNodeResponse(snapshot.Nodes[i], maxBytes)
		nodeSizes[i] = estimateNodeJSONSize(boundedNodes[i])
	}
	if boundedNodes != nil {
		snapshot.Nodes = boundedNodes
	}
	return snapshot, nodeSizes
}

func rebuildSnapshotPrefixSizes(prefixNodeSizes, nodeSizes []int) {
	prefixNodeSizes[0] = 0
	for i, nodeSize := range nodeSizes {
		prefixNodeSizes[i+1] = addJSONSize(prefixNodeSizes[i], nodeSize)
	}
}

func projectSnapshotPrefixWithinBudget(snapshot Snapshot, nodeSizes, prefixNodeSizes []int, baseSize, maxBytes int, originalRoot NodeID) Snapshot {
	// Binary search uses a conservative size estimate and returns the largest prefix that fits.
	high := maximumPotentialSnapshotPrefix(snapshot, nodeSizes, baseSize, maxBytes, originalRoot)
	var retained map[NodeID]struct{}
	if high > 0 {
		retained = make(map[NodeID]struct{}, high)
	}
	low, best := 0, -1
	for low <= high {
		middle := low + (high-low)/2
		clear(retained)
		for _, node := range snapshot.Nodes[:middle] {
			retained[node.ID] = struct{}{}
		}
		if snapshotJSONSizeForPrefix(snapshot, middle, nodeSizes, prefixNodeSizes, baseSize, retained, originalRoot) <= maxBytes {
			best = middle
			low = middle + 1
			continue
		}
		high = middle - 1
	}
	if best < 0 {
		snapshot.Nodes = nil
		snapshot.Root = Node{ID: originalRoot}
	} else {
		// The returned graph owns its nodes too, so the caller's snapshot is not
		// aliased by whatever the caller does with the result.
		snapshot.Nodes = cloneSnapshotNodes(snapshot.Nodes[:best])
		if best == 0 {
			snapshot.Root = Node{ID: originalRoot}
		} else {
			snapshot.Root = snapshot.Nodes[0]
			clear(retained)
			for _, node := range snapshot.Nodes {
				retained[node.ID] = struct{}{}
			}
			pruneSnapshotReferencesWithRetained(&snapshot, retained)
		}
	}
	return snapshot
}

func minimumSnapshotResponse(snapshot Snapshot, originalRoot NodeID, maxBytes int) (Snapshot, error) {
	minimum := snapshot
	minimum.Nodes = nil
	minimum.Root = Node{ID: originalRoot}
	minimum.Warnings = nil
	minimum.ProviderErrors = 0
	pruneSnapshotReferences(&minimum)
	minimumSize := snapshotJSONSize(minimum)
	if minimumSize > maxBytes {
		return Snapshot{}, fmt.Errorf("%w: minimum response is %d bytes, limit is %d", ErrResponseBudget, minimumSize, maxBytes)
	}
	return minimum, nil
}

// maximumPotentialSnapshotPrefix excludes prefixes whose nodes cannot fit even
// after every child and relation reference outside the prefix has been pruned.
func maximumPotentialSnapshotPrefix(snapshot Snapshot, nodeSizes []int, baseSize, maxBytes int, originalRoot NodeID) int {
	var nodesSize int
	rootSize := estimateNodeJSONSize(Node{ID: originalRoot})
	limit := 0
	for i, node := range snapshot.Nodes {
		minimumSize := estimateNodeJSONSizeAfterReferencePruning(node, nodeSizes[i], nil)
		nodesSize = addJSONSize(nodesSize, minimumSize)
		if i == 0 {
			rootSize = minimumSize
		}
		candidateSize := snapshotJSONSizeFromBase(baseSize, rootSize, nodesSize, i+1, false)
		if candidateSize > maxBytes {
			return limit
		}
		limit = i + 1
	}
	return limit
}

func cloneSnapshotRoot(root Node) Node {
	return cloneSnapshotNodes([]Node{root})[0]
}

// cloneSnapshotNodes copies every mutable node collection so callers can use a
// projection without changing the snapshot it was derived from.
func cloneSnapshotNodes(nodes []Node) []Node {
	if len(nodes) == 0 {
		return nil
	}
	var totalChildren, totalRelationTargets, totalActions int
	var totalInterfaces, totalStates, totalWarnings int
	for _, node := range nodes {
		totalChildren += len(node.Children)
		totalActions += len(node.Actions)
		totalInterfaces += len(node.Interfaces)
		totalStates += len(node.States)
		totalWarnings += len(node.Warnings)
		for _, targets := range node.Relations {
			totalRelationTargets += len(targets)
		}
	}
	children := make([]NodeID, totalChildren)
	relationTargets := make([]NodeID, totalRelationTargets)
	actions := make([]Action, totalActions)
	interfaces := make([]string, totalInterfaces)
	states := make([]string, totalStates)
	warnings := make([]string, totalWarnings)
	var childOffset, relationOffset, actionOffset int
	var interfaceOffset, stateOffset, warningOffset int
	out := make([]Node, len(nodes))
	for i := range nodes {
		out[i] = nodes[i]
		if attrs := nodes[i].Attributes; attrs != nil {
			out[i].Attributes = make(map[string]string, len(attrs))
			for k, v := range attrs {
				out[i].Attributes[k] = v
			}
		}
		if relations := nodes[i].Relations; relations != nil {
			out[i].Relations = make(map[string][]NodeID, len(relations))
			for relation, targets := range relations {
				if len(targets) == 0 {
					out[i].Relations[relation] = nil
					continue
				}
				end := relationOffset + len(targets)
				copy(relationTargets[relationOffset:end], targets)
				out[i].Relations[relation] = relationTargets[relationOffset:end:end]
				relationOffset = end
			}
		}
		if nodes[i].Value != nil {
			value := *nodes[i].Value
			out[i].Value = &value
		}
		if nodes[i].Selection != nil {
			selection := *nodes[i].Selection
			out[i].Selection = &selection
		}
		if nodes[i].Table != nil {
			table := *nodes[i].Table
			out[i].Table = &table
		}
		if nodes[i].Document != nil {
			document := *nodes[i].Document
			out[i].Document = &document
		}
		out[i].Children = cloneSliceIntoPool(nodes[i].Children, children, &childOffset)
		out[i].Actions = cloneSliceIntoPool(nodes[i].Actions, actions, &actionOffset)
		out[i].Interfaces = cloneSliceIntoPool(nodes[i].Interfaces, interfaces, &interfaceOffset)
		out[i].States = cloneSliceIntoPool(nodes[i].States, states, &stateOffset)
		out[i].Warnings = cloneSliceIntoPool(nodes[i].Warnings, warnings, &warningOffset)
	}
	return out
}

// cloneSliceIntoPool gives each node a capacity-bounded slice in clone-owned storage.
func cloneSliceIntoPool[T any](source, pool []T, offset *int) []T {
	if source == nil {
		return nil
	}
	if len(source) == 0 {
		return make([]T, 0)
	}
	start := *offset
	end := start + len(source)
	copy(pool[start:end], source)
	*offset = end
	return pool[start:end:end]
}

// snapshotJSONSizeForPrefix sizes a candidate after excluding references beyond its node prefix.
func snapshotJSONSizeForPrefix(snapshot Snapshot, nodeCount int, nodeSizes, prefixNodeSizes []int, baseSize int, retained map[NodeID]struct{}, originalRoot NodeID) int {
	nodesSize := prefixNodeSizes[nodeCount]
	for i, node := range snapshot.Nodes[:nodeCount] {
		if len(node.Children) == 0 && len(node.Relations) == 0 {
			continue
		}
		prunedSize := estimateNodeJSONSizeAfterReferencePruning(node, nodeSizes[i], retained)
		nodesSize = addJSONSize(nodesSize-nodeSizes[i], prunedSize)
	}
	rootSize := estimateNodeJSONSize(Node{ID: originalRoot})
	if nodeCount > 0 {
		rootSize = estimateNodeJSONSizeAfterReferencePruning(snapshot.Nodes[0], nodeSizes[0], retained)
	}
	return snapshotJSONSizeFromBase(baseSize, rootSize, nodesSize, nodeCount, nodeCount == 0)
}

func estimateNodeJSONSizeAfterReferencePruning(node Node, size int, retained map[NodeID]struct{}) int {
	if len(node.Children) > 0 {
		childrenSize := 2
		keptChildren := 0
		for _, child := range node.Children {
			if _, ok := retained[child]; !ok {
				continue
			}
			if keptChildren > 0 {
				childrenSize = addJSONSize(childrenSize, 1)
			}
			childrenSize = addJSONSize(childrenSize, estimateNodeIDJSONSize(child))
			keptChildren++
		}
		if keptChildren < len(node.Children) {
			size -= estimateJSONMemberSize("children", estimateNodeIDSliceJSONSize(node.Children))
			if keptChildren > 0 {
				size = addJSONSize(size, estimateJSONMemberSize("children", childrenSize))
			}
		}
	}
	if len(node.Relations) > 0 {
		relationsSize, keptRelations := estimatePrunedRelationsJSONSize(node.Relations, retained)
		size -= estimateJSONMemberSize("relations", estimateRelationsJSONSize(node.Relations))
		if keptRelations > 0 {
			size = addJSONSize(size, estimateJSONMemberSize("relations", relationsSize))
		}
	}
	return size
}

func estimatePrunedRelationsJSONSize(relations map[string][]NodeID, retained map[NodeID]struct{}) (int, int) {
	size := 2
	keptRelations := 0
	for relation, targets := range relations {
		targetsSize := 2
		keptTargets := 0
		for _, target := range targets {
			if _, ok := retained[target]; !ok {
				continue
			}
			if keptTargets > 0 {
				targetsSize = addJSONSize(targetsSize, 1)
			}
			targetsSize = addJSONSize(targetsSize, estimateNodeIDJSONSize(target))
			keptTargets++
		}
		if keptTargets == 0 {
			continue
		}
		if keptRelations > 0 {
			size = addJSONSize(size, 1)
		}
		size = addJSONSize(size, jsonStringSize(relation))
		size = addJSONSize(size, 1)
		size = addJSONSize(size, targetsSize)
		keptRelations++
	}
	return size, keptRelations
}

func pruneSnapshotReferences(snapshot *Snapshot) {
	if snapshot == nil || len(snapshot.Nodes) == 0 {
		return
	}
	retained := make(map[NodeID]struct{}, len(snapshot.Nodes))
	for _, node := range snapshot.Nodes {
		retained[node.ID] = struct{}{}
	}
	pruneSnapshotReferencesWithRetained(snapshot, retained)
}

func pruneSnapshotReferencesWithRetained(snapshot *Snapshot, retained map[NodeID]struct{}) {
	if snapshot == nil {
		return
	}
	for i := range snapshot.Nodes {
		node := &snapshot.Nodes[i]
		children := node.Children[:0]
		for _, child := range node.Children {
			if _, ok := retained[child]; ok {
				children = append(children, child)
			}
		}
		node.Children = children
		for relation, targets := range node.Relations {
			kept := targets[:0]
			for _, target := range targets {
				if _, ok := retained[target]; ok {
					kept = append(kept, target)
				}
			}
			if len(kept) == 0 {
				delete(node.Relations, relation)
			} else {
				node.Relations[relation] = kept
			}
		}
	}
	if len(snapshot.Nodes) > 0 {
		snapshot.Root = snapshot.Nodes[0]
	}
}

func boundNodeResponse(node Node, maxBytes int) Node {
	for estimateNodeJSONSize(node)+60 > maxBytes {
		switch {
		case node.Text != "":
			// Text is nonempty here, so halving its length always shrinks it.
			limit := len(node.Text) / 2
			node.Text, _ = truncateUTF8(node.Text, limit)
			node.TextTruncated = true
		case node.Attributes != nil:
			node.Attributes = nil
		case node.Relations != nil:
			node.Relations = nil
		case node.Actions != nil:
			node.Actions = nil
		case node.Warnings != nil:
			node.Warnings = nil
		case node.Description != "":
			node.Description = ""
		case node.Name != "":
			node.Name = ""
		case node.Interfaces != nil:
			node.Interfaces = nil
		case node.States != nil:
			node.States = nil
		case node.Children != nil:
			node.Children = nil
		default:
			return node
		}
	}
	return node
}

// estimateNodeJSONSize returns a conservative upper bound for a node's JSON
// representation. String token sizes follow encoding/json's escaping rules;
// fixed structural allowances cover field names, punctuation, and scalar
// values so response-budget enforcement cannot admit an oversized node.
func estimateNodeJSONSize(node Node) int {
	// A zero Node contributes 248 JSON bytes, including two 45-byte NodeID
	// values. This fixed remainder covers its outer fields and zero-valued
	// scalar members; variable NodeID contents are counted separately.
	const fixedNodeStructure = 158
	n := fixedNodeStructure
	n = addJSONSize(n, estimateNodeStringsAndIDsJSONSize(node))
	n = addJSONSize(n, estimateNodeScalarFieldsJSONSize(node))
	n = addJSONSize(n, estimateNodeCollectionsJSONSize(node))
	n = addJSONSize(n, estimateNodeOptionalInfoJSONSize(node))
	return n
}

func estimateNodeStringsAndIDsJSONSize(node Node) int {
	n := 0
	n = addJSONSize(n, estimateStringFieldJSONSize("name", node.Name))
	n = addJSONSize(n, estimateStringFieldJSONSize("description", node.Description))
	n = addJSONSize(n, estimateStringFieldJSONSize("role", node.Role))
	n = addJSONSize(n, estimateStringFieldJSONSize("text", node.Text))
	n = addJSONSize(n, estimateNodeIDJSONSize(node.ID))
	n = addJSONSize(n, estimateNodeIDJSONSize(node.Parent))
	return n
}

func estimateNodeScalarFieldsJSONSize(node Node) int {
	n := 0
	for _, value := range []int{node.Bounds.X, node.Bounds.Y, node.Bounds.Width, node.Bounds.Height, node.ChildCount} {
		n = addJSONSize(n, decimalIntSize(value)-1)
	}
	if node.RoleID != 0 {
		n = addJSONSize(n, estimateJSONMemberSize("roleId", decimalUint32Size(node.RoleID)))
	}
	if node.TextTruncated {
		n = addJSONSize(n, estimateJSONMemberSize("textTruncated", len("true")))
	}
	if node.Redacted {
		n = addJSONSize(n, estimateJSONMemberSize("redacted", len("true")))
	}
	return n
}

func estimateNodeCollectionsJSONSize(node Node) int {
	n := 0
	if len(node.Interfaces) > 0 {
		n = addJSONSize(n, estimateJSONMemberSize("interfaces", estimateStringSliceJSONSize(node.Interfaces)))
	}
	if len(node.States) > 0 {
		n = addJSONSize(n, estimateJSONMemberSize("states", estimateStringSliceJSONSize(node.States)))
	}
	if len(node.Warnings) > 0 {
		n = addJSONSize(n, estimateJSONMemberSize("warnings", estimateStringSliceJSONSize(node.Warnings)))
	}
	if len(node.Children) > 0 {
		n = addJSONSize(n, estimateJSONMemberSize("children", estimateNodeIDSliceJSONSize(node.Children)))
	}
	if len(node.Attributes) > 0 {
		n = addJSONSize(n, estimateJSONMemberSize("attributes", estimateStringMapJSONSize(node.Attributes)))
	}
	if len(node.Relations) > 0 {
		n = addJSONSize(n, estimateJSONMemberSize("relations", estimateRelationsJSONSize(node.Relations)))
	}
	if len(node.Actions) > 0 {
		n = addJSONSize(n, estimateJSONMemberSize("actions", estimateActionsJSONSize(node.Actions)))
	}
	return n
}

func estimateNodeOptionalInfoJSONSize(node Node) int {
	n := 0
	if node.Value != nil {
		n = addJSONSize(n, estimateJSONMemberSize("value", estimateValueInfoJSONSize()))
	}
	if node.Selection != nil {
		n = addJSONSize(n, estimateJSONMemberSize("selection", estimateSelectionInfoJSONSize(*node.Selection)))
	}
	if node.Table != nil {
		n = addJSONSize(n, estimateJSONMemberSize("table", estimateTableInfoJSONSize(*node.Table)))
	}
	if node.Document != nil {
		n = addJSONSize(n, estimateJSONMemberSize("document", estimateDocumentInfoJSONSize(*node.Document)))
	}
	return n
}

// snapshotJSONSize conservatively estimates the total JSON-encoded size of a
// snapshot, including the separately serialized root node and all strings in
// the snapshot envelope. It avoids repeated full-snapshot serialization while
// binary-search truncation enforces MaxTotalBytes.
func snapshotJSONSize(snapshot Snapshot) int {
	nodesSize := 0
	for _, node := range snapshot.Nodes {
		nodesSize = addJSONSize(nodesSize, estimateNodeJSONSize(node))
	}
	return snapshotJSONSizeFromParts(snapshot, estimateNodeJSONSize(snapshot.Root), nodesSize, len(snapshot.Nodes), snapshot.Nodes == nil)
}

func snapshotJSONSizeFromParts(snapshot Snapshot, rootSize, nodesSize, nodeCount int, nodesNil bool) int {
	return snapshotJSONSizeFromBase(snapshotJSONBaseSize(snapshot), rootSize, nodesSize, nodeCount, nodesNil)
}

func snapshotJSONBaseSize(snapshot Snapshot) int {
	const fixedSnapshotStructure = 65
	n := addJSONSize(fixedSnapshotStructure, jsonStringSize(snapshot.CapturedAt.Format(time.RFC3339Nano)))
	n = addJSONSize(n, decimalUint64Size(snapshot.Generation)-1)
	if snapshot.ProviderErrors != 0 {
		n = addJSONSize(n, estimateJSONMemberSize("providerErrors", decimalIntSize(snapshot.ProviderErrors)))
	}
	if len(snapshot.TruncationReasons) > 0 {
		n = addJSONSize(n, estimateJSONMemberSize("truncationReasons", estimateStringSliceJSONSize(snapshot.TruncationReasons)))
	}
	if len(snapshot.Warnings) > 0 {
		n = addJSONSize(n, estimateJSONMemberSize("warnings", estimateStringSliceJSONSize(snapshot.Warnings)))
	}
	if snapshot.Source != "" {
		n = addJSONSize(n, estimateStringFieldJSONSize("source", snapshot.Source))
	}
	return n
}

func snapshotJSONSizeFromBase(baseSize, rootSize, nodesSize, nodeCount int, nodesNil bool) int {
	n := addJSONSize(baseSize, rootSize)
	switch {
	case nodesNil:
		n = addJSONSize(n, len("null"))
	case nodeCount == 0:
		n = addJSONSize(n, 2)
	default:
		n = addJSONSize(n, 2)
		n = addJSONSize(n, nodeCount-1)
		n = addJSONSize(n, nodesSize)
	}
	return n
}

func estimateNodeIDJSONSize(id NodeID) int {
	const fixedNodeIDStructure = 40
	n := fixedNodeIDStructure
	n = addJSONSize(n, jsonStringSize(id.BusName))
	n = addJSONSize(n, jsonStringSize(id.ObjectPath))
	n = addJSONSize(n, decimalUint64Size(id.Generation))
	if id.Incarnation != 0 {
		n = addJSONSize(n, addJSONSize(1, estimateJSONMemberSize("incarnation", decimalUint64Size(id.Incarnation))))
	}
	return n
}

func estimateNodeIDSliceJSONSize(values []NodeID) int {
	n := 2
	for i, value := range values {
		if i > 0 {
			n = addJSONSize(n, 1)
		}
		n = addJSONSize(n, estimateNodeIDJSONSize(value))
	}
	return n
}

func estimateActionsJSONSize(values []Action) int {
	n := 2
	for i, action := range values {
		if i > 0 {
			n = addJSONSize(n, 1)
		}
		n = addJSONSize(n, estimateActionJSONSize(action))
	}
	return n
}

func estimateStringMapJSONSize(values map[string]string) int {
	n := 2
	i := 0
	for key, value := range values {
		if i > 0 {
			n = addJSONSize(n, 1)
		}
		n = addJSONSize(n, jsonStringSize(key))
		n = addJSONSize(n, 1)
		n = addJSONSize(n, jsonStringSize(value))
		i++
	}
	return n
}

func estimateRelationsJSONSize(values map[string][]NodeID) int {
	n := 2
	i := 0
	for key, targets := range values {
		if i > 0 {
			n = addJSONSize(n, 1)
		}
		n = addJSONSize(n, jsonStringSize(key))
		n = addJSONSize(n, 1)
		if targets == nil {
			n = addJSONSize(n, len("null"))
		} else {
			n = addJSONSize(n, estimateNodeIDSliceJSONSize(targets))
		}
		i++
	}
	return n
}

func estimateValueInfoJSONSize() int {
	n := 2
	for i, field := range []string{"current", "minimum", "maximum", "minimumIncrement"} {
		if i > 0 {
			n = addJSONSize(n, 1)
		}
		n = addJSONSize(n, estimateJSONMemberSize(field, 32))
	}
	return n
}

func estimateSelectionInfoJSONSize(value SelectionInfo) int {
	return 2 + estimateJSONMemberSize("selectedChildCount", decimalInt32Size(value.SelectedChildCount))
}

func estimateTableInfoJSONSize(value TableInfo) int {
	n := 2 + estimateJSONMemberSize("rows", decimalInt32Size(value.Rows))
	n = addJSONSize(n, estimateJSONMemberSize("columns", decimalInt32Size(value.Columns)))
	return n
}

func estimateDocumentInfoJSONSize(value DocumentInfo) int {
	n := 2
	count := 0
	if value.Locale != "" {
		n = addJSONSize(n, estimateStringFieldJSONSize("locale", value.Locale))
		count++
	}
	if value.CurrentPageNumber != 0 {
		if count > 0 {
			n = addJSONSize(n, 1)
		}
		n = addJSONSize(n, estimateJSONMemberSize("currentPageNumber", decimalInt32Size(value.CurrentPageNumber)))
		count++
	}
	if value.PageCount != 0 {
		if count > 0 {
			n = addJSONSize(n, 1)
		}
		n = addJSONSize(n, estimateJSONMemberSize("pageCount", decimalInt32Size(value.PageCount)))
	}
	return n
}

func estimateActionJSONSize(action Action) int {
	n := 2 + estimateJSONMemberSize("index", decimalInt32Size(action.Index))
	for _, field := range []struct{ key, value string }{
		{key: "name", value: action.Name},
		{key: "localizedName", value: action.LocalizedName},
		{key: "description", value: action.Description},
		{key: "keyBinding", value: action.KeyBinding},
	} {
		if field.value != "" {
			n = addJSONSize(n, estimateStringFieldJSONSize(field.key, field.value))
		}
	}
	return n
}

func estimateStringFieldJSONSize(key, value string) int {
	if value == "" {
		return 0
	}
	return estimateJSONMemberSize(key, jsonStringSize(value))
}

func estimateJSONMemberSize(key string, valueSize int) int {
	// Include a trailing comma for each member so callers need not know whether
	// it is the final member in the object.
	n := len(key) + 4
	return addJSONSize(n, valueSize)
}

func decimalIntSize(value int) int {
	var buffer [20]byte
	return len(strconv.AppendInt(buffer[:0], int64(value), 10))
}

func decimalInt32Size(value int32) int {
	var buffer [11]byte
	return len(strconv.AppendInt(buffer[:0], int64(value), 10))
}

func decimalUint32Size(value uint32) int {
	var buffer [10]byte
	return len(strconv.AppendUint(buffer[:0], uint64(value), 10))
}

func decimalUint64Size(value uint64) int {
	var buffer [20]byte
	return len(strconv.AppendUint(buffer[:0], value, 10))
}

func estimateStringSliceJSONSize(values []string) int {
	if len(values) == 0 {
		return 0
	}
	n := 2
	for i, value := range values {
		if i > 0 {
			n = addJSONSize(n, 1)
		}
		n = addJSONSize(n, jsonStringSize(value))
	}
	return n
}

// jsonPlainByteSize[b] is 1 for a byte that contributes one encoded byte to a
// JSON string, and 0 for every byte that needs escaping, control-character
// handling, or multi-byte decoding. Only printable ASCII can pass through.
var jsonPlainByteSize = [256]uint8{
	0x20: 1, 1, 0, 1, 1, 1, 0, 1, 1, 1, 1, 1, 1, 1, 1, 1, // skip " and &
	0x30: 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 0, 1, 0, 1, // skip < and >
	0x40: 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1,
	0x50: 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 0, 1, 1, 1, // skip backslash
	0x60: 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1,
	0x70: 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1,
}

func jsonStringSize(value string) int {
	// The original byte count covers unescaped ASCII and valid UTF-8.
	// Only add the bytes needed by JSON escaping or invalid UTF-8 repair.
	n := addJSONSize(len(value), 2)
	for i := 0; i < len(value); {
		for i+4 <= len(value) {
			block := value[i : i+4]
			if jsonPlainByteSize[block[0]]&jsonPlainByteSize[block[1]]&
				jsonPlainByteSize[block[2]]&jsonPlainByteSize[block[3]] == 0 {
				break
			}
			i += 4
		}
		if i == len(value) {
			break
		}
		if jsonPlainByteSize[value[i]] != 0 {
			i++
			continue
		}
		switch value[i] {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			n = addJSONSize(n, 1)
			i++
		case '<', '>', '&':
			n = addJSONSize(n, 5)
			i++
		default:
			if value[i] < 0x20 {
				n = addJSONSize(n, 5)
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(value[i:])
			if r == utf8.RuneError && size == 1 {
				n = addJSONSize(n, 2)
			} else if r == '\u2028' || r == '\u2029' {
				n = addJSONSize(n, 6-size)
			}
			i += size
		}
	}
	return n
}

func addJSONSize(size, addition int) int {
	maxInt := int(^uint(0) >> 1)
	if addition > 0 && size > maxInt-addition {
		return maxInt
	}
	return size + addition
}

func truncateUTF8(value string, maxBytes int) (string, bool) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	if len(value) <= maxBytes {
		return value, false
	}
	value = value[:maxBytes]
	for len(value) > 0 && !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value, true
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func cloneSnapshot(in Snapshot) Snapshot {
	out := cloneSnapshotResponse(in)
	out.TruncationReasons = append([]string(nil), in.TruncationReasons...)
	out.Warnings = append([]string(nil), in.Warnings...)
	// Cache copies historically normalize empty node collections to nil.
	// Response projections preserve empty slices, so retain that distinction.
	for i := range out.Nodes {
		node := &out.Nodes[i]
		if len(node.Interfaces) == 0 {
			node.Interfaces = nil
		}
		if len(node.States) == 0 {
			node.States = nil
		}
		if len(node.Children) == 0 {
			node.Children = nil
		}
		if len(node.Warnings) == 0 {
			node.Warnings = nil
		}
		if len(node.Actions) == 0 {
			node.Actions = nil
		}
	}
	if len(out.Nodes) > 0 {
		out.Root = out.Nodes[0]
	} else {
		// A root-only cache entry retains its existing empty relation slices.
		for relation, targets := range in.Root.Relations {
			if targets != nil && len(targets) == 0 {
				out.Root.Relations[relation] = []NodeID{}
			}
		}
	}
	return out
}

type snapshotWalker struct {
	backend              snapshotBackend
	focusOnly, needsText bool
	opts                 SnapshotOptions
	snapshot             Snapshot
	seen                 map[NodeID]struct{}
	providerErrors       int
	err                  error
}

type snapshotBackend interface {
	readNode(context.Context, NodeID, NodeID, int, bool) (Node, error)
	children(context.Context, NodeID) ([]objectRef, error)
	refID(objectRef) NodeID
}

type freshSnapshotBackend interface {
	readNodeFresh(context.Context, NodeID, NodeID, int, bool) (Node, error)
	childrenFresh(context.Context, NodeID) ([]objectRef, error)
}

func (w *snapshotWalker) walk(ctx context.Context, id NodeID) (Node, error) {
	var pending snapshotChildrenRead
	if w.opts.Fresh {
		// Retire pending metadata if traversal exits before the next sibling.
		walkCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		return w.walkNode(walkCtx, id, NodeID{}, 0, &pending)
	}
	return w.walkNode(ctx, id, NodeID{}, 0, &pending)
}

func (w *snapshotWalker) walkNode(ctx context.Context, id, parent NodeID, depth int, pending *snapshotChildrenRead) (Node, error) { //nolint:gocyclo // one node visit commits bounds, cache policy, and subtree completeness together.
	if err := ctx.Err(); err != nil {
		return Node{}, err
	}
	if depth > w.opts.MaxDepth {
		w.markTruncated(fmt.Sprintf("max depth %d", w.opts.MaxDepth))
		return Node{}, fmt.Errorf("accessibility: max depth %d reached", w.opts.MaxDepth)
	}
	if len(w.snapshot.Nodes) >= w.opts.MaxNodes {
		w.markTruncated(fmt.Sprintf("max nodes %d", w.opts.MaxNodes))
		return Node{}, fmt.Errorf("accessibility: max nodes %d reached", w.opts.MaxNodes)
	}
	if _, ok := w.seen[id]; ok {
		return Node{}, nil
	}
	w.seen[id] = struct{}{}
	if recorder, ok := w.backend.(interface{ recordObjectParent(NodeID, NodeID) }); ok && parent.valid() {
		recorder.recordObjectParent(id, parent)
	}
	var node Node
	var err error
	if w.opts.Fresh {
		if backend, ok := w.backend.(*dbusBackend); ok {
			pending.options, pending.depth = &w.opts, depth
			if w.focusOnly && depth > 0 {
				node, err = backend.readFocusCandidate(ctx, id, parent, w.needsText)
				if err != nil {
					w.err = err
					return Node{}, err
				}
			}
			if !w.focusOnly || depth == 0 || node.Focused || contains(node.Interfaces, textIface) {
				node, err = backend.readNodeWithCache(ctx, id, parent, w.opts.MaxTextBytes, w.opts.AllowSensitive, false, pending)
			}
		} else if fresh, ok := w.backend.(freshSnapshotBackend); ok {
			node, err = fresh.readNodeFresh(ctx, id, parent, w.opts.MaxTextBytes, w.opts.AllowSensitive)
		} else {
			node, err = w.backend.readNode(ctx, id, parent, w.opts.MaxTextBytes, w.opts.AllowSensitive)
		}
	} else {
		node, err = w.backend.readNode(ctx, id, parent, w.opts.MaxTextBytes, w.opts.AllowSensitive)
	}
	if err != nil {
		return Node{}, err
	}
	if !w.opts.includesNode(node, depth) {
		return Node{}, nil
	}
	if len(node.Warnings) > 0 {
		w.snapshot.Warnings = append(w.snapshot.Warnings, node.Warnings...)
		w.providerErrors += len(node.Warnings)
	}
	nodeIndex := len(w.snapshot.Nodes)
	w.snapshot.Nodes = append(w.snapshot.Nodes, node)
	if node.ChildCount > 0 {
		if w.opts.skipRole(node.Role) {
			w.markTruncated(fmt.Sprintf("subtree below role %q was skipped", node.Role))
		} else if err := w.walkChildren(ctx, &node, id, depth, pending.call); err != nil {
			return Node{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Node{}, err
	}
	w.snapshot.Nodes[nodeIndex] = node
	return node, nil
}

func (o SnapshotOptions) includesNode(node Node, depth int) bool {
	return !o.VisibleOnly || depth == 0 || (node.Visible && node.Showing)
}

func (o SnapshotOptions) skipRole(role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	for _, skipped := range o.SkipRoles {
		if role == skipped {
			return true
		}
	}
	return false
}

func (w *snapshotWalker) snapshotChildren(ctx context.Context, id NodeID, pending *dbus.Call) ([]objectRef, error) {
	if pending != nil {
		backend, ok := w.backend.(*dbusBackend)
		if !ok {
			return nil, fmt.Errorf("accessibility: pending children require D-Bus backend")
		}
		return backend.finishChildren(id, <-pending.Done)
	}
	if w.opts.Fresh {
		if fresh, ok := w.backend.(freshSnapshotBackend); ok {
			return fresh.childrenFresh(ctx, id)
		}
	}
	return w.backend.children(ctx, id)
}

func (w *snapshotWalker) prepareSiblingRead(next *snapshotChildrenRead, depth, index int, children []objectRef) {
	if !w.opts.Fresh || w.focusOnly || depth >= w.opts.MaxDepth || w.opts.MaxNodes-len(w.snapshot.Nodes) < 2 || index+1 >= len(children) {
		return
	}
	if following := children[index+1]; following != children[index] {
		next.next = following
		next.seen = w.seen
	}
}

func (w *snapshotWalker) walkChildren(ctx context.Context, node *Node, id NodeID, depth int, pending *dbus.Call) error {
	children, err := w.snapshotChildren(ctx, id, pending)
	if err != nil {
		if errors.Is(err, ErrStaleGeneration) {
			w.err = err
			return err
		}
		w.snapshot.Warnings = append(w.snapshot.Warnings, fmt.Sprintf("%s: %v", id.ObjectPath, err))
		w.providerErrors++
		return nil
	}
	if len(children) != node.ChildCount {
		w.markTruncated(fmt.Sprintf("child count mismatch for %s: reported %d, returned %d", id.ObjectPath, node.ChildCount, len(children)))
	}
	var prefetched prefetchedNodeMetadata
	for i, childRef := range children {
		// A locator wait with a pending event must retry from the root.
		// Never publish the partial tree, even for a nested interruption.
		if w.opts.Fresh && contextutil.LocatorInvalidated(ctx) {
			w.err = ErrObservationChanged
			return w.err
		}
		if len(w.snapshot.Nodes) >= w.opts.MaxNodes {
			w.markTruncated(fmt.Sprintf("max nodes %d", w.opts.MaxNodes))
			return nil
		}
		childID := w.backend.refID(childRef)
		var next snapshotChildrenRead
		if childID == prefetched.id {
			next.metadata = prefetched.reads
		}
		w.prepareSiblingRead(&next, depth, i, children)
		child, childErr := w.walkNode(ctx, childID, id, depth+1, &next)
		prefetched = next.following
		if childErr != nil {
			if w.err != nil {
				return w.err
			}
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(childErr, ErrStaleGeneration) {
				w.err = childErr
				return childErr
			}
			w.snapshot.Warnings = append(w.snapshot.Warnings, childErr.Error())
			w.providerErrors++
			continue
		}
		if child.ID.valid() {
			node.Children = append(node.Children, child.ID)
		}
	}
	return nil
}

func (w *snapshotWalker) markTruncated(reason string) {
	w.snapshot.Truncated = true
	for _, existing := range w.snapshot.TruncationReasons {
		if existing == reason {
			return
		}
	}
	w.snapshot.TruncationReasons = append(w.snapshot.TruncationReasons, reason)
}

func (b *dbusBackend) Find(ctx context.Context, root NodeID, query Query, opts SnapshotOptions) ([]Node, error) {
	snapshot, err := b.Snapshot(ctx, root, opts)
	if err != nil {
		return nil, err
	}
	return FilterSnapshot(snapshot, query), nil
}

// FilterSnapshot returns the snapshot nodes matching query using the same
// case-insensitive substring contract as Backend.Find. It lets callers reuse
// one bounded snapshot for both selection and diagnostic candidates instead
// of paying two AT-SPI traversals.
func FilterSnapshot(snapshot Snapshot, query Query) []Node {
	return FilterSnapshotSelector(snapshot, query.Selector())
}

// FilterSnapshotSelector is the shared predicate path for semantic discovery,
// locator waits, and actions. It resolves labels and ancestry only from nodes
// inside the supplied managed snapshot.
func FilterSnapshotSelector(snapshot Snapshot, selector Selector) []Node {
	selector.Name = strings.ToLower(strings.TrimSpace(selector.Name))
	selector.Role = strings.ToLower(strings.TrimSpace(selector.Role))
	selector.Text = strings.ToLower(strings.TrimSpace(selector.Text))
	selector.Label = strings.ToLower(strings.TrimSpace(selector.Label))
	ancestors := normalizedAncestors(selector.Ancestors)

	var matches []*Node
	var byID selectorNodeIndex
	var labelsFor map[NodeID][]NodeID
	start := 0
	if selector.Label != "" || len(ancestors) > 0 {
		// A relationship constraint can only narrow the set of direct
		// matches. Avoid indexing the tree when there is no candidate.
		for start < len(snapshot.Nodes) && !matchesSelectorNode(&snapshot.Nodes[start], selector) {
			start++
		}
		if start == len(snapshot.Nodes) {
			return []Node{}
		}
		byID = newSelectorNodeIndex(snapshot.Nodes)
		if selector.Label != "" {
			labelsFor = make(map[NodeID][]NodeID, len(snapshot.Nodes)/2)
			for i := range snapshot.Nodes {
				node := &snapshot.Nodes[i]
				for _, target := range node.Relations["label-for"] {
					labelsFor[target] = append(labelsFor[target], node.ID)
				}
			}
		}
	}
	var visited map[NodeID]struct{}
	if len(ancestors) > 0 {
		visited = make(map[NodeID]struct{}, min(len(snapshot.Nodes), 16))
	}
	for i := start; i < len(snapshot.Nodes); i++ {
		node := &snapshot.Nodes[i]
		if !matchesSelectorNode(node, selector) || !matchesLabel(byID, labelsFor, node, selector.Label) || !matchesNormalizedAncestors(byID, node, ancestors, visited) {
			continue
		}
		matches = append(matches, node)
	}
	// Keep the search scratch compact and copy full nodes only once.
	result := make([]Node, len(matches))
	for i, node := range matches {
		result[i] = *node
	}
	return result
}

// Most accessible object paths appear once in the snapshot. Compare the full
// ID at lookup so a path never resolves to another provider or incarnation.
type selectorNodeIndex struct {
	paths      map[string]*Node
	collisions map[NodeID]*Node
}

func newSelectorNodeIndex(nodes []Node) selectorNodeIndex {
	root := nodes[0].ID
	for i := range nodes {
		id := &nodes[i].ID
		if id.BusName != root.BusName || id.Generation != root.Generation {
			// Whole-desktop observations frequently repeat object paths on
			// several providers. Use full keys directly for those snapshots.
			index := selectorNodeIndex{collisions: make(map[NodeID]*Node, len(nodes))}
			for i := range nodes {
				index.collisions[nodes[i].ID] = &nodes[i]
			}
			return index
		}
	}
	index := selectorNodeIndex{paths: make(map[string]*Node, len(nodes))}
	for i := range nodes {
		index.add(&nodes[i])
	}
	return index
}

func (index *selectorNodeIndex) add(node *Node) {
	path := node.ID.ObjectPath
	if existing := index.paths[path]; existing == nil || existing.ID == node.ID {
		index.paths[path] = node
		return
	}
	if index.collisions == nil {
		index.collisions = make(map[NodeID]*Node)
	}
	index.collisions[node.ID] = node
}

func (index selectorNodeIndex) lookup(id NodeID) *Node {
	if node := index.paths[id.ObjectPath]; node != nil && node.ID == id {
		return node
	}
	return index.collisions[id]
}

// ValidateSemanticSnapshot rejects observations that cannot prove the target
// set is complete. Text limits matter only when the selector depends on text.
func ValidateSemanticSnapshot(snapshot Snapshot, selector Selector) error {
	reasons := make([]string, 0, 4)
	if snapshot.Truncated {
		if len(snapshot.TruncationReasons) == 0 {
			reasons = append(reasons, "bounded traversal was truncated")
		} else {
			reasons = append(reasons, "bounded traversal was truncated: "+strings.Join(snapshot.TruncationReasons, ", "))
		}
	}
	reasons = append(reasons, semanticSnapshotDiagnosticReasons(snapshot, selector)...)
	if len(reasons) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrIncompleteSnapshot, strings.Join(reasons, "; "))
}

func semanticSnapshotDiagnosticReasons(snapshot Snapshot, selector Selector) []string {
	reasons := make([]string, 0, 4)
	addReason := func(reason string) {
		if !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	nodeWarnings := make(map[string]int)
	needsText := selectorUsesText(selector)
	for _, node := range snapshot.Nodes {
		for _, warning := range node.Warnings {
			nodeWarnings[warning]++
			if !semanticWarningAffectsSelector(warning, selector) {
				continue
			}
			property, _, _ := strings.Cut(strings.TrimSpace(warning), ":")
			if property == accessibleIface+".ChildCount" {
				addReason("the provider did not report a node's child count")
			} else {
				addReason("a property required by the selector was not observed")
			}
		}
		if needsText && node.TextTruncated {
			addReason("selector text was truncated")
		}
	}
	if snapshot.ProviderErrors != len(snapshot.Warnings) {
		reasons = append(reasons, "provider error and warning totals do not agree")
	}
	for _, warning := range snapshot.Warnings {
		if nodeWarnings[warning] > 0 {
			nodeWarnings[warning]--
			continue
		}
		if semanticWarningAffectsSelector(warning, selector) || !knownNodeWarning(warning) {
			addReason("tree traversal or a property required by the selector was not observed")
		}
	}
	for _, remaining := range nodeWarnings {
		if remaining > 0 {
			reasons = append(reasons, "node warnings are missing from snapshot diagnostics")
			break
		}
	}
	return reasons
}

func semanticWarningAffectsSelector(warning string, selector Selector) bool {
	property, _, _ := strings.Cut(strings.TrimSpace(warning), ":")
	switch property {
	case accessibleIface + ".Name":
		return selectorUsesName(selector)
	case accessibleIface + ".GetRole":
		return selectorUsesRole(selector)
	case accessibleIface + ".GetState":
		return len(selector.States) > 0
	case accessibleIface + ".ChildCount":
		return true
	case accessibleIface + ".GetInterfaces":
		return selectorUsesText(selector)
	case accessibleIface + ".GetAttributes":
		return len(selector.Attributes) > 0
	case accessibleIface + ".GetRelationSet":
		return strings.TrimSpace(selector.Label) != ""
	case textIface:
		return selectorUsesText(selector)
	default:
		return !isOptionalWarning(warning)
	}
}

func knownNodeWarning(warning string) bool {
	property, _, ok := strings.Cut(strings.TrimSpace(warning), ":")
	if !ok {
		return false
	}
	switch property {
	case accessibleIface + ".Name",
		accessibleIface + ".ChildCount",
		accessibleIface + ".GetRole",
		accessibleIface + ".GetInterfaces",
		accessibleIface + ".GetState",
		accessibleIface + ".GetAttributes",
		accessibleIface + ".GetRelationSet",
		textIface:
		return true
	default:
		return isOptionalWarning(warning)
	}
}

func selectorUsesName(selector Selector) bool {
	if strings.TrimSpace(selector.Name) != "" || selector.NameExact != "" || strings.TrimSpace(selector.Label) != "" {
		return true
	}
	for _, ancestor := range selector.Ancestors {
		if strings.TrimSpace(ancestor.Name) != "" {
			return true
		}
	}
	return false
}

func selectorUsesRole(selector Selector) bool {
	if strings.TrimSpace(selector.Role) != "" || selector.RoleExact != "" {
		return true
	}
	for _, ancestor := range selector.Ancestors {
		if strings.TrimSpace(ancestor.Role) != "" {
			return true
		}
	}
	return false
}

func selectorUsesText(selector Selector) bool {
	return strings.TrimSpace(selector.Text) != "" || strings.TrimSpace(selector.Label) != ""
}

func isOptionalWarning(warning string) bool {
	property, _, ok := strings.Cut(strings.TrimSpace(warning), ":")
	if !ok {
		return false
	}
	for _, iface := range []string{valueIface, actionIface, selectionIface, tableIface, documentIface} {
		if strings.HasPrefix(property, iface+".") || property == iface {
			return true
		}
	}
	return false
}

// matchesSelectorNode receives normalized substring fields; exact fields retain
// their original Unicode EqualFold semantics.
func matchesSelectorNode(node *Node, selector Selector) bool {
	if want := selector.NameExact; want != "" && !strings.EqualFold(node.Name, want) {
		return false
	}
	if want := selector.RoleExact; want != "" && !strings.EqualFold(node.Role, want) {
		return false
	}
	if want := selector.Name; want != "" && !containsLowered(node.Name, want) {
		return false
	}
	if want := selector.Role; want != "" && !containsLowered(node.Role, want) {
		return false
	}
	if want := selector.Text; want != "" && !containsLowered(node.Text, want) {
		return false
	}
	return matchesStates(node.States, selector.States) && matchesAttributes(node.Attributes, selector.Attributes)
}

// matchesLabel receives the label normalized once for this filter invocation.
func matchesLabel(byID selectorNodeIndex, labelsFor map[NodeID][]NodeID, node *Node, want string) bool {
	if want == "" {
		return true
	}
	for _, id := range node.Relations["labelled-by"] {
		if id == node.ID {
			continue
		}
		if label := byID.lookup(id); label != nil && labelMatches(label, want) {
			return true
		}
	}
	for _, labelID := range labelsFor[node.ID] {
		if labelID == node.ID {
			continue
		}
		if label := byID.lookup(labelID); label != nil && labelMatches(label, want) {
			return true
		}
	}
	return false
}

func labelMatches(label *Node, want string) bool {
	return containsLowered(label.Name, want) || containsLowered(label.Text, want)
}

// containsLowered has the same byte-substring semantics as lowercasing text
// first. Short ASCII strings can be lowercased without allocating a string.
func containsLowered(text, want string) bool {
	var folded [128]byte
	if len(text) <= len(folded) {
		for i := 0; i < len(text); i++ {
			c := text[i]
			if c >= utf8.RuneSelf {
				return strings.Contains(strings.ToLower(text), want)
			}
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			folded[i] = c
		}
		return bytes.Contains(folded[:len(text)], []byte(want))
	}
	return strings.Contains(strings.ToLower(text), want)
}

func normalizedAncestors(requested []AncestorSelector) []AncestorSelector {
	if len(requested) == 0 {
		return nil
	}
	normalized := make([]AncestorSelector, len(requested))
	for i, ancestor := range requested {
		normalized[i] = AncestorSelector{
			Role: strings.ToLower(strings.TrimSpace(ancestor.Role)),
			Name: strings.ToLower(strings.TrimSpace(ancestor.Name)),
		}
	}
	return normalized
}

func matchesAncestors(byID map[NodeID]*Node, node Node, requested []AncestorSelector) bool {
	return matchesNormalizedAncestors(selectorNodeIndex{collisions: byID}, &node, normalizedAncestors(requested), make(map[NodeID]struct{}, min(len(byID), 16)))
}

func matchesNormalizedAncestors(byID selectorNodeIndex, node *Node, requested []AncestorSelector, visited map[NodeID]struct{}) bool {
	if len(requested) == 0 {
		return true
	}
	parent := node.Parent
	// One filter invocation owns this scratch set. Clear it for each candidate;
	// a shared ancestor may legitimately match several different target nodes.
	clear(visited)
	// A target is not its own ancestor, even when the provider reports a
	// self-parent or a longer cycle that eventually returns to this node.
	visited[node.ID] = struct{}{}
	maxSteps := len(byID.paths) + len(byID.collisions)
	for _, constraint := range requested {
		found := false
		for steps := 0; parent.valid() && steps < maxSteps; steps++ {
			if _, seen := visited[parent]; seen {
				return false
			}
			visited[parent] = struct{}{}
			ancestor := byID.lookup(parent)
			if ancestor == nil {
				return false
			}
			if matchesSelectorNode(ancestor, Selector{Role: constraint.Role, Name: constraint.Name}) {
				parent = ancestor.Parent
				found = true
				break
			}
			parent = ancestor.Parent
		}
		if !found {
			return false
		}
	}
	return true
}

func matchesStates(have, want []string) bool {
	for _, requested := range want {
		found := false
		for _, state := range have {
			if strings.EqualFold(strings.TrimSpace(requested), state) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func matchesAttributes(have, want map[string]string) bool {
	for key, expected := range want {
		actual, ok := "", false
		for haveKey, haveValue := range have {
			if strings.EqualFold(haveKey, key) {
				actual, ok = haveValue, true
				break
			}
		}
		if !ok || !strings.EqualFold(actual, expected) {
			return false
		}
	}
	return true
}

func (b *dbusBackend) Focused(ctx context.Context, opts SnapshotOptions) (Node, error) {
	if ctx == nil {
		return Node{}, errors.New("accessibility: nil context")
	}
	if err := ctx.Err(); err != nil {
		return Node{}, err
	}
	opts.AllowDesktopRoot = true
	snapshot, err := b.Snapshot(ctx, NodeID{}, opts)
	if err != nil {
		return Node{}, err
	}
	// A truncated or inconsistent traversal cannot establish the true focused
	// node. Returning ErrNotFound from partial evidence misrepresents a
	// potentially hidden focus target as definitively absent.
	if err := ValidateSemanticSnapshot(snapshot, Selector{States: []string{"focused"}}); err != nil {
		return Node{}, err
	}
	for _, node := range snapshot.Nodes {
		if node.Focused {
			return node, nil
		}
	}
	return Node{}, ErrNotFound
}

func (b *dbusBackend) AtPoint(ctx context.Context, x, y int) (Node, error) {
	return b.atPoint(ctx, b.desktop(), x, y, CoordTypeScreen)
}

// AtWindowPoint asks the selected provider to hit-test in top-level window coordinates.
func (b *dbusBackend) AtWindowPoint(ctx context.Context, root NodeID, x, y int) (Node, error) {
	return b.atPoint(ctx, root, x, y, CoordTypeWindow)
}

func (b *dbusBackend) atPoint(ctx context.Context, root NodeID, x, y int, space CoordType) (Node, error) {
	if ctx == nil {
		return Node{}, errors.New("accessibility: nil context")
	}
	if x < -2147483648 || x > 2147483647 || y < -2147483648 || y > 2147483647 {
		return Node{}, errors.New("accessibility: point coordinates out of range")
	}
	obj, err := b.object(root)
	if err != nil {
		return Node{}, err
	}
	var ref objectRef
	if err = obj.CallWithContext(ctx, componentIface+".GetAccessibleAtPoint", 0, int32(x), int32(y), uint32(space)).Store(&ref); err != nil {
		return Node{}, fmt.Errorf("accessibility: point query: %w", err)
	}
	if ref.null() {
		return Node{}, ErrNotFound
	}
	hit := b.refID(ref)
	if space == CoordTypeScreen {
		return b.readNode(ctx, hit, NodeID{}, defaultMaxText, false)
	}
	return b.readWindowPointHit(ctx, root, hit)
}

func (b *dbusBackend) readWindowPointHit(ctx context.Context, root, hit NodeID) (Node, error) {
	b.mu.RLock()
	revision := b.observationRevision
	b.mu.RUnlock()
	path, err := b.windowHitPath(ctx, root, hit)
	if err != nil {
		return Node{}, err
	}
	var parent NodeID
	if len(path) > 1 {
		parent = path[1]
	}
	node, err := b.readNodeFresh(ctx, hit, parent, defaultMaxText, false)
	if err != nil {
		return Node{}, err
	}
	// Some providers do not signal every reparent. Check the live chain
	// again before publishing the metadata read under the original scope.
	currentPath, err := b.windowHitPath(ctx, root, hit)
	if errors.Is(err, ErrNotFound) {
		return Node{}, ErrObservationChanged
	}
	if err != nil {
		return Node{}, err
	}
	if !slices.Equal(path, currentPath) {
		return Node{}, ErrObservationChanged
	}
	if err := b.validateScopedObservation(ctx, path, revision); err != nil {
		return Node{}, err
	}
	return node, nil
}

// A provider can return any reference. Establish membership in the selected
// window before reading the hit's content.
func (b *dbusBackend) windowHitPath(ctx context.Context, root, hit NodeID) ([]NodeID, error) {
	path := make([]NodeID, 0, 4)
	current := hit
	for depth := 0; depth <= defaultMaxDepth; depth++ {
		path = append(path, current)
		if current == root {
			return path, nil
		}
		if depth == defaultMaxDepth || current.BusName != root.BusName {
			break
		}
		var ref objectRef
		if err := b.property(ctx, current, accessibleIface, "Parent", &ref); err != nil {
			return nil, fmt.Errorf("accessibility: verify point result belongs to selected window: %w", err)
		}
		if ref.null() {
			break
		}
		current = b.refID(ref)
	}
	return nil, fmt.Errorf("%w: could not verify the point result within the selected window", ErrNotFound)
}
