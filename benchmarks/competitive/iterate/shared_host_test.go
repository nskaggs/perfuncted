package main

import "testing"

func TestSharedHostWorkGuards(t *testing.T) {
	original := selection{
		{Suite: "command", Case: "window list", Metric: "verified"},
		{Suite: "sway", Case: "move pointer", Metric: "cpu"},
	}
	got := withWorkGuards(original)
	if len(got) != 5 || len(original) != 2 {
		t.Fatalf("unexpected workloads: %+v", got)
	}
	for _, w := range original {
		for _, m := range []string{"cpu", "command"} {
			c := w
			c.Metric = m
			if !got.includes(c) {
				t.Fatalf("missing companion: %v", c)
			}
		}
	}
	if len(withWorkGuards(got)) != len(got) {
		t.Fatal("work guard expansion is not idempotent")
	}
}

func TestSharedHostPairGate(t *testing.T) {
	makeRow := func() *comparison {
		return &comparison{
			Trials: 3, Pairs: 3, Tools: map[string]*observations{
				"candidate": {HostBefore: map[int]float64{1: 2, 2: 30, 3: 1}},
				"reference": {HostBefore: map[int]float64{1: 1, 2: 1}},
			},
		}
	}
	row := makeRow()
	row.checkHostPairs(10)
	if row.Pairs != 3 || row.HostPressureMismatches != 1 || row.HostPressureUnknown != 1 || row.Issue == "" || row.Failed {
		t.Fatalf("unexpected pressure decision: %+v", row)
	}
	row = makeRow()
	row.Issue = "incorrect verified output"
	row.Failed = true
	row.checkHostPairs(10)
	if row.Issue != "incorrect verified output" || !row.Failed {
		t.Fatal("pressure gate hid correctness failure")
	}
	row = makeRow()
	row.checkHostPairs(-1)
	if row.Issue != "" {
		t.Fatal("disabled gate rejected evidence")
	}
	row = makeRow()
	row.Tools["candidate"].HostBefore[2] = 3
	row.Tools["reference"].HostBefore[3] = 1
	row.checkHostPairs(10)
	if row.Issue != "" {
		t.Fatalf("comparable pair rejected: %s", row.Issue)
	}
}

func TestParseHostPressure(t *testing.T) {
	p, ok := parseHostPressure("some avg10=2.25 avg60=1.0 total=128\nfull avg10=0.0 total=0")
	if !ok || p.Avg10 != 2.25 || p.TotalUS != 128 {
		t.Fatalf("parse: %+v %t", p, ok)
	}
	for _, v := range []string{"", "some avg10=NaN total=2", "some avg10=101 total=2", "some avg10=1", "full avg10=0 total=0"} {
		if _, ok := parseHostPressure(v); ok {
			t.Fatalf("accepted %q", v)
		}
	}
}
