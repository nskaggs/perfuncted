package executil

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestExecUtilDefaults(t *testing.T) {
	if LookPath == nil {
		t.Fatal("LookPath is nil")
	}
	if CommandContext == nil {
		t.Fatal("CommandContext is nil")
	}

	cmd := CommandContext(context.Background(), "echo", "test")
	if cmd == nil {
		t.Fatal("CommandContext returned nil cmd")
	}
}

func TestLookPathSearchOrder(t *testing.T) {
	early, late := t.TempDir(), t.TempDir()
	t.Chdir(early)
	first := filepath.Join(early, "helper")
	if err := os.WriteFile(first, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(late, "helper"), nil, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(early, "directory"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("helper", filepath.Join(early, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0600, 0700} {
		if err := os.Chmod(first, mode); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{early + ":" + late, early + "/missing:" + early, ".:" + late, ":" + late, ""} {
			t.Setenv("PATH", path)
			for _, name := range []string{"helper", "alias", "directory", "missing", "./helper"} {
				want, wantErr := exec.LookPath(name)
				got, err := LookPath(name)
				if got != want || (err == nil) != (wantErr == nil) ||
					errors.Is(err, exec.ErrDot) != errors.Is(wantErr, exec.ErrDot) ||
					errors.Is(err, exec.ErrNotFound) != errors.Is(wantErr, exec.ErrNotFound) {
					t.Fatalf("PATH=%q name=%q: got %q, %v; want %q, %v", path, name, got, err, want, wantErr)
				}
			}
		}
	}
}
