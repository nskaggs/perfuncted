//go:build integration && linux

package flatpaktest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Guard the release journey independently of a Git checkout; these examples
// are copied by users directly from the README.
func TestFlatpakReleaseInstructionsUseOnlyPublishedAssets(t *testing.T) {
	repo := mustRepoRoot(t)
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	readme := read("README.md")
	guide := read("docs/flatpak.md")
	release := read(".github/workflows/release.yml")
	if strings.Contains(release, ".github/release-notes") || !strings.Contains(release, "/repos/$GITHUB_REPOSITORY/releases/generate-notes") || !strings.Contains(release, "gh release edit \"$GITHUB_REF_NAME\"") {
		t.Fatal("release notes must use GitHub fallback without repository-local version files")
	}
	if !strings.Contains(release, "git for-each-ref --format='%(contents)'") || !strings.Contains(release, "git cat-file -t") {
		t.Fatal("release workflow must preserve curated annotated tag notes")
	}
	// The README is deliberately concise. The full invocation and filesystem
	// examples belong in the dedicated Flatpak guide, not on the landing page.
	for _, required := range []string{
		"flatpak install --user ./perfuncted.flatpak",
		"flatpak run io.github.nskaggs.perfuncted info",
		"(docs/flatpak.md)",
	} {
		if !strings.Contains(readme, required) {
			t.Errorf("README missing basic Flatpak entry point %q", required)
		}
	}
	for _, required := range []string{
		"flatpak install --user -y ./perfuncted.flatpak",
		"flatpak run io.github.nskaggs.perfuncted session check",
		"flatpak run io.github.nskaggs.perfuncted info",
		"flatpak run --filesystem=",
	} {
		if !strings.Contains(guide, required) {
			t.Errorf("Flatpak guide missing detailed first-run command %q", required)
		}
	}
	for _, target := range []struct{ name, doc string }{
		{"README", readme},
		{"Flatpak guide", guide},
	} {
		if strings.Contains(target.doc, "install -Dm755 scripts/pf-flatpak") ||
			strings.Contains(target.doc, "flatpak install --user -y ./dist/flatpak/perfuncted.flatpak") {
			t.Errorf("%s still requires an undeclared repository checkout", target.name)
		}
	}
	if strings.Contains(readme, `(docs/flatpak.md)\n`) {
		t.Fatal("README contains literal newline escapes instead of rendered paragraphs")
	}
	if !strings.Contains(release, "gh release upload") ||
		!strings.Contains(release, "\"$RUNNER_TEMP/perfuncted.flatpak\" --clobber") {
		t.Fatal("release workflow must publish exactly one verified Flatpak bundle")
	}
	for _, document := range []struct{ name, content string }{
		{"release workflow", release},
		{"README", readme},
		{"Flatpak guide", guide},
	} {
		if strings.Contains(document.content, "scripts/pf-flatpak ") ||
			strings.Contains(document.content, "install -Dm755 ./pf-flatpak") ||
			strings.Contains(document.content, "--host-dir-ro") {
			t.Errorf("%s refers to an obsolete launcher", document.name)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "scripts", "pf-flatpak")); !os.IsNotExist(err) {
		t.Fatalf("obsolete host launcher must not exist: %v", err)
	}
	flatpakCI := read(".github/workflows/flatpak.yml")
	const gate = "uses: ./.github/actions/verify-flatpak"
	acceptance := read(".github/actions/verify-flatpak/action.yml")
	for _, required := range []string{
		"PF_FLATPAK_EXPORT_BUNDLE: ${{ runner.temp }}/perfuncted.flatpak",
		"PF_FLATPAK_TEST_BUNDLE: ${{ runner.temp }}/perfuncted.flatpak",
		`PF_FLATPAK_REQUIRE_UPGRADE: "1"`,
		`PF_FLATPAK_WLROOTS_TEST: "1"`,
		"TestFlatpakPrebuiltWlrootsCapabilityAndEffects",
	} {
		if !strings.Contains(acceptance, required) {
			t.Errorf("shared Flatpak acceptance is missing %q", required)
		}
	}
	ciGate := strings.Index(flatpakCI, gate)
	ciUpload := strings.Index(flatpakCI, "path: ${{ runner.temp }}/perfuncted.flatpak")
	if ciGate < 0 || ciUpload <= ciGate {
		t.Fatal("Flatpak CI must validate the bundle before uploading that artifact")
	}
	releaseGate := strings.Index(release, gate)
	releasePublish := strings.Index(release, "      - name: Run GoReleaser")
	if releaseGate < 0 || releasePublish <= releaseGate {
		t.Fatal("release must pass installed Flatpak acceptance before publishing via GoReleaser")
	}
	if !strings.Contains(release, "      - name: Verify Flatpak bundle\n        if: ${{ steps.prerelease.outputs.prerelease != 'true' }}\n        "+gate) {
		t.Fatal("the shared release acceptance gate must run for stable releases")
	}
	if !strings.Contains(guide, "RemoteDesktop") ||
		!strings.Contains(guide, "attended") {
		t.Fatal("guide must distinguish actual Wayland consent testing from unattended capability probes")
	}
	if strings.Contains(release, "pf-flatpak-attended-check") {
		t.Fatal("attended desktop tests belong in the repository, not release downloads")
	}
}

func TestFlatpakAttendedScreenshotRequiresAttendedSession(t *testing.T) {
	script := filepath.Join(mustRepoRoot(t), "scripts", "pf-flatpak-attended-check")
	help := exec.Command("bash", script, "--help")
	out, err := help.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("capture")) || !bytes.Contains(out, []byte("capture-deny")) || !bytes.Contains(out, []byte("capture-cancel")) || !bytes.Contains(out, []byte("screenshot")) {
		t.Fatalf("attended screenshot mode is missing from help: %v %s", err, out)
	}
	cmd := exec.Command("bash", script, "capture")
	cmd.Stdin = bytes.NewBuffer(nil)
	cmd.Env = append(os.Environ(), "XDG_SESSION_TYPE=wayland", "WAYLAND_DISPLAY=wayland-test")
	out, err = cmd.CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("attended")) {
		t.Fatalf("screenshot consent check ran unattended: %v %s", err, out)
	}
}

func TestFlatpakAttendedValidatorRejectsUnattendedExecution(t *testing.T) {
	script := filepath.Join(mustRepoRoot(t), "scripts", "pf-flatpak-attended-check")
	help := exec.Command("bash", script, "--help")
	out, err := help.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("allow")) || !bytes.Contains(out, []byte("revoke")) {
		t.Fatalf("attended validator lacks usable help: %v %s", err, out)
	}
	// No TTY is provided here, regardless of the developer's own login.
	cmd := exec.Command("bash", script, "allow")
	cmd.Stdin = bytes.NewBuffer(nil)
	cmd.Env = append(os.Environ(), "XDG_SESSION_TYPE=wayland", "WAYLAND_DISPLAY=wayland-test")
	out, err = cmd.CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("attended")) {
		t.Fatalf("interactive-only portal validator ran without consent: %v %s", err, out)
	}
}
