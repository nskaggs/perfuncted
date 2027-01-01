//go:build linux && nativedesktop

package native_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
	"golang.org/x/sys/unix"
)

const target = "pf-receiver"
const decoy = "pf-decoy"

func terminal(t *testing.T) {
	file := os.Getenv("PF_RECEIVED")
	if file == "" {
		t.Fatal("missing terminal output file")
	}
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := bufio.NewScanner(os.Stdin)
	for s.Scan() {
		if _, err := f.WriteString(s.Text() + "\n"); err != nil {
			t.Fatal(err)
		}
		if os.Getenv("PF_WHEEL") == "1" {
			term, err := unix.IoctlGetTermios(0, unix.TCGETS)
			if err != nil {
				t.Fatal(err)
			}
			term.Lflag &^= unix.ICANON | unix.ECHO
			if err := unix.IoctlSetTermios(0, unix.TCSETS, term); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stdout.WriteString("\x1b[?1000h\x1b[?1006h\x1b[6n"); err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(f, os.Stdin)
			return
		}
	}
}

func start(t *testing.T, name string, argv ...string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(name, argv...)
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		if t.Failed() {
			for _, line := range strings.Split(read(f.Name()), "\n") {
				if name != "env" || strings.Contains(line, "wl_keyboard") || strings.Contains(line, "wl_pointer") || strings.Contains(line, "error") {
					t.Log(line)
				}
			}
		}
	})
	return f.Name()
}

func read(path string) string { b, _ := os.ReadFile(path); return string(b) }
func run(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %v %s", args, err, stderr.String())
	}
	return string(out)
}

func TestDesktop(t *testing.T) {
	// Re-exec inside the private bus, then inside each terminal PTY.
	switch flag.Arg(0) {
	case "terminal":
		terminal(t)
		return
	case "isolated":
		isolated(t)
		return
	}
	dir, err := os.MkdirTemp("/tmp", "pf-native-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "pf")
	run(t, "go", "build", "-o", binary, "../../cmd/pf")
	desktop := os.Getenv("PF_TEST_DESKTOP")
	budget := 75 * time.Second
	if os.Getenv("PF_CAPTURE_RUN") != "" {
		budget = 9 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	cmd := exec.CommandContext(ctx, "dbus-run-session", "--", exe, "-test.run=^TestDesktop$", "-test.v", "--", "isolated")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8", "HOME=" + dir,
		"XDG_RUNTIME_DIR=" + dir, "XDG_DATA_HOME=" + dir + "/data",
		"XDG_CURRENT_DESKTOP=" + desktop, "XDG_SESSION_TYPE=wayland",
		"GSETTINGS_BACKEND=keyfile", "QT_QPA_PLATFORM=offscreen", "WAYLAND_DISPLAY=wayland-0",
		"LIBGL_ALWAYS_SOFTWARE=1", "GALLIUM_DRIVER=llvmpipe",
		"__EGL_VENDOR_LIBRARY_FILENAMES=/usr/share/glvnd/egl_vendor.d/50_mesa.json",
		"PF_CAPTURE_RUN=" + os.Getenv("PF_CAPTURE_RUN"),
		"PF_FIRST_MOVE=" + os.Getenv("PF_FIRST_MOVE"), "PF_TEST_BINARY=" + binary,
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}

func startGNOME(t *testing.T) {
	t.Helper()
	const uuid = "perfuncted@nskaggs.github.io"
	dst := filepath.Join(os.Getenv("XDG_DATA_HOME"), "gnome-shell/extensions", uuid)
	if err := os.CopyFS(dst, os.DirFS("../../internal/gnomebridge/assets/"+uuid)); err != nil {
		t.Fatal(err)
	}
	run(t, "gsettings", "set", "org.gnome.desktop.input-sources", "sources", "[('xkb', 'de')]")
	run(t, "gsettings", "set", "org.gnome.shell", "enabled-extensions", "['"+uuid+"']")
	run(t, "gsettings", "set", "org.gnome.shell", "start-in-overview", "false")
	run(t, "gsettings", "set", "org.gnome.desktop.interface", "enable-hot-corners", "true")
	run(t, "gsettings", "set", "org.gnome.shell", "welcome-dialog-last-shown-version", "999.0")
	home := os.Getenv("HOME")
	start(t, "bwrap", "--ro-bind", "/", "/", "--dev", "/dev", "--tmpfs", "/sys/class/drm", "--bind", home, home, "--die-with-parent", "--", "gnome-shell", "--headless", "--wayland", "--no-x11", "--virtual-monitor", "1024x768")
	run(t, "gdbus", "wait", "--session", "--timeout", "12", "io.github.nskaggs.perfuncted.Gnome1")
}

func isolated(t *testing.T) {
	pf := os.Getenv("PF_TEST_BINARY")
	if pf == "" || os.Getenv("HOME") != os.Getenv("XDG_RUNTIME_DIR") || os.Getenv("DISPLAY") != "" || os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Fatal("missing private desktop environment")
	}
	cli := func(args ...string) string { t.Helper(); return run(t, append([]string{pf}, args...)...) }
	desktop := os.Getenv("XDG_CURRENT_DESKTOP")
	var display string
	switch desktop {
	case "GNOME":
		startGNOME(t)
	case "KDE":
		registerKWinCaptureFixture(t, pf)
		config := filepath.Join(os.Getenv("HOME"), "config")
		if err := os.MkdirAll(config, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(config, "kxkbrc"), []byte("[Layout]\nUse=true\nLayoutList=de,us,gb,fr\n"), 0600); err != nil {
			t.Fatal(err)
		}
		display = kde(t)
	case "sway":
		if mode := os.Getenv("PF_CAPTURE_RUN"); strings.HasPrefix(mode, "multi-") || strings.HasPrefix(mode, "mixed-") {
			t.Setenv("WLR_HEADLESS_OUTPUTS", "2")
		}
		sway(t, false)
	case "managed":
		t.Setenv("XDG_CURRENT_DESKTOP", "sway")
		t.Setenv("PF_WHEEL", "1")
		session, err := perfuncted.Open(perfuncted.WithHeadless(perfuncted.SessionConfig{Resolution: image.Pt(1024, 768)}), perfuncted.Require(perfuncted.CapabilityWindows))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		t.Setenv("SWAYSOCK", session.SwaySocket())
		for _, entry := range session.Env() {
			k, v, _ := strings.Cut(entry, "=")
			t.Setenv(k, v)
		}
	default:
		t.Fatal("set PF_TEST_DESKTOP to GNOME, managed, sway or KDE")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	launch := func(t *testing.T, title, x, color string) string {
		t.Helper()
		log := start(t, "env", "WAYLAND_DEBUG=client", "PF_RECEIVED="+filepath.Join(dir, title),
			"foot", "--override=scrollback.multiplier=1", "--title="+title, "--app-id="+title,
			"--window-size-pixels=330x260", "--override=colors-dark.background="+color,
			"-e", exe, "-test.run=^TestDesktop$", "--", "terminal")
		run(t, pf, "window", "wait", title)
		if desktop == "managed" {
			run(t, "swaymsg", "[app_id="+title+"] floating enable")
		}
		run(t, pf, "window", "move", "--window", title, "--x", x, "--y", "100")
		run(t, pf, "window", "activate", "--window", title, "--verify")
		return log
	}
	if mode := os.Getenv("PF_CAPTURE_RUN"); mode != "" {
		if desktop != "sway" && desktop != "GNOME" {
			t.Fatal("unsupported capture fixture")
		}
		captureRun(t, desktop, mode, pf)
		return
	}
	// Start with an empty clipboard. Check the picker's actual result,
	// since closing the dialog alone does not prove what it selected.
	if _, err := exec.LookPath("kdialog"); desktop == "sway" && err == nil {
		path := filepath.Join(dir, "café {a} 東京.txt")
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		for _, mode := range []struct {
			title string
			flags []string
		}{
			{title: "PFChooserLocation"},
			{title: "PFChooserFocused", flags: []string{"--focused-field"}},
		} {
			log := start(t, "env", "QT_QPA_PLATFORM=wayland", "kdialog", "--title", mode.title, "--getopenfilename", dir+"/")
			cli("window", "wait", "title~="+mode.title, "--active")
			args := append([]string{"input", "select-file", "--active", path}, mode.flags...)
			cli(args...)
			wait(t, mode.title+" selected filename", func() bool { return slices.Contains(strings.Split(read(log), "\n"), path) })
		}
	}
	if desktop == "KDE" {
		t.Run("imageClipboard", func(t *testing.T) { certifyKDEImageClipboard(t, pf, display) })
	}
	a := launch(t, target, "100", "33cc66")
	b := launch(t, decoy, "640", "cc3366")
	if desktop == "GNOME" || desktop == "KDE" {
		wait(t, "decoy keyboard focus", func() bool { return keyboardEnter.MatchString(read(b)) })
	}
	if desktop == "GNOME" {
		t.Run("imageClipboard", func(t *testing.T) { certifyGnomeImageClipboard(t, pf, b) })
	}
	cli("clipboard", "set", "pf-clipboard")
	if got := strings.TrimSpace(cli("clipboard", "get")); got != "pf-clipboard" {
		t.Fatalf("clipboard %q", got)
	}
	for deadline := time.Now().Add(6 * time.Second); ; {
		var raw string
		if desktop == "KDE" {
			raw = run(t, "import", "-display", display, "-window", "root", "png:-")
		} else {
			raw = cli("screenshot", "--out", "-")
		}
		img, err := png.Decode(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		r, g, blue, _ := img.At(200, 200).RGBA()
		dr, dg, db, _ := img.At(740, 200).RGBA()
		if r>>8 == 0x33 && g>>8 == 0xcc && blue>>8 == 0x66 && dr>>8 == 0xcc && dg>>8 == 0x33 && db>>8 == 0x66 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pixel %x %x %x active %s", r, g, blue, cli("window", "active"))
		}
	}
	if got := strings.TrimSpace(cli("window", "active")); got != decoy {
		t.Fatalf("initial focus %q", got)
	}
	if desktop == "GNOME" || desktop == "KDE" {
		certifyNativeCaptureMapping(t, pf, desktop)
		if desktop == "GNOME" {
			certifyGnomeRegionWatch(t, pf)
		}
	}
	deny := func() {
		t.Helper()
		trace := read(a) + read(b)
		if buttons.MatchString(trace) || keys.MatchString(trace) || strings.Contains(trace, ".axis(") || strings.TrimSpace(cli("window", "active")) != decoy {
			t.Fatal("denied input changed focus or delivered events")
		}
	}
	marker := "pfinput123\n"
	switch desktop {
	case "managed":
		cli("click", "--x=200", "--y=200")
		cli("key", "pfinput123{enter}")
	case "KDE":
		consent(t, pf, display, false)
		deny()
		consent(t, pf, display, true)
		marker = "pf\n"
	case "sway":
		reject(t, pf, "recipient readiness", "click", "--x=200", "--y=200")
		reject(t, pf, "recipient readiness", "scroll", "down", "--clicks=3")
		deny()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, pf, "run", "-")
		cmd.Stdin = strings.NewReader("move --x 200 --y 200\nclick --x 200 --y 200\nkey pfinput123{enter}\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sequence %v %s", err, out)
		}
	case "GNOME":
		if os.Getenv("PF_FIRST_MOVE") == "1" {
			cli("move", "--x=210", "--y=205")
			if got := strings.TrimSpace(cli("cursor")); got != "210,205" {
				t.Fatalf("first move %s", got)
			}
		}
		cli("click", "--x=200", "--y=200")
		if got := strings.TrimSpace(cli("cursor")); got != "200,200" {
			t.Fatalf("cursor %s", got)
		}
		cli("key", "pfinput123{enter}")
	}
	wait(t, "line delivered", func() bool { return read(filepath.Join(dir, target)) != "" || read(filepath.Join(dir, decoy)) != "" })
	events := buttons.FindAllStringSubmatch(read(a), -1)
	if len(events) != 2 || events[0][1] != "272" || events[0][2] != "1" || events[1][1] != "272" || events[1][2] != "0" || buttons.MatchString(read(b)) || keys.MatchString(read(b)) {
		t.Fatalf("target buttons %v decoy buttons %v keys %v", events, buttons.FindAllString(read(b), -1), keys.FindAllString(read(b), -1))
	}
	if got := strings.TrimSpace(cli("window", "active")); got != target {
		t.Fatalf("focus %q", got)
	}
	if desktop == "managed" {
		wheel(t, cli, a, filepath.Join(dir, target), marker)
	} else if got := read(filepath.Join(dir, target)); got != marker || read(filepath.Join(dir, decoy)) != "" {
		t.Fatalf("target %q decoy %q", got, read(filepath.Join(dir, decoy)))
	}
	if desktop == "GNOME" {
		certifyExpectedFocus(t, pf, cli, a, b, filepath.Join(dir, target), marker)
	}
	if desktop == "KDE" {
		expected := cli("window", "active", "--json")
		before := len(keys.FindAllString(read(a), -1))
		out, err := portalInput(t, pf, display, true, "", "type", "--expect-active", expected, "guarded")
		if err == nil {
			// A second authorized command provides the terminal line boundary.
			out, err = portalInput(t, pf, display, true, "", "key", "--expect-active", expected, "{enter}")
			if err != nil {
				t.Fatalf("guarded Return: %v: %s", err, out)
			}
			wait(t, "guarded KDE terminal line", func() bool { return read(filepath.Join(dir, target)) == marker+"guarded\n" })
		} else {
			if !strings.Contains(out, "operation unsupported") || len(keys.FindAllString(read(a), -1)) != before {
				t.Fatalf("guarded KDE literal: %v: %s", err, out)
			}
			t.Logf("KDE portal has no authorized EIS literal-text operation: %s", strings.TrimSpace(out))
		}
		if keys.MatchString(read(b)) || read(filepath.Join(dir, decoy)) != "" {
			t.Fatal("guarded KDE input reached the decoy")
		}
	}
	if desktop == "GNOME" || desktop == "KDE" {
		certifyPersistentInput(t, pf, desktop, display, a, b, filepath.Join(dir, target))
	}
	if desktop != "KDE" {
		before := len(keys.FindAllString(read(a), -1))
		for _, expr := range []string{"no_such_key_abcdef", "ctrl+no_such_key_abcdef"} {
			reject(t, pf, "no_such_key_abcdef", "key", "prefix{"+expr+"}{enter}")
		}
		cli("key", "{f8}")
		wait(t, "F8 press/release", func() bool { return len(keys.FindAllString(read(a), -1)) >= before+2 })
		if len(keys.FindAllString(read(a), -1)) != before+2 || keys.MatchString(read(b)) {
			t.Fatal("invalid key emitted input")
		}
	}
	if desktop == "GNOME" {
		certifyGnomeKeyboardPreservesHold(t, a, b)
	}
	if desktop == "GNOME" || desktop == "sway" {
		path := filepath.Join(dir, target)
		prior := read(path)
		cli("window", "activate", "--window", target, "--verify")
		sequence, line := "{ctrl+u}{y}{z}{a}{q}{w}{@}{shift+a}{enter}", "yzaqw@A\n"
		if desktop == "sway" {
			sequence, line = "{ctrl+u}{y}{z}{a}{q}{w}{shift down}a{é}{shift up}{+}{enter}", "yzaqwaÉ+\n"
		}
		cli("key", sequence)
		wait(t, "named keyboard delivery", func() bool { return len(read(path)) >= len(prior)+len(line) })
		if got := strings.TrimPrefix(read(path), prior); got != line {
			t.Fatalf("%s terminal received %q, want %q", desktop, got, line)
		}
		t.Logf("%s named keyboard delivered %q", desktop, line)
	}
	if desktop == "GNOME" {
		t.Run("nativeWheel", func(t *testing.T) {
			const receiver = "pf-gnome-wheel"
			t.Setenv("PF_WHEEL", "1")
			log := launch(t, receiver, "100", "33cc66")
			path := filepath.Join(dir, receiver)
			cli := func(args ...string) string { t.Helper(); return run(t, append([]string{pf}, args...)...) }
			cli("move", "--x=200", "--y=200")
			cli("key", "{y}{z}{enter}")
			wheel(t, cli, log, path, "yz\n")
		})
	}
	if desktop == "KDE" {
		for _, layout := range []struct {
			index, sequence, line string
		}{
			{"1", "{y}{z}{a}{q}{w}{@}{enter}", "yzaqw@\n"},
			{"2", "{y}{z}{#}{@}{enter}", "yz#@\n"},
			{"3", "{a}{q}{w}{z}{1}{@}{enter}", "aqwz1@\n"},
		} {
			setKDELayout(t, layout.index)
			path := filepath.Join(dir, target)
			prior := read(path)
			out, err := portalInput(t, pf, display, true, "", "key", "{ctrl+u}"+layout.sequence)
			if err != nil {
				t.Fatalf("KDE layout %s: %v: %s", layout.index, err, out)
			}
			wait(t, "keyboard line in KDE layout "+layout.index, func() bool { return len(read(path)) > len(prior) && strings.HasSuffix(read(path), "\n") })
			if got := strings.TrimPrefix(read(path), prior); got != layout.line {
				t.Fatalf("KDE layout %s: terminal received %q, want %q", layout.index, got, layout.line)
			}
			t.Logf("KDE layout %s delivered %q", layout.index, layout.line)
		}
		setKDELayout(t, "0")
		t.Run("portalKeyboardAndWheel", func(t *testing.T) {
			const receiver = "pf-layout-wheel"
			t.Setenv("PF_WHEEL", "1")
			log := launch(t, receiver, "100", "33cc66")
			path := filepath.Join(dir, receiver)
			const line = "yzaqw@<A\n"
			sequence := "click --x 200 --y 200\nkey {y}{z}{a}{q}{w}{@}{evdev:86}{shift+a}{enter}\n"
			out, err := portalInput(t, pf, display, true, sequence, "run", "-")
			if err != nil {
				t.Fatalf("German keyboard: %v: %s", err, out)
			}
			offset := wheelReady(t, path, line)
			out, err = portalInput(t, pf, display, true, "move --x 200 --y 200\nscroll up --clicks 3\nscroll down --clicks 3\nscroll left --clicks 3\nscroll right --clicks 3\nkey {z}\n", "run", "-")
			if err != nil {
				t.Fatalf("portal wheel: %v: %s", err, out)
			}
			checkWheel(t, log, path, offset)
			pixelAxis := regexp.MustCompile(`\.axis\([0-9]+, ([01]), (-?[0-9]+)\.0+\)`)
			var got []string
			for _, event := range pixelAxis.FindAllStringSubmatch(read(log), -1) {
				got = append(got, event[1]+":"+event[2])
			}
			if !slices.Equal(got, []string{"0:-45", "0:45", "1:-45", "1:45"}) {
				t.Fatalf("portal wheel pixel events %v", got)
			}
		})
	}
	t.Logf("%s target %q, %v", desktop, marker, events)
}

func setKDELayout(t *testing.T, index string) {
	t.Helper()
	args := []string{"gdbus", "call", "--session", "--dest", "org.kde.keyboard", "--object-path", "/Layouts", "--method"}
	run(t, append(args, "org.kde.KeyboardLayouts.setLayout", index)...)
	query := append(args, "org.kde.KeyboardLayouts.getLayout")
	wait(t, "KDE keyboard layout "+index, func() bool {
		out, err := exec.CommandContext(t.Context(), query[0], query[1:]...).Output()
		return err == nil && strings.TrimSpace(string(out)) == "(uint32 "+index+",)"
	})
}

func imageClipboardFixture(t *testing.T) func() {
	t.Helper()
	for _, tool := range []string{"wl-copy", "wl-paste"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required to offer and verify the image selection", tool)
		}
	}
	var original bytes.Buffer
	if err := png.Encode(&original, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	owner := exec.CommandContext(ctx, "wl-copy", "--foreground", "--type", "image/png")
	owner.Stdin = bytes.NewReader(original.Bytes())
	var stderr bytes.Buffer
	owner.Stderr = &stderr
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = owner.Wait()
		if t.Failed() {
			t.Logf("image selection owner: %s", stderr.String())
		}
	})
	readImage := func() ([]byte, error) {
		return exec.CommandContext(ctx, "wl-paste", "--type", "image/png").Output()
	}
	wait(t, "PNG clipboard offer", func() bool {
		image, err := readImage()
		return err == nil && bytes.Equal(image, original.Bytes())
	})
	return func() {
		t.Helper()
		if image, err := readImage(); err != nil || !bytes.Equal(image, original.Bytes()) {
			t.Fatalf("image selection changed during file selection: %v", err)
		}
	}
}

func certifyGnomeImageClipboard(t *testing.T, pf, receiverLog string) {
	t.Helper()
	checkClipboard := imageClipboardFixture(t)
	reject(t, pf, "Could not read selection as text", "clipboard", "get")
	path := filepath.Join(t.TempDir(), "report 🛸.txt")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	before := len(keys.FindAllString(read(receiverLog), -1))
	reject(t, pf, "unavailable in the active keyboard layout", "input", "select-file", "--active", path)
	if got := len(keys.FindAllString(read(receiverLog), -1)); got != before {
		t.Fatalf("unsupported filename sent %d keys", got-before)
	}
	checkClipboard()

	picker, err := exec.LookPath("kdialog")
	if err != nil {
		t.Log("kdialog unavailable for GNOME picker success case")
		return
	}
	dir := t.TempDir()
	path = filepath.Join(dir, "Straße € {a} %20.txt")
	for _, file := range []string{path, path + ".old"} {
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const title = "PFChooserGNOMEImage"
	log := start(t, "env", "QT_QPA_PLATFORM=wayland", picker, "--title", title, "--getopenfilename", dir+"/")
	run(t, pf, "window", "wait", "title~="+title, "--active")
	run(t, pf, "input", "select-file", "--active", path)
	wait(t, "exact filename selected", func() bool { return slices.Contains(strings.Split(read(log), "\n"), path) })
	checkClipboard()
}

func certifyKDEImageClipboard(t *testing.T, pf, display string) {
	t.Helper()
	picker, err := exec.LookPath("kdialog")
	if err != nil {
		t.Skip("kdialog unavailable")
	}
	checkClipboard := imageClipboardFixture(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "Straße € {a} %20.txt")
	for _, file := range []string{path, path + ".old"} {
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const title = "PFChooserKDEImage"
	openPicker := func() string {
		t.Helper()
		log := start(t, "env", "WAYLAND_DEBUG=client", picker, "--title", title, "--getopenfilename", dir+"/")
		run(t, pf, "window", "wait", "title~="+title, "--active")
		return log
	}
	log := openPicker()
	out, err := portalInput(t, pf, display, true, "", "input", "select-file", "--active", path)
	if err != nil {
		t.Fatalf("select file: %v: %s", err, out)
	}
	wait(t, "exact KDE filename selected", func() bool {
		return slices.Contains(strings.Split(read(log), "\n"), path)
	})
	checkClipboard()

	log = openPicker()
	pressCapsLock := func() { run(t, "env", "DISPLAY="+display, "xdotool", "key", "Caps_Lock") }
	pressCapsLock()
	defer pressCapsLock()
	lockedModifiers := regexp.MustCompile(`wl_keyboard[#@]\d+\.modifiers\(\d+, 0, 0, [1-9]\d*, 0\)`)
	wait(t, "Caps Lock on the KDE picker keyboard", func() bool { return lockedModifiers.MatchString(read(log)) })
	before := strings.Count(read(log), ", 30, 1)")
	out, err = portalInput(t, pf, display, true, "", "input", "select-file", "--active", path)
	if err == nil || !strings.Contains(out, "operation unsupported") && !strings.Contains(out, "no held or locked modifiers") {
		t.Fatalf("locked keyboard did not reject file selection: %v: %s", err, out)
	}
	if strings.Count(read(log), ", 30, 1)") != before {
		t.Fatal("locked keyboard received the second field shortcut")
	}
	if got := strings.TrimSpace(run(t, pf, "window", "active")); got != title || strings.Contains(read(log), path) {
		t.Fatalf("rejected file selection changed the active picker: %q", got)
	}
	checkClipboard()
	run(t, pf, "window", "close", "--window", title, "--verify")
}

func certifyNativeCaptureMapping(t *testing.T, pf, desktop string) {
	t.Helper()
	dir := t.TempDir()
	metadata, pngPath := filepath.Join(dir, "capture.json"), filepath.Join(dir, "capture.png")
	cmd := exec.CommandContext(t.Context(), pf, "screenshot", "--rect", "180,180,222,224", "--metadata", metadata, "--out", pngPath)
	if desktop == "KDE" {
		cmd.Env = append(os.Environ(), "PF_SCREEN_BACKEND=kwin-shot2")
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		if desktop == "KDE" && strings.Contains(string(out), "org.kde.KWin.ScreenShot2.CaptureWorkspace: Screenshot got cancelled") {
			if _, statErr := os.Stat(metadata); !os.IsNotExist(statErr) {
				t.Fatalf("KWin capture cancellation published provenance: %v", statErr)
			}
			t.Logf("KWin cancelled the authorized screenshot in this compositor fixture: %s", out)
			return
		}
		t.Fatalf("%s native capture metadata: %v: %s", desktop, err, out)
	}
	var mapping screen.CaptureProvenance
	if err := json.Unmarshal([]byte(read(metadata)), &mapping); err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(strings.NewReader(read(pngPath)))
	if err != nil {
		t.Fatal(err)
	}
	pixel, err := mapping.PixelPoint(image.Pt(200, 200))
	r, g, b, _ := img.At(pixel.X, pixel.Y).RGBA()
	if err != nil || mapping.CoordinateSpace != "wayland-logical" || mapping.DesktopRect != image.Rect(180, 180, 222, 224) ||
		mapping.PixelBounds != img.Bounds() || r>>8 != 0x33 || g>>8 != 0xcc || b>>8 != 0x66 {
		t.Fatalf("%s mapping %+v, point %v, pixel %x %x %x, %v", desktop, mapping, pixel, r, g, b, err)
	}
}

func registerKWinCaptureFixture(t *testing.T, binary string) {
	t.Helper()
	applications := filepath.Join(os.Getenv("XDG_DATA_HOME"), "applications")
	if err := os.MkdirAll(applications, 0700); err != nil {
		t.Fatal(err)
	}
	entry := "[Desktop Entry]\nType=Application\nName=Perfuncted Fixture\nExec=" + binary + "\nNoDisplay=true\nX-KDE-DBUS-Restricted-Interfaces=org.kde.KWin.ScreenShot2\n"
	if err := os.WriteFile(filepath.Join(applications, "io.github.nskaggs.perfuncted.desktop"), []byte(entry), 0600); err != nil {
		t.Fatal(err)
	}
	run(t, "kbuildsycoca6", "--noincremental")
}

func certifyExpectedFocus(t *testing.T, pf string, cli func(...string) string, receiverLog, decoyLog, receivedPath, priorText string) {
	t.Helper()
	expected := cli("window", "active", "--json")
	cli("window", "activate", "--window", decoy, "--verify")
	receiverBefore, decoyBefore := len(keys.FindAllString(read(receiverLog), -1)), len(keys.FindAllString(read(decoyLog), -1))
	reject(t, pf, "expected active window changed", "type", "--expect-active", expected, "wrong window")
	reject(t, pf, "expected active window changed", "key", "--expect-active", expected, "{enter}")
	reject(t, pf, "requires portable named keys", "key", "--window", target, "prefix{🛸}{enter}")
	if strings.TrimSpace(cli("window", "active")) != decoy {
		t.Fatal("rejected input moved focus away from the decoy")
	}
	if len(keys.FindAllString(read(receiverLog), -1)) != receiverBefore ||
		len(keys.FindAllString(read(decoyLog), -1)) != decoyBefore {
		t.Fatal("rejected input reached a terminal")
	}
	cli("window", "activate", "--window", target, "--verify")
	reject(t, pf, "operation unsupported", "type", "--expect-active", expected, "A🛸")
	if len(keys.FindAllString(read(receiverLog), -1)) != receiverBefore {
		t.Fatal("unsupported literal delivered a prefix")
	}
	reject(t, pf, "operation unsupported", "key", "--expect-active", expected, "prefix{🛸}{enter}")
	if len(keys.FindAllString(read(receiverLog), -1)) != receiverBefore {
		t.Fatal("unsupported named key delivered a prefix")
	}
	checkGnomeLockedLiteral(t, pf, expected, receiverLog)
	const direct = "z{y}@<>|ß€\n"
	reject(t, pf, "unavailable in the active keyboard layout", "type", "UNEXPECTED🛸\n")
	cli("type", direct)
	const guarded = "A{b}€\n"
	cli("type", "--expect-active", expected, strings.TrimSuffix(guarded, "\n"))
	cli("key", "--expect-active", expected, "{enter}")
	const sequence = "Straße €\n"
	cli("key", "--expect-active", expected, "discard{ctrl+u}Straße {€}{enter}")
	want := priorText + direct + guarded + sequence
	wait(t, "direct and guarded terminal lines", func() bool { return len(read(receivedPath)) >= len(want) })
	if got := read(receivedPath); got != want {
		t.Fatalf("guarded terminal received %q", got)
	}
	if got := strings.TrimSpace(cli("clipboard", "get")); got != "pf-clipboard" {
		t.Fatalf("direct or guarded typing changed clipboard to %q", got)
	}
	if len(keys.FindAllString(read(receiverLog), -1)) <= receiverBefore || len(keys.FindAllString(read(decoyLog), -1)) != decoyBefore {
		t.Fatal("guarded keyboard delivery reached an unexpected recipient")
	}
}

func checkGnomeLockedLiteral(t *testing.T, pf, expected, receiverLog string) {
	t.Helper()
	const bridge = "io.github.nskaggs.perfuncted.Gnome1"
	tapCapsLock := func() {
		t.Helper()
		for _, pressed := range []string{"true", "false"} {
			run(t, "gdbus", "call", "--session", "--dest", bridge, "--object-path",
				"/io/github/nskaggs/perfuncted/Gnome1", "--method", bridge+".Input.Key", "65509", pressed)
		}
	}
	countKeys := func() int { return len(keys.FindAllString(read(receiverLog), -1)) }
	before := countKeys()
	tapCapsLock()
	defer tapCapsLock()
	wait(t, "Caps Lock in the guarded recipient", func() bool { return countKeys() >= before+2 })
	reject(t, pf, "step 1 (type-literal):", "type", "--expect-active", expected, "a€")
	reject(t, pf, "step 1 (type-keys):", "key", "--expect-active", expected, "a{€}")
	if got := countKeys(); got != before+2 {
		t.Fatalf("guarded literal with Caps Lock sent %d keyboard events", got-before-2)
	}
}

var (
	buttons       = regexp.MustCompile(`wl_pointer[#@]\d+\.button\([^,]+, [^,]+, (\d+), (\d+)\)`)
	keys          = regexp.MustCompile(`wl_keyboard[#@]\d+\.key\(`)
	keyboardEnter = regexp.MustCompile(`wl_keyboard[#@]\d+\.enter\(`)
)

func reject(t *testing.T, pf, reason string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, pf, args...).CombinedOutput()
	if err == nil || ctx.Err() != nil || !strings.Contains(string(out), reason) {
		t.Fatalf("%v wanted %s, got %v: %s", args, reason, err, out)
	}
}

func sway(t *testing.T, xwayland bool) {
	x11 := "xwayland disable\n"
	if xwayland {
		// Only Sway knows which X server it allocated in the private session.
		x11 = "xwayland force\nexec printenv DISPLAY > \"$XDG_RUNTIME_DIR/display\"\n"
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	config := filepath.Join(dir, "sway.conf")
	if err := os.WriteFile(config, []byte(x11+"output * resolution 1024x768\nfocus_follows_mouse no\ninput * xkb_layout de\nfor_window [app_id=\"^pf-\"] floating enable\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WLR_BACKENDS", "headless")
	t.Setenv("WLR_RENDERER", "pixman")
	t.Setenv("WLR_LIBINPUT_NO_DEVICES", "1")
	start(t, "sway", "--unsupported-gpu", "-c", config)
	wait(t, "Sway sockets", func() bool {
		ipc, _ := filepath.Glob(dir + "/sway-ipc.*.sock")
		wl, _ := filepath.Glob(dir + "/wayland-?")
		if len(ipc) != 1 || len(wl) != 1 {
			return false
		}
		t.Setenv("SWAYSOCK", ipc[0])
		t.Setenv("WAYLAND_DISPLAY", filepath.Base(wl[0]))
		return true
	})
	if xwayland {
		path := filepath.Join(dir, "display")
		wait(t, "Xwayland display", func() bool { return strings.HasSuffix(read(path), "\n") })
		t.Setenv("DISPLAY", strings.TrimSpace(read(path)))
	}
}

func wheel(t *testing.T, cli func(...string) string, log, path, marker string) {
	t.Helper()
	offset := wheelReady(t, path, marker)
	for _, dir := range []string{"up", "down", "left", "right"} {
		cli("scroll", dir, "--clicks", "3")
	}
	cli("key", "z")
	checkWheel(t, log, path, offset)
}

func wheelReady(t *testing.T, path, marker string) int {
	t.Helper()
	// The terminal's response to the cursor-position query follows its
	// mouse-mode switches. The final z fences the reports on the same PTY.
	wait(t, "terminal mouse reporting", func() bool { return strings.Contains(read(path), "R") })
	line, pairs, _ := strings.Cut(read(path), "\x1b[")
	if line != marker || !strings.HasSuffix(pairs, "R") {
		t.Fatalf("keyboard %q", read(path))
	}
	return len(read(path))
}

func checkWheel(t *testing.T, log, path string, offset int) {
	t.Helper()
	wait(t, "terminal fence", func() bool { return strings.HasSuffix(read(path), "z") })
	// Foot reports horizontal releases as lowercase m. Only presses are notches.
	reports := read(path)[offset:]
	press := regexp.MustCompile(`\x1b\[<([0-9]+);[0-9]+;[0-9]+M`)
	var got []string
	for _, event := range press.FindAllStringSubmatch(reports, -1) {
		got = append(got, event[1])
	}
	if !slices.Equal(got, []string{"64", "64", "64", "65", "65", "65", "66", "66", "66", "67", "67", "67"}) {
		t.Fatalf("wheel presses %v: %q", got, reports)
	}
	axis := regexp.MustCompile(`\.axis_value120\(([01]), (-?[0-9]+)\)`)
	type axisMotion struct {
		axis  string
		units int
	}
	var motions []axisMotion
	for _, event := range axis.FindAllStringSubmatch(read(log), -1) {
		units, err := strconv.Atoi(event[2])
		if err != nil || units == 0 {
			t.Fatalf("invalid wheel protocol event %v", event[0])
		}
		if n := len(motions); n != 0 && motions[n-1].axis == event[1] && (motions[n-1].units < 0) == (units < 0) {
			motions[n-1].units += units
		} else {
			motions = append(motions, axisMotion{event[1], units})
		}
	}
	if !slices.Equal(motions, []axisMotion{{"0", -360}, {"0", 360}, {"1", -360}, {"1", 360}}) {
		t.Fatalf("wheel protocol events %v", motions)
	}
	t.Logf("native wheel %v, 12 terminal presses", motions)
}
func wait(t *testing.T, what string, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); !ready(); {
		if time.Now().After(deadline) {
			t.Fatalf("missing %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func certifyGnomeRegionWatch(t *testing.T, pf string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rect := image.Rect(180, 180, 222, 224)
	bounds := image.Rectangle{Max: rect.Size()}
	session, err := perfuncted.Open(perfuncted.Require(perfuncted.CapabilityScreen, perfuncted.CapabilityWindows))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	watch, err := session.Screen().WithContext(ctx).Watch(perfuncted.ScreenWatchOptions{
		Region: rect, IncludePixels: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	frame, ok := <-watch.Frames()
	if err := watch.Close(); err != nil {
		t.Fatal(err)
	}
	if !ok || frame.ScreenRect != rect || frame.ImageBounds != bounds ||
		frame.Provenance == nil || frame.Provenance.PixelBounds != bounds || len(frame.Pixels) != 1 {
		t.Fatalf("Go GNOME region watch geometry: %+v", frame)
	}
	r, g, b, _ := frame.Pixels[0].At(20, 20).RGBA()
	if r>>8 != 0x33 || g>>8 != 0xcc || b>>8 != 0x66 {
		t.Fatalf("Go GNOME region watch target pixel: %x %x %x", r, g, b)
	}

	cmd := exec.CommandContext(ctx, pf, "screen", "watch", "--changes", "--json", "--include-pixels", "--rect", "180,180,222,224", "--duration", "200ms")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ScreenRect  image.Rectangle           `json:"screen_rect"`
		ImageBounds image.Rectangle           `json:"image_bounds"`
		Provenance  *screen.CaptureProvenance `json:"provenance"`
		Pixels      []struct {
			Data []byte `json:"data"`
		} `json:"pixels"`
	}
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ScreenRect != rect || decoded.ImageBounds != bounds ||
		decoded.Provenance == nil || decoded.Provenance.PixelBounds != bounds || len(decoded.Pixels) != 1 {
		t.Fatalf("CLI GNOME region watch geometry: screen %v image %v", decoded.ScreenRect, decoded.ImageBounds)
	}
	img, err := png.Decode(bytes.NewReader(decoded.Pixels[0].Data))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ = img.At(20, 20).RGBA()
	if img.Bounds() != bounds || r>>8 != 0x33 || g>>8 != 0xcc || b>>8 != 0x66 {
		t.Fatalf("CLI GNOME region watch image: %v target pixel %x %x %x", img.Bounds(), r, g, b)
	}
	certifyGnomeWindowWatch(t, ctx, pf, session)
}

func certifyGnomeWindowWatch(t *testing.T, ctx context.Context, pf string, session *perfuncted.Session) {
	t.Helper()
	selected, err := session.Windows().WithContext(ctx).Find(window.Match{TitleContains: target})
	if err != nil {
		t.Fatal(err)
	}
	watch, err := session.Screen().WithContext(ctx).Watch(perfuncted.ScreenWatchOptions{Window: selected, IncludePixels: true})
	if err != nil {
		t.Fatal(err)
	}
	frame, ok := <-watch.Frames()
	if err := watch.Close(); err != nil {
		t.Fatal(err)
	}
	if !ok || frame.ScreenRect.Min == (image.Point{}) || frame.ImageBounds.Size() != frame.ScreenRect.Size() ||
		frame.Provenance == nil || len(frame.Pixels) != 1 {
		t.Fatalf("Go GNOME window watch: screen %v image %v", frame.ScreenRect, frame.ImageBounds)
	}
	base := []string{"screen", "watch", "--id", selected.ID().String(), "--json", "--duration", "200ms"}
	out, err := exec.CommandContext(ctx, pf, base...).Output()
	if err != nil {
		t.Fatal(err)
	}
	var hash struct{ Hash string }
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&hash); err != nil {
		t.Fatal(err)
	}
	if got, want := hash.Hash, fmt.Sprintf("0x%08x", find.PixelHash(frame.Pixels[0], nil)); got != want {
		t.Fatalf("CLI GNOME window hash %s, compared with Go watch %s", got, want)
	}
	out, err = exec.CommandContext(ctx, pf, append(base, "--changes", "--include-pixels")...).Output()
	if err != nil {
		t.Fatal(err)
	}
	var changes screen.ChangeFrame
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&changes); err != nil {
		t.Fatal(err)
	}
	if changes.ScreenRect != frame.ScreenRect || changes.ImageBounds != frame.ImageBounds ||
		changes.Provenance == nil || changes.Provenance.PixelBounds != frame.ImageBounds {
		t.Fatalf("CLI GNOME window changes: screen %v image %v", changes.ScreenRect, changes.ImageBounds)
	}
}

func certifyGnomeKeyboardPreservesHold(t *testing.T, receiverLog, decoyLog string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := perfuncted.Open(perfuncted.Require(perfuncted.CapabilityInput, perfuncted.CapabilityWindows))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	active, err := session.Windows().WithContext(ctx).Find(window.Match{TitleContains: target, Active: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	controls := session.Input().WithContext(ctx)
	events := regexp.MustCompile(`wl_keyboard[#@]\d+\.key\([^,]+, [^,]+, (\d+), (\d+)\)`)
	before := len(events.FindAllStringSubmatch(read(receiverLog), -1))
	decoyBefore := len(events.FindAllStringSubmatch(read(decoyLog), -1))
	if err := controls.KeyDown("b"); err != nil {
		t.Fatal(err)
	}
	wait(t, "held b at native GNOME recipient", func() bool { return len(events.FindAllStringSubmatch(read(receiverLog), -1)) > before })
	for _, action := range []struct {
		name string
		step perfuncted.Step
	}{{"literal", perfuncted.Type("ab")}, {"shortcut", perfuncted.SendKeys("{ctrl+b}")}} {
		dispatchErr := active.WithContext(ctx).DoActive(action.step)
		var step *perfuncted.StepError
		if !errors.As(dispatchErr, &step) || step.MayHaveDispatched {
			t.Errorf("guarded %s should reject the held b before dispatch: %v", action.name, dispatchErr)
		}
	}
	if err := controls.KeyUp("b"); err != nil {
		t.Fatal(err)
	}
	wait(t, "explicit b release at native GNOME recipient", func() bool { return len(events.FindAllStringSubmatch(read(receiverLog), -1)) >= before+2 })
	got := events.FindAllStringSubmatch(read(receiverLog), -1)[before:]
	if len(got) != 2 || got[0][1] != "48" || got[0][2] != "1" || got[1][1] != "48" || got[1][2] != "0" ||
		len(events.FindAllStringSubmatch(read(decoyLog), -1)) != decoyBefore {
		t.Fatalf("guarded keyboard action changed the held key or delivered a prefix: %v", got)
	}
}
