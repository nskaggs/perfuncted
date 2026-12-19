//go:build integration
// +build integration

package integration_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

type displayMode string

const (
	displayHeadlessX11     displayMode = "headless-x11"
	displayNestedX11       displayMode = "nested-x11"
	displayHeadlessWayland displayMode = "headless-wayland"
	displayNestedWayland   displayMode = "nested-wayland"
)

type appSpec struct {
	name      string
	launch    []string
	winMatch  string
	saveFile  string
	extraEnv  []string
	isBrowser bool
}

type suite struct {
	mode     displayMode
	rt       env.Runtime
	pf       *perfuncted.Session
	cleanups []func()
}

var currentSuite *suite

func TestMain(m *testing.M) {
	mode, err := parseDisplayMode(strings.ToLower(os.Getenv("PF_TEST_DISPLAY_SERVER")))
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration setup failed: %v\n", err)
		os.Exit(1)
	}

	s, err := newSuite(mode)
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration setup failed: %v\n", err)
		os.Exit(1)
	}
	currentSuite = s

	code := m.Run()
	if err := s.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "integration cleanup failed: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	if err := cleanupIntegrationCLI(); err != nil {
		fmt.Fprintf(os.Stderr, "integration CLI cleanup failed: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func parseDisplayMode(raw string) (displayMode, error) {
	switch raw {
	case "", "wayland", "headless-wayland":
		return displayHeadlessWayland, nil
	case "nested-wayland":
		return displayNestedWayland, nil
	case "x11", "headless-x11":
		return displayHeadlessX11, nil
	case "nested-x11":
		return displayNestedX11, nil
	case "nested":
		return displayNestedWayland, nil
	default:
		return "", fmt.Errorf("unknown PF_TEST_DISPLAY_SERVER=%q", raw)
	}
}

func traceConfigFromEnv() (io.Writer, time.Duration) {
	delay := 0 * time.Millisecond
	enabled := envBool(os.Getenv("PF_TRACE_ACTIONS"))
	if raw := os.Getenv("PF_TRACE_DELAY"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			delay = parsed
			if parsed > 0 {
				enabled = true
			}
		}
	}
	if !enabled {
		return nil, 0
	}
	return os.Stderr, delay
}

func envBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func newSuite(mode displayMode) (*suite, error) {
	s := &suite{mode: mode}
	traceWriter, traceDelay := traceConfigFromEnv()
	var targetOption perfuncted.Option
	switch mode {
	case displayHeadlessX11:
		display, stop, err := startHeadlessX11Session()
		if err != nil {
			return nil, err
		}
		s.addCleanup(stop)
		s.rt = configureX11Runtime(display)
		targetOption = perfuncted.WithTarget(
			perfuncted.EnvironmentTarget(s.rt.EnvList()),
		)
	case displayNestedX11:
		if os.Getenv("DISPLAY") == "" {
			display, stop, err := x11test.StartXvfb()
			if err != nil {
				return nil, fmt.Errorf("start nested x11 host: %w", err)
			}
			os.Setenv("DISPLAY", display)
			s.addCleanup(stop)
		}
		display, stop, err := startNestedX11Session()
		if err != nil {
			_ = s.Close()
			return nil, err
		}
		s.addCleanup(stop)
		s.rt = configureX11Runtime(display)
		targetOption = perfuncted.WithTarget(
			perfuncted.EnvironmentTarget(s.rt.EnvList()),
		)
	case displayHeadlessWayland:
		targetOption = perfuncted.WithHeadless(
			sessionConfig("headless-wayland"),
		)
	case displayNestedWayland:
		if env.Current().SocketPath() == "" {
			hostSession, err := perfuncted.Open(
				perfuncted.WithStartupContext(context.Background()), perfuncted.Optional(),
				perfuncted.WithHeadless(
					sessionConfig("nested-wayland-host"),
				),
			)
			if err != nil {
				return nil, fmt.Errorf("start nested wayland host: %w", err)
			}
			s.addCleanup(func() {
				_ = hostSession.Close()
			})
			s.rt = configureWaylandRuntime(hostSession)
		}
		targetOption = perfuncted.WithNested(
			sessionConfig("nested-wayland-inner"),
		)
	default:
		return nil, fmt.Errorf("unknown PF_TEST_DISPLAY_SERVER=%q", mode)
	}

	options := []perfuncted.Option{
		targetOption,
		perfuncted.Require(
			perfuncted.CapabilityScreen,
			perfuncted.CapabilityInput,
			perfuncted.CapabilityWindows,
			perfuncted.CapabilityOutputs,
			perfuncted.CapabilityClipboard,
		),
	}
	if envBool(os.Getenv("PF_REQUIRE_ACCESSIBILITY")) {
		options = append(options, perfuncted.Require(perfuncted.CapabilityAccessibility))
	} else {
		options = append(options, perfuncted.Optional(perfuncted.CapabilityAccessibility))
	}
	if traceWriter != nil {
		options = append(
			options,
			perfuncted.WithTrace(true),
			perfuncted.WithTraceOut(traceWriter),
		)
	}
	if traceDelay > 0 {
		options = append(options, perfuncted.WithTraceDelay(traceDelay))
	}
	pf, err := perfuncted.Open(append([]perfuncted.Option{perfuncted.WithStartupContext(context.Background()), perfuncted.Optional()}, options...)...)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	s.pf = pf
	s.rt = env.FromEnviron(pf.Env())
	return s, nil
}

func (s *suite) addCleanup(fn func()) {
	if fn != nil {
		s.cleanups = append(s.cleanups, fn)
	}
}

func sessionConfig(role string) perfuncted.SessionConfig {
	return perfuncted.SessionConfig{
		Resolution: image.Pt(1024, 768),
		LogDir:     sessionLogDir(role),
	}
}

func sessionLogDir(role string) string {
	return filepath.Join(os.TempDir(), "perfuncted-logs", fmt.Sprintf("%s-%d", role, os.Getpid()))
}

func configureX11Runtime(display string) env.Runtime {
	os.Setenv("DISPLAY", display)
	os.Unsetenv("WAYLAND_DISPLAY")
	os.Unsetenv("XDG_RUNTIME_DIR")
	os.Unsetenv("DBUS_SESSION_BUS_ADDRESS")
	os.Unsetenv("SWAYSOCK")
	os.Setenv("XDG_SESSION_TYPE", "x11")
	os.Setenv("GDK_BACKEND", "x11")
	os.Setenv("QT_QPA_PLATFORM", "xcb")
	return env.Current().Without(
		"WAYLAND_DISPLAY",
		"XDG_RUNTIME_DIR",
		"DBUS_SESSION_BUS_ADDRESS",
		"SWAYSOCK",
		"HYPRLAND_INSTANCE_SIGNATURE",
	).With("DISPLAY", display).With("XDG_SESSION_TYPE", "x11").With("GDK_BACKEND", "x11").With("QT_QPA_PLATFORM", "xcb")
}

func configureWaylandRuntime(sess *perfuncted.Session) env.Runtime {
	runtime := env.FromEnviron(sess.Env())
	os.Setenv("XDG_RUNTIME_DIR", runtime.Get("XDG_RUNTIME_DIR"))
	os.Setenv("WAYLAND_DISPLAY", runtime.Get("WAYLAND_DISPLAY"))
	os.Setenv(
		"DBUS_SESSION_BUS_ADDRESS",
		runtime.Get("DBUS_SESSION_BUS_ADDRESS"),
	)
	os.Unsetenv("DISPLAY")
	return runtime
}

func (s *suite) Close() error {
	var errs []error
	if s.pf != nil {
		errs = append(errs, s.pf.Close())
	}
	for i := len(s.cleanups) - 1; i >= 0; i-- {
		s.cleanups[i]()
	}
	return joinErrors(errs...)
}

func terminateCmd(cmd *exec.Cmd, timeout time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-done:
		case <-time.After(timeout):
		}
	}
}

func joinErrors(errs ...error) error {
	var out []error
	for _, err := range errs {
		if err != nil {
			out = append(out, err)
		}
	}
	switch len(out) {
	case 0:
		return nil
	case 1:
		return out[0]
	default:
		return errors.Join(out...)
	}
}

func startHeadlessX11Session() (display string, stop func(), err error) {
	if _, err := executil.LookPath("openbox"); err != nil {
		return "", nil, fmt.Errorf("x11 integration requires openbox: %w", err)
	}

	display, stopXvfb, err := x11test.StartXvfb()
	if err != nil {
		return "", nil, err
	}

	openbox, err := startOpenbox(display)
	if err != nil {
		stopXvfb()
		return "", nil, err
	}

	stop = func() {
		terminateCmd(openbox, 2*time.Second)
		stopXvfb()
	}
	return display, stop, nil
}

func startNestedX11Session() (display string, stop func(), err error) {
	if _, err := executil.LookPath("openbox"); err != nil {
		return "", nil, fmt.Errorf("x11 integration requires openbox: %w", err)
	}

	display, stopXephyr, err := x11test.StartXephyr(os.Getenv("DISPLAY"))
	if err != nil {
		return "", nil, err
	}

	openbox, err := startOpenbox(display)
	if err != nil {
		stopXephyr()
		return "", nil, err
	}

	stop = func() {
		terminateCmd(openbox, 2*time.Second)
		stopXephyr()
	}
	return display, stop, nil
}

const openboxReady = "perfuncted-openbox-ready"

func startOpenbox(display string) (*exec.Cmd, error) {
	// Openbox runs its startup command after initializing the window manager.
	// Wait for that signal before launching clients, even on slow CI hosts.
	openbox := exec.Command("openbox", "--startup", "echo "+openboxReady)
	openbox.Env = append(os.Environ(), "DISPLAY="+display)
	openbox.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	openbox.Stderr = os.Stderr
	output, writer, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open openbox output: %w", err)
	}
	openbox.Stdout = writer
	err = openbox.Start()
	writer.Close()
	if err != nil {
		output.Close()
		return nil, fmt.Errorf("start openbox: %w", err)
	}
	ready := make(chan error, 1)
	go func() {
		defer output.Close()
		ready <- readOpenboxReady(output)
		_, _ = io.Copy(io.Discard, output)
	}()
	select {
	case err = <-ready:
	case <-time.After(15 * time.Second):
		err = context.DeadlineExceeded
	}
	if err != nil {
		terminateCmd(openbox, 2*time.Second)
		return nil, fmt.Errorf("wait for openbox startup: %w", err)
	}
	return openbox, nil
}

func readOpenboxReady(output io.Reader) error {
	lines := bufio.NewScanner(output)
	for lines.Scan() {
		if lines.Text() == openboxReady {
			return nil
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestOpenboxStartupSignal(t *testing.T) {
	if err := readOpenboxReady(strings.NewReader("menu warning\n" + openboxReady + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := readOpenboxReady(strings.NewReader("missing " + openboxReady + "\n")); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected EOF without startup signal, got %v", err)
	}
}

func TestIntegration(t *testing.T) {
	s := mustSuite(t)
	t.Run(string(s.mode), func(t *testing.T) {
		t.Run("probe", func(t *testing.T) { runProbe(t, s) })
		t.Run("screen", func(t *testing.T) { runScreenSmoke(t, s) })
		if s.mode == displayHeadlessWayland || s.mode == displayHeadlessX11 {
			t.Run("screen-watch", func(t *testing.T) { runScreenWatchSmoke(t, s) })
		}
		for _, app := range requiredApps(t) {
			app := app
			if app.isBrowser {
				t.Run(app.name, func(t *testing.T) { runBrowserScenario(t, s, app) })
			} else {
				t.Run(app.name, func(t *testing.T) { runEditorScenario(t, s, app) })
			}
		}
	})
}

func TestSessionLifecycle(t *testing.T) {
	session, err := perfuncted.Open(
		perfuncted.WithStartupContext(context.Background()), perfuncted.Optional(),
		perfuncted.WithHeadless(perfuncted.SessionConfig{
			Resolution: image.Pt(1024, 768),
		}),
		perfuncted.Require(
			perfuncted.CapabilityScreen,
			perfuncted.CapabilityInput,
			perfuncted.CapabilityWindows,
		),
		perfuncted.Optional(perfuncted.CapabilityAccessibility),
	)
	if err != nil {
		t.Fatalf("session lifecycle requires sway/dbus/wl-paste: %v", err)
	}
	t.Cleanup(func() {
		_ = session.Close()
	})
	if status := session.Capability(perfuncted.CapabilityAccessibility); !status.Requested || status.Required {
		t.Fatalf("lifecycle session must request accessibility optionally: %+v", status)
	}

	apps := requiredApps(t)
	if len(apps) == 0 {
		t.Fatal("no supported apps found in PATH")
	}
	app := apps[0]
	for _, candidate := range apps {
		if candidate.saveFile != "" {
			app = candidate
			break
		}
	}

	application, err := session.WithContext(context.Background()).Launch(
		perfuncted.Command{
			Name:   app.launch[0],
			Args:   app.launch[1:],
			Env:    env.Merge(os.Environ(), app.extraEnvFor(displayHeadlessWayland)...),
			Stdout: os.Stderr,
			Stderr: os.Stderr,
		},
	)
	if err != nil {
		t.Fatalf("launch %s: %v", app.name, err)
	}
	windowCtx, cancelWindow := context.WithTimeout(
		context.Background(),
		30*time.Second,
	)
	defer cancelWindow()
	target, err := application.WithContext(windowCtx).WaitForWindow(
		window.Match{TitleContains: app.winMatch},
	)
	if err != nil {
		t.Fatalf("wait for %s window: %v", app.name, err)
	}
	initialID := target.ID()
	if err := target.WithContext(context.Background()).Activate(); err != nil {
		t.Fatalf("activate %s: %v", app.name, err)
	}
	// Give the editor a moment to fully focus before typing.
	time.Sleep(1 * time.Second)
	if err := session.Input().WithContext(context.Background()).SendKeys("session test"); err != nil {
		t.Fatalf("type: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := target.WithContext(context.Background()).Info(); err != nil {
		t.Fatalf("refresh stable window after title/state change: %v", err)
	}
	if target.ID() != initialID {
		t.Fatalf(
			"window ID changed from %s to %s",
			initialID,
			target.ID(),
		)
	}

	if err := session.Close(); err != nil {
		t.Fatalf("close session: %v", err)
	}
	waitCtx, cancelWait := context.WithTimeout(
		context.Background(),
		5*time.Second,
	)
	defer cancelWait()
	if err := application.WithContext(waitCtx).Wait(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("wait for reaped application: %v", err)
		}
	}
}

func mustSuite(t *testing.T) *suite {
	t.Helper()
	if currentSuite == nil {
		t.Fatal("integration suite was not initialized")
	}
	return currentSuite
}

func runProbe(t *testing.T, s *suite) {
	t.Helper()
	if got := compositorKind(s.rt); got == "" {
		t.Fatal("expected compositor detection to produce a value")
	}
	if len(screen.ProbeRuntime(s.rt)) == 0 {
		t.Fatal("screen probe returned no results")
	}
	if len(input.ProbeRuntime(s.rt)) == 0 {
		t.Fatal("input probe returned no results")
	}
	if len(window.ProbeRuntime(s.rt)) == 0 {
		t.Fatal("window probe returned no results")
	}
	status := s.pf.Capability(perfuncted.CapabilityAccessibility)
	if !status.Requested || status.Required {
		t.Fatalf("accessibility should be requested as optional: %+v", status)
	}
	if status.Available && !status.Supports("snapshot") {
		t.Fatalf("available accessibility backend did not advertise snapshot: %+v", status)
	}
	if !status.Available {
		t.Logf("AT-SPI unavailable in managed %s session (optional): %v", s.mode, status.Failure)
	}
}

func compositorKind(rt env.Runtime) string {
	if rt.Get("WAYLAND_DISPLAY") != "" {
		return "wayland"
	}
	if rt.Display() != "" {
		return "x11"
	}
	return ""
}

func runScreenSmoke(t *testing.T, s *suite) {
	t.Helper()
	ctx := context.Background()
	w, h, err := s.pf.Screen().WithContext(ctx).Resolution()
	if err != nil {
		t.Fatalf("resolution: %v", err)
	}
	if w <= 0 || h <= 0 {
		t.Fatalf("resolution returned invalid size %dx%d", w, h)
	}

	rect := image.Rect(0, 0, min(w, 200), min(h, 200))
	img, err := s.pf.Screen().WithContext(ctx).Grab(rect)
	if err != nil {
		t.Fatalf("grab: %v", err)
	}
	if _, err := s.pf.Screen().WithContext(ctx).GrabRegionHash(rect); err != nil {
		t.Fatalf("grab hash: %v", err)
	}
	// Grab hash of full screen
	fullScreenRect := image.Rect(0, 0, w, h)
	if _, err := s.pf.Screen().WithContext(ctx).GrabRegionHash(fullScreenRect); err != nil {
		t.Fatalf("grab full hash: %v", err)
	}

	tmp := filepath.Join(t.TempDir(), "capture.png")
	if err := s.pf.Screen().WithContext(ctx).CaptureRegion(rect, tmp); err != nil {
		t.Fatalf("capture region: %v", err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("capture region output missing: %v", err)
	}
	if _, err := s.pf.Screen().WithContext(ctx).GetPixel(rect.Min.X, rect.Min.Y); err != nil {
		t.Fatalf("get pixel: %v", err)
	}
	if _, err := s.pf.Screen().WithContext(ctx).GetMultiplePixels([]image.Point{{rect.Min.X, rect.Min.Y}}); err != nil {
		t.Fatalf("get multiple pixels: %v", err)
	}

	ctxWait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := s.pf.Screen().WithContext(ctxWait).WaitForFn(rect, func(_ context.Context, i image.Image) bool { return i != nil }, 100*time.Millisecond); err != nil {
		t.Fatalf("wait for fn: %v", err)
	}

	pt, err := s.pf.Screen().WithContext(ctx).FindColor(rect, colorAt(img, rect.Min.X, rect.Min.Y), 0)
	if err != nil {
		t.Fatalf("find color: %v", err)
	}
	if !pt.In(rect) {
		t.Fatalf("find color returned point outside rect: %v", pt)
	}

	refRect := image.Rect(rect.Min.X, rect.Min.Y, min(rect.Min.X+20, rect.Max.X), min(rect.Min.Y+20, rect.Max.Y))
	ref, err := s.pf.Screen().WithContext(ctx).Grab(refRect)
	if err == nil {
		// WaitWithTolerance is not exposed; skip advanced tolerance testing
		_ = ref
	}
}

// Verifier centralizes test assertions about application state (screen, window, etc.)
type Verifier struct {
	t  *testing.T
	pf *perfuncted.Session
}

// captureFailure saves a full-screen snapshot for debugging when a test fails.
func (v *Verifier) captureFailure(label string) {
	v.t.Helper()
	path := filepath.Join(v.t.TempDir(), fmt.Sprintf("fail-%s-%d.png", label, time.Now().UnixNano()))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	v.t.Cleanup(cancel)
	done := make(chan struct{})
	v.t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		w, h, err := v.pf.Screen().WithContext(ctx).Resolution()
		if err != nil {
			v.t.Logf("failed to resolve screen for failure capture: %v", err)
			return
		}
		if err := v.pf.Screen().WithContext(ctx).CaptureRegion(image.Rect(0, 0, w, h), path); err != nil {
			v.t.Logf("failed to capture screen snapshot on failure: %v", err)
			return
		}
		v.t.Logf("Snapshot saved to: %s", path)
	}()
}

// VerifyStableRegion polls a region until it stabilizes, then performs a final validation grab.
func (v *Verifier) VerifyStableRegion(ctx context.Context, label string, rect image.Rectangle) {
	v.t.Helper()
	_, waitErr := find.WaitForNoChange(ctx, scopedScreenshotter{v.pf.Screen()}, rect, 3, 100*time.Millisecond, nil)
	if _, err := v.pf.Screen().WithContext(ctx).Grab(rect); err != nil {
		v.captureFailure(label)
		v.t.Fatalf("%s: failed to grab region %v: %v", label, rect, err)
	}
	if waitErr != nil {
		v.captureFailure(label)
		v.t.Fatalf("%s: wait for region %v to settle: %v", label, rect, waitErr)
	}
}

// WaitForState blocks until a condition is met within a region.
func (v *Verifier) WaitForState(ctx context.Context, label string, rect image.Rectangle, check func(context.Context, image.Image) bool) {
	v.t.Helper()
	if _, err := v.pf.Screen().WithContext(ctx).WaitForFn(rect, check, 100*time.Millisecond); err != nil {
		v.captureFailure(label)
		v.t.Fatalf("%s: condition not met within timeout: %v", label, err)
	}
}

func runEditorScenario(t *testing.T, s *suite, app appSpec) {
	t.Helper()
	saveFile := app.saveFile
	if saveFile == "" {
		saveFile = filepath.Join(t.TempDir(), app.name+".txt")
	}
	if err := os.WriteFile(saveFile, nil, 0o644); err != nil {
		t.Fatalf("create %s: %v", saveFile, err)
	}

	cmd, err := launchApp(s.rt, app, app.extraEnvFor(s.mode)...)
	if err != nil {
		t.Fatalf("launch %s: %v", app.name, err)
	}
	t.Cleanup(func() {
		terminateCmd(cmd, 5*time.Second)
		_ = os.Remove(saveFile)
	})

	if _, err := waitForWindow(s.pf, app.winMatch, 60*time.Second); err != nil {
		t.Fatalf("wait for %s window: %v", app.name, err)
	}
	ctx := context.Background()

	if err := activateWindow(s.pf, ctx, app.winMatch); err != nil {
		t.Fatalf("activate %s: %v", app.name, err)
	}

	if err := prepareEditorWindow(s.pf, ctx, app.winMatch); err != nil {
		t.Fatalf("prepare editor window %v", err)
	}

	docName := filepath.Base(saveFile)
	docCtx, cancelDoc := context.WithTimeout(ctx, 20*time.Second)
	document, err := s.pf.Windows().WithContext(docCtx).Wait(
		window.Match{TitleContains: docName}, perfuncted.WaitEvery(100*time.Millisecond),
	)
	cancelDoc()
	if err != nil {
		t.Fatalf("wait for %s document title %q: %v", app.name, docName, err)
	}
	// A window manager may ignore an activation request while it applies
	// startup geometry. Verify focus on the exact document and re-request
	// it only while the same window remains unfocused.
	info, err := focusEditorDocument(ctx, document)
	if err != nil {
		t.Fatalf("focus %s document %q: %v", app.name, docName, err)
	}
	// The GTK3 regression checks physical input and persisted text. Its
	// accessibility provider can stall; AT-SPI has dedicated certification.
	if app.name != "pluma" {
		exerciseEditorAccessibility(t, s, info, app)
	}
	rect := image.Rect(info.X, info.Y, info.X+info.W, info.Y+info.H)
	if rect.Empty() {
		t.Fatal("geometry returned empty rect")
	}
	screenW, screenH, err := s.pf.Screen().WithContext(ctx).Resolution()
	if err != nil {
		t.Fatalf("resolution: %v", err)
	}
	captureRect := rect.Intersect(image.Rect(0, 0, screenW, screenH))
	if captureRect.Empty() {
		t.Fatalf("capture rect %v fell outside the screen %dx%d", rect, screenW, screenH)
	}

	if _, err := focusEditorDocument(ctx, document); err != nil {
		t.Fatalf("activate before typing: %v", err)
	}

	typingRect := image.Rect(
		rect.Min.X+rect.Dx()/4,
		rect.Min.Y+rect.Dy()/4,
		rect.Min.X+3*rect.Dx()/4,
		rect.Min.Y+3*rect.Dy()/4,
	)
	if typingRect.Empty() {
		typingRect = captureRect
	}

	verify := Verifier{t: t, pf: s.pf}

	// Wait for editor focus to settle
	ctxFocus, cancelFocus := context.WithTimeout(ctx, 5*time.Second)
	defer cancelFocus()
	verify.VerifyStableRegion(ctxFocus, "post-focus", typingRect)

	if err := s.pf.Input().WithContext(ctx).SendKeys("Integration"); err != nil {
		t.Fatalf("text entry: %v", err)
	}
	// XTEST types only symbols in the active X keymap. Test literal shortcut
	// syntax on both backends and Unicode when Wayland supports it.
	literalMarker := "{ctrl+s}+A+B"
	if s.mode == displayHeadlessWayland || s.mode == displayNestedWayland {
		literalMarker = "{ctrl+s}+é"
	}
	// The same controlled editor also validates the public window-targeted
	// batch path against fresh focus/identity observations and saved text.
	currentWindow, err := findWindowInfo(s.pf, ctx, app.winMatch)
	if err != nil {
		t.Fatalf("refresh controlled editor window for scoped entry: %v", err)
	}
	if err := s.pf.WithContext(ctx).Window(currentWindow.Title).Do(perfuncted.Type(literalMarker)); err != nil {
		t.Fatalf("window-scoped literal batch entry: %v: %v", err, errors.Unwrap(err))
	}

	// Wait for text input settle
	ctxType, cancelType := context.WithTimeout(ctx, 5*time.Second)
	defer cancelType()
	verify.VerifyStableRegion(ctxType, "post-typing", typingRect)

	if _, err := s.pf.Screen().WithContext(ctx).GrabRegionHash(captureRect); err != nil {
		t.Fatalf("grab hash: %v", err)
	}
	if _, err := s.pf.Screen().WithContext(ctx).GetMultiplePixels([]image.Point{{captureRect.Min.X, captureRect.Min.Y}, {captureRect.Min.X + 1, captureRect.Min.Y + 1}}); err != nil {
		t.Fatalf("get multiple pixels: %v", err)
	}
	if _, err := s.pf.Screen().WithContext(ctx).GetPixel(captureRect.Min.X, captureRect.Min.Y); err != nil {
		t.Fatalf("get pixel: %v", err)
	}
	// Use a tiny 10x10 region at the center of the window for pixel
	// scanning. Large regions are fragile — any cursor blink or compositor
	// redraw changes the hash. A small stable patch is all we need.
	cx := rect.Min.X + rect.Dx()/2
	cy := rect.Min.Y + rect.Dy()/2
	tinyRect := image.Rect(cx-5, cy-5, cx+5, cy+5)
	tinyImg, err := s.pf.Screen().WithContext(ctx).Grab(tinyRect)
	if err != nil {
		t.Fatalf("grab tiny rect: %v", err)
	}
	scanCtx, scanCancel := context.WithTimeout(ctx, 5*time.Second)
	defer scanCancel()
	if _, err := s.pf.Screen().WithContext(scanCtx).ScanFor([]image.Rectangle{tinyRect}, []uint32{find.PixelHash(tinyImg, nil)}, 100*time.Millisecond); err != nil {
		t.Fatalf("scan for: %v", err)
	}

	marker := "pf-" + app.name + "-integration"
	// Paste sets the clipboard and then injects Ctrl+V. Replacing the same
	// selection twice in quick succession can cancel GTK3 paste reads.
	if err := s.pf.WithContext(ctx).Paste(marker); err != nil {
		t.Fatalf("paste: %v", err)
	}
	// Wayland clipboard reads are asynchronous. Allow the target editor to
	// consume the selection and settle before Ctrl+S can preempt that read.
	ctxPaste, cancelPaste := context.WithTimeout(ctx, 5*time.Second)
	defer cancelPaste()
	verify.VerifyStableRegion(ctxPaste, "post-paste", typingRect)
	if got, err := s.pf.Clipboard().WithContext(ctx).Get(); err != nil || got != marker {
		t.Fatalf("clipboard get after paste = %q, %v", got, err)
	}

	if _, err := focusEditorDocument(ctx, document); err != nil {
		t.Fatalf("activate before save: %v", err)
	}
	if err := s.pf.Input().WithContext(ctx).SendKeys("{ctrl+s}"); err != nil {
		t.Fatalf("ctrl+s: %v", err)
	}
	savedText, err := waitForFileContains(context.Background(), saveFile, "Integration", 10*time.Second)
	if err != nil {
		t.Fatalf("wait for save file %q contents: %v", saveFile, err)
	}
	if !strings.Contains(savedText, "Integration") {
		t.Fatalf("saved file %q does not contain typed text", saveFile)
	}
	if !strings.Contains(savedText, literalMarker) {
		t.Fatalf("saved file %q is missing literal batch input", saveFile)
	}
	if !strings.Contains(savedText, marker) {
		t.Fatalf("saved file %q is missing clipboard-pasted marker %q", saveFile, marker)
	}

	if err := resizeWindow(s.pf, ctx, app.winMatch, 800, 600); err != nil {
		t.Fatalf("resize: %v", err)
	}
	if err := closeWindow(s.pf, ctx, app.winMatch); err != nil {
		t.Fatalf("close window: %v", err)
	}
	if err := waitForWindowClose(s.pf, app.winMatch, 30*time.Second); err != nil {
		t.Fatalf("wait for window close: %v", err)
	}
}

// exerciseEditorAccessibility combines the authoritative managed-window
// identity, AT-SPI subtree, typed mutation, and an independent physical/pixel
// path. It remains optional for minimal managed images that do not expose the
// editor's accessibility implementation.
func exerciseEditorAccessibility(t *testing.T, s *suite, info window.Info, app appSpec) {
	t.Helper()
	if !s.pf.Has(perfuncted.CapabilityAccessibility) {
		t.Logf("AT-SPI unavailable for %s; physical editor coverage remains active", app.name)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	scope, err := s.pf.Accessibility().WithContext(ctx).AccessibilityWindow(accessibility.WindowTarget{ID: info.NativeID, Title: info.Title, PID: info.PID, AppID: info.AppID, Bounds: accessibility.Rect{X: info.X, Y: info.Y, Width: info.W, Height: info.H}, Active: info.Active})
	if err != nil {
		if errors.Is(err, accessibility.ErrNotFound) || errors.Is(err, accessibility.ErrUnsupported) || errors.Is(err, accessibility.ErrDisconnected) || isAccessibilityTemporarilyUnavailable(err) {
			t.Logf("AT-SPI window correlation unavailable for %s: %v", app.name, err)
			return
		}
		t.Fatalf("AT-SPI window correlation for %s: %v", app.name, err)
	}
	snapshot, err := s.pf.Accessibility().WithContext(ctx).Snapshot(scope.Root, accessibility.SnapshotOptions{MaxDepth: 12, MaxNodes: 2048, MaxTextBytes: 1024})
	if err != nil {
		t.Fatalf("AT-SPI %s scoped snapshot: %v", app.name, err)
	}
	if snapshot.Root.ID != scope.Root || snapshot.Generation != scope.Root.Generation {
		t.Fatalf("AT-SPI %s scope generation/root mismatch: scope=%+v snapshot=%+v", app.name, scope, snapshot)
	}
	entries, err := s.pf.Accessibility().WithContext(ctx).Find(scope.Root, accessibility.Query{Role: "text"}, accessibility.SnapshotOptions{MaxDepth: 12, MaxNodes: 2048, MaxTextBytes: 1024})
	if err != nil || len(entries) == 0 {
		entries, err = s.pf.Accessibility().WithContext(ctx).Find(scope.Root, accessibility.Query{Role: "entry"}, accessibility.SnapshotOptions{MaxDepth: 12, MaxNodes: 2048, MaxTextBytes: 1024})
	}
	if err != nil || len(entries) == 0 {
		t.Logf("AT-SPI %s exposes no editable text node (mutation skipped): %v", app.name, err)
		return
	}
	entry := entries[0]
	if err := s.pf.Accessibility().WithContext(ctx).FocusNode(entry.ID); err != nil && !errors.Is(err, accessibility.ErrUnsupported) && !errors.Is(err, accessibility.ErrMutationRejected) && !errors.Is(err, accessibility.ErrDisconnected) && !isAccessibilityTemporarilyUnavailable(err) {
		t.Fatalf("AT-SPI %s focus: %v", app.name, err)
	} else if err != nil {
		t.Logf("AT-SPI %s focus not completed: %v", app.name, err)
	}
	marker := "AT-SPI-" + app.name
	if err := s.pf.Accessibility().WithContext(ctx).ReplaceEditableText(entry.ID, marker); err != nil {
		if errors.Is(err, accessibility.ErrUnsupported) || errors.Is(err, accessibility.ErrMutationRejected) || errors.Is(err, accessibility.ErrDisconnected) || isAccessibilityTemporarilyUnavailable(err) {
			t.Logf("AT-SPI %s editable mutation skipped: %v", app.name, err)
			return
		}
		t.Fatalf("AT-SPI %s editable mutation: %v", app.name, err)
	}
	updated, err := retryChangedSnapshot(ctx, func() (accessibility.Snapshot, error) {
		return s.pf.Accessibility().WithContext(ctx).Snapshot(scope.Root, accessibility.SnapshotOptions{MaxDepth: 12, MaxNodes: 2048, MaxTextBytes: 1024, Fresh: true})
	})
	if err != nil {
		if errors.Is(err, accessibility.ErrStaleGeneration) || errors.Is(err, accessibility.ErrStaleNode) || errors.Is(err, accessibility.ErrDisconnected) || isAccessibilityTemporarilyUnavailable(err) || strings.Contains(strings.ToLower(err.Error()), "generation") {
			t.Logf("AT-SPI %s post-mutation snapshot unavailable: %v", app.name, err)
			return
		}
		t.Fatalf("AT-SPI %s post-mutation snapshot: %v", app.name, err)
	}
	foundMarker := false
	for _, node := range updated.Nodes {
		if strings.Contains(node.Text, marker) {
			foundMarker = true
			break
		}
	}
	if !foundMarker {
		t.Logf("AT-SPI %s mutation completed but protected/provider text did not echo; physical and file verification remain authoritative", app.name)
	}
}

// Retry only the observation, never the editor mutation. Concurrent provider
// updates invalidate a snapshot but do not invalidate a completed dispatch.
func retryChangedSnapshot(ctx context.Context, read func() (accessibility.Snapshot, error)) (accessibility.Snapshot, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return accessibility.Snapshot{}, err
		}
		snapshot, err := read()
		if !errors.Is(err, accessibility.ErrObservationChanged) {
			return snapshot, err
		}
		select {
		case <-ctx.Done():
			return accessibility.Snapshot{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func TestRetryChangedSnapshot(t *testing.T) {
	t.Run("transient observation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		calls := 0
		snapshot, err := retryChangedSnapshot(ctx, func() (accessibility.Snapshot, error) {
			calls++
			if calls == 1 {
				return accessibility.Snapshot{}, accessibility.ErrObservationChanged
			}
			return accessibility.Snapshot{Generation: 7}, nil
		})
		if err != nil || calls != 2 || snapshot.Generation != 7 {
			t.Fatalf("calls=%d snapshot=%+v err=%v", calls, snapshot, err)
		}
	})
	t.Run("permanent error", func(t *testing.T) {
		calls := 0
		_, err := retryChangedSnapshot(context.Background(), func() (accessibility.Snapshot, error) {
			calls++
			return accessibility.Snapshot{}, accessibility.ErrStaleNode
		})
		if !errors.Is(err, accessibility.ErrStaleNode) || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		_, err := retryChangedSnapshot(ctx, func() (accessibility.Snapshot, error) {
			calls++
			cancel()
			return accessibility.Snapshot{}, accessibility.ErrObservationChanged
		})
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	})
}

func runBrowserScenario(t *testing.T, s *suite, app appSpec) {
	t.Helper()
	cmd, err := launchApp(s.rt, app, app.extraEnvFor(s.mode)...)
	if err != nil {
		t.Fatalf("launch %s: %v", app.name, err)
	}
	t.Cleanup(func() {
		terminateCmd(cmd, 5*time.Second)
	})

	if _, err := waitForWindow(s.pf, app.winMatch, 90*time.Second); err != nil {
		t.Fatalf("wait for browser window: %v", err)
	}
	ctx := context.Background()
	if err := activateWindow(s.pf, ctx, app.winMatch); err != nil {
		t.Fatalf("activate browser: %v", err)
	}

	if err := s.pf.Input().WithContext(ctx).SendKeys("{ctrl+l}"); err != nil {
		t.Fatalf("ctrl+l: %v", err)
	}
	if err := s.pf.WithContext(ctx).Paste("about:support"); err != nil {
		t.Fatalf("type address: %v", err)
	}
	if err := s.pf.Input().WithContext(ctx).SendKeys("{enter}"); err != nil {
		t.Fatalf("return: %v", err)
	}

	rect := image.Rect(0, 0, 100, 100)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := find.WaitForNoChange(ctx, scopedScreenshotter{s.pf.Screen()}, rect, 3, 500*time.Millisecond, nil); err != nil {
		t.Fatalf("wait for stable: %v", err)
	}
}

func launchApp(rt env.Runtime, app appSpec, extraEnv ...string) (*exec.Cmd, error) {
	args := append([]string{}, app.launch[1:]...)
	if app.saveFile != "" && !app.isBrowser {
		args = append(args, app.saveFile)
	}
	if app.name == "firefox" {
		profileDir, err := os.MkdirTemp("", "perfuncted-firefox-profile-")
		if err != nil {
			return nil, err
		}
		args = append(args, "--profile", profileDir)
		extraEnv = append(extraEnv, "MOZ_DISABLE_CONTENT_SANDBOX=1")
		if rt.SocketPath() != "" {
			extraEnv = append(extraEnv, "MOZ_ENABLE_WAYLAND=1")
		}
	}

	baseEnv := rt.EnvList()
	path, err := executil.LookPath(app.launch[0])
	if err != nil {
		return nil, err
	}
	cmd := executil.CommandContext(context.Background(), path, args...)
	cmd.Env = env.Merge(baseEnv, extraEnv...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

func findWindowHandle(
	pf *perfuncted.Session,
	ctx context.Context,
	pattern string,
) (*perfuncted.Window, error) {
	return pf.Windows().WithContext(ctx).Find(
		window.Match{TitleContains: pattern},
	)
}

func findWindowInfo(
	pf *perfuncted.Session,
	ctx context.Context,
	pattern string,
) (window.Info, error) {
	target, err := findWindowHandle(pf, ctx, pattern)
	if err != nil {
		return window.Info{}, err
	}
	return target.WithContext(ctx).Info()
}

func activateWindow(
	pf *perfuncted.Session,
	ctx context.Context,
	pattern string,
) error {
	target, err := findWindowHandle(pf, ctx, pattern)
	if err != nil {
		return err
	}
	return target.WithContext(ctx).Activate()
}

func closeWindow(
	pf *perfuncted.Session,
	ctx context.Context,
	pattern string,
) error {
	target, err := findWindowHandle(pf, ctx, pattern)
	if err != nil {
		return err
	}
	return target.WithContext(ctx).Close()
}

func prepareEditorWindow(
	pf *perfuncted.Session,
	ctx context.Context,
	pattern string,
) error {
	target, err := findWindowHandle(pf, ctx, pattern)
	if err != nil {
		return err
	}
	if pf.Capability(perfuncted.CapabilityWindows).Supports("maximize") {
		return target.WithContext(ctx).Maximize()
	}
	// Sway has no distinct maximize operation; fullscreen is the available
	// way to give an editor the full output for this scenario.
	if pf.Capability(perfuncted.CapabilityWindows).Supports("fullscreen") {
		return target.WithContext(ctx).Fullscreen()
	}
	return target.WithContext(ctx).Maximize()
}

func resizeWindow(
	pf *perfuncted.Session,
	ctx context.Context,
	pattern string,
	width int,
	height int,
) error {
	target, err := findWindowHandle(pf, ctx, pattern)
	if err != nil {
		return err
	}
	return target.WithContext(ctx).Resize(width, height)
}

func listWindowInfos(
	pf *perfuncted.Session,
	ctx context.Context,
) ([]window.Info, error) {
	handles, err := pf.Windows().WithContext(ctx).List(window.Match{})
	if err != nil {
		return nil, err
	}
	infos := make([]window.Info, 0, len(handles))
	for _, handle := range handles {
		info, err := handle.WithContext(ctx).Info()
		if err != nil {
			return nil, err
		}
		infos = append(infos, info)
	}
	return infos, nil
}

func waitForWindow(
	pf *perfuncted.Session,
	pattern string,
	timeout time.Duration,
) (window.Info, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	target, err := pf.Windows().WithContext(ctx).Wait(
		window.Match{TitleContains: pattern},
		perfuncted.WaitEvery(500*time.Millisecond),
	)
	if err != nil {
		return window.Info{}, fmt.Errorf(
			"wait for window %q: %w",
			pattern,
			err,
		)
	}
	return target.WithContext(ctx).Info()
}

func waitForWindowClose(pf *perfuncted.Session, pattern string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	target, err := findWindowHandle(pf, ctx, pattern)
	if errors.Is(err, perfuncted.ErrWindowNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return target.WithContext(ctx).WaitClosed()
}

func waitForFileContains(ctx context.Context, path, want string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if strings.Contains(string(data), want) {
			return string(data), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func requiredApps(t *testing.T) []appSpec {
	t.Helper()
	pfx := os.Getenv("PF_TEST_PREFIX")
	if pfx == "" {
		pfx = "integration"
	}
	all := []appSpec{
		//qt5/qt6 supported on wayland and x11
		{
			name:     "kwrite",
			launch:   []string{"kwrite"},
			winMatch: "kwrite",
			saveFile: filepath.Join(os.TempDir(), pfx+"-kwrite.txt"),
		},
		// Gedit remains excluded from the general shared integration suite.
		//{
		//	name:     "gedit",
		//	launch:   []string{"gedit"},
		//	winMatch: "gedit",
		//	saveFile: filepath.Join(os.TempDir(), pfx+"-gedit.txt"),
		//},
		//qt5 supported on wayland and x11
		{
			name:     "featherpad",
			launch:   []string{"featherpad"},
			winMatch: "featherpad",
			saveFile: filepath.Join(os.TempDir(), pfx+"-featherpad.txt"),
		},
		//gtk4 supported on wayland and x11
		//{
		//	name:     "gnome-text-editor",
		//	launch:   []string{"gnome-text-editor"},
		//	winMatch: "gnome-text-editor",
		//	saveFile: filepath.Join(os.TempDir(), pfx+"-gnome-text-editor.txt"),
		//},
		//{
		//	name:      "firefox",
		//	launch:    []string{"firefox", "--no-remote", "--new-instance", "about:blank"},
		//	winMatch:  "firefox",
		//	isBrowser: true,
		//},
	}

	// GTK3 Wayland regression coverage: Pluma exercises shortcut-based
	// paste and save using the compositor-scoped keyboard backend.
	if currentSuite.mode == displayHeadlessWayland || currentSuite.mode == displayNestedWayland {
		all = append(all, appSpec{
			name:     "pluma",
			launch:   []string{"pluma"},
			winMatch: "pluma",
			saveFile: filepath.Join(os.TempDir(), pfx+"-pluma.txt"),
		})
	}
	for _, app := range all {
		candidates := []string{app.launch[0]}
		if len(app.launch) > 1 && app.launch[0] == "dbus-run-session" {
			candidates = append(candidates, app.launch[1])
		}
		for _, candidate := range candidates {
			if _, err := executil.LookPath(candidate); err != nil {
				t.Fatalf("%s integration requires %s in PATH: %v", app.name, candidate, err)
			}
		}
	}
	return all
}

func (a appSpec) extraEnvFor(mode displayMode) []string {
	envs := append([]string{}, a.extraEnv...)
	switch a.name {
	case "firefox":
		envs = append(envs, "MOZ_DISABLE_CONTENT_SANDBOX=1")
		if mode == displayHeadlessWayland || mode == displayNestedWayland {
			envs = append(envs, "MOZ_ENABLE_WAYLAND=1")
		}
	}
	if mode == displayHeadlessX11 || mode == displayNestedX11 {
		envs = append(envs, "GDK_BACKEND=x11", "QT_QPA_PLATFORM=xcb")
	}
	if mode == displayHeadlessWayland || mode == displayNestedWayland {
		envs = append(envs, "GDK_BACKEND=wayland", "QT_QPA_PLATFORM=wayland")
	}
	return envs
}

func isAccessibilityTemporarilyUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "disconnected") || strings.Contains(msg, "message recipient") || strings.Contains(msg, "no reply")
}

func colorAt(img image.Image, x, y int) color.RGBA {
	return color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
}
