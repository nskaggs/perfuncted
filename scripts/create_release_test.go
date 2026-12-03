package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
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
