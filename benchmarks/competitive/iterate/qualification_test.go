package main

import "testing"

func TestQualificationRequiresEveryMetricForCandidateOnlyWorkload(t *testing.T) {
	const trials = 31
	result := qualificationResult{unsupported: "unsupported by original CLI (absent from help inventory)"}
	for _, metric := range []string{"verified", "command", "cpu"} {
		result.rows = append(result.rows, comparison{
			Workload: workload{Metric: metric}, Trials: trials,
			Tools: map[string]*observations{"candidate": {Samples: trials}},
		})
	}
	if got := qualificationStatus(&result); got != result.unsupported {
		t.Fatalf("complete candidate-only workload: %s", got)
	}
	result.rows[2].Tools["candidate"].Samples--
	result.rows[2].Tools["candidate"].Missing++
	if got := qualificationStatus(&result); got != "candidate measurement incomplete" {
		t.Fatalf("missing candidate CPU measurement: %s", got)
	}
}

func TestQualificationPeerRankingRequiresVerifiedPressureComparableArms(t *testing.T) {
	const trials = 31
	row := comparison{
		Workload: workload{Suite: "command", Case: "output list", Metric: "verified"},
		Trials:   trials,
		Issue:    unverifiedReference,
		Tools: map[string]*observations{
			"candidate": {Samples: trials, Median: 10},
			"pressure":  {Samples: trials, Median: 1},
			"missing":   {Samples: trials - 1, Missing: 1, Median: 2},
			"eligible":  {Samples: trials, Median: 3},
		},
		HostPeerPressure: map[string]peerPressureCounts{
			"pressure": {Candidate: pressureCounts{Mismatches: 1}},
		},
	}
	if got := qualificationFastestPeer(row); got != "eligible" {
		t.Fatalf("fastest eligible peer = %q", got)
	}
	row.Tools["candidate"].Errors++
	if got := qualificationFastestPeer(row); got != "" {
		t.Fatalf("failed candidate has a peer ranking: %q", got)
	}
}
