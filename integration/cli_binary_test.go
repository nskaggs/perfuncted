//go:build integration

package integration_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Each test process shares an immutable executable, never a desktop or fixture.
// CI can provide the same verified candidate to its separate test processes.
var integrationCLI struct {
	once sync.Once
	path string
	dir  string
	err  error
}

func integrationCLIBinary(t testing.TB) string {
	t.Helper()
	integrationCLI.once.Do(func() {
		root, err := filepath.Abs("..")
		if err != nil {
			integrationCLI.err = fmt.Errorf("resolve integration repository: %w", err)
			return
		}
		if candidate := os.Getenv("PF_BINARY"); candidate != "" {
			if !filepath.IsAbs(candidate) {
				candidate = filepath.Join(root, candidate)
			}
			info, err := os.Stat(candidate)
			if err != nil {
				integrationCLI.err = fmt.Errorf("PF_BINARY %q: %w", candidate, err)
				return
			}
			if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
				integrationCLI.err = fmt.Errorf("PF_BINARY %q is not an executable regular file", candidate)
				return
			}
			integrationCLI.path = candidate
			return
		}
		dir, err := os.MkdirTemp("", "perfuncted-integration-cli-")
		if err != nil {
			integrationCLI.err = err
			return
		}
		integrationCLI.dir = dir
		integrationCLI.path = filepath.Join(dir, "pf")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		build := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", integrationCLI.path, "./cmd/pf")
		build.Dir = root
		build.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
		if output, err := build.CombinedOutput(); err != nil {
			integrationCLI.err = fmt.Errorf("build integration CLI: %w: %s", err, output)
		}
	})
	if integrationCLI.err != nil {
		t.Fatal(integrationCLI.err)
	}
	return integrationCLI.path
}

func cleanupIntegrationCLI() error {
	if integrationCLI.dir == "" {
		return nil
	}
	return os.RemoveAll(integrationCLI.dir)
}
