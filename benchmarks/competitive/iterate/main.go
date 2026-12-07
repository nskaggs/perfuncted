package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type workload struct {
	Suite   string `json:"suite"`
	Case    string `json:"case"`
	Variant string `json:"variant,omitempty"`
	Metric  string `json:"metric"`
}

func (w workload) String() string {
	name := w.Suite + ":" + w.Case
	if w.Variant != "" {
		name += "#" + w.Variant
	}
	return name + "@" + w.Metric
}

func (w workload) comparablePeerTiming() bool {
	// These Perfuncted commands verify the state change before returning.
	// The peer's timed command can return before that observation.
	if w.Metric != "command" && w.Metric != "cpu" {
		return true
	}
	switch w.Suite {
	case "kwin":
		return w.Case != "desktop-switch" && w.Case != "window-close"
	case "sway":
		return !strings.HasPrefix(w.Case, "window activate --id") && w.Case != "window close --id" &&
			!strings.HasPrefix(w.Case, "clipboard set")
	case "command":
		return w.Case != "window close --id"
	default:
		return true
	}
}

type selection []workload

func (s *selection) String() string { return fmt.Sprint([]workload(*s)) }
func (s selection) includes(w workload) bool {
	return len(s) == 0 || slices.Contains(s, w)
}

func (s *selection) Set(spec string) error {
	suite, name, ok := strings.Cut(spec, ":")
	name, metric, _ := strings.Cut(name, "@")
	name, variant, explicitVariant := strings.Cut(name, "#")
	if !ok || strings.TrimSpace(name) == "" || !slices.Contains([]string{"command", "batch", "sway", "kwin"}, suite) {
		return fmt.Errorf("invalid workload %q; use SUITE:CASE[#VARIANT][@METRIC]", spec)
	}
	if metric == "" {
		metric = "command"
	}
	if err := validateWorkloadMetric(suite, name, metric); err != nil {
		return err
	}
	if explicitVariant && (suite != "command" || variant == "") {
		return errors.New("use #VARIANT only for a command workload")
	}
	if suite == "command" {
		name = strings.Join(strings.Fields(name), " ")
	}
	w := workload{Suite: suite, Case: name, Variant: variant, Metric: metric}
	if slices.Contains(*s, w) {
		return fmt.Errorf("duplicate workload %s", w)
	}
	*s = append(*s, w)
	return nil
}

func validateWorkloadMetric(suite, name, metric string) error {
	if metric == "received" {
		if suite != "kwin" || !slices.Contains([]string{"window-close", "window-close-dispatch", "portal-cancel"}, name) {
			return fmt.Errorf("received timing is available on KWin window close and portal cancellation workloads")
		}
	} else if !slices.Contains([]string{"command", "cpu", "observed", "verified"}, metric) {
		return fmt.Errorf("invalid metric %q; use command, cpu, observed, received or verified", metric)
	}
	return nil
}

type commandOptions []string

func (o *commandOptions) String() string { return fmt.Sprint([]string(*o)) }
func (o *commandOptions) Set(option string) error {
	name, value, assigned := strings.Cut(option, "=")
	switch name {
	case "--exact-a11y-result", "--legacy-x11-title", "--matched-session-owner":
		if assigned {
			return fmt.Errorf("%s takes no value", name)
		}
	case "--a11y-background", "--a11y-controls", "--lifecycle-background", "--ocr-layout", "--executable-cache", "--x11-capture-size":
		if !assigned || value == "" {
			return fmt.Errorf("use %s=VALUE", name)
		}
	default:
		return fmt.Errorf("unknown commands.py workload option %q", option)
	}
	*o = append(*o, option)
	return nil
}

type runner struct {
	repo, out, candidate, reference, kwin string
	artifacts                             string
	commandOptions                        commandOptions
	inputOnly                             bool
	singleBuild                           bool
	sharedHost                            bool
	stopUnrankableKeyboardPeers           bool
	maxCPUPressureDelta                   float64
}

type attempt struct {
	Tool         string                  `json:"tool"`
	Binary       string                  `json:"binary"`
	Command      string                  `json:"command"`
	Test         string                  `json:"test"`
	Variant      string                  `json:"variant"`
	Iteration    *int                    `json:"iteration"`
	Warmup       bool                    `json:"warmup"`
	OK           *bool                   `json:"ok"`
	Error        string                  `json:"error"`
	FailurePhase string                  `json:"failure_phase"`
	CommandMS    *float64                `json:"command_ms"`
	CPUMS        *float64                `json:"cpu_ms"`
	UserCPUMS    *float64                `json:"user_cpu_ms"`
	SystemCPUMS  *float64                `json:"system_cpu_ms"`
	PeakRSSKiB   *int64                  `json:"peak_rss_kib"`
	DurationMS   *float64                `json:"duration_ms"`
	ObservedMS   *float64                `json:"observed_ms"`
	FocusMS      *float64                `json:"gtk_focus_ms"`
	ReceivedMS   *float64                `json:"received_ms"`
	VerifiedMS   *float64                `json:"verified_ms"`
	HostBefore   map[string]hostPressure `json:"host_before,omitempty"`
	HostAfter    map[string]hostPressure `json:"host_after,omitempty"`
	Usage        struct {
		CPUMS       *float64 `json:"cpu_ms"`
		UserCPUMS   *float64 `json:"user_cpu_ms"`
		SystemCPUMS *float64 `json:"system_cpu_ms"`
		PeakRSSKiB  *int64   `json:"peak_rss_kib"`
	} `json:"usage"`

	ExecutableCopy     string              `json:"executable_copy"`
	ExecutableIdentity *executableIdentity `json:"executable_identity"`
}

func (a attempt) time(metric string) *float64 {
	switch metric {
	case "cpu":
		if a.CPUMS != nil {
			return a.CPUMS
		}
		return a.Usage.CPUMS
	case "observed":
		if a.ObservedMS != nil {
			return a.ObservedMS
		}
		return a.FocusMS
	case "verified":
		return a.VerifiedMS
	case "received":
		return a.ReceivedMS
	default:
		if a.CommandMS != nil {
			return a.CommandMS
		}
		return a.DurationMS
	}
}

type observations struct {
	Seen        map[int]bool    `json:"-"`
	Times       map[int]float64 `json:"-"`
	HostBefore  map[int]float64 `json:"-"`
	Samples     int             `json:"verified_measurements"`
	Errors      int             `json:"errors"`
	SetupErrors int             `json:"setup_errors,omitempty"`
	Missing     int             `json:"missing_metric"`
	Median      float64         `json:"median_ms"`
	P95         float64         `json:"p95_ms"`
	P99         float64         `json:"p99_ms,omitempty"`
	CPU         *cpuBreakdown   `json:"cpu_breakdown,omitempty"`
	PeakRSS     *peakRSSSummary `json:"peak_rss,omitempty"`
}

type peakRSSSummary struct {
	Samples   int     `json:"verified_measurements"`
	MedianKiB float64 `json:"median_kib"`
	P95KiB    int64   `json:"p95_kib"`
}

type cpuBreakdown struct {
	Samples        int     `json:"verified_measurements"`
	UserMedianMS   float64 `json:"user_median_ms"`
	SystemMedianMS float64 `json:"system_median_ms"`
}

type cpuSamples struct {
	user   []float64
	system []float64
}

func (s *cpuSamples) add(a attempt) {
	user, system := a.UserCPUMS, a.SystemCPUMS
	if a.CPUMS == nil {
		user, system = a.Usage.UserCPUMS, a.Usage.SystemCPUMS
	}
	if user != nil && system != nil && *user >= 0 && *system >= 0 {
		s.user = append(s.user, *user)
		s.system = append(s.system, *system)
	}
}

func (s *observations) complete(reps int) bool {
	return s != nil && len(s.Seen) == reps+1 && s.Seen[0] && s.Errors == 0 && s.Missing == 0
}

type comparison struct {
	Workload               workload                 `json:"workload"`
	Stage                  string                   `json:"stage"`
	Seed                   int                      `json:"order_seed"`
	Evidence               string                   `json:"evidence"`
	Command                []string                 `json:"command"`
	Trials                 int                      `json:"trials"`
	SingleBuild            bool                     `json:"single_build,omitempty"`
	Tools                  map[string]*observations `json:"tools,omitempty"`
	Pairs                  int                      `json:"paired_trials"`
	Delta                  float64                  `json:"paired_median_percent"`
	GainP                  float64                  `json:"gain_p"`
	RegressionP            float64                  `json:"regression_p"`
	GuardP                 float64                  `json:"nonregression_p"`
	FastestPeer            string                   `json:"fastest_verified_peer,omitempty"`
	UnverifiedPeers        []string                 `json:"unverified_peers,omitempty"`
	RunnerError            string                   `json:"runner_error,omitempty"`
	Issue                  string                   `json:"issue,omitempty"`
	Failed                 bool                     `json:"candidate_verification_failed,omitempty"`
	Host                   *hostContext             `json:"host,omitempty"`
	HostPressureMismatches int                      `json:"host_pressure_mismatches,omitempty"`
	HostPressureUnknown    int                      `json:"host_pressure_unknown,omitempty"`

	HostPeerPressure map[string]peerPressureCounts `json:"host_peer_pressure,omitempty"`
}

type report struct {
	Verdict             string            `json:"verdict"`
	Reason              string            `json:"reason"`
	Revision            string            `json:"checkout_head"`
	Binaries            map[string]string `json:"binary_sha256"`
	KWinSettings        map[string]string `json:"kwin_settings,omitempty"`
	Fixture             map[string]string `json:"fixture_settings,omitempty"`
	Screen              []comparison      `json:"screen,omitempty"`
	Confirm             []comparison      `json:"confirm,omitempty"`
	Gain                float64           `json:"gain_threshold_percent"`
	GainCases           selection         `json:"gain_workloads,omitempty"`
	Regress             float64           `json:"regression_margin_percent"`
	SharedHost          bool              `json:"shared_host,omitempty"`
	MaxCPUPressureDelta *float64          `json:"max_cpu_pressure_delta_pct,omitempty"`
	ScreenOptions       *screenOptions    `json:"screen_options,omitempty"`
	ScreenEvidence      string            `json:"screen_evidence,omitempty"`
}

func main() {
	action := run
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "build":
			os.Args = append(os.Args[:1], os.Args[2:]...)
			action = runBuild
		case "scorecard":
			os.Args = append(os.Args[:1], os.Args[2:]...)
			action = runScorecard
		case "qualification":
			os.Args = append(os.Args[:1], os.Args[2:]...)
			action = reportQualification
		case "dedup":
			os.Args = append(os.Args[:1], os.Args[2:]...)
			action = deduplicateEvidence
		}
	}
	if err := action(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func runBuild() error {
	if len(os.Args) != 2 {
		return errors.New("use build OUTPUT")
	}
	cmd := benchmarkBuild(os.Args[1])
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func benchmarkBuild(path string) *exec.Cmd {
	// The report records the revision and exact binary digest. Keep Git
	// checkout metadata from changing an otherwise identical executable.
	cmd := exec.Command("go", "build", "-buildvcs=false", "-ldflags=-s -w", "-o", path, "./cmd/pf")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	return cmd
}

type runOptions struct {
	cases, gainCases selection
	r                runner
	gain, regress    float64
	screen, confirm  int
	measure          bool
	screenReceipt    string
}

func parseRunOptions() (runOptions, error) {
	var opts runOptions
	flag.Var(&opts.cases, "workload", "repeat SUITE:CASE[#VARIANT][@command|cpu|observed|received|verified]")
	flag.Var(&opts.gainCases, "gain-workload", "repeat selected workloads that can trigger promotion; others guard against regressions")
	flag.Var(&opts.r.commandOptions, "command-arg", "repeat a commands.py fixture option such as --a11y-background=24")
	flag.StringVar(&opts.r.out, "out", "", "new evidence directory")
	flag.StringVar(&opts.r.reference, "reference", "", "required previous Perfuncted executable")
	flag.StringVar(&opts.r.candidate, "candidate", "", "optional prebuilt Perfuncted executable")
	flag.StringVar(&opts.r.artifacts, "artifacts", "", "shared content-addressed executable directory on the evidence filesystem")
	flag.StringVar(&opts.screenReceipt, "screen-evidence", "", "confirm an eligible retained screen-only decision")
	flag.BoolVar(&opts.measure, "measure", false, "collect an unconditional measured stage without a promotion verdict")
	flag.BoolVar(&opts.r.singleBuild, "single-build", false, "time the candidate once per trial, using an identical reference only for fixture setup")
	flag.BoolVar(&opts.r.inputOnly, "batch-input-only", false, "use the existing input-only workload option for batch cases")
	flag.BoolVar(&opts.r.sharedHost, "shared-host", false, "measure child CPU and command latency together; both guard promotion")
	flag.Float64Var(&opts.r.maxCPUPressureDelta, "max-cpu-pressure-delta-pct", -1, "optional maximum pre-trial host CPU PSI difference in percentage points; -1 disables gate")
	flag.IntVar(&opts.screen, "screen", 7, "measured trials per tool and workload during screening")
	flag.IntVar(&opts.confirm, "confirm", 31, "fresh trials per tool and workload for promising changes; 0 screens only")
	flag.Float64Var(&opts.gain, "gain-percent", 0, "optional minimum reduction in paired latency")
	flag.Float64Var(&opts.regress, "regression-percent", 5, "largest acceptable paired latency increase")
	flag.Parse()
	err := opts.validate()
	return opts, err
}

func (opts *runOptions) normalizeCases(cases selection) selection {
	if opts.r.sharedHost {
		cases = withWorkGuards(cases)
		if opts.measure {
			cases = withMetricCompanions(cases, "verified")
		}
		explicit := false
		flag.Visit(func(f *flag.Flag) {
			if f.Name == "max-cpu-pressure-delta-pct" {
				explicit = true
			}
		})
		if !explicit {
			opts.r.maxCPUPressureDelta = 10
		}
	}
	return cases
}

func validateTrialOptions(screen, confirm int, gain, regress float64, measure bool) error {
	if screen < 3 || screen > 200 || (!measure && (confirm < 0 || confirm > 200 || (confirm != 0 && confirm <= screen))) ||
		!(gain >= 0 && gain < 100) || !(regress > 0 && regress < 100) {
		return errors.New("use 3–200 screen trials, more confirmation trials (or 0), a gain from 0 to under 100%, and a regression margin between 0 and 100%")
	}
	return nil
}

func (opts *runOptions) validate() error {
	r, cases, gainCases := &opts.r, opts.cases, opts.gainCases
	measure, screenReceipt := opts.measure, opts.screenReceipt
	confirm := opts.confirm
	r.stopUnrankableKeyboardPeers = !measure
	if flag.NArg() != 0 || len(cases) == 0 || r.out == "" || r.reference == "" {
		flag.Usage()
		return errors.New("provide an output directory, a reference binary and at least one workload")
	}
	if screenReceipt != "" && (measure || confirm == 0 || r.candidate == "") {
		return errors.New("--screen-evidence requires a prebuilt candidate and fresh confirmation trials")
	}
	if measure && len(gainCases) != 0 {
		return errors.New("gain workloads are only used for candidate decisions")
	}
	if r.singleBuild && (!measure || r.candidate == "") {
		return errors.New("--single-build requires --measure and a prebuilt candidate identical to the reference")
	}
	return opts.validateSelection(cases, gainCases)
}

func (opts *runOptions) validateSelection(cases, gainCases selection) error {
	r := &opts.r
	cases = opts.normalizeCases(cases)
	if r.maxCPUPressureDelta < -1 || r.maxCPUPressureDelta > 100 || math.IsNaN(r.maxCPUPressureDelta) {
		return errors.New("invalid CPU pressure delta")
	}
	for _, target := range gainCases {
		if !slices.Contains(cases, target) {
			return fmt.Errorf("gain workload %s must also be selected with --workload", target)
		}
	}
	if err := validateTrialOptions(opts.screen, opts.confirm, opts.gain, opts.regress, opts.measure); err != nil {
		return err
	}
	opts.cases = cases
	return nil
}

func (opts *runOptions) initializeReport() (report, error) {
	r := &opts.r
	cases, gainCases, gain, regress := opts.cases, opts.gainCases, opts.gain, opts.regress
	measure, confirm, screenReceipt := opts.measure, opts.confirm, opts.screenReceipt
	var err error
	if r.out, err = filepath.Abs(r.out); err != nil {
		return report{}, err
	}
	if r.repo, err = os.Getwd(); err != nil {
		return report{}, err
	}
	rev, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		return report{}, fmt.Errorf("resolve checkout revision: %w", err)
	}
	if err := os.Mkdir(r.out, 0700); err != nil {
		return report{}, fmt.Errorf("create new evidence directory: %w", err)
	}
	result := report{Verdict: "inconclusive", Revision: strings.TrimSpace(string(rev)),
		Binaries: make(map[string]string), Fixture: fixtureSettings(cases), Gain: gain, GainCases: gainCases, Regress: regress, SharedHost: r.sharedHost}
	if !measure && (confirm == 0 || screenReceipt != "") {
		result.ScreenOptions = &screenOptions{InputOnly: r.inputOnly, CommandArgs: r.commandOptions}
	}
	if r.maxCPUPressureDelta >= 0 {
		result.MaxCPUPressureDelta = &r.maxCPUPressureDelta
	}
	return result, nil
}

func (r runner) recordBinaryDigests(result *report) error {
	for name, path := range map[string]string{"candidate": r.candidate, "reference": r.reference, "kwin-runner": r.kwin} {
		if path == "" {
			continue
		}
		digest, err := fileDigest(path)
		if err != nil {
			return err
		}
		result.Binaries[name] = digest
		if r.artifacts != "" {
			if err := retainArtifact(path, r.artifacts, digest); err != nil {
				return fmt.Errorf("deduplicate %s: %w", name, err)
			}
		}
	}
	return nil
}

func (r runner) recordKWinSettings(result *report) {
	if r.kwin != "" {
		result.KWinSettings = map[string]string{
			"KDE_SESSION_VERSION":              "6",
			"PF_KWIN_BENCH_BACKGROUND_WINDOWS": os.Getenv("PF_KWIN_BENCH_BACKGROUND_WINDOWS"),
			"PF_KWIN_BENCH_KDOTOOL":            os.Getenv("PF_KWIN_BENCH_KDOTOOL"),
		}
		for _, name := range []string{"kwin_wayland", "busctl", result.KWinSettings["PF_KWIN_BENCH_KDOTOOL"]} {
			if path, err := exec.LookPath(name); err == nil {
				if digest, err := fileDigest(path); err == nil {
					result.Binaries[filepath.Base(path)] = digest
				}
			}
		}
	}
}

func (opts runOptions) measureReport(result *report) {
	r, cases, screen, gain, regress := opts.r, opts.cases, opts.screen, opts.gain, opts.regress
	result.Verdict, result.Reason = "measured", "scorecard comparison"
	result.Confirm = r.stage(cases, "confirm", screen, gain, regress)
	// A failed fixture can coexist with usable timings from another
	// workload. The scorecard can also recover complete arms when only
	// certain tools failed verification.
	usable := 0
	for _, row := range result.Confirm {
		if row.Issue == "" || row.Issue == unverifiedReference || row.Issue == unverifiedPeer {
			usable++
		}
	}
	switch {
	case usable == 0:
		result.Verdict, result.Reason = "inconclusive", "no workload produced usable measurements"
	case usable < len(result.Confirm):
		result.Reason = fmt.Sprintf("partial scorecard comparison (%d of %d workloads)", usable, len(result.Confirm))
	}
}

func (opts runOptions) screenReport(result *report) error {
	r, cases, screen, gain, regress := opts.r, opts.cases, opts.screen, opts.gain, opts.regress
	screenReceipt := opts.screenReceipt
	if screenReceipt != "" {
		if err := reuseScreen(screenReceipt, result, cases, screen); err != nil {
			result.Reason = err.Error()
			return errors.Join(err, saveReport(r.out, *result))
		}
	} else {
		result.Screen = r.stage(cases, "screen", screen, gain, regress)
	}
	return opts.decideScreen(result)
}

func (opts runOptions) decideScreen(result *report) error {
	r, cases, confirm, gain, regress, gainCases := opts.r, opts.cases, opts.confirm, opts.gain, opts.regress, opts.gainCases
	failed, reason := defects(result.Screen)
	index := regressionIndex(result.Screen)
	switch {
	case failed || reason != "":
		result.Reason = reason
		if failed {
			result.Verdict = "reject"
		}
	case index >= 0:
		result.Verdict = "reject"
		result.Reason = "screen found a regression in " + result.Screen[index].Workload.String()
	case !slices.ContainsFunc(result.Screen, func(row comparison) bool {
		return gainCases.includes(row.Workload) && row.Delta < -gain
	}):
		result.Reason = "screen found no qualifying gain in the targeted workloads"
	case confirm == 0:
		result.Reason = screenOnlyReason
	default:
		result.Reason = "screen found a promising gain; confirmation pending"
		if err := saveReport(r.out, *result); err != nil {
			return err
		}
		result.Confirm = r.stage(cases, "confirm", confirm, gain, regress)
		result.Verdict, result.Reason = decide(result.Confirm, gainCases)
	}
	return nil
}

func run() error {
	opts, err := parseRunOptions()
	if err != nil {
		return err
	}
	result, err := opts.initializeReport()
	if err != nil {
		return err
	}
	r, cases, measure, screenReceipt := &opts.r, opts.cases, opts.measure, opts.screenReceipt
	if err := r.prepare(cases); err != nil {
		result.Reason = err.Error()
		if writeErr := saveReport(r.out, result); writeErr != nil {
			return errors.Join(err, writeErr)
		}
		fmt.Printf("inconclusive | %s | evidence %s\n", err, r.out)
		return nil
	}
	if err := r.recordBinaryDigests(&result); err != nil {
		return err
	}
	if r.singleBuild && result.Binaries["candidate"] != result.Binaries["reference"] {
		return errors.New("--single-build requires identical candidate and reference executables")
	}
	if !measure && screenReceipt == "" && result.Binaries["candidate"] == result.Binaries["reference"] {
		// Sampling an identical executable pair cannot establish a source
		// improvement. Retain both identities without starting any fixtures.
		result.Reason = "candidate executable matches the reference byte for byte"
		if err := saveReport(r.out, result); err != nil {
			return err
		}
		fmt.Printf("%s | %s | evidence %s\n", result.Verdict, result.Reason, r.out)
		return nil
	}
	r.recordKWinSettings(&result)
	if measure {
		opts.measureReport(&result)
	} else if err := opts.screenReport(&result); err != nil {
		return err
	}
	return r.finishReport(result)
}

func (r runner) finishReport(result report) error {
	if err := saveReport(r.out, result); err != nil {
		return err
	}
	rows := result.Confirm
	if len(rows) == 0 {
		rows = result.Screen
	}
	for _, row := range rows {
		printComparison(row)
	}
	fmt.Printf("%s | %s | evidence %s\n", result.Verdict, result.Reason, r.out)
	return nil
}

func (r *runner) prepare(cases []workload) error {
	if slices.ContainsFunc(cases, usesFocusedFixture) {
		fixture := filepath.Join(r.repo, "benchmarks", "competitive", "run.sh")
		catalog, err := exec.Command("bash", fixture, "--list-cases").Output()
		if err != nil {
			return fmt.Errorf("list focused workloads: %w", err)
		}
		names := strings.Split(strings.TrimSpace(string(catalog)), "\n")
		for _, w := range cases {
			if usesFocusedFixture(w) && !slices.Contains(names, w.Suite+":"+w.Case) {
				return fmt.Errorf("unknown workload %s; see benchmarks/competitive/run.sh --list-cases", w)
			}
		}
	}
	reference := filepath.Join(r.out, "reference-pf")
	if err := r.stageExecutable(r.reference, reference); err != nil {
		return fmt.Errorf("retain reference: %w", err)
	}
	r.reference = reference
	candidate := filepath.Join(r.out, "candidate-pf")
	if r.candidate == "" {
		cmd := benchmarkBuild(candidate)
		if err := runLogged(cmd, filepath.Join(r.out, "candidate-build.log")); err != nil {
			return fmt.Errorf("candidate build failed; see candidate-build.log")
		}
	} else if err := r.stageExecutable(r.candidate, candidate); err != nil {
		return fmt.Errorf("retain candidate: %w", err)
	}
	r.candidate = candidate
	if slices.ContainsFunc(cases, func(w workload) bool { return w.Suite == "kwin" && w.Case != "portal-cancel" }) {
		r.kwin = filepath.Join(r.out, "kwin-benchmark")
		cmd := exec.Command("go", "build", "-o", r.kwin, "./benchmarks/competitive/kwin_desktop.go")
		if err := runLogged(cmd, filepath.Join(r.out, "kwin-build.log")); err != nil {
			return fmt.Errorf("KWin runner build failed; see kwin-build.log")
		}
	}
	return nil
}

func usesFocusedFixture(w workload) bool {
	return w.Suite == "sway" || w.Suite == "batch"
}

func focusedFixtureGroup(w workload) string {
	switch w.Suite {
	case "batch":
		switch w.Case {
		case "clipboard read", "clipboard read primary", "clipboard read large":
			return "batch-clipboard"
		case "pointer location", "1 pointer queries single process", "100 pointer queries single process",
			"1000 pointer queries single process", "100 moves and pointer queries single process":
			return "batch-pointer"
		}
	case "sway":
		switch w.Case {
		case "clipboard read", "clipboard read primary", "clipboard read large":
			return "sway-clipboard"
		case "single key", "literal text 35 chars":
			return "sway-keyboard"
		case "window activate --id", "window activate --id already focused":
			return "sway-focus"
		}
	}
	return ""
}

func isKWinWindowQuery(w workload) bool {
	if w.Suite != "kwin" {
		return false
	}
	switch w.Case {
	case "active-window", "active-title", "window-geometry", "window-bounds", "window-list":
		return true
	default:
		return false
	}
}

type runEvidence struct {
	dir, issue, runnerError string
	argv                    []string
	attempts                []attempt
	host                    *hostContext
	failed                  bool
}

type stageFixtures struct {
	commands, kwinQueries []string
	focused               map[string][]string
	shareKWinDesktop      bool
}

func planStageFixtures(cases []workload) stageFixtures {
	var plan stageFixtures
	plan.focused = make(map[string][]string)
	plan.shareKWinDesktop = slices.ContainsFunc(cases, func(w workload) bool { return w.Suite == "kwin" && w.Case == "desktop-inventory" }) &&
		slices.ContainsFunc(cases, func(w workload) bool { return w.Suite == "kwin" && w.Case == "desktop-switch" })
	for _, w := range cases {
		if isKWinWindowQuery(w) && !slices.Contains(plan.kwinQueries, w.Case) {
			plan.kwinQueries = append(plan.kwinQueries, w.Case)
		}
		if group := focusedFixtureGroup(w); group != "" && !slices.Contains(plan.focused[group], w.Case) {
			plan.focused[group] = append(plan.focused[group], w.Case)
		}
		if w.Suite == "command" {
			name := w.Case
			if w.Variant != "" {
				name += "#" + w.Variant
			}
			if !slices.Contains(plan.commands, name) {
				plan.commands = append(plan.commands, name)
			}
		}
	}
	return plan
}

func (p stageFixtures) route(w workload, phase string, index int) (key [2]string, name, kwinGroup string, fixtureCases []string) {
	key = [2]string{w.Suite, w.Case}
	name = fmt.Sprintf("%s-%02d", phase, index+1)
	if w.Suite == "command" {
		key[1], name = "", phase+"-commands"
	}
	group := focusedFixtureGroup(w)
	fixtureCases = p.focused[group]
	if len(fixtureCases) > 1 {
		key[1], name = group, phase+"-"+group
	}
	if p.shareKWinDesktop && w.Suite == "kwin" && (w.Case == "desktop-inventory" || w.Case == "desktop-switch") {
		kwinGroup = "desktop"
	}
	if len(p.kwinQueries) > 1 && isKWinWindowQuery(w) {
		kwinGroup = "window-query"
	}
	return
}

func (r runner) runStageCommand(cmd *exec.Cmd, err error, evidence *runEvidence, w workload, phase string, seed int) {
	if err != nil {
		evidence.issue = err.Error()
		return
	}
	if cmd != nil {
		evidence.argv = cmd.Args
		cmd.Env = append(cmd.Environ(), "PF_BENCH_ORDER_SEED="+strconv.Itoa(seed))
		if w.Suite == "kwin" {
			cmd.Env = append(cmd.Env, "PF_KWIN_BENCH_SINGLE_BUILD="+strconv.FormatBool(r.singleBuild))
		}
		if w.Suite == "sway" {
			cmd.Env = append(cmd.Env, "PF_SWAY_BENCH_SCREEN="+strconv.FormatBool(phase == "screen"))
			cmd.Env = append(cmd.Env, "PF_SWAY_BENCH_STOP_UNRANKABLE_KEYBOARD_PEERS="+
				strconv.FormatBool(r.stopUnrankableKeyboardPeers && phase == "confirm"))
			cmd.Env = append(cmd.Env, "PF_SWAY_BENCH_ALLOW_FAILED_KEYBOARD_PEERS=true")
		}
		if w.Suite == "batch" {
			cmd.Env = append(cmd.Env, "PF_BATCH_BENCH_SCREEN="+strconv.FormatBool(phase == "screen"))
		}
		if r.sharedHost || r.maxCPUPressureDelta >= 0 {
			cmd.Env = append(cmd.Env, "PF_BENCH_SHARED_HOST=true")
		}
		evidence.host = &hostContext{Before: readHostPressure()}
		if runErr := runLogged(cmd, evidence.dir+".log"); runErr != nil {
			evidence.runnerError = runErr.Error()
		}
		evidence.host.After = readHostPressure()
	}
}

func sharedKWinEvidence(evidence runEvidence, kwinSharedRuns map[string]runEvidence, kwinGroup string, w workload, raw string) (runEvidence, string) {
	if kwinGroup != "" {
		root := evidence.dir
		kwinSharedRuns[kwinGroup] = evidence
		if kwinGroup == "window-query" {
			evidence.dir = filepath.Join(root, w.Case)
		}
		raw = filepath.Join(evidence.dir, w.Case+"-attempts.jsonl")
		if evidence.issue == "" && evidence.runnerError == "" {
			status, statusErr := os.ReadFile(filepath.Join(root, w.Case+".exit"))
			if statusErr != nil || strings.TrimSpace(string(status)) != "0" {
				evidence.runnerError = fmt.Sprintf("%s failed; see %s", w.Case, filepath.Join(root, w.Case+".log"))
			}
		}
	}
	return evidence, raw
}

func (r runner) loadStageEvidence(evidence *runEvidence, raw string, w workload, fixtureCases []string) {
	if evidence.issue == "" {
		var err error
		evidence.attempts, err = loadAttempts(raw)
		if err == nil && w.Suite == "command" && r.artifacts != "" {
			retainFixtureExecutables(evidence.dir, r.artifacts, evidence.attempts)
		}
		if err != nil {
			evidence.issue = fmt.Sprintf("attempt evidence unavailable: %v", err)
			if evidence.runnerError != "" && errors.Is(err, os.ErrNotExist) {
				evidence.issue = "fixture runner failed before recording attempts; see its log"
			}
			if w.Suite == "kwin" && (w.Case == "window-close" || w.Case == "window-close-dispatch") && errors.Is(err, os.ErrNotExist) {
				if issue, failed := kwinClosePreflight(evidence.dir); issue != "" {
					evidence.issue, evidence.failed = issue, failed
				}
			}
		}
		if len(fixtureCases) > 1 && slices.ContainsFunc(evidence.attempts, func(a attempt) bool {
			return !slices.Contains(fixtureCases, a.Test)
		}) {
			evidence.issue = "attempt evidence does not identify a selected fixture workload"
		}
	}
}

func (r runner) stageEvidence(plan stageFixtures, kwinSharedRuns map[string]runEvidence, w workload, name, kwinGroup, phase string, fixtureCases []string, reps, seed int) runEvidence {
	var evidence runEvidence
	var cmd *exec.Cmd
	var raw string
	var err error
	if kwinGroup != "" {
		var shared bool
		evidence, shared = kwinSharedRuns[kwinGroup]
		if !shared {
			evidence.dir = filepath.Join(r.out, phase+"-kwin-"+kwinGroup)
			if kwinGroup == "desktop" {
				cmd, err = r.kwinDesktopMatrix(evidence.dir, reps)
			} else {
				cmd, err = r.kwinWindowQueryMatrix(evidence.dir, reps, plan.kwinQueries)
			}
		}
	} else {
		evidence.dir = filepath.Join(r.out, name)
		var selected []string
		switch {
		case w.Suite == "command":
			selected = plan.commands
		case len(fixtureCases) > 1:
			selected = fixtureCases
		}
		cmd, raw, err = r.command(w, evidence.dir, reps, selected)
	}
	r.runStageCommand(cmd, err, &evidence, w, phase, seed)
	evidence, raw = sharedKWinEvidence(evidence, kwinSharedRuns, kwinGroup, w, raw)
	r.loadStageEvidence(&evidence, raw, w, fixtureCases)
	return evidence
}

func (r runner) stageRow(w workload, phase string, reps, seed int, evidence runEvidence, gain, regress float64) comparison {
	row := comparison{Workload: w, Stage: phase, Seed: seed, Trials: reps, Evidence: evidence.dir,
		SingleBuild: r.singleBuild, Command: evidence.argv, RunnerError: evidence.runnerError, Issue: evidence.issue, Failed: evidence.failed, Host: evidence.host}
	if w.Suite == "sway" && evidence.runnerError != "" {
		if issue, failed := swayMissingIDPreflight(evidence.dir, w.Case); issue != "" {
			row.Issue, row.Failed = issue, failed
		}
	}
	if row.Issue == "" {
		row.measure(evidence.attempts, gain, regress)
		if r.sharedHost || r.maxCPUPressureDelta >= 0 {
			row.checkHostPairs(r.maxCPUPressureDelta)
			row.checkPeerHostPairs(r.maxCPUPressureDelta)
		}
	}
	return row
}

func (r runner) stage(cases []workload, phase string, reps int, gain, regress float64) []comparison {
	seed := 42
	if phase == "confirm" {
		seed = 43
	}
	plan := planStageFixtures(cases)
	runs := make(map[[2]string]runEvidence)
	kwinSharedRuns := make(map[string]runEvidence)
	rows := make([]comparison, 0, len(cases))
	for index, w := range cases {
		key, name, kwinGroup, fixtureCases := plan.route(w, phase, index)
		evidence, ready := runs[key]
		if !ready {
			evidence = r.stageEvidence(plan, kwinSharedRuns, w, name, kwinGroup, phase, fixtureCases, reps, seed)
			runs[key] = evidence
		}
		rows = append(rows, r.stageRow(w, phase, reps, seed, evidence, gain, regress))
	}
	return rows
}

func swayMissingIDPreflight(dir, workload string) (issue string, candidateFailed bool) {
	if workload != "window close --id" && !strings.HasPrefix(workload, "window activate --id") {
		return "", false
	}
	path := filepath.Join(dir, "sway", strings.ReplaceAll(workload, " ", "-")+"-missing-id.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var checks map[string]struct {
		Exit     *int `json:"exit"`
		Verified bool `json:"verified"`
	}
	if json.Unmarshal(data, &checks) == nil {
		reference, hasReference := checks["pf reference"]
		candidate := checks["pf"]
		if candidate.Verified && (!hasReference || reference.Verified) {
			return "", false
		}
		if reference.Verified && candidate.Exit != nil && *candidate.Exit >= 0 && !candidate.Verified {
			return "candidate failed missing-ID verification; see " + path, true
		}
	}
	return "missing-ID preflight stopped timing; see " + path, false
}

func kwinClosePreflight(dir string) (issue string, candidateFailed bool) {
	candidate, candidateErr := os.ReadFile(filepath.Join(dir, "close-missing-candidate.status"))
	reference, referenceErr := os.ReadFile(filepath.Join(dir, "close-missing-reference.status"))
	if candidateErr != nil || referenceErr != nil {
		return "", false
	}
	if strings.TrimSpace(string(reference)) == "verified" && strings.TrimSpace(string(candidate)) == "failed" {
		return "candidate failed KWin missing-ID verification", true
	}
	return "", false
}

func (r runner) command(w workload, path string, reps int, selected []string) (*exec.Cmd, string, error) {
	script := filepath.Join(r.repo, "benchmarks", "competitive")
	count := strconv.Itoa(reps)
	switch w.Suite {
	case "command":
		args := []string{filepath.Join(script, "commands.py"), "--binary", r.candidate, "--reference", r.reference,
			"--out", path, "--reps", count, "--operation-only", "--compact", "--record-failures"}
		if r.singleBuild {
			args = append(args, "--single-build")
		}
		for _, name := range selected {
			args = append(args, "--case", name)
		}
		return exec.Command("/usr/bin/python3", append(args, r.commandOptions...)...), filepath.Join(path, "trials.jsonl"), nil
	case "batch", "sway":
		args := []string{filepath.Join(script, "run.sh"), "--binary", r.candidate, "--reuse-executables",
			"--suite", w.Suite, "--reps", count, "--compact", "--out", path}
		if len(selected) > 1 {
			for _, name := range selected {
				args = append(args, "--case", name)
			}
		} else {
			args = append(args, "--case", w.Case)
		}
		if !r.singleBuild {
			args = append(args, "--reference", r.reference)
		}
		if w.Suite == "batch" && r.inputOnly {
			args = append(args, "--batch-input-only")
		}
		return exec.Command("bash", args...), filepath.Join(path, w.Suite, "attempts.jsonl"), nil
	case "kwin":
		if w.Case == "portal-cancel" {
			if r.singleBuild {
				return nil, "", errors.New("portal cancellation qualification requires the original baseline")
			}
			if err := os.Mkdir(path, 0700); err != nil {
				return nil, "", err
			}
			cmd := exec.Command("bash", filepath.Join(script, "qualification-portal.sh"), path, r.candidate, r.reference, count)
			return cmd, filepath.Join(path, "portal-cancel-attempts.jsonl"), nil
		}
		return r.kwinCommand(w.Case, script, path, count)
	default:
		return nil, "", fmt.Errorf("unknown suite %q", w.Suite)
	}
}

func (r runner) kwinDesktopMatrix(path string, reps int) (*exec.Cmd, error) {
	if err := os.Mkdir(path, 0700); err != nil {
		return nil, err
	}
	script := filepath.Join(r.repo, "benchmarks", "competitive", "kwin-fixture.sh")
	cmd := exec.Command("bash", script, path, "--desktop-matrix", r.kwin, r.candidate, r.reference, strconv.Itoa(reps), path)
	cmd.Env = append(os.Environ(), "KDE_SESSION_VERSION=6", "PF_KWIN_BENCH_PIPEWIRE=0")
	return cmd, nil
}

func (r runner) kwinWindowQueryMatrix(path string, reps int, cases []string) (*exec.Cmd, error) {
	if err := os.Mkdir(path, 0700); err != nil {
		return nil, err
	}
	script := filepath.Join(r.repo, "benchmarks", "competitive")
	args := make([]string, 0, 8+len(cases))
	args = append(args, filepath.Join(script, "kwin-fixture.sh"), path, "--window-query-matrix",
		filepath.Join(script, "kwin-window-fixture.sh"), r.kwin, r.candidate, r.reference, strconv.Itoa(reps))
	cmd := exec.Command("bash", append(args, cases...)...)
	cmd.Env = append(os.Environ(), "KDE_SESSION_VERSION=6", "PF_KWIN_BENCH_PIPEWIRE=0",
		"PF_KWIN_BENCH_INVENTORY_SCRIPT="+filepath.Join(script, "kwin-window-inventory.js"))
	return cmd, nil
}

func (r runner) kwinCommand(workload, script, path, count string) (*exec.Cmd, string, error) {
	args := []string{filepath.Join(script, "kwin-fixture.sh"), path}
	env := append(os.Environ(), "KDE_SESSION_VERSION=6", "PF_KWIN_BENCH_PIPEWIRE=0")
	switch workload {
	case "desktop-inventory", "desktop-switch":
		args = append(args, r.kwin, r.candidate, r.reference, count, path)
		if workload == "desktop-switch" {
			args = append(args, "switch")
		}
	case "active-window", "active-title", "window-geometry", "window-bounds", "window-list", "window-focus", "window-close", "window-close-dispatch":
		args = append(args, "bash", filepath.Join(script, "kwin-window-fixture.sh"), path, r.kwin, r.candidate, r.reference, count)
		env = append(env, "PF_KWIN_BENCH_WINDOW_CASE="+workload,
			"PF_KWIN_BENCH_INVENTORY_SCRIPT="+filepath.Join(script, "kwin-window-inventory.js"))
	default:
		return nil, "", fmt.Errorf("unknown KWin workload %q", workload)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		return nil, "", err
	}
	cmd := exec.Command("bash", args...)
	cmd.Env = env
	return cmd, filepath.Join(path, workload+"-attempts.jsonl"), nil
}

func runLogged(cmd *exec.Cmd, path string) error {
	log, err := os.Create(path)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = log, log
	return errors.Join(cmd.Run(), log.Close())
}

func (r runner) stageExecutable(src, dst string) error {
	// Managed runs already keep immutable copies in the artifact store.
	// External binaries still need independent snapshots of their contents.
	if r.artifacts != "" && filepath.Dir(src) == filepath.Clean(r.artifacts) {
		info, err := os.Lstat(src)
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() && info.Mode().Perm() == 0500 {
			return os.Link(src, dst)
		}
	}
	file, err := os.Open(src)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return fmt.Errorf("%s must be a regular executable", src)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, file)
	return errors.Join(err, out.Close())
}

func fileDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func retainArtifact(path, dir, digest string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := os.Chmod(path, 0500); err != nil {
		return err
	}
	blob := filepath.Join(dir, digest)
	if err := os.Link(path, blob); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Stat(blob)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0500 {
		return fmt.Errorf("invalid stored executable mode for %s", blob)
	}
	staged, err := os.Stat(path)
	if err != nil {
		return err
	}
	if os.SameFile(staged, info) {
		// The caller already hashed this inode through the run path.
		return nil
	}
	if actual, err := fileDigest(blob); err != nil || actual != digest {
		return fmt.Errorf("stored executable %s failed digest verification: %w", blob, errors.Join(err, errors.New("invalid artifact")))
	}
	pending := path + ".link"
	if err := os.Link(blob, pending); err != nil {
		return err
	}
	defer os.Remove(pending)
	return os.Rename(pending, path)
}

const swayKeyboardObserverSetting = "PF_SWAY_BENCH_KEYBOARD_OBSERVER"

func fixtureSettings(cases []workload) map[string]string {
	settings := make(map[string]string)
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		if name == "PF_BENCH_CANDIDATE_GOMAXPROCS" || strings.HasPrefix(name, "PF_KWIN_BENCH_") ||
			strings.HasPrefix(name, "PF_SWAY_BENCH_") {
			settings[name] = value
		}
	}
	delete(settings, swayKeyboardObserverSetting)
	if slices.ContainsFunc(cases, func(w workload) bool { return focusedFixtureGroup(w) == "sway-keyboard" }) {
		settings[swayKeyboardObserverSetting] = "event-offset-v1"
	}
	return settings
}

func saveReport(out string, result report) error {
	pending := filepath.Join(out, "decision.json.pending")
	file, err := os.OpenFile(pending, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := errors.Join(encoder.Encode(result), file.Close()); err != nil {
		return err
	}
	return os.Rename(pending, filepath.Join(out, "decision.json"))
}

func loadAttempts(path string) ([]attempt, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var attempts []attempt
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for line := 1; scanner.Scan(); line++ {
		var row attempt
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			return nil, fmt.Errorf("decode attempt %d: %w", line, err)
		}
		attempts = append(attempts, row)
	}
	return attempts, scanner.Err()
}

func attemptMatchesWorkload(attempt attempt, w workload) bool {
	if w.Suite == "command" && (attempt.Command != w.Case || (w.Variant != "" && attempt.Variant != w.Variant)) {
		return false
	}
	if usesFocusedFixture(w) && attempt.Test != "" && attempt.Test != w.Case {
		return false
	}
	return true
}

func validateObservation(tools map[string]*observations, attempt attempt, index, reps int) (string, *observations, int, error) {
	tool := attempt.Tool
	if attempt.Binary != "" {
		tool = attempt.Binary
	}
	if tool == "" || attempt.Iteration == nil || *attempt.Iteration < 0 || *attempt.Iteration > reps {
		return "", nil, 0, fmt.Errorf("missing tool or invalid iteration at attempt %d", index+1)
	}
	iteration := *attempt.Iteration
	series := tools[tool]
	if series == nil {
		series = &observations{Seen: make(map[int]bool), Times: make(map[int]float64), HostBefore: make(map[int]float64)}
		tools[tool] = series
	}
	if series.Seen[iteration] {
		return "", nil, 0, fmt.Errorf("duplicate attempt for %s iteration %d; select #VARIANT for a command with multiple scenarios", tool, iteration)
	}
	if attempt.Warmup != (iteration == 0) {
		return "", nil, 0, fmt.Errorf("invalid warmup for %s iteration %d", tool, iteration)
	}
	series.Seen[iteration] = true
	if p, ok := attempt.HostBefore["cpu"]; ok && p.Avg10 >= 0 && p.Avg10 <= 100 && !math.IsNaN(p.Avg10) {
		series.HostBefore[iteration] = p.Avg10
	}
	return tool, series, iteration, nil
}

func recordObservation(series *observations, attempt attempt, iteration int, metric string) bool {
	if attempt.Error != "" || (attempt.OK != nil && !*attempt.OK) {
		series.Errors++
		if attempt.FailurePhase == "setup" {
			series.SetupErrors++
		}
		return false
	}
	if attempt.Warmup {
		return false
	}
	elapsed := attempt.time(metric)
	if elapsed == nil || *elapsed <= 0 {
		series.Missing++
		return false
	}
	series.Times[iteration] = *elapsed
	return true
}

func summarizeObservation(series *observations, rss []int64, samples cpuSamples, reps int) {
	if len(rss) > 0 {
		slices.Sort(rss)
		n := len(rss)
		series.PeakRSS = &peakRSSSummary{
			Samples:   n,
			MedianKiB: (float64(rss[(n-1)/2]) + float64(rss[n/2])) / 2,
			P95KiB:    rss[(95*n+99)/100-1],
		}
	}
	if len(samples.user) > 0 {
		slices.Sort(samples.user)
		slices.Sort(samples.system)
		series.CPU = &cpuBreakdown{
			Samples:        len(samples.user),
			UserMedianMS:   median(samples.user),
			SystemMedianMS: median(samples.system),
		}
	}
	series.Samples = len(series.Times)
	values := make([]float64, 0, len(series.Times))
	for _, ms := range series.Times {
		values = append(values, ms)
	}
	slices.Sort(values)
	if len(values) > 0 {
		series.Median = median(values)
		series.P95 = values[(95*len(values)+99)/100-1]
	}
	if series.complete(reps) && len(values) >= 100 {
		series.P99 = values[(99*len(values)+99)/100-1]
	}
}

func readObservations(attempts []attempt, w workload, reps int) (map[string]*observations, error) {
	tools := make(map[string]*observations)
	breakdowns := make(map[string]cpuSamples)
	peakRSS := make(map[string][]int64)
	for index, attempt := range attempts {
		if !attemptMatchesWorkload(attempt, w) {
			continue
		}
		tool, series, iteration, err := validateObservation(tools, attempt, index, reps)
		if err != nil {
			return nil, err
		}
		if !recordObservation(series, attempt, iteration, w.Metric) {
			continue
		}
		if w.Metric == "cpu" {
			samples := breakdowns[tool]
			samples.add(attempt)
			breakdowns[tool] = samples
			rss := attempt.PeakRSSKiB
			if rss == nil {
				rss = attempt.Usage.PeakRSSKiB
			}
			if rss != nil && *rss > 0 {
				peakRSS[tool] = append(peakRSS[tool], *rss)
			}
		}
	}
	for tool, series := range tools {
		summarizeObservation(series, peakRSS[tool], breakdowns[tool], reps)
	}
	return tools, nil
}

const (
	unverifiedReference = "reference lacks complete verified measurements"
	unverifiedPeer      = "one or more peers lack complete verified measurements"
)

func (row *comparison) recordObservations(attempts []attempt) error {
	tools, err := readObservations(attempts, row.Workload, row.Trials)
	if err != nil {
		return err
	}
	row.Tools = tools
	rawReference := "pf reference"
	if row.Workload.Suite == "command" || row.Workload.Suite == "kwin" {
		rawReference = "reference"
	}
	if row.Workload.Suite != "command" {
		for _, tool := range []string{"pf", "pf run", "pf run --input-only"} {
			if candidate := row.Tools[tool]; candidate != nil {
				delete(row.Tools, tool)
				row.Tools["candidate"] = candidate
				break
			}
		}
	}
	if rawReference != "reference" && row.Tools[rawReference] != nil {
		row.Tools["reference"] = row.Tools[rawReference]
		delete(row.Tools, rawReference)
	}
	return nil
}

func (row *comparison) rankPeers() {
	row.FastestPeer = ""
	row.UnverifiedPeers = nil
	if !row.Workload.comparablePeerTiming() {
		return
	}
	for tool, series := range row.Tools {
		if tool == "candidate" || tool == "reference" {
			continue
		}
		if _, pressureMismatch := row.HostPeerPressure[tool]; pressureMismatch || !series.complete(row.Trials) {
			row.UnverifiedPeers = append(row.UnverifiedPeers, tool)
			continue
		}
		peer := row.Tools[row.FastestPeer]
		if peer == nil || series.Median < peer.Median || (series.Median == peer.Median && tool < row.FastestPeer) {
			row.FastestPeer = tool
		}
	}
	slices.Sort(row.UnverifiedPeers)
}

func (row *comparison) measure(attempts []attempt, gain, regress float64) {
	if err := row.recordObservations(attempts); err != nil {
		row.Issue = fmt.Sprintf("attempt evidence unavailable: %v", err)
		return
	}
	if row.RunnerError != "" && len(row.Tools) == 0 {
		row.Issue = "fixture runner failed before recording attempts; see its log"
		return
	}
	candidate, reference := row.Tools["candidate"], row.Tools["reference"]
	if row.SingleBuild && reference != nil {
		row.Issue = "single-build fixture unexpectedly timed a reference"
		return
	}
	if !row.SingleBuild && !reference.complete(row.Trials) {
		row.Issue = unverifiedReference
		return
	}
	row.rankPeers()
	if !candidate.complete(row.Trials) {
		row.markIncompleteCandidate(candidate)
		return
	}
	if row.RunnerError != "" {
		row.Issue = "fixture runner reported a failure; see its log"
		return
	}
	if row.SingleBuild {
		return
	}
	row.measurePairs(candidate, reference, gain, regress)
}

func (row *comparison) markIncompleteCandidate(candidate *observations) {

	switch {
	case candidate != nil && candidate.SetupErrors > 0:
		row.Issue = fmt.Sprintf("fixture setup failed in %d of %d candidate attempts", candidate.SetupErrors, len(candidate.Seen))
	case candidate != nil && len(candidate.Seen) == row.Trials+1 && candidate.Errors > 0:
		row.Issue, row.Failed = fmt.Sprintf("%d candidate attempts failed verification", candidate.Errors), true
	default:
		row.Issue = "candidate lacks complete verified measurements"
	}
}

func (row *comparison) measurePairs(candidate, reference *observations, gain, regress float64) {
	deltas := make([]float64, row.Trials)
	gains, losses, guards := 0, 0, 0
	for i := 1; i <= row.Trials; i++ {
		delta := 100 * (candidate.Times[i]/reference.Times[i] - 1)
		deltas[i-1] = delta
		if delta < -gain {
			gains++
		}
		if delta > regress {
			losses++
		}
		if delta < regress {
			guards++
		}
	}
	row.Pairs = len(deltas)
	slices.Sort(deltas)
	row.Delta, row.GainP, row.RegressionP, row.GuardP = median(deltas),
		signTail(row.Pairs, gains), signTail(row.Pairs, losses), signTail(row.Pairs, guards)
}

func median(sorted []float64) float64 {
	n := len(sorted)
	return (sorted[(n-1)/2] + sorted[n/2]) / 2
}

// signTail is the one-sided exact binomial probability under equal odds.
// Pairs at a decision threshold do not count as support for that decision.
func signTail(total, support int) float64 {
	term := math.Ldexp(1, -total)
	var sum float64
	for i := 0; i <= total; i++ {
		if i >= support {
			sum += term
		}
		term *= float64(total-i) / float64(i+1)
	}
	return min(1, sum)
}

func defects(rows []comparison) (bool, string) {
	for _, row := range rows {
		if row.Failed {
			return true, row.Workload.String() + " " + row.Issue
		}
	}
	for _, row := range rows {
		if row.Issue != "" {
			return false, row.Workload.String() + " " + row.Issue
		}
	}
	return false, ""
}

func regressionIndex(rows []comparison) int {
	proof := 0.05 / float64(len(rows))
	return slices.IndexFunc(rows, func(row comparison) bool { return row.RegressionP <= proof })
}

func decide(rows []comparison, gainCases selection) (string, string) {
	if failed, reason := defects(rows); failed {
		return "reject", reason
	} else if reason != "" {
		return "inconclusive", reason
	}
	if index := regressionIndex(rows); index >= 0 {
		return "reject", rows[index].Workload.String() + " exceeded the regression margin"
	}
	// Correct gain claims across the predeclared targets. Non-regression
	// must hold on every workload, so each guard uses the full 5% threshold.
	targets := len(gainCases)
	if targets == 0 {
		targets = len(rows)
	}
	proof := 0.05 / float64(targets)
	if !slices.ContainsFunc(rows, func(row comparison) bool {
		return gainCases.includes(row.Workload) && row.GainP <= proof
	}) {
		return "inconclusive", "confirmation did not establish a qualifying gain"
	}
	if index := slices.IndexFunc(rows, func(row comparison) bool { return row.GuardP > 0.05 }); index >= 0 {
		return "inconclusive", "confirmation could not rule out a regression in " + rows[index].Workload.String()
	}
	return "accept", "confirmed a gain with all selected workloads inside the regression margin"
}

func printComparison(row comparison) {
	if row.Issue != "" {
		fmt.Printf("%s %s | %s\n", row.Stage, row.Workload, row.Issue)
		return
	}
	candidate, reference := row.Tools["candidate"], row.Tools["reference"]
	if row.SingleBuild {
		fmt.Printf("%s %s | %.3f ms median | %d verified attempts", row.Stage, row.Workload, candidate.Median, candidate.Samples)
	} else {
		fmt.Printf("%s %s | candidate/reference %.3f/%.3f ms median | candidate time %+.1f%% paired | %d verified pairs",
			row.Stage, row.Workload, candidate.Median, reference.Median, row.Delta, row.Pairs)
	}
	if peer := row.Tools[row.FastestPeer]; peer != nil {
		fmt.Printf(" | %s %.3f ms", row.FastestPeer, peer.Median)
	}
	if len(row.UnverifiedPeers) != 0 {
		fmt.Printf(" | %d peers unverified", len(row.UnverifiedPeers))
	}
	fmt.Println()
}
