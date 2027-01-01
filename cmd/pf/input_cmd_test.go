package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/clipboard"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xtest"
	"github.com/nskaggs/perfuncted/v2/internal/x11test"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/window"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A failed button transition must not print success, or try the opposite
// transition to compensate for an action the compositor refused.
func TestInputButtonCommandsPropagateBackendRejection(t *testing.T) {
	denied := errors.New("synthetic compositor refused button transition")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"press", []string{"input", "mousedown", "--button", "1"}, "mousedown"},
		{"release", []string{"input", "mouseup", "--button", "1"}, "mouseup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &pftest.Inputter{Err: denied}
			cmd := newRootCmd(func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, backend, nil, nil), nil }
			})
			var out, stderr bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&stderr)
			cmd.SetArgs(tc.args)
			if err := cmd.ExecuteContext(context.Background()); !errors.Is(err, denied) {
				t.Fatalf("provider rejection lost: %v", err)
			}
			if len(backend.Calls) != 1 || backend.Calls[0] != tc.want {
				t.Fatalf("unexpected input dispatched: %v", backend.Calls)
			}
			if out.Len() != 0 {
				t.Fatalf("rejected button command reported success: %q", out.String())
			}
		})
	}
}

type untrustedRelativeCoordinateInput struct{ *pftest.Inputter }

func TestPortalWindowClickRejectsHiddenTargetBeforeAndAfterConsent(t *testing.T) {
	for _, tc := range []struct {
		name         string
		before       string
		wantSessions int
	}{
		{name: "hidden before consent", before: "hidden", wantSessions: 0},
		{name: "hidden during consent", before: "visible", wantSessions: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputOpens := 0
			backend := &pftest.Inputter{}
			out, errOut, code := captureRunIO(t, []string{"--input-backend", "remote-desktop", "click", "--id", "17", "--x", "5", "--y", "7"}, func(cfg *cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					info := window.Info{ID: 17, W: 100, H: 100, Visibility: tc.before}
					if slices.Contains(cfg.required, perfuncted.CapabilityInput) {
						inputOpens++
						info.Visibility = "hidden"
					}
					return pftest.New(nil, backend, &pftest.Manager{Lists: [][]window.Info{{info}}}, nil), nil
				}
			})
			if code == 0 || out != "" || !strings.Contains(errOut, "cannot click relative to hidden or minimized window 17") {
				t.Fatalf("hidden target: code=%d stdout=%q stderr=%q", code, out, errOut)
			}
			if inputOpens != tc.wantSessions || len(backend.Calls) != 0 {
				t.Fatalf("input opens=%d, want %d, dispatched=%v", inputOpens, tc.wantSessions, backend.Calls)
			}
		})
	}
}

func TestPortalWindowClickResolvesDynamicSelectorsAfterConsent(t *testing.T) {
	for _, selector := range [][]string{{"--active"}, {"--window", "Fixture"}, {"--window-contains", "Fixture"}} {
		t.Run(selector[0], func(t *testing.T) {
			opens := 0
			backend := &coordinateTestInput{
				Inputter: &pftest.Inputter{},
				space:    input.CoordinateSpaceInfo{Kind: input.CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1},
			}
			args := append([]string{"--input-backend", "remote-desktop", "click", "--x", "5", "--y", "7"}, selector...)
			out, errOut, code := captureRunIO(t, args, func(cfg *cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					if !slices.Contains(cfg.required, perfuncted.CapabilityInput) {
						t.Fatal("dynamic selector opened a window-only session before consent")
					}
					info := window.Info{ID: 17, Title: "Fixture", Active: true, W: 100, H: 100, Visibility: "visible"}
					return pftest.New(nil, backend, &pftest.Manager{Lists: [][]window.Info{{info}}}, nil), nil
				}
			})
			if code != 0 || errOut != "" || !strings.Contains(out, "relative to window 17") {
				t.Fatalf("portal click: code=%d stdout=%q stderr=%q", code, out, errOut)
			}
			if opens != 1 || len(backend.Calls) != 1 {
				t.Fatalf("expected one session open and one click, got %d opens and %v", opens, backend.Calls)
			}
		})
	}
}

func TestPortalKeyboardRejectsMissingStableWindowBeforeAndAfterConsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.txt")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{{"key", "{escape}"}, {"type", "hello"}, {"input", "select-file", path}} {
		for _, targetPresent := range []bool{false, true} {
			name := fmt.Sprintf("%s/present before consent=%t", strings.Join(command[:len(command)-1], " "), targetPresent)
			t.Run(name, func(t *testing.T) {
				var opens []string
				backend := &pftest.Inputter{}
				args := append([]string{"--input-backend", "remote-desktop"}, command...)
				args = append(args, "--id", "17")
				out, errOut, code := captureRunIO(t, args, func(cfg *cliConfig) sessionOpener {
					return func(context.Context) (*perfuncted.Session, error) {
						var wins []window.Info
						if slices.Contains(cfg.required, perfuncted.CapabilityInput) {
							opens = append(opens, "input")
						} else {
							opens = append(opens, "windows")
							if targetPresent {
								wins = append(wins, window.Info{ID: 17, PID: 10})
							}
						}
						manager := &pftest.Manager{Lists: [][]window.Info{wins}}
						return pftest.New(nil, backend, manager, &pftest.Clipboard{}), nil
					}
				})
				if code == 0 || out != "" || !strings.Contains(errOut, "window: not found") {
					t.Fatalf("missing target: code=%d stdout=%q stderr=%q", code, out, errOut)
				}
				want := []string{"windows"}
				if targetPresent {
					want = append(want, "input")
				}
				if !slices.Equal(opens, want) || len(backend.Calls) != 0 {
					t.Fatalf("opens=%v, want %v, dispatched=%v", opens, want, backend.Calls)
				}
			})
		}
	}
}

func TestPortalKeyboardChecksExpectedWindowBeforeConsent(t *testing.T) {
	const identity = `{"NativeID":"17","PID":42,"Active":true}`
	target := window.Info{ID: 17, NativeID: "17", PID: 42, Active: true}
	other := window.Info{ID: 18, NativeID: "18", PID: 43, Active: true}
	inactive := target
	inactive.Active = false
	replacement := target
	replacement.PID = 44
	for _, command := range []string{"key", "type", "paste"} {
		for _, tc := range []struct {
			name            string
			before, after   []window.Info
			wantInput, sent bool
		}{
			{"closed before consent", []window.Info{other}, nil, false, false},
			{"recycled before consent", []window.Info{replacement}, nil, false, false},
			{"lost focus during consent", []window.Info{target}, []window.Info{inactive, other}, true, false},
			{"gained focus during consent", []window.Info{inactive, other}, []window.Info{target}, true, true},
		} {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				var windowOpened, inputOpened bool
				backend := &pftest.Inputter{}
				clipboard := &pftest.Clipboard{}
				payload := "payload"
				if command == "key" {
					payload = "{enter}"
				}
				_, errOut, code := captureRunIO(t, []string{"--input-backend", "remote-desktop", command, "--expect-active", identity, payload}, func(cfg *cliConfig) sessionOpener {
					return func(context.Context) (*perfuncted.Session, error) {
						rows := tc.before
						if slices.Contains(cfg.required, perfuncted.CapabilityInput) {
							inputOpened = true
							rows = tc.after
						} else {
							windowOpened = true
						}
						return pftest.New(nil, backend, &pftest.Manager{Lists: [][]window.Info{rows}}, clipboard), nil
					}
				})
				if !windowOpened || inputOpened != tc.wantInput || (code == 0) != tc.sent ||
					(!tc.sent && !strings.Contains(errOut, "expected active window changed")) ||
					(len(backend.Calls) != 0) != tc.sent || (clipboard.Text != "") != (command == "paste" && tc.sent) {
					t.Fatalf("windows=%t input=%t exit=%d error=%q dispatched=%v clipboard=%q", windowOpened, inputOpened, code, errOut, backend.Calls, clipboard.Text)
				}
			})
		}
	}
}

//nolint:unparam // The synthetic coordinate-space provider intentionally returns a valid contract with no error.
func (untrustedRelativeCoordinateInput) PointerCoordinateSpace(context.Context) (input.CoordinateSpaceInfo, error) {
	return input.CoordinateSpaceInfo{Kind: input.CoordinateSpacePhysical, ScaleX: 2, ScaleY: 2}, nil
}

func TestRelativePointerMoveRejectsUnverifiedCoordinateSpaceBeforeInput(t *testing.T) {
	backend := untrustedRelativeCoordinateInput{Inputter: &pftest.Inputter{}}
	session := pftest.New(nil, backend, nil, nil)
	cmd := inputCmd(nil, nil, func(context.Context) (*perfuncted.Session, error) { return session, nil })
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"move", "--dx", "3", "--dy", "4"})
	if err := cmd.ExecuteContext(context.Background()); err == nil {
		t.Fatal("unverified coordinate-space move accepted")
	}
	if len(backend.Calls) != 0 || out.Len() != 0 {
		t.Fatalf("rejected coordinate-space move dispatched %v or printed %q", backend.Calls, out.String())
	}
}

type screenClickFailingOutput struct {
	*outputTestLister
	failure error
}

func (o *screenClickFailingOutput) List(context.Context) ([]output.Info, error) {
	return nil, o.failure
}

type screenClickSyncFailureInput struct {
	*coordinateTestInput
	syncErr error
}

func (i *screenClickSyncFailureInput) Sync(context.Context) error { return i.syncErr }

// Screen-coordinate clicking is never complete until discovery, delivery and
// requested synchronization have succeeded. A rejected operation cannot emit
// a success line even if an earlier stage made progress.
func TestClickScreenPropagatesDiscoveryInjectionAndSyncFailures(t *testing.T) {
	failure := errors.New("synthetic screen click stage failed")
	for _, tc := range []struct {
		name                               string
		outputError, clickError, syncError error
		wantCalls                          int
	}{
		{name: "output discovery", outputError: failure},
		{name: "pointer injection", clickError: failure, wantCalls: 1},
		{name: "input synchronization", syncError: failure, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			injected := &pftest.Inputter{Err: tc.clickError}
			in := &screenClickSyncFailureInput{coordinateTestInput: &coordinateTestInput{Inputter: injected, space: input.CoordinateSpaceInfo{Kind: input.CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1}}, syncErr: tc.syncError}
			outs := &screenClickFailingOutput{outputTestLister: &outputTestLister{outs: []output.Info{{Available: true, Geometry: output.Geometry{W: 100, H: 100}, ResolutionW: 100, ResolutionH: 100}}}, failure: tc.outputError}
			var provider output.Lister = outs
			if tc.outputError == nil {
				provider = &outputTestLister{outs: []output.Info{{Available: true, Geometry: output.Geometry{W: 100, H: 100}, ResolutionW: 100, ResolutionH: 100}}}
			}
			sessionOpens := 0
			opener := func(context.Context) (*perfuncted.Session, error) {
				sessionOpens++
				return pftest.NewWithOutputs(nil, in, nil, provider, nil), nil
			}
			cmd := inputCmd(opener, &cliConfig{sync: true}, nil, opener)
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs([]string{"click", "--screen", "--x", "12", "--y", "34"})
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(io.Discard)
			err := cmd.ExecuteContext(context.Background())
			if !errors.Is(err, failure) {
				t.Fatalf("stage failure not propagated: %v", err)
			}
			if stdout.Len() != 0 || sessionOpens != 1 || len(injected.Calls) != tc.wantCalls {
				t.Fatalf("failed screen click published %q, opened %d sessions, calls=%v", stdout.String(), sessionOpens, injected.Calls)
			}
		})
	}
}

type coverageTitleClickInput struct {
	*pftest.Inputter
	space    input.CoordinateSpaceInfo
	spaceErr error
}

func (i *coverageTitleClickInput) PointerCoordinateSpace(context.Context) (input.CoordinateSpaceInfo, error) {
	return i.space, i.spaceErr
}

func TestInputClickWindowCanonicalID(t *testing.T) {
	for _, selector := range [][]string{{"--id", "editor-window"}, {"--active"}} {
		t.Run(selector[0], func(t *testing.T) {
			target := window.Info{NativeID: "editor-window", Active: true, Title: "Editor", X: 100, Y: 200, W: 400, H: 300}
			in := &coverageTitleClickInput{
				Inputter: &pftest.Inputter{},
				space:    input.CoordinateSpaceInfo{Kind: input.CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1},
			}
			mgr := &pftest.Manager{Lists: [][]window.Info{{target}, {target}}}
			out, stderr, code := captureRunIO(t, append([]string{"click", "--x", "20", "--y", "30"}, selector...), func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, in, mgr, nil), nil }
			})
			if code != 0 || !strings.Contains(strings.Join(in.Calls, ","), "click:120,230") {
				t.Fatalf("code=%d calls=%v out=%q err=%q", code, in.Calls, out, stderr)
			}
		})
	}
}

func TestInputClickWindowTitleRequiresOneCurrentTargetAndSafeDispatch(t *testing.T) {
	coordinateError := errors.New("synthetic coordinate metadata unavailable")
	clickError := errors.New("synthetic click transport failure")
	target := window.Info{NativeID: "editor-window", Title: "Editor", X: 100, Y: 200, W: 400, H: 300}
	hidden, minimized := target, target
	hidden.Visibility = "hidden"
	minimized.Minimized = true
	space := input.CoordinateSpaceInfo{Kind: input.CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1}
	tests := []struct {
		name        string
		lists       [][]window.Info
		spaceErr    error
		inputErr    error
		wantSuccess bool
		wantErr     string
		wantClick   string
	}{
		{
			name:        "unique title maps into current window",
			lists:       [][]window.Info{{target}, {target}},
			wantSuccess: true,
			wantClick:   "click:120,230",
		},
		{
			name:      "ambiguous title refuses to choose a window",
			lists:     [][]window.Info{{target, {NativeID: "another-window", Title: "Editor settings"}}},
			wantErr:   "ambiguous",
			wantClick: "",
		},
		{
			name:    "window hidden before geometry refresh",
			lists:   [][]window.Info{{target}, {hidden}},
			wantErr: "hidden or minimized",
		},
		{
			name:    "window minimized before geometry refresh",
			lists:   [][]window.Info{{target}, {minimized}},
			wantErr: "hidden or minimized",
		},
		{
			name:      "window disappearance before geometry refresh refuses click",
			lists:     [][]window.Info{{target}, {}},
			wantErr:   "not found",
			wantClick: "",
		},
		{
			name:      "unavailable coordinate contract refuses click",
			lists:     [][]window.Info{{target}, {target}},
			spaceErr:  coordinateError,
			wantErr:   "cannot safely map window coordinates",
			wantClick: "",
		},
		{
			name:      "click transport failure is returned without success output",
			lists:     [][]window.Info{{target}, {target}},
			inputErr:  clickError,
			wantErr:   clickError.Error(),
			wantClick: "click:120,230",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := &coverageTitleClickInput{Inputter: &pftest.Inputter{Err: tc.inputErr}, space: space, spaceErr: tc.spaceErr}
			manager := &pftest.Manager{Lists: tc.lists}
			stdout, stderr, code := captureRunIO(t, []string{"click", "--window-contains", "Editor", "--x", "20", "--y", "30"}, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(nil, in, manager, nil), nil
				}
			})
			if tc.wantSuccess {
				if code != 0 || !strings.Contains(stdout, "click dispatched at 20,30 relative to window editor-window (backend 120,230)") {
					t.Fatalf("unique title click: code=%d stdout=%q stderr=%q", code, stdout, stderr)
				}
			} else {
				if code == 0 || !strings.Contains(stderr, tc.wantErr) {
					t.Fatalf("unsafe or failed click returned code=%d stdout=%q stderr=%q, want error containing %q", code, stdout, stderr, tc.wantErr)
				}
				if stdout != "" {
					t.Fatalf("failed click reported success: %q", stdout)
				}
			}
			calls := strings.Join(in.Calls, ",")
			if tc.wantClick == "" {
				if strings.Contains(calls, "click:") {
					t.Fatalf("rejected click reached input backend: %q", calls)
				}
			} else if !strings.Contains(calls, tc.wantClick) {
				t.Fatalf("input calls=%q, want click %q", calls, tc.wantClick)
			}
		})
	}
}

func TestRemoteDesktopCLIRequiresExplicitOptIn(t *testing.T) {
	root := newRootCmd(func(cfg *cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) { return nil, nil }
	})
	if root.PersistentFlags().Lookup("input-backend") == nil {
		t.Fatal("missing input-backend option to select compositor-authorized portal")
	}
	if root.PersistentFlags().Lookup("remember-input-permission") == nil {
		t.Fatal("missing explicit persistence setting")
	}
}

// Argument validation must precede any desktop session acquisition. Opening
// portal-backed input just to reject bad syntax can prompt for permission and
// initialize remote input channels even though no operation is possible.
func TestInputInvalidRuntimeArgumentsDoNotAcquireDesktopSession(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"invalid click delay", []string{"click", "--x", "0", "--y", "0", "--delay", "nonsense"}},
		{"missing typed text", []string{"type"}},
		{"invalid center rectangle", []string{"click", "--rect", "wrong"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			out, errOut, exit := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return nil, errors.New("unnecessary desktop session acquisition")
				}
			})
			if exit == 0 || opens != 0 || strings.Contains(out, "clicked") {
				t.Fatalf("invalid input %v opened %d sessions, exit=%d out=%q err=%q", tc.args, opens, exit, out, errOut)
			}
		})
	}
}

// Exercise actual CLI command resolution, session opening, method dispatch,
// and error publication across operations not covered by the basic matrix.
func TestSyntheticInputExtendedCommandsAndClipboardIndependentCalls(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		want   []string
		output string
	}{
		{"mousedown no coordinates", []string{"input", "mousedown", "--button", "2"}, []string{"mousedown"}, "mousedown button 2"},
		{"mousedown with coordinates", []string{"input", "mousedown", "--x", "9", "--y", "27"}, []string{"move:9,27", "mousedown"}, "mousedown button 1"},
		{"mousedown explicit signed coordinate", []string{"input", "mousedown", "--x=-1", "--y=-1"}, []string{"move:-1,-1", "mousedown"}, "mousedown button 1 at -1,-1"},
		{"mouseup no coordinates", []string{"input", "mouseup", "--button", "3"}, []string{"mouseup"}, "mouseup button 3"},
		{"mouseup with coordinates", []string{"input", "mouseup", "--x", "11", "--y", "15"}, []string{"move:11,15", "mouseup"}, "mouseup button 1"},
		{"mouseup explicit signed coordinate", []string{"input", "mouseup", "--x=-1", "--y=-1"}, []string{"move:-1,-1", "mouseup"}, "mouseup button 1 at -1,-1"},
		{"decimal padded coordinates", []string{"move", "--x", "010", "--y", "008"}, []string{"move:10,8"}, "moved to 10,8"},
		{"cursor", []string{"cursor"}, nil, "0,0"},
		{"coordinate space", []string{"cursor", "--space"}, nil, "kind=global-logical"},

		{"repeat defaults one", []string{"click", "--x", "0", "--y", "0"}, []string{"click:0,0"}, "clicked button 1"},
		{"repeat three", []string{"click", "--x", "0", "--y", "0", "--repeat", "3"}, []string{"click:0,0", "click:0,0", "click:0,0"}, "clicked button 1"},
		{"padded repeat", []string{"click", "--x", "0", "--y", "0", "--repeat", "010"}, slices.Repeat([]string{"click:0,0"}, 10), "clicked button 1"},
		{"padded scroll", []string{"scroll", "up", "--clicks=010"}, []string{"scroll-up:10"}, "scrolled up 10"},
		{"drag from explicit origin", []string{"drag", "--x1", "0", "--y1", "0", "--x2", "10", "--y2", "12"}, []string{"move:0,0", "mousedown", "move:10,12", "mouseup"}, "dragged 0,0 to 10,12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &pftest.Inputter{}
			out, errOut, exit := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, in, nil, nil), nil }
			})
			if exit != 0 || !strings.Contains(out, tc.output) || errOut != "" {
				t.Fatalf("command=%v code=%d stdout=%q stderr=%q", tc.args, exit, out, errOut)
			}
			if len(in.Calls) != len(tc.want) {
				t.Fatalf("unexpected backend call count %v want %v", in.Calls, tc.want)
			}
			for i := range tc.want {
				if in.Calls[i] != tc.want[i] {
					t.Fatalf("backend calls=%v want %v", in.Calls, tc.want)
				}
			}
		})
	}
}

func TestSyntheticInputCommandsSurfaceBackendFailuresBeforeReportingSuccess(t *testing.T) {
	failure := errors.New("synthetic keyboard/pointer backend disconnected")
	commands := [][]string{
		{"move", "--x", "10", "--y", "20"},
		{"click", "--x", "10", "--y", "20", "--repeat", "3"},
		{"click", "--repeat", "2", "--delay", "20ms", "--x", "10", "--y", "20"},
		{"drag", "--x1", "2", "--y1", "4", "--x2", "10", "--y2", "12"},
		{"click", "--rect", "10,20,30,40"},
		{"type", "text"}, {"input", "keydown", "ctrl"}, {"input", "keyup", "ctrl"},
		{"input", "mousedown", "--x", "10", "--y", "20"},
		{"input", "mouseup", "--x", "10", "--y", "20"},
		{"cursor"}, {"cursor", "--space"},
		{"scroll", "up"}, {"scroll", "down"},
		{"scroll", "left"}, {"scroll", "right"},
	}
	for _, args := range commands {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			in := &pftest.Inputter{Err: failure}
			out, errOut, exit := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, in, nil, nil), nil }
			})
			if exit == 0 || out != "" || !strings.Contains(errOut, failure.Error()) {
				t.Fatalf("backend failure not propagated: command=%v code=%d stdout=%q stderr=%q", args, exit, out, errOut)
			}
		})
	}
}

func TestSyntheticInputInvalidSyntaxCannotDispatchOrOpenAnUnavailableSession(t *testing.T) {
	for _, args := range [][]string{
		{"move", "unexpected"},
		{"input", "keydown"}, {"input", "keyup", "one", "two"},
		{"input", "mousedown", "unexpected"},
		{"click", "--active", "--screen", "--x", "2", "--y", "3"},
		{"click", "--active=false"}, {"click", "--active"},
		{"click", "--screen"}, {"click", "--screen", "--x", "-1", "--y", "5"},
		{"input", "select-file", "--window-contains", "Dialog", "relative-path"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			opened := 0
			_, _, exit := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, errors.New("unexpected session open")
				}
			})
			if exit == 0 || opened != 0 {
				t.Fatalf("invalid syntax triggered session open for %v: exit=%d opens=%d", args, exit, opened)
			}
		})
	}
}

// Refusing authorization must stop every input command before it can queue
// keystrokes, pointer events, or a success report. Each case is executed by
// Cobra, rather than calling a command callback in isolation.
func TestInputCommandsPropagateSessionAuthorizationFailure(t *testing.T) {
	denied := errors.New("synthetic private input authorization denied")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"move", []string{"move", "--x", "12", "--y", "8"}},
		{"click", []string{"click", "--x", "12", "--y", "8", "--repeat", "3"}},
		{"double click", []string{"click", "--repeat", "2", "--delay", "20ms", "--x", "12", "--y", "8"}},
		{"drag", []string{"drag", "--x1", "1", "--y1", "2", "--x2", "30", "--y2", "40"}},
		{"center", []string{"click", "--rect", "0,0,10,10"}},
		{"type", []string{"type", "private payload"}},
		{"keydown", []string{"input", "keydown", "shift"}},
		{"keyup", []string{"input", "keyup", "shift"}},
		{"mousedown", []string{"input", "mousedown", "--x", "12", "--y", "8"}},
		{"mouseup", []string{"input", "mouseup", "--x", "12", "--y", "8"}},
		{"cursor", []string{"cursor"}},
		{"coordinate space", []string{"cursor", "--space"}},
		{"scroll up", []string{"scroll", "up", "--clicks", "2"}},
		{"scroll down", []string{"scroll", "down", "--clicks", "2"}},
		{"scroll left", []string{"scroll", "left", "--clicks", "2"}},
		{"scroll right", []string{"scroll", "right", "--clicks", "2"}},

		{"window click", []string{"click", "--id", "synthetic-window", "--x", "1", "--y", "2"}},
		{"screen click", []string{"click", "--screen", "--x", "1", "--y", "2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			root := newRootCmd(func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { opens++; return nil, denied }
			})
			var out, stderr bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&stderr)
			root.SetArgs(tc.args)
			err := root.ExecuteContext(context.Background())
			if !errors.Is(err, denied) {
				t.Fatalf("authorization failure lost: command=%v err=%v", tc.args, err)
			}
			if opens != 1 {
				t.Fatalf("expected exactly one authorization attempt, got %d", opens)
			}
			if strings.Contains(out.String(), "sent") || strings.Contains(out.String(), "clicked") || strings.Contains(out.String(), "moved") {
				t.Fatalf("unauthorized action falsely reported as successful: %q", out.String())
			}
		})
	}
}

// A half-specified pointer location must not silently send an input action
// at the previous cursor position: the caller believes a different target
// was selected. Reject these commands before a consent-prompting session opens.
func TestInputCLIRejectsPartialMouseCoordinatesAndNegativeClickRepeatsBeforeAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"mouse down only x", []string{"input", "mousedown", "--x", "15"}},
		{"mouse down only sentinel x", []string{"input", "mousedown", "--x=-1"}},
		{"mouse up only sentinel y", []string{"input", "mouseup", "--y=-1"}},
		{"hex coordinate", []string{"move", "--x=0x10", "--y=20"}},
		{"hex repeat", []string{"click", "--repeat=0xa"}},
		{"hex scroll", []string{"scroll", "up", "--clicks=0xa"}},
		{"mouse down only y", []string{"input", "mousedown", "--y", "25"}},
		{"mouse up only x", []string{"input", "mouseup", "--x", "15"}},
		{"mouse up only y", []string{"input", "mouseup", "--y", "25"}},
		{"negative delay without coordinates", []string{"click", "--repeat", "2", "--delay=-1ms"}},
		{"double-click only x", []string{"click", "--repeat", "2", "--delay", "20ms", "--x=0"}},
		{"double-click only y", []string{"click", "--repeat", "2", "--delay", "20ms", "--y=0"}},
		{"drag without coordinates", []string{"drag"}},
		{"invalid drag button", []string{"drag", "--x1=0", "--y1=0", "--x2=5", "--y2=7", "--button=4"}},
		{"drag missing x1", []string{"drag", "--y1=0", "--x2=5", "--y2=7"}},
		{"drag missing y1", []string{"drag", "--x1=0", "--x2=5", "--y2=7"}},
		{"drag missing x2", []string{"drag", "--x1=0", "--y1=0", "--y2=7"}},
		{"drag missing y2", []string{"drag", "--x1=0", "--y1=0", "--x2=5"}},
		{"negative click repeat", []string{"click", "--x", "0", "--y", "0", "--repeat", "-2"}},
		{"zero click repeat", []string{"click", "--x", "0", "--y", "0", "--repeat", "0"}},
		{"negative click delay", []string{"click", "--x", "0", "--y", "0", "--repeat", "2", "--delay", "-1ms"}},
		{"invalid click button", []string{"click", "--x", "0", "--y", "0", "--button", "4"}},
		{"invalid mouse down button with coordinates", []string{"input", "mousedown", "--x", "0", "--y", "0", "--button", "4"}},
		{"invalid mouse up button with coordinates", []string{"input", "mouseup", "--x", "0", "--y", "0", "--button", "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := 0
			stdout, stderr, exit := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, errors.New("must not open desktop session")
				}
			})
			if exit == 0 || opened != 0 || stdout != "" || stderr == "" || strings.Contains(stderr, "must not open desktop session") {
				t.Fatalf("ambiguous input accepted: args=%v opened=%d exit=%d stdout=%q stderr=%q", tc.args, opened, exit, stdout, stderr)
			}
		})
	}
}

// math.MaxInt is rounded upward when converted to float64 on 64-bit Go.
// A coordinate equal to that rounded limit must not pass the comparison
// and then wrap into a negative pointer coordinate during int conversion.
func TestClickScreenRefusesCoordinatesAtRoundedIntMaximumBeforeInjection(t *testing.T) {
	for _, tc := range []struct {
		name           string
		scaleX, scaleY float64
	}{
		{"horizontal", math.Exp2(63), 1},
		{"vertical", 1, math.Exp2(63)},
		{"both", math.Exp2(63), math.Exp2(63)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &coordinateTestInput{Inputter: &pftest.Inputter{}, space: input.CoordinateSpaceInfo{Kind: input.CoordinateSpacePhysical, ScaleX: tc.scaleX, ScaleY: tc.scaleY}}
			outs := &outputTestLister{outs: []output.Info{{Available: true, Geometry: output.Geometry{W: 100, H: 100}, ResolutionW: 100, ResolutionH: 100}}}
			out, stderr, exit := captureRunIO(t, []string{"click", "--screen", "--x=1", "--y=1"}, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.NewWithOutputs(nil, in, nil, outs, nil), nil
				}
			})
			if exit == 0 || len(in.Calls) != 0 || !strings.Contains(stderr, "outside pointer range") {
				t.Fatalf("overflow was dispatched: exit=%d stdout=%q stderr=%q calls=%v", exit, out, stderr, in.Calls)
			}
		})
	}
}

func TestInputHotkeyCLIValidatesBeforeOpeningSession(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"missing", nil, "choose exactly one"},
		{"bad output", []string{"--combo", "F8", "--output", "text"}, "unknown flag: --output"},
		{"bad button", []string{"--button", "wheel"}, "invalid mouse button"},
		{"both filters", []string{"--button", "left", "--combo", "F8"}, "choose exactly one"},
		{"bad chord", []string{"--combo", "Ctrl+"}, "unsupported key"},
		{"bad event", []string{"--combo", "F8", "--event", "held"}, "unsupported transition"},
		{"malformed flag", []string{"--combo", "F8", "--timeout", "bad"}, "invalid argument"},
		{"negative timeout", []string{"--combo", "F8", "--timeout", "-1s"}, "non-negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := 0
			cmd := inputHotkeyCmd(func(context.Context) (*perfuncted.Session, error) {
				called++
				return nil, errors.New("unexpected open")
			})
			cmd.SetArgs(append([]string{"listen"}, tc.args...))
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetOut(&bytes.Buffer{})
			err := cmd.ExecuteContext(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v; want %q", err, tc.want)
			}
			if called != 0 {
				t.Fatalf("opened backend for invalid CLI filter (%d calls)", called)
			}
		})
	}
}

func TestInputHotkeyCLISelectsObservationOnly(t *testing.T) {
	cases := []struct{ args []string }{
		{[]string{"--combo", "F8", "--event", "press"}},
		{[]string{"--button", "left", "--event", "both"}},
		{[]string{"--button", "middle", "--event", "release"}},
		{[]string{"--button", "right"}},
		{[]string{"--button", "1"}},
		{[]string{"--button", "2"}},
		{[]string{"--button", "3"}},
	}
	sentinel := errors.New("observation opener selected")
	for i, tc := range cases {
		t.Run(fmt.Sprintf("valid-%d", i), func(t *testing.T) {
			called := 0
			cmd := inputHotkeyCmd(func(context.Context) (*perfuncted.Session, error) { called++; return nil, sentinel })
			cmd.SetArgs(append([]string{"listen"}, tc.args...))
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetOut(&bytes.Buffer{})
			if err := cmd.ExecuteContext(context.Background()); !errors.Is(err, sentinel) {
				t.Fatal(err)
			}
			if called != 1 {
				t.Fatalf("observer opened %d times", called)
			}
		})
	}
}

func TestInputHotkeyCLICanceledAndTimedOutContext(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		ctx   context.Context
		flags []string
		want  error
	}{
		{canceled, []string{"--combo", "F8"}, context.Canceled},
		{context.Background(), []string{"--combo", "F8", "--timeout", "10ms"}, context.DeadlineExceeded},
	} {
		cmd := inputHotkeyCmd(func(ctx context.Context) (*perfuncted.Session, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		cmd.SetArgs(append([]string{"listen"}, tc.flags...))
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		if err := cmd.ExecuteContext(tc.ctx); !errors.Is(err, tc.want) {
			t.Fatal(err)
		}
	}
}

// TestInputHotkeyCLIControlledX11 exercises the actual Session, command,
// JSON streaming and cancellation using synthetic input in isolated Xvfb.
// It does not establish physical-input provenance on a native Xorg desktop.
func TestInputHotkeyCLIControlledX11(t *testing.T) {
	if os.Getenv("PF_X11_OBSERVATION_INTEGRATION") != "1" {
		t.Skip("requires isolated Xvfb")
	}
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	t.Setenv("DISPLAY", display)
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_SESSION_TYPE", "x11")
	sender, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	if err := xtest.Init(sender); err != nil {
		t.Fatal(err)
	}
	// F8 is typically X11 keysym 0xffc5; derive the actual mapped keycode.
	reply, err := xproto.GetKeyboardMapping(sender, xproto.Setup(sender).MinKeycode,
		byte(int(xproto.Setup(sender).MaxKeycode)-int(xproto.Setup(sender).MinKeycode)+1)).Reply()
	if err != nil {
		t.Fatal(err)
	}
	key := byte(0)
	stride := int(reply.KeysymsPerKeycode)
	for i := 0; i+stride <= len(reply.Keysyms); i += stride {
		for _, sym := range reply.Keysyms[i : i+stride] {
			if uint32(sym) == 0xffc5 {
				key = byte(int(xproto.Setup(sender).MinKeycode) + i/stride)
				break
			}
		}
		if key != 0 {
			break
		}
	}
	if key == 0 {
		t.Fatal("F8 absent from isolated keymap")
	}
	root := xproto.Setup(sender).DefaultScreen(sender).Root
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var out bytes.Buffer
	cmd := newRootCmd(defaultOpenPFFactory)
	cmd.SetArgs([]string{"input", "hotkey", "listen", "--combo", "F8", "--event", "both"})
	cmd.SetOut(&out)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	finished := make(chan error, 1)
	go func() { finished <- cmd.ExecuteContext(ctx) }()
	// Generate multiple candidate transitions after registration has time to
	// finish; no unbounded retries or production input injection.
	time.Sleep(200 * time.Millisecond)
	for j := 0; j < 5; j++ {
		for _, kind := range []byte{xproto.KeyPress, xproto.KeyRelease} {
			if err := xtest.FakeInputChecked(sender, kind, key, xproto.TimeCurrentTime, root, 0, 0, 0).Check(); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(60 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-finished:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("CLI streaming listener did not cancel")
	}
	output := out.String()
	if !strings.Contains(output, `"source":"x11-xi2"`) ||
		!strings.Contains(output, `"transition":"press"`) ||
		!strings.Contains(output, `"transition":"release"`) {
		t.Fatalf("missing JSON hotkey transitions: %q", output)
	}
}

type cliObservationSub struct {
	events chan input.ObservationEvent
	err    error
}

func (s *cliObservationSub) Events() <-chan input.ObservationEvent { return s.events }
func (s *cliObservationSub) Err() error                            { return s.err }
func (s *cliObservationSub) Close() error                          { return nil }

type cliFailedWriter struct{ err error }

func (w cliFailedWriter) Write([]byte) (int, error) { return 0, w.err }

func TestInputHotkeyStreamContract(t *testing.T) {
	t.Run("blocked-output", func(t *testing.T) {
		events := make(chan input.ObservationEvent, 1)
		events <- input.ObservationEvent{Kind: "hotkey", ID: "F8", Transition: "press"}
		checkFullPipeCancellation(t, func(ctx context.Context, out io.Writer) error {
			return streamInputObservation(ctx, &cliObservationSub{events: events}, out)
		})
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sub := &cliObservationSub{events: make(chan input.ObservationEvent)}
		if err := streamInputObservation(ctx, sub, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		sub := &cliObservationSub{events: make(chan input.ObservationEvent)}
		if err := streamInputObservation(ctx, sub, &bytes.Buffer{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
	for _, tc := range []struct {
		name  string
		cause error
		want  error
	}{
		{"normal", nil, nil},
		{"subscription-cancel", context.Canceled, nil},
		{"event-loss", input.ErrObservationLoss, input.ErrObservationLoss},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make(chan input.ObservationEvent)
			close(events)
			sub := &cliObservationSub{events: events, err: tc.cause}
			err := streamInputObservation(context.Background(), sub, &bytes.Buffer{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
		})
	}
	t.Run("json", func(t *testing.T) {
		events := make(chan input.ObservationEvent, 2)
		events <- input.ObservationEvent{Kind: "hotkey", ID: "F8", Transition: "press", Source: "x11-xi2"}
		events <- input.ObservationEvent{Kind: "hotkey", ID: "F8", Transition: "release", Source: "x11-xi2"}
		close(events)
		var buf bytes.Buffer
		if err := streamInputObservation(context.Background(), &cliObservationSub{events: events}, &buf); err != nil {
			t.Fatal(err)
		}
		if strings.Count(buf.String(), "x11-xi2") != 2 {
			t.Fatal(buf.String())
		}
	})
	t.Run("writer-error", func(t *testing.T) {
		events := make(chan input.ObservationEvent, 1)
		events <- input.ObservationEvent{Kind: "hotkey", ID: "F8", Transition: "press"}
		sentinel := errors.New("failed writer")
		err := streamInputObservation(context.Background(), &cliObservationSub{events: events}, cliFailedWriter{err: sentinel})
		if !errors.Is(err, sentinel) {
			t.Fatal(err)
		}
	})
}

func TestInputHotkeyCLIRejectsSessionWithoutObserver(t *testing.T) {
	cmd := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, nil, nil), nil }
	})
	cmd.SetArgs([]string{"input", "hotkey", "listen", "--combo", "F8"})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	if err := cmd.ExecuteContext(context.Background()); err == nil {
		t.Fatal("CLI accepted unavailable observation capability")
	}
}

func TestInputHotkeyReaderLeavesDuringStartup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	opening := make(chan struct{})
	cmd := inputHotkeyCmd(func(ctx context.Context) (*perfuncted.Session, error) {
		close(opening)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	cmd.SetArgs([]string{"listen", "--combo", "F8"})
	cmd.SetOut(writer)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	result := make(chan error, 1)
	go func() { result <- cmd.ExecuteContext(ctx) }()
	select {
	case <-opening:
	case err := <-result:
		t.Fatalf("listener failed before startup: %v", err)
	case <-ctx.Done():
		t.Fatal("listener did not start opening the observer")
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, syscall.EPIPE) || ctx.Err() != nil {
		t.Fatalf("listener returned %v with caller context %v, want prompt broken pipe", err, ctx.Err())
	}
}

type unsupportedPointerLocationInputter struct {
	*pftest.Inputter
}

func (unsupportedPointerLocationInputter) PointerLocation(context.Context) (int, int, error) {
	return 0, 0, perfuncted.ErrUnsupported
}

type cursorPositionWindowManager struct {
	*pftest.Manager
	x, y       int
	closeCalls int
}

func (m *cursorPositionWindowManager) CursorPosition(context.Context) (int, int, error) {
	return m.x, m.y, nil
}

func (*cursorPositionWindowManager) SupportedOperations() []string {
	return []string{"cursor-position"}
}

func (m *cursorPositionWindowManager) Close() error {
	m.closeCalls++
	return m.Manager.Close()
}

func TestInputLocationFallsBackToWindowCursorWhenInjectionBackendCannotReportIt(t *testing.T) {
	inputSession := pftest.New(nil, unsupportedPointerLocationInputter{Inputter: &pftest.Inputter{}}, nil, nil)
	windowManager := &cursorPositionWindowManager{Manager: &pftest.Manager{}, x: 73, y: 118}
	windowSession := pftest.New(nil, nil, windowManager, nil)
	var stdout bytes.Buffer
	cmd := inputCmd(
		func(context.Context) (*perfuncted.Session, error) { return inputSession, nil },
		nil,
		func(context.Context) (*perfuncted.Session, error) { return windowSession, nil },
	)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"cursor"})
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("cursor failed with a window cursor backend available: %v", err)
	}
	if got := stdout.String(); got != "73,118\n" {
		t.Fatalf("cursor output = %q, want %q", got, "73,118\n")
	}
	if windowManager.closeCalls != 1 {
		t.Fatalf("fallback window session closed %d times, want once", windowManager.closeCalls)
	}
}

func TestInputLocationJSONFallsBackOnlyWhenObservationUnsupported(t *testing.T) {
	s := pftest.New(nil, unsupportedPointerLocationInputter{Inputter: &pftest.Inputter{}}, nil, nil)
	manager := &cursorPositionWindowManager{Manager: &pftest.Manager{}, x: -73, y: 118}
	windowSession := pftest.New(nil, nil, manager, nil)
	var stdout bytes.Buffer
	cmd := inputCmd(func(context.Context) (*perfuncted.Session, error) { return s, nil }, nil, func(context.Context) (*perfuncted.Session, error) {
		return windowSession, nil
	})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"cursor", "--json"})
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	before := time.Now()
	if err := cmd.Execute(); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	var got input.PointerObservation
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	wantSpace := input.CoordinateSpaceInfo{Kind: input.CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1}
	if got.X != -73 || got.Y != 118 || got.Provider != "kwin" || got.CoordinateSpace != wantSpace || got.ObservedAt.Before(before) || got.ObservedAt.After(time.Now()) || manager.closeCalls != 1 {
		t.Fatalf("fallback output=%+v closes=%d", got, manager.closeCalls)
	}
}

func TestInputLocationJSONPreservesObservationFailure(t *testing.T) {
	denied := errors.New("synthetic observation denied")
	s := pftest.New(nil, observedPointerInputter{Inputter: &pftest.Inputter{}, err: denied}, nil, nil)
	var stdout bytes.Buffer
	cmd := inputCmd(func(context.Context) (*perfuncted.Session, error) { return s, nil }, nil, func(context.Context) (*perfuncted.Session, error) {
		t.Fatal("unexpected fallback on observation failure")
		return nil, nil
	})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"cursor", "--json"})
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); !errors.Is(err, denied) || stdout.Len() != 0 {
		t.Fatalf("output=%q err=%v", stdout.String(), err)
	}
}

type observedPointerInputter struct {
	*pftest.Inputter
	result input.PointerObservation
	err    error
}

func (p observedPointerInputter) ObservePointer(context.Context) (input.PointerObservation, error) {
	return p.result, p.err
}

func TestInputLocationJSONObservation(t *testing.T) {
	want := input.PointerObservation{
		X: -42, Y: 0,
		CoordinateSpace: input.CoordinateSpaceInfo{Kind: input.CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1},
		Provider:        "gnome-native",
		ObservedAt:      time.Date(2026, 11, 24, 15, 0, 0, 123, time.UTC),
	}
	s := pftest.New(nil, observedPointerInputter{Inputter: &pftest.Inputter{}, result: want}, nil, nil)
	var stdout bytes.Buffer
	cmd := inputCmd(func(context.Context) (*perfuncted.Session, error) { return s, nil }, nil, func(context.Context) (*perfuncted.Session, error) { t.Fatal("unexpected fallback"); return nil, nil })
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"cursor", "--json"})
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var got input.PointerObservation
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

type failedInputReader struct{}

func (failedInputReader) Read([]byte) (int, error) {
	return 0, errors.New("synthetic stdin read failure")
}

// Input requests that cannot be fulfilled without a capability must not open
// any desktop, and failed stdin reads must not inject a partial payload.
func TestInputCLIRejectsMissingCapabilityAndFailedStdinWithoutAuthorization(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		args  []string
		input io.Reader
		want  string
	}{
		{"relative pointer needs window", []string{"move", "--dx", "0", "--dy", "0"}, nil, "requires window capability"},
		{"window click needs window", []string{"click", "--window-contains", "Editor", "--x", "0", "--y", "0"}, nil, "requires windows capability"},
		{"screenshot click needs outputs", []string{"click", "--screen", "--x", "0", "--y", "0"}, nil, "requires outputs capability"},
		{"file selection needs dialog", []string{"input", "select-file", "--window-contains", "Open", file}, nil, "requires window and clipboard capabilities"},
		{"failed stdin read", []string{"type", "--stdin"}, failedInputReader{}, "synthetic stdin read failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			open := func(context.Context) (*perfuncted.Session, error) {
				opens++
				return nil, errors.New("desktop authorization attempted")
			}
			cmd := inputCmd(open, nil)
			args := tc.args
			if args[0] == "type" {
				cmd = keyboardTextCmd(open, nil, nil, inputCommandSync(nil), false, nil)
				args = args[1:]
			}
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs(args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			if tc.input != nil {
				cmd.SetIn(tc.input)
			}
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) || opens != 0 {
				t.Fatalf("args=%v unauthorized opens=%d err=%v expected %q", tc.args, opens, err, tc.want)
			}
		})
	}
}

type relativeSyncFailureInput struct {
	*relativePointerInput
	err   error
	calls int
}

func (i *relativeSyncFailureInput) Sync(context.Context) error { i.calls++; return i.err }

// Relative moves first verify an authoritative logical coordinate space and
// read a fresh cursor location. Failure during the actual move or the
// subsequently requested sync must never produce a successful move receipt.
func TestRelativePointerCLIPropagatesLateMovementAndSyncFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		sync bool
	}{
		{"movement refused", false},
		{"post-movement synchronization refused", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := errors.New("synthetic pointer backend denied late operation")
			i, w := newRelativePointerBackend(100, 200)
			input := &relativeSyncFailureInput{relativePointerInput: i, err: failure}
			if !tc.sync {
				i.Inputter.Err = failure
			}
			opens := 0
			args := []string{"move", "--dx=7", "--dy=-3", "--verify=false"}
			if tc.sync {
				args = append([]string{"--sync"}, args...)
			}
			stdout, stderr, exit := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return perfuncted.NewSessionForTesting(nil, input, w, nil, nil), nil
				}
			})
			expectedSyncs := 0
			if tc.sync {
				expectedSyncs = 1
			}
			if exit == 0 || stdout != "" || !strings.Contains(stderr, failure.Error()) || opens != 1 || input.calls != expectedSyncs {
				t.Fatalf("late failure misreported args=%v exit=%d out=%q err=%q opens=%d syncs=%d", args, exit, stdout, stderr, opens, input.calls)
			}
			if tc.sync && (len(i.Calls) != 1 || i.Calls[0] != "move:107,197") {
				t.Fatalf("synchronization attempted without a successful move: %v", i.Calls)
			}
			if !tc.sync && (len(i.Calls) != 1 || i.Calls[0] != "move:107,197" || i.x != 100 || i.y != 200) {
				t.Fatalf("failed move changed pointer position or attempted unexpected calls: position=%d,%d calls=%v", i.x, i.y, i.Calls)
			}
		})
	}
}

// The command factory may be used without a window-capable session opener.
// It must reject relative motion before attempting input authorization.
func TestRelativePointerRequiresWindowOpenerBeforeAuthorization(t *testing.T) {
	opens := 0
	cmd := inputCmd(func(context.Context) (*perfuncted.Session, error) {
		opens++
		return nil, errors.New("unexpected desktop authorization")
	}, nil)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"move", "--dx=7", "--dy=0"})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	err := cmd.ExecuteContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), "requires window capability") || stdout.Len() != 0 || opens != 0 {
		t.Fatalf("unsupported relative motion requested desktop access err=%v opens=%d out=%q", err, opens, stdout.String())
	}
}

type relativePointerInput struct {
	*pftest.Inputter
	x, y        int
	locationErr error
	spaceErr    error
	space       input.CoordinateSpaceInfo
}

func (i *relativePointerInput) PointerCoordinateSpace(context.Context) (input.CoordinateSpaceInfo, error) {
	return i.space, i.spaceErr
}
func (i *relativePointerInput) PointerLocation(context.Context) (int, int, error) {
	return i.x, i.y, i.locationErr
}
func (i *relativePointerInput) MouseMove(ctx context.Context, x, y int) error {
	if err := i.Inputter.MouseMove(ctx, x, y); err != nil {
		return err
	}
	i.x, i.y = x, y
	return nil
}

type relativePointerWindow struct {
	*pftest.Manager
	in               *relativePointerInput
	cursorErr        error
	freeze           bool
	frozenX, frozenY int
}

func (w *relativePointerWindow) SupportedOperations() []string { return []string{"cursor-position"} }
func (w *relativePointerWindow) CursorPosition(context.Context) (int, int, error) {
	if w.freeze {
		return w.frozenX, w.frozenY, w.cursorErr
	}
	return w.in.x, w.in.y, w.cursorErr
}
func runRelativePointerCLI(t *testing.T, i *relativePointerInput, w *relativePointerWindow, args ...string) (string, string, int) {
	t.Helper()
	return captureRunIO(t, args, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return perfuncted.NewSessionForTesting(nil, i, w, nil, nil), nil
		}
	})
}
func newRelativePointerBackend(x, y int) (*relativePointerInput, *relativePointerWindow) {
	i := &relativePointerInput{Inputter: &pftest.Inputter{}, x: x, y: y, space: input.CoordinateSpaceInfo{Kind: input.CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1}}
	return i, &relativePointerWindow{Manager: &pftest.Manager{}, in: i}
}
func TestRelativePointerCLISuccessAndFallbackToCompositor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fallback bool
		verify   bool
	}{
		{"input coordinates", false, true},
		{"compositor fallback", true, true},
		{"no verification", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, w := newRelativePointerBackend(100, 200)
			if tc.fallback {
				i.locationErr = input.ErrNotSupported
			}
			args := []string{"move", "--dx=13", "--dy=-7"}
			if !tc.verify {
				args = append(args, "--verify=false")
			}
			out, stderr, code := runRelativePointerCLI(t, i, w, args...)
			if code != 0 || !strings.Contains(out, "113,193") || len(i.Calls) != 1 || i.Calls[0] != "move:113,193" {
				t.Fatalf("relative movement: code=%d out=%q stderr=%q calls=%v", code, out, stderr, i.Calls)
			}
		})
	}
}
func TestRelativePointerCLIRejectsUnsafeCoordinatesBeforeInput(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		x, y   int
		modify func(*relativePointerInput, *relativePointerWindow)
		want   string
	}{
		{"positive-overflow", []string{"move", "--dx=2", "--verify=false"}, math.MaxInt - 1, 0, nil, "overflows"},
		{"negative-overflow", []string{"move", "--dx=-2", "--verify=false"}, math.MinInt + 1, 0, nil, "overflows"},
		{"y-overflow", []string{"move", "--dy=2", "--verify=false"}, 0, math.MaxInt - 1, nil, "overflows"},
		{"untrusted-scale", []string{"move", "--dx=2"}, 0, 0, func(i *relativePointerInput, _ *relativePointerWindow) { i.space.ScaleX = 1.25 }, "logical pointer coordinate scale"},
		{"coordinate-space-failure", []string{"move", "--dx=2"}, 0, 0, func(i *relativePointerInput, _ *relativePointerWindow) {
			i.spaceErr = errors.New("synthetic coordinate space failure")
		}, "synthetic coordinate space failure"},
		{"location-failure", []string{"move", "--dx=2"}, 0, 0, func(i *relativePointerInput, _ *relativePointerWindow) {
			i.locationErr = errors.New("synthetic cursor query failed")
		}, "synthetic cursor query failed"},
		{"compositor-failure", []string{"move", "--dx=2"}, 0, 0, func(i *relativePointerInput, w *relativePointerWindow) {
			i.locationErr = input.ErrNotSupported
			w.cursorErr = errors.New("synthetic compositor error")
		}, "synthetic compositor error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i, w := newRelativePointerBackend(tc.x, tc.y)
			if tc.modify != nil {
				tc.modify(i, w)
			}
			out, stderr, code := runRelativePointerCLI(t, i, w, tc.args...)
			if code == 0 || !strings.Contains(stderr, tc.want) || len(i.Calls) != 0 {
				t.Fatalf("unsafe operation: code=%d out=%q stderr=%q calls=%v", code, out, stderr, i.Calls)
			}
		})
	}
}

func TestRelativePointerCLIRequiresFreshCompositorVerification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*relativePointerWindow)
		want      string
	}{
		{"stale-position", func(w *relativePointerWindow) { w.freeze = true; w.frozenX = 100; w.frozenY = 200 }, "relative pointer move unverified"},
		{"compositor-read-error", func(w *relativePointerWindow) { w.cursorErr = errors.New("synthetic post-move cursor failure") }, "relative pointer position verification"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, w := newRelativePointerBackend(100, 200)
			tc.configure(w)
			out, stderr, code := runRelativePointerCLI(t, i, w, "move", "--dx=7", "--dy=9")
			if code == 0 || !strings.Contains(stderr, tc.want) || len(i.Calls) != 1 || i.Calls[0] != "move:107,209" {
				t.Fatalf("unverified cursor move: code=%d out=%q stderr=%q calls=%v", code, out, stderr, i.Calls)
			}
		})
	}
}

func TestInputSmoothCLIRejectsInvalidFlagsBeforeSession(t *testing.T) {
	for _, args := range [][]string{
		{"move", "--x=5", "--y=0", "--duration=-1s"},
		{"move", "--x=5", "--y=0", "--from-x=1", "--from-y=2"},
		{"move", "--x=5", "--y=0", "--duration=0", "--easing=ease-in-out"},
		{"move", "--x=5", "--y=0", "--curve=0.2"},
		{"move", "--x=5", "--y=0", "--seed=3"},
		{"drag", "--x1=0", "--y1=0", "--x2=5", "--y2=7", "--variation=2"},
		{"move", "--x=5", "--y=0", "--duration=11s"},
		{"move", "--x=5", "--y=0", "--duration=20ms", "--easing=nope"},
		{"move", "--x=5", "--y=0", "--duration=20ms", "--curve=NaN"},
		{"move", "--x=5", "--y=0", "--duration=20ms", "--variation=17"},
		{"move", "--x=5", "--y=0", "--duration=20ms", "--from-x=1"},
		{"drag", "--x1=0", "--y1=0", "--x2=5", "--y2=7", "--duration=20ms", "--easing=nope"},
		{"drag", "--x1=0", "--y1=0", "--x2=5", "--y2=7", "--duration=10ms", "--curve=0.8"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			opens := 0
			cmd := inputCmd(func(context.Context) (*perfuncted.Session, error) {
				opens++
				return pftest.New(nil, &pftest.Inputter{}, nil, nil), nil
			}, nil)
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(args)
			if err := cmd.ExecuteContext(context.Background()); err == nil {
				t.Fatal("accepted invalid motion")
			}
			if opens != 0 || out.Len() != 0 {
				t.Fatalf("session opened or success output: opens=%d out=%q", opens, out.String())
			}
		})
	}
}
func TestInputSmoothCLIEmitsSingleOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		last string
		out  string
		drag bool
	}{
		{"immediate", []string{"move", "--x=7", "--y=9"}, "move:7,9", "moved to 7,9", false},
		{"smooth-explicit", []string{"move", "--from-x=1", "--from-y=2", "--x=70", "--y=90", "--duration=40ms", "--easing=ease-in-out", "--seed=3", "--variation=2"}, "move:70,90", "moved to 70,90", false},
		{"smooth-drag", []string{"drag", "--x1=1", "--y1=2", "--x2=70", "--y2=90", "--duration=40ms", "--curve=0.2"}, "mouseup", "dragged 1,2 to 70,90", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &pftest.Inputter{}
			cmd := inputCmd(func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, backend, nil, nil), nil }, nil)
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(tc.args)
			if err := cmd.ExecuteContext(context.Background()); err != nil {
				t.Fatal(err)
			}
			calls := backend.Calls
			if len(calls) == 0 || calls[len(calls)-1] != tc.last {
				t.Fatalf("calls=%v", calls)
			}
			if strings.TrimSpace(out.String()) != tc.out {
				t.Fatalf("output=%q", out.String())
			}
			if tc.drag {
				down, up := 0, 0
				for _, c := range calls {
					if c == "mousedown" {
						down++
					}
					if c == "mouseup" {
						up++
					}
				}
				if down != 1 || up != 1 || len(calls) < 4 {
					t.Fatalf("drag calls=%v", calls)
				}
			}
		})
	}
}
func TestInputSmoothCLIUnknownOriginDoesNotClaimSuccess(t *testing.T) {
	backend := &pftest.Inputter{Err: input.ErrNotSupported}
	cmd := inputCmd(func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, backend, nil, nil), nil }, nil)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"move", "--x=10", "--y=20", "--duration=40ms"})
	err := cmd.ExecuteContext(context.Background())
	if !errors.Is(err, input.ErrNotSupported) || len(backend.Calls) != 0 || out.Len() != 0 {
		t.Fatalf("unknown origin err=%v calls=%v out=%q", err, backend.Calls, out.String())
	}
}

type inputWithoutSync struct{ pftest.Inputter }

func (*inputWithoutSync) SupportedOperations() []string {
	return []string{"keyboard", "type-literal", "pointer", "click", "scroll", "pointer-location"}
}

func TestInputSyncUnsupportedBeforeDispatch(t *testing.T) {
	script := filepath.Join(t.TempDir(), "actions.pf")
	for _, action := range []string{"type hello", "click --x 4 --y 8", "paste text"} {
		if err := os.WriteFile(script, []byte("# comment\n"+action+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{strings.Fields(action), {"run", script}} {
			in := &inputWithoutSync{}
			cb := &pftest.Clipboard{Text: "original"}
			out, stderr, exit := captureRunIO(t, append(args, "--sync"), func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, in, nil, cb), nil }
			})
			if exit == 0 || out != "" || !strings.Contains(stderr, "input not sent: --sync") || len(in.Calls) != 0 || cb.Text != "original" ||
				(args[0] == "run" && !strings.Contains(stderr, "script line 2")) {
				t.Fatalf("%v %q: exit %d, out %q, err %q, input %v, clipboard %q", args, action, exit, out, stderr, in.Calls, cb.Text)
			}
		}
	}
}

type inputSyncOnlyFailure struct {
	*pftest.Inputter
	syncFailure error
	calls       int
}

func (f *inputSyncOnlyFailure) Sync(context.Context) error { f.calls++; return f.syncFailure }

// Every --sync command must finish its input action, then refuse to report
// success if the compositor does not acknowledge the synchronization barrier.
// A mock that fails every input call would never reach these branches.
func TestInputCommandsRejectPostMutationSynchronizationFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantCall string
	}{
		{"move", []string{"move", "--x", "5", "--y", "9"}, "move:5,9"},
		{"click", []string{"click", "--x", "4", "--y", "8"}, "click:4,8"},
		{"double click at explicit origin", []string{"click", "--repeat", "2", "--delay", "20ms", "--x=0", "--y=0"}, "click:0,0"},
		{"drag", []string{"drag", "--x1", "1", "--y1", "2", "--x2", "7", "--y2", "8"}, "move:1,2"},
		{"center", []string{"click", "--rect", "0,0,10,10"}, "click:5,5"},
		{"type", []string{"type", "hello"}, "type-literal:hello"},
		{"keydown", []string{"input", "keydown", "ctrl"}, "down:ctrl"},
		{"keyup", []string{"input", "keyup", "ctrl"}, "up:ctrl"},
		{"mousedown", []string{"input", "mousedown", "--button", "2"}, "mousedown"},
		{"mouseup", []string{"input", "mouseup", "--button", "2"}, "mouseup"},
		{"scroll up", []string{"scroll", "up", "--clicks", "2"}, "scroll-up:2"},
		{"scroll down", []string{"scroll", "down", "--clicks", "2"}, "scroll-down:2"},
		{"scroll left", []string{"scroll", "left", "--clicks", "2"}, "scroll-left:2"},
		{"scroll right", []string{"scroll", "right", "--clicks", "2"}, "scroll-right:2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errSync := errors.New("synthetic compositor barrier failed")
			input := &inputSyncOnlyFailure{Inputter: &pftest.Inputter{}, syncFailure: errSync}
			args := append([]string{"--sync"}, tc.args...)
			out, stderr, exit := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, input, nil, nil), nil }
			})
			if exit == 0 || out != "" || !strings.Contains(stderr, errSync.Error()) || input.calls != 1 {
				t.Fatalf("sync failure was hidden: args=%v status=%d out=%q stderr=%q syncCalls=%d inputCalls=%v", args, exit, out, stderr, input.calls, input.Inputter.Calls)
			}
			if len(input.Inputter.Calls) == 0 {
				t.Fatal("sync called without performing any input mutation")
			}
			found := false
			for _, call := range input.Inputter.Calls {
				if call == tc.wantCall {
					found = true
				}
			}
			if !found {
				t.Fatalf("mutating action %q was not executed before sync: %v", tc.wantCall, input.Inputter.Calls)
			}
		})
	}
}

type syntheticWindowClickSyncFailure struct {
	*coverageTitleClickInput
	failure error
}

func (s *syntheticWindowClickSyncFailure) Sync(context.Context) error { return s.failure }

type syntheticPickerActivationFailure struct {
	*pftest.Manager
	failure error
}

func (s *syntheticPickerActivationFailure) ActivateByID(context.Context, string) error {
	return s.failure
}

func TestClickWindowRejectsFailedSynchronizationWithoutSuccessOutput(t *testing.T) {
	failure := errors.New("synthetic synchronization refused")
	in := &syntheticWindowClickSyncFailure{
		coverageTitleClickInput: &coverageTitleClickInput{
			Inputter: &pftest.Inputter{},
			space:    input.CoordinateSpaceInfo{Kind: input.CoordinateSpaceLogical, ScaleX: 1, ScaleY: 1},
		},
		failure: failure,
	}
	manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "editor", Title: "Editor", X: 10, Y: 20, W: 100, H: 100}}}}
	opener := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, in, manager, nil), nil }
	cmd := inputCmd(opener, &cliConfig{sync: true}, opener)
	cmd.SetArgs([]string{"click", "--id", "editor", "--x", "3", "--y", "5"})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	if err := cmd.ExecuteContext(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("failed synchronization not reported: %v", err)
	}
	if stdout.Len() != 0 || len(in.Inputter.Calls) != 1 || in.Inputter.Calls[0] != "click:13,25" {
		t.Fatalf("unexpected output=%q input calls=%v", stdout.String(), in.Inputter.Calls)
	}
}

func TestFilePickerStopsOnMissingTargetOrFailedActivation(t *testing.T) {
	failure := errors.New("synthetic activation denied")
	destination := filepath.Join(t.TempDir(), "test-file.txt")
	if err := os.WriteFile(destination, []byte("private synthetic fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		manager   window.Manager
		wantError error
	}{
		{name: "missing target", manager: &pftest.Manager{Lists: [][]window.Info{{}}}, wantError: window.ErrWindowNotFound},
		{name: "activation rejected", manager: &syntheticPickerActivationFailure{Manager: &pftest.Manager{Lists: [][]window.Info{{{NativeID: "chooser", Title: "File Upload", AppID: "chooser", Active: true}}}}, failure: failure}, wantError: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &pftest.Inputter{}
			cb := &pftest.Clipboard{Text: "previous clipboard"}
			opener := func(ctx context.Context) (*perfuncted.Session, error) {
				if !contextutil.KeyboardCommandStartup(ctx) {
					t.Fatal("file picker must prepare a keyboard before dispatch")
				}
				return pftest.New(nil, in, tc.manager, cb), nil
			}
			cmd := inputCmd(opener, nil, nil, nil, opener)
			cmd.SetArgs([]string{"input", "select-file", "--window-contains", "File Upload", destination})
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(io.Discard)
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			err := cmd.ExecuteContext(context.Background())
			if !errors.Is(err, tc.wantError) {
				t.Fatalf("target failure not reported: %v, wanted %v", err, tc.wantError)
			}
			if stdout.Len() != 0 || len(in.Calls) != 0 || cb.Text != "previous clipboard" {
				t.Fatalf("rejected file selection leaked output=%q, input=%v, clipboard=%q", stdout.String(), in.Calls, cb.Text)
			}
		})
	}
}

func TestRelativePointerMovePropagatesSecondaryOpenerFailure(t *testing.T) {
	failure := errors.New("synthetic window authorization denied")
	openCalls := 0
	opener := func(context.Context) (*perfuncted.Session, error) { openCalls++; return nil, failure }
	cmd := inputCmd(nil, nil, opener)
	cmd.SetArgs([]string{"move", "--dx", "4", "--dy", "5"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	if err := cmd.ExecuteContext(context.Background()); !errors.Is(err, failure) || openCalls != 1 {
		t.Fatalf("secondary authorization failure not propagated: err=%v openCalls=%d", err, openCalls)
	}
}

func TestRemoteDesktopCLIOptionalInfoCanBuildOptions(t *testing.T) {
	for _, tt := range []struct {
		name               string
		required, optional []perfuncted.Capability
		remember           bool
	}{
		{name: "required input", required: []perfuncted.Capability{perfuncted.CapabilityInput}},
		{name: "optional info includes input", optional: []perfuncted.Capability{perfuncted.CapabilityInput, perfuncted.CapabilityWindows, perfuncted.CapabilityScreen}},
		{name: "remember user consent", optional: []perfuncted.Capability{perfuncted.CapabilityInput}, remember: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // options must validate without touching host
			_, err := defaultOpenPFFactory(&cliConfig{inputBackend: "remote-desktop", required: tt.required, optional: tt.optional, rememberInputPermission: tt.remember})(ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("options failed before canceled open: %v", err)
			}
		})
	}
}

func TestRemoteDesktopCLISelectionOnlyOpensRequestedInput(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for _, name := range []string{"DISPLAY", "WAYLAND_DISPLAY", "WAYLAND_SOCKET", "XDG_CURRENT_DESKTOP", "XDG_SESSION_TYPE", "DBUS_SESSION_BUS_ADDRESS"} {
		t.Setenv(name, "")
	}
	for _, remember := range []bool{false, true} {
		cfg := &cliConfig{
			inputBackend: "remote-desktop", rememberInputPermission: remember,
			optional: []perfuncted.Capability{perfuncted.CapabilityWindows},
		}
		session, err := defaultOpenPFFactory(cfg)(t.Context())
		if err != nil {
			t.Fatalf("windows-only open with remember=%t: %v", remember, err)
		}
		status := session.Capability(perfuncted.CapabilityInput)
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
		if status.Requested {
			t.Fatalf("windows-only open requested input with remember=%t: %+v", remember, status)
		}
	}
	for _, cfg := range []*cliConfig{
		{inputBackend: "remote-desktop", required: []perfuncted.Capability{perfuncted.CapabilityInput}},
		{inputBackend: "remote-desktop", optional: []perfuncted.Capability{perfuncted.CapabilityInput}},
	} {
		session, err := defaultOpenPFFactory(cfg)(t.Context())
		if session != nil {
			_ = session.Close()
		}
		if !errors.Is(err, input.ErrRemoteDesktopUnavailable) {
			t.Fatalf("input request must use the selected backend: %v", err)
		}
	}
}

func TestRemoteDesktopCLIRejectsInvalidConfigurations(t *testing.T) {
	for _, cfg := range []cliConfig{{inputBackend: "missing"}, {inputBackend: "auto", rememberInputPermission: true}} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := defaultOpenPFFactory(&cfg)(ctx)
		if err == nil || !strings.Contains(err.Error(), "--") {
			t.Errorf("config %+v expected argument error, got %v", cfg, err)
		}
	}
}

func TestEmptyKeyboardCommandsUseOnlyKeyboard(t *testing.T) {
	for _, args := range [][]string{{"type", ""}, {"key", ""}, {"type", "--stdin", "--active"}, {"key", "--stdin", "--id", "editor"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stop := errors.New("stop at session open")
			open := func(ctx context.Context) (*perfuncted.Session, error) {
				if !contextutil.KeyboardCommandStartup(ctx) || contextutil.GuardedKeyboardStartup(ctx) {
					t.Fatal("empty input requested a pointer or a focus guard")
				}
				return nil, stop
			}
			cmd := keyboardTextCmd(open, open, nil, inputCommandSync(nil), args[0] == "key", nil)
			cmd.SetArgs(args[1:])
			cmd.SetIn(strings.NewReader(""))
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, stop) {
				t.Fatalf("expected session open, got %v", err)
			}
		})
	}
}

func TestKeyboardCommandsTargetAndPreflight(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		windows []window.Info
		want    string
		valid   bool
		opened  bool
	}{
		{[]string{"key", "{enter}", "--active"}, []window.Info{{NativeID: "editor", AppID: "editor", Active: true}}, "type:{enter}", true, true},
		{[]string{"type", "a", "--active"}, []window.Info{{NativeID: "editor", AppID: "editor", Active: true}}, "type-literal:a", true, true},
		{[]string{"type", "a", "--active"}, []window.Info{{NativeID: "editor", AppID: "editor"}}, "", false, true},
		{[]string{"key", "a", "--active", "--expect-active", "{}"}, nil, "", false, false},
		{[]string{"type", "a", "--active", "--id", "editor"}, nil, "", false, false},
		{[]string{"type", "{enter}", "--window", "Editor"}, []window.Info{{NativeID: "editor", Title: "Editor", AppID: "editor", Active: true}}, "type-literal:{enter}", true, true},
		{[]string{"key", "{ctrl+s}{enter}", "--id", "editor"}, []window.Info{{NativeID: "editor", Title: "Editor", AppID: "editor", Active: true}}, "type:{ctrl+s}", true, true},
		{[]string{"type", "abc", "--window", "Editor"}, []window.Info{{NativeID: "a", Title: "Editor", AppID: "editor"}, {NativeID: "b", Title: "Editor", AppID: "editor"}}, "", false, true},
		{[]string{"type", "abc", "--id", "a"}, []window.Info{{NativeID: "a", Title: "Editor", AppID: "editor"}, {NativeID: "a", Title: "Duplicate", AppID: "editor"}}, "", false, true},
		{[]string{"type", "abc", "--window", " "}, nil, "", false, false},
		{[]string{"type", "abc", "--window", "Editor", "--id", "a"}, nil, "", false, false},
		{[]string{"type", "abc", "--stdin"}, nil, "", false, false},
		{[]string{"key", "{ctrl+s}{bad-key}", "--window", "Editor"}, nil, "", false, false},
		{[]string{"key", "{ctrl down}", "--window", "Editor"}, nil, "", false, false},
		{[]string{"type", "{enter}"}, nil, "type-literal:{enter}", true, true},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			inp := &pftest.Inputter{}
			mgr := &pftest.Manager{Lists: [][]window.Info{tc.windows}}
			opened := 0
			open := func(ctx context.Context) (*perfuncted.Session, error) {
				if !contextutil.KeyboardCommandStartup(ctx) || contextutil.GuardedKeyboardStartup(ctx) != slices.Contains(tc.args, "--active") {
					t.Fatalf("incorrect keyboard startup for %v", tc.args)
				}
				opened++
				return pftest.New(nil, inp, mgr, nil), nil
			}
			root := keyboardTextCmd(open, open, nil, inputCommandSync(nil), tc.args[0] == "key", nil)
			root.SetArgs(tc.args[1:])
			root.SilenceErrors = true
			root.SilenceUsage = true
			err := root.ExecuteContext(context.Background())
			if (err == nil) != tc.valid || (opened == 1) != tc.opened {
				t.Fatalf("err=%v opens=%d input=%v", err, opened, inp.Calls)
			}
			if tc.valid {
				if len(inp.Calls) == 0 || inp.Calls[0] != tc.want {
					t.Fatalf("calls=%v want=%q", inp.Calls, tc.want)
				}
			} else if len(inp.Calls) != 0 || len(mgr.Activated) != 0 {
				t.Fatalf("unexpected mutation %v %v", inp.Calls, mgr.Activated)
			}
		})
	}
}

type keyboardOnlyCLIInput struct{ pftest.Inputter }

func (*keyboardOnlyCLIInput) SupportedOperations() []string { return []string{"keyboard"} }

func (b *keyboardOnlyCLIInput) TypeLiteral(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	_ = b.Inputter.TypeLiteral(ctx, text)
	return input.ErrNotSupported
}

func TestKeyboardOnlyGrantRejectsLiteralBeforeWindowActivation(t *testing.T) {
	backend := &keyboardOnlyCLIInput{}
	manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "editor", Title: "Editor", AppID: "editor", Active: true}}}}
	open := func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(nil, backend, manager, nil), nil
	}
	for _, args := range [][]string{{"type", "--window", "Editor", "hello"}, {"type", "--active", "hello"}, {"type", "hello"}} {
		cmd := newRootCmd(func(*cliConfig) sessionOpener { return open })
		cmd.SetArgs(args)
		cmd.SetErr(io.Discard)
		var capabilityErr *perfuncted.CapabilityError
		err := cmd.ExecuteContext(t.Context())
		if !errors.Is(err, perfuncted.ErrUnsupported) || !errors.As(err, &capabilityErr) || capabilityErr.Operation != "type-literal" ||
			!strings.Contains(err.Error(), "pf paste --help") ||
			len(manager.Activated) != 0 || len(backend.Calls) != 0 {
			t.Fatalf("%v: got %v, activations %v, input %v", args, err, manager.Activated, backend.Calls)
		}
	}
	for _, args := range [][]string{{"type", "--stdin"}, {"type", "--active", "--stdin"}} {
		cmd := newRootCmd(func(*cliConfig) sessionOpener { return open })
		cmd.SetArgs(args)
		cmd.SetIn(strings.NewReader(""))
		cmd.SetErr(io.Discard)
		if err := cmd.ExecuteContext(t.Context()); err != nil || len(manager.Activated) != 0 || len(backend.Calls) != 0 {
			t.Fatalf("%v: got %v, activations %v, input %v", args, err, manager.Activated, backend.Calls)
		}
	}
	cmd := newRootCmd(func(*cliConfig) sessionOpener { return open })
	cmd.SetArgs([]string{"key", "--window", "Editor", "{enter}"})
	if err := cmd.ExecuteContext(t.Context()); err != nil || !slices.Equal(manager.Activated, []string{"editor"}) ||
		!slices.Equal(backend.Calls, []string{"type:{enter}"}) {
		t.Fatalf("named key: got %v, activations %v, input %v", err, manager.Activated, backend.Calls)
	}
}

func TestLiteralTypingHintOmitsUncertainDispatch(t *testing.T) {
	missingText := &perfuncted.CapabilityError{
		Capability: perfuncted.CapabilityInput, Operation: "type-literal", Err: perfuncted.ErrUnsupported,
	}
	for _, err := range []error{
		errors.Join(contextutil.ErrInputEffectsPossible, missingText),
		&perfuncted.StepError{Operation: "type-literal", Err: missingText, MayHaveDispatched: true},
	} {
		if got := withLiteralTypingHint(err); got.Error() != err.Error() || !errors.Is(got, err) {
			t.Fatalf("changed uncertain result from %v to %v", err, got)
		}
	}
}

func TestKeyboardTextReaderRejectsInvalidBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		in    string
		stdin bool
	}{
		{nil, "", false},
		{[]string{"literal"}, "other", true},
		{[]string{string([]byte{0xff})}, "", false},
		{nil, strings.Repeat("x", maxKeyboardTextBytes+1), true},
	} {
		if _, err := readKeyboardText(t.Context(), strings.NewReader(tc.in), tc.args, tc.stdin); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
	for _, text := range []string{"", "{ctrl+s}\n"} {
		if got, err := readKeyboardText(t.Context(), strings.NewReader(text), nil, true); err != nil || got != text {
			t.Fatalf("got=%q err=%v", got, err)
		}
	}
}

type chooserObservingInput struct {
	*pftest.Inputter
	after func(string)
}

type chooserLocationActivation struct {
	cliAutomationFake
	node      accessibility.Node
	activated accessibility.NodeID
}

func (f *chooserLocationActivation) Snapshot(_ context.Context, id accessibility.NodeID, _ accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	if id != f.node.ID {
		return accessibility.Snapshot{}, accessibility.ErrNotFound
	}
	return accessibility.Snapshot{Root: f.node}, nil
}

func (f *chooserLocationActivation) InvokeActionByName(_ context.Context, id accessibility.NodeID, action string) (accessibility.Action, error) {
	if action != "activate" {
		return accessibility.Action{}, accessibility.ErrNotFound
	}
	f.activated = id
	return accessibility.Action{Name: action}, nil
}

func TestGTKFileChooserActivatesOnlyTheVerifiedLocation(t *testing.T) {
	path := "/owned/正しい 🛸.txt"
	id := accessibility.NodeID{BusName: ":1.25", ObjectPath: "/original_entry", Generation: 1, Incarnation: 1}
	for _, tc := range []struct {
		name    string
		text    string
		focused bool
	}{
		{"verified location", path, true},
		{"focus moved to a decoy while chooser remains active", path, false},
		{"location changed after fill", path + ".old", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &chooserLocationActivation{node: accessibility.Node{ID: id, Text: tc.text}}
			if tc.focused {
				backend.node.States = []string{"focused"}
			}
			info := window.Info{NativeID: "chooser", Active: true, PID: 10}
			input := &pftest.Inputter{}
			manager := &pftest.Manager{Lists: [][]window.Info{{info}}}
			session := perfuncted.NewSessionForTesting(nil, input, manager, nil, nil, backend)
			defer session.Close()
			target, err := findWindowByStableID(t.Context(), session.Windows(), "chooser")
			if err != nil {
				t.Fatal(err)
			}
			err = activateGTKChooserLocation(t.Context(), session.Accessibility().WithContext(t.Context()), target, id, path)
			valid := tc.focused && tc.text == path
			if valid != (err == nil) || valid != (backend.activated == id) || len(input.Calls) != 0 {
				t.Fatalf("activation = %v, keyboard = %v, error = %v", backend.activated, input.Calls, err)
			}
		})
	}
}

func (i *chooserObservingInput) Type(ctx context.Context, s string) error {
	err := i.Inputter.Type(ctx, s)
	if err == nil && i.after != nil {
		i.after(s)
	}
	return err
}

func chooserInputClosingAfter(inputter *pftest.Inputter, manager *pftest.Manager, enters int) *chooserObservingInput {
	return &chooserObservingInput{Inputter: inputter, after: func(sequence string) {
		if sequence == "{enter}" {
			enters--
			if enters == 0 {
				manager.Lists = [][]window.Info{{}}
			}
		}
	}}
}

func TestGuardedFileChooserDoesNotDispatchToAnotherWindow(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fixture.txt")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	info := window.Info{NativeID: "chooser", Title: "File Upload", AppID: "chooser", PID: 55, Active: true}
	inactive := info
	inactive.Active = false
	replaced := info
	replaced.PID++
	cases := []struct {
		name            string
		changeAfter     string
		windows         []window.Info
		changeClipboard bool
		wantCalls       int
		wantError       bool
		wantClipboard   string
		focusedField    bool
	}{
		{"focus stolen before paste", "{ctrl+l}", []window.Info{inactive}, false, 1, true, "prior", false},
		{"identity changed before paste", "{ctrl+l}", []window.Info{replaced}, false, 1, true, "prior", false},
		{"first enter closes dialog", "{enter}", nil, false, 3, false, "prior", false},
		{"focus stolen after first enter", "{enter}", []window.Info{inactive}, false, 3, true, "prior", false},
		{"clipboard changed before paste", "{ctrl+l}", nil, true, 1, true, "new owner", false},
		{"focused filename field", "{enter}", nil, false, 3, false, "prior", true},
		{"focus stolen after selecting field text", "{ctrl+a}", []window.Info{inactive}, false, 1, true, "prior", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clipboard := &pftest.Clipboard{Text: "prior"}
			in := &chooserObservingInput{Inputter: &pftest.Inputter{}}
			mgr := &pftest.Manager{Lists: [][]window.Info{{info}}}
			in.after = func(s string) {
				if s != tc.changeAfter {
					return
				}
				if tc.changeClipboard {
					clipboard.Text = "new owner"
				} else {
					mgr.Lists = [][]window.Info{tc.windows}
				}
			}
			opener := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, in, mgr, clipboard), nil }
			cmd := newRootCmd(func(cfg *cliConfig) sessionOpener {
				if slices.Contains(cfg.required, perfuncted.CapabilityAccessibility) || slices.Contains(cfg.optional, perfuncted.CapabilityAccessibility) {
					t.Fatal("ordinary file chooser opened accessibility at startup")
				}
				return opener
			})
			args := []string{"input", "select-file", "--id", "chooser", file}
			first := "type:{ctrl+l}"
			if tc.focusedField {
				args = append(args, "--focused-field")
				first = "type:{ctrl+a}"
			}
			cmd.SetArgs(args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			err := cmd.ExecuteContext(context.Background())
			if (err != nil) != tc.wantError || len(in.Calls) != tc.wantCalls || clipboard.Text != tc.wantClipboard || len(mgr.Activated) != 1 {
				t.Fatalf("error=%v calls=%v clipboard=%q activations=%v", err, in.Calls, clipboard.Text, mgr.Activated)
			}
			if in.Calls[0] != first {
				t.Fatalf("first picker action = %q, want %q", in.Calls[0], first)
			}
		})
	}
}

type refocusingChooserManager struct {
	*pftest.Manager
	picker window.Info
}

func (m *refocusingChooserManager) ActivateByID(ctx context.Context, id string) error {
	if err := m.Manager.ActivateByID(ctx, id); err != nil {
		return err
	}
	for index := range m.Lists {
		m.Lists[index] = []window.Info{m.picker}
	}
	return nil
}

func TestActiveFileChooserDoesNotTakeFocusBack(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fixture.txt")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	picker := window.Info{NativeID: "picker", PID: 42, Title: "Open", Active: true}
	inactive := picker
	inactive.Active = false
	other := window.Info{NativeID: "other", PID: 43, Title: "Editor", Active: true}
	windows := &pftest.Manager{Lists: [][]window.Info{{picker}, {inactive, other}}}
	manager := &refocusingChooserManager{Manager: windows, picker: picker}
	inputter := &chooserObservingInput{Inputter: &pftest.Inputter{}, after: func(sequence string) {
		if sequence == "{enter}" {
			for index := range windows.Lists {
				windows.Lists[index] = nil
			}
		}
	}}
	clip := &recordingPickerClipboard{Clipboard: &pftest.Clipboard{Text: "before"}}
	open := func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(nil, inputter, manager, clip), nil
	}
	cmd := selectFileCmd(open, nil, nil, nil)
	cmd.SetArgs([]string{"--active", file})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.ExecuteContext(t.Context())
	if !errors.Is(err, perfuncted.ErrWindowFocusUnverified) || len(windows.Activated) != 0 || len(inputter.Calls) != 0 || clip.writes != 0 {
		t.Fatalf("err=%v activated=%v input=%v clipboard writes=%d", err, windows.Activated, inputter.Calls, clip.writes)
	}
}

type chooserClipboardChangeOnRead struct {
	*pftest.Manager
	clipboard *pftest.Clipboard
	reads     int
}

func (m *chooserClipboardChangeOnRead) InfoByID(ctx context.Context, id string) (window.Info, error) {
	m.reads++
	if m.reads == 3 {
		m.clipboard.Text = "new clipboard before staging"
	}
	return m.Manager.InfoByID(ctx, id)
}

func TestFileChooserCapturesClipboardAfterFinalFocusObservation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fixture.txt")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	info := window.Info{NativeID: "chooser", Title: "File Upload", AppID: "chooser", PID: 55, Active: true}
	cb := &pftest.Clipboard{Text: "old clipboard"}
	mgr := &chooserClipboardChangeOnRead{Manager: &pftest.Manager{Lists: [][]window.Info{{info}}}, clipboard: cb}
	in := chooserInputClosingAfter(&pftest.Inputter{}, mgr.Manager, 1)
	opener := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, in, mgr, cb), nil }
	cmd := inputCmd(opener, nil, nil, nil, opener)
	cmd.SetArgs([]string{"input", "select-file", "--id", "chooser", file})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cb.Text != "new clipboard before staging" {
		t.Fatalf("restored stale clipboard: %q", cb.Text)
	}
}

func TestFocusedFileChooserRejectsAmbiguousPathBeforeOpening(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a\\b.txt", "ab.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	out, stderr, exit := captureRunIO(t, []string{"input", "select-file", "--active", "--focused-field", filepath.Join(dir, "a\\b.txt")}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			t.Fatal("opened session for a path the chooser could interpret as another existing file")
			return nil, nil
		}
	})
	if exit == 0 || out != "" || !strings.Contains(stderr, "backslashes") {
		t.Fatalf("unsafe filename result: code=%d out=%q stderr=%q", exit, out, stderr)
	}
}

type scopedChooserClipboard struct {
	*pftest.Clipboard
	beforeStage func() error
	onRelease   func()
	afterStage  func() error
}

func (*scopedChooserClipboard) SupportsClipboardOwnerRelease() bool { return true }

func (c *scopedChooserClipboard) Set(ctx context.Context, text string) error {
	if c.beforeStage != nil && contextutil.ClipboardRequiresUnsetSelection(ctx) {
		if err := c.beforeStage(); err != nil {
			return err
		}
	}
	if err := c.Clipboard.Set(ctx, text); err != nil {
		return err
	}
	if register := contextutil.ClipboardOwnerRelease(ctx); register != nil {
		register(c.onRelease)
		if c.afterStage != nil {
			return c.afterStage()
		}
	}
	return nil
}

func TestFileChooserReleasesOnlyItsTemporaryOwnerWhenClipboardWasUnset(t *testing.T) {
	const path = "/fixture.txt"
	for _, tc := range []struct {
		name         string
		nextOwner    string
		competing    bool
		cancel       bool
		wantRetained bool
	}{
		{name: "release restores an unset selection"},
		{name: "new owner is retained", nextOwner: "new selection"},
		{name: "new owner before staging aborts without input", nextOwner: "new selection", competing: true},
		{name: "cancellation still releases the owner", cancel: true},
		{name: "clipboard manager retains the staged value", wantRetained: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cb := &scopedChooserClipboard{Clipboard: &pftest.Clipboard{GetErr: clipboard.ErrSelectionUnset}}
			changed := errors.New("clipboard is no longer unset")
			if tc.competing {
				cb.beforeStage = func() error {
					cb.Text, cb.GetErr = tc.nextOwner, nil
					return changed
				}
			}
			cb.afterStage = func() error {
				cb.GetErr = nil
				if tc.cancel {
					cancel()
				}
				return ctx.Err()
			}
			releases := 0
			cb.onRelease = func() {
				releases++
				if !tc.wantRetained && cb.Text == path {
					cb.Text = ""
					cb.GetErr = clipboard.ErrSelectionUnset
				}
			}
			info := window.Info{NativeID: "chooser", Title: "File Upload", AppID: "chooser", PID: 55, Active: true}
			manager := &pftest.Manager{Lists: [][]window.Info{{info}}}
			in := chooserInputClosingAfter(&pftest.Inputter{}, manager, 1)
			closeOnEnter := in.after
			in.after = func(sequence string) {
				if sequence == "{ctrl+v}" && tc.nextOwner != "" {
					cb.Text = tc.nextOwner
				}
				closeOnEnter(sequence)
			}
			session := pftest.New(nil, in, manager, cb)
			defer session.Close()
			target, err := resolveUniqueWindowID(ctx, session.Windows(), "chooser")
			if err != nil {
				t.Fatal(err)
			}
			err = selectFileGuarded(ctx, session, target, path, true, true)
			if tc.competing {
				if !errors.Is(err, changed) || releases != 0 || len(in.Calls) != 0 || cb.Text != tc.nextOwner {
					t.Fatalf("competing owner changed or dialog received input: err=%v releases=%d calls=%v clipboard=%q", err, releases, in.Calls, cb.Text)
				}
				return
			}
			if releases != 1 {
				t.Fatalf("temporary owner released %d times; err=%v", releases, err)
			}
			switch {
			case tc.cancel:
				if !errors.Is(err, context.Canceled) || len(in.Calls) != 0 || !errors.Is(cb.GetErr, clipboard.ErrSelectionUnset) {
					t.Fatalf("canceled chooser mutated the dialog or left a selection: err=%v calls=%v selection=%v", err, in.Calls, cb.GetErr)
				}
			case tc.wantRetained:
				if err == nil || !strings.Contains(err.Error(), "still holds the staged path") {
					t.Fatalf("retained clipboard was not reported: %v", err)
				}
			default:
				if err != nil || cb.Text != tc.nextOwner {
					t.Fatalf("select file err=%v, clipboard=%q, want %q", err, cb.Text, tc.nextOwner)
				}
			}
		})
	}
}

func TestFileChooserRefusesToOverwriteUnsetClipboardWithoutReleasableOwner(t *testing.T) {
	cb := &pftest.Clipboard{GetErr: clipboard.ErrSelectionUnset}
	in := &pftest.Inputter{}
	info := window.Info{NativeID: "chooser", Title: "File Upload", AppID: "chooser", PID: 55, Active: true}
	session := pftest.New(nil, in, &pftest.Manager{Lists: [][]window.Info{{info}}}, cb)
	defer session.Close()
	target, err := resolveUniqueWindowID(t.Context(), session.Windows(), "chooser")
	if err != nil {
		t.Fatal(err)
	}
	err = selectFileGuarded(t.Context(), session, target, "/fixture.txt", true, true)
	if !errors.Is(err, perfuncted.ErrUnsupported) || cb.Text != "" || len(in.Calls) != 0 {
		t.Fatalf("unreleasable clipboard was changed or picker used: err=%v selection=%q calls=%v", err, cb.Text, in.Calls)
	}
}

func TestFileChooserRestoresClipboardWhenReadinessIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cb := &scopedChooserClipboard{Clipboard: &pftest.Clipboard{Text: "prior clipboard"}}
	cb.afterStage = func() error {
		cancel()
		return ctx.Err()
	}
	var releasedText string
	cb.onRelease = func() { releasedText = cb.Text }
	info := window.Info{NativeID: "chooser", Title: "File Upload", AppID: "chooser", PID: 55, Active: true}
	in := &pftest.Inputter{}
	session := pftest.New(nil, in, &pftest.Manager{Lists: [][]window.Info{{info}}}, cb)
	defer session.Close()
	target, err := resolveUniqueWindowID(ctx, session.Windows(), "chooser")
	if err != nil {
		t.Fatal(err)
	}
	if err := selectFileGuarded(ctx, session, target, "/fixture.txt", true, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("guarded file selection after readiness cancellation: %v", err)
	}
	if releasedText != "prior clipboard" || len(in.Calls) != 0 {
		t.Fatalf("release saw %q, calls=%v", releasedText, in.Calls)
	}
}

func TestFileChooserRestoresClipboardBeforeReleasingOwnerOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cb := &scopedChooserClipboard{Clipboard: &pftest.Clipboard{Text: "prior clipboard"}}
	var releasedText string
	cb.onRelease = func() { releasedText = cb.Text }
	info := window.Info{NativeID: "chooser", Title: "File Upload", AppID: "chooser", PID: 55, Active: true}
	manager := &pftest.Manager{Lists: [][]window.Info{{info}}}
	in := &chooserObservingInput{Inputter: &pftest.Inputter{}, after: func(sequence string) {
		if sequence == "{ctrl+v}" {
			cancel()
		}
	}}
	session := pftest.New(nil, in, manager, cb)
	defer session.Close()
	target, err := resolveUniqueWindowID(ctx, session.Windows(), "chooser")
	if err != nil {
		t.Fatal(err)
	}
	if err := selectFileGuarded(ctx, session, target, "/fixture.txt", true, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("guarded file selection after cancellation: %v", err)
	}
	if releasedText != "prior clipboard" || !slices.Equal(in.Calls, []string{"type:{ctrl+a}", "type:{ctrl+v}"}) {
		t.Fatalf("release saw %q, calls=%v", releasedText, in.Calls)
	}
}

func TestInputHotkeyStreamDropsQueuedEventsAfterCancellation(t *testing.T) {
	for range 64 {
		ctx, cancel := context.WithCancel(context.Background())
		events := make(chan input.ObservationEvent, 1)
		events <- input.ObservationEvent{Kind: "hotkey", ID: "F8", Transition: "press"}
		close(events)
		cancel()
		var out bytes.Buffer
		if err := streamInputObservation(ctx, &cliObservationSub{events: events}, &out); err != nil || out.Len() != 0 {
			t.Fatalf("canceled listener output = %q, err = %v", out.String(), err)
		}
	}
}

func TestClipboardSafeExpectedActiveIdentity(t *testing.T) {
	const identity = `{"NativeID":"editor","PID":42,"AppID":"editor","Class":"Editor","Active":true}`
	for _, tc := range []struct {
		name    string
		info    window.Info
		success bool
	}{
		{"same", window.Info{NativeID: "editor", PID: 42, AppID: "editor", Class: "Editor", Active: true}, true},
		{"recycled", window.Info{NativeID: "editor", PID: 43, AppID: "editor", Class: "Editor", Active: true}, false},
		{"inactive", window.Info{NativeID: "editor", PID: 42, AppID: "editor", Class: "Editor"}, false},
		{"other", window.Info{NativeID: "other", PID: 42, AppID: "editor", Class: "Editor", Active: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inp := &pftest.Inputter{}
			mgr := &pftest.Manager{Lists: [][]window.Info{{tc.info}}}
			open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, inp, mgr, nil), nil }
			root := keyboardTextCmd(open, open, nil, inputCommandSync(nil), false, nil)
			root.SetArgs([]string{"--expect-active", identity, "literal {ctrl+s}"})
			root.SilenceErrors = true
			root.SilenceUsage = true
			err := root.ExecuteContext(context.Background())
			if (err == nil) != tc.success || len(mgr.Activated) != 0 {
				t.Fatalf("err=%v activation=%v", err, mgr.Activated)
			}
			if tc.success {
				var got strings.Builder
				for _, call := range inp.Calls {
					unit, literal := strings.CutPrefix(call, "type-literal:")
					if !literal {
						t.Fatalf("nonliteral input: %q", call)
					}
					got.WriteString(unit)
				}
				if got.String() != "literal {ctrl+s}" {
					t.Fatalf("calls=%v", inp.Calls)
				}
			} else if len(inp.Calls) != 0 {
				t.Fatalf("unexpected input=%v", inp.Calls)
			}
		})
	}
}

func TestExpectedActiveReportsDeliveryBeforeFailedSync(t *testing.T) {
	const identity = `{"NativeID":"editor","PID":42,"AppID":"editor","Active":true}`
	inp := &pftest.Inputter{}
	mgr := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "editor", PID: 42, AppID: "editor", Active: true}}}}
	open := func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, inp, mgr, nil), nil }
	syncErr := errors.New("keyboard synchronization failed")
	cmd := keyboardTextCmd(open, open, nil, func(context.Context, *perfuncted.Session) error { return syncErr }, true, nil)
	cmd.SetArgs([]string{"--expect-active", identity, "{enter}"})
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	err := cmd.ExecuteContext(t.Context())
	if !errors.Is(err, syncErr) || !strings.Contains(err.Error(), "input was dispatched") || len(inp.Calls) != 1 {
		t.Fatalf("sync error %v after input %v", err, inp.Calls)
	}
}

func TestExpectedPasteReportsDeliveryBeforeFailedSync(t *testing.T) {
	in := &inputSyncOnlyFailure{Inputter: &pftest.Inputter{}, syncFailure: errors.New("barrier failed")}
	mgr := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "editor", PID: 42, Active: true}}}}
	args := []string{"--sync", "paste", "--expect-active", `{"NativeID":"editor","PID":42,"Active":true}`, "payload"}
	_, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(nil, in, mgr, &pftest.Clipboard{}), nil
		}
	})
	if code == 0 || !strings.Contains(stderr, "input was dispatched") || !strings.Contains(stderr, "barrier failed") ||
		in.calls != 1 || !slices.Equal(in.Calls, []string{"type:{ctrl+v}"}) {
		t.Fatalf("status %d, stderr %q, syncs %d, input %v", code, stderr, in.calls, in.Calls)
	}
}

func TestPasteExpectedActiveIdentity(t *testing.T) {
	const identity = `{"NativeID":"editor","PID":42,"Active":true}`
	for _, tc := range []struct {
		name, expected, clipboard, chord string
	}{
		{"retained", identity, "payload", "type:{ctrl+v}"},
		{"invalid", "", "initial", ""},
		{"stale", identity, "initial", ""},
		{"changed during publication", identity, "payload", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &pftest.Inputter{}
			active := window.Info{NativeID: "editor", PID: 42, Active: true}
			if tc.name == "stale" {
				active.PID++
			}
			mgr := &pftest.Manager{Lists: [][]window.Info{{active}}}
			cb := &scriptPasteClipboard{afterSet: func() {
				if tc.name == "changed during publication" {
					mgr.Lists[0][0].PID++
				}
			}}
			cb.Text = "initial"
			_, stderr, code := captureRunIO(t, []string{"paste", "--expect-active", tc.expected, "payload"}, func(cfg *cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					if tc.expected == "" || !slices.Contains(cfg.required, perfuncted.CapabilityWindows) {
						t.Fatal("unexpected session")
					}
					return pftest.New(nil, in, mgr, cb), nil
				}
			})
			if (code == 0) != (tc.chord != "") || cb.Text != tc.clipboard || strings.Join(in.Calls, ",") != tc.chord || len(mgr.Activated) != 0 {
				t.Fatalf("code=%d error=%q clipboard=%q calls=%v activation=%v", code, stderr, cb.Text, in.Calls, mgr.Activated)
			}
		})
	}
}

func TestKeyExpectedActiveIdentity(t *testing.T) {
	const identity = `{"NativeID":"editor","PID":42,"Active":true}`
	for _, test := range []struct {
		name         string
		info         window.Info
		wantDispatch bool
	}{
		{"expected", window.Info{NativeID: "editor", PID: 42, Active: true}, true},
		{"focus changed", window.Info{NativeID: "other", PID: 43, Active: true}, false},
		{"identity replaced", window.Info{NativeID: "editor", PID: 43, Active: true}, false},
		{"session identity omitted", window.Info{NativeID: "editor", PID: 42, Active: true, SessionID: "session-A"}, false},
		{"backend identity omitted", window.Info{NativeID: "editor", PID: 42, Active: true, Backend: "sway"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			inp := &pftest.Inputter{}
			mgr := &pftest.Manager{Lists: [][]window.Info{{test.info}}}
			open := func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(nil, inp, mgr, nil), nil
			}
			cmd := keyboardTextCmd(open, open, nil, inputCommandSync(nil), true, nil)
			cmd.SetArgs([]string{"--expect-active", identity, "{enter}"})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err := cmd.ExecuteContext(context.Background())
			if (err == nil) != test.wantDispatch || len(mgr.Activated) != 0 {
				t.Fatalf("err=%v activation=%v", err, mgr.Activated)
			}
			if test.wantDispatch {
				if len(inp.Calls) != 1 || inp.Calls[0] != "type:{enter}" {
					t.Fatalf("calls=%v", inp.Calls)
				}
			} else if len(inp.Calls) != 0 {
				t.Fatalf("unexpected input=%v", inp.Calls)
			}
		})
	}
}

func TestKeyboardDelayFlag(t *testing.T) {
	for _, tc := range []struct {
		args            []string
		delay           time.Duration
		explicit, valid bool
	}{
		{[]string{"type", "hello"}, 0, false, true},
		{[]string{"type", "--delay", "0", "hello"}, 0, true, true},
		{[]string{"key", "--delay", "20ms", "{enter}"}, 20 * time.Millisecond, true, true},
		{[]string{"type", "--delay", "30ms", "--window", "Editor", "hello"}, 30 * time.Millisecond, true, true},
		{[]string{"type", "--delay", "-1ms", "hello"}, 0, false, false},
		{[]string{"key", "--delay", "1001ms", "{enter}"}, 0, false, false},
		{[]string{"type", "--delay", "slow", "hello"}, 0, false, false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			opened := 0
			inp := &pftest.Inputter{}
			mgr := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "editor", Title: "Editor", AppID: "editor", Active: true}}}}
			open := func(ctx context.Context) (*perfuncted.Session, error) {
				opened++
				got, explicit := contextutil.InputKeyDelay(ctx)
				if got != tc.delay || explicit != tc.explicit {
					t.Fatalf("delay=%v explicit=%t; want %v %t", got, explicit, tc.delay, tc.explicit)
				}
				return pftest.New(nil, inp, mgr, nil), nil
			}
			root := keyboardTextCmd(open, open, nil, inputCommandSync(nil), tc.args[0] == "key", nil)
			root.SetArgs(tc.args[1:])
			root.SilenceErrors, root.SilenceUsage = true, true
			err := root.ExecuteContext(context.Background())
			if (err == nil) != tc.valid || (opened == 1) != tc.valid {
				t.Fatalf("err=%v opens=%d calls=%v", err, opened, inp.Calls)
			}
		})
	}
}

// TestKeyboardDelayControlledX11 exercises actual key dispatch beyond the
// ordinary operation budget and release of a key when the caller cancels.
func TestKeyboardDelayControlledX11(t *testing.T) {
	if os.Getenv("PF_X11_OBSERVATION_INTEGRATION") != "1" {
		t.Skip("requires isolated Xvfb")
	}
	display, stop, err := x11test.StartXvfbNoReset()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	t.Setenv("DISPLAY", display)
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	t.Setenv("XDG_SESSION_TYPE", "x11")
	t.Setenv("PF_FORCE_INPUT", "")
	observer, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	screen := xproto.Setup(observer).DefaultScreen(observer)
	id, err := xproto.NewWindowId(observer)
	if err != nil {
		t.Fatal(err)
	}
	mask := uint32(xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease)
	if err := xproto.CreateWindowChecked(observer, screen.RootDepth, id, screen.Root, 0, 0, 200, 200, 0, xproto.WindowClassInputOutput, screen.RootVisual, xproto.CwEventMask, []uint32{mask}).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.MapWindowChecked(observer, id).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.SetInputFocusChecked(observer, xproto.InputFocusNone, id, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context, args ...string) error {
		root := newRootCmd(defaultOpenPFFactory)
		root.SetArgs(args)
		root.SilenceErrors, root.SilenceUsage = true, true
		return root.ExecuteContext(ctx)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const count = 55
	start := time.Now()
	if err := run(ctx, "type", "--delay", "100ms", strings.Repeat("a", count)); err != nil {
		t.Fatalf("paced command: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 5*time.Second {
		t.Fatalf("paced command returned too early: %v", elapsed)
	}
	observer.Sync()
	presses, releases := drainPacedKeyEvents(t, observer)
	if presses != count || releases != count {
		t.Fatalf("paced command events: %d presses, %d releases; want %d each", presses, releases, count)
	}
	// Environment defaults must use the same budget as explicit pacing.
	t.Setenv("PF_X11_INPUT_DELAY", "100ms")
	start = time.Now()
	if err := run(ctx, "type", strings.Repeat("a", count)); err != nil {
		t.Fatalf("environment-paced command: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 5*time.Second {
		t.Fatalf("environment-paced command returned too early: %v", elapsed)
	}
	observer.Sync()
	presses, releases = drainPacedKeyEvents(t, observer)
	if presses != count || releases != count {
		t.Fatalf("environment-paced command events: %d presses, %d releases; want %d each", presses, releases, count)
	}
	// A short caller deadline proves explicit zero overrides the environment.
	zeroCtx, stopZero := context.WithTimeout(ctx, 3*time.Second)
	err = run(zeroCtx, "type", "--delay", "0", strings.Repeat("a", count))
	stopZero()
	if err != nil {
		t.Fatalf("explicit-zero command: %v", err)
	}
	observer.Sync()
	presses, releases = drainPacedKeyEvents(t, observer)
	if presses != count || releases != count {
		t.Fatalf("explicit-zero command events: %d presses, %d releases; want %d each", presses, releases, count)
	}
	// Wait until the first key really reached the isolated window before
	// canceling; do not confuse cancellation during startup with key cleanup.
	stopCtx, stopCommand := context.WithCancel(ctx)
	defer stopCommand()
	done := make(chan error, 1)
	go func() { done <- run(stopCtx, "type", "--delay", "1s", "ab") }()
	deadline := time.After(5 * time.Second)
	for {
		event, eventErr := observer.PollForEvent()
		if eventErr != nil {
			t.Fatal(eventErr)
		}
		if _, ok := event.(xproto.KeyPressEvent); ok {
			break
		}
		select {
		case <-deadline:
			t.Fatal("no paced key press before cancellation")
		case commandErr := <-done:
			t.Fatalf("command ended before cancellation: %v", commandErr)
		case <-time.After(5 * time.Millisecond):
		}
	}
	stopCommand()
	select {
	case commandErr := <-done:
		if !errors.Is(commandErr, context.Canceled) {
			t.Fatalf("cancellation lost: %v", commandErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("paced command did not terminate after cancellation")
	}
	observer.Sync()
	presses, releases = drainPacedKeyEvents(t, observer)
	if presses != 0 || releases != 1 {
		t.Fatalf("cancellation events: %d extra presses, %d releases", presses, releases)
	}
}

func drainPacedKeyEvents(t *testing.T, observer *xgb.Conn) (presses, releases int) {
	t.Helper()
	for {
		event, err := observer.PollForEvent()
		if err != nil {
			t.Fatal(err)
		}
		if event == nil {
			return
		}
		switch event.(type) {
		case xproto.KeyPressEvent:
			presses++
		case xproto.KeyReleaseEvent:
			releases++
		}
	}
}

func TestExactPointerActionUsesDecimalCoordinates(t *testing.T) {
	t.Setenv("DISPLAY", ":99")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	t.Setenv("XDG_SESSION_TYPE", "x11")
	for _, args := range [][]string{
		{"move", "--x", "010", "--y", "008"},
		{"move", "--y", "008", "--x", "010"},
	} {
		x, y, exact := exactPointerAction(args)
		if !exact || x != 10 || y != 8 {
			t.Fatalf("%v: got %d,%d exact=%v", args, x, y, exact)
		}
	}
	if _, _, exact := exactPointerAction([]string{"move", "--x", "0x10", "--y", "8"}); exact {
		t.Fatal("hex coordinates must use normal argument rejection, not direct dispatch")
	}
}

func TestExactX11ScrollUsesDecimalClicks(t *testing.T) {
	t.Setenv("DISPLAY", ":99")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	if clicks, exact := exactX11Scroll([]string{"scroll", "up", "--clicks", "010"}); !exact || clicks != 10 {
		t.Fatalf("got %d clicks, exact=%v", clicks, exact)
	}
	if _, exact := exactX11Scroll([]string{"scroll", "up", "--clicks", "0xa"}); exact {
		t.Fatal("hex counts must not enter direct dispatch")
	}
}

func TestX11OutputGestureUsesDecimalCoordinatesAndTaps(t *testing.T) {
	flags := x11OutputGestureCmd(nil).Flags()
	for _, name := range []string{"x", "y", "to-x", "to-y", "taps"} {
		if err := flags.Set(name, "010"); err != nil {
			t.Fatal(err)
		}
		if got, err := flags.GetInt(name); err != nil || got != 10 {
			t.Errorf("--%s 010 parsed as %d, %v", name, got, err)
		}
	}
}

func TestExactX11DragCoordinates(t *testing.T) {
	t.Setenv("DISPLAY", ":99")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	args := []string{"drag", "--y2", "008", "--x1", "-10", "--y1", "010", "--x2", "+42"}
	d, ok := exactX11Drag(args)
	if !ok || d.x1 != -10 || d.y1 != 10 || d.x2 != 42 || d.y2 != 8 {
		t.Fatalf("coordinates %+v, exact %v", d, ok)
	}
	for _, invalid := range [][]string{
		args[:7], append(append([]string{}, args...), "--duration", "1s"),
		{"drag", "--x1", "0", "--x1", "1", "--x2", "2", "--y2", "3"},
		{"drag", "--x1", "0x10", "--y1", "1", "--x2", "2", "--y2", "3"},
		{"drag", "--x1", "0", "--y1", "1", "--x2", "2", "--duration", "3"},
	} {
		if _, ok := exactX11Drag(invalid); ok {
			t.Fatalf("unexpected direct dispatch %v", invalid)
		}
	}
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	if _, ok := exactX11Drag(args); ok {
		t.Fatal("mixed session used X11 dispatch")
	}
}

func TestHostGestureRequiresPlainX11Command(t *testing.T) {
	t.Setenv("DISPLAY", ":99")
	for _, key := range []string{"WAYLAND_DISPLAY", "WAYLAND_SOCKET", "PF_TRACE_ACTIONS", "PF_TRACE_DELAY", "PF_FORCE_INPUT"} {
		t.Setenv(key, "")
	}
	// A canceled caller exercises command admission without opening a display.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, args := range [][]string{
		{"drag", "--x1", "1", "--y1", "2", "--x2", "3", "--y2", "4"},
		{"scroll", "right"},
	} {
		if handled, err := runHostGesture(ctx, io.Discard, args); !handled || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled %q returned %v, %v", args, handled, err)
		}
		for key, value := range map[string]string{
			"PF_TRACE_ACTIONS": "1", "PF_TRACE_DELAY": "1ms", "PF_FORCE_INPUT": "uinput",
			"WAYLAND_DISPLAY": "wayland-1", "WAYLAND_SOCKET": "3",
		} {
			t.Setenv(key, value)
			if handled, err := runHostGesture(ctx, io.Discard, args); handled || err != nil {
				t.Fatalf("%s must leave %q to the session, got %v, %v", key, args, handled, err)
			}
			t.Setenv(key, "")
		}
	}
}

func TestKeyboardTextStdinBoundaries(t *testing.T) {
	// Split a code point across the first two blocks and finish exactly at the limit.
	exact := strings.Repeat("a", 512) + "界" + strings.Repeat("b", maxKeyboardTextBytes-516) + "\n"
	if got, err := readKeyboardText(t.Context(), strings.NewReader(exact), nil, true); err != nil || got != exact {
		t.Fatalf("exact input: got %d bytes, err=%v", len(got), err)
	}
	broken := io.MultiReader(strings.NewReader(exact[:513]), failedInputReader{})
	if _, err := readKeyboardText(t.Context(), broken, nil, true); err == nil || !strings.Contains(err.Error(), "synthetic stdin read failure") {
		t.Fatalf("error after a partial read: %v", err)
	}

	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, []byte(exact), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.Seek(512, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if got, readErr := readKeyboardText(t.Context(), f, nil, true); readErr != nil || got != exact[512:] {
		t.Fatalf("positioned file: got %d bytes, err=%v", len(got), readErr)
	}
}

func TestScriptSelectFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "résumé 1.txt")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, selection, flags, selected string }{
		{"selected", "title=Chooser", "", "chooser"},
		{"override", "title=Editor", "--active", "editor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := &pftest.Manager{Lists: [][]window.Info{{
				{NativeID: "editor", Title: "Editor", PID: 99},
				{NativeID: "chooser", Title: "Chooser", PID: 55, Active: true},
			}}}
			in := chooserInputClosingAfter(&pftest.Inputter{}, mgr, 1)
			clip := &pftest.Clipboard{Text: "before"}
			pf := pftest.New(nil, in, mgr, clip)
			defer pf.Close()
			var out bytes.Buffer
			s := scriptRunner{ctx: t.Context(), pf: pf, out: &out}
			script := fmt.Sprintf("window select %s\ninput select-file %s %q\ntype done", tc.selection, tc.flags, file)
			if err := s.run(strings.NewReader(script)); err != nil {
				t.Fatal(err)
			}
			var activations []string
			if tc.flags == "" {
				activations = []string{"chooser"}
			}
			if !slices.Equal(mgr.Activated, activations) || s.selectedWindow.ID().String() != tc.selected || clip.Text != "before" || len(in.Calls) != 4 || !strings.Contains(out.String(), "closed after selection") {
				t.Fatalf("activated=%v selected=%v clipboard=%q calls=%v out=%q", mgr.Activated, s.selectedWindow.ID(), clip.Text, in.Calls, out.String())
			}
		})
	}
}

func TestScriptSelectFileValidation(t *testing.T) {
	const valid = "window select --active\ninput select-file 'report 1.txt'"
	if got, _ := classifyScriptStartup([]byte(valid), newScriptOpeners(nil, nil)); got != keyboardScript|clipboardScript|windowReadScript {
		t.Fatalf("startup=%v", got)
	}
	for _, line := range []string{valid, "input select-file --active file"} {
		s := scriptRunner{ctx: t.Context(), checkOnly: true}
		if err := s.run(strings.NewReader(line)); err != nil {
			t.Fatal(err)
		}
	}
	for _, line := range []string{
		"input select-file file",
		"window select --active\ninput select-file --id= file",
		"window select --active\ninput select-file --active --id=3 file",
		"window select --active\ninput select-file --active=false file",
		"input select-file --active",
		"input select-file --active file extra",
		"input keydown A",
	} {
		s := scriptRunner{ctx: t.Context(), checkOnly: true}
		if err := s.run(strings.NewReader(line)); err == nil {
			t.Fatalf("accepted %s", line)
		}
	}
	s := scriptRunner{ctx: t.Context(), openPF: func(context.Context) (*perfuncted.Session, error) {
		t.Fatal("opened before path validation")
		return nil, nil
	}}
	if err := s.run(strings.NewReader(fmt.Sprintf("input select-file --active %q\ntype unexpected", filepath.Join(t.TempDir(), "missing")))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestScriptSelectFileRejectsReplacedWindow(t *testing.T) {
	file := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, flags := range []string{"", "--active"} {
		s, in, mgr, _ := newScriptFixture(t)
		mgr.Lists[0][0].PID = 42
		if err := s.run(strings.NewReader("window select title=Editor")); err != nil {
			t.Fatal(err)
		}
		s.pendingActivation = s.selectedWindow
		mgr.Lists[0][0].PID++
		err := s.run(strings.NewReader(fmt.Sprintf("input select-file %s %q\ntype unexpected", flags, file)))
		if !errors.Is(err, perfuncted.ErrWindowIdentityChanged) || len(in.Calls) != 0 || len(mgr.Activated) != 0 {
			t.Errorf("flags=%q err=%v calls=%v activated=%v", flags, err, in.Calls, mgr.Activated)
		}
	}
}

type recordingPickerClipboard struct {
	*pftest.Clipboard
	writes int
}

func (c *recordingPickerClipboard) Set(ctx context.Context, text string) error {
	c.writes++
	return c.Clipboard.Set(ctx, text)
}

func TestScriptSelectFileWithoutInput(t *testing.T) {
	file := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	mgr := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "chooser", Title: "Chooser", PID: 55, Active: true}}}}
	clip := &recordingPickerClipboard{Clipboard: &pftest.Clipboard{Text: "before"}}
	pf := pftest.New(nil, nil, mgr, clip)
	defer pf.Close()
	s := scriptRunner{ctx: t.Context(), pf: pf, out: io.Discard}
	err := s.run(strings.NewReader(fmt.Sprintf("input select-file --active %q", file)))
	if !errors.Is(err, perfuncted.ErrUnavailable) || len(mgr.Activated) != 0 || clip.writes != 0 {
		t.Fatalf("err=%v activated=%v clipboard writes=%d", err, mgr.Activated, clip.writes)
	}
}

func TestScriptChooserAfterActiveWait(t *testing.T) {
	file := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	picker := window.Info{NativeID: "picker", PID: 42, Title: "Open", Active: true}
	decoy := window.Info{NativeID: "other", PID: 43, Title: "Open", Active: true}
	recycled := picker
	recycled.PID++
	for _, tc := range []struct {
		name, wait, selector string
		next                 window.Info
		reject               bool
	}{
		{"changed", "window wait title=Open --active\n# file\n", "--active", decoy, true},
		{"recycled", "window wait title=Open active --json\n", "--active", recycled, true},
		{"unchanged", "window wait title=Open --active\n", "--active", picker, false},
		{"explicit override", "window wait title=Open --active\n", "--id other", decoy, false},
		{"no focus constraint", "window wait title=Open\n", "--active", decoy, false},
		{"intervening command", "window wait title=Open --active\nkey {ctrl+o}\n", "--active", decoy, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := &pftest.Manager{Lists: [][]window.Info{{picker}, {picker}, {tc.next}}}
			if strings.Contains(tc.wait, "key {ctrl+o}") {
				mgr.Lists = [][]window.Info{{picker}, {picker}, {picker}, {tc.next}}
			}
			in := &chooserObservingInput{Inputter: &pftest.Inputter{}, after: func(sequence string) {
				if sequence == "{enter}" {
					mgr.Lists[len(mgr.Lists)-1] = nil
				}
			}}
			clip := &recordingPickerClipboard{Clipboard: &pftest.Clipboard{Text: "before"}}
			pf := pftest.New(nil, in, mgr, clip)
			defer pf.Close()
			s := scriptRunner{ctx: t.Context(), pf: pf, out: io.Discard}
			err := s.run(strings.NewReader(fmt.Sprintf("%sinput select-file %s %q", tc.wait, tc.selector, file)))
			if tc.reject {
				if !errors.Is(err, perfuncted.ErrWindowIdentityChanged) || len(mgr.Activated) != 0 || len(in.Calls) != 0 || clip.writes != 0 {
					t.Fatalf("err=%v activated=%v input=%v writes=%d", err, mgr.Activated, in.Calls, clip.writes)
				}
			} else {
				var activations []string
				if tc.selector != "--active" {
					activations = []string{tc.next.NativeID}
				}
				if err != nil || !slices.Equal(mgr.Activated, activations) || clip.Text != "before" {
					t.Fatalf("err=%v activated=%v clipboard=%q", err, mgr.Activated, clip.Text)
				}
			}
		})
	}
}

func TestScriptInputAfterActiveWait(t *testing.T) {
	editor := window.Info{NativeID: "editor", PID: 42, Title: "Notes", Active: true}
	other := window.Info{NativeID: "other", PID: 43, Title: "Other", Active: true}
	for _, tc := range []struct {
		command string
		next    window.Info
		reject  bool
	}{
		{"key {ctrl+s}", other, true},
		{"type private", other, true},
		{"paste private", other, true},
		{"window select --active", other, true},
		{"window select title=Other", other, false},
		{"window wait title=Other --active\nkey {ctrl+s}", other, false},
		{"type private", editor, false},
		{"paste private", editor, false},
		{"window select --active", editor, false},
	} {
		t.Run(tc.command+"/"+tc.next.NativeID, func(t *testing.T) {
			mgr := &pftest.Manager{Lists: [][]window.Info{{editor}, {editor}, {tc.next}}}
			in := &pftest.Inputter{}
			clip := &recordingPickerClipboard{Clipboard: &pftest.Clipboard{Text: "before"}}
			pf := pftest.New(nil, in, mgr, clip)
			defer pf.Close()
			s := scriptRunner{ctx: t.Context(), pf: pf, out: io.Discard}
			err := s.run(strings.NewReader("window wait title=Notes --active\n" + tc.command))
			if tc.reject {
				if !errors.Is(err, perfuncted.ErrWindowIdentityChanged) || s.selectedWindow != nil || len(in.Calls) != 0 || clip.writes != 0 {
					t.Fatalf("err=%v selection=%v input=%v writes=%d", err, s.selectedWindow, in.Calls, clip.writes)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if strings.HasPrefix(tc.command, "window select") {
				if s.selectedWindow == nil || s.selectedWindow.CachedInfo().NativeID != tc.next.NativeID {
					t.Fatal("wrong selection")
				}
			} else if len(in.Calls) != 1 {
				t.Fatalf("input=%v", in.Calls)
			}
		})
	}
}
