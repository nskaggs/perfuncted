package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseQualificationReceipt(t *testing.T) {
	const tag = "v2.3.0"
	commit := strings.Repeat("a", 40)
	names := []string{"checksums.txt", "perfuncted-attestation.json", "perfuncted-2.3.0.tar.gz", "perfuncted_2.3.0_linux_amd64.tar.gz", "perfuncted_2.3.0_linux_arm64.tar.gz"}
	for _, problem := range []string{"", "changed", "extra", "missing", "symlink", "wrong-tag", "wrong-commit"} {
		t.Run(problem, func(t *testing.T) {
			root := t.TempDir()
			assets, receipt := filepath.Join(root, "assets"), filepath.Join(root, "receipt")
			if err := os.Mkdir(assets, 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range names {
				if err := os.WriteFile(filepath.Join(assets, name), []byte(name), 0600); err != nil {
					t.Fatal(err)
				}
			}
			run := func(mode, version, sha string) error {
				cmd := exec.CommandContext(t.Context(), "bash", "release_qualification.sh", mode, version, sha, assets, receipt)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Logf("%s: %s", mode, out)
				}
				return err
			}
			if err := run("record", tag, commit); err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(assets, names[0])
			version, sha := tag, commit
			switch problem {
			case "changed":
				if err := os.WriteFile(name, []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
			case "extra":
				if err := os.WriteFile(filepath.Join(assets, "unexpected"), []byte("extra"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(assets, names[1]), name); err != nil {
					t.Fatal(err)
				}
			case "wrong-tag":
				version = "v2.3.1"
			case "wrong-commit":
				sha = strings.Repeat("b", 40)
			}
			if err := run("verify", version, sha); (err == nil) != (problem == "") {
				t.Fatalf("verification: %v", err)
			}
		})
	}
}

func TestReleaseWorkflowPreservesNotesAndQualification(t *testing.T) {
	data, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(data)
	for _, required := range []string{
		"git cat-file -t", "git for-each-ref --format='%(contents)'",
		"/repos/$GITHUB_REPOSITORY/releases/generate-notes",
		`gh release edit "$GITHUB_REF_NAME" --repo "$GITHUB_REPOSITORY" --notes "$NOTES"`,
	} {
		if !strings.Contains(workflow, required) {
			t.Errorf("missing release note handling %q", required)
		}
	}
	if strings.Contains(workflow, ".github/release-notes") {
		t.Error("release notes must come from the tag or GitHub")
	}
	for _, step := range []string{
		"uses: ./.github/actions/verify-kde",
		"name: Run GoReleaser",
		"bash scripts/release_qualification.sh record",
		"  publish:",
		"bash scripts/release_qualification.sh verify",
		`gh release edit "$RELEASE_TAG" --repo "$GITHUB_REPOSITORY" --draft=false`,
	} {
		_, after, ok := strings.Cut(workflow, step)
		if !ok {
			t.Fatalf("missing or out-of-order release step %q", step)
		}
		workflow = after
	}
}
