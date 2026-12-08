package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type qualificationCase struct {
	profile, selector string
}

type qualificationResult struct {
	rows        []comparison
	unsupported string
	receipt     string
	regression  bool
}

type qualificationReport struct {
	cases     []qualificationCase
	results   map[qualificationCase]*qualificationResult
	binaries  []string
	revisions []string
	trials    int
}

func reportQualification() error {
	check := flag.Bool("check", false, "require complete qualification without material regressions")
	portable := flag.Bool("portable", false, "omit local receipt paths and unpublished runner revisions")
	candidate := flag.String("candidate-sha", "", "expected frozen candidate SHA-256")
	reference := flag.String("reference-sha", "", "expected original baseline SHA-256")
	catalog := flag.String("catalog", "", "expected current catalog TSV")
	flag.Parse()
	if flag.NArg() == 0 {
		return errors.New("usage: go run ./benchmarks/competitive/iterate qualification QUALIFICATION_ROOT [PROFILE_RUN_ROOT ...]")
	}
	q := qualificationReport{results: make(map[qualificationCase]*qualificationResult)}
	for _, root := range flag.Args() {
		if err := q.read(root); err != nil {
			return err
		}
	}
	if (*candidate != "" && *candidate != q.binaries[0]) || (*reference != "" && *reference != q.binaries[1]) {
		return errors.New("qualification binary identity differs from the expected checkpoint pair")
	}
	if *catalog != "" {
		current, err := os.Open(*catalog)
		if err != nil {
			return err
		}
		cases, err := readQualificationCatalog(current)
		_ = current.Close()
		if err != nil {
			return err
		}
		q.cases = cases
	}
	if err := q.write(os.Stdout, *portable); err != nil {
		return err
	}
	if *check {
		return q.checkComplete()
	}
	return nil
}

func (q qualificationReport) checkComplete() error {
	for _, spec := range q.cases {
		state := qualificationStatus(q.results[spec])
		if state != "verified completion faster (pointwise)" && state != "no established material regression" &&
			!strings.HasPrefix(state, "unsupported by original CLI") &&
			state != unsupportedX11Coordinates && state != "original operation failed independent verification" {
			return fmt.Errorf("qualification incomplete: %s %s (%s)", spec.profile, spec.selector, state)
		}
	}
	return nil
}

func readQualificationCatalog(file io.Reader) (catalog []qualificationCase, err error) {
	scan := bufio.NewScanner(file)
	for scan.Scan() {
		profile, selector, ok := strings.Cut(scan.Text(), "\t")
		spec := qualificationCase{profile, selector}
		var selected selection
		if !ok || filepath.Base(profile) != profile || profile == "." || profile == ".." ||
			strings.Contains(selector, "@") || selected.Set(selector) != nil || slices.Contains(catalog, spec) {
			return nil, fmt.Errorf("invalid or duplicate qualification entry %q", scan.Text())
		}
		catalog = append(catalog, spec)
	}
	if len(catalog) == 0 {
		return nil, errors.New("empty qualification catalog")
	}
	return catalog, scan.Err()
}

func loadQualificationCatalog(root string) ([]qualificationCase, error) {
	file, err := os.Open(filepath.Join(root, "catalog.tsv"))
	if err != nil {
		return nil, err
	}
	catalog, err := readQualificationCatalog(file)
	_ = file.Close()
	if err != nil {
		return nil, err
	}
	return catalog, nil
}

func loadQualificationBinaries(root string) ([]string, error) {
	manifest, err := os.ReadFile(filepath.Join(root, "binaries.sha256"))
	if err != nil {
		return nil, err
	}
	var binaries []string
	for _, line := range strings.Split(strings.TrimSpace(string(manifest)), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && len(fields[0]) == 64 {
			binaries = append(binaries, fields[0])
		}
	}
	if len(binaries) != 3 {
		return nil, fmt.Errorf("invalid binary manifest in %s", root)
	}
	return binaries, nil
}

func loadQualificationRunMetadata(root string) (int, string, error) {
	var trials int
	count, err := os.ReadFile(filepath.Join(root, "trials"))
	if err != nil {
		return 0, "", err
	}
	if _, scanErr := fmt.Sscan(string(count), &trials); scanErr != nil || trials < 31 || trials > 200 {
		return 0, "", fmt.Errorf("invalid qualification trial count in %s", root)
	}
	revision, err := os.ReadFile(filepath.Join(root, "revision"))
	if err != nil {
		return 0, "", err
	}
	head := strings.TrimSpace(string(revision))
	return trials, head, nil
}

func (q *qualificationReport) mergeCatalog(root string, catalog []qualificationCase, binaries []string, trials int, head string) error {
	switch {
	case q.cases == nil:
		q.cases, q.binaries, q.trials = catalog, binaries, trials
	case !slices.Equal(q.binaries, binaries):
		return fmt.Errorf("binary identity differs in %s", root)
	default:
		for _, spec := range catalog {
			if !slices.Contains(q.cases, spec) {
				q.cases = append(q.cases, spec)
			}
		}
	}
	q.trials = min(q.trials, trials)
	q.revisions = append(q.revisions, head)
	return nil
}

func matchesQualificationRun(run report, head string, binaries []string) bool {
	return run.Revision == head && run.SharedHost && run.MaxCPUPressureDelta != nil &&
		*run.MaxCPUPressureDelta == 10 && run.Regress == 5 && run.Gain == 0 &&
		run.Binaries["candidate"] == binaries[0] && run.Binaries["reference"] == binaries[1]
}

func loadQualificationRuns(root string, catalog []qualificationCase, head string, binaries []string) (map[string]report, error) {
	runs := make(map[string]report)
	for _, spec := range catalog {
		if _, tried := runs[spec.profile]; tried {
			continue
		}
		path := filepath.Join(root, spec.profile, "decision.json")
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			runs[spec.profile] = report{}
			continue
		}
		if err != nil {
			return nil, err
		}
		var run report
		if err := json.Unmarshal(data, &run); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if len(run.Confirm) == 0 && run.Verdict == "inconclusive" {
			runs[spec.profile] = run
			continue
		}
		if !matchesQualificationRun(run, head, binaries) {
			return nil, fmt.Errorf("%s has a different checkout, binary pair or host gate", path)
		}
		runs[spec.profile] = run
	}
	return runs, nil
}

func (q *qualificationReport) mergeResults(root string, catalog []qualificationCase, runs map[string]report, trials int) error {
	for _, spec := range catalog {
		run := runs[spec.profile]
		var rows []comparison
		for _, row := range run.Confirm {
			name, _, _ := strings.Cut(row.Workload.String(), "@")
			if name != spec.selector {
				continue
			}
			if row.Stage != "confirm" || row.Trials != trials || row.SingleBuild {
				return fmt.Errorf("%s/%s does not contain the declared paired trials", spec.profile, name)
			}
			if slices.ContainsFunc(rows, func(other comparison) bool { return other.Workload == row.Workload }) {
				return fmt.Errorf("duplicate qualification metric %s", row.Workload)
			}
			rows = append(rows, row)
		}
		if len(rows) != 0 {
			q.results[spec] = &qualificationResult{
				rows: rows, unsupported: qualificationCapability(rows[0]),
				receipt: filepath.Join(root, spec.profile, "decision.json"),
			}
		}
	}
	return nil
}

func (q *qualificationReport) read(root string) error {
	catalog, err := loadQualificationCatalog(root)
	if err != nil {
		return err
	}
	binaries, err := loadQualificationBinaries(root)
	if err != nil {
		return err
	}
	trials, head, err := loadQualificationRunMetadata(root)
	if err != nil {
		return err
	}
	if mergeErr := q.mergeCatalog(root, catalog, binaries, trials, head); mergeErr != nil {
		return mergeErr
	}
	runs, err := loadQualificationRuns(root, catalog, head, binaries)
	if err != nil {
		return err
	}
	return q.mergeResults(root, catalog, runs, trials)
}

func qualificationCapability(row comparison) string {
	if row.Evidence == "" || row.Pairs > 0 {
		return ""
	}
	if series := row.Tools["reference"]; series != nil && series.Errors == 0 {
		return ""
	}
	if row.Workload.Suite == "batch" || row.Workload.Suite == "sway" {
		return focusedQualificationCapability(row)
	}
	if row.Workload.Suite != "command" {
		return ""
	}
	absent, valid := originalCommandAbsent(row)
	if !valid {
		return ""
	}
	if absent {
		return "unsupported by original CLI (absent from help inventory)"
	}
	return originalCommandRejection(row)
}

func originalCommandAbsent(row comparison) (absent, valid bool) {
	data, err := os.ReadFile(filepath.Join(row.Evidence, "inventory.json"))
	if err != nil {
		return false, false
	}
	var trees map[string][][]string
	if json.Unmarshal(data, &trees) != nil || len(trees["reference"]) == 0 {
		return false, false
	}
	path := strings.Fields(row.Workload.Case)
	if !slices.ContainsFunc(trees["reference"], func(cmd []string) bool { return slices.Equal(cmd, path) }) &&
		slices.ContainsFunc(trees["candidate"], func(cmd []string) bool { return slices.Equal(cmd, path) }) {
		return true, true
	}
	return false, true
}

func originalCommandRejection(row comparison) string {
	attempts, err := loadAttempts(filepath.Join(row.Evidence, "trials.jsonl"))
	if err != nil {
		return ""
	}
	coordinateRejections, scriptRejections, flagRejections := countCommandRejections(row, attempts)
	all := row.Trials + 1
	switch {
	case coordinateRejections["candidate"] == all && coordinateRejections["reference"] == all:
		return unsupportedX11Coordinates
	case flagRejections == all:
		return "unsupported by original CLI (required flag rejected on every trial)"
	case row.Workload.Case == "run" && scriptRejections == all:
		return "unsupported by original CLI (required script command rejected on every trial)"
	}
	return ""
}

func countCommandRejections(row comparison, attempts []attempt) (map[string]int, int, int) {
	coordinateRejections := make(map[string]int)
	scriptRejections, flagRejections := 0, 0
	for _, a := range attempts {
		if a.Command != row.Workload.Case || a.Variant != row.Workload.Variant ||
			a.FailurePhase != "operation" || a.OK == nil || *a.OK {
			continue
		}
		switch {
		case strings.Contains(a.Error, "input capability pointer-coordinate-space: operation unsupported"):
			coordinateRejections[a.Binary]++
		case a.Binary == "reference" && strings.Contains(a.Error, "unknown flag:"):
			flagRejections++
		case a.Binary == "reference" && strings.HasPrefix(a.Error, "exit 1: script line 1: unsupported input subcommand "):
			scriptRejections++
		}
	}
	return coordinateRejections, scriptRejections, flagRejections
}

func focusedQualificationCapability(row comparison) string {
	attempts, err := loadAttempts(filepath.Join(row.Evidence, row.Workload.Suite, "attempts.jsonl"))
	if err != nil {
		return ""
	}
	seen, scriptRejected, inputOnlyRejected := 0, 0, 0
	for _, a := range attempts {
		if a.Tool != "pf reference" || a.Test != row.Workload.Case {
			continue
		}
		seen++
		switch {
		case strings.HasPrefix(a.Error, "RuntimeError: script line 1: unsupported input subcommand "):
			scriptRejected++
		case strings.TrimSpace(a.Error) == "RuntimeError: unknown flag: --input-only":
			inputOnlyRejected++
		}
	}
	if seen == row.Trials+1 {
		switch {
		case inputOnlyRejected == seen:
			return "unsupported by original CLI (input-only flag rejected on every trial)"
		case scriptRejected == seen:
			return "unsupported by original CLI (required script command rejected on every trial)"
		}
	}
	if seen == row.Trials+1 {
		return originalFocusedVerificationFailure(row, attempts)
	}
	return ""
}

func originalFocusedVerificationFailure(row comparison, attempts []attempt) string {
	if slices.Contains([]string{"window move", "move pointer"}, row.Workload.Case) {
		for _, a := range attempts {
			if a.Tool == "pf reference" && a.Test == row.Workload.Case &&
				(strings.HasPrefix(a.Error, "RuntimeError: expected client geometry ") ||
					strings.HasPrefix(a.Error, "RuntimeError: missing pointer events:")) {
				return "original operation failed independent verification"
			}
		}
	}
	return ""
}

const unsupportedX11Coordinates = "unsupported by both builds on X11 (no authoritative pointer coordinate mapping)"

func qualificationMetricState(row comparison, unsupported string) string {
	if unsupported == unsupportedX11Coordinates {
		return unsupported
	}
	candidate := row.Tools["candidate"]
	if row.Failed || (candidate != nil && candidate.Errors > candidate.SetupErrors) {
		return "candidate verification failed"
	}
	if candidate == nil || candidate.Samples != row.Trials || candidate.Errors > 0 || candidate.Missing > 0 {
		return "candidate measurement incomplete"
	}
	if unsupported != "" {
		return unsupported
	}
	if row.HostPressureMismatches > 0 || row.HostPressureUnknown > 0 {
		return "host pressure inconclusive"
	}
	if row.Issue != "" || row.Pairs != row.Trials {
		return "paired measurement incomplete"
	}
	return "paired"
}

// Apply Holm's procedure across the verified paired metric comparisons. A
// workload contributes one outcome even when several timings regress.
func (q qualificationReport) markRegressions() {
	type test struct {
		result *qualificationResult
		p      float64
	}
	var tests []test
	for _, spec := range q.cases {
		result := q.results[spec]
		if result == nil {
			continue
		}
		for _, row := range result.rows {
			if qualificationMetricState(row, result.unsupported) == "paired" {
				tests = append(tests, test{result, row.RegressionP})
			}
		}
	}
	slices.SortFunc(tests, func(a, b test) int { return cmp.Compare(a.p, b.p) })
	for i, t := range tests {
		if t.p > .05/float64(len(tests)-i) {
			break
		}
		t.result.regression = true
	}
}

func qualificationStatus(result *qualificationResult) string {
	if result == nil {
		return "profile evidence missing"
	}
	if result.regression {
		return "material regression"
	}
	var unsupported string
	var verified comparison
	for _, metric := range []string{"verified", "command", "cpu"} {
		i := slices.IndexFunc(result.rows, func(row comparison) bool { return row.Workload.Metric == metric })
		if i < 0 {
			return "required metric missing"
		}
		row := result.rows[i]
		if metric == "verified" {
			verified = row
		}
		state := qualificationMetricState(row, result.unsupported)
		if result.unsupported != "" && state == result.unsupported {
			unsupported = state
		} else if state != "paired" {
			return state
		}
	}
	if unsupported != "" {
		return unsupported
	}
	if verified.GainP <= .05 {
		return "verified completion faster (pointwise)"
	}
	return "no established material regression"
}

func formatSeries(series *observations, trials int) string {
	if series == nil {
		return "—"
	}
	if series.Samples == 0 {
		return fmt.Sprintf("0/%d (errors %d, missing %d)", trials, series.Errors, series.Missing)
	}
	return fmt.Sprintf("%.3f / %.3f (%d/%d, errors %d, missing %d)", series.Median, series.P95,
		series.Samples, trials, series.Errors, series.Missing)
}

func escapeCell(text string) string {
	return strings.NewReplacer("|", "\\|", "\n", " ", "\r", "").Replace(text)
}

func (q qualificationReport) write(out io.Writer, portable bool) error {
	q.markRegressions()
	w := bufio.NewWriter(out)
	fmt.Fprintf(w, "# Perfuncted benchmark qualification\n\nFrozen executable SHA-256 `%s`. Original baseline `%s`. KWin competitor `%s`.\n\n",
		q.binaries[0], q.binaries[1], q.binaries[2])
	if !portable {
		fmt.Fprintf(w, "Runner source revisions `%s`.\n\n", strings.Join(q.revisions, "`, `"))
	}
	fmt.Fprintf(w, "Each paired result uses at least %d seeded randomized trials after warm-up. A pair requires independent operation verification and at most 10 percentage points of pretrial CPU PSI difference. The raw files also retain memory and I/O PSI.\n\n",
		q.trials)
	fmt.Fprintln(w, "Times are P50 / P95 in milliseconds. Child CPU measures the command and waited-for descendants. Compositor, persistent owner and verifier CPU are outside that metric. Verified elapsed includes the fixture check. Metric rows share the same attempts and count once per operation and fixture. The material-regression test uses a 5% margin and Holm correction across available paired metrics. Gain labels use the unadjusted sign test with zero gain floor.")
	counts := make(map[string]int)
	for _, spec := range q.cases {
		counts[qualificationStatus(q.results[spec])]++
	}
	fmt.Fprintf(w, "\n## Outcomes across %d workloads\n\n", len(q.cases))
	states := make([]string, 0, len(counts))
	for state := range counts {
		states = append(states, state)
	}
	slices.Sort(states)
	for _, state := range states {
		fmt.Fprintf(w, "- %d %s\n", counts[state], state)
	}
	peerAhead, candidateAhead, ties := q.peerTotals()
	fmt.Fprintf(w, "\nVerified completion medians with an eligible peer were lower for the candidate in %d workloads and lower for the peer in %d, with %d ties.\n",
		candidateAhead, peerAhead, ties)
	for _, spec := range q.cases {
		writeQualificationWorkload(w, spec, q.results[spec], portable)
	}
	return w.Flush()
}

func writeQualificationWorkload(w io.Writer, spec qualificationCase, result *qualificationResult, portable bool) {
	fmt.Fprintf(w, "\n### %s · %s\n\n%s.\n", escapeCell(spec.profile), escapeCell(spec.selector), qualificationStatus(result))
	if result == nil {
		return
	}
	fmt.Fprintln(w)
	if !portable {
		fmt.Fprintf(w, "Decision and fixture logs are recorded in `%s`.\n\n", result.receipt)
	}
	fmt.Fprintln(w, "| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |")
	fmt.Fprintln(w, "| --- | ---: | ---: | --- | ---: | --- |")
	for _, row := range result.rows {
		state := qualificationMetricState(row, result.unsupported)
		if row.Workload.Case == "portal-cancel" && row.Workload.Metric == "received" &&
			row.Tools["candidate"] != nil && row.Tools["candidate"].Samples == row.Trials &&
			row.Tools["reference"] != nil && row.Tools["reference"].Missing == row.Trials {
			state = "unsupported by original baseline (no explicit Request.Close)"
		}
		delta := "—"
		if state == "paired" {
			delta = fmt.Sprintf("%+.2f%% (%.4g)", row.Delta, row.RegressionP)
		}
		peer := formatPeers(row)
		if !portable && row.Issue != "" {
			state += " (" + row.Issue + ")"
		}
		fmt.Fprintf(w, "| %s | %s | %s | %s | %s | %s |\n", row.Workload.Metric,
			formatSeries(row.Tools["reference"], row.Trials), formatSeries(row.Tools["candidate"], row.Trials),
			escapeCell(peer), delta, escapeCell(state))
	}
}

func (q qualificationReport) peerTotals() (peerAhead, candidateAhead, ties int) {
	for _, spec := range q.cases {
		result := q.results[spec]
		if result == nil {
			continue
		}
		for _, row := range result.rows {
			if row.Workload.Metric != "verified" {
				continue
			}
			candidate, peer := row.Tools["candidate"], row.Tools[qualificationFastestPeer(row)]
			if !qualificationComplete(candidate, row.Trials) || peer == nil {
				continue
			}
			switch cmp.Compare(candidate.Median, peer.Median) {
			case -1:
				candidateAhead++
			case 1:
				peerAhead++
			default:
				ties++
			}
		}
	}
	return
}

func qualificationComplete(series *observations, trials int) bool {
	return series != nil && series.Samples == trials && series.Errors == 0 && series.Missing == 0
}

func qualificationFastestPeer(row comparison) string {
	if !qualificationRunnerUsable(row) || !row.Workload.comparablePeerTiming() ||
		!qualificationComplete(row.Tools["candidate"], row.Trials) {
		return ""
	}
	if row.FastestPeer != "" || row.Issue != unverifiedReference {
		return row.FastestPeer
	}
	// Older measured receipts ranked peers only after verifying both
	// Perfuncted arms. Their peer pressure gate still compared each eligible
	// peer with the candidate when the original baseline failed.
	fastest := ""
	for name, series := range row.Tools {
		if name == "candidate" || name == "reference" || !qualificationComplete(series, row.Trials) {
			continue
		}
		if _, mismatch := row.HostPeerPressure[name]; mismatch {
			continue
		}
		peer := row.Tools[fastest]
		if peer == nil || series.Median < peer.Median || (series.Median == peer.Median && name < fastest) {
			fastest = name
		}
	}
	return fastest
}

// Old batch runners returned exit 1 when the original arm could not
// verify, even though they wrote complete candidate and peer samples.
func qualificationRunnerUsable(row comparison) bool {
	if row.RunnerError == "" {
		return true
	}
	if row.Workload.Suite != "batch" || row.Issue != unverifiedReference ||
		row.RunnerError != "exit status 1" || row.Evidence == "" {
		return false
	}
	log, err := os.ReadFile(row.Evidence + ".log")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(log), "\n") {
		if failures, ok := strings.CutPrefix(line, "No verified attempts for "); ok {
			return failures == row.Workload.Case+" / pf reference"
		}
	}
	return false
}

func formatPeers(row comparison) string {
	var names []string
	for tool := range row.Tools {
		if tool != "candidate" && tool != "reference" {
			names = append(names, tool)
		}
	}
	if len(names) == 0 {
		return "no peer attempts recorded"
	}
	slices.Sort(names)
	fastest := qualificationFastestPeer(row)
	var arms []string
	for _, name := range names {
		label := name
		switch {
		case !row.Workload.comparablePeerTiming():
			label += " (different operation boundary)"
		case name == fastest:
			label += " (fastest eligible)"
		case slices.Contains(row.UnverifiedPeers, name):
			label += " (ineligible)"
		}
		arms = append(arms, label+" "+formatSeries(row.Tools[name], row.Trials))
	}
	return strings.Join(arms, "<br>")
}
