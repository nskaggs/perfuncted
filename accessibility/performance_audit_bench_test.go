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
				expected := make([]NodeID, 0)
				for i := 1; i < len(snapshot.Nodes); i++ {
					if (i-1)%17 != 0 && (mode != "label" || i%2 == 0) {
						expected = append(expected, snapshot.Nodes[i].ID)
					}
				}
				matches := FilterSnapshotSelector(snapshot, selector)
				if len(matches) != len(expected) {
					b.Fatalf("got %d matches, want %d", len(matches), len(expected))
				}
				for i, want := range expected {
					if matches[i].ID != want {
						b.Fatalf("match %d = %v, want %v", i, matches[i].ID, want)
					}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					performanceMatchesSink = FilterSnapshotSelector(snapshot, selector)
					if len(performanceMatchesSink) != len(expected) {
						b.Fatal("selector returned a different number of matches")
					}
				}
				b.ReportMetric(float64(len(snapshot.Nodes)), "nodes/op")
				b.ReportMetric(float64(len(expected)), "matches/op")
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
