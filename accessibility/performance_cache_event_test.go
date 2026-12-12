package accessibility

import (
	"errors"
	"reflect"
	"testing"

	"github.com/godbus/dbus/v5"
)

func performanceCacheEventFixture(t *testing.T) *dbusBackend {
	t.Helper()
	const bus = "org.test.EventPerformance"
	ref := func(path string) cacheObjectRef {
		return cacheObjectRef{BusName: bus, ObjectPath: dbus.ObjectPath(path)}
	}
	root, left, right, child, grandchild := ref("/app"), ref("/left"), ref("/right"), ref("/child"), ref("/grandchild")
	items := []cacheItem{
		{Object: root, Application: root, Parent: cacheObjectRef{ObjectPath: nullObjectPath}, ChildCount: 2},
		{Object: left, Application: root, Parent: root, ChildCount: 1},
		{Object: right, Application: root, Parent: root},
		{Object: child, Application: root, Parent: left, ChildCount: 1},
		{Object: grandchild, Application: root, Parent: child},
	}
	backend := &dbusBackend{generation: 7}
	if err := backend.publishLoadedCache(bus, items, 7, 0); err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestPerformanceCacheAddMatchesOriginalTransitions(t *testing.T) {
	const bus = "org.test.EventPerformance"
	ref := func(path string) cacheObjectRef {
		return cacheObjectRef{BusName: bus, ObjectPath: dbus.ObjectPath(path)}
	}
	add := func(path, parent, name string, childCount int32) *dbus.Signal {
		item := cacheItem{Object: ref(path), Application: ref("/app"), Parent: ref(parent), Name: name, ChildCount: childCount}
		return &dbus.Signal{Name: cacheIface + ":AddAccessible", Sender: bus, Body: []any{item}}
	}
	got, want := performanceCacheEventFixture(t), performanceCacheEventFixture(t)
	oldChild := NodeID{BusName: bus, ObjectPath: "/child", Generation: 7, Incarnation: 1}
	oldGrandchild := NodeID{BusName: bus, ObjectPath: "/grandchild", Generation: 7, Incarnation: 1}
	steps := []struct {
		name        string
		signal      *dbus.Signal
		left, right int32
	}{
		{"reparent", add("/child", "/right", "moved", 1), 0, 1},
		{"update", add("/child", "/right", "renamed", 1), 0, 1},
		{"add", add("/new", "/left", "new", 0), 1, 1},
		{"remove-subtree", &dbus.Signal{Name: cacheIface + ":RemoveAccessible", Sender: bus, Body: []any{ref("/child")}}, 1, 0},
		{"reuse-object", add("/child", "/right", "replacement", 0), 1, 1},
		{"reuse-descendant", add("/grandchild", "/child", "replacement child", 0), 1, 1},
	}
	for i, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			event := Event{Kind: step.signal.Name, Node: oldChild}
			gotEvent, gotActive := got.prepareEventTransition(step.signal, event)
			wantEvent, wantActive := referencePerformanceCacheTransition(want, step.signal, event)
			if gotActive != wantActive || !reflect.DeepEqual(gotEvent, wantEvent) {
				t.Fatalf("event changed: got %+v/%v, want %+v/%v", gotEvent, gotActive, wantEvent, wantActive)
			}
			assertPerformanceCacheState(t, got, want)
			for path, count := range map[string]int32{"/left": step.left, "/right": step.right} {
				id := NodeID{BusName: bus, ObjectPath: path, Generation: 7, Incarnation: 1}
				if testCacheItem(got.cacheItems, id).ChildCount != count {
					t.Fatalf("%s children = %d, want %d", path, testCacheItem(got.cacheItems, id).ChildCount, count)
				}
			}
			if i >= 3 {
				for _, old := range []NodeID{oldChild, oldGrandchild} {
					if err := got.validateHandle(old); !errors.Is(err, ErrStaleNode) {
						t.Fatalf("removed identity became usable: %+v, %v", old, err)
					}
				}
			}
		})
	}
	// A generation change must discard old keys. Later delta events do not
	// promote an incomplete application cache, including after malformed data.
	got.Invalidate(NodeID{})
	want.Invalidate(NodeID{})
	for _, signal := range []*dbus.Signal{
		add("/partial", "/app", "partial", 0),
		{Name: cacheIface + ":AddAccessible", Sender: "org.foreign", Body: []any{cacheItem{Object: ref("/spoof"), Application: ref("/app"), Parent: ref("/app")}}},
		add("/after", "/app", "after malformed", 0),
	} {
		event := Event{Kind: signal.Name}
		got.prepareEventTransition(signal, event)
		referencePerformanceCacheTransition(want, signal, event)
		assertPerformanceCacheState(t, got, want)
		if got.cacheApps[bus] {
			t.Fatal("a delta claimed a complete application cache")
		}
	}
}

func TestCacheRevocationChecksConflictingAncestryOfSurvivors(t *testing.T) {
	const bus = "org.test.EventPerformance"
	backend := performanceCacheEventFixture(t)
	// Observe the conflicting edge through the same path as live discovery.
	child := cacheObjectRef{BusName: bus, ObjectPath: "/left"}
	parent := cacheObjectRef{BusName: bus, ObjectPath: "/right"}
	backend.recordParentLocked(child, parent)
	if !backend.cacheApps[bus] || backend.parents[bus]["/left"] != cacheParentIdentity(parent) || backend.cacheItems[bus].ancestryVerified {
		t.Fatal("changed parent must invalidate the ancestry proof before revocation")
	}

	if !backend.revokeObjectLocked(objectIdentity{busName: bus, objectPath: "/child"}) {
		t.Fatal("revocation unexpectedly required a generation reset")
	}
	if backend.cacheApps[bus] || countTestCacheItems(backend.cacheItems) != 0 {
		t.Fatal("revocation kept an authoritative cache with conflicting parent information")
	}
}

func assertPerformanceCacheState(t *testing.T, got, want *dbusBackend) {
	t.Helper()
	if got.generation != want.generation || got.cacheRevision != want.cacheRevision || got.observationRevision != want.observationRevision ||
		got.observationFloor != want.observationFloor || got.parentTrackingIncomplete != want.parentTrackingIncomplete ||
		got.parentCount != want.parentCount {
		t.Fatal("event counters or identity tracking changed")
	}
	for _, pair := range [][2]any{
		{got.cacheItems, want.cacheItems}, {got.cacheApps, want.cacheApps}, {got.parents, want.parents},
		{got.incarnations, want.incarnations}, {got.observationHistory, want.observationHistory},
		{got.cacheChildrenIndex, want.cacheChildrenIndex}, {got.cache, want.cache},
	} {
		if !reflect.DeepEqual(pair[0], pair[1]) {
			t.Fatalf("cache state differs: got %#v, want %#v", pair[0], pair[1])
		}
	}
	for id, item := range got.cacheItems.all() {
		if id != got.nodeIDLocked(objectRef(item.Object)) {
			t.Fatalf("noncanonical stored identity: %+v", id)
		}
	}
}

// The original transition remains the reference for event state and evidence.
func referencePerformanceCacheTransition(b *dbusBackend, sig *dbus.Signal, event Event) (Event, bool) {
	if b == nil {
		return event, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.disconnected {
		event.Node.Generation = b.generation
		return event, false
	}

	cacheSignal := sig != nil && cacheSignalName(sig.Name)
	items := b.cacheItems
	apps := b.cacheApps
	previousGeneration := b.generation
	b.cacheRevision++
	b.observationRevision++
	b.recordObservationLocked(sig, event, b.observationRevision)
	b.transitionObjectHandlesLocked(sig)
	if b.generation != previousGeneration {
		items, apps = nil, nil
	}
	b.cache, b.toolkits = nil, nil
	b.cacheChildrenIndex = nil
	if cacheSignal {
		if items != nil {
			rekeyed := make(providerCacheItems)
			for _, item := range items.all() {
				ref := objectRef{BusName: item.Object.BusName, ObjectPath: item.Object.ObjectPath}
				rekeyed.put(b.nodeIDLocked(ref), item)
			}
			items = rekeyed
		}
		b.cacheItems, b.cacheApps = items, apps
		b.applyCacheSignalLocked(sig)
	} else {
		b.cacheItems, b.cacheApps = nil, nil
	}
	event.Node = b.nodeIDLocked(objectRef{BusName: event.Node.BusName, ObjectPath: dbus.ObjectPath(event.Node.ObjectPath)})
	return event, true
}
