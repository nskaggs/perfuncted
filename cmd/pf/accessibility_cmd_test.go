package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/window"
)

func TestAccessibilityOutlineTextDistinguishesProviderIncompleteSnapshot(t *testing.T) {
	var output bytes.Buffer
	err := writeAccessibilityText(&output, accessibility.Outline{
		Generation: 7, ProviderErrors: 2, Warnings: []string{"child read failed"},
	})
	if err != nil {
		t.Fatalf("writeAccessibilityText: %v", err)
	}
	if !strings.Contains(output.String(), "truncated=false provider_errors=2") {
		t.Fatalf("outline diagnostic = %q, want distinct provider-incomplete status", output.String())
	}
}

type cliAccessibilityFake struct{}

type cliAutomationFake struct{ cliAccessibilityFake }

func (cliAccessibilityFake) SupportedOperations() []string {
	return []string{"applications", "snapshot", "find", "find-application", "focused", "at-point", "events"}
}
func (cliAccessibilityFake) Applications(context.Context) ([]accessibility.Application, error) {
	return []accessibility.Application{{Node: accessibility.Node{ID: accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/app"}, Name: "Test App", Role: "application"}, PID: 123}}, nil
}
func (cliAccessibilityFake) FindApplication(context.Context, accessibility.ApplicationFilter) (accessibility.Application, error) { //nolint:unparam // the fake models a successful resolver.
	return accessibility.Application{Node: accessibility.Node{ID: accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/app", Generation: 1}, Name: "Test App", Role: "application"}, PID: 123}, nil
}
func (cliAccessibilityFake) Snapshot(_ context.Context, rootID accessibility.NodeID, _ accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	if rootID == (accessibility.NodeID{}) {
		rootID = accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/app", Generation: 1}
	}
	root := accessibility.Node{ID: rootID, Name: "Test App", Role: "application"}
	save := accessibility.Node{ID: accessibility.NodeID{BusName: rootID.BusName, ObjectPath: "/save", Generation: 1}, Name: "Save", Role: "button", Actions: []accessibility.Action{{Index: 1, Name: "press"}}}
	entry := accessibility.Node{ID: accessibility.NodeID{BusName: rootID.BusName, ObjectPath: "/entry", Generation: 1}, Name: "Name", Role: "entry", Text: "current"}
	return accessibility.Snapshot{Root: root, Nodes: []accessibility.Node{root, save, entry}, Generation: 1, Source: "fake"}, nil
}
func (cliAccessibilityFake) Find(ctx context.Context, root accessibility.NodeID, query accessibility.Query, opts accessibility.SnapshotOptions) ([]accessibility.Node, error) {
	snapshot, err := (cliAccessibilityFake{}).Snapshot(ctx, root, opts)
	if err != nil {
		return nil, err
	}
	return accessibility.FilterSnapshot(snapshot, query), nil
}
func (cliAccessibilityFake) Focused(context.Context, accessibility.SnapshotOptions) (accessibility.Node, error) {
	return accessibility.Node{Name: "focused"}, nil
}
func (cliAccessibilityFake) AtPoint(context.Context, int, int) (accessibility.Node, error) {
	return accessibility.Node{Name: "point"}, nil
}
func (cliAccessibilityFake) Events(context.Context, accessibility.EventOptions) (<-chan accessibility.Event, error) { //nolint:unparam // the fake intentionally models a successful stream.
	stream := make(chan accessibility.Event)
	close(stream)
	return stream, nil
}
func (cliAccessibilityFake) Close() error { return nil }

type cliFocusFake struct {
	cliAutomationFake
	dispatched accessibility.NodeID
	requests   int
	reads      int
	reported   bool
	readError  error
}

func (f *cliFocusFake) GrabFocus(_ context.Context, id accessibility.NodeID) error {
	f.dispatched = id
	f.requests++
	return nil
}

func (f *cliFocusFake) ReadNodeState(_ context.Context, id accessibility.NodeID) (accessibility.Node, error) {
	f.reads++
	if f.requests != 1 || id != f.dispatched {
		return accessibility.Node{}, fmt.Errorf("unexpected focus readback for %v", id)
	}
	node := accessibility.Node{ID: id, Focused: f.reported, Enabled: true, States: []string{"enabled"}}
	if f.reported {
		node.States = append(node.States, "focused")
	}
	return node, f.readError
}

func TestAccessibilityFocusJSONReportsObservedState(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reported bool
		readErr  error
	}{
		{name: "focused", reported: true},
		{name: "accepted without observed focus"},
		{name: "read failed", readErr: accessibility.ErrStaleNode},
		{name: "state unavailable", readErr: accessibility.ErrIncompleteSnapshot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &cliFocusFake{reported: tc.reported, readError: tc.readErr}
			stdout, stderr, code := captureRunIO(t, []string{"a11y", "focus", "--app", "Test", "--name-exact", "Save", "--json"}, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
				}
			})
			if backend.requests != 1 || backend.reads != 1 || backend.dispatched.ObjectPath != "/save" {
				t.Fatalf("focus dispatch=%+v requests=%d reads=%d", backend.dispatched, backend.requests, backend.reads)
			}
			if tc.readErr != nil {
				if code == 0 || stdout != "" || !strings.Contains(stderr, "focus request accepted") || !strings.Contains(stderr, tc.readErr.Error()) {
					t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
				}
				return
			}
			var node accessibility.Node
			if err := json.Unmarshal([]byte(stdout), &node); err != nil || code != 0 || stderr != "" {
				t.Fatalf("code=%d stdout=%q stderr=%q err=%v", code, stdout, stderr, err)
			}
			if node.ID != backend.dispatched || node.Name != "Save" || node.Focused != tc.reported || slices.Contains(node.States, "focused") != tc.reported || !node.Enabled {
				t.Fatalf("unexpected observed node: %+v", node)
			}
		})
	}
}

type cliEventsFake struct {
	cliAccessibilityFake
	err error
}

func (f cliEventsFake) Events(context.Context, accessibility.EventOptions) (<-chan accessibility.Event, error) {
	stream := make(chan accessibility.Event, 1)
	stream <- accessibility.Event{Kind: "object:property-change", Property: "Name", Value: "updated"}
	close(stream)
	return stream, f.err
}

func (cliAutomationFake) SupportedOperations() []string {
	return []string{"applications", "snapshot", "find", "find-application", "focused", "at-point", "events", "invoke-action", "invoke-action-by-name", "invoke-default-action", "grab-focus", "scroll", "scroll-to-point", "set-position", "set-size", "set-extents", "set-value", "set-text-contents", "insert-text", "delete-text", "copy-text", "cut-text", "paste-text", "set-caret", "set-text-selection", "add-text-selection", "remove-text-selection", "set-document-text-selections", "select-child", "deselect-child", "select-all", "clear-selection", "deselect-selected-child", "select-row", "deselect-row", "select-column", "deselect-column", "window-root", "reopen"}
}

type cliAutomationCapabilitiesFake struct {
	cliAutomationFake
	operations []string
}

func (f cliAutomationCapabilitiesFake) SupportedOperations() []string {
	return slices.Clone(f.operations)
}

func (cliAutomationFake) InvokeAction(context.Context, accessibility.NodeID, int32) error {
	return nil
}
func (cliAutomationFake) InvokeActionByName(context.Context, accessibility.NodeID, string) (accessibility.Action, error) { //nolint:unparam // the CLI fixture models a successful named action.
	return accessibility.Action{Index: 1, Name: "named"}, nil
}
func (cliAutomationFake) InvokeDefaultAction(context.Context, accessibility.NodeID) (accessibility.Action, error) { //nolint:unparam // the CLI fixture intentionally models a successful action.
	return accessibility.Action{Index: 0, Name: "default"}, nil
}

type cliVerifiedActionFake struct {
	cliAutomationFake
	actionCalls           int
	mutateState           bool
	changeBeforeDispatch  bool
	changeRootAfterAction bool
	snapshotCalls         int
}

func (f *cliVerifiedActionFake) Snapshot(_ context.Context, rootID accessibility.NodeID, _ accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	f.snapshotCalls++
	if rootID == (accessibility.NodeID{}) {
		rootID = accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/app", Generation: 1, Incarnation: 1}
	}
	rootID.Incarnation = 1
	if f.changeRootAfterAction && f.actionCalls > 0 {
		rootID.Incarnation = 2
	}
	root := accessibility.Node{ID: rootID, Name: "Test App", Role: "application"}
	save := accessibility.Node{ID: accessibility.NodeID{BusName: rootID.BusName, ObjectPath: "/save", Generation: 1, Incarnation: 1}, Name: "Save", Role: "button", Text: "Save", Actions: []accessibility.Action{{Index: 0, Name: "default"}}}
	entry := accessibility.Node{ID: accessibility.NodeID{BusName: rootID.BusName, ObjectPath: "/status", Generation: 1, Incarnation: 1}, Name: "Status", Role: "label", Text: "Ready"}
	if f.actionCalls > 0 && f.mutateState {
		save.Name = "Saved"
		entry.Text = "Saved"
	}
	if f.changeBeforeDispatch && f.actionCalls == 0 && f.snapshotCalls > 1 {
		save.Text = "Changed externally"
	}
	return accessibility.Snapshot{Root: root, Nodes: []accessibility.Node{root, save, entry}, Generation: 1}, nil
}

func (f *cliVerifiedActionFake) Find(ctx context.Context, root accessibility.NodeID, query accessibility.Query, opts accessibility.SnapshotOptions) ([]accessibility.Node, error) {
	snapshot, err := f.Snapshot(ctx, root, opts)
	if err != nil {
		return nil, err
	}
	return accessibility.FilterSnapshot(snapshot, query), nil
}

func (f *cliVerifiedActionFake) FindApplication(ctx context.Context, filter accessibility.ApplicationFilter) (accessibility.Application, error) {
	app, err := f.cliAutomationFake.FindApplication(ctx, filter)
	if err != nil {
		return accessibility.Application{}, err
	}
	app.ID.Incarnation = 1
	return app, nil
}

func (f *cliVerifiedActionFake) InvokeDefaultAction(context.Context, accessibility.NodeID) (accessibility.Action, error) {
	f.actionCalls++
	return accessibility.Action{Index: 0, Name: "default"}, nil
}

func (cliAutomationFake) GrabFocus(context.Context, accessibility.NodeID) error { return nil }
func (cliAutomationFake) ScrollTo(context.Context, accessibility.NodeID, accessibility.ScrollType) error {
	return nil
}
func (cliAutomationFake) ScrollToPoint(context.Context, accessibility.NodeID, accessibility.CoordType, int, int) error {
	return nil
}
func (cliAutomationFake) SetPosition(context.Context, accessibility.NodeID, int, int, accessibility.CoordType) error {
	return nil
}
func (cliAutomationFake) SetSize(context.Context, accessibility.NodeID, int, int) error { return nil }
func (cliAutomationFake) SetExtents(context.Context, accessibility.NodeID, int, int, int, int, accessibility.CoordType) error {
	return nil
}
func (cliAutomationFake) SetValue(context.Context, accessibility.NodeID, float64) error { return nil }
func (cliAutomationFake) SetTextContents(context.Context, accessibility.NodeID, string) error {
	return nil
}
func (cliAutomationFake) InsertText(context.Context, accessibility.NodeID, int32, string) error {
	return nil
}
func (cliAutomationFake) DeleteText(context.Context, accessibility.NodeID, int32, int32) error {
	return nil
}
func (cliAutomationFake) CopyText(context.Context, accessibility.NodeID, int32, int32) error {
	return nil
}
func (cliAutomationFake) CutText(context.Context, accessibility.NodeID, int32, int32) error {
	return nil
}
func (cliAutomationFake) PasteText(context.Context, accessibility.NodeID, int32) error { return nil }
func (cliAutomationFake) SetCaretOffset(context.Context, accessibility.NodeID, int32) error {
	return nil
}
func (cliAutomationFake) SetTextSelection(context.Context, accessibility.NodeID, int32, int32, int32) error {
	return nil
}
func (cliAutomationFake) AddTextSelection(context.Context, accessibility.NodeID, int32, int32) error {
	return nil
}
func (cliAutomationFake) RemoveTextSelection(context.Context, accessibility.NodeID, int32) error {
	return nil
}
func (cliAutomationFake) SetTextSelections(context.Context, accessibility.NodeID, []accessibility.DocumentTextSelection) error {
	return nil
}
func (cliAutomationFake) SelectChild(context.Context, accessibility.NodeID, int32) error { return nil }
func (cliAutomationFake) DeselectChild(context.Context, accessibility.NodeID, int32) error {
	return nil
}
func (cliAutomationFake) SelectAll(context.Context, accessibility.NodeID) error      { return nil }
func (cliAutomationFake) ClearSelection(context.Context, accessibility.NodeID) error { return nil }
func (cliAutomationFake) DeselectSelectedChild(context.Context, accessibility.NodeID) error {
	return nil
}
func (cliAutomationFake) SelectRow(context.Context, accessibility.NodeID, int32) error    { return nil }
func (cliAutomationFake) DeselectRow(context.Context, accessibility.NodeID, int32) error  { return nil }
func (cliAutomationFake) SelectColumn(context.Context, accessibility.NodeID, int32) error { return nil }
func (cliAutomationFake) DeselectColumn(context.Context, accessibility.NodeID, int32) error {
	return nil
}
func (cliAutomationFake) Reopen(context.Context) (accessibility.Backend, error) {
	return cliAutomationFake{}, nil
}

func (cliAutomationFake) ResolveWindow(_ context.Context, target accessibility.WindowTarget) (accessibility.WindowScope, error) { //nolint:unparam // the fake models a successful resolver.
	appID := accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/app", Generation: 1}
	return accessibility.WindowScope{
		WindowID:        target.ID,
		Root:            accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/window", Generation: 1},
		ApplicationRoot: appID,
		Application:     accessibility.Application{Node: accessibility.Node{ID: appID, Name: "Test App", Role: "application"}, PID: 123},
		PID:             123,
		Generation:      1,
	}, nil
}

type cliAmbiguousFake struct{ cliAutomationFake }

func (cliAmbiguousFake) Find(ctx context.Context, root accessibility.NodeID, query accessibility.Query, opts accessibility.SnapshotOptions) ([]accessibility.Node, error) {
	snapshot, err := (cliAmbiguousFake{}).Snapshot(ctx, root, opts)
	if err != nil {
		return nil, err
	}
	return accessibility.FilterSnapshot(snapshot, query), nil
}

func (cliAmbiguousFake) Snapshot(_ context.Context, rootID accessibility.NodeID, _ accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	if rootID == (accessibility.NodeID{}) {
		rootID = accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/app", Generation: 1}
	}
	root := accessibility.Node{ID: rootID, Name: "Test App", Role: "application"}
	one := accessibility.Node{ID: accessibility.NodeID{BusName: rootID.BusName, ObjectPath: "/one", Generation: 1}, Name: "one", Role: "button"}
	two := accessibility.Node{ID: accessibility.NodeID{BusName: rootID.BusName, ObjectPath: "/two", Generation: 1}, Name: "two", Role: "button"}
	return accessibility.Snapshot{Root: root, Nodes: []accessibility.Node{root, one, two}, Generation: 1, Source: "fake"}, nil
}

func TestAccessibilityCLIApplicationsJSON(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"a11y", "apps", "--json"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliAccessibilityFake{}), nil
		}
	})
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	var apps []accessibility.Application
	if err := json.Unmarshal([]byte(stdout), &apps); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}
	if len(apps) != 1 || apps[0].PID != 123 || !strings.Contains(apps[0].Name, "Test") {
		t.Fatalf("apps=%+v", apps)
	}
}

func TestAccessibilityCLIHumanOutputIsTheDefault(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"a11y", "apps"}, openCLIWithAccessibility)
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "Test App\tpid=123") || strings.HasPrefix(stdout, "{") || strings.HasPrefix(stdout, "[") {
		t.Fatalf("human apps output = %q", stdout)
	}
}

func TestAccessibilityCLIHasNoUnreleasedAlias(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"accessibility", "apps"}, openCLIWithAccessibility)
	if code == 0 || stdout != "" || !strings.Contains(stderr, `unknown command "accessibility"`) {
		t.Fatalf("code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}

	stdout, stderr, code = captureRunIO(t, []string{"a11y", "action", "--action-name", "press"}, openCLIWithAccessibility)
	if code == 0 || !strings.Contains(stderr, "unknown flag: --action-name") {
		t.Fatalf("semantic action accepted an unreleased flag alias: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}

	stdout, stderr, code = captureRunIO(t, []string{"a11y", "raw", "--help"}, openCLIWithAccessibility)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "--action-name string") {
		t.Fatalf("raw action-name flag missing: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
}

func TestAccessibilityCLIEventsDefaultToJSONLines(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"a11y", "events"}, openCLIWithEvents)
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var event accessibility.Event
	if err := json.Unmarshal([]byte(stdout), &event); err != nil {
		t.Fatalf("events output is not JSONL: %q: %v", stdout, err)
	}
	if event.Kind != "object:property-change" || event.Property != "Name" || event.Value != "updated" {
		t.Fatalf("event=%+v", event)
	}
}

func TestAccessibilityCLIEventsRejectJSONFormatFlag(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"a11y", "events", "--json"}, openCLIWithEvents)
	if code == 0 || stdout != "" || !strings.Contains(stderr, "unknown flag: --json") {
		t.Fatalf("code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
}

func TestAccessibilityCLIWorkflowCommandsUseSemanticScopeAndHelpers(t *testing.T) {
	for _, args := range [][]string{
		{"a11y", "action", "--app", "Test", "--role", "button", "--json"},
		{"a11y", "focus", "--app", "Test", "--role", "button"},
		{"a11y", "text", "--app", "Test", "--role", "entry", "updated"},
	} {
		stdout, stderr, code := captureRunIO(t, args, openCLIWithAutomation)
		if code != 0 || stderr != "" {
			t.Fatalf("args=%v code=%d stderr=%q stdout=%q", args, code, stderr, stdout)
		}
	}
}

func TestAccessibilityCLIVerifiedActionTextAndChangedState(t *testing.T) {
	for _, expectation := range [][]string{
		{"--expect-text", "Saved"},
		{"--expect-state", "changed"},
	} {
		t.Run(strings.Join(expectation, "-"), func(t *testing.T) {
			backend := &cliVerifiedActionFake{mutateState: true}
			factory := func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
				}
			}
			args := append([]string{"a11y", "action", "--app", "Test", "--role", "button", "--name", "Save"}, expectation...)
			args = append(args, "--timeout", "1s", "--json")
			stdout, stderr, code := captureRunIO(t, args, factory)
			if code != 0 || stderr != "" {
				t.Fatalf("code=%d stderr=%q stdout=%q", code, stderr, stdout)
			}
			var result accessibilityActionCLIResult
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("verified action output is not JSON: %q: %v", stdout, err)
			}
			if result.Status != "verified" || result.Receipt.Dispatch != accessibility.DispatchAccepted || result.Receipt.Outcome.Status != accessibility.ActionOutcomeVerified {
				t.Fatalf("verified action result = %+v", result)
			}
			if result.Evidence.Evaluations == 0 || backend.actionCalls != 1 {
				t.Fatalf("evidence=%+v actionCalls=%d, want observed state after one dispatch", result.Evidence, backend.actionCalls)
			}
		})
	}
}

func TestAccessibilityCLIVerificationTimeoutPreservesDispatchAndDoesNotLeakExpectedText(t *testing.T) {
	backend := &cliVerifiedActionFake{}
	factory := func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
		}
	}
	// This backend deliberately performs the action without exposing the
	// requested sentinel in its fresh state.
	stdout, stderr, code := captureRunIO(t, []string{
		"a11y", "action", "--app", "Test", "--role", "button", "--name", "Save",
		"--expect-text", "private-sentinel", "--timeout", "10ms", "--json",
	}, factory)
	if code == 0 || !strings.Contains(stderr, "deadline exceeded") {
		t.Fatalf("code=%d stderr=%q stdout=%q, want verification timeout", code, stderr, stdout)
	}
	var result accessibilityActionCLIResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("verification failure output is not JSON: %q: %v", stdout, err)
	}
	if result.Status != "verification-timeout" || result.ErrorCode != "deadline-exceeded" || result.Receipt.Dispatch != accessibility.DispatchAccepted || result.Receipt.Outcome.Status != accessibility.ActionOutcomeNotVerified {
		t.Fatalf("timeout result = %+v", result)
	}
	if backend.actionCalls != 1 {
		t.Fatalf("action calls=%d, want exactly one after timeout", backend.actionCalls)
	}
	if strings.Contains(stdout+stderr, "private-sentinel") {
		t.Fatalf("expected text leaked in result/error: stdout=%q stderr=%q", stdout, stderr)
	}
}

func TestAccessibilityCLIChangedBaselineMustStillMatchBeforeDispatch(t *testing.T) {
	backend := &cliVerifiedActionFake{changeBeforeDispatch: true}
	factory := func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
		}
	}
	stdout, stderr, code := captureRunIO(t, []string{
		"a11y", "action", "--app", "Test", "--role", "button", "--name", "Save",
		"--expect-state", "changed", "--timeout", "1s", "--json",
	}, factory)
	if code == 0 || !strings.Contains(stderr, "baseline target changed before dispatch") {
		t.Fatalf("code=%d stderr=%q stdout=%q, want pre-dispatch baseline rejection", code, stderr, stdout)
	}
	var result accessibilityActionCLIResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("preflight failure output is not JSON: %q: %v", stdout, err)
	}
	if result.Status != "preflight-failed" || result.Receipt.Dispatch != "" || backend.actionCalls != 0 {
		t.Fatalf("result=%+v actionCalls=%d, want no dispatch", result, backend.actionCalls)
	}
}

func TestAccessibilityCLIChangedVerificationRejectsRootIdentitySwap(t *testing.T) {
	backend := &cliVerifiedActionFake{changeRootAfterAction: true}
	factory := func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
		}
	}
	stdout, stderr, code := captureRunIO(t, []string{
		"a11y", "action", "--app", "Test", "--role", "button", "--name", "Save",
		"--expect-state", "changed", "--timeout", "1s", "--json",
	}, factory)
	if code == 0 || !strings.Contains(stderr, "root identity changed during verification") {
		t.Fatalf("code=%d stderr=%q stdout=%q, want scope swap to fail verification", code, stderr, stdout)
	}
	var result accessibilityActionCLIResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("scope failure output is not JSON: %q: %v", stdout, err)
	}
	if result.Status != "verification-failed" || result.Receipt.Dispatch != accessibility.DispatchAccepted || result.Receipt.Outcome.Status != accessibility.ActionOutcomeNotVerified || backend.actionCalls != 1 {
		t.Fatalf("result=%+v actionCalls=%d, want accepted but unverified one-shot action", result, backend.actionCalls)
	}
}

func TestAccessibilityCLIVerificationFlagsValidateBeforeOpeningSession(t *testing.T) {
	opened := 0
	factory := func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			opened++
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliAutomationFake{}), nil
		}
	}
	_, stderr, code := captureRunIO(t, []string{
		"a11y", "action", "--app", "Test", "--role", "button", "--expect-text", "Saved", "--timeout", "0s",
	}, factory)
	if code == 0 || !strings.Contains(stderr, "--timeout must be positive") || opened != 0 {
		t.Fatalf("code=%d stderr=%q sessionsOpened=%d, want invalid request rejected before session", code, stderr, opened)
	}
}

func TestAccessibilityCLIWindowOnlyScopeUsesCanonicalResolver(t *testing.T) {
	for _, scope := range [][]string{
		{"--id", "managed-window"},
		{"--active"},
		{"--window", "Test window"},
	} {
		scope := scope
		t.Run(strings.Join(scope, "-"), func(t *testing.T) {
			args := append([]string{"a11y", "tree"}, scope...)
			stdout, stderr, code := captureRunIO(t, args, openCLIWithWindowAndAccessibility)
			if code != 0 || stderr != "" {
				t.Fatalf("code=%d stderr=%q stdout=%q", code, stderr, stdout)
			}
			if !strings.Contains(stdout, "/window") {
				t.Fatalf("window scope output = %q, want canonical window root", stdout)
			}
		})
	}
}

func TestAccessibilityCLIResolvesNumericWindowAliases(t *testing.T) {
	open := func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			manager := &pftest.Manager{Lists: [][]window.Info{{
				{ID: 42, NativeID: "42", Title: "Editor", PID: 123},
				{ID: 43, NativeID: "43", Title: "Other", PID: 123},
			}}}
			return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, cliAutomationFake{}), nil
		}
	}
	for _, command := range [][]string{{"tree"}, {"find", "--name-exact", "Save"}} {
		args := append([]string{"a11y"}, command...)
		want, stderr, code := captureRunIO(t, append(slices.Clone(args), "--id", "42", "--json"), open)
		if code != 0 || stderr != "" || want == "" {
			t.Fatalf("canonical %v exit=%d stdout=%q stderr=%q", command, code, want, stderr)
		}
		for _, scope := range [][]string{{"--id", "0x2a"}, {"--id", "0x2a", "--window", "Editor", "--pid", "123"}} {
			scoped := append(append(slices.Clone(args), "--json"), scope...)
			got, stderr, code := captureRunIO(t, scoped, open)
			if code != 0 || stderr != "" || got != want {
				t.Fatalf("alias %v exit=%d stdout=%q stderr=%q, want %q", scoped, code, got, stderr, want)
			}
		}
	}
	out, stderr, code := captureRunIO(t, []string{"a11y", "tree", "--window", "Editor", "--id", "0x2b"}, open)
	if code == 0 || out != "" || !strings.Contains(stderr, "identify different managed windows") {
		t.Fatalf("conflicting alias exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestAccessibilityCLIRejectsReusedWindowID(t *testing.T) {
	original := window.Info{ID: 42, NativeID: "42", Title: "Editor", PID: 123, AppID: "editor"}
	replacement := original
	replacement.AppID = "other-editor"
	for _, tc := range []struct {
		name  string
		lists [][]window.Info
		error string
	}{
		{"during alias lookup", [][]window.Info{{original}, {replacement}}, "identify different managed windows"},
		{"during AT-SPI correlation", [][]window.Info{{original}, {original}, {replacement}}, "window identity changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			open := func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					manager := &pftest.Manager{Lists: tc.lists}
					return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, cliAutomationFake{}), nil
				}
			}
			for _, command := range [][]string{{"tree"}, {"find", "--name-exact", "Save"}} {
				args := append([]string{"a11y"}, command...)
				args = append(args, "--id", "0x2a", "--window", "Editor", "--json")
				out, stderr, code := captureRunIO(t, args, open)
				if code == 0 || out != "" || !strings.Contains(stderr, tc.error) {
					t.Fatalf("%v exit=%d stdout=%q stderr=%q, want %q", command, code, out, stderr, tc.error)
				}
			}
		})
	}
}

func TestAccessibilityCLIScopeSessionRequiresWindowsOnlyForWindowSelectors(t *testing.T) {
	var requests [][]perfuncted.Capability
	factory := func(cfg *cliConfig) sessionOpener {
		requests = append(requests, slices.Clone(cfg.required))
		return func(context.Context) (*perfuncted.Session, error) {
			if slices.Contains(cfg.required, perfuncted.CapabilityWindows) {
				manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "managed-window", Title: "Test window"}}}}
				return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, cliAutomationFake{}), nil
			}
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliAutomationFake{}), nil
		}
	}
	_, _, code := captureRunIO(t, []string{"a11y", "tree", "--id", "managed-window"}, factory)
	if code != 0 || len(requests) != 1 || !slices.Equal(requests[0], []perfuncted.Capability{perfuncted.CapabilityAccessibility, perfuncted.CapabilityWindows}) {
		t.Fatalf("window selector requests=%v code=%d, want Accessibility+Windows", requests, code)
	}
	requests = nil
	_, _, code = captureRunIO(t, []string{"a11y", "tree", "--app", "Test"}, factory)
	if code != 0 || len(requests) != 1 || !slices.Equal(requests[0], []perfuncted.Capability{perfuncted.CapabilityAccessibility}) {
		t.Fatalf("app selector requests=%v code=%d, want Accessibility only", requests, code)
	}
}

func TestAccessibilityCLISemanticActionRejectsAmbiguity(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"a11y", "action", "--app", "Test", "--role", "button"}, openCLIWithAmbiguousAccessibility)
	if code == 0 || stdout != "" || !strings.Contains(stderr, "ambiguous match") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestAccessibilityCLIHelpKeepsProtocolCommandsUnderRaw(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"a11y", "--help"}, openCLIWithAccessibility)
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	for _, want := range []string{"action", "apps", "tree", "raw"} {
		if !strings.Contains(stdout, "  "+want) {
			t.Fatalf("help=%q, missing primary command %q", stdout, want)
		}
	}
	for _, old := range []string{"\n  applications ", "\n  snapshot ", "\n  invoke-action "} {
		if strings.Contains(stdout, old) {
			t.Fatalf("help still exposes protocol-shaped command %q: %s", old, stdout)
		}
	}
}

func TestAccessibilityCLIRawRequiresExplicitGeneration(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"a11y", "raw", "--op", "action", "--bus", "org.test", "--path", "/node"}, openCLIWithAutomation)
	if code == 0 || stdout != "" || !strings.Contains(stderr, "--generation") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestParseAccessibilityCoordType(t *testing.T) {
	for _, test := range []struct {
		input string
		want  accessibility.CoordType
	}{
		{"screen", accessibility.CoordTypeScreen},
		{"WINDOW", accessibility.CoordTypeWindow},
		{" parent ", accessibility.CoordTypeParent},
	} {
		got, err := parseAccessibilityCoordType(test.input)
		if err != nil || got != test.want {
			t.Fatalf("parse %q = %v, %v; want %v", test.input, got, err, test.want)
		}
	}
	if _, err := parseAccessibilityCoordType("alignment"); err == nil {
		t.Fatal("invalid coordinate space unexpectedly accepted")
	}
}

func openCLIWithAccessibility(*cliConfig) sessionOpener {
	return func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliAccessibilityFake{}), nil
	}
}

func openCLIWithEvents(*cliConfig) sessionOpener {
	return func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliEventsFake{}), nil
	}
}

func openCLIWithAutomation(*cliConfig) sessionOpener {
	return func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliAutomationFake{}), nil
	}
}

func openCLIWithAutomationOperations(operations []string) func(*cliConfig) sessionOpener {
	return func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			backend := cliAutomationCapabilitiesFake{operations: operations}
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
		}
	}
}

func openCLIWithWindowAndAccessibility(*cliConfig) sessionOpener {
	return func(context.Context) (*perfuncted.Session, error) {
		manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "managed-window", Title: "Test window", Active: true}}}}
		return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, cliAutomationFake{}), nil
	}
}

func openCLIWithAmbiguousAccessibility(*cliConfig) sessionOpener {
	return func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliAmbiguousFake{}), nil
	}
}

func TestAccessibilityCLICommandsJSON(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "tree", args: []string{"a11y", "tree", "--app", "Test", "--json", "--max-depth", "2"}, want: "root"},
		{name: "find", args: []string{"a11y", "find", "--app", "Test", "--json", "--role", "button", "--name", "Save"}, want: "Save"},
		{name: "focused", args: []string{"a11y", "focused", "--json"}, want: "focused"},
		{name: "at point", args: []string{"a11y", "at-point", "--json", "--x", "10", "--y", "20"}, want: "point"},
		{name: "events", args: []string{"a11y", "events"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, code := captureRunIO(t, tt.args, openCLIWithAccessibility)
			if code != 0 || stderr != "" {
				t.Fatalf("code=%d stderr=%q stdout=%q", code, stderr, stdout)
			}
			if !strings.Contains(stdout, tt.want) {
				t.Fatalf("stdout=%q, want substring %q", stdout, tt.want)
			}
		})
	}
}

func TestAccessibilityCLIRejectsPartialRoot(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"a11y", "tree"}, openCLIWithAccessibility)
	if code == 0 || stdout != "" || !strings.Contains(stderr, "explicit --app") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestAccessibilityCLIAutomationCommands(t *testing.T) {
	tests := [][]string{
		{"a11y", "raw", "--op", "action", "--bus", "org.test", "--path", "/node", "--generation", "1"},
		{"a11y", "raw", "--op", "focus", "--bus", "org.test", "--path", "/node", "--generation", "1"},
		{"a11y", "raw", "--op", "scroll", "--bus", "org.test", "--path", "/node", "--generation", "1"},
		{"a11y", "raw", "--op", "set-value", "--bus", "org.test", "--path", "/node", "--generation", "1", "--value", "0.5"},
		{"a11y", "raw", "--op", "set-value", "--bus", "org.test", "--path", "/node", "--generation", "1", "--value=0"},
		{"a11y", "raw", "--op", "set-text-contents", "--bus", "org.test", "--path", "/node", "--generation", "1", "--text", "updated"},
		{"a11y", "raw", "--op", "set-text-contents", "--bus", "org.test", "--path", "/node", "--generation", "1", "--text="},
		{"a11y", "raw", "--op", "set-text-selection", "--bus", "org.test", "--path", "/node", "--generation", "1", "--selection", "0", "--start", "0", "--end", "1"},
		{"a11y", "raw", "--op", "add-text-selection", "--bus", "org.test", "--path", "/node", "--generation", "1", "--start", "0", "--end", "1"},
		{"a11y", "raw", "--op", "remove-text-selection", "--bus", "org.test", "--path", "/node", "--generation", "1", "--selection", "0"},
		{"a11y", "raw", "--op", "select-child", "--bus", "org.test", "--path", "/node", "--generation", "1", "--index", "0"},
		{"a11y", "raw", "--op", "select-all", "--bus", "org.test", "--path", "/node", "--generation", "1"},
		{"a11y", "raw", "--op", "clear-selection", "--bus", "org.test", "--path", "/node", "--generation", "1"},
		{"a11y", "raw", "--op", "select-row", "--bus", "org.test", "--path", "/node", "--generation", "1", "--index", "0"},
		{"a11y", "raw", "--op", "deselect-row", "--bus", "org.test", "--path", "/node", "--generation", "1", "--index", "0"},
		{"a11y", "raw", "--op", "select-column", "--bus", "org.test", "--path", "/node", "--generation", "1", "--index", "0"},
		{"a11y", "raw", "--op", "deselect-column", "--bus", "org.test", "--path", "/node", "--generation", "1", "--index", "0"},
		{"a11y", "raw", "--op", "reopen"},
	}
	for _, args := range tests {
		t.Run(strings.Join(args[1:], "-"), func(t *testing.T) {
			stdout, stderr, code := captureRunIO(t, args, openCLIWithAutomation)
			if code != 0 || stderr != "" {
				t.Fatalf("args=%v code=%d stderr=%q stdout=%q", args, code, stderr, stdout)
			}
		})
	}
}

func TestAccessibilityCLIRawActionUsesSpecificCapability(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		capability string
	}{
		{
			name:       "default action",
			capability: "invoke-default-action",
		},
		{
			name:       "indexed action",
			args:       []string{"--action-index", "1"},
			capability: "invoke-action",
		},
		{
			name:       "named action",
			args:       []string{"--action-name", "press"},
			capability: "invoke-action-by-name",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"a11y", "raw", "--op", "action", "--bus", "org.test", "--path", "/node", "--generation", "1"}
			args = append(args, tt.args...)
			open := openCLIWithAutomationOperations([]string{tt.capability})
			stdout, stderr, code := captureRunIO(t, args, open)
			if code != 0 || stderr != "" {
				t.Fatalf("args=%v code=%d stderr=%q stdout=%q", args, code, stderr, stdout)
			}
		})
	}
}

func TestAccessibilityCLIReopenJSONOutput(t *testing.T) {
	stdout, stderr, code := captureRunIO(t, []string{"a11y", "raw", "--op", "reopen", "--json"}, openCLIWithAutomation)
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if !strings.Contains(stdout, `"ok"`) && !strings.Contains(stdout, "ok") {
		t.Fatalf("expected JSON ok output, got stdout=%q", stdout)
	}
}

func TestParseAccessibilityAttributes(t *testing.T) {
	got, err := parseAccessibilityAttributes([]string{"kind=Primary", " aria-label = Save = now", "kind=Primary", "empty="})
	if err != nil || len(got) != 3 || got["kind"] != "Primary" || got["aria-label"] != "Save = now" || got["empty"] != "" {
		t.Fatalf("attributes = %#v, err = %v", got, err)
	}
	for _, args := range [][]string{{"invalid"}, {"=empty"}, {"kind=Primary", "kind=Secondary"}} {
		if got, err := parseAccessibilityAttributes(args); got != nil || err == nil {
			t.Fatalf("accepted %#v: attributes = %#v, err = %v", args, got, err)
		}
	}
}

// Every valid CLI operation must stop at an unavailable accessibility session
// rather than emitting fabricated success or reaching a privileged primitive.
func TestAccessibilityCLIValidCommandsPropagateAuthorizationDenial(t *testing.T) {
	denied := errors.New("synthetic AT-SPI authorization denied")
	for _, tc := range []struct {
		name   string
		args   []string
		window bool
	}{
		{"apps", []string{"apps"}, false},
		{"tree scoped", []string{"tree", "--app", "Editor"}, false},
		{"find scoped", []string{"find", "--app", "Editor", "--name", "Save"}, false},
		{"focused", []string{"focused"}, false},
		{"at point default", []string{"at-point", "--x=0", "--y=0"}, false},
		{"at point coordinates", []string{"at-point", "--x=14", "--y=18"}, false},
		{"at point managed id", []string{"at-point", "--id", "123", "--x=14", "--y=18"}, true},
		{"at point active", []string{"at-point", "--active", "--x=14", "--y=18"}, true},
		{"events", []string{"events", "--buffer", "2"}, false},
		{"semantic action", []string{"action", "--app", "Editor", "--role", "button"}, false},
		{"semantic focus", []string{"focus", "--app", "Editor", "--role", "textbox"}, false},
		{"semantic text", []string{"text", "--app", "Editor", "--role", "entry", "new"}, false},
		{"raw focus", []string{"raw", "--op", "focus", "--bus", "org.test.App", "--path", "/node", "--generation", "1"}, false},
		{"raw reopen", []string{"raw", "--op", "reopen"}, false},
		{"window scoped tree", []string{"tree", "--id", "123"}, true},
		{"window scoped action", []string{"action", "--window", "Editor", "--role", "button"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			direct, windowOpens := 0, 0
			mainOpen := func(context.Context) (*perfuncted.Session, error) { direct++; return nil, denied }
			windowOpen := func(context.Context) (*perfuncted.Session, error) { windowOpens++; return nil, denied }
			cmd := accessibilityCmd(mainOpen, windowOpen)
			// Production's root command suppresses Cobra usage text on
			// operational failures. Preserve that contract in this direct harness.
			cmd.SilenceUsage = true
			var out, errOut bytes.Buffer
			cmd.SetArgs(tc.args)
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			err := cmd.ExecuteContext(context.Background())
			if !errors.Is(err, denied) {
				t.Fatalf("authorization failure lost: %v", err)
			}
			if out.Len() != 0 {
				t.Fatalf("denied action published result: %q", out.String())
			}
			if tc.window {
				if direct != 0 || windowOpens != 1 {
					t.Fatalf("wrong session opened: main=%d window=%d", direct, windowOpens)
				}
			} else if direct != 1 || windowOpens != 0 {
				t.Fatalf("wrong session opened: main=%d window=%d", direct, windowOpens)
			}
		})
	}
}

func TestAccessibilityAtPointRejectsMalformedCoordinatesBeforeOpeningSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"one coordinate", []string{"--x=1"}, "requires --x and --y"},
		{"retired positional operands", []string{"1", "2"}, "unknown command"},
		{"invalid x", []string{"--x=left", "--y=2"}, "--x"},
		{"invalid y", []string{"--x=1", "--y=down"}, "--y"},
		{"blank window id", []string{"--id= ", "--x=1", "--y=2"}, "--id must be nonempty"},
		{"conflicting window selectors", []string{"--active", "--window=Editor", "--x=1", "--y=2"}, "--active cannot be combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			args := append([]string{"a11y", "at-point"}, tc.args...)
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return nil, errors.New("unexpected session open")
				}
			})
			if code == 0 || out != "" || !strings.Contains(stderr, tc.want) || opens != 0 {
				t.Fatalf("malformed coordinates reached session: args=%v code=%d stdout=%q stderr=%q opens=%d", args, code, out, stderr, opens)
			}
		})
	}
}

type cliWindowPointFake struct {
	cliAutomationFake
	lookup func(accessibility.NodeID, int, int) (accessibility.Node, error)
}

func (f cliWindowPointFake) AtWindowPoint(_ context.Context, root accessibility.NodeID, x, y int) (accessibility.Node, error) {
	return f.lookup(root, x, y)
}

func TestAccessibilityWindowPointDoesNotPrintInvalidatedHit(t *testing.T) {
	calls := 0
	backend := cliWindowPointFake{lookup: func(root accessibility.NodeID, x, y int) (accessibility.Node, error) {
		calls++
		if root.ObjectPath != "/window" || x != 10 || y != 20 {
			t.Errorf("unexpected scoped request root=%+v point=(%d,%d)", root, x, y)
		}
		return accessibility.Node{Name: "Invalidated content"}, accessibility.ErrObservationChanged
	}}
	open := func(context.Context) (*perfuncted.Session, error) {
		manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "managed-id", Title: "Editor", PID: 123}}}}
		return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, backend), nil
	}
	cmd := accessibilityCmd(nil, open)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"at-point", "--id", "managed-id", "--x=10", "--y=20", "--json"})
	err := cmd.ExecuteContext(context.Background())
	if !errors.Is(err, accessibility.ErrObservationChanged) || calls != 1 || out.Len() != 0 {
		t.Fatalf("invalidated hit calls=%d stdout=%q err=%v", calls, out.String(), err)
	}
}

func TestAccessibilityWindowTitleAndIDConflictFailsBeforeATSPICorrelation(t *testing.T) {
	opens := 0
	args := []string{"a11y", "tree", "--window", "Editor", "--id", "different-id"}
	out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			opens++
			manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "managed-id", Title: "Editor"}}}}
			return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, cliAutomationFake{}), nil
		}
	})
	if code == 0 || out != "" || !strings.Contains(stderr, "identify different managed windows") || opens != 1 {
		t.Fatalf("conflicting managed window selectors accepted: code=%d stdout=%q stderr=%q opens=%d", code, out, stderr, opens)
	}
}

// An empty document-selection batch cannot be applied by the native AT-SPI
// backend. Reject it before desktop authorization rather than opening a
// session only to discover a known-invalid request after connecting.
func TestAccessibilityEmptyDocumentSelectionsRejectBeforeDesktopAuthorization(t *testing.T) {
	for _, input := range []string{"[]", "null", " [] ", "\nnull"} {
		t.Run(strings.TrimSpace(input), func(t *testing.T) {
			opens := 0
			args := []string{"a11y", "raw", "--bus", "org.test.App", "--path", "/editor", "--generation", "1", "--op", "set-document-text-selections", "--selections", input}
			stdout, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return nil, errors.New("desktop authorization reached")
				}
			})
			if code == 0 || opens != 0 || stdout != "" || !strings.Contains(stderr, "must not be empty") {
				t.Fatalf("empty selection=%q: opened=%d code=%d stdout=%q stderr=%q", input, opens, code, stdout, stderr)
			}
		})
	}
}

// Explicitly negative event buffering is invalid user input, not a request
// for a default. Refuse before acquiring accessibility authorization.
func TestAccessibilityEventsRejectNegativeBufferBeforeSession(t *testing.T) {
	for _, v := range []string{"-1", "-4096"} {
		t.Run(v, func(t *testing.T) {
			opened := 0
			_, stderr, exit := captureRunIO(t, []string{"a11y", "events", "--buffer=" + v}, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { opened++; return nil, nil }
			})
			if opened != 0 {
				t.Fatalf("negative buffer opened accessibility session %d times", opened)
			}
			if exit == 0 || !strings.Contains(stderr, "buffer") {
				t.Fatalf("exit=%d stderr=%q", exit, stderr)
			}
		})
	}
}

func TestAccessibilityEventsPropagateOutputFailure(t *testing.T) {
	failure := errors.New("event output consumer failed")
	out := &screenCommandFailureWriter{failAt: 1, failure: failure}
	cmd := accessibilityCmd(func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliEventsFake{}), nil
	}, nil)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetOut(out)
	cmd.SetArgs([]string{"events"})
	err := cmd.ExecuteContext(context.Background())
	if !errors.Is(err, failure) || out.writes != 1 {
		t.Fatalf("event output error=%v writes=%d, want original writer failure", err, out.writes)
	}
}

// AT-SPI node handles must be real D-Bus object paths. Malformed paths are
// statically invalid and must not trigger a desktop authorization prompt.
func TestAccessibilityRawMalformedObjectPathsNeverOpenDesktopSession(t *testing.T) {
	for _, path := range []string{"node", "/node//child", "/node/../child", "/node-with-hyphen"} {
		t.Run(path, func(t *testing.T) {
			opened := 0
			args := []string{"a11y", "raw", "--op", "focus", "--bus", "org.example.App", "--path", path, "--generation", "1"}
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, errors.New("unexpected desktop access")
				}
			})
			if code == 0 || opened != 0 || out != "" || !strings.Contains(stderr, "valid D-Bus object path") {
				t.Fatalf("invalid path %q opened=%d code=%d stdout=%q stderr=%q", path, opened, code, out, stderr)
			}
		})
	}
}

// Invalid process IDs must not trigger AT-SPI authorization or access.
func TestAccessibilityNegativePIDFailsBeforeOpeningSession(t *testing.T) {
	for _, args := range [][]string{
		{"a11y", "tree", "--pid=-1"},
		{"a11y", "find", "--pid=-50"},
		{"a11y", "action", "--pid=-2", "press"},
		{"a11y", "focus", "--pid=-3"},
		{"a11y", "text", "new", "--pid=-4"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			opened := 0
			_, errText, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, nil
				}
			})
			if opened != 0 {
				t.Fatalf("opened session %d times for invalid PID", opened)
			}
			if code == 0 || !strings.Contains(strings.ToLower(errText), "pid") {
				t.Fatalf("code=%d stderr=%q", code, errText)
			}
		})
	}
}

func TestAccessibilityNegativeSnapshotBoundsFailBeforeSession(t *testing.T) {
	for _, tc := range []struct {
		flag    string
		command string
	}{
		{"--max-depth=-1", "tree"},
		{"--max-nodes=-2", "find"},
		{"--max-text-bytes=-3", "action"},
		{"--max-total-bytes=-4", "focus"},
		{"--max-depth=-5", "text"},
	} {
		t.Run(tc.command+" "+tc.flag, func(t *testing.T) {
			args := []string{"a11y", tc.command, "--app", "Example", tc.flag}
			if tc.command == "text" {
				args = append(args, "replacement")
			}
			count := 0
			_, stderr, exit := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { count++; return nil, nil }
			})
			if count != 0 {
				t.Fatalf("opened desktop session %d times for invalid limit", count)
			}
			if exit == 0 || !strings.Contains(stderr, "--max-") {
				t.Fatalf("exit=%d stderr=%q", exit, stderr)
			}
		})
	}
}

func TestAccessibilityAtPointRejectsOutOfRangeCoordinatesBeforeOpen(t *testing.T) {
	cases := [][]string{
		{"a11y", "at-point", "--x=2147483648", "--y=0"},
		{"a11y", "at-point", "--x=0", "--y=-2147483649"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			opened := 0
			_, errText, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) { opened++; return nil, nil }
			})
			if opened != 0 {
				t.Fatalf("opened accessibility session for out-of-range point: %d", opened)
			}
			if code == 0 || !strings.Contains(errText, "range") {
				t.Fatalf("code=%d stderr=%q", code, errText)
			}
		})
	}
}

func TestAccessibilityAtPointAcceptsSigned32BitBoundaryCoordinates(t *testing.T) {
	for _, args := range [][]string{
		{"a11y", "at-point", "--x=2147483647", "--y=-2147483648"},
		{"a11y", "at-point", "--x=-2147483648", "--y=2147483647"},
		{"a11y", "at-point", "--x=0", "--y=0"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			opened := 0
			_, _, _ = captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, errors.New("synthetic session opener reached")
				}
			})
			if opened != 1 {
				t.Fatalf("valid 32-bit coordinate should reach session opener once, got %d", opened)
			}
		})
	}
}

// Raw operations are a defense-in-depth boundary: even direct dispatch must
// reject malformed local parameters before touching an accessibility backend.
func TestRawAccessibilityDispatchRejectsMalformedInputsBeforeBackend(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request rawInvocation
		message string
	}{
		{"scroll alignment", rawInvocation{op: "scroll", alignment: "bogus-alignment"}, "unknown alignment"},
		{"scroll point space", rawInvocation{op: "scroll-to-point", coord: "bogus-space"}, "unknown coordinate space"},
		{"position space", rawInvocation{op: "set-position", coord: "bogus-space"}, "unknown coordinate space"},
		{"extents space", rawInvocation{op: "set-extents", coord: "bogus-space"}, "unknown coordinate space"},
		{"malformed selections", rawInvocation{op: "set-document-text-selections", selectionsJSON: "{not json"}, "invalid --selections JSON"},
		{"unknown operation", rawInvocation{op: "unrecognized-op"}, "unknown raw op"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := invokeRawOp(context.Background(), perfuncted.AccessibilityBundle{}, accessibility.NodeID{}, tc.request)
			if value != nil || err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("malformed request returned value=%v err=%v (want %q)", value, err, tc.message)
			}
		})
	}
}

func TestAccessibilityRawMalformedRequestNeverOpensAuthorizationSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing operation", []string{"a11y", "raw", "--bus", "org.test.App", "--path", "/node", "--generation", "1"}},
		{"missing bus", []string{"a11y", "raw", "--op", "focus", "--path", "/node", "--generation", "1"}},
		{"missing path", []string{"a11y", "raw", "--op", "focus", "--bus", "org.test.App", "--generation", "1"}},
		{"missing generation", []string{"a11y", "raw", "--op", "focus", "--bus", "org.test.App", "--path", "/node"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := 0
			out, errOut, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, errors.New("unnecessary D-Bus authorization")
				}
			})
			if code == 0 || opened != 0 || strings.Contains(errOut, "unnecessary D-Bus") || out != "" {
				t.Fatalf("malformed request %v accessed desktop %d times: code=%d out=%q err=%q", tc.args, opened, code, out, errOut)
			}
		})
	}
}

func TestAccessibilityRawInvalidTypedOperationNeverAcquiresSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"unknown raw operation", []string{"--op", "not-an-operation"}},
		{"invalid scroll alignment", []string{"--op", "scroll", "--alignment", "wrong"}},
		{"invalid scroll coordinate", []string{"--op", "scroll-to-point", "--coordinate-space", "wrong"}},
		{"invalid position coordinate", []string{"--op", "set-position", "--coordinate-space", "wrong"}},
		{"invalid extents coordinate", []string{"--op", "set-extents", "--coordinate-space", "wrong"}},
		{"invalid document selections JSON", []string{"--op", "set-document-text-selections", "--selections", "{"}},
		{"nonzero index for first selected child", []string{"--op", "deselect-selected-child", "--index", "2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := 0
			args := append([]string{"a11y", "raw", "--bus", "org.example.App", "--path", "/node", "--generation", "1"}, tc.args...)
			out, errOut, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, errors.New("unexpected authorization")
				}
			})
			if opened != 0 || code == 0 || out != "" || strings.Contains(errOut, "unexpected authorization") {
				t.Fatalf("invalid typed op %v triggered %d sessions: code=%d stdout=%q stderr=%q", args, opened, code, out, errOut)
			}
		})
	}
}

func TestAccessibilityRawRequiresExplicitReplacementOperands(t *testing.T) {
	for _, tc := range []struct {
		op   string
		args []string
		want string
	}{
		{"set-value", nil, "set-value requires --value"},
		{"set-value", []string{"--value=NaN"}, "--value must be finite"},
		{"set-value", []string{"--value=+Inf"}, "--value must be finite"},
		{"set-text-contents", nil, "set-text-contents requires --text"},
	} {
		t.Run(tc.op+"/"+strings.Join(tc.args, ""), func(t *testing.T) {
			opened := 0
			args := append([]string{"a11y", "raw", "--op", tc.op, "--bus", "org.test", "--path", "/node", "--generation", "1", "--json"}, tc.args...)
			out, errOut, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opened++
					return nil, errors.New("unexpected authorization")
				}
			})
			if opened != 0 || code == 0 || out != "" || !strings.Contains(errOut, tc.want) {
				t.Fatalf("%v opened %d sessions: code=%d stdout=%q stderr=%q", args, opened, code, out, errOut)
			}
		})
	}
}

// Incomplete semantic requests must not initialize the AT-SPI desktop,
// especially when opening the session may trigger user authorization.
func TestAccessibilitySemanticCommandsRequireScopeBeforeOpeningSession(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"tree", []string{"a11y", "tree"}},
		{"find", []string{"a11y", "find", "--name", "Save"}},
		{"action", []string{"a11y", "action", "--role", "button", "press"}},
		{"focus", []string{"a11y", "focus", "--role", "textbox"}},
		{"text", []string{"a11y", "text", "--role", "entry", "confidential"}},
		{"empty app scope", []string{"a11y", "tree", "--app", "   "}},
		{"empty window scope", []string{"a11y", "focus", "--window", " "}},
		{"explicit zero PID", []string{"a11y", "find", "--pid", "0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			root := newRootCmd(func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					attempts++
					return nil, errors.New("unexpected accessibility session authorization")
				}
			})
			var out, errOut bytes.Buffer
			root.SetArgs(tc.args)
			root.SetOut(&out)
			root.SetErr(&errOut)
			err := root.ExecuteContext(context.Background())
			if err == nil || !strings.Contains(err.Error(), "explicit --app") {
				t.Fatalf("missing scope returned %v", err)
			}
			if attempts != 0 {
				t.Fatalf("scope-free request accessed desktop %d times", attempts)
			}
			if out.Len() != 0 {
				t.Fatalf("unscoped request produced output: %q", out.String())
			}
		})
	}
}

type cancelOnIdleEventSubscription struct {
	cliAccessibilityFake
	subscribed chan<- struct{}
}

// The provider accepts a live subscription but may emit no invalidation
// events. Cancellation must still end the public command immediately without
// waiting for a message or fabricating a successful stream completion.
func (p cancelOnIdleEventSubscription) Events(context.Context, accessibility.EventOptions) (<-chan accessibility.Event, error) {
	events := make(chan accessibility.Event)
	close(p.subscribed)
	return events, nil
}

func TestAccessibilityEventsCancelWhileSubscriptionIsIdle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	subscribed := make(chan struct{})
	provider := cancelOnIdleEventSubscription{subscribed: subscribed}
	command := accessibilityCmd(func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, provider), nil
	}, nil)
	command.SilenceErrors = true
	command.SilenceUsage = true
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetArgs([]string{"events"})
	result := make(chan error, 1)
	go func() { result <- command.ExecuteContext(ctx) }()
	<-subscribed
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled idle accessibility events returned %v, want cancellation", err)
	}
	if output.Len() != 0 {
		t.Fatalf("idle canceled stream emitted %q", output.String())
	}
}

func TestAccessibilityEventsStopWhenIdleReaderLeaves(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	subscribed := make(chan struct{})
	provider := cancelOnIdleEventSubscription{subscribed: subscribed}
	command := accessibilityCmd(func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, provider), nil
	}, nil)
	command.SilenceErrors = true
	command.SilenceUsage = true
	command.SetOut(writer)
	command.SetArgs([]string{"events"})
	result := make(chan error, 1)
	go func() { result <- command.ExecuteContext(ctx) }()
	select {
	case <-subscribed:
	case err := <-result:
		t.Fatalf("events stopped before subscription: %v", err)
	case <-ctx.Done():
		t.Fatal("events did not subscribe")
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, syscall.EPIPE) || ctx.Err() != nil {
		t.Fatalf("idle stream returned %v with caller context %v, want prompt broken pipe", err, ctx.Err())
	}
}

type failAccessibilityNthWrite struct {
	writes   int
	failAt   int
	err      error
	accepted bytes.Buffer
}

func (w *failAccessibilityNthWrite) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failAt {
		return 0, w.err
	}
	return w.accepted.Write(p)
}

// A partially delivered outline must not be acknowledged as complete. The
// first failed descendant write must stop recursion without leaking siblings
// or publishing the successful parent as an authoritative full tree.
func TestAccessibilityOutlineStopsOnNestedOutputFailure(t *testing.T) {
	sentinel := errors.New("synthetic output stream interrupted")
	root := accessibility.OutlineNode{Role: "application", Name: "Editor", Children: []accessibility.OutlineNode{
		{Role: "dialog", Name: "Preferences", Children: []accessibility.OutlineNode{{Role: "button", Name: "Save"}}},
		{Role: "entry", Name: "Private sibling"},
	}}
	for _, tc := range []struct {
		name        string
		failAt      int
		mustHave    []string
		mustNotHave []string
	}{
		{"first child", 2, []string{"Editor"}, []string{"Preferences", "Save", "Private sibling"}},
		{"grandchild", 3, []string{"Editor", "Preferences"}, []string{"Save", "Private sibling"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &failAccessibilityNthWrite{failAt: tc.failAt, err: sentinel}
			if err := accessibilityOutput(w, false, accessibility.Outline{Root: root}); !errors.Is(err, sentinel) {
				t.Fatalf("nested write failure suppressed: %v", err)
			}
			if w.writes != tc.failAt {
				t.Fatalf("wrote %d nodes after sink failure at %d", w.writes, tc.failAt)
			}
			for _, s := range tc.mustHave {
				if !strings.Contains(w.accepted.String(), s) {
					t.Fatalf("missing expected delivered parent %q: %q", s, w.accepted.String())
				}
			}
			for _, s := range tc.mustNotHave {
				if strings.Contains(w.accepted.String(), s) {
					t.Fatalf("undelivered private descendant %q emitted: %q", s, w.accepted.String())
				}
			}
		})
	}
}

// A semantic scope request must be rejected without querying providers even
// when called directly with an already-open session rather than through Cobra.
func TestAccessibilityOptionsRootRejectsMissingScopeBeforeBackend(t *testing.T) {
	_, err := (accessibilityCLIOptions{}).root(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "explicit --app") {
		t.Fatalf("missing scope returned %v", err)
	}
}

type rejectingAccessibilityWriter struct{ err error }

func (w rejectingAccessibilityWriter) Write([]byte) (int, error) { return 0, w.err }

// A failed output sink must interrupt every format, including nested outlines
// and action receipts; do not acknowledge success after partial serialization.
func TestAccessibilityOutputNeverAcknowledgesFailedSink(t *testing.T) {
	sentinel := errors.New("synthetic output transport disconnected")
	node := accessibility.Node{ID: accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/node", Generation: 7}, Role: "button", Name: "Save"}
	outline := accessibility.Outline{Root: accessibility.OutlineNode{ID: node.ID, Role: "application", Children: []accessibility.OutlineNode{{ID: node.ID, Role: "button", Name: "Save"}}}}
	for _, tc := range []struct {
		name  string
		value any
		json  bool
	}{
		{"applications", []accessibility.Application{{Node: node, PID: 42}}, false},
		{"node", node, false},
		{"nodes", []accessibility.Node{node, node}, false},
		{"snapshot", accessibility.Snapshot{Root: node, Nodes: []accessibility.Node{node}, Generation: 7}, false},
		{"outline", outline, false},
		{"partial outline", accessibility.Outline{Generation: 7, Truncated: true, Root: accessibility.OutlineNode{ID: node.ID, Role: "app"}}, false},
		{"action", accessibility.Action{Index: 4, Name: "press"}, false},
		{"receipt", accessibility.ActionReceipt{Node: node, Action: accessibility.Action{Index: 4, Name: "press"}}, false},
		{"fallback", struct{ Value int }{Value: 19}, false},
		{"JSON", node, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := accessibilityOutput(rejectingAccessibilityWriter{err: sentinel}, tc.json, tc.value)
			if !errors.Is(err, sentinel) {
				t.Fatalf("failed sink acknowledged: %v", err)
			}
		})
	}
}

func TestAccessibilitySessionOpenerPropagatesFailedAuthorization(t *testing.T) {
	denied := errors.New("synthetic inaccessible AT-SPI bus")
	opens := 0
	for _, tc := range []struct {
		name string
		open sessionOpener
		want string
	}{
		{"provider denied", func(context.Context) (*perfuncted.Session, error) { opens++; return nil, denied }, "denied"},
		{"nil session", func(context.Context) (*perfuncted.Session, error) { opens++; return nil, nil }, "capability unavailable"},
		{"session missing accessibility", func(context.Context) (*perfuncted.Session, error) {
			opens++
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil), nil
		}, "capability unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := openAccessibilitySession(context.Background(), tc.open)
			if session != nil || err == nil {
				t.Fatalf("denied session accepted: session=%v err=%v", session, err)
			}
			if tc.name == "provider denied" && !errors.Is(err, denied) {
				t.Fatalf("provider denial lost: %v", err)
			}
		})
	}
	if opens != 3 {
		t.Fatalf("expected exactly one open per scenario: %d", opens)
	}
}

type deniedAccessibilityReads struct {
	cliAccessibilityFake
	failure error
	calls   int
}

func (f *deniedAccessibilityReads) Applications(context.Context) ([]accessibility.Application, error) {
	f.calls++
	return nil, f.failure
}
func (f *deniedAccessibilityReads) FindApplication(context.Context, accessibility.ApplicationFilter) (accessibility.Application, error) {
	f.calls++
	return accessibility.Application{}, f.failure
}
func (f *deniedAccessibilityReads) Snapshot(context.Context, accessibility.NodeID, accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	f.calls++
	return accessibility.Snapshot{}, f.failure
}
func (f *deniedAccessibilityReads) Find(context.Context, accessibility.NodeID, accessibility.Query, accessibility.SnapshotOptions) ([]accessibility.Node, error) {
	f.calls++
	return nil, f.failure
}
func (f *deniedAccessibilityReads) Focused(context.Context, accessibility.SnapshotOptions) (accessibility.Node, error) {
	f.calls++
	return accessibility.Node{}, f.failure
}
func (f *deniedAccessibilityReads) AtPoint(context.Context, int, int) (accessibility.Node, error) {
	f.calls++
	return accessibility.Node{}, f.failure
}
func (f *deniedAccessibilityReads) Events(context.Context, accessibility.EventOptions) (<-chan accessibility.Event, error) {
	f.calls++
	return nil, f.failure
}

// Provider failures must never be mistaken for an empty tree or a negative
// query result. Every read command stops at the first failed provider call.
func TestAccessibilityReadCommandsReturnProviderFailuresWithoutResults(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"apps", []string{"a11y", "apps"}},
		{"tree application resolution", []string{"a11y", "tree", "--app", "Editor"}},
		{"find application resolution", []string{"a11y", "find", "--app", "Editor", "--role", "button"}},
		{"focused", []string{"a11y", "focused"}},
		{"at point", []string{"a11y", "at-point", "--x=10", "--y=20"}},
		{"events", []string{"a11y", "events"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &deniedAccessibilityReads{failure: errors.New("synthetic inaccessible provider")}
			opens := 0
			stdout, stderr, exit := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, f), nil
				}
			})
			if exit == 0 || stdout != "" || !strings.Contains(stderr, f.failure.Error()) || opens != 1 || f.calls != 1 {
				t.Fatalf("provider failure swallowed args=%v exit=%d stdout=%q stderr=%q opens=%d provider_calls=%d", tc.args, exit, stdout, stderr, opens, f.calls)
			}
		})
	}
}

type recordingATSPIMutations struct {
	cliAutomationFake
	calls   []string
	failure error
}

func (b *recordingATSPIMutations) ScrollToPoint(_ context.Context, _ accessibility.NodeID, coord accessibility.CoordType, x, y int) error {
	b.calls = append(b.calls, fmt.Sprintf("scroll-point:%d:%d:%d", coord, x, y))
	return b.failure
}
func (b *recordingATSPIMutations) SetPosition(_ context.Context, _ accessibility.NodeID, x, y int, coord accessibility.CoordType) error {
	b.calls = append(b.calls, fmt.Sprintf("position:%d:%d:%d", coord, x, y))
	return b.failure
}
func (b *recordingATSPIMutations) SetSize(_ context.Context, _ accessibility.NodeID, w, h int) error {
	b.calls = append(b.calls, fmt.Sprintf("size:%d:%d", w, h))
	return b.failure
}
func (b *recordingATSPIMutations) SetExtents(_ context.Context, _ accessibility.NodeID, x, y, w, h int, coord accessibility.CoordType) error {
	b.calls = append(b.calls, fmt.Sprintf("extents:%d:%d:%d:%d:%d", coord, x, y, w, h))
	return b.failure
}
func (b *recordingATSPIMutations) InsertText(_ context.Context, _ accessibility.NodeID, offset int32, value string) error {
	b.calls = append(b.calls, fmt.Sprintf("insert:%d:%s", offset, value))
	return b.failure
}
func (b *recordingATSPIMutations) DeleteText(_ context.Context, _ accessibility.NodeID, start, end int32) error {
	b.calls = append(b.calls, fmt.Sprintf("delete:%d:%d", start, end))
	return b.failure
}
func (b *recordingATSPIMutations) CopyText(_ context.Context, _ accessibility.NodeID, start, end int32) error {
	b.calls = append(b.calls, fmt.Sprintf("copy:%d:%d", start, end))
	return b.failure
}
func (b *recordingATSPIMutations) CutText(_ context.Context, _ accessibility.NodeID, start, end int32) error {
	b.calls = append(b.calls, fmt.Sprintf("cut:%d:%d", start, end))
	return b.failure
}
func (b *recordingATSPIMutations) PasteText(_ context.Context, _ accessibility.NodeID, position int32) error {
	b.calls = append(b.calls, fmt.Sprintf("paste:%d", position))
	return b.failure
}
func (b *recordingATSPIMutations) SetCaretOffset(_ context.Context, _ accessibility.NodeID, offset int32) error {
	b.calls = append(b.calls, fmt.Sprintf("caret:%d", offset))
	return b.failure
}
func (b *recordingATSPIMutations) SetTextSelections(_ context.Context, _ accessibility.NodeID, selections []accessibility.DocumentTextSelection) error {
	b.calls = append(b.calls, fmt.Sprintf("selection-count:%d", len(selections)))
	return b.failure
}
func (b *recordingATSPIMutations) DeselectChild(_ context.Context, _ accessibility.NodeID, index int32) error {
	b.calls = append(b.calls, fmt.Sprintf("deselect-child:%d", index))
	return b.failure
}
func (b *recordingATSPIMutations) DeselectSelectedChild(_ context.Context, _ accessibility.NodeID) error {
	b.calls = append(b.calls, "deselect-selected-child")
	return b.failure
}

func TestAccessibilityRawCLIRoutesEveryRemainingMutationToCorrectBackendMethod(t *testing.T) {
	base := []string{"a11y", "raw", "--bus", "org.test.App", "--path", "/node", "--generation", "1"}
	cases := []struct {
		name, op string
		args     []string
		want     string
	}{
		{"scroll point in window coordinates", "scroll-to-point", []string{"--coordinate-space", "window", "--x", "123", "--y", "456"}, "scroll-point:1:123:456"},
		{"scroll point in screen coordinates", "scroll-to-point", []string{"--coordinate-space", "screen", "--x", "13", "--y", "25"}, "scroll-point:0:13:25"},
		{"position in parent coordinates", "set-position", []string{"--coordinate-space", "parent", "--x", "9", "--y", "7"}, "position:2:9:7"},
		{"size", "set-size", []string{"--width", "111", "--height", "222"}, "size:111:222"},
		{"extents", "set-extents", []string{"--coordinate-space", "window", "--x", "1", "--y", "2", "--width", "3", "--height", "4"}, "extents:1:1:2:3:4"},
		{"insert range-text overrides text", "insert-text", []string{"--offset", "6", "--text", "ignored", "--range-text", "actual"}, "insert:6:actual"},
		{"insert text fallback", "insert-text", []string{"--offset", "7", "--text", "fallback"}, "insert:7:fallback"},
		{"delete", "delete-text", []string{"--start", "2", "--end", "8"}, "delete:2:8"},
		{"copy", "copy-text", []string{"--start", "5", "--end", "15"}, "copy:5:15"},
		{"cut", "cut-text", []string{"--start", "9", "--end", "19"}, "cut:9:19"},
		{"paste", "paste-text", []string{"--position", "22"}, "paste:22"},
		{"caret", "set-caret", []string{"--offset", "18"}, "caret:18"},
		{"document selection with one valid text range", "set-document-text-selections", []string{"--selections", `[{"startObject":{"busName":"org.test.App","objectPath":"/entry","generation":1},"startOffset":1,"endObject":{"busName":"org.test.App","objectPath":"/entry","generation":1},"endOffset":4}]`}, "selection-count:1"},
		{"deselect child", "deselect-child", []string{"--index", "7"}, "deselect-child:7"},
		{"deselect selected child", "deselect-selected-child", nil, "deselect-selected-child"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &recordingATSPIMutations{}
			args := append(append(append([]string{}, base...), "--op", tc.op), tc.args...)
			out, errOut, exit := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
				}
			})
			if exit != 0 || strings.TrimSpace(out) != "ok" || errOut != "" {
				t.Fatalf("raw %v exit=%d stdout=%q stderr=%q", args, exit, out, errOut)
			}
			if len(backend.calls) != 1 || backend.calls[0] != tc.want {
				t.Fatalf("raw %s dispatched %v, want %s", tc.name, backend.calls, tc.want)
			}
		})
	}
}
func TestAccessibilityRawCLIRejectsUnknownOrMalformedTypedParameters(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"unknown op", []string{"--op", "nonexistent"}, "unknown raw op"},
		{"bad coordinate type", []string{"--op", "scroll-to-point", "--coordinate-space", "planet"}, "unknown coordinate space"},
		{"bad position coordinate", []string{"--op", "set-position", "--coordinate-space", "planet"}, "unknown coordinate space"},
		{"bad extents coordinate", []string{"--op", "set-extents", "--coordinate-space", "planet"}, "unknown coordinate space"},
		{"bad scroll alignment", []string{"--op", "scroll", "--alignment", "invalid"}, "unknown alignment"},
		{"bad JSON selection", []string{"--op", "set-document-text-selections", "--selections", "{"}, "invalid --selections JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"a11y", "raw", "--bus", "org.test.App", "--path", "/node", "--generation", "1"}, tc.args...)
			out, errOut, code := captureRunIO(t, args, openCLIWithAutomation)
			if code == 0 || out != "" || !strings.Contains(errOut, tc.want) {
				t.Fatalf("raw %v code=%d stdout=%q stderr=%q", args, code, out, errOut)
			}
		})
	}
}

type atspiFailWriter struct{ err error }

func (w atspiFailWriter) Write([]byte) (int, error) { return 0, w.err }
func TestAccessibilityHumanAndJSONOutputPropagateWriterFailures(t *testing.T) {
	failure := errors.New("synthetic output stream closed")
	id := accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/node", Generation: 9}
	types := []any{
		[]accessibility.Application{{Node: accessibility.Node{ID: id, Name: "Editor", Role: "application"}}},
		accessibility.Node{ID: id, Name: "Editor", Role: "entry"},
		[]accessibility.Node{{ID: id, Name: "Editor", Role: "entry"}},
		accessibility.Snapshot{Root: accessibility.Node{ID: id}, Generation: 9},
		accessibility.Outline{Generation: 9, Truncated: true},
		accessibility.Action{Index: 3, Name: "activate"},
		accessibility.ActionReceipt{Node: accessibility.Node{ID: id}, Generation: 9},
		"default response",
	}
	for i, value := range types {
		t.Run(fmt.Sprintf("type-%d", i), func(t *testing.T) {
			if err := accessibilityOutput(atspiFailWriter{err: failure}, false, value); !errors.Is(err, failure) {
				t.Fatalf("human output dropped writer failure for %T: %v", value, err)
			}
			if err := accessibilityOutput(atspiFailWriter{err: failure}, true, value); !errors.Is(err, failure) {
				t.Fatalf("JSON output dropped writer failure for %T: %v", value, err)
			}
			var buf bytes.Buffer
			if err := accessibilityOutput(&buf, false, value); err != nil {
				t.Fatalf("human output of %T failed: %v", value, err)
			}
			if buf.Len() == 0 && i != 0 {
				t.Fatalf("human output of %T silently empty", value)
			}
		})
	}
}

type resolvedAccessibilityFailureBackend struct {
	cliAutomationFake
	failure   error
	resolves  int
	snapshots int
	finds     int
}

func (f *resolvedAccessibilityFailureBackend) FindApplication(_ context.Context, _ accessibility.ApplicationFilter) (accessibility.Application, error) {
	f.resolves++
	return accessibility.Application{Node: accessibility.Node{ID: accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/app", Generation: 1}, Name: "Editor", Role: "application"}, PID: 42}, nil
}
func (f *resolvedAccessibilityFailureBackend) Snapshot(_ context.Context, _ accessibility.NodeID, _ accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	f.snapshots++
	return accessibility.Snapshot{}, f.failure
}
func (f *resolvedAccessibilityFailureBackend) Find(_ context.Context, _ accessibility.NodeID, _ accessibility.Query, _ accessibility.SnapshotOptions) ([]accessibility.Node, error) {
	f.finds++
	return nil, f.failure
}

// Resolving the requested app is not proof that its contents are readable.
// A failed follow-on read must not serialize a partial tree, match list, or
// acknowledge a semantic operation that has never observed a target.
func TestAccessibilityResolvedScopeProviderFailuresDoNotPublishResults(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		args                     []string
		wantSnapshots, wantFinds int
	}{
		{"tree snapshot", []string{"a11y", "tree", "--app", "Editor"}, 1, 0},
		{"tree JSON snapshot", []string{"a11y", "tree", "--app", "Editor", "--json"}, 1, 0},
		{"find semantic query", []string{"a11y", "find", "--app", "Editor", "--role", "button"}, 1, 0},
		{"find JSON query", []string{"a11y", "find", "--app", "Editor", "--role", "button", "--json"}, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &resolvedAccessibilityFailureBackend{failure: errors.New("synthetic provider snapshot unavailable")}
			opens := 0
			stdout, stderr, exit := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, f), nil
				}
			})
			if exit == 0 || stdout != "" || !strings.Contains(stderr, f.failure.Error()) || opens != 1 || f.resolves != 1 || f.snapshots != tc.wantSnapshots || f.finds != tc.wantFinds {
				t.Fatalf("unavailable resolved tree/query args=%v exit=%d out=%q err=%q opens=%d resolves=%d snapshots=%d finds=%d", tc.args, exit, stdout, stderr, opens, f.resolves, f.snapshots, f.finds)
			}
		})
	}
}

func TestAccessibilityFindIncompleteExplainsHowToInspectTheScope(t *testing.T) {
	backend := &resolvedAccessibilityFailureBackend{failure: accessibility.ErrIncompleteSnapshot}
	stdout, stderr, exit := captureRunIO(t, []string{"a11y", "find", "--app", "Editor", "--json"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
		}
	})
	if exit == 0 || stdout != "" || !strings.Contains(stderr, "pf a11y tree --json with the same scope") {
		t.Fatalf("find exit=%d, stdout=%q, stderr=%q", exit, stdout, stderr)
	}
}

type verifyingScrollAlignment struct {
	cliAutomationFake
	calls []accessibility.ScrollType
}

//nolint:unparam // Synthetic fixture preserves the interface/argument contract.
func (b *verifyingScrollAlignment) ScrollTo(_ context.Context, _ accessibility.NodeID, align accessibility.ScrollType) error {
	b.calls = append(b.calls, align)
	return nil
}

// Every documented alignment must retain its exact AT-SPI numeric meaning
// through local CLI decoding, session dispatch and the backend interface.
func TestAccessibilityRawCLIAlignmentMatrixDispatchesExactEnum(t *testing.T) {
	cases := []struct {
		name string
		want accessibility.ScrollType
	}{
		{"top-left", accessibility.ScrollTopLeft},
		{"bottom-right", accessibility.ScrollBottomRight},
		{"top-edge", accessibility.ScrollTopEdge},
		{"bottom-edge", accessibility.ScrollBottomEdge},
		{"left-edge", accessibility.ScrollLeftEdge},
		{"right-edge", accessibility.ScrollRightEdge},
		{"anywhere", accessibility.ScrollAnyWhere},
		{"any-where", accessibility.ScrollAnyWhere},
		{" RIGHT-EDGE ", accessibility.ScrollRightEdge},
	}
	for _, tc := range cases {
		t.Run(strings.TrimSpace(tc.name), func(t *testing.T) {
			backend := &verifyingScrollAlignment{}
			opens := 0
			args := []string{"a11y", "raw", "--bus", "org.test.App", "--path", "/node", "--generation", "1", "--op", "scroll", "--alignment", tc.name}
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
				}
			})
			if code != 0 || stderr != "" || strings.TrimSpace(out) != "ok" {
				t.Fatalf("raw scroll %s code=%d out=%q stderr=%q", tc.name, code, out, stderr)
			}
			if opens != 1 || len(backend.calls) != 1 || backend.calls[0] != tc.want {
				t.Fatalf("alignment %q calls=%v opens=%d want %s", tc.name, backend.calls, opens, fmt.Sprint(tc.want))
			}
		})
	}
}

type semanticMutationRejectionProvider struct {
	cliAutomationFake
	failure    error
	focused    int
	textWrites int
}

func (b *semanticMutationRejectionProvider) GrabFocus(context.Context, accessibility.NodeID) error {
	b.focused++
	return b.failure
}
func (b *semanticMutationRejectionProvider) SetTextContents(context.Context, accessibility.NodeID, string) error {
	b.textWrites++
	return b.failure
}

// Having selected an accessible node does not prove that the mutation was
// accepted by its provider; never print success after a rejected operation.
func TestAccessibilitySemanticFocusAndTextPreserveMutationRejection(t *testing.T) {
	denied := errors.New("synthetic AT-SPI mutation rejected")
	for _, tc := range []struct {
		name                string
		args                []string
		wantFocus, wantText int
	}{
		{name: "focus refused", args: []string{"a11y", "focus", "--app", "Test", "--role", "button"}, wantFocus: 1},
		{name: "text refused", args: []string{"a11y", "text", "--app", "Test", "--role", "entry", "secret"}, wantText: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &semanticMutationRejectionProvider{failure: denied}
			opens := 0
			out, errOut, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
				}
			})
			if code == 0 || out != "" || !strings.Contains(errOut, denied.Error()) || opens != 1 || backend.focused != tc.wantFocus || backend.textWrites != tc.wantText {
				t.Fatalf("rejected mutation: code=%d out=%q err=%q opens=%d focus=%d text=%d", code, out, errOut, opens, backend.focused, backend.textWrites)
			}
		})
	}
}

type syntheticSemanticRootFailure struct {
	cliAutomationFake
	failure error
}

//nolint:unparam // This synthetic provider always denies scope resolution and intentionally returns no application.
func (s syntheticSemanticRootFailure) FindApplication(context.Context, accessibility.ApplicationFilter) (accessibility.Application, error) {
	return accessibility.Application{}, s.failure
}

// Semantic mutations must fail before resolving or changing an element if
// application scope cannot be authenticated by the accessibility provider.
func TestAccessibilitySemanticMutationsRejectFailedScopeResolution(t *testing.T) {
	denied := errors.New("synthetic application scope unavailable")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "action", args: []string{"a11y", "action", "--app", "Test", "--role", "button"}},
		{name: "focus", args: []string{"a11y", "focus", "--app", "Test", "--role", "button"}},
		{name: "text", args: []string{"a11y", "text", "--app", "Test", "--role", "entry", "secret"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			stdout, stderr, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, syntheticSemanticRootFailure{failure: denied}), nil
				}
			})
			if code == 0 || stdout != "" || !strings.Contains(stderr, denied.Error()) || opens != 1 {
				t.Fatalf("semantic mutation accepted invalid scope: code=%d stdout=%q stderr=%q opens=%d", code, stdout, stderr, opens)
			}
		})
	}
}

type cliWaitAccessibilityFake struct{ cliAutomationFake }

func (cliWaitAccessibilityFake) FindApplicationFresh(context.Context, accessibility.ApplicationFilter) (accessibility.Application, error) {
	return accessibility.Application{Node: accessibility.Node{
		ID: accessibility.NodeID{BusName: "org.test.App", ObjectPath: "/app", Generation: 1}, Name: "Test App", Role: "application",
	}, PID: 123}, nil
}

func (cliWaitAccessibilityFake) Events(context.Context, accessibility.EventOptions) (<-chan accessibility.Event, error) {
	return make(chan accessibility.Event), nil
}

func TestAccessibilityWaitCLIRejectsInvalidTimeoutBeforeOpeningSession(t *testing.T) {
	opened := 0
	factory := func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			opened++
			return nil, nil
		}
	}
	for _, args := range [][]string{
		{"a11y", "wait", "--app", "Test", "--role", "button", "--name", "Save", "--timeout", "0s"},
		{"a11y", "wait", "--app", "Test", "--until", "made-up", "--timeout", "1s"},
		{"a11y", "wait", "--app", "Test", "--timeout", "1s", "--poll", "-1ms"},
		{"a11y", "wait", "--app", "Test", "--until", "hidden", "--timeout", "1s", "--visible-only"},
		{"a11y", "wait", "--app", "Test", "--until", "absent", "--timeout", "1s", "--visible-only"},
	} {
		_, stderr, code := captureRunIO(t, args, factory)
		if code == 0 || stderr == "" {
			t.Errorf("invalid wait arguments %v: code=%d stderr=%q", args, code, stderr)
		}
	}
	if opened != 0 {
		t.Fatalf("preflight failures opened %d desktop sessions", opened)
	}
}

func TestAccessibilityWaitCLIValueAtMaxRequiresNumericControl(t *testing.T) {
	stdout, stderr, code := captureRunIO(t,
		[]string{"a11y", "wait", "--app", "Test", "--role", "button", "--until", "value-at-max", "--timeout", "1s", "--json"},
		func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliWaitAccessibilityFake{}), nil
			}
		},
	)
	if code == 0 || stdout != "" || !strings.Contains(stderr, "no readable numeric value") {
		t.Fatalf("wait command code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
}

func TestAccessibilityWaitCLIJSONUsesScopedFreshWait(t *testing.T) {
	open := func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliWaitAccessibilityFake{}), nil
	}
	stdout, stderr, code := captureRunIO(t,
		[]string{"a11y", "wait", "--app", "Test", "--pid", "123", "--role", "button", "--name", "Save", "--until", "present", "--json"},
		func(*cliConfig) sessionOpener { return open },
	)
	if code != 0 || stderr != "" {
		t.Fatalf("wait command code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var result accessibilityWaitCLIResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("wait JSON %q: %v", stdout, err)
	}
	if !result.Satisfied || result.State != perfuncted.AccessibilityWaitPresent || result.Node == nil || result.Node.Name != "Save" || result.Evidence.Evaluations != 1 {
		t.Fatalf("wait JSON result = %+v", result)
	}
}

func TestRunAccessibilityWait(t *testing.T) {
	const save = "a11y wait --app 'Test App' --pid 123 --role button --name Save --timeout 1s --json"
	for _, tc := range []struct {
		name, script string
		want         []perfuncted.AccessibilityWaitState
	}{
		{
			name:   "waits share the script session",
			script: save + "\na11y wait --app Test --role entry --name Missing --until absent --timeout 1s --json\n",
			want:   []perfuncted.AccessibilityWaitState{perfuncted.AccessibilityWaitPresent, perfuncted.AccessibilityWaitAbsent},
		},
		{
			name:   "timeout stops the script",
			script: "a11y wait --app Test --role entry --name Missing --timeout 10ms --json\n" + save + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			out, stderr, code := captureRunIOWithStdin(t, tc.script, []string{"run", "-"}, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliWaitAccessibilityFake{}), nil
				}
			})
			if opens != 1 {
				t.Fatalf("opened %d sessions, want one", opens)
			}
			if tc.want == nil {
				if code == 0 || out != "" || !strings.Contains(stderr, "script line 1: ") || !strings.Contains(stderr, "deadline exceeded") {
					t.Fatalf("timeout: code=%d stdout=%q stderr=%q", code, out, stderr)
				}
				return
			}
			if code != 0 || stderr != "" {
				t.Fatalf("script: code=%d stdout=%q stderr=%q", code, out, stderr)
			}
			results := json.NewDecoder(strings.NewReader(out))
			for _, state := range tc.want {
				var result accessibilityWaitCLIResult
				if err := results.Decode(&result); err != nil || !result.Satisfied || result.State != state {
					t.Fatalf("wait for %s: result=%+v err=%v", state, result, err)
				}
			}
			if err := results.Decode(new(accessibilityWaitCLIResult)); err != io.EOF {
				t.Fatalf("unexpected extra output: %q", out)
			}
		})
	}
}

func TestRunAccessibilityAction(t *testing.T) {
	const action = "a11y action --app Test --role button --name Save --json"
	for _, tc := range []struct {
		name, flags, status, wantError string
		checkOnly                      bool
		wantCalls                      int
	}{
		{name: "verify and continue", flags: " --expect-text Saved", status: "verified", wantCalls: 2},
		{name: "stop after unverified dispatch", flags: " --expect-text Missing --timeout 10ms", status: "verification-timeout", wantError: "script line 1:", wantCalls: 1},
		{name: "check without dispatch", flags: " --expect-state changed", checkOnly: true},
		{name: "check rejects conflicting expectations", flags: " --expect-state changed --expect-text Saved", checkOnly: true, wantError: "choose only one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			backend := &cliVerifiedActionFake{mutateState: true}
			args := []string{"run", "-"}
			if tc.checkOnly {
				args = append(args, "--check")
			}
			script := action + tc.flags + "\n" + action + "\n"
			out, stderr, code := captureRunIOWithStdin(t, script, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
				}
			})
			if (code == 0) != (tc.wantError == "") || !strings.Contains(stderr, tc.wantError) {
				t.Fatalf("exit %d, stdout=%q, stderr=%q", code, out, stderr)
			}
			if tc.checkOnly {
				if opens != 0 || backend.actionCalls != 0 || out != "" {
					t.Fatalf("check opened %d sessions, made %d calls and printed %q", opens, backend.actionCalls, out)
				}
				return
			}
			if opens != 1 || backend.actionCalls != tc.wantCalls {
				t.Fatalf("opened %d sessions and made %d calls, want one session and %d calls", opens, backend.actionCalls, tc.wantCalls)
			}
			var result accessibilityActionCLIResult
			err := json.NewDecoder(strings.NewReader(out)).Decode(&result)
			if err != nil || result.Status != tc.status || result.Receipt.Dispatch != accessibility.DispatchAccepted {
				t.Fatalf("action result=%+v, decode error=%v", result, err)
			}
		})
	}
}

func TestAccessibilityWaitCommandAppearsInHelp(t *testing.T) {
	root := newRootCmd(func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) { return nil, nil }
	})
	command := findCommandPath(root, "a11y", "wait")
	if command == nil {
		t.Fatal("missing pf a11y wait")
	}
	if !strings.Contains(command.Long, "fresh complete snapshots") || command.Flags().Lookup("timeout") == nil || command.Flags().Lookup("until") == nil {
		t.Fatalf("wait command contract incomplete: long=%q flags=%v", command.Long, command.Flags().FlagUsages())
	}
}

type cliSemanticActionFake struct {
	cliWaitAccessibilityFake
	clicks, fills int
	value         string
}

func (f *cliSemanticActionFake) InvokeDefaultAction(context.Context, accessibility.NodeID) (accessibility.Action, error) {
	f.clicks++
	return accessibility.Action{Index: 0, Name: "default"}, nil
}
func (f *cliSemanticActionFake) SetTextContents(_ context.Context, _ accessibility.NodeID, value string) error {
	f.fills++
	f.value = value
	return nil
}

func TestAccessibilityReplacementStdin(t *testing.T) {
	for _, op := range []string{"text", "fill"} {
		t.Run(op, func(t *testing.T) {
			fake := &cliSemanticActionFake{}
			open := func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
				}
			}
			args := []string{"a11y", op, "--app", "Test", "--name", "Name", "--stdin"}
			const input = "--literal {a}\n東京\n\n"
			_, stderr, code := captureRunIOWithStdin(t, input, args, open)
			if code != 0 || fake.fills != 1 || fake.value != input {
				t.Fatalf("code=%d err=%q fills=%d value=%q", code, stderr, fake.fills, fake.value)
			}
			_, _, code = captureRunIOWithStdin(t, input, append(args, "extra"), open)
			if code == 0 || fake.fills != 1 {
				t.Fatal("accepted both an argument and stdin")
			}
		})
	}
}

func TestAccessibilityCanonicalSemanticActions(t *testing.T) {
	for _, tc := range []struct {
		args          []string
		clicks, fills int
		value         string
	}{
		{[]string{"a11y", "click", "--app", "Test", "--name", "Save", "--json"}, 1, 0, ""},
		{[]string{"a11y", "click", "--app", "Test", "--name-exact", "Save", "--role-exact", "button", "--json"}, 1, 0, ""},
		{[]string{"a11y", "fill", "--app", "Test", "--name", "Name", "example", "--json"}, 0, 1, "example"},
		{[]string{"a11y", "fill", "--app", "Test", "--name", "Name", "", "--json"}, 0, 1, ""},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			fake := &cliSemanticActionFake{}
			out, stderr, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
				}
			})
			var result accessibilityActionCLIResult
			if code != 0 || json.Unmarshal([]byte(out), &result) != nil || result.Receipt.Dispatch != accessibility.DispatchAccepted || fake.clicks != tc.clicks || fake.fills != tc.fills || fake.value != tc.value {
				t.Fatalf("code=%d out=%q err=%q clicks=%d fills=%d value=%q", code, out, stderr, fake.clicks, fake.fills, fake.value)
			}
		})
	}
}

type implicitClickFixture struct {
	cliFillVerificationFake
	afterSnapshot  func()
	beforeDispatch func()
	ambiguous      bool
}

func (f *implicitClickFixture) Snapshot(ctx context.Context, root accessibility.NodeID, opts accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	snapshot, err := f.cliSemanticActionFake.Snapshot(ctx, root, opts)
	if f.ambiguous {
		duplicate := snapshot.Nodes[1]
		duplicate.ID.ObjectPath = "/other-save"
		snapshot.Nodes = append(snapshot.Nodes, duplicate)
	}
	if f.afterSnapshot != nil {
		f.afterSnapshot()
	}
	return snapshot, err
}

func (f *implicitClickFixture) InvokeDefaultAction(ctx context.Context, id accessibility.NodeID) (accessibility.Action, error) {
	if f.beforeDispatch != nil {
		f.beforeDispatch()
	}
	if verify := contextutil.DefaultActionVerifier(ctx); verify != nil {
		if err := verify(ctx); err != nil {
			return accessibility.Action{}, &accessibility.ActionInvocationError{Dispatch: accessibility.DispatchNotSent, Err: err}
		}
	}
	return f.cliSemanticActionFake.InvokeDefaultAction(ctx, id)
}

func TestAccessibilityExactClickDefaultsToGuardedActiveWindow(t *testing.T) {
	for _, tc := range []struct {
		name, wantError    string
		moveAfterSnapshot  bool
		moveBeforeDispatch bool
		ambiguous          bool
	}{
		{name: "unique"},
		{name: "ambiguous", ambiguous: true, wantError: "ambiguous match"},
		{name: "focus moved after observation", moveAfterSnapshot: true, wantError: "window is no longer active"},
		{name: "focus moved during action metadata", moveBeforeDispatch: true, wantError: "window is no longer active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := window.Info{NativeID: "managed-id", Title: "Editor", PID: 123, Active: true}
			manager := &pftest.Manager{Lists: [][]window.Info{{initial}}}
			moveFocus := func() { manager.Lists[0][0].Active = false }
			fake := &implicitClickFixture{ambiguous: tc.ambiguous}
			if tc.moveAfterSnapshot {
				fake.afterSnapshot = moveFocus
			}
			if tc.moveBeforeDispatch {
				fake.beforeDispatch = moveFocus
			}
			args := []string{"a11y", "click", "--name-exact", "Save", "--json"}
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(ctx context.Context) (*perfuncted.Session, error) {
					if !contextutil.NoninteractiveStartup(ctx) {
						t.Error("implicit scope allowed interactive startup")
					}
					return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, fake), nil
				}
			})
			if tc.wantError == "" {
				if code != 0 || fake.clicks != 1 {
					t.Fatalf("code=%d out=%q stderr=%q clicks=%d", code, out, stderr, fake.clicks)
				}
			} else if code == 0 || fake.clicks != 0 || !strings.Contains(stderr, tc.wantError) {
				t.Fatalf("code=%d out=%q stderr=%q clicks=%d, want %q", code, out, stderr, fake.clicks, tc.wantError)
			}
			if tc.moveBeforeDispatch {
				var result accessibilityActionCLIResult
				if err := json.Unmarshal([]byte(out), &result); err != nil || result.Receipt.Dispatch != accessibility.DispatchNotSent {
					t.Fatalf("late focus loss receipt = %q err=%v", out, err)
				}
			}
		})
	}
}

func TestScriptAccessibilityClickKeepsWindowScope(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		active       bool
		wantClicks   int
	}{
		{name: "selected window", prefix: "window select title=Editor\n", wantClicks: 1},
		{name: "active window", active: true, wantClicks: 1},
		{name: "no active window"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := window.Info{NativeID: "managed-id", Title: "Editor", PID: 123, Active: tc.active}
			manager := &pftest.Manager{Lists: [][]window.Info{{info}}}
			fake := &implicitClickFixture{}
			script := tc.prefix + "a11y click --name-exact Save --json\n"
			_, stderr, code := captureRunIOWithStdin(t, script, []string{"run", "-"}, func(*cliConfig) sessionOpener {
				return func(ctx context.Context) (*perfuncted.Session, error) {
					if contextutil.NoninteractiveStartup(ctx) != (tc.prefix == "") {
						t.Error("unexpected startup restriction for click scope")
					}
					return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, fake), nil
				}
			})
			if (code == 0) != (tc.wantClicks > 0) || fake.clicks != tc.wantClicks {
				t.Fatalf("code=%d clicks=%d stderr=%q", code, fake.clicks, stderr)
			}
		})
	}
}

type cliFillVerificationFake struct {
	cliSemanticActionFake
	textAfter  string
	interfaces []string
	replace    bool
	textError  bool
	observed   bool
	stream     chan accessibility.Event
}

func (f *cliFillVerificationFake) Snapshot(ctx context.Context, root accessibility.NodeID, opts accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	result, err := f.cliSemanticActionFake.Snapshot(ctx, root, opts)
	entry := &result.Nodes[2]
	entry.Interfaces = f.interfaces
	if entry.Interfaces == nil {
		entry.Interfaces = []string{"org.a11y.atspi.Text", "org.a11y.atspi.EditableText"}
	}
	entry.ID.Incarnation = 1
	if f.fills == 0 {
		return result, err
	}
	entry.Text = f.textAfter
	f.observed = true
	// The requested value can also be present on an unrelated node.
	result.Nodes[1].Text = f.value
	if f.replace {
		entry.ID.Incarnation++
	}
	if f.textError {
		entry.Warnings = []string{"org.a11y.atspi.Text: provider text unavailable"}
		result.Warnings = entry.Warnings
		result.ProviderErrors = 1
	}
	return result, err
}

func (f *cliFillVerificationFake) Events(_ context.Context, opts accessibility.EventOptions) (<-chan accessibility.Event, error) {
	stream := make(chan accessibility.Event, 1)
	if opts.RequireSemanticCoverage {
		f.stream = stream
	}
	return stream, nil
}

func (f *cliFillVerificationFake) ResolveWindowFresh(ctx context.Context, target accessibility.WindowTarget) (accessibility.WindowScope, error) {
	return f.ResolveWindow(ctx, target)
}

func TestAccessibilitySemanticReplacementRejectsMissingEditableTextInterface(t *testing.T) {
	for _, tc := range []struct {
		name, iface string
		command     []string
	}{
		{"text on text-only control", "org.a11y.atspi.Text", []string{"text"}},
		{"fill on text-only control", "org.a11y.atspi.Text", []string{"fill"}},
		{"verified fill on text-only control", "org.a11y.atspi.Text", []string{"fill", "--verify"}},
		{"verified fill without readable text", "org.a11y.atspi.Component", []string{"fill", "--verify"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &cliFillVerificationFake{interfaces: []string{tc.iface}}
			args := append([]string{"a11y"}, tc.command...)
			args = append(args, "--app", "Test", "--name", "Name", "--json", "example")
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
				}
			})
			if code == 0 || fake.fills != 0 || !strings.Contains(stderr, "target does not advertise AT-SPI EditableText") {
				t.Fatalf("exit=%d stdout=%q stderr=%q fills=%d", code, out, stderr, fake.fills)
			}
			if tc.command[0] == "fill" {
				var result accessibilityActionCLIResult
				if err := json.Unmarshal([]byte(out), &result); err != nil || result.Receipt.Dispatch != accessibility.DispatchNotSent {
					t.Fatalf("unsupported fill result: %q (%v)", out, err)
				}
			} else if out != "" {
				t.Fatalf("unsupported text replacement returned %q", out)
			}
		})
	}
}

type cliFillLookupManager struct {
	*pftest.Manager
	removeTarget func()
}

func (m cliFillLookupManager) InfoByID(ctx context.Context, id string) (window.Info, error) {
	m.removeTarget()
	return m.Manager.InfoByID(ctx, id)
}

func TestAccessibilityFillRejectsInvalidationDuringFinalWindowLookup(t *testing.T) {
	t.Run("snapshot", func(t *testing.T) { checkFillInvalidation(t, false) })
	t.Run("original control", func(t *testing.T) { checkFillInvalidation(t, true) })
}

func checkFillInvalidation(t *testing.T, scoped bool) {
	synctest.Test(t, func(t *testing.T) {
		control := &scopedFillFake{}
		fake := &control.cliFillVerificationFake
		fake.textAfter = "new"
		var backend accessibility.Backend = fake
		if scoped {
			backend = control
		}
		removed := false
		manager := cliFillLookupManager{
			Manager: &pftest.Manager{Lists: [][]window.Info{{{NativeID: "managed-id", Title: "Editor", PID: 123}}}},
			removeTarget: func() {
				if !fake.observed || removed {
					return
				}
				removed = true
				fake.replace = true
				fake.stream <- accessibility.Event{Kind: "org.a11y.atspi.Event.Object.ChildrenChanged"}
				synctest.Wait()
			},
		}
		args := []string{"a11y", "fill", "--id", "managed-id", "--text", "current", "--verify", "--json", "new"}
		out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, backend), nil
			}
		})
		var result accessibilityActionCLIResult
		if json.Unmarshal([]byte(out), &result) != nil || code == 0 || !removed || fake.fills != 1 ||
			result.Status != "verification-failed" || result.Receipt.Dispatch != accessibility.DispatchAccepted ||
			result.Receipt.Outcome.Status != accessibility.ActionOutcomeNotVerified {
			t.Fatalf("exit=%d stdout=%q stderr=%q removed=%t fills=%d", code, out, stderr, removed, fake.fills)
		}
	})
}

type scopedFillFake struct {
	warning string
	cliFillVerificationFake
	readLimit    int
	truncated    bool
	unknown      bool
	reads, walks int
}

func (f *scopedFillFake) Snapshot(ctx context.Context, root accessibility.NodeID, opts accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	if opts.MaxTextBytes > 4096 {
		return accessibility.Snapshot{}, errors.New("expanded the whole tree")
	}
	s, err := f.cliFillVerificationFake.Snapshot(ctx, root, opts)
	if f.fills > 0 && len(f.value) > 4096 {
		f.walks++
		s.Nodes[2].Text, s.Nodes[2].TextTruncated = f.value[:4096], true
	}
	return s, err
}

func (f *scopedFillFake) ObserveActionNode(_ context.Context, _ accessibility.NodeID, n accessibility.Node, opts accessibility.SnapshotOptions) (accessibility.Node, bool, error) {
	f.reads++
	if f.unknown && f.walks == 0 {
		return accessibility.Node{}, false, nil
	}
	f.readLimit = opts.MaxTextBytes
	f.observed = true
	n.Text, n.TextTruncated = f.value, f.truncated
	if f.warning != "" {
		n.Warnings = []string{f.warning}
	}
	if f.replace {
		n.ID.Incarnation++
	}
	return n, true, nil
}

func TestAccessibilityVerifiedFillBeyondSnapshotPrefix(t *testing.T) {
	text := strings.Repeat("a", 4096) + "東京"
	for _, tc := range []struct {
		name, bound         string
		replaced, truncated bool
		unknown, filtered   bool
		warning             string
		unreadable          bool
	}{
		{name: "complete"},
		{name: "replaced", replaced: true},
		{name: "prefix only", truncated: true},
		{name: "unknown ancestry", unknown: true},
		{name: "optional action warning", warning: "org.a11y.atspi.Action.GetActions: unavailable"},
		{name: "text warning", warning: "org.a11y.atspi.Text: unavailable", unreadable: true},
		{name: "explicit snapshot budget", filtered: true},
		{name: "explicit limit", bound: "--max-text-bytes=4096"},
		{name: "total limit", bound: "--max-total-bytes=4096"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &scopedFillFake{truncated: tc.truncated, unknown: tc.unknown}
			fake.warning = tc.warning
			fake.replace = tc.replaced
			args := []string{"a11y", "fill", "--app", "Test", "--text", "current", "--verify", "--stdin", "--json"}
			if tc.filtered {
				args = append(args, "--max-total-bytes=65536")
			}
			if tc.bound != "" {
				args = append(args, tc.bound)
			}
			out, stderr, code := captureRunIOWithStdin(t, text, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
				}
			})
			if tc.bound != "" {
				if code == 0 || fake.fills != 0 || fake.readLimit != 0 || !strings.Contains(stderr, "cannot verify") {
					t.Fatalf("exit=%d fills=%d limit=%d err=%q", code, fake.fills, fake.readLimit, stderr)
				}
				return
			}
			var result accessibilityActionCLIResult
			want := !tc.replaced && !tc.truncated && !tc.unreadable
			wantReads, wantWalks := 1, 0
			if tc.unknown {
				wantReads++
			}
			if tc.unknown || tc.filtered {
				wantWalks++
			}
			if fake.reads != wantReads || fake.walks != wantWalks {
				t.Errorf("control reads=%d, post-dispatch walks=%d, want %d and %d", fake.reads, fake.walks, wantReads, wantWalks)
			}
			if json.Unmarshal([]byte(out), &result) != nil || (code == 0) != want || (result.Status == "verified") != want || fake.readLimit != len(text) || fake.fills != 1 {
				t.Fatalf("exit=%d status=%q fills=%d limit=%d err=%q", code, result.Status, fake.fills, fake.readLimit, stderr)
			}
		})
	}
}

func TestAccessibilityFillVerifiesOriginalControlValue(t *testing.T) {
	for _, tc := range []struct {
		name, replacement, observed string
		replaced, unreadable        bool
		wantStatus                  string
	}{
		{"unicode", "Café 東京", "Café 東京", false, false, "verified"},
		{"clear", "", "", false, false, "verified"},
		{"sibling", "Café 東京", "Café", false, false, "verification-timeout"},
		{"replacement", "new", "new", true, false, "verification-failed"},
		{"unreadable clear", "", "", false, true, "verification-failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &cliFillVerificationFake{textAfter: tc.observed, replace: tc.replaced, textError: tc.unreadable}
				args := []string{"a11y", "fill", "--app", "Test", "--text", "current", "--verify", "--timeout", "30ms", "--json", tc.replacement}
				if tc.name == "unicode" {
					args = slices.Delete(args, 6, 7)
				}
				out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
					return func(context.Context) (*perfuncted.Session, error) {
						return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
					}
				})
				var result accessibilityActionCLIResult
				err := json.Unmarshal([]byte(out), &result)
				if err != nil || result.Status != tc.wantStatus || (code == 0) != (tc.wantStatus == "verified") ||
					result.Receipt.Dispatch != accessibility.DispatchAccepted || fake.fills != 1 || fake.value != tc.replacement {
					t.Fatalf("exit=%d stdout=%q stderr=%q fills=%d value=%q parse=%v", code, out, stderr, fake.fills, fake.value, err)
				}
			})
		})
	}
}

type cliNumericVerificationFake struct {
	cliWaitAccessibilityFake
	target                    accessibility.NodeID
	requested, observed       float64
	writes                    int
	ambiguous, replace, noVal bool
}

func (f *cliNumericVerificationFake) Snapshot(ctx context.Context, root accessibility.NodeID, opts accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	result, err := f.cliWaitAccessibilityFake.Snapshot(ctx, root, opts)
	target := &result.Nodes[2]
	target.Name, target.Role, target.ID.Incarnation = "Zoom", "slider", 1
	target.Text = ""
	if !f.noVal {
		target.Interfaces = []string{"org.a11y.atspi.Value"}
		target.Value = &accessibility.ValueInfo{Minimum: 0, Current: 20, Maximum: 100}
	}
	other := &result.Nodes[1]
	other.Role = "slider"
	other.Value = &accessibility.ValueInfo{Minimum: 0, Current: 0, Maximum: 100}
	if f.ambiguous {
		other.Name = target.Name
	}
	if f.writes != 0 {
		if target.Value != nil {
			target.Value.Current = f.observed
		}
		other.Value.Current = f.requested
		if f.replace {
			target.ID.Incarnation++
		}
	}
	return result, err
}

func (f *cliNumericVerificationFake) SetValue(_ context.Context, id accessibility.NodeID, value float64) error {
	f.target, f.requested = id, value
	f.writes++
	return nil
}

func TestAccessibilityActionSetsAndVerifiesNumericValue(t *testing.T) {
	for _, tc := range []struct {
		name, input, wantStatus   string
		observed                  float64
		writes                    int
		ambiguous, replace, noVal bool
	}{
		{name: "exact", input: "48.25", observed: 48.25, writes: 1, wantStatus: "verified"},
		{name: "explicit zero", input: "0", writes: 1, wantStatus: "verified"},
		{name: "rounded by provider", input: "48.25", observed: 48, writes: 1, wantStatus: "verification-timeout"},
		{name: "replacement control", input: "48.25", observed: 48.25, writes: 1, replace: true, wantStatus: "verification-failed"},
		{name: "outside range", input: "101", wantStatus: "preflight-failed"},
		{name: "no value interface", input: "48.25", noVal: true, wantStatus: "preflight-failed"},
		{name: "ambiguous control", input: "48.25", ambiguous: true, wantStatus: "preflight-failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &cliNumericVerificationFake{observed: tc.observed, ambiguous: tc.ambiguous, replace: tc.replace, noVal: tc.noVal}
				out, stderr, code := captureRunIO(t, []string{"a11y", "action", "--app", "Test", "--name-exact", "Zoom", "--set-value", tc.input, "--timeout", "30ms", "--json"}, func(*cliConfig) sessionOpener {
					return func(context.Context) (*perfuncted.Session, error) {
						return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
					}
				})
				var result accessibilityActionCLIResult
				if err := json.Unmarshal([]byte(out), &result); err != nil || (code == 0) != (tc.wantStatus == "verified") ||
					result.Status != tc.wantStatus || fake.writes != tc.writes {
					t.Fatalf("exit=%d stdout=%q stderr=%q writes=%d parse=%v", code, out, stderr, fake.writes, err)
				}
				if tc.writes == 1 && (fake.target.ObjectPath != "/entry" || result.Receipt.Dispatch != accessibility.DispatchAccepted || result.Receipt.Operation != "set-value") {
					t.Fatalf("dispatch target=%+v receipt=%+v", fake.target, result.Receipt)
				}
			})
		})
	}
}

func TestScriptAccessibilityFillBorrowsSession(t *testing.T) {
	fake := &cliSemanticActionFake{}
	open := func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
	}
	cmd := runCmd(open, nil)
	cmd.SetArgs([]string{"-"})
	cmd.SetIn(strings.NewReader("a11y fill --app Test --name Name --json 'two words'\na11y fill --app Test --name Name --json ''\n"))
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if fake.fills != 2 || fake.value != "" || strings.Count(out.String(), `"status":"dispatched"`) != 2 {
		t.Fatalf("fills=%d last value=%q output=%q", fake.fills, fake.value, out.String())
	}
}

func TestAccessibilityVerifiedActionHonorsExtendedTimeout(t *testing.T) {
	for _, args := range []string{"action --name Save", "click --name Save", "fill --name Name hello"} {
		t.Run(args, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend := &cliSemanticActionFake{}
				open := func(context.Context) (*perfuncted.Session, error) {
					return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend), nil
				}
				cmd := accessibilityCmd(open, open)
				cmd.SetArgs(strings.Fields(args + " --app Test --expect-text Missing --timeout 96s --json"))
				cmd.SilenceErrors, cmd.SilenceUsage = true, true
				var out bytes.Buffer
				cmd.SetOut(&out)
				start := time.Now()
				err := cmd.ExecuteContext(t.Context())
				if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 96*time.Second {
					t.Fatalf("elapsed=%s err=%v", time.Since(start), err)
				}
				var result accessibilityActionCLIResult
				if backend.clicks+backend.fills != 1 || json.Unmarshal(out.Bytes(), &result) != nil ||
					result.Status != "verification-timeout" || result.Receipt.Dispatch != accessibility.DispatchAccepted {
					t.Fatalf("clicks=%d fills=%d output=%s", backend.clicks, backend.fills, out.String())
				}
			})
		})
	}
}

func TestAccessibilityVerifiedActionTimeoutDoesNotShortenSessionStartup(t *testing.T) {
	parent, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	wantDeadline, _ := parent.Deadline()
	stopped := errors.New("synthetic startup stopped")
	open := func(ctx context.Context) (*perfuncted.Session, error) {
		if got, ok := ctx.Deadline(); !ok || !got.Equal(wantDeadline) {
			t.Errorf("session startup inherited deadline %v, want parent deadline %v", got, wantDeadline)
		}
		return nil, stopped
	}
	cmd := semanticActionCmd(open, open, true, nil)
	cmd.SetArgs([]string{"--app", "Test", "--name", "Field", "ready", "--expect-text", "ready", "--timeout", "20ms"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.ExecuteContext(parent); !errors.Is(err, stopped) {
		t.Fatalf("verified fill returned %v, want startup result", err)
	}
}

func TestAccessibilityExactTargetDoesNotDispatchToSubstring(t *testing.T) {
	fake := &cliSemanticActionFake{}
	args := []string{"a11y", "click", "--app", "Test", "--name-exact", "Sav", "--role-exact", "button", "--json"}
	out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
		}
	})
	var result accessibilityActionCLIResult
	if code == 0 || json.Unmarshal([]byte(out), &result) != nil || result.Status != "preflight-failed" || fake.clicks != 0 {
		t.Fatalf("code=%d out=%q err=%q clicks=%d", code, out, stderr, fake.clicks)
	}
}

func TestAccessibilityCanonicalSemanticPreflight(t *testing.T) {
	for _, args := range [][]string{
		{"a11y", "click", "--app", "Test"},
		{"a11y", "fill", "--app", "Test", "--name", "Name"},
		{"a11y", "click", "--window", "Editor", "--id", "editor", "--name", "Save"},
		{"a11y", "action", "--app", "Test", "--window=", "--name", "Save"},
		{"a11y", "action", "--app", "Test", "--set-value", "0"},
		{"a11y", "action", "--app", "Test", "--name", "Zoom", "--set-value", "NaN"},
		{"a11y", "action", "--app", "Test", "--name", "Zoom", "--set-value", "48.25", "press"},
		{"a11y", "action", "--app", "Test", "--name", "Zoom", "--set-value", "48.25", "--expect-state", "changed"},
		{"a11y", "click", "--app", "Test", "--window-contains", " ", "--name", "Save"},
		{"a11y", "fill", "--app", "Test", "--id=", "--name", "Name", "example"},
		{"a11y", "tree", "--pid", "123", "--app="},
		{"a11y", "wait", "--app", "Test", "--pid=0", "--name", "Save", "--timeout", "1s"},
		{"a11y", "click", "--app", "Test", "--name", "Save", "--expect-text="},
		{"a11y", "fill", "--app", "Test", "--name", "Field", "--verify=false", "--timeout=1s", "text"},
		{"a11y", "click", "--app", "Test", "--name", "Save", "--timeout=1s"},
		{"a11y", "click", "--app", "Test", "--name-exact=", "--role", "button"},
		{"a11y", "fill", "--active", "--role", "text", "--name=", "example"},
		{"a11y", "focus", "--app", "Test", "--name", "Name", "--role", " "},
		{"a11y", "find", "--app", "Test", "--role", "text", "--text="},
		{"a11y", "click", "--app", "Test", "--role", "button", "--attribute", "automation-id"},
		{"a11y", "click", "--name", "Save"},
		{"a11y", "click", "--name-exact", "Save", "--active=false"},
		{"a11y", "click", "--name-exact", "Save", "--allow-sensitive"},
		{"a11y", "fill", "--name-exact", "Name", "example"},
		{"a11y", "fill", "--app", "Test", "--name", "Name", "example", "--attribute", "id=first", "--attribute", "id=second"},
		{"a11y", "action", "--app", "Test", "--role", "button", "--attribute", "=broken"},
		{"a11y", "focus", "--app", "Test", "--role", "button", "--attribute", "invalid"},
		{"a11y", "text", "--app", "Test", "--name", "Name", "example", "--attribute", "invalid"},
	} {
		opens := 0
		_, _, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) { opens++; return nil, errors.New("unexpected open") }
		})
		if code == 0 || opens != 0 {
			t.Fatalf("invalid command reached session: %v %d", args, opens)
		}
	}
}

func TestAccessibilityReplacementRequiresExplicitText(t *testing.T) {
	for _, operation := range []string{"text", "fill"} {
		t.Run(operation, func(t *testing.T) {
			for _, value := range []string{"replacement", "", "--literal"} {
				fake := &cliSemanticActionFake{}
				args := []string{"a11y", operation, "--app", "Test", "--name", "Name", "--", value}
				_, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
					return func(context.Context) (*perfuncted.Session, error) {
						return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
					}
				})
				if code != 0 || stderr != "" || fake.fills != 1 || fake.value != value {
					t.Fatalf("%s %q: code=%d stderr=%q fills=%d value=%q", operation, value, code, stderr, fake.fills, fake.value)
				}
			}
			for _, suffix := range [][]string{
				nil, {"--value", "retired"}, {"one", "two"}, {string([]byte{0xff})},
			} {
				opened := 0
				args := append([]string{"a11y", operation, "--app", "Test", "--name", "Name"}, suffix...)
				stdout, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
					return func(context.Context) (*perfuncted.Session, error) {
						opened++
						return nil, errors.New("unexpected open")
					}
				})
				if code == 0 || opened != 0 || stdout != "" || stderr == "" {
					t.Fatalf("invalid replacement args=%q code=%d opened=%d stdout=%q stderr=%q", args, code, opened, stdout, stderr)
				}
			}
		})
	}
}

func TestAccessibilityWaitScopedStatesUseDefaultTimeout(t *testing.T) {
	denied := errors.New("synthetic session startup refusal")
	for _, condition := range [][]string{nil, {"--until", "present"}, {"--until", "absent"}, {"--until", "focused"}} {
		opened := 0
		args := append([]string{"a11y", "wait", "--window", "Editor", "--text", "Ready"}, condition...)
		out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				opened++
				return nil, denied
			}
		})
		if code == 0 || opened != 1 || out != "" || !strings.Contains(stderr, denied.Error()) {
			t.Fatalf("%v: code=%d opened=%d out=%q stderr=%q", args, code, opened, out, stderr)
		}
	}
	for _, suffix := range [][]string{
		{"--until", "present", "--timeout", "0s"}, {"--until", "focused", "--timeout", "-1s"},
	} {
		opened := 0
		args := append([]string{"a11y", "wait", "--window", "Editor", "--text", "Ready"}, suffix...)
		out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				opened++
				return nil, denied
			}
		})
		if code == 0 || opened != 0 || out != "" || !strings.Contains(stderr, "--timeout must be positive") {
			t.Fatalf("%v: code=%d opened=%d out=%q stderr=%q", args, code, opened, out, stderr)
		}
	}
}

func TestAccessibilityWaitRequiresApplicableTarget(t *testing.T) {
	for _, tc := range []struct{ state, want string }{
		{"unchecked", "checkable"},
		{"selected", "selectable"},
		{"unselected", "selectable"},
	} {
		stdout, stderr, code := captureRunIO(t, []string{"a11y", "wait", "--app", "Test", "--role", "button", "--until", tc.state, "--timeout", "1s"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliWaitAccessibilityFake{}), nil
			}
		})
		if code == 0 || stdout != "" || !strings.Contains(stderr, tc.want) {
			t.Fatalf("%s: code=%d stderr=%q stdout=%q", tc.state, code, stderr, stdout)
		}
	}
}

type focusedFillFake struct {
	cliFillVerificationFake
	other   accessibility.Node
	written accessibility.NodeID
}

func (f *focusedFillFake) Snapshot(ctx context.Context, root accessibility.NodeID, opts accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	s, err := f.cliFillVerificationFake.Snapshot(ctx, root, opts)
	s.Nodes[1].Interfaces = f.other.Interfaces
	s.Nodes[1].States = append([]string{"focused"}, f.other.States...)
	s.Nodes[2].States = []string{"focused", "editable"}
	return s, err
}

func (f *focusedFillFake) SetTextContents(ctx context.Context, id accessibility.NodeID, value string) error {
	f.written = id
	return f.cliSemanticActionFake.SetTextContents(ctx, id, value)
}

func TestAccessibilityFocusedFill(t *testing.T) {
	component := []string{"org.a11y.atspi.Component"}
	for _, tc := range []struct {
		name      string
		other     accessibility.Node
		wantWrite bool
	}{
		{"focused toolbar", accessibility.Node{Interfaces: component}, true},
		{"unknown interfaces", accessibility.Node{}, false},
		{"second text editor", accessibility.Node{Interfaces: []string{"org.a11y.atspi.EditableText"}, States: []string{"editable"}}, false},
		{"editing interface without state", accessibility.Node{Interfaces: []string{"org.a11y.atspi.EditableText"}}, false},
		{"conflicting editable state", accessibility.Node{Interfaces: component, States: []string{"editable"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &focusedFillFake{other: tc.other}
			fake.textAfter = "new"
			manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "managed-id", Title: "Editor", PID: 123, Active: true}}}}
			args := []string{"a11y", "fill", "--active", "--state", "focused", "--verify", "--json", "new"}
			out, stderr, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, fake), nil
				}
			})
			if tc.wantWrite {
				if code != 0 || fake.fills != 1 || fake.written.ObjectPath != "/entry" || !fake.observed {
					t.Fatalf("exit=%d out=%q stderr=%q writes=%d target=%v", code, out, stderr, fake.fills, fake.written)
				}
			} else if code == 0 || fake.fills != 0 || !strings.Contains(stderr, "ambiguous match") {
				t.Fatalf("exit=%d out=%q stderr=%q writes=%d", code, out, stderr, fake.fills)
			}
		})
	}
}

func TestScriptAccessibilityFillStdin(t *testing.T) {
	const line = "a11y fill --app Test --name Name -- '--stdin'\na11y fill --stdin --app Test --name Name\n"
	const body = "--literal {enter}\n東京\nkey {ctrl+s}\n\n"
	for _, streamed := range []bool{false, true} {
		fake := &cliSemanticActionFake{}
		open := func(context.Context) (*perfuncted.Session, error) {
			return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake), nil
		}
		cmd := runCmd(open, nil)
		cmd.SetOut(io.Discard)
		if streamed {
			cmd.SetArgs([]string{"-"})
			cmd.SetIn(strings.NewReader(line + body))
		} else {
			file := t.TempDir() + "/fill.pf"
			if err := os.WriteFile(file, []byte(line), 0600); err != nil {
				t.Fatal(err)
			}
			cmd.SetArgs([]string{file})
			cmd.SetIn(strings.NewReader(body))
		}
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if fake.fills != 2 || fake.value != body {
			t.Fatalf("streamed=%t fills=%d last value=%q", streamed, fake.fills, fake.value)
		}
	}
}

func TestScriptFillStdinValidation(t *testing.T) {
	const line = "a11y fill --stdin --app Test --name Name"
	fake := &cliSemanticActionFake{}
	pf := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, fake)
	defer pf.Close()
	s := scriptRunner{ctx: t.Context(), pf: pf, out: io.Discard}
	for _, body := range []string{"bad\x00text", "bad\xfftext"} {
		s.in = strings.NewReader(body)
		if err := s.run(strings.NewReader(line)); err == nil || fake.fills != 0 {
			t.Fatalf("invalid fill: %v writes=%d", err, fake.fills)
		}
	}
	s.in = strings.NewReader("")
	if err := s.run(strings.NewReader(line)); err != nil || fake.fills != 1 || fake.value != "" {
		t.Fatalf("clear: %v writes=%d value=%q", err, fake.fills, fake.value)
	}
}

func TestScriptFillUnavailablePreservesStdin(t *testing.T) {
	in := strings.NewReader("payload")
	pf := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, nil)
	defer pf.Close()
	s := scriptRunner{ctx: t.Context(), in: in, out: io.Discard, openPF: func(context.Context) (*perfuncted.Session, error) { return pf, nil }}
	err := s.run(strings.NewReader("a11y fill --stdin --app Test --name Name"))
	if err == nil || !strings.Contains(err.Error(), "accessibility: capability unavailable") || in.Len() != len("payload") {
		t.Fatalf("error %v, %d unread bytes", err, in.Len())
	}
}

type scriptSelectionFake struct {
	cliFillVerificationFake
	windows []string
}

func (f *scriptSelectionFake) ResolveWindowFresh(ctx context.Context, target accessibility.WindowTarget) (accessibility.WindowScope, error) {
	f.windows = append(f.windows, target.ID)
	return f.cliFillVerificationFake.ResolveWindowFresh(ctx, target)
}

func TestScriptSelectionAccessibility(t *testing.T) {
	editor := window.Info{NativeID: "editor", Title: "Notes", PID: 123, Active: true}
	renamed := editor
	renamed.Title, renamed.Active = "Updated", false
	other := window.Info{NativeID: "other", Title: "Second", PID: 123, Active: true}
	backend := &scriptSelectionFake{}
	manager := &pftest.Manager{Lists: [][]window.Info{{editor}, {renamed, other}}}
	pf := perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, backend)
	defer pf.Close()
	s := scriptRunner{ctx: t.Context(), pf: pf, out: io.Discard}
	err := s.run(strings.NewReader("window select --active\na11y wait --active --name Name\na11y fill --name Name hello\na11y wait --name Name\n"))
	if err != nil || backend.fills != 1 || backend.value != "hello" || len(backend.windows) < 3 || backend.windows[0] != "other" || backend.windows[len(backend.windows)-1] != "editor" {
		t.Fatalf("err=%v fills=%d value=%q windows=%v", err, backend.fills, backend.value, backend.windows)
	}
}

func TestScriptSelectionAction(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int32
		wantErr       error
		calls         int
	}{
		{"original", 123, 123, nil, 1},
		{"replacement", 123, 456, perfuncted.ErrWindowIdentityChanged, 0},
		{"unknown identity", 0, 0, perfuncted.ErrUnsupported, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &cliVerifiedActionFake{}
			manager := &pftest.Manager{Lists: [][]window.Info{{{ID: 7, PID: tc.before}}, {{ID: 7, PID: tc.after}}}}
			pf := perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, backend)
			defer pf.Close()
			s := scriptRunner{ctx: t.Context(), pf: pf, out: io.Discard}
			err := s.run(strings.NewReader("window select id=7\na11y action --role button --name Save\n"))
			if !errors.Is(err, tc.wantErr) || backend.actionCalls != tc.calls {
				t.Fatalf("err=%v calls=%d", err, backend.actionCalls)
			}
		})
	}
}

func TestScriptSelectionCheck(t *testing.T) {
	const selectWindow = "window select --active\n"
	const fill = "a11y fill --name Name hello"
	check := func(script string) error { return checkScript(t.Context(), "-", strings.NewReader(script), "") }
	if err := check(selectWindow + fill + "\na11y wait --name Name\na11y action --name Save"); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{fill, selectWindow + fill + " --id ''", selectWindow + fill + " --pid 0", selectWindow + fill + " --max-depth -1", selectWindow + fill + " --active --id editor", selectWindow + fill + " --active=false"} {
		if err := check(script); err == nil {
			t.Errorf("accepted %q", script)
		}
	}
}

func TestScriptAccessibilityFind(t *testing.T) {
	const script = "window select --active\na11y find --role button --json\na11y find --name two --json\n"
	if err := checkScript(t.Context(), "-", strings.NewReader(script), ""); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"a11y find --role button", "window select --active\na11y find --name ''", "a11y find --active --attribute broken"} {
		if err := checkScript(t.Context(), "-", strings.NewReader(invalid), ""); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
	manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "editor", PID: 123, Active: true}}}}
	pf := perfuncted.NewSessionForTesting(nil, nil, manager, nil, nil, cliAmbiguousFake{})
	defer pf.Close()
	var out bytes.Buffer
	s := scriptRunner{ctx: t.Context(), pf: pf, out: &out}
	if err := s.run(strings.NewReader(script)); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&out)
	for _, want := range [][]string{{"one", "two"}, {"two"}} {
		var nodes []accessibility.Node
		if err := decoder.Decode(&nodes); err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(nodes))
		for _, node := range nodes {
			names = append(names, node.Name)
		}
		if !slices.Equal(names, want) {
			t.Fatalf("found %v, want %v", names, want)
		}
	}
}

func TestScriptAccessibilityFindIncompleteStopsScript(t *testing.T) {
	backend := &resolvedAccessibilityFailureBackend{failure: accessibility.ErrIncompleteSnapshot}
	pf := perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, backend)
	defer pf.Close()
	var out bytes.Buffer
	s := scriptRunner{ctx: t.Context(), pf: pf, out: &out}
	err := s.run(strings.NewReader("a11y find --app Editor --json\ninfo\n"))
	if !errors.Is(err, accessibility.ErrIncompleteSnapshot) || out.Len() != 0 {
		t.Fatalf("error=%v output=%q", err, out.String())
	}
}

func TestScriptSecondStdin(t *testing.T) {
	const fill = "a11y fill --stdin --app Test --name Name"
	const wantError = "script line 2: only one script command can read --stdin"
	for _, script := range []string{
		fill + "\n" + fill,
		"type --stdin\n" + fill,
		fill + "\npaste --stdin",
		"key --stdin\ntype --stdin",
		"paste --terminal --stdin\n" + fill,
	} {
		t.Run(script, func(t *testing.T) {
			path := t.TempDir() + "/input.pf"
			if err := os.WriteFile(path, []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			const body = "note"
			payload := strings.NewReader(body)
			err := checkScript(t.Context(), path, payload, "")
			if err == nil || !strings.Contains(err.Error(), wantError) || payload.Len() != len(body) {
				t.Errorf("check err=%v unread=%d", err, payload.Len())
			}
			fake := &cliSemanticActionFake{}
			in := &pftest.Inputter{}
			clip := &recordingPickerClipboard{Clipboard: &pftest.Clipboard{Text: "before"}}
			cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
				return perfuncted.NewSessionForTesting(nil, in, nil, nil, clip, fake), nil
			}, nil)
			cmd.SetIn(strings.NewReader(body))
			cmd.SetArgs([]string{path})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err = cmd.ExecuteContext(t.Context())
			if err == nil || !strings.Contains(err.Error(), wantError) {
				t.Fatalf("run err=%v", err)
			}
			wantWrites := 0
			if strings.HasPrefix(script, "paste ") {
				wantWrites = 1
			}
			if fake.fills+len(in.Calls) != 1 || clip.writes != wantWrites || fake.fills == 1 && fake.value != body {
				t.Fatalf("run err=%v fills=%d value=%q input=%v clipboard writes=%d", err, fake.fills, fake.value, in.Calls, clip.writes)
			}
		})
	}
}

type cliTextSearchFake struct {
	cliWaitAccessibilityFake
	text string
}

func (f cliTextSearchFake) Snapshot(ctx context.Context, root accessibility.NodeID, opts accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	s, err := f.cliWaitAccessibilityFake.Snapshot(ctx, root, opts)
	entry := &s.Nodes[2]
	entry.Text = f.text
	if opts.MaxTextBytes < len(f.text) {
		entry.Text = f.text[:4095]
		entry.TextTruncated = true
	}
	return s, err
}

func TestAccessibilityLongTextSearch(t *testing.T) {
	body := strings.Repeat("x", 4095) + "🌙"
	open := func(context.Context) (*perfuncted.Session, error) {
		return perfuncted.NewSessionForTesting(nil, nil, nil, nil, nil, cliTextSearchFake{text: body + "\r\n"}), nil
	}
	for _, command := range []string{"find", "wait"} {
		t.Run(command, func(t *testing.T) {
			factory := func(*cliConfig) sessionOpener { return open }
			args := []string{"a11y", command, "--app", "Test", "--json", "--text"}
			for _, query := range []string{body, "🌙"} {
				out, stderr, code := captureRunIO(t, append(args, query), factory)
				if code != 0 || !strings.Contains(out, body) {
					t.Fatalf("search for %d bytes exit=%d stderr=%q", len(query), code, stderr)
				}
			}
			out, stderr, code := captureRunIO(t, append(args, "🌙", "--max-text-bytes=4096"), factory)
			if code == 0 || out != "" || !strings.Contains(stderr, "selector text was truncated") {
				t.Fatalf("bounded search exit=%d stderr=%q", code, stderr)
			}
		})
	}
}

func TestAccessibilityTextSearchBounds(t *testing.T) {
	opts := accessibilityCLIOptions{maxTotalBytes: 32768}
	if opts.forTextSearch("") != opts {
		t.Fatal("non-text query changed snapshot bounds")
	}
	long := strings.Repeat("x", 65536)
	got := opts.forTextSearch(long)
	if got.maxTextBytes != 16384 || got.maxTotalBytes != opts.maxTotalBytes {
		t.Fatalf("automatic bounds = %+v", got)
	}
	opts.maxTextBytes = 70000
	if opts.forTextSearch(long) != opts {
		t.Fatal("explicit bounds changed")
	}
}
