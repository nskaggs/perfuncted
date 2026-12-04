package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/window"
	"github.com/spf13/cobra"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// An empty rectangle is the Screenshotter API sentinel for full-screen grab.
// Explicit --rect arguments must not silently turn a zero-area crop into a
// full-screen capture or normalize backwards coordinates into a different crop.
func TestExplicitCLIRectangleRejectsEmptyAndReversedBounds(t *testing.T) {
	for _, bad := range []string{
		"1,1,1,1", "5,7,5,9", "5,7,8,7", "8,7,5,9", "5,9,8,7",
	} {
		t.Run(bad, func(t *testing.T) {
			got, err := parseRect(bad)
			if err == nil {
				t.Fatalf("explicit invalid crop %q accepted as %v (empty may request full-screen)", bad, got)
			}
		})
	}
	got, err := parseRect("1, 2, 3, 4")
	if err != nil || got != image.Rect(1, 2, 3, 4) {
		t.Fatalf("valid crop became %v, %v", got, err)
	}
}

func TestInvalidExplicitScreenCropRejectedBeforeOpeningSession(t *testing.T) {
	for _, args := range [][]string{
		{"screen", "grab", "--rect", "1,1,1,1", "--out", filepath.Join(t.TempDir(), "private.png")},
		{"screen", "hash", "--rect", "8,7,5,9"},
		{"screen", "grab-region", "--rect", "1,1,1,1", "--out", "-"},
	} {
		opened := false
		_, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				opened = true
				return nil, errors.New("unwanted capture session")
			}
		})
		if code == 0 || opened || !strings.Contains(stderr, "--rect requires") {
			t.Fatalf("invalid crop opened session: args=%v code=%d opened=%t stderr=%q", args, code, opened, stderr)
		}
	}
}

func TestGrabDestinationPreservesNativePathButStreamsInFlatpak(t *testing.T) {
	for _, tc := range []struct {
		path    string
		flatpak bool
		want    string
	}{
		{"", false, "/tmp/pf-grab.png"},
		{"", true, "-"},
		{"-", false, "-"},
		{"-", true, "-"},
		{"/shared/screenshot.png", true, "/shared/screenshot.png"},
		{"relative.png", false, "relative.png"},
	} {
		if got := grabDestination(tc.path, tc.flatpak); got != tc.want {
			t.Errorf("destination(%q,%t)=%q want %q", tc.path, tc.flatpak, got, tc.want)
		}
	}
}

func TestGrabExplicitStdoutIsOnlyPNGAndUsesCapturedPixels(t *testing.T) {
	frame := image.NewRGBA(image.Rect(0, 0, 3, 2))
	frame.SetRGBA(1, 1, color.RGBA{R: 13, G: 27, B: 49, A: 255})
	screen := &pftest.Screenshotter{GrabFunc: func(context.Context, image.Rectangle) (image.Image, error) { return frame, nil }}
	cmd := screenCmd(func(context.Context) (*perfuncted.Session, error) { return pftest.New(screen, nil, nil, nil), nil })
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"grab", "--rect", "0,0,3,2", "--out", "-"})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("binary screenshot wrote diagnostic noise: %q", stderr.String())
	}
	img, err := png.Decode(bytes.NewReader(stdout.Bytes()))
	if err != nil {
		t.Fatalf("invalid stdout PNG: %v", err)
	}
	if img.Bounds().Dx() != 3 || img.Bounds().Dy() != 2 {
		t.Fatalf("screenshot dimensions: %v", img.Bounds())
	}
	got := color.RGBAModel.Convert(img.At(1, 1)).(color.RGBA) //nolint:errcheck // Color model guarantees RGBA
	if got != (color.RGBA{R: 13, G: 27, B: 49, A: 255}) {
		t.Fatalf("screenshot pixel changed: %+v", got)
	}
}

func TestScreenBinaryCommandsRejectTerminalBeforeCapture(t *testing.T) {
	tty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no private pseudo-terminal: %v", err)
	}
	defer tty.Close()
	for _, args := range [][]string{{"grab", "--out", "-"}, {"grab-region"}, {"get-all-pixels"}} {
		t.Run(args[0], func(t *testing.T) {
			cmd := screenCmd(func(context.Context) (*perfuncted.Session, error) {
				t.Fatal("screen session opened for terminal output")
				return nil, nil
			})
			cmd.SetOut(tty)
			cmd.SetArgs(args)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "redirect") {
				t.Fatalf("terminal output returned %v, want binary redirect guidance", err)
			}
		})
	}
}

func TestGrabBinaryOutputAllowsNonTerminalWriters(t *testing.T) {
	null, err := os.OpenFile("/dev/null", os.O_WRONLY, 0)
	if err != nil {
		t.Skipf("no test character device: %v", err)
	}
	defer null.Close()
	if err := refuseBinaryTerminal(null); err != nil {
		t.Fatalf("redirect to /dev/null refused: %v", err)
	}
	file, err := os.Create(filepath.Join(t.TempDir(), "capture.png"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := refuseBinaryTerminal(file); err != nil {
		t.Fatalf("regular file refused: %v", err)
	}
	if err := refuseBinaryTerminal(&bytes.Buffer{}); err != nil {
		t.Fatalf("capturing stdout refused: %v", err)
	}
}

func TestFlatpakSessionHintsDescribeSafeFirstUse(t *testing.T) {
	var buf bytes.Buffer
	if err := writeFlatpakSessionHints(&buf); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Flatpak", "screen grab --rect", "flatpak run io.github.nskaggs.perfuncted run -", "--filesystem=DIR:ro", "--input-backend remote-desktop"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("sandbox hint does not explain %q: %s", want, buf.String())
		}
	}
}

// CLI parsers must reject malformed coordinates and colors rather than
// silently accepting an unintended capture or cursor target.
func TestInvalidCoordinateAndColorTokensAreRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		check func(string) error
		want  string
	}{
		{"rectangle nonnumeric coordinate", "0,2,not-an-int,4", func(s string) error { _, err := parseRect(s); return err }, "invalid number"},
		{"point nonnumeric y", "10,not-an-int", func(s string) error { _, err := parsePoint(s); return err }, "invalid y"},
		{"hex color invalid digit", "12X456", func(s string) error { _, err := parseColor(s); return err }, "invalid hex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.check(tc.input)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("input %q: got %v, want error containing %q", tc.input, err, tc.want)
			}
		})
	}
}

func FuzzParseRect(f *testing.F) {
	for _, seed := range []string{"0,0,10,10", " 1, 2, 3, 4 ", "", "bad", "1,2,3"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = parseRect(s)
	})
}

func FuzzParseDuration(f *testing.F) {
	for _, seed := range []string{"", "1s", "250ms", "bad", "-1s"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = parseDuration(s, 0)
	})
}

func FuzzParseHash(f *testing.F) {
	for _, seed := range []string{"0", "0x1234abcd", "1234abcd", "bad", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = parseHash(s)
	})
}

// The environment flag accepts explicit opt-in tokens only. In particular,
// whitespace, case and misleading prefixes must not change its meaning.
func TestEnvBoolExplicitOptInTokens(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  bool
	}{
		{"1", true}, {"TRUE", true}, {" Yes ", true}, {"On", true},
		{"", false}, {"0", false}, {"false", false}, {"off", false},
		{"2", false}, {"trueish", false}, {"yes please", false},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if got := envBool(tc.input); got != tc.want {
				t.Fatalf("envBool(%q) = %t, want %t", tc.input, got, tc.want)
			}
		})
	}
}

// Environment trace defaults are evaluated when the CLI is constructed.
// Explicitly disabled trace and invalid/negative delays must never arm a
// debugging delay or trace actions in a subsequent invocation.
func TestRootTraceEnvironmentDefaultsRequireAffirmativeValidValues(t *testing.T) {
	for _, tc := range []struct {
		name, trace, delay string
		wantTrace          bool
		wantDelay          time.Duration
	}{
		{name: "enabled with positive delay", trace: "true", delay: "125ms", wantTrace: true, wantDelay: 125 * time.Millisecond},
		{name: "disabled with negative delay", trace: "false", delay: "-125ms"},
		{name: "disabled with malformed delay", trace: "false", delay: "not-a-duration"},
		{name: "delay alone does not set explicit trace flag", trace: "", delay: "25ms", wantDelay: 25 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PF_TRACE_ACTIONS", tc.trace)
			t.Setenv("PF_TRACE_DELAY", tc.delay)
			root := newRootCmd(defaultOpenPFFactory)
			trace, err := root.PersistentFlags().GetBool("trace-actions")
			if err != nil {
				t.Fatal(err)
			}
			if trace != tc.wantTrace {
				t.Fatalf("trace-actions default = %v, want %v", trace, tc.wantTrace)
			}
			delay, err := root.PersistentFlags().GetDuration("trace-delay")
			if err != nil {
				t.Fatal(err)
			}
			if delay != tc.wantDelay {
				t.Fatalf("trace-delay default = %s, want %s", delay, tc.wantDelay)
			}
		})
	}
}

func TestNewRootCmdConfiguresCobra(t *testing.T) {
	cmd := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) { return nil, nil }
	})

	if got, want := cmd.Use, "pf"; got != want {
		t.Fatalf("Use = %q, want %q", got, want)
	}
	if !cmd.SilenceUsage {
		t.Fatal("SilenceUsage = false")
	}
	if !cmd.SilenceErrors {
		t.Fatal("SilenceErrors = false")
	}

	wantSubs := map[string]bool{
		"screen":    true,
		"input":     true,
		"window":    true,
		"find":      true,
		"output":    true,
		"run":       true,
		"clipboard": true,
		"a11y":      true,
		"info":      true,
		"session":   true,
		"docs":      true,
		"version":   true,
	}
	for _, sub := range cmd.Commands() {
		delete(wantSubs, sub.Name())
	}
	if len(wantSubs) != 0 {
		t.Fatalf("missing subcommands: %v", wantSubs)
	}
}

func TestRootCommandRemovesNoopCoordinateFlags(t *testing.T) {
	cmd := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return nil, nil
		}
	})

	for _, name := range []string{"max-x", "max-y"} {
		if flag := cmd.PersistentFlags().Lookup(name); flag != nil {
			t.Fatalf("persistent flag %q still exists", name)
		}
	}
}

func TestCLIUsesCommandContextAndOutputWriter(t *testing.T) {
	type contextKey struct{}
	ctx := context.WithValue(context.Background(), contextKey{}, "marker")
	var out bytes.Buffer
	var errOut bytes.Buffer

	cmd := newRootCmd(func(*cliConfig) sessionOpener {
		return func(openCtx context.Context) (*perfuncted.Session, error) {
			if got := openCtx.Value(contextKey{}); got != "marker" {
				return nil, fmt.Errorf("command context value = %v, want marker", got)
			}
			return pftest.New(
				&pftest.Screenshotter{Width: 8, Height: 8},
				nil,
				nil,
				nil,
			), nil
		}
	})
	cmd.SetArgs([]string{"screen", "resolution"})
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("ExecuteContext: %v", err)
	}
	if got, want := out.String(), "8x8\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if errOut.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", errOut.String())
	}
}

func TestGeneratedCLIUsesCommandOutputWriter(t *testing.T) {
	var out bytes.Buffer
	cmd := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(
				&pftest.Screenshotter{Width: 8, Height: 8},
				nil,
				nil,
				nil,
			), nil
		}
	})
	cmd.SetArgs([]string{"screen", "grab-full-hash"})
	cmd.SetOut(&out)

	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ExecuteContext: %v", err)
	}
	if got := out.String(); !strings.HasSuffix(got, "\n") || len(strings.TrimSpace(got)) != 8 {
		t.Fatalf("generated stdout = %q, want an eight-digit hash", got)
	}
}

func findCommandPath(cmd *cobra.Command, path ...string) *cobra.Command {
	if len(path) == 0 {
		return cmd
	}
	for _, sub := range cmd.Commands() {
		if sub.Name() == path[0] {
			return findCommandPath(sub, path[1:]...)
		}
	}
	return nil
}

func TestCLICommandTreeIncludesUniqueFeatures(t *testing.T) {
	root := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) { return nil, nil }
	})

	for _, path := range [][]string{
		{"screen", "hash"},
		{"screen", "grab-region"},
		{"screen", "get-all-pixels"},
		{"screen", "watch"},
		{"screen", "wait-for-no-change-from"},
		{"find", "wait-for-visible-change"},
		{"window", "get-geometry"},
		{"window", "is-visible"},
		{"window", "watch"},
		{"output", "list"},
		{"run"},
		{"launch"},
		{"info"},
		{"session"},
		{"clipboard", "get"},
		{"clipboard", "set"},
		{"a11y", "apps"},
		{"a11y", "tree"},
		{"a11y", "find"},
		{"a11y", "wait"},
		{"a11y", "focused"},
		{"a11y", "at-point"},
		{"a11y", "events"},
	} {
		if got := findCommandPath(root, path...); got == nil {
			t.Fatalf("missing command path %q", strings.Join(path, " "))
		}
	}
	if got := findCommandPath(root, "window", "launch"); got != nil {
		t.Fatal("launch belongs at the root, not under window")
	}
}

func TestLeafCommandsDeclareArgumentContracts(t *testing.T) {
	root := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) { return nil, nil }
	})

	var visit func(*cobra.Command)
	visit = func(cmd *cobra.Command) {
		children := cmd.Commands()
		if len(children) == 0 && cmd.Name() != "help" {
			if len(strings.Fields(cmd.Use)) == 1 && cmd.Args == nil {
				t.Errorf("leaf command %q accepts unexpected positional arguments", cmd.CommandPath())
			}
			return
		}
		for _, child := range children {
			visit(child)
		}
	}
	visit(root)
}

func TestNoArgumentCommandsRejectUnexpectedPositionals(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "version", args: []string{"version", "extra"}},
		{name: "screen resolution", args: []string{"screen", "resolution", "extra"}},
		{name: "generated screen command", args: []string{"screen", "grab-full-hash", "extra"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opened := false
			_, stderr, code := captureRunIO(t, tt.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened = true
					return nil, nil
				}
			})
			if code == 0 {
				t.Fatalf("exit code = 0, want argument error; stderr=%q", stderr)
			}
			if opened {
				t.Fatal("session opener called before positional argument validation")
			}
		})
	}
}

func TestTypeLiteralUsesCanonicalPositionalArgument(t *testing.T) {
	root := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return nil, nil
		}
	})
	literal := findCommandPath(root, "input", "type")
	if literal == nil {
		t.Fatal("input type-literal command is missing")
	}
	if got, want := literal.Use, "type <text>"; got != want {
		t.Fatalf("type-literal Use = %q, want %q", got, want)
	}
	if literal.Flags().Lookup("text") != nil {
		t.Fatal("type-literal still exposes the removed --text flag")
	}

	inp := &pftest.Inputter{}
	text := `literal {ctrl+s} {braces}`
	stdout, stderr, code := captureRunIO(
		t,
		[]string{"input", "type", text},
		func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, inp, nil, nil), nil
			}
		},
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if got := inp.Typed(); got != text {
		t.Fatalf("typed literal = %q, want %q", got, text)
	}

	_, stderr, code = captureRunIO(t, []string{"input", "type", "--text", text}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			t.Fatal("session opener called for removed --text flag")
			return nil, nil
		}
	})
	if code == 0 {
		t.Fatalf("removed --text flag unexpectedly succeeded; stderr=%q", stderr)
	}
}

type cancelAfterClickInput struct {
	*pftest.Inputter
	cancel context.CancelFunc
}

func (in cancelAfterClickInput) MouseClick(ctx context.Context, x, y, button int) error {
	err := in.Inputter.MouseClick(ctx, x, y, button)
	in.cancel()
	return err
}

type syncTrackingInputter struct {
	*pftest.Inputter
	syncCalls int
}

func (s *syncTrackingInputter) Sync(context.Context) error {
	s.syncCalls++
	return s.Err
}

type syncTrackingManager struct {
	*pftest.Manager
	syncCalls int
}

func (s *syncTrackingManager) Sync(context.Context) error {
	s.syncCalls++
	return s.Err
}

func TestRunSyncPropagatesToSupportedMutations(t *testing.T) {
	tests := []struct {
		name       string
		sync       bool
		wantInputs int
		wantWindow int
	}{
		{name: "disabled", sync: false},
		{name: "enabled", sync: true, wantInputs: 1, wantWindow: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			script := filepath.Join(t.TempDir(), "script.pf")
			if err := os.WriteFile(
				script,
				[]byte("input type hello\nwindow activate Terminal\n"),
				0600,
			); err != nil {
				t.Fatal(err)
			}

			inp := &syncTrackingInputter{Inputter: &pftest.Inputter{}}
			mgr := &syncTrackingManager{Manager: &pftest.Manager{
				Lists: [][]window.Info{{{Title: "Terminal", ID: 7}}},
			}}
			args := []string{"run"}
			if tt.sync {
				args = append(args, "--sync")
			}
			args = append(args, script)

			stdout, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(nil, inp, mgr, nil), nil
				}
			})
			if code != 0 {
				t.Fatalf("exit code = %d, want 0; stdout=%q stderr=%q", code, stdout, stderr)
			}
			if inp.syncCalls != tt.wantInputs || mgr.syncCalls != tt.wantWindow {
				t.Fatalf(
					"sync calls = input %d, window %d; want input %d, window %d",
					inp.syncCalls,
					mgr.syncCalls,
					tt.wantInputs,
					tt.wantWindow,
				)
			}
		})
	}
}

func TestScreenCommandFlagsDoNotBleedAcrossExecutions(t *testing.T) {
	frame := pftest.SolidImage(100, 100, color.RGBA{R: 17, A: 255})
	root := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil), nil
		}
	})
	root.SetOut(new(bytes.Buffer))

	root.SetArgs([]string{"screen", "grab", "--rect", "invalid"})
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("screen grab with invalid rectangle succeeded")
	}

	root.SetArgs([]string{"screen", "hash"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("screen hash after grab parse failure: %v", err)
	}
}

func TestFindCommandFlagsDoNotBleedAcrossExecutions(t *testing.T) {
	frame := pftest.SolidImage(100, 100, color.RGBA{G: 23, A: 255})
	want := find.PixelHash(frame, nil)
	root := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil), nil
		}
	})
	root.SetOut(new(bytes.Buffer))

	root.SetArgs([]string{"find", "wait-for-no-change", "--rect", "invalid", "--stable", "1"})
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("find wait-for-no-change with invalid rectangle succeeded")
	}

	root.SetArgs([]string{"find", "wait-for", "--hash", fmt.Sprintf("0x%08x", want)})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("find wait-for after wait-for-no-change parse failure: %v", err)
	}
}

func TestRunWithFactoryCapturesStdout(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"screen", "resolution"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			sc := &pftest.Screenshotter{Width: 8, Height: 8}
			return pftest.New(sc, nil, nil, nil), nil
		}
	})

	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if got, want := stdout, "8x8\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
}

func TestRunWithFactoryReportsParseError(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"screen", "grab", "--rect", "bad", "--out", "/tmp/pf-test.png"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(&pftest.Screenshotter{Width: 8, Height: 8}, nil, nil, nil), nil
		}
	})

	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, `--rect must be x0,y0,x1,y1; got "bad"`) {
		t.Fatalf("stderr = %q, want rect parse error", stderr)
	}
}

func TestCLIRequestsOnlyItsCapability(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		session  func() *perfuncted.Session
		required []perfuncted.Capability
		optional []perfuncted.Capability
	}{
		{
			name: "screen",
			args: []string{"screen", "resolution"},
			session: func() *perfuncted.Session {
				return pftest.New(
					&pftest.Screenshotter{Width: 8, Height: 8},
					nil,
					nil,
					nil,
				)
			},
			required: []perfuncted.Capability{
				perfuncted.CapabilityScreen,
			},
			optional: []perfuncted.Capability{
				perfuncted.CapabilityOutputs,
			},
		},
		{
			name: "input",
			args: []string{"input", "sync"},
			session: func() *perfuncted.Session {
				return pftest.New(nil, &pftest.Inputter{}, nil, nil)
			},
			required: []perfuncted.Capability{
				perfuncted.CapabilityInput,
			},
		},
		{
			name: "windows",
			args: []string{"window", "list"},
			session: func() *perfuncted.Session {
				return pftest.New(nil, nil, &pftest.Manager{}, nil)
			},
			required: []perfuncted.Capability{
				perfuncted.CapabilityWindows,
			},
		},
		{
			name: "outputs",
			args: []string{"output", "list"},
			session: func() *perfuncted.Session {
				return pftest.NewWithOutputs(
					nil,
					nil,
					nil,
					&fakeOutputLister{},
					nil,
				)
			},
			required: []perfuncted.Capability{
				perfuncted.CapabilityOutputs,
			},
		},
		{
			name: "clipboard",
			args: []string{"clipboard", "get"},
			session: func() *perfuncted.Session {
				return pftest.New(
					nil,
					nil,
					nil,
					&pftest.Clipboard{},
				)
			},
			required: []perfuncted.Capability{
				perfuncted.CapabilityClipboard,
			},
		},
		{
			name: "info",
			args: []string{"info", "--output", "json"},
			session: func() *perfuncted.Session {
				return pftest.New(nil, nil, nil, nil)
			},
			optional: []perfuncted.Capability{
				perfuncted.CapabilityScreen,
				perfuncted.CapabilityInput,
				perfuncted.CapabilityWindows,
				perfuncted.CapabilityOutputs,
				perfuncted.CapabilityClipboard,
				perfuncted.CapabilityAccessibility,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var gotRequired []perfuncted.Capability
			var gotOptional []perfuncted.Capability
			_, stderr, code := captureRunIO(
				t,
				test.args,
				func(config *cliConfig) sessionOpener {
					gotRequired = append(
						[]perfuncted.Capability(nil),
						config.required...,
					)
					gotOptional = append(
						[]perfuncted.Capability(nil),
						config.optional...,
					)
					return func(context.Context) (*perfuncted.Session, error) {
						return test.session(), nil
					}
				},
			)
			if code != 0 {
				t.Fatalf("exit code = %d; stderr=%q", code, stderr)
			}
			if fmt.Sprint(gotRequired) != fmt.Sprint(test.required) {
				t.Fatalf(
					"required = %v, want %v",
					gotRequired,
					test.required,
				)
			}
			if fmt.Sprint(gotOptional) != fmt.Sprint(test.optional) {
				t.Fatalf(
					"optional = %v, want %v",
					gotOptional,
					test.optional,
				)
			}
		})
	}
}

func TestWindowCommands(t *testing.T) { //nolint:gocyclo
	t.Run("list plain", func(t *testing.T) {
		mgr := &pftest.Manager{Lists: [][]window.Info{{
			{ID: 7, Title: "Firefox", AppID: "firefox", PID: 42, Active: true},
			{ID: 8, Title: "Terminal", AppID: "org.gnome.Terminal", PID: 99},
		}}}
		stdout, stderr, code := captureRunIO(t, []string{"window", "list", "--output", "plain"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if !strings.Contains(stdout, "0x7\tFirefox") || !strings.Contains(stdout, "app_id=firefox") {
			t.Fatalf("stdout = %q, want plain window rows", stdout)
		}
	})

	t.Run("list json", func(t *testing.T) {
		mgr := &pftest.Manager{Lists: [][]window.Info{{
			{ID: 7, Title: "Firefox", AppID: "firefox", PID: 42, Active: true},
		}}}
		stdout, stderr, code := captureRunIO(t, []string{"window", "list", "--output", "json"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		var got []window.Info
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("json.Unmarshal(stdout) error = %v; stdout=%q", err, stdout)
		}
		if len(got) != 1 || got[0].Title != "Firefox" || got[0].ID != 7 {
			t.Fatalf("decoded windows = %+v, want Firefox ID 7", got)
		}
	})

	t.Run("find", func(t *testing.T) {
		mgr := &pftest.Manager{Lists: [][]window.Info{{
			{ID: 7, Title: "Firefox", AppID: "firefox", PID: 42},
			{ID: 8, Title: "Firefox Settings", AppID: "firefox", PID: 43},
		}}}
		stdout, stderr, code := captureRunIO(t, []string{"window", "find", "app_id:firefox", "state:-minimized"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if !strings.Contains(stdout, "Firefox") || !strings.Contains(stdout, "Firefox Settings") {
			t.Fatalf("stdout = %q, want matching windows", stdout)
		}
	})

	t.Run("wait-for", func(t *testing.T) {
		mgr := &pftest.Manager{Lists: [][]window.Info{
			{},
			{{ID: 11, Title: "Firefox", AppID: "firefox", PID: 42}},
		}}
		stdout, stderr, code := captureRunIO(t, []string{"window", "wait-for", "title:Firefox", "--poll", "1ms", "--timeout", "1s"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if !strings.Contains(stdout, "Firefox") {
			t.Fatalf("stdout = %q, want matching window", stdout)
		}
	})

	t.Run("wait-close", func(t *testing.T) {
		mgr := &pftest.Manager{Lists: [][]window.Info{
			{{ID: 11, Title: "Firefox", AppID: "firefox", PID: 42}},
			{},
		}}
		stdout, stderr, code := captureRunIO(t, []string{"window", "wait-close", "title:Firefox", "--poll", "1ms", "--timeout", "1s"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want empty", stdout)
		}
	})

	t.Run("wait-close zero poll", func(t *testing.T) {
		mgr := &pftest.Manager{Lists: [][]window.Info{
			{{ID: 11, Title: "Firefox", AppID: "firefox", PID: 42}},
			{},
		}}
		// Zero poll deliberately falls back to a 100ms cadence. The test
		// validates that fallback, not a 250ms wall-clock scheduling budget.
		stdout, stderr, code := captureRunIO(t, []string{"window", "wait-close", "title:Firefox", "--poll", "0s", "--timeout", "2s"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want empty", stdout)
		}
	})
}

func TestScreenAndInputCommands(t *testing.T) { //nolint:gocyclo
	t.Run("get-multiple-pixels", func(t *testing.T) {
		img := image.NewRGBA(image.Rect(10, 20, 13, 23))
		img.Set(10, 20, color.RGBA{R: 1, G: 2, B: 3, A: 4})
		img.Set(12, 22, color.RGBA{R: 10, G: 20, B: 30, A: 255})

		stdout, stderr, code := captureRunIO(t, []string{"screen", "get-multiple-pixels", "--points", "10,20;12,22", "--output", "json"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{img}, ZeroOrigin: true}, nil, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		var got []struct {
			X int   `json:"x"`
			Y int   `json:"y"`
			R uint8 `json:"r"`
			G uint8 `json:"g"`
			B uint8 `json:"b"`
			A uint8 `json:"a"`
		}
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("json.Unmarshal(stdout) error = %v; stdout=%q", err, stdout)
		}
		if len(got) != 2 || got[0].X != 10 || got[0].Y != 20 || got[0].R != 1 || got[1].X != 12 || got[1].Y != 22 || got[1].G != 20 {
			t.Fatalf("unexpected samples: %+v", got)
		}
	})

	t.Run("wait-for-fn", func(t *testing.T) {
		sc := &pftest.Screenshotter{Frames: []image.Image{
			pftest.SolidImage(2, 2, color.RGBA{}),
			pftest.SolidImage(2, 2, color.RGBA{R: 255, A: 255}),
		}}
		stdout, stderr, code := captureRunIO(t, []string{"screen", "wait-for-fn", "--rect", "0,0,2,2", "--predicate", "non-empty", "--poll", "1ms", "--timeout", "50ms"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(sc, nil, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if _, err := strconv.ParseUint(strings.TrimSpace(stdout), 16, 32); err != nil {
			t.Fatalf("stdout = %q, want 8-digit hex hash: %v", stdout, err)
		}
	})

	t.Run("scan-for empty", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"find", "scan-for", "--rects", "", "--wants", ""}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{Width: 2, Height: 2}, nil, nil, nil), nil
			}
		})
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero; stdout=%q stderr=%q", stdout, stderr)
		}
		if !strings.Contains(stderr, "scan-for requires at least one rect/hash pair") {
			t.Fatalf("stderr = %q, want empty-input error", stderr)
		}
	})

	t.Run("wait-for-settle", func(t *testing.T) {
		sc := &pftest.Screenshotter{Frames: []image.Image{
			pftest.SolidImage(2, 2, color.RGBA{}),
			pftest.SolidImage(2, 2, color.RGBA{G: 255, A: 255}),
			pftest.SolidImage(2, 2, color.RGBA{G: 255, A: 255}),
		}}
		stdout, stderr, code := captureRunIO(t, []string{"screen", "wait-for-settle", "--rect", "0,0,2,2", "--stable", "2", "--poll", "1ms", "--timeout", "50ms"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(sc, nil, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if _, err := strconv.ParseUint(strings.TrimSpace(stdout), 16, 32); err != nil {
			t.Fatalf("stdout = %q, want 8-digit hex hash: %v", stdout, err)
		}
	})

	t.Run("wait-for-no-change-from hex", func(t *testing.T) {
		frame := pftest.SolidImage(2, 2, color.RGBA{B: 255, A: 255})
		want := find.PixelHash(frame, nil)
		sc := &pftest.Screenshotter{Frames: []image.Image{frame}}
		stdout, stderr, code := captureRunIO(t, []string{"screen", "wait-for-no-change-from", "--rect", "0,0,2,2", "--initial", "0x" + strconv.FormatUint(uint64(want), 16), "--stable", "1", "--poll", "1ms"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(sc, nil, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if _, err := strconv.ParseUint(strings.TrimSpace(stdout), 16, 32); err != nil {
			t.Fatalf("stdout = %q, want 8-digit hex hash: %v", stdout, err)
		}
	})

	t.Run("input sync", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"input", "sync"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, &pftest.Inputter{}, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want empty", stdout)
		}
	})
}

func TestScreenHashAndWatch(t *testing.T) {
	t.Run("hash", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"screen", "hash", "--rect", "0,0,2,2"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				img := pftest.SolidImage(2, 2, color.RGBA{R: 1, G: 2, B: 3, A: 255})
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{img}}, nil, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if _, err := strconv.ParseUint(strings.TrimSpace(stdout), 16, 32); err != nil {
			t.Fatalf("stdout = %q, want 8-digit hex hash: %v", stdout, err)
		}
	})

	t.Run("watch json stable", func(t *testing.T) {
		imgA := pftest.SolidImage(2, 2, color.RGBA{R: 4, G: 5, B: 6, A: 255})
		imgB := pftest.SolidImage(2, 2, color.RGBA{R: 9, G: 8, B: 7, A: 255})
		stdout, stderr, code := captureRunIO(t, []string{"screen", "watch", "--rect", "0,0,2,2", "--poll", "1ms", "--duration", "20ms", "--output", "json"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{imgA, imgA, imgB}}, nil, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if !strings.Contains(stdout, `"event":"initial"`) || !strings.Contains(stdout, `"stable":2`) {
			t.Fatalf("stdout = %q, want initial JSON event and stable count 2", stdout)
		}
	})

	t.Run("watch canceled via context", func(t *testing.T) {
		img := pftest.SolidImage(2, 2, color.RGBA{R: 4, G: 5, B: 6, A: 255})
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		stdout, stderr, code := captureRunIOContext(ctx, t, []string{"screen", "watch", "--rect", "0,0,2,2", "--poll", "1ms", "--output", "json"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{img}}, nil, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if !strings.Contains(stdout, `"event":"initial"`) {
			t.Fatalf("stdout = %q, want initial JSON event", stdout)
		}
	})

	t.Run("watch invalid output", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"screen", "watch", "--rect", "0,0,2,2", "--output", "bogus"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{pftest.SolidImage(2, 2, color.RGBA{A: 255})}}, nil, nil, nil), nil
			}
		})
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero; stdout=%q stderr=%q", stdout, stderr)
		}
		if !strings.Contains(stderr, "invalid --output") {
			t.Fatalf("stderr = %q, want invalid output error", stderr)
		}
	})
}

func TestScreenAndInputCliOnlyFeatures(t *testing.T) { //nolint:gocyclo // subtests cover independent CLI command paths
	t.Run("grab-region png", func(t *testing.T) {
		frame := image.NewRGBA(image.Rect(10, 20, 14, 24))
		want := color.RGBA{R: 11, G: 22, B: 33, A: 255}
		frame.SetRGBA(12, 22, want)
		stdout, stderr, code := captureRunIO(t, []string{"screen", "grab-region", "--rect", "11,21,13,23", "--out", "-"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}, ZeroOrigin: true}, nil, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		img, err := png.Decode(bytes.NewReader([]byte(stdout)))
		if err != nil {
			t.Fatalf("png.Decode stdout: %v", err)
		}
		if got, wantBounds := img.Bounds(), image.Rect(0, 0, 2, 2); got != wantBounds {
			t.Fatalf("bounds = %v, want %v", got, wantBounds)
		}
		got, ok := color.RGBAModel.Convert(
			img.At(1, 1),
		).(color.RGBA)
		if !ok {
			t.Fatal("RGBA conversion returned unexpected type")
		}
		if got != want {
			t.Fatalf("pixel = %+v, want %+v", got, want)
		}
	})

	t.Run("get-all-pixels raw", func(t *testing.T) {
		frame := image.NewRGBA(image.Rect(0, 0, 2, 1))
		frame.SetRGBA(0, 0, color.RGBA{R: 1, G: 2, B: 3, A: 4})
		frame.SetRGBA(1, 0, color.RGBA{R: 5, G: 6, B: 7, A: 8})
		stdout, stderr, code := captureRunIO(t, []string{"screen", "get-all-pixels"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if got, want := []byte(stdout), frame.Pix; !bytes.Equal(got, want) {
			t.Fatalf("raw pixels = %v, want %v", got, want)
		}
	})

	t.Run("input type stdin", func(t *testing.T) {
		inp := &pftest.Inputter{}
		stdout, stderr, code := captureRunIOWithStdin(t, "hello\n", []string{"input", "type", "--stdin"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, inp, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want empty", stdout)
		}
		if got := inp.Typed(); got != "hello\n" {
			t.Fatalf("typed text = %q, want %q", got, "hello\n")
		}
	})

	t.Run("click repeat", func(t *testing.T) {
		inp := &pftest.Inputter{}
		stdout, stderr, code := captureRunIO(t, []string{"input", "click", "--x", "7", "--y", "9", "--button", "2", "--repeat", "3", "--delay", "1ms"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, inp, nil, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if got := len(inp.Calls); got != 3 {
			t.Fatalf("click calls = %d, want 3; calls=%v", got, inp.Calls)
		}
		if !strings.Contains(stdout, "clicked button 2 at 7,9") {
			t.Fatalf("stdout = %q, want click confirmation", stdout)
		}
	})

	t.Run("click repeat canceled after first dispatch", func(t *testing.T) {
		inp := &pftest.Inputter{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stdout, stderr, code := captureRunIOContext(ctx, t, []string{
			"input", "click", "--repeat", "3", "--delay", "1s",
		}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, cancelAfterClickInput{inp, cancel}, nil, nil), nil
			}
		})
		if code == 0 {
			t.Fatalf("exit code = 0, want cancellation; stdout=%q stderr=%q", stdout, stderr)
		}
		if got := len(inp.Calls); got != 1 {
			t.Fatalf("click calls after cancellation = %d, want 1; calls=%v", got, inp.Calls)
		}
		if !strings.Contains(stderr, context.Canceled.Error()) {
			t.Fatalf("stderr = %q, want cancellation error", stderr)
		}
	})
}

func TestDiagnosticsDoNotExposeSensitiveEnvironment(t *testing.T) {
	const secret = "synthetic-cli-secret-2f8a"
	dbusAddress := "unix:path=/run/user/1000/bus;nonce=" + secret
	runtimeDir := "/run/user/1000/" + secret
	t.Setenv("PF_AUDIT_SECRET", secret)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", dbusAddress)
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "info json",
			args: []string{"info", "--output", "json"},
			want: `"environment"`,
		},
		{
			name: "session type",
			args: []string{"session", "type"},
			want: "dbus_address: <set>",
		},
		{
			name: "session check",
			args: []string{"session", "check"},
			want: "DBUS_SESSION_BUS_ADDRESS=<set>",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			openFactory := func(*cliConfig) sessionOpener {
				return func(ctx context.Context) (*perfuncted.Session, error) {
					return perfuncted.Open(perfuncted.WithStartupContext(ctx), perfuncted.Optional())
				}
			}
			stdout, stderr, code := captureRunIO(t, tt.args, openFactory)
			if code != 0 {
				t.Fatalf("exit code = %d; stdout=%q stderr=%q", code, stdout, stderr)
			}
			if strings.Contains(stdout, secret) || strings.Contains(stdout, dbusAddress) {
				t.Fatalf("stdout exposes sensitive environment data: %q", stdout)
			}
			if strings.Contains(stdout, "PF_AUDIT_SECRET") {
				t.Fatalf("stdout exposes inherited environment key: %q", stdout)
			}
			if !strings.Contains(stdout, tt.want) {
				t.Fatalf("stdout = %q, want marker %q", stdout, tt.want)
			}
		})
	}
}

func TestFindWaitForVisibleChange(t *testing.T) {
	initial := pftest.SolidImage(2, 2, color.RGBA{A: 255})
	changed := pftest.SolidImage(2, 2, color.RGBA{R: 200, G: 20, B: 10, A: 255})
	stdout, stderr, code := captureRunIO(t, []string{"find", "wait-for-visible-change", "--rect", "0,0,2,2", "--poll", "1ms", "--timeout", "50ms"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(&pftest.Screenshotter{Frames: []image.Image{initial, changed}}, nil, nil, nil), nil
		}
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
	}
	if _, err := strconv.ParseUint(strings.TrimSpace(stdout), 16, 32); err != nil {
		t.Fatalf("stdout = %q, want 8-digit hex hash: %v", stdout, err)
	}
}

func TestWindowGeometryAndVisibility(t *testing.T) {
	mgr := &pftest.Manager{Lists: [][]window.Info{{{ID: 7, Title: "Firefox", AppID: "firefox", X: 10, Y: 20, W: 100, H: 200}}}}

	t.Run("geometry", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"window", "get-geometry", "Firefox"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if got, want := strings.TrimSpace(stdout), "10,20,110,220"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("visible", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"window", "is-visible", "Firefox"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if got, want := strings.TrimSpace(stdout), "true"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("not-found", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"window", "is-visible", "Terminal"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if got, want := strings.TrimSpace(stdout), "false"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("backend error", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"window", "is-visible", "Firefox"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, &pftest.Manager{Err: errors.New("boom")}, nil), nil
			}
		})
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero; stdout=%q stderr=%q", stdout, stderr)
		}
		if !strings.Contains(stderr, "boom") {
			t.Fatalf("stderr = %q, want backend error", stderr)
		}
	})
}

func TestWindowWatchAndOutputValidation(t *testing.T) {
	t.Run("watch json", func(t *testing.T) {
		mgr := &pftest.Manager{Lists: [][]window.Info{
			{{ID: 7, Title: "Firefox", AppID: "firefox", PID: 42}},
			{{ID: 7, Title: "Firefox", AppID: "firefox", PID: 42}, {ID: 8, Title: "Terminal", AppID: "org.gnome.Terminal", PID: 99}},
		}}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		stdout, stderr, code := captureRunIOContext(ctx, t, []string{"window", "watch", "--output", "json"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if !strings.Contains(stdout, `"count":1`) || !strings.Contains(stdout, `"count":2`) {
			t.Fatalf("stdout = %q, want both window counts", stdout)
		}
	})

	t.Run("watch invalid output", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"window", "watch", "--output", "bogus"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, &pftest.Manager{Lists: [][]window.Info{{}}}, nil), nil
			}
		})
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero; stdout=%q stderr=%q", stdout, stderr)
		}
		if !strings.Contains(stderr, "invalid --output") {
			t.Fatalf("stderr = %q, want invalid output error", stderr)
		}
	})

	t.Run("geometry invalid output", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"window", "get-geometry", "Firefox", "--output", "bogus"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				mgr := &pftest.Manager{Lists: [][]window.Info{{{ID: 7, Title: "Firefox", AppID: "firefox", X: 10, Y: 20, W: 100, H: 200}}}}
				return pftest.New(nil, nil, mgr, nil), nil
			}
		})
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero; stdout=%q stderr=%q", stdout, stderr)
		}
		if !strings.Contains(stderr, "invalid --output") {
			t.Fatalf("stderr = %q, want invalid output error", stderr)
		}
	})
}

type fakeOutputLister struct {
	infos []output.Info
}

func (f *fakeOutputLister) List(ctx context.Context) ([]output.Info, error) {
	return f.infos, nil
}

func (f *fakeOutputLister) Close() error { return nil }

func TestOutputListInfoAndRun(t *testing.T) { //nolint:gocyclo
	t.Run("output list json", func(t *testing.T) {
		fake := &fakeOutputLister{infos: []output.Info{{
			Name:        "HDMI-A-1",
			Backend:     "wayland",
			Geometry:    output.Geometry{X: 0, Y: 0, W: 1920, H: 1080},
			ResolutionW: 1920,
			ResolutionH: 1080,
			Scale:       2,
		}}}
		stdout, stderr, code := captureRunIO(t, []string{"output", "list", "--output", "json"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.NewWithOutputs(
					nil,
					nil,
					nil,
					fake,
					nil,
				), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		var got output.Info
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &got); err != nil {
			t.Fatalf("json.Unmarshal(stdout) error = %v; stdout=%q", err, stdout)
		}
		if got.Name != "HDMI-A-1" || got.Geometry.W != 1920 || got.Scale != 2 {
			t.Fatalf("decoded output = %+v", got)
		}
	})

	t.Run("output list invalid output", func(t *testing.T) {
		fake := &fakeOutputLister{infos: []output.Info{{Name: "HDMI-A-1", Backend: "wayland"}}}
		stdout, stderr, code := captureRunIO(t, []string{"output", "list", "--output", "bogus"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.NewWithOutputs(
					nil,
					nil,
					nil,
					fake,
					nil,
				), nil
			}
		})
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero; stdout=%q stderr=%q", stdout, stderr)
		}
		if !strings.Contains(stderr, "unknown output format") {
			t.Fatalf("stderr = %q, want unknown output format", stderr)
		}
	})

	t.Run("info json", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"info", "--output", "json"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return nil, nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("json.Unmarshal(stdout) error = %v; stdout=%q", err, stdout)
		}
		for _, key := range []string{"compositor", "environment", "probes", "capabilities"} {
			if _, ok := got[key]; !ok {
				t.Fatalf("missing key %q in info report: %+v", key, got)
			}
		}
	})

	t.Run("run script", func(t *testing.T) {
		script := filepath.Join(t.TempDir(), "script.pf")
		if err := os.WriteFile(script, []byte("# comment\ninfo\n"), 0600); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, code := captureRunIO(t, []string{"run", script}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return &perfuncted.Session{}, nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("json.Unmarshal(stdout) error = %v; stdout=%q", err, stdout)
		}
		if _, ok := got["capabilities"]; !ok {
			t.Fatalf("stdout = %q, want info report", stdout)
		}
	})
}

func TestClipboardCommands(t *testing.T) {
	t.Run("clipboard get", func(t *testing.T) {
		cb := &pftest.Clipboard{Text: "clipboard text"}
		stdout, stderr, code := captureRunIO(t, []string{"clipboard", "get"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, nil, cb), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if stdout != "clipboard text" {
			t.Fatalf("stdout = %q, want clipboard text", stdout)
		}
		if stderr != "" {
			t.Fatalf("stderr = %q, want empty", stderr)
		}
	})

	t.Run("clipboard set", func(t *testing.T) {
		cb := &pftest.Clipboard{}
		stdout, stderr, code := captureRunIO(t, []string{"clipboard", "set", "new text"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, nil, cb), nil
			}
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if stdout != "" || stderr != "" {
			t.Fatalf("stdout=%q stderr=%q, want both empty", stdout, stderr)
		}
		if cb.Text != "new text" {
			t.Fatalf("clipboard text = %q, want new text", cb.Text)
		}
	})

	t.Run("clipboard set requires argument", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"clipboard", "set"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, nil, nil, &pftest.Clipboard{}), nil
			}
		})
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero; stdout=%q stderr=%q", stdout, stderr)
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want empty", stdout)
		}
		if !strings.Contains(stderr, "accepts 1 arg") {
			t.Fatalf("stderr = %q, want argument count error", stderr)
		}
	})
}

func TestInfoSessionAndDocsCommands(t *testing.T) { //nolint:gocyclo // subtests cover independent CLI command paths
	t.Run("info invalid output", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"info", "--output", "bogus"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) { return nil, nil }
		})
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero; stdout=%q stderr=%q", stdout, stderr)
		}
		if !strings.Contains(stderr, "invalid --output") {
			t.Fatalf("stderr = %q, want invalid output error", stderr)
		}
	})

	t.Run("session type", func(t *testing.T) {
		stdout, stderr, code := captureRunIO(t, []string{"session", "type"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) { return nil, nil }
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if !strings.Contains(stdout, "session:") {
			t.Fatalf("stdout = %q, want session summary", stdout)
		}
	})

	t.Run("session check", func(t *testing.T) {
		runtimeDir := testutil.ShortSocketDir(t)
		socketPath := filepath.Join(runtimeDir, "wayland-1")
		ln, err := net.Listen("unix", socketPath)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
		t.Setenv("WAYLAND_DISPLAY", "wayland-1")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/tmp/dbus-test")

		stdout, stderr, code := captureRunIO(t, []string{"session", "check"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) { return nil, nil }
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		for _, want := range []string{
			"XDG_RUNTIME_DIR=",
			"WAYLAND_DISPLAY=wayland-1",
			"DBUS_SESSION_BUS_ADDRESS=<set>",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("stdout = %q, want %q", stdout, want)
			}
		}
	})

	t.Run("session cleanup", func(t *testing.T) {
		var cleanedMaxAge time.Duration
		cmd := sessionCmdWithCleaner(func(_ context.Context, maxAge time.Duration) error {
			cleanedMaxAge = maxAge
			return nil
		})
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetArgs([]string{"cleanup", "--max-age", "2h"})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("session cleanup: %v", err)
		}
		if cleanedMaxAge != 2*time.Hour {
			t.Fatalf("cleanup max age = %s, want 2h", cleanedMaxAge)
		}
		if !strings.Contains(stdout.String(), "cleanup pass completed") {
			t.Fatalf("stdout = %q, want cleanup summary", stdout.String())
		}
	})

	t.Run("session cleanup rejects unsafe age", func(t *testing.T) {
		called := false
		cmd := sessionCmdWithCleaner(func(context.Context, time.Duration) error {
			called = true
			return nil
		})
		cmd.SetArgs([]string{"cleanup", "--max-age", "1m"})

		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "at least 5m0s") {
			t.Fatalf("session cleanup error = %v, want minimum-age error", err)
		}
		if called {
			t.Fatal("cleanup ran with invalid max age")
		}
	})

	t.Run("session cleanup honors cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		cmd := sessionCmd()
		var stdout bytes.Buffer
		cmd.SetContext(ctx)
		cmd.SetOut(&stdout)
		cmd.SetArgs([]string{"cleanup"})

		if err := cmd.Execute(); !errors.Is(err, context.Canceled) {
			t.Fatalf("session cleanup error = %v, want context.Canceled", err)
		}
		if strings.Contains(stdout.String(), "cleanup pass completed") {
			t.Fatalf("stdout = %q after canceled cleanup", stdout.String())
		}
	})

	t.Run("docs", func(t *testing.T) {
		dir := t.TempDir()
		stdout, stderr, code := captureRunIO(t, []string{"docs", "--dir", dir}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) { return nil, nil }
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr)
		}
		if _, err := os.Stat(filepath.Join(dir, "pf.md")); err != nil {
			t.Fatalf("docs were not generated in %s: %v", dir, err)
		}
		if !strings.Contains(stdout, "Documentation generated") {
			t.Fatalf("stdout = %q, want generation summary", stdout)
		}
	})
}

func captureRunIO(t *testing.T, args []string, openPFFactory cliOpenFactory) (string, string, int) {
	t.Helper()
	return captureRunIOContext(
		context.Background(),
		t,
		args,
		openPFFactory,
	)
}

func captureRunIOContext(
	ctx context.Context,
	t *testing.T,
	args []string,
	openPFFactory cliOpenFactory,
) (string, string, int) {
	t.Helper()

	oldStdout := os.Stdout
	oldStderr := os.Stderr

	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	os.Stdout = wOut
	os.Stderr = wErr
	code := runWithFactory(ctx, args, openPFFactory)

	wOut.Close()
	wErr.Close()
	os.Stdout = oldStdout
	os.Stderr = oldStderr

	outBytes, err := io.ReadAll(rOut)
	if err != nil {
		t.Fatal(err)
	}
	errBytes, err := io.ReadAll(rErr)
	if err != nil {
		t.Fatal(err)
	}

	return string(outBytes), string(errBytes), code
}

func captureRunIOWithStdin(t *testing.T, stdin string, args []string, openPFFactory cliOpenFactory) (string, string, int) {
	t.Helper()

	oldStdin := os.Stdin
	rIn, wIn, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(wIn, stdin); err != nil {
		t.Fatal(err)
	}
	if err := wIn.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdin = rIn
	defer func() {
		os.Stdin = oldStdin
		rIn.Close()
	}()

	return captureRunIOContext(
		context.Background(),
		t,
		args,
		openPFFactory,
	)
}

func TestVersionCmd(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"version"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return nil, nil
		}
	})

	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.HasPrefix(stdout, "pf ") {
		t.Fatalf("stdout = %q, want it to start with 'pf '", stdout)
	}
	if firstLine := strings.SplitN(stdout, "\n", 2)[0]; len(strings.Fields(firstLine)) != 2 {
		t.Fatalf("version must not be empty: %q", stdout)
	}
	if strings.Contains(stdout, "dev") {
		t.Fatalf("stdout = %q, want it to avoid hardcoded dev", stdout)
	}
}

func TestResolveVersion(t *testing.T) {
	for _, tc := range []struct {
		name, stamped, module, want string
	}{
		{"goreleaser stamp wins", "2.0.0", "v2.1.0", "2.0.0"},
		{"go install released module", "", "v2.0.0", "2.0.0"},
		{"go install prerelease module", "", "v2.0.0-rc.1", "2.0.0-rc.1"},
		{"go install pseudo version", "", "v2.0.1-0.20261130000000-abc123", "2.0.1-0.20261130000000-abc123"},
		{"go run local module", "", "(devel)", "unknown"},
		{"unavailable build info", "", "", "unknown"},
		{"invalid module version", "", "unexpected", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveVersion(tc.stamped, tc.module); got != tc.want {
				t.Fatalf("resolveVersion(%q, %q) = %q, want %q", tc.stamped, tc.module, got, tc.want)
			}
		})
	}
}

type shortOutputWriter struct {
	buf bytes.Buffer
	max int
}

type interruptedPNGOutput struct {
	cancel context.CancelFunc
	writes int
}

func (w *interruptedPNGOutput) Write(p []byte) (int, error) {
	w.writes++
	if w.cancel != nil {
		w.cancel()
		return len(p), nil
	}
	return len(p) - 1, nil
}

func TestScreenPNGStdoutRejectsShortWritesAndCancellation(t *testing.T) {
	for _, args := range [][]string{{"grab", "--out", "-"}, {"grab-region", "--out", "-"}} {
		for _, canceled := range []bool{false, true} {
			t.Run(args[0]+"/"+strconv.FormatBool(canceled), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				out := &interruptedPNGOutput{}
				want := io.ErrShortWrite
				if canceled {
					out.cancel = cancel
					want = context.Canceled
				}
				frame := image.NewRGBA(image.Rect(0, 0, 2, 2))
				cmd := screenCmd(func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil), nil
				})
				cmd.SetOut(out)
				cmd.SetErr(io.Discard)
				cmd.SilenceUsage = true
				cmd.SetArgs(args)
				err := cmd.ExecuteContext(ctx)
				if !errors.Is(err, want) || out.writes != 1 {
					t.Fatalf("PNG stdout returned %v after %d writes, want %v after one write", err, out.writes, want)
				}
			})
		}
	}
}

func (w *shortOutputWriter) Write(p []byte) (int, error) {
	originalLen := len(p)
	if len(p) > w.max {
		p = p[:w.max]
	}
	n, err := w.buf.Write(p)
	if err == nil && n < originalLen {
		return n, io.ErrShortWrite
	}
	return n, err
}

func TestGetAllPixelsReportsShortOutputWrite(t *testing.T) {
	frame := image.NewRGBA(image.Rect(0, 0, 2, 1))
	frame.SetRGBA(0, 0, color.RGBA{R: 1, A: 255})
	frame.SetRGBA(1, 0, color.RGBA{G: 2, A: 255})
	out := &shortOutputWriter{max: 1}
	cmd := screenCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil), nil
	})
	cmd.SetOut(out)
	cmd.SetArgs([]string{"get-all-pixels"})

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("get-all-pixels error = %v, want io.ErrShortWrite", err)
	}
}

func TestGeneratedHashReportsShortOutputWrite(t *testing.T) {
	out := &shortOutputWriter{max: 1}
	cmd := autogenScreenCommands(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(&pftest.Screenshotter{Width: 2, Height: 1}, nil, nil, nil), nil
	})[0]
	cmd.SetOut(out)

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("generated hash error = %v, want io.ErrShortWrite", err)
	}
}

func TestScreenHashReportsShortOutputWrite(t *testing.T) {
	out := &shortOutputWriter{max: 1}
	cmd := screenCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(&pftest.Screenshotter{Width: 2, Height: 1}, nil, nil, nil), nil
	})
	cmd.SetOut(out)
	cmd.SetArgs([]string{"hash"})

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("screen hash error = %v, want io.ErrShortWrite", err)
	}
}

func TestWindowListReportsShortOutputWrite(t *testing.T) {
	out := &shortOutputWriter{max: 1}
	cmd := windowCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(nil, nil, &pftest.Manager{Lists: [][]window.Info{{{
			ID: 7, Title: "Firefox",
		}}}}, nil), nil
	}, nil)
	cmd.SetOut(out)
	cmd.SetArgs([]string{"list"})

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("window list error = %v, want io.ErrShortWrite", err)
	}
}

func TestCLIRejectsIncompletePlainAndJSONRecords(t *testing.T) {
	for _, mode := range []string{"plain", "json"} {
		t.Run(mode, func(t *testing.T) {
			out := &interruptedPNGOutput{}
			cmd := windowCmd(func(context.Context) (*perfuncted.Session, error) {
				manager := &pftest.Manager{Lists: [][]window.Info{{{ID: 7, Title: "Editor"}}}}
				return pftest.New(nil, nil, manager, nil), nil
			}, nil)
			cmd.SetOut(out)
			cmd.SetArgs([]string{"list", "--output", mode})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, io.ErrShortWrite) || out.writes != 1 {
				t.Fatalf("truncated %s output returned %v after %d writes", mode, err, out.writes)
			}
		})
	}
}

func TestClipboardGetReportsShortOutputWrite(t *testing.T) {
	out := &shortOutputWriter{max: 1}
	cmd := clipboardCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(nil, nil, nil, &pftest.Clipboard{Text: "clipboard"}), nil
	})
	cmd.SetOut(out)
	cmd.SetArgs([]string{"get"})

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("clipboard get error = %v, want io.ErrShortWrite", err)
	}
}

func TestInputMoveReportsShortOutputWrite(t *testing.T) {
	out := &shortOutputWriter{max: 1}
	cmd := inputCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(nil, &pftest.Inputter{}, nil, nil), nil
	}, nil)
	cmd.SetOut(out)
	cmd.SetArgs([]string{"move"})

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("input move error = %v, want io.ErrShortWrite", err)
	}
}

func TestInputCoordinateSpaceReportsBackendContract(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"input", "coordinate-space"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(nil, &pftest.Inputter{}, nil, nil), nil
		}
	})
	if code != 0 {
		t.Fatalf("exit code = %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if stdout != "kind=global-logical scaleX=1 scaleY=1\n" {
		t.Fatalf("stdout = %q, want logical coordinate contract", stdout)
	}
}

func TestFindWaitForReportsShortOutputWrite(t *testing.T) {
	frame := pftest.SolidImage(1, 1, color.RGBA{A: 255})
	want := find.PixelHash(frame, nil)
	out := &shortOutputWriter{max: 1}
	cmd := findCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(&pftest.Screenshotter{Frames: []image.Image{frame}}, nil, nil, nil), nil
	})
	cmd.SetOut(out)
	cmd.SetArgs([]string{"wait-for", "--rect", "0,0,1,1", "--hash", fmt.Sprintf("%08x", want)})

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("find wait-for error = %v, want io.ErrShortWrite", err)
	}
}

func TestOutputListPlainReportsShortOutputWrite(t *testing.T) {
	out := &shortOutputWriter{max: 1}
	cmd := outputCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.NewWithOutputs(nil, nil, nil, &fakeOutputLister{infos: []output.Info{{
			Name: "HDMI-A-1", Backend: "wayland",
		}}}, nil), nil
	})
	cmd.SetOut(out)
	cmd.SetArgs([]string{"list", "--output", "plain"})

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("output list error = %v, want io.ErrShortWrite", err)
	}
}

func TestVersionReportsShortOutputWrite(t *testing.T) {
	out := &shortOutputWriter{max: 1}
	cmd := versionCmd()
	cmd.SetOut(out)

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("version error = %v, want io.ErrShortWrite", err)
	}
}

func TestRunInputLocationReportsShortOutputWrite(t *testing.T) {
	out := &shortOutputWriter{max: 1}
	cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(nil, &pftest.Inputter{}, nil, nil), nil
	}, nil)
	cmd.SetIn(strings.NewReader("input location\n"))
	cmd.SetOut(out)
	cmd.SetArgs([]string{"-"})

	if err := cmd.Execute(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("run input location error = %v, want io.ErrShortWrite", err)
	}
}

// CLI configuration must construct valid nested and trace options while
// respecting an already-canceled request, without starting a host session.
// In particular trace-delay alone must enable tracing, not just tracing with
// the explicit --trace-actions switch.
func TestCLIConfiguredNestedAndTraceOptionsRespectCanceledOpen(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  cliConfig
	}{
		{name: "nested", cfg: cliConfig{nested: true}},
		{name: "trace actions", cfg: cliConfig{traceActions: true}},
		{name: "trace delay implies trace", cfg: cliConfig{traceDelay: 10 * time.Millisecond}},
		{name: "nested trace delay", cfg: cliConfig{nested: true, traceActions: true, traceDelay: time.Millisecond}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			session, err := defaultOpenPFFactory(&tc.cfg)(ctx)
			if session != nil {
				_ = session.Close()
				t.Fatal("canceled CLI option open returned live session")
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled CLI option open returned %v, want context cancellation", err)
			}
		})
	}
}

func TestCanonicalRootJSONFlag(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"--json", "window", "list"}, true},
		{[]string{"window", "list", "--json"}, true},
		{[]string{"--json", "window", "list", "--output", "json"}, true},
		{[]string{"--json", "window", "list", "--output", "plain"}, false},
		{[]string{"--json", "screen", "grab", "--out", "-"}, false},
	} {
		opens := 0
		out, stderr, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				opens++
				return pftest.New(nil, nil, &pftest.Manager{Lists: [][]window.Info{{{NativeID: "1", Title: "Editor"}}}}, nil), nil
			}
		})
		if tc.ok {
			if code != 0 || !json.Valid([]byte(out)) || opens != 1 {
				t.Fatalf("%v: out=%q err=%q code=%d opens=%d", tc.args, out, stderr, code, opens)
			}
		} else if code == 0 || out != "" || opens != 0 {
			t.Fatalf("invalid format: %v out=%q err=%q code=%d opens=%d", tc.args, out, stderr, code, opens)
		}
	}
}
