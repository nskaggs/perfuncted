//go:build integration && linux

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"github.com/nskaggs/perfuncted/v2/poll"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestSwayClipboardCLIWithoutExternalTools(t *testing.T) {
	copyPath, err := exec.LookPath("wl-copy")
	if err != nil {
		t.Skip("wl-copy unavailable as the independent selection producer")
	}
	pastePath, err := exec.LookPath("wl-paste")
	if err != nil {
		t.Skip("wl-paste unavailable as the independent selection reader")
	}
	binary := integrationCLIBinary(t)
	// A watcher must not run even when wl-paste is available. Keep the real
	// executable as an independent reader below, outside the instrumented path.
	wrapperDir := t.TempDir()
	marker := filepath.Join(wrapperDir, "watcher-started")
	t.Setenv("PF_TEST_WL_PASTE", pastePath)
	t.Setenv("PF_TEST_WL_PASTE_WATCHER", marker)
	if err := os.WriteFile(filepath.Join(wrapperDir, "wl-paste"), []byte("#!/bin/sh\nif [ \"$1\" = --watch ]; then printf started > \"$PF_TEST_WL_PASTE_WATCHER\"; exit 99; fi\nexec \"$PF_TEST_WL_PASTE\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	session, err := perfuncted.Open(perfuncted.WithStartupContext(ctx), perfuncted.WithHeadless(sessionConfig("clipboard-native")))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	nativeEnv := env.FromEnviron(session.Env()).With("PATH", t.TempDir()).With("PF_NO_UPDATE_CHECK", "1").EnvList()
	run := func(name, stdin string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = session.Env()
		if name == binary {
			cmd.Env = nativeEnv
		}
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
		return out
	}
	var info struct {
		Capabilities map[string]struct {
			Operations []string
		}
	}
	if err := json.Unmarshal(run(binary, "", "info", "--json"), &info); err != nil {
		t.Fatal(err)
	}
	if ops := info.Capabilities["clipboard"].Operations; !slices.Equal(ops, []string{"get", "get-primary", "set"}) {
		t.Fatalf("native clipboard operations = %v", ops)
	}
	const primary = "Highlighted local text ☃"
	producer := exec.CommandContext(ctx, copyPath, "--primary", "--foreground", "--type", "text/plain;charset=utf-8")
	producer.Env = session.Env()
	producer.Stdin = strings.NewReader(primary)
	if err := producer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = producer.Process.Kill()
		_ = producer.Wait()
	}()
	if _, err := poll.WaitFunc(ctx, 10*time.Millisecond, func() (string, error) {
		cmd := exec.CommandContext(ctx, pastePath, "--primary", "--no-newline")
		cmd.Env = session.Env()
		out, err := cmd.Output()
		if err == nil && string(out) != primary {
			err = errors.New("primary selection is not published yet")
		}
		return string(out), err
	}); err != nil {
		t.Fatal(err)
	}
	const text = "Clipboard café with trailing whitespace \n"
	run(binary, "", "clipboard", "set", "--", text)
	if got := string(run(pastePath, "", "--no-newline")); got != text {
		t.Fatalf("native clipboard argument = %q", got)
	}
	large := strings.Repeat(text, 3000)
	run(binary, large, "clipboard", "set", "--stdin")
	if got := run(binary, "", "clipboard", "get"); string(got) != large {
		t.Fatalf("native clipboard large round trip = %d bytes, want %d identical bytes", len(got), len(large))
	}
	run(binary, "", "clipboard", "set", "")
	if got := run(pastePath, "", "--no-newline"); len(got) != 0 {
		t.Fatalf("native empty clipboard = %q", got)
	}
	if got := string(run(binary, "", "clipboard", "selection")); got != primary {
		t.Fatalf("native primary selection = %q", got)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed session started clipboard watcher: %v", err)
	}
}

func TestSwayDesktopCLI(t *testing.T) {
	binary := integrationCLIBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	session, err := perfuncted.Open(perfuncted.WithStartupContext(ctx),
		perfuncted.WithHeadless(sessionConfig("desktop-cli")), perfuncted.Require(perfuncted.CapabilityWindows))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	run := func(name string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = session.Env()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
		return out
	}
	list := func() []window.DesktopInfo {
		t.Helper()
		var rows []window.DesktopInfo
		if err := json.Unmarshal(run(binary, "desktop", "list", "--json"), &rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	log, err := os.Create(filepath.Join(t.TempDir(), "wev.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	_, stop, _ := startWaylandMotionFixture(t, ctx, session.Env(), log)
	defer stop()
	target, err := session.Windows().WithContext(ctx).Wait(window.Match{AppID: "wev", Active: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	checkWorkspace := func(expected string) {
		t.Helper()
		info, infoErr := target.WithContext(ctx).Info()
		if infoErr != nil || info.DesktopIDs != expected {
			t.Errorf("window info desktop = %q, want %q: %v", info.DesktopIDs, expected, infoErr)
		}
		var windows []window.Info
		if err := json.Unmarshal(run(binary, "window", "list", "--json"), &windows); err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(windows, func(w window.Info) bool { return w.NativeID == target.ID().String() })
		if index < 0 {
			t.Fatal("window list did not include the fixture window")
		}
		if got := windows[index].DesktopIDs; got != expected {
			t.Errorf("window list desktop = %q, want %q", got, expected)
		}
	}
	before := list()
	if len(before) != 1 || !before[0].Current || before[0].Position != 1 || before[0].ID == "" {
		t.Fatalf("initial desktop inventory = %+v", before)
	}
	checkWorkspace(before[0].ID)
	run("swaymsg", "-s", session.SwaySocket(), "rename workspace to \"3: Notes\"")
	run("swaymsg", "-s", session.SwaySocket(), "workspace \"9: Transient\"")
	after := list()
	if len(after) != 2 || after[0].ID != before[0].ID || after[0].Name != "3: Notes" || after[0].Current ||
		after[1].Name != "9: Transient" || !after[1].Current {
		t.Fatalf("inventory after rename and switch = %+v", after)
	}
	checkWorkspace(before[0].ID)
	registry, err := wl.NewOwnedSessionContext(ctx, env.FromEnviron(session.Env()).SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	for _, global := range registry.GlobalsSnapshot() {
		if global.Interface == "ext_workspace_manager_v1" {
			run(binary, "desktop", "switch", before[0].ID)
			current := list()
			if len(current) != 1 || current[0].ID != before[0].ID || !current[0].Current {
				t.Fatalf("inventory after switching to notes = %+v", current)
			}
			cmd := exec.CommandContext(ctx, binary, "desktop", "switch", after[1].ID)
			cmd.Env = session.Env()
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "virtual desktop not found") {
				t.Fatalf("switch to removed desktop: %v: %s", err, out)
			}
			break
		}
	}
	criteria := "[con_id=" + target.ID().String() + "]"
	run("swaymsg", "-s", session.SwaySocket(), criteria, "move", "container", "to", "workspace", "11: Followup")
	desktops := list()
	index := slices.IndexFunc(desktops, func(d window.DesktopInfo) bool { return d.Name == "11: Followup" })
	if index < 0 {
		t.Fatal("fixture window did not create its destination workspace")
	}
	checkWorkspace(desktops[index].ID)
}

func TestSwayScratchpadInventory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	session, err := perfuncted.Open(perfuncted.WithStartupContext(ctx),
		perfuncted.WithHeadless(sessionConfig("scratchpad-inventory")),
		perfuncted.Require(perfuncted.CapabilityWindows))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	log, err := os.Create(filepath.Join(t.TempDir(), "wev.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	_, stop, _ := startWaylandMotionFixture(t, ctx, session.Env(), log)
	t.Cleanup(stop)
	handle, err := session.Windows().WithContext(ctx).Wait(window.Match{AppID: "wev", Active: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	id := handle.CachedInfo().StableID()
	binary := integrationCLIBinary(t)
	run := func(name string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = session.Env()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
		return out
	}
	read := func(visibility, desktopID string) string {
		t.Helper()
		var rows []window.Info
		out := run(binary, "window", "list", "--json")
		if err := json.Unmarshal(out, &rows); err != nil {
			t.Fatalf("inventory: %v: %s", err, out)
		}
		for _, row := range rows {
			if row.NativeID != id {
				continue
			}
			if row.Backend != "sway" || row.SessionID == "" || row.CoordinateUnits != "logical" || row.Visibility != visibility {
				t.Errorf("window %s at %s: %+v", id, visibility, row)
			}
			if row.DesktopIDs != desktopID {
				t.Errorf("window %s at %s reports desktop %q, want %q", id, visibility, row.DesktopIDs, desktopID)
			}
			return row.SessionID
		}
		t.Fatalf("window %s absent: %s", id, out)
		return ""
	}
	var desktops []window.DesktopInfo
	if err := json.Unmarshal(run(binary, "desktop", "list", "--json"), &desktops); err != nil {
		t.Fatal(err)
	}
	if len(desktops) != 1 || desktops[0].ID == "" {
		t.Fatalf("scratchpad fixture desktop inventory = %+v", desktops)
	}
	criteria := "[con_id=" + id + "]"
	run("swaymsg", "-s", session.SwaySocket(), criteria, "move", "scratchpad")
	hidden := read("hidden", "")
	run("swaymsg", "-s", session.SwaySocket(), criteria, "scratchpad", "show")
	if shown := read("visible", desktops[0].ID); shown != hidden {
		t.Fatalf("scratchpad show changed the compositor session identifier")
	}
}

func TestSwaySessionBoundActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	t.Cleanup(cancel)
	binary := integrationCLIBinary(t)
	open := func(role string) (*perfuncted.Session, string, string) {
		t.Helper()
		session, err := perfuncted.Open(perfuncted.WithStartupContext(ctx),
			perfuncted.WithHeadless(sessionConfig(role)), perfuncted.Require(perfuncted.CapabilityWindows))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		log, err := os.Create(filepath.Join(t.TempDir(), "wev.log"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = log.Close() })
		_, stop, _ := startWaylandMotionFixture(t, ctx, session.Env(), log)
		t.Cleanup(stop)
		handle, err := session.Windows().WithContext(ctx).Wait(window.Match{AppID: "wev", Active: new(true)})
		if err != nil {
			t.Fatal(err)
		}
		info := handle.CachedInfo()
		if info.SessionID == "" {
			t.Fatal("Sway window has no session ID")
		}
		return session, info.StableID(), info.SessionID
	}
	run := func(session *perfuncted.Session, name string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = session.Env()
		return cmd.CombinedOutput()
	}
	sway := func(session *perfuncted.Session, args ...string) []byte {
		t.Helper()
		out, err := run(session, "swaymsg", append([]string{"-s", session.SwaySocket()}, args...)...)
		if err != nil {
			t.Fatalf("swaymsg %v: %v: %s", args, err, out)
		}
		return out
	}
	assertWorkspace := func(session *perfuncted.Session) {
		t.Helper()
		var workspaces []struct {
			Name    string
			Focused bool
		}
		if err := json.Unmarshal(sway(session, "-t", "get_workspaces"), &workspaces); err != nil {
			t.Fatal(err)
		}
		for _, workspace := range workspaces {
			if workspace.Name == "9" && workspace.Focused {
				return
			}
		}
		t.Fatalf("stale activation changed the focused workspace: %+v", workspaces)
	}
	first, id, previous := open("session-identity-original")
	second, secondID, secondSession := open("session-identity-concurrent")
	if secondID != id || secondSession == previous {
		t.Fatalf("expected overlapping IDs and different sessions: (%s, %s), (%s, %s)", id, previous, secondID, secondSession)
	}
	// Attaching from another Sway desktop may leave its IPC socket in
	// the environment. Both compositors have a window with the same ID.
	mixed := env.FromEnviron(second.Env()).With("SWAYSOCK", first.SwaySocket())
	attached, err := window.NewSwayManagerRuntimeContext(ctx, mixed)
	if err != nil {
		t.Fatal(err)
	}
	defer attached.Close()
	inventory, err := attached.List(ctx)
	if err != nil || len(inventory) != 1 || inventory[0].SessionID != secondSession {
		t.Fatalf("attached to wrong compositor: %+v, %v", inventory, err)
	}
	sway(second, "workspace", "9")
	if out, err := run(second, binary, "window", "activate", "--id", id, "--expect-session", previous); err == nil ||
		!strings.Contains(string(out), "compositor session changed") {
		t.Fatalf("stale session activation: %v: %s", err, out)
	}
	assertWorkspace(second)
	if out, err := run(second, binary, "window", "activate", "--id", id, "--expect-session", secondSession); err != nil {
		t.Fatalf("matching session activation: %v: %s", err, out)
	}
	if _, err := second.Windows().WithContext(ctx).Find(window.Match{AppID: "wev", Active: new(true)}); err != nil {
		t.Fatalf("matching session did not focus the target: %v", err)
	}
	for _, focused := range []bool{false, true} {
		if !focused {
			sway(second, "workspace", "9")
		}
		if out, err := run(second, binary, "window", "activate", "--id", id, "--verify", "--verify-timeout", "3s"); err != nil {
			t.Fatalf("ordinary verified activation, initially focused=%t: %v: %s", focused, err, out)
		}
		if _, err := second.Windows().WithContext(ctx).Find(window.Match{AppID: "wev", Active: new(true)}); err != nil {
			t.Fatalf("ordinary activation did not focus the intended window: %v", err)
		}
	}
	// Keep the alias within sockaddr_un's pathname limit regardless of the
	// test name and prevent fallback to the original compositor's socket.
	dir, err := os.MkdirTemp("", "pf-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "ipc")
	if err := os.Symlink(first.SwaySocket(), socket); err != nil {
		t.Fatal(err)
	}
	// A stale listener that never answers must receive no protocol bytes.
	silent, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "silent"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	probeCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	other, err := window.NewSwayManagerRuntimeContext(probeCtx, mixed.With("SWAYSOCK", silent.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	_ = silent.SetDeadline(time.Now().Add(time.Second))
	conn, err := silent.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := conn.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("unrelated IPC received %d bytes, %v", n, err)
	}
	startup := contextutil.WithWindowDiscoveryStartup(ctx)
	rt := env.FromEnviron(first.Env()).With("SWAYSOCK", socket).With("XDG_RUNTIME_DIR", dir)
	bound, err := window.NewSwayManagerRuntimeContext(ctx, rt.With("WAYLAND_DISPLAY", env.FromEnviron(first.Env()).SocketPath()))
	if err != nil {
		t.Fatal(err)
	}
	defer bound.Close()
	startupManager, err := window.NewSwayManagerRuntimeContext(startup, rt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = startupManager.Close() })
	manager, err := window.NewSwayManagerRuntimeContext(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	rows, err := manager.List(ctx)
	if err != nil || len(rows) != 1 || rows[0].StableID() != id || rows[0].SessionID != previous {
		t.Fatalf("list through original IPC path: %+v, %v", rows, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	replacement, replacementID, replacementSession := open("session-identity-replacement")
	if replacementID != id || replacementSession == previous || replacementSession == secondSession {
		t.Fatalf("replacement reused an identity or lacked the overlapping ID: (%s, %s)", replacementID, replacementSession)
	}
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement.SwaySocket(), socket); err != nil {
		t.Fatal(err)
	}
	sway(replacement, "workspace", "9")
	if _, err := bound.List(ctx); err == nil || !strings.Contains(err.Error(), "compositor session changed") {
		t.Fatalf("display-bound manager accepted socket replacement: %v", err)
	}
	if _, err := startupManager.List(ctx); err == nil {
		t.Fatal("startup connection to original compositor remained usable")
	}
	if _, _, err := startupManager.RequestAndObserveActivateByID(startup, id); err == nil ||
		!strings.Contains(err.Error(), "compositor session changed") {
		t.Fatalf("ordinary activation reused selection across a reconnect: %v", err)
	}
	assertWorkspace(replacement)
	if _, err := manager.RequestActivateByIDInSession(ctx, id, previous); err == nil {
		t.Fatal("stale connection accepted activation")
	}
	if _, err := manager.RequestActivateByIDInSession(ctx, id, previous); err == nil ||
		!strings.Contains(err.Error(), "compositor session changed") {
		t.Fatalf("replacement at the same IPC path: %v", err)
	}
	assertWorkspace(replacement)
}
