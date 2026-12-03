//go:build integration && linux

package flatpaktest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFlatpakSourceSnapshotDoesNotCreateWorktreeOrTouchCheckoutBuildArtifacts(t *testing.T) {
	repo := mustRepoRoot(t)
	root := t.TempDir()
	source := filepath.Join(root, "source")
	worktrees := func() string {
		t.Helper()
		out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	before := worktrees()
	sentinel := filepath.Join(root, "unrelated-builddir", "keep.txt")
	if err := os.MkdirAll(filepath.Dir(sentinel), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	revision, err := flatpakSourceCommit(repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshotFlatpakSource(repo, source, revision); err != nil {
		t.Fatal(err)
	}
	if before != worktrees() {
		t.Fatal("snapshot changed registered Git worktrees")
	}
	if _, err := os.Stat(filepath.Join(source, ".git")); !os.IsNotExist(err) {
		t.Fatalf("snapshot must not be a Git worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(source, "io.github.nskaggs.perfuncted.yml")); err != nil {
		t.Fatalf("manifest absent from source snapshot: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(source, "flatpak", "build-info.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), revision) {
		t.Fatalf("snapshot metadata not stamped from checked-out revision: %q", raw)
	}
	raw, err = os.ReadFile(sentinel)
	if err != nil || string(raw) != "preserve" {
		t.Fatalf("unrelated build artifacts changed: %s %v", raw, err)
	}
}

func TestFlatpakSourceSnapshotStampsArchivedRevision(t *testing.T) {
	repo := mustRepoRoot(t)
	archived, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD^").Output()
	if err != nil {
		t.Fatal(err)
	}
	revision := strings.TrimSpace(string(archived))
	source := filepath.Join(t.TempDir(), "source")
	if err := snapshotFlatpakSource(repo, source, revision); err != nil {
		t.Fatal(err)
	}
	stamp, err := os.ReadFile(filepath.Join(source, "flatpak", "build-info.txt"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(stamp)), "\n")
	if len(lines) != 3 || lines[1] != revision {
		t.Fatalf("Flatpak source revision %s was stamped as %q", revision, stamp)
	}
}

func TestFlatpakSourceSnapshotReturnsAfterExtractorFails(t *testing.T) {
	const helperRoot = "PF_TEST_REJECTED_SNAPSHOT_ROOT"
	if root := os.Getenv(helperRoot); root != "" {
		err := snapshotFlatpakSource(mustRepoRoot(t), filepath.Join(root, "source"), "HEAD")
		if err == nil || !strings.Contains(err.Error(), "extract Git archive:") || !strings.Contains(err.Error(), "synthetic extraction failure") {
			t.Fatalf("snapshot failure = %v", err)
		}
		return
	}
	root := t.TempDir()
	// The extractor exits before consuming any of the much larger Git archive.
	if err := os.WriteFile(filepath.Join(root, "tar"), []byte("#!/bin/sh\necho 'synthetic extraction failure' >&2\nexit 47\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFlatpakSourceSnapshotReturnsAfterExtractorFails$")
	cmd.Env = append(os.Environ(), helperRoot+"="+root, "PATH="+root+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed extractor did not return normally: %v (context %v)\n%s", err, ctx.Err(), out)
	}
}
