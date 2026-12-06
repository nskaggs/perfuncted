package main

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Host pressure is system-wide context, not a measurement of work done by
// a particular process. A missing Linux PSI counter is not treated as zero.
type hostPressure struct {
	Avg10   float64 `json:"avg10_pct"`
	TotalUS uint64  `json:"total_us"`
}

func readHostPressure() map[string]hostPressure {
	out := make(map[string]hostPressure)
	for _, name := range []string{"cpu", "memory", "io"} {
		b, err := os.ReadFile("/proc/pressure/" + name)
		if err != nil {
			continue
		}
		if v, ok := parseHostPressure(string(b)); ok {
			out[name] = v
		}
	}
	return out
}

func parseHostPressure(data string) (hostPressure, bool) {
	for _, line := range strings.Split(data, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "some" {
			continue
		}
		var p hostPressure
		avg, total := false, false
		for _, s := range f[1:] {
			k, v, ok := strings.Cut(s, "=")
			if !ok {
				continue
			}
			switch k {
			case "avg10":
				n, e := strconv.ParseFloat(v, 64)
				if e != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > 100 {
					return p, false
				}
				p.Avg10 = n
				avg = true
			case "total":
				n, e := strconv.ParseUint(v, 10, 64)
				if e != nil {
					return p, false
				}
				p.TotalUS = n
				total = true
			}
		}
		return p, avg && total
	}
	return hostPressure{}, false
}

type hostContext struct {
	Before map[string]hostPressure `json:"before"`
	After  map[string]hostPressure `json:"after"`
}

// Include child CPU work and command latency in every shared-host comparison.
// Existing explicit gain targets are preserved; otherwise both may qualify.
// Unsupported or missing CPU measurements fail closed through normal evidence
// validation, rather than silently passing a latency-only result.
func withWorkGuards(cases selection) selection {
	return withMetricCompanions(cases, "cpu", "command")
}

func withMetricCompanions(cases selection, metrics ...string) selection {
	out := append(selection(nil), cases...)
	for _, w := range cases {
		for _, m := range metrics {
			companion := w
			companion.Metric = m
			if !slices.Contains(out, companion) {
				out = append(out, companion)
			}
		}
	}
	return out
}

// Report pressure imbalances across matched candidate/reference attempts.
// Do not discard or selectively repeat samples. A missing record is unknown.
func (row *comparison) checkHostPairs(limit float64) {
	if row.SingleBuild || row.Issue != "" || row.Failed || limit < 0 {
		return
	}
	a, b := row.Tools["candidate"], row.Tools["reference"]
	if a == nil || b == nil {
		return
	}
	counts := pressurePairCounts(a, b, row.Trials, limit)
	row.HostPressureUnknown = counts.Unknown
	row.HostPressureMismatches = counts.Mismatches
	if counts.Unknown > 0 || counts.Mismatches > 0 {
		row.Issue = fmt.Sprintf("host CPU pressure not comparable (%d mismatched, %d missing; all pairs retained)", counts.Mismatches, counts.Unknown)
	}
}

type pressureCounts struct {
	Mismatches int `json:"mismatches"`
	Unknown    int `json:"unknown"`
}

func pressurePairCounts(a, b *observations, trials int, limit float64) (counts pressureCounts) {
	for i := 1; i <= trials; i++ {
		x, xok := a.HostBefore[i]
		y, yok := b.HostBefore[i]
		if !xok || !yok {
			counts.Unknown++
		} else if math.Abs(x-y) > limit {
			counts.Mismatches++
		}
	}
	return counts
}

type peerPressureCounts struct {
	Candidate pressureCounts  `json:"candidate"`
	Reference *pressureCounts `json:"reference,omitempty"`
}

// Peer timing must be comparable to each verified Perfuncted arm. This gate
// does not alter the candidate/reference decision.
func (row *comparison) checkPeerHostPairs(limit float64) {
	candidate := row.Tools["candidate"]
	if limit < 0 || !row.Workload.comparablePeerTiming() || !candidate.complete(row.Trials) {
		return
	}
	reference := row.Tools["reference"]
	for tool, peer := range row.Tools {
		if tool == "candidate" || tool == "reference" || !peer.complete(row.Trials) {
			continue
		}
		counts := peerPressureCounts{Candidate: pressurePairCounts(candidate, peer, row.Trials, limit)}
		if reference.complete(row.Trials) {
			other := pressurePairCounts(reference, peer, row.Trials, limit)
			counts.Reference = &other
		}
		if counts.Candidate == (pressureCounts{}) &&
			(counts.Reference == nil || *counts.Reference == (pressureCounts{})) {
			continue
		}
		if row.HostPeerPressure == nil {
			row.HostPeerPressure = make(map[string]peerPressureCounts)
		}
		row.HostPeerPressure[tool] = counts
	}
	if len(row.HostPeerPressure) != 0 {
		row.rankPeers()
	}
}
