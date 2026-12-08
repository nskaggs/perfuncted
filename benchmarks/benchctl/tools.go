package main

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type toolContract struct {
	Paths     map[string]string
	Path      string
	GoEnv     []string
	FixturePF string `json:",omitempty"`
}

var tools toolContract
var toolsJSON string

func loadTools(raw string) error {
	var c toolContract
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return err
	}
	for name, p := range c.Paths {
		if name == "" || (p != "" && !filepath.IsAbs(p)) {
			return fmt.Errorf("invalid tool contract: %s", name)
		}
	}
	if c.FixturePF != "" && !filepath.IsAbs(c.FixturePF) {
		return errors.New("fixture Perfuncted executable must be absolute")
	}
	tools = c
	toolsJSON = raw
	return nil
}
func toolPath(name string) string {
	if p := tools.Paths[name]; p != "" {
		return p
	}
	// A missing pin cannot silently fall back to PATH.
	return "/nonexistent/pf-benchctl-unpinned/" + name
}

//nolint:gocyclo // Path resolution and the clean Go environment are checked independently.
func verifyLegacyTools() error {
	if tools.Path == "" {
		return errors.New("missing legacy tool PATH contract")
	}
	if err := os.Setenv("PATH", tools.Path); err != nil {
		return err
	}
	for name, want := range tools.Paths {
		got, err := resolvedTool(name)
		if want == "" && errors.Is(err, exec.ErrNotFound) {
			continue
		}
		if err != nil || got != want {
			return fmt.Errorf("legacy tool resolution changed: %s", name)
		}
	}
	for _, setting := range os.Environ() {
		name, _, _ := strings.Cut(setting, "=")
		if strings.HasPrefix(name, "GO") || name == "CGO_ENABLED" {
			_ = os.Unsetenv(name)
		}
	}
	for _, setting := range tools.GoEnv {
		name, value, ok := strings.Cut(setting, "=")
		if !ok {
			return errors.New("invalid pinned Go environment")
		}
		if strings.HasPrefix(name, "GO") || name == "CGO_ENABLED" {
			if err := os.Setenv(name, value); err != nil {
				return err
			}
		}
	}
	_ = os.Setenv("PF_BENCHCTL_PINNED_TOOLS", "1")
	return nil
}
func fileSHA(path string) ([32]byte, error) {
	var result [32]byte
	f, e := os.Open(path)
	if e != nil {
		return result, e
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return result, e
	}
	copy(result[:], h.Sum(nil))
	return result, nil
}

func verifyPinnedPeer(label, bin string) error {
	got, err := fileSHA(bin)
	if err != nil {
		return err
	}
	want, err := fileSHA(toolPath(label))
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s artifact does not match pinned executable", label)
	}
	return nil
}

func verifyTool(ctx context.Context, label, bin string) error {
	switch label {
	case "pf":
		info, e := buildinfo.ReadFile(bin)
		if e != nil || info.Path != "github.com/nskaggs/perfuncted/v2/cmd/pf" || info.Main.Path != "github.com/nskaggs/perfuncted/v2" {
			return errors.New("artifact is not a Perfuncted executable")
		}
	case "xdotool":
		if err := verifyPinnedPeer("xdotool", bin); err != nil {
			return err
		}
		// The unsupported contract is specific to this authenticated version.
		out, e := exec.CommandContext(ctx, bin, "--version").Output()
		if e != nil || strings.TrimSpace(string(out)) != "xdotool version 3.20160805.1" {
			return errors.New("xdotool version has no verified capability contract")
		}
	default:
		return fmt.Errorf("unknown tool protocol: %s", label)
	}
	return nil
}
