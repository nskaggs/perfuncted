package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type legacyRow struct {
	Binary       string
	Command      string
	Variant      *string
	Iteration    int
	Warmup       bool
	OK           bool
	Error        string
	FailurePhase string   `json:"failure_phase"`
	Duration     *float64 `json:"duration_ms"`
	CPU          *float64 `json:"cpu_ms"`
	Verified     *float64 `json:"verified_ms"`
	Observed     *float64 `json:"observed_ms"`
}

//nolint:gocyclo // Isolated desktop fixtures and Go benchmarks retain distinct input contracts.
func legacy(ctx context.Context, bin, workload string) error {
	if err := verifyLegacyTools(); err != nil {
		return failure("setup", err)
	}
	family, name, found := strings.Cut(workload, ":")
	if found && (family == "batch" || family == "sway") {
		return focusedLegacy(ctx, bin, family, name)
	}
	if err := verifyTool(ctx, "pf", bin); err != nil {
		return failure("setup", err)
	}
	if found && family == "command" {
		workload = name
	}
	if label := os.Getenv("BENCHCTL_TOOL"); label != "" && label != "pf" && label != "reference" {
		return failure("setup", errors.New("legacy command fixture only measures Perfuncted binaries"))
	}
	name, variant, explicit := strings.Cut(workload, "#")
	dir := os.Getenv("BENCHCTL_EVIDENCE_DIR")
	if !filepath.IsAbs(dir) || strings.TrimSpace(name) == "" {
		return failure("setup", errors.New("missing evidence directory or workload"))
	}
	out := filepath.Join(dir, "command")
	cmd := exec.CommandContext(ctx, toolPath("python3"), "benchmarks/competitive/commands.py", "--binary", bin, "--single-build", "--out", out, "--reps", "1", "--operation-only", "--compact", "--record-failures", "--case", workload)
	log, e := os.Create(filepath.Join(dir, "fixture.log"))
	if e != nil {
		return failure("setup", e)
	}
	cmd.Stdout = log
	cmd.Stderr = log
	e = cmd.Run()
	_ = log.Close()
	if e != nil {
		return failure("setup", fmt.Errorf("legacy fixture: %w", e))
	}
	f, e := os.Open(filepath.Join(out, "trials.jsonl"))
	if e != nil {
		return failure("setup", e)
	}
	defer f.Close()
	var rows []legacyRow
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		var r legacyRow
		if e = json.Unmarshal(sc.Bytes(), &r); e != nil {
			return failure("setup", e)
		}
		if r.Binary != "candidate" || r.Command != name {
			continue
		}
		if explicit && (r.Variant == nil || *r.Variant != variant) {
			continue
		}
		rows = append(rows, r)
	}
	if e = sc.Err(); e != nil {
		return failure("setup", e)
	}
	if len(rows) != 2 {
		return failure("setup", fmt.Errorf("expected one warmup and one measured row, got %d; select an exact variant", len(rows)))
	}
	var measured *legacyRow
	warmups := 0
	for i := range rows {
		r := &rows[i]
		if !r.OK {
			kind := "verification"
			if r.FailurePhase == "setup" {
				kind = "setup"
			}
			return failure(kind, errors.New(r.Error))
		}
		if r.Warmup && r.Iteration == 0 {
			warmups++
			continue
		}
		if r.Warmup || r.Iteration != 1 || measured != nil {
			return failure("setup", errors.New("unexpected trial identity"))
		}
		measured = r
	}
	if warmups != 1 || measured == nil || measured.Duration == nil || *measured.Duration <= 0 {
		return failure("setup", errors.New("missing verified duration"))
	}
	d := map[string]float64{}
	for k, v := range map[string]*float64{"command_cpu_ms": measured.CPU, "verified_ms": measured.Verified, "observed_ms": measured.Observed} {
		if v != nil {
			d[k] = *v
		}
	}
	return emit(receipt{OK: true, Value: measured.Duration, Diagnostics: d})
}

type focusedRow struct {
	Tool         string
	Test         string
	Iteration    int
	Warmup       bool
	Error        json.RawMessage
	FailurePhase string   `json:"failure_phase"`
	Duration     *float64 `json:"command_ms"`
	CPU          *float64 `json:"cpu_ms"`
	Verified     *float64 `json:"verified_ms"`
	Observed     *float64 `json:"observed_ms"`
}

func swayPeer(name string) string {
	switch name {
	case "window activate --id", "window activate --id already focused", "window activate --id 25 clients",
		"window close --id", "window geometry 25 clients", "window list 25 clients",
		"active window title", "active window title 25 clients", "move pointer", "move + click",
		"output list", "output list 2 scaled displays", "output list 2 fractional displays":
		return "swaymsg"
	case "clipboard read", "clipboard read primary", "clipboard read large":
		return "wl-paste"
	case "full PNG 1280x720", "full PNG 3840x2160":
		return "grim"
	default:
		return ""
	}
}

//nolint:gocyclo // Peer validation, fixture execution and receipt decoding fail independently.
func focusedLegacy(ctx context.Context, bin, family, name string) error {
	dir := os.Getenv("BENCHCTL_EVIDENCE_DIR")
	if !filepath.IsAbs(dir) || strings.TrimSpace(name) == "" {
		return failure("setup", errors.New("missing evidence directory or workload"))
	}
	label := os.Getenv("BENCHCTL_TOOL")
	primary := label == "" || label == "pf" || label == "reference"
	fixtureBin, rowTool, searchPath := bin, "pf", tools.Path
	var referenceArgs []string
	swayScreen := "false"
	if primary {
		if err := verifyTool(ctx, "pf", bin); err != nil {
			return failure("setup", err)
		}
		if family == "sway" && tools.FixturePF != "" {
			// Keep setup fixed as the champion changes. The recipe runs its
			// setup with --binary and accepts another command via --reference.
			fixtureBin, rowTool = tools.FixturePF, "pf reference"
			referenceArgs = []string{"--reference", bin}
			swayScreen = "true"
		}
	} else {
		if family != "sway" || tools.FixturePF == "" || swayPeer(name) != label {
			return failure("setup", fmt.Errorf("no verified %s comparison for %s:%s", label, family, name))
		}
		if err := verifyPinnedPeer(label, bin); err != nil {
			return failure("setup", err)
		}
		// The recipe resolves peer commands by name. Put only the authenticated
		// retained binary on its search path, including for the timed invocation.
		peerDir := filepath.Join(dir, "peer")
		if err := os.Mkdir(peerDir, 0700); err != nil {
			return failure("setup", err)
		}
		if err := os.Symlink(bin, filepath.Join(peerDir, label)); err != nil {
			return failure("setup", err)
		}
		fixtureBin, rowTool, searchPath = tools.FixturePF, label, peerDir+":"+tools.Path
	}
	out := filepath.Join(dir, "focused")
	fixtureArgs := [...]string{"benchmarks/competitive/run.sh", "--binary", fixtureBin, "--suite", family, "--case", name, "--reps", "1", "--compact", "--reuse-executables", "--out", out}
	args := make([]string, 0, len(fixtureArgs)+len(referenceArgs))
	args = append(args, fixtureArgs[:]...)
	args = append(args, referenceArgs...)
	cmd := exec.CommandContext(ctx, toolPath("bash"), args...)
	cmd.Env = append(cmd.Environ(), "PATH="+searchPath, "PF_SWAY_BENCH_SCREEN="+swayScreen)
	log, e := os.Create(filepath.Join(dir, "fixture.log"))
	if e != nil {
		return failure("setup", e)
	}
	cmd.Stdout = log
	cmd.Stderr = log
	e = cmd.Run()
	_ = log.Close()
	if e != nil {
		return failure("setup", fmt.Errorf("focused fixture: %w", e))
	}
	file, e := os.Open(filepath.Join(out, family, "attempts.jsonl"))
	if e != nil {
		return failure("setup", e)
	}
	defer file.Close()
	var rows []focusedRow
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		var r focusedRow
		if e = json.Unmarshal(sc.Bytes(), &r); e != nil {
			return failure("setup", e)
		}
		if r.Tool == rowTool && r.Test == name {
			rows = append(rows, r)
		}
	}
	if e = sc.Err(); e != nil {
		return failure("setup", e)
	}
	if len(rows) != 2 {
		return failure("setup", fmt.Errorf("expected one warmup and one measured %s row, got %d", rowTool, len(rows)))
	}
	var measured *focusedRow
	warmups := 0
	for i := range rows {
		r := &rows[i]
		if len(r.Error) == 0 {
			return failure("setup", errors.New("missing explicit outcome"))
		}
		if string(r.Error) != "null" && string(r.Error) != "\"\"" {
			kind := "verification"
			if r.FailurePhase == "setup" {
				kind = "setup"
			}
			return failure(kind, fmt.Errorf("fixture trial: %s", r.Error))
		}
		if r.Warmup && r.Iteration == 0 {
			warmups++
			continue
		}
		if r.Warmup || r.Iteration != 1 || measured != nil {
			return failure("setup", errors.New("unexpected trial identity"))
		}
		measured = r
	}
	if warmups != 1 || measured == nil || measured.Duration == nil || *measured.Duration <= 0 || measured.Verified == nil || *measured.Verified <= 0 {
		return failure("setup", errors.New("missing verified measurement"))
	}
	d := map[string]float64{"verified_ms": *measured.Verified}
	for k, v := range map[string]*float64{"command_cpu_ms": measured.CPU, "observed_ms": measured.Observed} {
		if v != nil {
			d[k] = *v
		}
	}
	return emit(receipt{OK: true, Value: measured.Duration, Diagnostics: d})
}
