//go:build integration && linux

package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/window"
)

// The actual release executable, independent clipboard clients, a real editor
// and the disk file form separate verification boundaries on every display.
func TestReleaseCLIWorkflowMatrix(t *testing.T) {
	s := mustSuite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	binary := integrationCLIBinary(t)
	run := func(stdin string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = s.rt.EnvList()
		cmd.Stdin = strings.NewReader(stdin)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("pf %v: %v: %s", args, err, stderr.String())
		}
		return out
	}
	t.Run("native-diagnostics", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "docs")
		run("", "docs", "--dir", dir)
		if root, err := os.ReadFile(filepath.Join(dir, "pf.md")); err != nil || !bytes.Contains(root, []byte("pf")) {
			t.Fatalf("generated command reference missing or invalid: %v", err)
		}
		if check := run("", "session", "check"); !bytes.Contains(check, []byte("XDG_RUNTIME_DIR")) {
			t.Fatalf("session diagnostics missing: %s", check)
		}
		var report struct {
			Compositor   string
			Probes       map[string][]probe.Result
			Capabilities map[string]struct {
				Supported  bool
				Operations []string
			}
		}
		if err := json.Unmarshal(run("", "info", "--json"), &report); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"screen", "input", "windows"} {
			if !report.Capabilities[name].Supported {
				t.Errorf("missing %s capability on %s: %+v", name, s.mode, report)
			}
		}
		if !slices.Contains(report.Capabilities["input"].Operations, "type-literal") {
			t.Errorf("input on %s omits literal typing: %+v", s.mode, report.Capabilities["input"])
		}
		if s.mode == displayHeadlessX11 || s.mode == displayNestedX11 {
			if strings.Contains(strings.ToLower(report.Compositor), "wayland") {
				t.Fatalf("X11 reported as %s", report.Compositor)
			}
			for _, surface := range []string{"screen", "window"} {
				if got := report.Probes[surface]; !slices.ContainsFunc(got, func(result probe.Result) bool {
					return result.Name == "x11" && result.Available && result.Selected
				}) {
					t.Errorf("X11 %s probe did not select the working backend: %+v", surface, got)
				}
			}
		}
		plain := run("", "info")
		for _, name := range []string{"Environment", "Capabilities", "input", "screen"} {
			if !bytes.Contains(plain, []byte(name)) {
				t.Errorf("info missing %q: %s", name, plain)
			}
		}
		var outputs []output.Info
		if err := json.Unmarshal(run("", "output", "list", "--json"), &outputs); err != nil || len(outputs) != 1 {
			t.Fatalf("expected one native output: %+v, %v", outputs, err)
		}
		w, h, err := s.pf.Screen().WithContext(ctx).Resolution()
		if err != nil || w <= 0 || h <= 0 || outputs[0].Geometry.W != w || outputs[0].Geometry.H != h {
			t.Fatalf("native resolution %dx%d (%v) disagrees with output %+v", w, h, err, outputs)
		}
		if got := strings.TrimSpace(string(run("", "screen", "resolution"))); got != fmt.Sprintf("%dx%d", w, h) {
			t.Fatalf("resolution %q, want %dx%d", got, w, h)
		}
	})
	t.Run("launch", func(t *testing.T) { certifyReleaseLaunch(ctx, t, s, binary) })
	t.Run("native-clipboard-interoperability", func(t *testing.T) {
		read, write := []string{"wl-paste", "--no-newline"}, []string{"wl-copy"}
		if s.mode == displayHeadlessX11 || s.mode == displayNestedX11 {
			read, write = []string{"xclip", "-selection", "clipboard", "-out"}, []string{"xclip", "-selection", "clipboard", "-in"}
		}
		native := func(value string, args []string) []byte {
			t.Helper()
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Env = s.rt.EnvList()
			cmd.Stdin = strings.NewReader(value)
			// The clipboard owner can outlive its launching process, so don't
			// let a background owner inherit an unread command output pipe.
			if len(args) == len(write) && args[0] == write[0] && args[len(args)-1] == write[len(write)-1] {
				cmd.Stdout = os.Stderr
				cmd.Stderr = os.Stderr
				if err := cmd.Run(); err != nil {
					t.Fatal(err)
				}
				return nil
			}
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("native clipboard: %v", err)
			}
			return out
		}
		for _, value := range []string{"  tabs\tand spaces  ", "line one\nline two\n", "café 世界 🦀 e\u0301", strings.Repeat("data 世界 ", 600)} {
			run("", "clipboard", "set", value)
			if got := string(native("", read)); got != value {
				t.Fatalf("native reader differs: got %d bytes want %d", len(got), len(value))
			}
			other := "native:" + value
			native(other, write)
			if got := string(run("", "clipboard", "get")); got != other {
				t.Fatalf("CLI reader differs: got %d bytes want %d", len(got), len(other))
			}
		}
	})
	t.Run("go-and-controlled-script-save-real-document", func(t *testing.T) {
		doc := filepath.Join(t.TempDir(), "release-"+rand.Text()[:12]+".txt")
		if err := os.WriteFile(doc, nil, 0600); err != nil {
			t.Fatal(err)
		}
		app := appSpec{name: "featherpad", launch: []string{"featherpad"}, winMatch: filepath.Base(doc), saveFile: doc}
		cmd, err := launchApp(s.rt, app, app.extraEnvFor(s.mode)...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { terminateCmd(cmd, 5*time.Second) })
		target, err := s.pf.Windows().WithContext(ctx).Wait(window.Match{TitleContains: app.winMatch}, perfuncted.WaitEvery(100*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		info, err := target.WithContext(ctx).Info()
		if err != nil {
			t.Fatal(err)
		}
		// The Go convenience facade and the separately built script runner
		// operate on the same document; only exact file contents certify success.
		if err := s.pf.WithContext(ctx).Window(info.Title).Do(perfuncted.Type("GoPrefix")); err != nil {
			t.Fatal(err)
		}
		// Exercise standalone literal typing before the editor's save-time
		// newline normalization can move the caret to a new line.
		run("", "type", "{enter}", "--id", target.ID().String())
		outPath := filepath.Join(t.TempDir(), "captured.png")
		script := filepath.Join(t.TempDir(), "workflow.pf")
		lines := []string{"window select " + app.winMatch, "window activate", "type Script\\ ", "type Suffix", "key {ctrl+s}", "screenshot --rect 10,20,42,44 --out " + outPath}
		if err := os.WriteFile(script, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		id := "release-" + rand.Text()[:16]
		// Register cleanup before the first workflow command, including failures.
		path := filepath.Join(fmt.Sprintf("/tmp/pf-workflows-%d", os.Geteuid()), id)
		t.Cleanup(func() {
			if err := os.RemoveAll(path); err != nil {
				t.Error(err)
			}
		})
		run("", "run", script, "--workflow-id", id)
		type workflowStatus struct {
			ID                string `json:"id"`
			State             string `json:"state"`
			LastCompletedStep int    `json:"last_completed_step"`
			CurrentStep       int    `json:"current_step"`
			CurrentStepPhase  string `json:"current_step_phase"`
		}
		var status workflowStatus
		if err := json.Unmarshal(run("", "workflow", "status", id, "--json"), &status); err != nil || status.ID != id || status.State != "completed" || status.LastCompletedStep != len(lines) {
			t.Fatalf("terminal workflow receipt: %+v, %v", status, err)
		}
		want := "GoPrefix{enter}Script Suffix"
		got, err := waitForFileContains(ctx, doc, want, 10*time.Second)
		if err != nil || strings.TrimSuffix(got, "\n") != want {
			actual, _ := os.ReadFile(doc)
			t.Fatalf("independent document contents %q (raw=%q): %v", got, actual, err)
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil || img.Bounds() != image.Rect(0, 0, 32, 24) {
			t.Fatalf("script PNG: %v", err)
		}
		stream := run("screenshot --rect 10,20,42,44 --out -\n", "run", "-")
		streamed, err := png.Decode(bytes.NewReader(stream))
		if err != nil || streamed.Bounds() != img.Bounds() {
			t.Fatalf("script PNG on stdout: %v", err)
		}
		// A second controlled run with the same ID exercises stale-terminal
		// recovery and must publish a new step count rather than replay history.
		if err := os.WriteFile(script, []byte("screen hash --rect 10,20,42,44\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(run("", "run", script, "--workflow-id", id))); len(got) != 10 || !strings.HasPrefix(got, "0x") {
			t.Fatalf("script hash: %q", got)
		}
		if err := json.Unmarshal(run("", "workflow", "status", id, "--json"), &status); err != nil || status.State != "completed" || status.LastCompletedStep != 1 {
			t.Fatalf("reused workflow: %+v, %v", status, err)
		}
		t.Run("window-capture-cli-provenance", func(t *testing.T) {
			certifyReleaseWindowCapture(t, ctx, s, binary, target)
		})
		// The failure must not execute any subsequent command or publish its
		// output. The terminal receipt must attest the last completed step.
		forbidden := filepath.Join(t.TempDir(), "must-not-exist.png")
		for _, invalid := range []string{"invalid-release-command", "type 'unterminated"} {
			lines = []string{"screen hash --rect 10,20,42,44", invalid, "screenshot --rect 10,20,42,44 --out " + forbidden}
			if err := os.WriteFile(script, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			failedRun := exec.CommandContext(ctx, binary, "run", script, "--workflow-id", id)
			failedRun.Env = s.rt.EnvList()
			if out, err := failedRun.CombinedOutput(); err == nil {
				t.Fatalf("invalid script succeeded: %s", out)
			}
			var failed workflowStatus
			if err := json.Unmarshal(run("", "workflow", "status", id, "--json"), &failed); err != nil || failed.State != "failed" || failed.LastCompletedStep != 1 || failed.CurrentStep != 2 || failed.CurrentStepPhase != "failed" {
				t.Fatalf("failed receipt: %+v, %v", failed, err)
			}
			if _, err := os.Stat(forbidden); !os.IsNotExist(err) {
				t.Fatalf("script continued after failure: %v", err)
			}
		}
		data, err = os.ReadFile(doc)
		if err != nil || strings.TrimSuffix(string(data), "\n") != want {
			t.Fatalf("document unexpectedly changed: %q, %v", data, err)
		}
		t.Run("window-cli-lifecycle", func(t *testing.T) { certifyReleaseWindowLifecycle(t, ctx, s, binary, target) })
	})
}
