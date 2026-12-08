package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

const title = "pf-benchctl-target"
const targetX, targetY = 250, 200

type fixture struct {
	Distractor uint32
	Display    string
	Window     uint32
}
type receipt struct {
	OK          bool               `json:"ok"`
	Value       *float64           `json:"value,omitempty"`
	Failure     string             `json:"failure,omitempty"`
	Message     string             `json:"message,omitempty"`
	Diagnostics map[string]float64 `json:"diagnostics,omitempty"`
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := dispatch(ctx, os.Args[1:])
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func emit(r receipt) error                 { return json.NewEncoder(os.Stdout).Encode(r) }
func failure(kind string, err error) error { return emit(receipt{Failure: kind, Message: err.Error()}) }
func dispatch(ctx context.Context, args []string) error {
	if len(args) > 2 && args[0] == "tools" {
		if err := loadTools(args[1]); err != nil {
			return err
		}
		args = args[2:]
	}
	if len(args) > 0 && args[0] == "manifest" {
		return manifest(ctx, args[1:])
	}
	if len(args) == 3 && args[0] == "serve" {
		return serve(ctx, args[1], args[2])
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if len(args) == 5 && args[0] == "hook" {
		if err := hook(ctx, args[1], args[2]); err != nil {
			return emit(receipt{Failure: "setup", Message: err.Error()})
		}
		return emit(receipt{OK: true})
	}
	if len(args) == 3 && args[0] == "sample" {
		return sample(ctx, args[1], args[2])
	}
	if len(args) == 3 && args[0] == "legacy" {
		return legacy(ctx, args[1], args[2])
	}
	return errors.New("usage: adapter hook ACTION DIR BIN WORKLOAD | sample BIN WORKLOAD | legacy BIN WORKLOAD | serve DIR OWNER")
}

func cleanEnv(dir, display string) error {
	if !regexp.MustCompile("^:[0-9]+$").MatchString(display) {
		return errors.New("invalid fixture display")
	}
	for _, k := range []string{"WAYLAND_DISPLAY", "WAYLAND_SOCKET", "SWAYSOCK", "DBUS_SESSION_BUS_ADDRESS", "KDE_FULL_SESSION", "XDG_CURRENT_DESKTOP", "GNOME_DESKTOP_SESSION_ID", "AT_SPI_BUS", "ATSPI_BUS_ADDRESS", "AT_SPI_BUS_ADDRESS", "DBUS_STARTER_ADDRESS", "DBUS_STARTER_BUS_TYPE", "GTK_MODULES", "PF_TRACE_ACTIONS", "PF_TRACE_DELAY", "PF_X11_INPUT_DELAY", "PF_WAYLAND_KEY_DELAY", "XDG_SESSION_DESKTOP"} {
		_ = os.Unsetenv(k)
	}
	for k, v := range map[string]string{"DISPLAY": display, "XAUTHORITY": filepath.Join(dir, "Xauthority"), "LC_ALL": "C", "XDG_SESSION_TYPE": "x11", "GDK_BACKEND": "x11", "NO_AT_BRIDGE": "1", "XDG_RUNTIME_DIR": filepath.Join(dir, "runtime"), "XDG_CONFIG_HOME": filepath.Join(dir, "config"), "XDG_CACHE_HOME": filepath.Join(dir, "cache")} {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	return nil
}
func unit(dir string) string {
	return fmt.Sprintf("pf-benchctl-%x.service", sha256.Sum256([]byte(dir)))
}
func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, e := cmd.Output()
	if e != nil {
		return b, fmt.Errorf("%s %v: %w: %s", name, args, e, strings.TrimSpace(stderr.String()))
	}
	return b, nil
}
func readFixture(dir string) (fixture, error) {
	var f fixture
	if !filepath.IsAbs(dir) {
		return f, errors.New("missing fixture directory")
	}
	b, e := os.ReadFile(filepath.Join(dir, "ready.json"))
	if e != nil {
		return f, e
	}
	if e := json.Unmarshal(b, &f); e != nil {
		return f, e
	}
	if f.Window == 0 || f.Distractor == 0 || f.Window == f.Distractor {
		return f, errors.New("missing fixture window")
	}
	return f, cleanEnv(dir, f.Display)
}

//nolint:gocyclo // Start, reset and stop each prove their own fixture postcondition.
func hook(ctx context.Context, action, dir string) error {
	if !filepath.IsAbs(dir) {
		return errors.New("fixture directory must be absolute")
	}
	switch action {
	case "start":
		owner := os.Getenv("BENCHCTL_FIXTURE_OWNER")
		if !ownerAlive(owner) {
			return errors.New("fixture owner not verified")
		}
		self, e := os.Executable()
		if e != nil {
			return e
		}
		_, e = run(ctx, toolPath("systemd-run"), "--user", "--quiet", "--collect", "--unit="+unit(dir), "--property=RuntimeMaxSec=1800", "--property=TimeoutStopSec=5s", "--property=KillMode=control-group", "--property=StandardOutput=append:"+filepath.Join(dir, "server.log"), "--property=StandardError=append:"+filepath.Join(dir, "server.log"), self, "tools", toolsJSON, "serve", dir, owner)
		if e != nil {
			return e
		}
		for ctx.Err() == nil {
			if f, e := readFixture(dir); e == nil {
				return verifyState(ctx, f, 40, 40)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		}
		return ctx.Err()
	case "reset":
		f, e := readFixture(dir)
		if e != nil {
			return e
		}
		if _, e = run(ctx, toolPath("xdotool"), "windowactivate", "--sync", strconv.FormatUint(uint64(f.Window), 10), "mousemove", "40", "40"); e != nil {
			return e
		}
		return verifyState(ctx, f, 40, 40)
	case "stop":
		_, stopErr := run(ctx, toolPath("systemctl"), "--user", "stop", unit(dir))
		b, e := run(ctx, toolPath("systemctl"), "--user", "show", "--property=LoadState", "--property=ActiveState", unit(dir))
		s := string(b)
		if strings.Contains(s, "ActiveState=inactive") && (strings.Contains(s, "LoadState=not-found") || e == nil) {
			return nil
		}
		if e == nil && strings.Contains(s, "ActiveState=failed") {
			return nil
		}
		return fmt.Errorf("fixture not proved stopped: %w; %w; %s", stopErr, e, s)
	default:
		return errors.New("unknown fixture action")
	}
}
func createAuthority(dir string) error {
	var cookie [16]byte
	if _, e := rand.Read(cookie[:]); e != nil {
		return e
	}
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, uint16(65535))
	for _, v := range [][]byte{nil, nil, []byte("MIT-MAGIC-COOKIE-1"), cookie[:]} {
		_ = binary.Write(&buf, binary.BigEndian, uint16(len(v)))
		buf.Write(v)
	}
	return os.WriteFile(filepath.Join(dir, "Xauthority"), buf.Bytes(), 0600)
}

//nolint:gocyclo // The fixture owns both processes, readiness and cleanup in a single ordered lifetime.
func serve(ctx context.Context, dir, owner string) error {
	if !ownerAlive(owner) {
		return errors.New("fixture owner exited")
	}
	ctx, cancelOwner := context.WithCancel(ctx)
	defer cancelOwner()
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !ownerAlive(owner) {
					cancelOwner()
					return
				}
			}
		}
	}()

	for _, d := range []string{"runtime", "config", "cache"} {
		if e := os.Mkdir(filepath.Join(dir, d), 0700); e != nil {
			return e
		}
	}
	if e := createAuthority(dir); e != nil {
		return e
	}
	defer os.Remove(filepath.Join(dir, "Xauthority"))
	r, w, e := os.Pipe()
	if e != nil {
		return e
	}
	defer r.Close()
	x := exec.CommandContext(ctx, toolPath("Xvfb"), "-displayfd", "3", "-auth", filepath.Join(dir, "Xauthority"), "-nolisten", "tcp", "-noreset", "-screen", "0", "1280x720x24")
	x.ExtraFiles = []*os.File{w}
	x.Stdout = os.Stderr
	x.Stderr = os.Stderr
	if e = x.Start(); e != nil {
		w.Close()
		return e
	}
	w.Close()
	defer func() { _ = x.Process.Kill(); _ = x.Wait() }()
	line, e := bufio.NewReader(r).ReadString('\n')
	if e != nil {
		return e
	}
	display := ":" + strings.TrimSpace(line)
	if envErr := cleanEnv(dir, display); envErr != nil {
		return envErr
	}
	readyCtx, readyCancel := context.WithTimeout(ctx, 10*time.Second)
	defer readyCancel()
	for {
		c, err := xgb.NewConnDisplayContext(readyCtx, display)
		if err == nil {
			c.Close()
			break
		}
		select {
		case <-readyCtx.Done():
			return fmt.Errorf("X11 server readiness: %w", readyCtx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	wm := exec.CommandContext(ctx, toolPath("openbox"), "--sm-disable")
	wm.Stdout = os.Stderr
	wm.Stderr = os.Stderr
	if startErr := wm.Start(); startErr != nil {
		return startErr
	}
	defer func() { _ = wm.Process.Kill(); _ = wm.Wait() }()
	wmCtx, wmCancel := context.WithTimeout(ctx, 10*time.Second)
	defer wmCancel()
	for {
		c, err := xgb.NewConnDisplayContext(wmCtx, display)
		if err == nil {
			root := xproto.Setup(c).DefaultScreen(c).Root
			ids, probeErr := rootIDs(c, root, "_NET_SUPPORTING_WM_CHECK")
			c.Close()
			if probeErr == nil && len(ids) == 1 && ids[0] != 0 {
				break
			}
		}
		select {
		case <-wmCtx.Done():
			return fmt.Errorf("window manager readiness: %w", wmCtx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	conn, err := xgb.NewConnDisplayContext(ctx, display)
	if err != nil {
		return err
	}
	defer conn.Close()
	screen := xproto.Setup(conn).DefaultScreen(conn)
	win, err := xproto.NewWindowId(conn)
	if err != nil {
		return err
	}
	if createErr := xproto.CreateWindowChecked(conn, screen.RootDepth, win, screen.Root, 50, 50, 320, 180, 0, xproto.WindowClassInputOutput, screen.RootVisual, xproto.CwBackPixel, []uint32{screen.WhitePixel}).Check(); createErr != nil {
		return createErr
	}
	if nameErr := xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, win, xproto.AtomWmName, xproto.AtomString, 8, uint32(len(title)), []byte(title)).Check(); nameErr != nil {
		return nameErr
	}
	if mapErr := xproto.MapWindowChecked(conn, win).Check(); mapErr != nil {
		return mapErr
	}
	distractor, err := xproto.NewWindowId(conn)
	if err != nil {
		return err
	}
	if createErr := xproto.CreateWindowChecked(conn, screen.RootDepth, distractor, screen.Root, 400, 50, 320, 180, 0, xproto.WindowClassInputOutput, screen.RootVisual, xproto.CwBackPixel, []uint32{screen.WhitePixel}).Check(); createErr != nil {
		return createErr
	}
	label := title + "-other"
	if nameErr := xproto.ChangePropertyChecked(conn, xproto.PropModeReplace, distractor, xproto.AtomWmName, xproto.AtomString, 8, uint32(len(label)), []byte(label)).Check(); nameErr != nil {
		return nameErr
	}
	if mapErr := xproto.MapWindowChecked(conn, distractor).Check(); mapErr != nil {
		return mapErr
	}
	f := fixture{Display: display, Window: uint32(win), Distractor: uint32(distractor)}
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var last error
	for {
		attempt, done := context.WithTimeout(startup, time.Second)
		_, last = run(attempt, toolPath("xdotool"), "windowactivate", strconv.FormatUint(uint64(win), 10), "mousemove", "40", "40")
		if last == nil {
			last = verifyState(attempt, f, 40, 40)
		}
		done()
		if last == nil {
			break
		}
		select {
		case <-startup.Done():
			return fmt.Errorf("managed window readiness: %w: %w", startup.Err(), last)
		case <-time.After(50 * time.Millisecond):
		}
	}
	b, e := json.Marshal(f)
	if e != nil {
		return e
	}
	tmp := filepath.Join(dir, "ready.tmp")
	if e := os.WriteFile(tmp, b, 0600); e != nil {
		return e
	}
	if e := os.Rename(tmp, filepath.Join(dir, "ready.json")); e != nil {
		return e
	}
	<-ctx.Done()
	return nil
}
func native(ctx context.Context, f fixture) (*xgb.Conn, xproto.Window, error) {
	c, e := xgb.NewConnDisplayContext(ctx, f.Display)
	if e != nil {
		return nil, 0, e
	}
	return c, xproto.Setup(c).DefaultScreen(c).Root, nil
}
func rootIDs(c *xgb.Conn, root xproto.Window, name string) ([]uint32, error) {
	a, e := xproto.InternAtom(c, true, uint16(len(name)), name).Reply()
	if e != nil || a == nil || a.Atom == 0 {
		return nil, fmt.Errorf("missing atom %s: %w", name, e)
	}
	p, e := xproto.GetProperty(c, false, root, a.Atom, xproto.AtomWindow, 0, 1024).Reply()
	if e != nil || p == nil || p.Format != 32 || p.BytesAfter != 0 || len(p.Value)%4 != 0 {
		return nil, fmt.Errorf("invalid property %s: %w", name, e)
	}
	ids := make([]uint32, len(p.Value)/4)
	for i := range ids {
		ids[i] = xgb.Get32(p.Value[4*i:])
	}
	return ids, nil
}
func verifyState(ctx context.Context, f fixture, x, y int) error {
	c, root, e := native(ctx, f)
	if e != nil {
		return e
	}
	defer c.Close()
	ids, e := rootIDs(c, root, "_NET_ACTIVE_WINDOW")
	if e != nil || len(ids) != 1 || ids[0] != f.Window {
		return fmt.Errorf("fixture focus not verified: %v %w", ids, e)
	}
	ids, e = rootIDs(c, root, "_NET_CLIENT_LIST")
	if e != nil || !sameIDs(ids, []uint32{f.Window, f.Distractor}) {
		return fmt.Errorf("fixture inventory not verified: %v %w", ids, e)
	}
	return verifyPointer(c, root, x, y)
}
func verifyPointer(c *xgb.Conn, root xproto.Window, x, y int) error {
	p, e := xproto.QueryPointer(c, root).Reply()
	if e != nil || p == nil || int(p.RootX) != x || int(p.RootY) != y || p.Mask&0x1f00 != 0 {
		return fmt.Errorf("pointer/reset not verified: %v %w", p, e)
	}
	return nil
}

type windowResult struct {
	ID    uint64
	Title string
}

//nolint:gocyclo // The workload and peer dispatch entries are independent.
func sample(ctx context.Context, bin, workload string) error {
	f, e := readFixture(os.Getenv("BENCHCTL_FIXTURE_DIR"))
	if e != nil {
		return failure("setup", e)
	}
	if e = verifyState(ctx, f, 40, 40); e != nil {
		return failure("setup", e)
	}
	tool := os.Getenv("BENCHCTL_TOOL")
	if tool == "" || tool == "reference" {
		tool = "pf"
	}
	if err := verifyTool(ctx, tool, bin); err != nil {
		return failure("setup", err)
	}
	if workload == "window-wait-appear" {
		return sampleWindowWait(ctx, f, tool, bin)
	}
	switch workload {
	case "pointer-click", "pointer-scroll", "pointer-scroll-batch", "pointer-drag":
		return samplePointerButton(ctx, f, workload, tool, bin)
	case "keyboard-key", "keyboard-type":
		return sampleX11Keyboard(ctx, f, workload, tool, bin)
	case "clipboard-paste":
		return samplePaste(ctx, func(ctx context.Context, payload string) error {
			return dispatchX11Paste(ctx, tool, bin, payload)
		}, focusX11Paste)
	}
	var args []string
	switch tool {
	case "pf":
		switch workload {
		case "active-title":
			args = []string{"window", "active"}
		case "window-find":
			args = []string{"window", "find", "title=" + title, "--one", "--json"}
		case "window-find-substring":
			args = []string{"window", "find", "title~=" + title + "-oth", "--one", "--json"}
		case "window-find-ambiguous":
			args = []string{"window", "find", "title~=" + title, "--json"}
		case "window-list":
			args = []string{"window", "list", "--json"}
		case "pointer-query":
			args = []string{"cursor"}
		case "pointer-move":
			args = []string{"move", "--x", strconv.Itoa(targetX), "--y", strconv.Itoa(targetY)}
		default:
			return failure("setup", errors.New("unknown workload"))
		}
	case "xdotool":
		switch workload {
		case "active-title":
			args = []string{"getactivewindow", "getwindowname"}
		case "window-find":
			args = []string{"search", "--onlyvisible", "--name", "^" + title + "$"}
		case "pointer-query":
			args = []string{"getmouselocation", "--shell"}
		case "pointer-move":
			args = []string{"mousemove", strconv.Itoa(targetX), strconv.Itoa(targetY)}
		case "window-find-substring":
			args = []string{"search", "--onlyvisible", "--name", title + "-oth"}
		case "window-find-ambiguous":
			args = []string{"search", "--onlyvisible", "--name", title}
		case "window-list":
			return failure("unsupported", errors.New("xdotool has no equivalent full managed-window inventory with identity and metadata"))
		default:
			return failure("setup", errors.New("unknown workload"))
		}
	default:
		return failure("setup", errors.New("unknown tool label: "+tool))
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	start := time.Now()
	out, e := cmd.Output()
	wall := float64(time.Since(start)) / float64(time.Millisecond)
	if e != nil {
		return failure("verification", fmt.Errorf("%v: %w: %s", args, e, stderr.String()))
	}
	if e = verifyOutput(ctx, f, tool, workload, out); e != nil {
		return failure("verification", e)
	}
	cpu := float64(cmd.ProcessState.UserTime()+cmd.ProcessState.SystemTime()) / float64(time.Millisecond)
	verified := float64(time.Since(start)) / float64(time.Millisecond)
	return emit(receipt{OK: true, Value: &wall, Diagnostics: map[string]float64{"command_cpu_ms": cpu, "verified_ms": verified}})
}

//nolint:gocyclo // Each workload checks a different output contract.
func verifyOutput(ctx context.Context, f fixture, tool, workload string, out []byte) error {
	s := strings.TrimSpace(string(out))
	match := func(w windowResult) bool { return w.ID == uint64(f.Window) && w.Title == title }
	switch workload {
	case "active-title":
		if s != title {
			return fmt.Errorf("wrong active title %q", s)
		}
	case "window-find":
		if tool == "pf" {
			var w windowResult
			if json.Unmarshal(out, &w) != nil || !match(w) {
				return fmt.Errorf("wrong find result %q", s)
			}
		} else if s != strconv.FormatUint(uint64(f.Window), 10) {
			return fmt.Errorf("wrong search result %q", s)
		}
	case "window-find-substring":
		if tool == "pf" {
			var w windowResult
			if json.Unmarshal(out, &w) != nil || w.ID != uint64(f.Distractor) || w.Title != title+"-other" {
				return fmt.Errorf("wrong substring result %q", s)
			}
		} else if s != strconv.FormatUint(uint64(f.Distractor), 10) {
			return fmt.Errorf("wrong substring result %q", s)
		}
	case "window-find-ambiguous":
		if tool == "pf" {
			var ws []windowResult
			if json.Unmarshal(out, &ws) != nil || !inventoryMatches(ws, f) {
				return fmt.Errorf("wrong ambiguous match set %q", s)
			}
		} else {
			var ids []uint32
			for _, v := range strings.Fields(s) {
				id, e := strconv.ParseUint(v, 10, 32)
				if e != nil {
					return e
				}
				ids = append(ids, uint32(id))
			}
			if !sameIDs(ids, []uint32{f.Window, f.Distractor}) {
				return fmt.Errorf("wrong ambiguous match set %q", s)
			}
		}
	case "window-list":
		var ws []windowResult
		if json.Unmarshal(out, &ws) != nil || !inventoryMatches(ws, f) {
			return fmt.Errorf("wrong inventory %q", s)
		}
	case "pointer-query":
		if tool == "pf" {
			if s != "40,40" {
				return fmt.Errorf("wrong cursor %q", s)
			}
		} else {
			fields := map[string]string{}
			for _, line := range strings.Split(s, "\n") {
				k, v, ok := strings.Cut(line, "=")
				if ok {
					fields[k] = v
				}
			}
			if fields["X"] != "40" || fields["Y"] != "40" {
				return fmt.Errorf("wrong peer cursor %q", s)
			}
		}
	case "pointer-move":
		return verifyState(ctx, f, targetX, targetY)
	default:
		return errors.New("unknown workload")
	}
	return verifyState(ctx, f, 40, 40)
}

// Reject PID reuse and zombies; a killed runner cannot leave a live
// benchmark desktop until the transient service's time limit.
func ownerAlive(identity string) bool {
	pid, start, ok := strings.Cut(identity, ":")
	n, err := strconv.Atoi(pid)
	if !ok || err != nil || n <= 1 || start == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(n), "stat"))
	if err != nil {
		return false
	}
	i := strings.LastIndexByte(string(raw), ')')
	if i < 0 {
		return false
	}
	f := strings.Fields(string(raw[i+1:]))
	return len(f) >= 20 && f[0] != "Z" && f[0] != "X" && f[19] == start
}

func sameIDs(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[uint32]int{}
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}
func inventoryMatches(ws []windowResult, f fixture) bool {
	if len(ws) != 2 {
		return false
	}
	got := map[uint64]string{}
	for _, w := range ws {
		got[w.ID] = w.Title
	}
	return got[uint64(f.Window)] == title && got[uint64(f.Distractor)] == title+"-other"
}
