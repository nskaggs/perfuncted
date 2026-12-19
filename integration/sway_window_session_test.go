//go:build integration && linux

package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/window"
)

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
	read := func(visibility string) string {
		t.Helper()
		var rows []struct {
			NativeID, Backend, SessionID, CoordinateUnits, Visibility string
		}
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
			return row.SessionID
		}
		t.Fatalf("window %s absent: %s", id, out)
		return ""
	}
	criteria := "[con_id=" + id + "]"
	run("swaymsg", "-s", session.SwaySocket(), criteria, "move", "scratchpad")
	hidden := read("hidden")
	run("swaymsg", "-s", session.SwaySocket(), criteria, "scratchpad", "show")
	if shown := read("visible"); shown != hidden {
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
	startup := contextutil.WithWindowDiscoveryStartup(ctx)
	rt := env.FromEnviron(first.Env()).With("SWAYSOCK", socket).With("XDG_RUNTIME_DIR", dir)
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
