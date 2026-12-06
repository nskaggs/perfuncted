package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

type scoreMeasurement struct {
	Tool, Digest, Evidence, Stage string
	CheckoutHead                  string
	Trials                        int
	Median, P95                   float64
	P99                           float64         `json:",omitempty"`
	PeakRSS                       *peakRSSSummary `json:",omitempty"`
}

type scoreRow struct {
	Workload    string
	Fixture     string
	Baseline    *scoreMeasurement
	Champion    *scoreMeasurement
	LastOther   *scoreMeasurement
	FastestPeer *scoreMeasurement
	Gap         *float64
	LastMatch   *scoreMatch
}

// A matched comparison ties both timings to the same fixture run. Keep it
// visible across promotions until the new champion is measured there.
type scoreMatch struct {
	Perfuncted *scoreMeasurement
	Peer       *scoreMeasurement
	Gap        float64
}

func runScorecard() error {
	baseline := flag.String("baseline-sha", "", "original binary SHA-256")
	champion := flag.String("champion-sha", "", "current champion binary SHA-256")
	out := flag.String("out", "", "scorecard JSON path")
	var history commandPaths
	flag.Var(&history, "history", "repeat a directory containing run directories")
	flag.Parse()
	if *baseline == "" || *champion == "" || *out == "" || len(history) == 0 || flag.NArg() != 0 {
		return fmt.Errorf("scorecard requires baseline and champion digests, an output path, and a history directory")
	}

	records, err := collectScorecardRecords(history)
	if err != nil {
		return err
	}
	entries, err := scorecardEntries(records, *baseline, *champion)
	if err != nil {
		return err
	}
	return writeScorecard(*out, *baseline, *champion, sortedScorecardRows(entries))
}

type scorecardRecord struct {
	path string
	time int64
}

func collectScorecardRecords(history []string) ([]scorecardRecord, error) {
	var records []scorecardRecord
	seen := make(map[string]bool)
	for _, root := range history {
		children, err := os.ReadDir(root)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			if !child.IsDir() {
				continue
			}
			path := filepath.Join(root, child.Name(), "decision.json")
			if stat, err := os.Stat(path); err == nil && !seen[path] {
				records = append(records, scorecardRecord{path, stat.ModTime().UnixNano()})
				seen[path] = true
			} else if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].time == records[j].time {
			return records[i].path < records[j].path
		}
		return records[i].time < records[j].time
	})

	return records, nil
}

func scorecardEntries(records []scorecardRecord, baseline, champion string) (map[[2]string]*scoreRow, error) {
	entries := make(map[[2]string]*scoreRow)
	for _, record := range records {
		data, err := os.ReadFile(record.path)
		if err != nil {
			return nil, err
		}
		var result report
		if err := json.Unmarshal(data, &result); err != nil {
			return nil, fmt.Errorf("%s: %w", record.path, err)
		}
		rows := result.Confirm
		if len(rows) == 0 {
			rows = result.Screen
		}
		for _, measured := range rows {
			key := [2]string{measured.Workload.String(), scoreFixture(result, measured)}
			row := entries[key]
			if row == nil {
				row = &scoreRow{Workload: key[0], Fixture: key[1]}
				entries[key] = row
			}
			addScore(row, measured, result, baseline, champion)
		}
	}
	return entries, nil
}

func sortedScorecardRows(entries map[[2]string]*scoreRow) []scoreRow {
	rows := make([]scoreRow, 0, len(entries))
	for _, row := range entries {
		rows = append(rows, *row)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		gapA, gapB := priorityGap(a), priorityGap(b)
		if gapA != gapB {
			return gapA > gapB
		}
		if a.Workload == b.Workload {
			return a.Fixture < b.Fixture
		}
		return a.Workload < b.Workload
	})
	return rows
}

func writeScorecard(out, baseline, champion string, rows []scoreRow) error {
	scorecard := struct {
		BaselineSHA string
		ChampionSHA string
		Workloads   []scoreRow
	}{baseline, champion, rows}
	data, err := json.MarshalIndent(scorecard, "", "  ")
	if err != nil {
		return err
	}
	pending, err := os.CreateTemp(filepath.Dir(out), ".scorecard-*")
	if err != nil {
		return err
	}
	defer os.Remove(pending.Name())
	if _, err := pending.Write(append(data, '\n')); err != nil {
		pending.Close()
		return err
	}
	if err := pending.Close(); err != nil {
		return err
	}
	return os.Rename(pending.Name(), out)
}

func priorityGap(row scoreRow) float64 {
	if row.Gap != nil {
		return *row.Gap
	}
	if row.LastMatch != nil {
		return row.LastMatch.Gap
	}
	return 0
}

type commandPaths []string

func (p *commandPaths) String() string { return strings.Join(*p, ", ") }
func (p *commandPaths) Set(path string) error {
	absolute, err := filepath.Abs(path)
	if err == nil {
		*p = append(*p, absolute)
	}
	return err
}

func scoreFixture(r report, c comparison) string {
	var settings []string
	prefix := map[string]string{"kwin": "PF_KWIN_BENCH_", "sway": "PF_SWAY_BENCH_", "batch": "PF_BENCH_CANDIDATE_GOMAXPROCS"}[c.Workload.Suite]
	if prefix != "" {
		for k, v := range r.Fixture {
			if k == swayKeyboardObserverSetting && focusedFixtureGroup(c.Workload) != "sway-keyboard" {
				continue
			}
			if k == "PF_KWIN_BENCH_INVENTORY_SCRIPT" &&
				c.Workload.Case != "window-list" && c.Workload.Case != "active-window" {
				continue
			}
			if v != "" && strings.HasPrefix(k, prefix) {
				settings = append(settings, k+"="+v)
			}
		}
	}
	if c.Workload.Suite == "kwin" {
		for k, v := range r.KWinSettings {
			s := k + "=" + v
			if v != "" && !slices.Contains(settings, s) {
				settings = append(settings, s)
			}
		}
	}
	settings = appendFixtureCommandSettings(settings, c.Command)
	slices.Sort(settings)
	return strings.Join(settings, " ")
}

func appendFixtureCommandSettings(settings, command []string) []string {
	for _, arg := range command {
		name, _, _ := strings.Cut(arg, "=")
		if slices.Contains([]string{"--batch-input-only", "--a11y-background", "--a11y-controls",
			"--exact-a11y-result", "--lifecycle-background", "--ocr-layout", "--executable-cache", "--legacy-x11-title", "--x11-capture-size", "--matched-session-owner"}, name) {
			settings = append(settings, arg)
		}
	}
	return settings
}

func scoreEligible(c *comparison, r report, baseline, champion string) bool {
	// A timing row must clear the fixture's correctness and completeness gates.
	if c.Trials < 3 {
		return false
	}
	if c.SingleBuild {
		return validSingleBuildScore(c, r)
	} else if c.RunnerError != "" || c.Issue != "" || c.Pairs != c.Trials {
		if r.Verdict != "measured" || (c.Issue != unverifiedReference && c.Issue != unverifiedPeer) ||
			r.Binaries["reference"] != baseline || r.Binaries["candidate"] != champion {
			return false
		}
		return recoverVerifiedArms(c, r)
	}
	return true
}

func validSingleBuildScore(c *comparison, r report) bool {
	return r.Verdict == "measured" && c.RunnerError == "" && c.Issue == "" &&
		r.Binaries["candidate"] == r.Binaries["reference"] && c.Pairs == 0 && c.Tools["reference"] == nil
}

func recoverVerifiedArms(c *comparison, r report) bool {
	// Recover verified arms from the original attempts, including
	// warmups, when another executable's operation failed.
	path := filepath.Join(c.Evidence, c.Workload.Suite, "attempts.jsonl")
	switch c.Workload.Suite {
	case "command":
		path = filepath.Join(c.Evidence, "trials.jsonl")
	case "kwin":
		path = filepath.Join(c.Evidence, c.Workload.Case+"-attempts.jsonl")
	}
	attempts, err := loadAttempts(path)
	if err != nil || c.recordObservations(attempts) != nil {
		return false
	}
	for tool, series := range c.Tools {
		if !series.complete(c.Trials) {
			if len(series.Seen) != c.Trials+1 || series.SetupErrors > 0 {
				return false
			}
			delete(c.Tools, tool)
		}
	}
	c.rankPeers()
	if r.MaxCPUPressureDelta != nil {
		c.checkPeerHostPairs(*r.MaxCPUPressureDelta)
	}
	return true
}

func scoreArm(c comparison, r report, tool string) *scoreMeasurement {
	m := c.Tools[tool]
	if m == nil || m.Samples != c.Trials || m.Errors != 0 || m.Missing != 0 || m.Median <= 0 {
		return nil
	}
	return &scoreMeasurement{
		Tool: tool, Digest: r.Binaries[tool], Evidence: c.Evidence, Stage: c.Stage,
		CheckoutHead: r.Revision, Trials: c.Trials, Median: m.Median, P95: m.P95,
		P99: m.P99, PeakRSS: m.PeakRSS,
	}
}

func selectScoreArms(dst *scoreRow, c comparison, r report, baseline, champion string) (peer, current, matched *scoreMeasurement) {

	if c.Workload.comparablePeerTiming() {
		peer = scoreArm(c, r, c.FastestPeer)
	}

	for _, tool := range []string{"candidate", "reference"} {
		m := scoreArm(c, r, tool)
		if m == nil || m.Digest == "" {
			continue
		}
		if m.Digest == baseline && preferred(dst.Baseline, m) {
			dst.Baseline = m
		}
		acceptedOther := acceptedScoreArm(m, baseline, tool, r.Verdict, c.Stage)
		if matched == nil && peer != nil && (m.Digest == champion || acceptedOther) {
			matched = m
		}
		if m.Digest == champion {
			if current == nil {
				current = m
			}
		} else if acceptedOther && preferred(dst.LastOther, m) {
			dst.LastOther = m
		}
	}
	return
}

func acceptedScoreArm(m *scoreMeasurement, baseline, tool, verdict, stage string) bool {
	return m.Digest != baseline && (tool == "reference" || verdict == "accept" && stage == "confirm")
}

func updateMatchedScore(dst *scoreRow, peer, current, matched *scoreMeasurement) {
	if matched != nil {
		last := dst.LastMatch
		if last == nil || last.Perfuncted.Digest != matched.Digest ||
			preferred(last.Perfuncted, matched) {
			dst.LastMatch = &scoreMatch{Perfuncted: matched, Peer: peer, Gap: matched.Median / peer.Median}
		}
	}
	if current == nil {
		// Independent champion and peer measurements can arrive in either
		// order. Keep both, but only report a gap for a matched comparison.
		if dst.Gap == nil && peer != nil && preferred(dst.FastestPeer, peer) {
			dst.FastestPeer = peer
		}
		return
	}
	// Keep the Perfuncted and peer columns tied to one run when a matched
	// comparison exists. A later champion-only measurement cannot refresh
	// the gap, and a first match can fill it regardless of sample count.
	hasMatch := dst.Gap != nil
	if peer == nil && hasMatch {
		return
	}
	if (peer != nil && !hasMatch) || preferred(dst.Champion, current) {
		dst.Champion = current
		dst.Gap = nil
		if peer != nil {
			dst.FastestPeer = peer
			gap := current.Median / peer.Median
			dst.Gap = &gap
		}
	}
}

func addScore(dst *scoreRow, c comparison, r report, baseline, champion string) {
	if !scoreEligible(&c, r, baseline, champion) {
		return
	}
	peer, current, matched := selectScoreArms(dst, c, r, baseline, champion)
	updateMatchedScore(dst, peer, current, matched)
}

func preferred(old, next *scoreMeasurement) bool {
	return old == nil || old.Stage != "confirm" || next.Stage == "confirm" && next.Trials >= old.Trials
}
