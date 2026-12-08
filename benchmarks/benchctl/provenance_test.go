package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func makeTool(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyToolContractTracksOptionalAvailability(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"bash", "python3", "git", "go", "timeout", "dbus-daemon", "Xwayland", "xrandr", "xmessage", "xprop", "tesseract"} {
		makeTool(t, filepath.Join(dir, name), "#!/bin/sh\nexit 0\n")
	}
	paths, err := legacyToolPaths(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dbus-daemon", "Xwayland", "xrandr", "xmessage", "xprop", "tesseract"} {
		if paths[name] != filepath.Join(dir, name) {
			t.Fatalf("%s not pinned: %q", name, paths[name])
		}
	}
	if value, ok := paths["wmctrl"]; !ok || value != "" {
		t.Fatalf("missing optional dependency not recorded: %q, %v", value, ok)
	}
	t.Setenv("PATH", os.Getenv("PATH"))
	for _, setting := range os.Environ() {
		name, value, _ := strings.Cut(setting, "=")
		if strings.HasPrefix(name, "GO") || name == "CGO_ENABLED" {
			t.Setenv(name, value)
		}
	}
	t.Setenv("PF_BENCHCTL_PINNED_TOOLS", "")
	prev, prevJSON := tools, toolsJSON
	t.Cleanup(func() { tools, toolsJSON = prev, prevJSON })
	raw, err := json.Marshal(toolContract{Paths: paths, Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := loadTools(string(raw)); err != nil {
		t.Fatal(err)
	}
	if err := verifyLegacyTools(); err != nil {
		t.Fatal(err)
	}
	makeTool(t, filepath.Join(dir, "wmctrl"), "#!/bin/sh\nexit 0\n")
	if err := verifyLegacyTools(); err == nil || !strings.Contains(err.Error(), "wmctrl") {
		t.Fatalf("optional tool appearance not rejected: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "wmctrl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "xprop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "xmessage"), filepath.Join(dir, "xprop")); err != nil {
		t.Fatal(err)
	}
	if err := verifyLegacyTools(); err == nil || !strings.Contains(err.Error(), "xprop") {
		t.Fatalf("indirect tool replacement not rejected: %v", err)
	}
}

func TestGoContractPinsSelectedCompilerAndFreezesBuild(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "selected")
	goPath := filepath.Join(root, "bin", "go")
	makeTool(t, goPath, "#!/bin/sh\nexit 0\n")
	for _, name := range []string{"VERSION", "go.env"} {
		makeTool(t, filepath.Join(root, name), "test\n")
	}
	// Derive the platform directory from the running tool, as the resolver does.
	toolDir := filepath.Join(root, "pkg", "tool", runtime.GOOS+"_"+runtime.GOARCH)
	for _, name := range []string{"compile", "link", "asm", "vet"} {
		makeTool(t, filepath.Join(toolDir, name), "test\n")
	}
	launcher := filepath.Join(dir, "go")
	makeTool(t, launcher, "#!/bin/sh\nprintf '%s\\n' '"+root+"'\n")
	g, err := resolveGoContract(context.Background(), dir, launcher)
	if err != nil {
		t.Fatal(err)
	}
	if g.Path != goPath {
		t.Fatalf("selected toolchain not used: %s", g.Path)
	}
	for _, path := range []string{goPath, filepath.Join(toolDir, "compile"), filepath.Join(toolDir, "link"), filepath.Join(toolDir, "asm"), filepath.Join(root, "go.env")} {
		if !slices.Contains(g.Pins, path) {
			t.Fatalf("missing toolchain pin %s", path)
		}
	}
	t.Setenv("GOTOOLCHAIN", "auto")
	t.Setenv("GOFLAGS", "-tags=unexpected")
	t.Setenv("GOEXPERIMENT", "unexpected")
	build := g.build("/usr/bin/env", "build", "-o", "{output}", "./cmd/pf")
	for _, arg := range []string{"-i", "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly", "GOEXPERIMENT=", goPath} {
		if !slices.Contains(build, arg) {
			t.Fatalf("missing frozen setting %s: %v", arg, build)
		}
	}
	if slices.Contains(build, "GOFLAGS=-tags=unexpected") || slices.Contains(build, "GOTOOLCHAIN=auto") {
		t.Fatalf("caller settings leaked: %v", build)
	}
}
