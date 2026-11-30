package accessibility

import (
	"fmt"
	"testing"
)

var performanceSnapshotSink Snapshot
var performanceMatchesSink []Node

func BenchmarkPerformanceSelector(b *testing.B) {
	for _, size := range []int{512, 2000} {
		for _, mode := range []string{"simple", "label", "ancestors"} {
			b.Run(fmt.Sprintf("%s/%d", mode, size), func(b *testing.B) {
				snapshot := buildBenchmarkSnapshot()
				snapshot.Nodes = snapshot.Nodes[:size]
				selector := Selector{Role: " TEXT ", Name: " LABEL ", States: []string{"visible"}}
				switch mode {
				case "label":
					selector.Label = " LABEL "
					for i := 1; i+1 < len(snapshot.Nodes); i += 2 {
						snapshot.Nodes[i].Relations = map[string][]NodeID{
							"label-for": {snapshot.Nodes[i+1].ID},
						}
					}
				case "ancestors":
					selector.Ancestors = []AncestorSelector{{Role: " APPLICATION ", Name: " TEST "}}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					performanceMatchesSink = FilterSnapshotSelector(snapshot, selector)
				}
				b.ReportMetric(float64(len(snapshot.Nodes)), "nodes/op")
			})
		}
	}
}

func BenchmarkPerformanceSnapshotCacheClone(b *testing.B) {
	snapshot := buildBenchmarkSnapshot()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		performanceSnapshotSink = cloneSnapshot(snapshot)
	}
	b.ReportMetric(float64(len(snapshot.Nodes)), "nodes/op")
}
