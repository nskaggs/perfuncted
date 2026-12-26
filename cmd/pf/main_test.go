package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestUpdateNoticeCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"--help"}, {"-h"}} {
		if enabled, repeat := updateNoticeCommand(args); !enabled || repeat {
			t.Errorf("expected a daily notice for %q", args)
		}
	}
	for _, args := range [][]string{{"version"}, {"info"}} {
		if enabled, repeat := updateNoticeCommand(args); !enabled || !repeat {
			t.Errorf("expected cached notices for %q", args)
		}
	}
	for _, args := range [][]string{
		{"info", "--json"}, {"info", "--help"}, {"update", "--check"},
		{"window", "list"}, {"click"}, {"__complete", "info"},
	} {
		if enabled, repeat := updateNoticeCommand(args); enabled || repeat {
			t.Errorf("unexpected update notice for %q", args)
		}
	}
}

// Exercise the same entrypoint main delegates to, without calling os.Exit.
// Help and unknown commands must not open a desktop session.
func TestPFEntrypointDistinguishesSuccessfulHelpAndUnsupportedCommand(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
		args []string
		want int
	}{
		{"normal help", context.Background(), []string{"--help"}, 0},
		{"nil context help", nil, []string{"--help"}, 0},
		{"unknown command", context.Background(), []string{"not-a-real-command"}, 1},
		{"invalid flag", context.Background(), []string{"--not-a-real-flag"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code := run(tc.ctx, tc.args); code != tc.want {
				t.Fatalf("cli %q exit status=%d want %d", tc.args, code, tc.want)
			}
		})
	}
}

// Exercise the actual entrypoint in a child process: main uses os.Exit,
// so invoking it in the parent test would terminate the entire test runner.
// Invalid CLI requests must produce a failure exit without opening a session.
func TestCLIMainRejectsUnknownCommandWithFailureExit(t *testing.T) {
	const childEnv = "PF_TEST_CLI_MAIN_EXIT"
	if os.Getenv(childEnv) == "1" {
		os.Args = []string{"pf", "no-such-perfuncted-command"}
		main()
		t.Fatal("CLI entrypoint returned instead of exiting")
	}
	args := []string{"-test.run=^TestCLIMainRejectsUnknownCommandWithFailureExit$"}
	if coverageDir := flag.Lookup("test.gocoverdir"); coverageDir != nil && coverageDir.Value.String() != "" {
		args = append(args, "-test.gocoverdir="+coverageDir.Value.String())
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), childEnv+"=1")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	ok := errors.As(err, &exit)
	if !ok || exit.ExitCode() != 1 {
		t.Fatalf("unknown CLI command exit error = %v, output = %q; want exit 1", err, output)
	}
	if !strings.Contains(string(output), "unknown command") || !strings.Contains(string(output), "no-such-perfuncted-command") {
		t.Fatalf("unknown command failure omitted diagnostics: %q", output)
	}
}

func TestVersionFastPathDoesNotReparseProcessArguments(t *testing.T) {
	oldArgs := os.Args
	os.Args = []string{"pf", "version"}
	t.Cleanup(func() { os.Args = oldArgs })

	stdout, stderr, code := captureRunIO(t, []string{"version"}, defaultOpenPFFactory)
	if code != 0 || stderr != "" || !strings.HasPrefix(stdout, "pf ") {
		t.Fatalf("version: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestVersionFastPathReportsOutputFailureOnce(t *testing.T) {
	badOut, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer badOut.Close()
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer errRead.Close()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = badOut, errWrite
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()

	code := runWithFactory(context.Background(), []string{"version"}, defaultOpenPFFactory)
	if err := errWrite.Close(); err != nil {
		t.Fatal(err)
	}
	message, err := io.ReadAll(errRead)
	if err != nil {
		t.Fatal(err)
	}
	if code != 1 || strings.Count(string(message), "\n") != 1 || strings.Contains(string(message), "Usage:") {
		t.Fatalf("version failure: code=%d stderr=%q", code, message)
	}
}

func TestVersionFlagAndArgumentFormsKeepRootSemantics(t *testing.T) {
	for _, tc := range []struct {
		name, wantOutput string
		args             []string
		wantCode         int
	}{
		{name: "help", args: []string{"version", "--help"}, wantOutput: "Usage:", wantCode: 0},
		{name: "root JSON unsupported", args: []string{"--json", "version"}, wantOutput: "unknown flag: --json", wantCode: 1},
		{name: "extra argument", args: []string{"version", "extra"}, wantOutput: "unknown command \"extra\"", wantCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := captureRunIO(t, tc.args, defaultOpenPFFactory)
			if code != tc.wantCode {
				t.Fatalf("args=%q: code=%d stdout=%q stderr=%q", tc.args, code, stdout, stderr)
			}
			output := stdout + stderr
			if !strings.Contains(output, tc.wantOutput) {
				t.Fatalf("args=%q: output=%q lacks %q", tc.args, output, tc.wantOutput)
			}
		})
	}
}

func TestScopedCommandTreePreservesGroupHelp(t *testing.T) {
	for _, group := range []string{
		"input", "key", "move", "click", "drag", "scroll", "cursor", "type", "paste",
		"screen", "screenshot", "wait", "window", "clipboard", "find", "output", "a11y", "a11y find",
		"desktop", "session", "workflow", "run", "launch", "info",
	} {
		t.Run(group, func(t *testing.T) {
			for _, suffix := range []string{"", " --help", " -h"} {
				args := strings.Fields(group + suffix)
				if got := fallbackCommandGroup(args); got != group {
					t.Fatalf("%q selected group %q", args, got)
				}
			}
			var full, scoped bytes.Buffer
			a := newRootCmd(defaultOpenPFFactory)
			b := newRootCmdForGroup(defaultOpenPFFactory, group)
			a.SetOut(&full)
			a.SetErr(&full)
			a.SetArgs(strings.Fields(group + " --help"))
			b.SetOut(&scoped)
			b.SetErr(&scoped)
			b.SetArgs(strings.Fields(group + " --help"))
			if err := a.Execute(); err != nil {
				t.Fatal(err)
			}
			if err := b.Execute(); err != nil {
				t.Fatal(err)
			}
			if full.String() != scoped.String() {
				t.Fatalf("scoped help differs for %s", group)
			}
		})
	}
}

func TestExactScreenPoints(t *testing.T) {
	for _, tc := range []struct {
		line string
		json bool
	}{
		{"screen pixels --points 2,3;4,5", false},
		{"screen pixels --points 2,3;4,5 --json", true},
		{"screen pixels --json --points 2,3;4,5", true},
	} {
		raw, asJSON, exact := exactScreenPoints(strings.Fields(tc.line))
		if !exact || raw != "2,3;4,5" || asJSON != tc.json {
			t.Errorf("%s: got %q json=%t exact=%t", tc.line, raw, asJSON, exact)
		}
	}
	for _, line := range []string{
		"screen pixels --all", "screen pixels --points --help", "screen pixels --points",
		"screen pixels --points 1,2 --all", "screen pixels --points 1,2 --trace-actions",
		"screen pixels --points 1,2 extra", "screen pixels --points 1,2 --points 3,4",
		"screen pixels --json --points -1,2", "screen hash --points 1,2",
	} {
		if _, _, exact := exactScreenPoints(strings.Fields(line)); exact {
			t.Errorf("%s must use command parser", line)
		}
	}
}
