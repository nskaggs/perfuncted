package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/window"
)

type pointerManager struct {
	*pftest.Manager
	hit window.Info
}

func (m *pointerManager) UnderPointer(context.Context) (window.Info, error) { return m.hit, nil }

func TestWindowUnderPointerCommand(t *testing.T) {
	hit := window.Info{NativeID: "one", Class: "browser", PID: 42, KWinOwner: ":1.9", Title: "first"}
	mgr := &pointerManager{Manager: &pftest.Manager{}, hit: hit}
	factory := func(cfg *cliConfig) sessionOpener {
		if cfg.inputBackend == "remote-desktop" || cfg.rememberInputPermission || len(cfg.required) != 1 || cfg.required[0] != perfuncted.CapabilityWindows {
			t.Fatal("pointer lookup requested input")
		}
		return func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, mgr, nil), nil }
	}
	cmd := newRootCmdForGroup(factory, "window")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--input-backend", "remote-desktop", "--remember-input-permission", "window", "under-pointer", "--json"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	var info window.Info
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	hit.KWinOwner = ""
	if info != hit || len(mgr.Activated) != 0 {
		t.Fatalf("snapshot %s, activated %v", out.String(), mgr.Activated)
	}
}

func TestKeyExpectedPointer(t *testing.T) {
	hit := window.Info{NativeID: "one", Class: "browser", PID: 42, KWinOwner: ":1.9"}
	active := hit
	active.Active = true
	active.Title = "changed"
	decoy := active
	decoy.NativeID = "two"
	replaced := active
	replaced.KWinOwner = ":1.10"
	raw, err := json.Marshal(hit)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		sample     window.Info
		lists      [][]window.Info
		open, send bool
	}{
		{"already focused", hit, [][]window.Info{{active}}, true, true},
		{"activation", hit, [][]window.Info{{hit, decoy}, {hit, decoy}, {active}}, true, true},
		{"changed hit", decoy, nil, false, false},
		{"owner changed", hit, [][]window.Info{{replaced}}, true, false},
		{"closed", hit, [][]window.Info{{decoy}}, true, false},
		{"focus lost", hit, [][]window.Info{{active}, {hit, decoy}}, true, false},
		{"denied", hit, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inp := &pftest.Inputter{}
			mgr := &pftest.Manager{Lists: tc.lists}
			lookups := 0
			opened := false
			cmd := newRootCmdForGroup(func(cfg *cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					if len(cfg.required) == 1 && cfg.required[0] == perfuncted.CapabilityWindows {
						lookups++
						return pftest.New(nil, nil, &pointerManager{Manager: &pftest.Manager{}, hit: tc.sample}, nil), nil
					}
					opened = true
					if tc.lists == nil {
						return nil, errors.New("denied")
					}
					return pftest.New(nil, inp, mgr, nil), nil
				}
			}, "key")
			cmd.SetArgs([]string{"--input-backend", "remote-desktop", "key", "--expect-pointer", string(raw), "{enter}"})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			runErr := cmd.ExecuteContext(t.Context())
			if lookups != 1 || opened != tc.open || (runErr == nil) != tc.send || len(inp.Calls) != 0 && !tc.send || tc.send && (len(inp.Calls) != 1 || inp.Calls[0] != "type:{enter}") {
				t.Fatalf("lookups %d, opened %v, calls %v, error %v", lookups, opened, inp.Calls, runErr)
			}
			if tc.name == "activation" {
				if len(mgr.Activated) != 1 || mgr.Activated[0] != "one" {
					t.Fatal(mgr.Activated)
				}
			} else if len(mgr.Activated) != 0 {
				t.Fatal(mgr.Activated)
			}
		})
	}
}

func TestExpectPointerRejectsBeforeDiscovery(t *testing.T) {
	const snapshot = `{"NativeID":"one","Class":"browser"}`
	for _, args := range [][]string{
		{"key", "--expect-pointer", "{}", "{enter}"},
		{"key", "--expect-pointer", snapshot, "--active", "{enter}"},
		{"key", "--expect-pointer", snapshot, "--id", "two", "{enter}"},
		{"key", "--expect-pointer", snapshot, "--window", "other", "{enter}"},
		{"key", "--expect-pointer", snapshot, "--expect-active", snapshot, "{enter}"},
		{"key", "--expect-pointer", snapshot, "{ctrl down}"},
		{"key", "--expect-pointer", snapshot, "{ctrl+t}literal"},
		{"key", "--expect-pointer", snapshot, "é"},
		{"type", "--expect-pointer", snapshot, "literal"},
	} {
		cmd := newRootCmdForGroup(func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				t.Fatalf("unexpected open for %q", args)
				return nil, nil
			}
		}, args[0])
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		if err := cmd.ExecuteContext(t.Context()); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
}
