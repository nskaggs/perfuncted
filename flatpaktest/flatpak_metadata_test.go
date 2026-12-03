//go:build integration && linux

package flatpaktest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

func flatpakGit(repoRoot string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", repoRoot}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %v: %w: %s", args, err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func flatpakSourceCommit(repoRoot, revision string) (string, error) {
	commit, err := flatpakGit(repoRoot, "rev-parse", "--verify", "--end-of-options", revision+"^{commit}")
	if err != nil {
		return "", err
	}
	if !regexp.MustCompile("^[a-f0-9]{40}$").MatchString(commit) {
		return "", fmt.Errorf("untrusted Flatpak commit identity %q", commit)
	}
	return commit, nil
}

// writeFlatpakBuildInfo stamps the executable with the archived commit.
// A local manifest build without this optional file still produces a dev CLI.
func writeFlatpakBuildInfo(repoRoot, sourceRoot, commit string) error {
	date, err := flatpakGit(repoRoot, "show", "-s", "--date=iso-strict", "--format=%cd", commit)
	if err != nil {
		return err
	}
	if !regexp.MustCompile("^[0-9TZ:+-]+$").MatchString(date) {
		return fmt.Errorf("untrusted Flatpak commit date %q", date)
	}
	version := "dev-" + commit[:12]
	if tag, tagErr := flatpakGit(repoRoot, "describe", "--tags", "--exact-match", commit); tagErr == nil {
		if !regexp.MustCompile("^v[0-9]+[.][0-9]+[.][0-9]+$").MatchString(tag) {
			return fmt.Errorf("unsupported Flatpak release tag %q", tag)
		}
		version = tag
	}
	path := filepath.Join(sourceRoot, "flatpak", "build-info.txt")
	return os.WriteFile(path, []byte(version+"\n"+commit+"\n"+date+"\n"), 0o644)
}
