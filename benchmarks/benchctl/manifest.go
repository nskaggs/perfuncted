package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func resolvedTool(name string) (string, error) {
	p, e := exec.LookPath(name)
	if e != nil {
		return "", e
	}
	return filepath.EvalSymlinks(p)
}

//nolint:gocyclo // The profiles pin different tools, source inputs and fixture contracts.
func manifest(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New("manifest MODE REPO [CASES...]")
	}
	mode, repo := args[0], args[1]
	cases := args[2:]
	if !filepath.IsAbs(repo) {
		return errors.New("repository must be absolute")
	}
	self, e := os.Executable()
	if e != nil {
		return e
	}
	goPath, e := resolvedTool("go")
	if e != nil {
		return e
	}
	envPath, e := resolvedTool("env")
	if e != nil {
		return e
	}
	goBuild, e := resolveGoContract(ctx, repo, goPath)
	if e != nil {
		return e
	}
	sources := []string{"go.mod", "go.sum", "cmd", "internal", "accessibility", "clipboard", "find", "input", "output", "poll", "screen", "transport", "window", "pftest", "configs", "third_party"}
	entries, e := os.ReadDir(repo)
	if e != nil {
		return e
	}
	for _, ent := range entries {
		if !ent.IsDir() && strings.HasSuffix(ent.Name(), ".go") {
			sources = append(sources, ent.Name())
		}
	}
	pins := append([]string{envPath, filepath.Join(repo, "benchmarks/benchctl/main.go"), filepath.Join(repo, "benchmarks/benchctl/legacy.go"), filepath.Join(repo, "benchmarks/benchctl/manifest.go"), filepath.Join(repo, "benchmarks/benchctl/tools.go"), filepath.Join(repo, "benchmarks/benchctl/provenance.go")}, goBuild.Pins...)
	c := map[string]any{"cwd": repo, "build": goBuild.build(envPath, "build", "-trimpath", "-ldflags=-s -w", "-o", "{output}", "./cmd/pf"), "source_paths": sources, "screen": 3, "confirm": 11, "timeout_seconds": 35, "regression_percent": 5}
	var workloads []map[string]any
	toolPaths := map[string]string{}
	var fixturePF string
	switch mode {
	case "desktop":
		allowed := []string{"active-title", "window-find", "window-find-substring", "window-find-ambiguous", "window-list", "pointer-query", "pointer-move"}
		pins = append(pins, filepath.Join(repo, "benchmarks/benchctl/wait.go"), filepath.Join(repo, "benchmarks/benchctl/click.go"))
		pins = append(pins, filepath.Join(repo, "benchmarks/benchctl/keyboard.go"))
		if len(cases) == 0 {
			cases = allowed
		}
		extra := []string{"window-wait-appear", "pointer-click", "pointer-scroll", "pointer-scroll-batch", "pointer-drag", "keyboard-key", "keyboard-type", "clipboard-paste"}
		for _, w := range cases {
			if !slices.Contains(allowed, w) && !slices.Contains(extra, w) {
				return fmt.Errorf("unknown desktop case %q", w)
			}
			workloads = append(workloads, map[string]any{"name": w, "unit": "ms", "gain": true})
		}
		c["command"] = []string{self, "sample"}
		c["fixture_command"] = []string{self, "hook"}
		c["resource_locks"] = []string{"desktop"}
		required := []string{"Xvfb", "openbox", "xdotool", "systemctl", "systemd-run"}
		if slices.Contains(cases, "clipboard-paste") {
			required = append(required, "xclip", "python3")
			pins = append(pins, filepath.Join(repo, "benchmarks/competitive/recipes/fixture-reset.py"))
		}
		pins = append(pins, filepath.Join(repo, "benchmarks/benchctl/paste.go"))
		for _, t := range required {
			p, resolveErr := resolvedTool(t)
			if resolveErr != nil {
				return resolveErr
			}
			pins = append(pins, p)
			toolPaths[t] = p
		}
	case "legacy", "sway":
		if mode == "sway" {
			if len(cases) < 2 || !filepath.IsAbs(cases[0]) {
				return errors.New("sway profile requires a fixture Perfuncted executable and at least one case")
			}
			fixturePF, cases = cases[0], cases[1:]
			if err := verifyTool(ctx, "pf", fixturePF); err != nil {
				return err
			}
			pins = append(pins, fixturePF)
		}
		if len(cases) == 0 {
			return errors.New("provide exact command:, batch: or sway: cases")
		}
		for _, w := range cases {
			if mode == "sway" {
				if swayPeer(w) == "" {
					return fmt.Errorf("no verified Sway peer for %q", w)
				}
				w = "sway:" + w
			}
			f, n, ok := strings.Cut(w, ":")
			if !ok || n == "" || !slices.Contains([]string{"command", "batch", "sway"}, f) {
				return fmt.Errorf("invalid focused case %q", w)
			}
			workloads = append(workloads, map[string]any{"name": w, "unit": "ms", "gain": true})
		}
		c["command"] = []string{self, "legacy"}
		c["resource_locks"] = []string{"desktop"}
		cmd := exec.CommandContext(ctx, "git", "-C", repo, "ls-files", "-z", "--", "benchmarks/competitive")
		out, outputErr := cmd.Output()
		if outputErr != nil {
			return outputErr
		}
		for _, p := range strings.Split(string(out), "\x00") {
			if filepath.Ext(p) == ".md" || filepath.Base(p) == "README.txt" {
				continue
			}
			if p != "" && !strings.Contains(p, "/iterate/") {
				pins = append(pins, filepath.Join(repo, p))
			}
		}
	case "go":
		if len(cases) != 4 {
			return errors.New("go profile requires PACKAGE BENCHMARK VERIFY_TEST ITERATIONS")
		}
		pkg, bench, test := cases[0], cases[1], cases[2]
		n, parseErr := strconv.Atoi(cases[3])
		if parseErr != nil || n < 1 {
			return errors.New("invalid iterations")
		}
		cmd := goBuild.command(ctx, "list", "-f", "{{.Dir}}", pkg)
		cmd.Dir = repo
		out, outputErr := cmd.Output()
		if outputErr != nil {
			return outputErr
		}
		dir := strings.TrimSpace(string(out))
		rel, relErr := filepath.Rel(repo, dir)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return errors.New("benchmark package outside repository")
		}
		tests, globErr := filepath.Glob(filepath.Join(dir, "*_test.go"))
		if globErr != nil || len(tests) == 0 {
			return errors.New("benchmark package has no tests")
		}
		pins = append(pins, tests...)
		td := filepath.Join(dir, "testdata")
		if _, statErr := os.Stat(td); statErr == nil {
			if walkErr := filepath.WalkDir(td, func(p string, d os.DirEntry, e error) error {
				if e != nil {
					return e
				}
				if d.Type().IsRegular() {
					pins = append(pins, p)
				}
				return nil
			}); walkErr != nil {
				return walkErr
			}
		}
		c["build"] = goBuild.build(envPath, "test", "-c", "-o", "{output}", pkg)
		c["go_benchmarks"] = map[string]any{"go": map[string]any{"benchmark": bench, "iterations": n, "cpu": 1, "verify": []string{test}}}
		workloads = []map[string]any{
			{"name": "time", "group": "go", "go_metric": "ns/op", "unit": "ns/op", "gain": true},
			{"name": "bytes", "group": "go", "go_metric": "B/op", "unit": "B/op", "mode": "absolute", "margin": 0},
			{"name": "allocations", "group": "go", "go_metric": "allocs/op", "unit": "allocs/op", "mode": "absolute", "margin": 0},
		}
	default:
		return errors.New("mode must be desktop, legacy, sway or go")
	}
	if mode != "go" {
		contract := toolContract{Paths: toolPaths, Path: os.Getenv("PATH"), FixturePF: fixturePF}
		if mode == "legacy" || mode == "sway" {
			contract.Path = filepath.Dir(goBuild.Path) + ":/usr/bin:/bin"
			contract.Paths, e = legacyToolPaths(contract.Path)
			if e != nil {
				return e
			}
			contract.GoEnv = goBuild.Env
			for _, p := range contract.Paths {
				if p != "" {
					pins = append(pins, p)
				}
			}
			python, e := filepath.EvalSymlinks("/usr/bin/python3")
			if e != nil || python != contract.Paths["python3"] {
				return errors.New("fixture Python differs from pinned distro Python")
			}
		}
		raw, e := json.Marshal(contract)
		if e != nil {
			return e
		}
		for _, key := range []string{"command", "fixture_command"} {
			if a, ok := c[key].([]string); ok {
				c[key] = append([]string{a[0], "tools", string(raw)}, a[1:]...)
			}
		}
	}
	slices.Sort(pins)
	pins = slices.Compact(pins)
	c["pin_files"] = pins
	c["workloads"] = workloads
	return json.NewEncoder(os.Stdout).Encode(c)
}
