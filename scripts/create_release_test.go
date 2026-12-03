package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestReleaseBuilderUsesOnlyRequestedPublishedRevision(t *testing.T) {
	const revision = "0123456789012345678901234567890123456789"
	for _, published := range []bool{true, false} {
		name := "published"
		if !published {
			name = "missing remote branch"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeExecutable := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
					t.Fatal(err)
				}
			}
			writeExecutable("git", `#!/bin/sh
set -eu
if [ "$1" = -C ]; then shift 2; fi
printf '%s\n' "$*" >> "$PF_TEST_GIT_LOG"
case "$*" in
  'rev-parse --show-toplevel') printf '%s\n' "$PF_TEST_ROOT";;
  'check-ref-format refs/heads/release') ;;
  'ls-remote --exit-code origin refs/heads/release')
    [ "$PF_TEST_PUBLISHED" = 1 ] || exit 2
    printf '%s\trefs/heads/release\n' "$PF_TEST_REVISION";;
  "fetch --no-tags origin $PF_TEST_REVISION") ;;
  "archive $PF_TEST_REVISION")
    tar -c -C "$PF_TEST_ROOT" published-marker;;
  *) exit 91;;
esac
`)
			writeExecutable("go", `#!/bin/sh
set -eu
[ "$GOWORK" = off ]
[ -f published-marker ] && [ ! -e .git ]
printf 'build\n' > "$PF_TEST_ROOT/build-receipt"
`)
			writeExecutable("gh", "#!/bin/sh\nexit 92\n")
			if err := os.WriteFile(filepath.Join(dir, "published-marker"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			exposed := "0"
			if published {
				exposed = "1"
			}
			gitLog := filepath.Join(dir, "git.log")
			cmd := exec.CommandContext(t.Context(), "bash", "create_release.sh", "--branch", "release")
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "PF_TEST_ROOT="+dir,
				"PF_TEST_PUBLISHED="+exposed, "PF_TEST_GIT_LOG="+gitLog, "PF_TEST_REVISION="+revision)
			output, err := cmd.CombinedOutput()
			transcript, readErr := os.ReadFile(gitLog)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.Contains(string(transcript), "worktree") || strings.Contains(string(transcript), "fetch --all") {
				t.Fatalf("used an unrelated checkout or ref: %s", transcript)
			}
			_, built := os.Stat(filepath.Join(dir, "build-receipt"))
			if published && (err != nil || built != nil || !strings.Contains(string(output), revision)) {
				t.Fatalf("release build failed: %v, receipt=%v\n%s\n%s", err, built, output, transcript)
			}
			if !published && (err == nil || !os.IsNotExist(built) || !strings.Contains(string(output), "resolve published branch")) {
				t.Fatalf("missing branch did not fail before build: %v, receipt=%v\n%s\n%s", err, built, output, transcript)
			}
		})
	}
}

func TestReleaseBuilderChecksRemoteTagBeforePublication(t *testing.T) {
	const revision = "0123456789012345678901234567890123456789"
	const oldRevision = "abcdef0123456789abcdef0123456789abcdef01"
	const annotatedTag = "23456789abcdef0123456789abcdef0123456789"
	for _, tc := range []struct {
		name        string
		tag         string
		wantFailure string
		changes     bool
		origin      string
		replace     bool
	}{
		{name: "lightweight mismatch", tag: oldRevision + "\trefs/tags/v2.9.0\n", wantFailure: "tag v2.9.0 points to " + oldRevision},
		{name: "annotated mismatch", tag: annotatedTag + "\trefs/tags/v2.9.0\n" + oldRevision + "\trefs/tags/v2.9.0^{}\n", wantFailure: "tag v2.9.0 points to " + oldRevision},
		{name: "annotated match", tag: annotatedTag + "\trefs/tags/v2.9.0\n" + revision + "\trefs/tags/v2.9.0^{}\n"},
		{name: "new tag"},
		{name: "HTTPS origin", origin: "https://github.com/example/project/"},
		{name: "replace on SSH origin", origin: "ssh://git@github.com/example/project.git", replace: true},
		{name: "local origin", origin: "/some/local/repo", wantFailure: "Cannot determine GitHub release repository"},
		{name: "tag appears during build", changes: true, wantFailure: "tag v2.9.0 points to " + oldRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, script := range map[string]string{
				"git": `#!/bin/sh
set -eu
if [ "$1" = -C ]; then shift 2; fi
case "$*" in
  'rev-parse --show-toplevel') printf '%s\n' "$PF_TEST_ROOT";;
  'remote get-url origin') printf '%s\n' "$PF_TEST_ORIGIN";;
  'check-ref-format '*) ;;
  'ls-remote --exit-code origin refs/heads/main') printf '%s\trefs/heads/main\n' "$PF_TEST_REVISION";;
  'ls-remote origin refs/tags/v2.9.0 refs/tags/v2.9.0^{}')
    if [ "$PF_TEST_CHANGES" = 1 ] && [ -f "$PF_TEST_ROOT/built" ]; then
      printf '%s\trefs/tags/v2.9.0\n' "$PF_TEST_OLD_REVISION"
    else
      printf '%s' "$PF_TEST_TAG"
    fi;;
  "fetch --no-tags origin $PF_TEST_REVISION") ;;
  "archive $PF_TEST_REVISION") tar -c -C "$PF_TEST_ROOT" git;;
  *) printf 'git %s\n' "$*" >> "$PF_TEST_MUTATIONS"; exit 91;;
esac
`,
				"go": "#!/bin/sh\ntouch \"$PF_TEST_ROOT/built\"\n",
				"gh": `#!/bin/sh
set -eu
case "$*" in
  'release delete --yes v2.9.0 --repo github.com/example/project') printf 'delete\n' >> "$PF_TEST_MUTATIONS";;
  'release view v2.9.0 --repo github.com/example/project') test "$PF_TEST_REPLACE" = true;;
  'release view v2.9.0 --json url -q .url --repo github.com/example/project') printf 'synthetic-release\n';;
  'release create v2.9.0 '*' --repo github.com/example/project')
    test "$5" = "--target"
    test "$6" = "$PF_TEST_REVISION"
    printf 'publish\n' >> "$PF_TEST_MUTATIONS";;
  *) printf 'wrong repository from %s\n' "$GH_REPO" >> "$PF_TEST_MUTATIONS"; exit 92;;
esac
`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			mutations := filepath.Join(dir, "mutations")
			cmd := exec.CommandContext(t.Context(), "bash", "create_release.sh", "--replace", "v2.9.0")
			changes := "0"
			if tc.changes {
				changes = "1"
			}
			origin := tc.origin
			if origin == "" {
				origin = "git@github.com:example/project.git"
			}
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "PF_TEST_ROOT="+dir,
				"PF_TEST_TAG="+tc.tag, "PF_TEST_REVISION="+revision, "PF_TEST_OLD_REVISION="+oldRevision,
				"PF_TEST_CHANGES="+changes, "PF_TEST_MUTATIONS="+mutations, "PF_TEST_ORIGIN="+origin,
				"PF_TEST_REPLACE="+strconv.FormatBool(tc.replace), "GH_REPO=github.com/example/unrelated")
			output, err := cmd.CombinedOutput()
			transcript, mutationErr := os.ReadFile(mutations)
			if tc.wantFailure == "" {
				want := "publish\n"
				if tc.replace {
					want = "delete\n" + want
				}
				if err != nil || mutationErr != nil || string(transcript) != want || !strings.Contains(string(output), "Release created: synthetic-release") {
					t.Fatalf("expected publication: %v, %v, %s\n%s", err, mutationErr, transcript, output)
				}
				return
			}
			if err == nil || !strings.Contains(string(output), tc.wantFailure) {
				t.Fatalf("invalid release was not rejected: %v\n%s", err, output)
			}
			if !os.IsNotExist(mutationErr) {
				t.Fatalf("release builder invoked publication after validation failure: %v %s", mutationErr, transcript)
			}
		})
	}
}
