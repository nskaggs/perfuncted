package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Keep the dependency contract in one place. These cover commands launched
// by the command, batch and Sway fixtures, their shell setup, and optional
// capability probes. Missing tools are part of the contract too.
var legacyExecutables = strings.Fields(
	"bash sh env python3 git go timeout date uname lscpu dpkg-query sha256sum cut grep ln cp mkdir dirname realpath readlink mktemp rm cat sed awk sort head tail tee sleep tr tar stat find " +
		"Xvfb openbox xdotool import convert xclip xsel wmctrl xprop xmessage xrandr xwininfo Xwayland xauth xkbcomp xset xdpyinfo " +
		"sway swaymsg wtype grim wl-copy wl-paste dbus-daemon dbus-launch dbus-run-session tesseract systemctl systemd-run pkill killall gio",
)

type goContract struct {
	Path string
	Env  []string
	Pins []string
}

// Resolve automatic toolchain selection only at initialization, then invoke
// that exact toolchain with a clean, explicit build environment thereafter.
//
//nolint:gocyclo // Each toolchain identity check rejects missing or changed build inputs.
func resolveGoContract(ctx context.Context, repo, launcher string) (goContract, error) {
	cmd := exec.CommandContext(ctx, launcher, "env", "GOROOT")
	cmd.Dir = repo
	out, err := cmd.Output()
	if err != nil {
		return goContract{}, fmt.Errorf("resolve effective Go toolchain: %w", err)
	}
	root, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	if err != nil || !filepath.IsAbs(root) {
		return goContract{}, errors.New("invalid effective GOROOT")
	}
	goPath, err := filepath.EvalSymlinks(filepath.Join(root, "bin", "go"))
	if err != nil {
		return goContract{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return goContract{}, errors.New("invalid build HOME")
	}
	path := filepath.Join(root, "bin") + ":/usr/bin:/bin"
	g := goContract{
		Path: goPath,
		Env: []string{
			"HOME=" + home, "PATH=" + path, "LC_ALL=C",
			"GOROOT=" + root, "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off",
			"GOFLAGS=-mod=readonly", "CGO_ENABLED=0", "GOEXPERIMENT=",
			"GOOS=" + runtime.GOOS, "GOARCH=" + runtime.GOARCH,
			"GOPATH=" + filepath.Join(home, "go"),
			"GOMODCACHE=" + filepath.Join(home, "go", "pkg", "mod"),
			"GOCACHE=" + filepath.Join(home, ".cache", "go-build"),
		},
		Pins: []string{goPath},
	}
	if runtime.GOARCH == "amd64" {
		g.Env = append(g.Env, "GOAMD64=v1")
	}
	for _, name := range []string{"VERSION", "go.env"} {
		p := filepath.Join(root, name)
		if _, statErr := os.Stat(p); statErr != nil {
			return goContract{}, statErr
		}
		g.Pins = append(g.Pins, p)
	}
	toolDir := filepath.Join(root, "pkg", "tool", runtime.GOOS+"_"+runtime.GOARCH)
	entries, err := os.ReadDir(toolDir)
	if err != nil {
		return goContract{}, err
	}
	for _, entry := range entries {
		p, err := filepath.EvalSymlinks(filepath.Join(toolDir, entry.Name()))
		if err != nil {
			return goContract{}, err
		}
		info, err := os.Stat(p)
		if err != nil {
			return goContract{}, err
		}
		if info.Mode().IsRegular() {
			g.Pins = append(g.Pins, p)
		}
	}
	for _, name := range []string{"compile", "link", "asm"} {
		if _, err := os.Stat(filepath.Join(toolDir, name)); err != nil {
			return goContract{}, err
		}
	}
	return g, nil
}

func (g goContract) build(envPath string, args ...string) []string {
	out := append([]string{envPath, "-i"}, g.Env...)
	out = append(out, g.Path)
	return append(out, args...)
}

func (g goContract) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, g.Path, args...)
	cmd.Env = append([]string(nil), g.Env...)
	return cmd
}

func legacyToolPaths(path string) (map[string]string, error) {
	// Resolve with the same PATH the fixture will receive, not the caller's
	// interactive PATH. Restore it even if a required dependency is absent.
	old, had := os.LookupEnv("PATH")
	if err := os.Setenv("PATH", path); err != nil {
		return nil, err
	}
	defer func() {
		if had {
			_ = os.Setenv("PATH", old)
		} else {
			_ = os.Unsetenv("PATH")
		}
	}()
	paths := make(map[string]string, len(legacyExecutables))
	for _, name := range legacyExecutables {
		p, err := resolvedTool(name)
		if err != nil {
			if !errors.Is(err, exec.ErrNotFound) {
				return nil, err
			}
			p = ""
		}
		paths[name] = p
	}
	for _, name := range []string{"bash", "python3", "git", "go", "timeout"} {
		if paths[name] == "" {
			return nil, fmt.Errorf("missing required fixture tool %s", name)
		}
	}
	return paths, nil
}
