package accessibility

import (
	"fmt"
	"testing"

	"github.com/godbus/dbus/v5"
)

var performanceCacheEventSink Event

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
