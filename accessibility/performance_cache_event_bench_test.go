package accessibility

import (
	"fmt"
	"testing"

	"github.com/godbus/dbus/v5"
)

var performanceCacheEventSink Event

func BenchmarkObservationHistoryAtCapacity(b *testing.B) {
	backend := &dbusBackend{generation: 1}
	signal := &dbus.Signal{Name: "org.a11y.atspi.Event.Object:PropertyChange", Sender: ":1.5", Path: "/node"}
	event := Event{Kind: signal.Name, Node: NodeID{BusName: signal.Sender, ObjectPath: string(signal.Path), Generation: 1}}
	var revision uint64
	for range observationHistoryLimit {
		revision++
		backend.recordObservationLocked(signal, event, revision)
	}
	b.ReportAllocs()
	for b.Loop() {
		revision++
		backend.recordObservationLocked(signal, event, revision)
	}
	if backend.observationFloor != revision-observationHistoryLimit {
		b.Fatalf("observation floor %d after revision %d", backend.observationFloor, revision)
	}
}

func BenchmarkObservationValidationAtCapacity(b *testing.B) {
	backend := &dbusBackend{generation: 1}
	signal := &dbus.Signal{Name: "org.a11y.atspi.Event.Object:PropertyChange", Sender: ":1.5", Path: "/other"}
	event := Event{Kind: signal.Name, Node: NodeID{BusName: signal.Sender, ObjectPath: string(signal.Path), Generation: 1}}
	for range observationHistoryLimit + 5 {
		backend.observationRevision++
		backend.recordObservationLocked(signal, event, backend.observationRevision)
	}
	root := NodeID{BusName: ":1.8", ObjectPath: "/app", Generation: 1}
	snapshot := Snapshot{Root: Node{ID: root, Role: "application"}}
	for _, tc := range []struct {
		name     string
		expected uint64
	}{
		{"most recent change", backend.observationRevision - 1},
		{"entire retained history", backend.observationFloor},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := backend.observationChangesError(tc.expected, root, snapshot, true); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkPerformanceCacheAddExisting(b *testing.B) {
	for _, size := range []int{256, 8192} {
		b.Run(fmt.Sprintf("%d", size), func(b *testing.B) {
			const bus = "org.test.CachePerformance"
			root := cacheObjectRef{BusName: bus, ObjectPath: "/app"}
			items := []cacheItem{{Object: root, Application: root, Parent: cacheObjectRef{ObjectPath: nullObjectPath}, ChildCount: int32(size)}}
			for i := range size {
				items = append(items, cacheItem{
					Object:      cacheObjectRef{BusName: bus, ObjectPath: dbus.ObjectPath(fmt.Sprintf("/app/item_%d", i))},
					Application: root, Parent: root, Index: int32(i), Name: "item",
				})
			}
			backend := &dbusBackend{generation: 1}
			backend.replaceCompleteCacheLocked(bus, items)
			signal := &dbus.Signal{Name: cacheIface + ":AddAccessible", Sender: bus, Body: []any{items[1]}}
			event := Event{Kind: signal.Name, Node: items[1].nodeIDAt(1)}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				performanceCacheEventSink = backend.prepareEvent(signal, event)
			}
			b.ReportMetric(float64(len(items)), "cached_objects/op")
		})
	}
}

func BenchmarkCacheLeafRemoval(b *testing.B) {
	for _, size := range []int{256, 8192} {
		b.Run(fmt.Sprintf("%d", size), func(b *testing.B) {
			const bus = ":1.5"
			root := cacheObjectRef{BusName: bus, ObjectPath: "/app"}
			items := make([]cacheItem, size+1)
			items[0] = cacheItem{Object: root, Application: root, Parent: cacheObjectRef{ObjectPath: nullObjectPath}, ChildCount: int32(size)}
			for i := 1; i <= size; i++ {
				items[i] = cacheItem{
					Object:      cacheObjectRef{BusName: bus, ObjectPath: dbus.ObjectPath(fmt.Sprintf("/item_%d", i))},
					Application: root,
					Parent:      root,
					Index:       int32(i - 1),
				}
			}
			backend := &dbusBackend{generation: 1}
			backend.replaceCompleteCacheLocked(bus, items)
			leaf := items[1]
			signal := &dbus.Signal{Name: cacheIface + ".RemoveAccessible", Sender: bus, Path: cachePath, Body: []any{leaf.Object}}
			event := signalEvent(signal)
			b.ReportAllocs()
			for b.Loop() {
				backend.prepareEventTransition(signal, event)
				backend.applyCacheAddLocked(leaf)
			}
			if countTestCacheItems(backend.cacheItems) != len(items) || testCacheItem(backend.cacheItems, items[0].nodeIDAt(1)).ChildCount != int32(size) {
				b.Fatal("add/remove cycle changed the size of the complete tree")
			}
		})
	}
}

func BenchmarkRevokedSubtree(b *testing.B) {
	for _, tc := range []struct {
		name    string
		apps    int
		perApp  int
		chained bool
	}{
		{"many applications", 128, 64, false},
		{"wide application", 1, 8192, false},
		{"deep application", 1, 8192, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			backend := &dbusBackend{generation: 1}
			for app := range tc.apps {
				bus := fmt.Sprintf(":1.%d", app+1)
				root := cacheObjectRef{BusName: bus, ObjectPath: "/app"}
				parent := root
				for i := range tc.perApp {
					child := cacheObjectRef{BusName: bus, ObjectPath: dbus.ObjectPath(fmt.Sprintf("/item_%d", i))}
					backend.recordParentLocked(child, parent)
					if tc.chained {
						parent = child
					}
				}
			}
			root := objectIdentity{busName: ":1.1", objectPath: "/app"}
			b.ReportAllocs()
			for b.Loop() {
				if got := len(backend.removedObjectTreeLocked(root)); got != tc.perApp+1 {
					b.Fatalf("removed %d objects, want %d", got, tc.perApp+1)
				}
			}
		})
	}
}
