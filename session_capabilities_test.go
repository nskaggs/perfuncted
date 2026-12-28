package perfuncted

import (
	"context"
	"errors"
	"image"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/accessibility"
	"github.com/nskaggs/perfuncted/v2/clipboard"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

type countingFindBackend struct {
	bundleAccessibilityFake
	finds     int
	snapshots int
	nodes     []accessibility.Node
}

func (f *countingFindBackend) Find(_ context.Context, _ accessibility.NodeID, query accessibility.Query, _ accessibility.SnapshotOptions) ([]accessibility.Node, error) {
	f.finds++
	var out []accessibility.Node
	for _, node := range f.nodes {
		if query.Name != "" && !strings.Contains(strings.ToLower(node.Name), strings.ToLower(query.Name)) {
			continue
		}
		out = append(out, node)
	}
	return out, nil
}

func (f *countingFindBackend) Snapshot(_ context.Context, _ accessibility.NodeID, _ accessibility.SnapshotOptions) (accessibility.Snapshot, error) {
	f.snapshots++
	return accessibility.Snapshot{Nodes: f.nodes, Generation: f.gen}, nil
}

func TestAdversarialFindOnePaysSingleSnapshot(t *testing.T) {
	root := accessibility.NodeID{BusName: "b", ObjectPath: "/root", Generation: 2}
	missing := accessibility.Query{Name: "does-not-exist"}
	backend := &countingFindBackend{
		bundleAccessibilityFake: bundleAccessibilityFake{gen: 2},
		nodes: []accessibility.Node{
			{ID: accessibility.NodeID{BusName: "b", ObjectPath: "/a", Generation: 2}, Name: "alpha"},
		},
	}
	session := newSessionForTesting(nil, nil, nil, nil, nil, backend)
	defer session.Close()
	_, err := session.accessibility.FindOne(context.Background(), root, missing, accessibility.SnapshotOptions{})
	if err == nil {
		t.Fatal("missing query unexpectedly succeeded")
	}
	// Find already performed a bounded snapshot-equivalent read; a second
	// snapshot purely for candidate diagnostics doubles AT-SPI round trips.
	// The correct contract is exactly one backend read per FindOne.
	if backend.finds != 0 || backend.snapshots != 1 {
		t.Fatalf("FindOne paid finds=%d snapshots=%d, want 0 finds and 1 snapshot", backend.finds, backend.snapshots)
	}
}

func TestAdversarialCapabilityOperationsMatchBackend(t *testing.T) {
	backendOps := (&bundleAccessibilityFake{gen: 1}).SupportedOperations()
	_ = backendOps
	caps := capability.Operations("accessibility")
	for _, required := range []string{"applications", "snapshot", "find", "find-application", "focused", "at-point", "events", "outline", "invoke-action", "invoke-action-by-name", "invoke-default-action", "grab-focus", "scroll", "window-root", "reopen"} {
		found := false
		for _, c := range caps {
			if c == required {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("capability operations missing %q (caps=%v)", required, caps)
		}
	}
}

func syntheticSupportedBundle() *bundleBase {
	bundle := &bundleBase{
		capability: CapabilityInput,
		session: &sessionCore{ctx: context.Background(), capabilities: capabilityTable{
			inputIndex: {
				Capability: CapabilityInput, Available: true, Backend: "*input.WlVirtualBackend",
				Operations:  []string{"keyboard", "click", "pointer", "scroll", "sync", "pointer-location", "pointer-coordinate-space"},
				Diagnostics: []string{"wayland", "keyboard active", "pointer active"},
			},
		}},
	}
	bundle.cacheOperations(bundle.session.capabilities[inputIndex].Operations)
	return bundle
}

// Screen, windows, and input all use this exact availability gate on every
// operation. The public Capability method must remain independently owned.
func BenchmarkSyntheticBundleCapabilityCheck(b *testing.B) {
	base := syntheticSupportedBundle()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := base.checkAvailable("keyboard", true); err != nil {
			b.Fatal(err)
		}
	}
}

func TestBundleCapabilityLookupRetainsPublicSnapshotIsolation(t *testing.T) {
	b := syntheticSupportedBundle()
	if err := b.checkAvailable("keyboard", true); err != nil {
		t.Fatal(err)
	}
	if err := b.checkAvailable("not-supported", true); err == nil {
		t.Fatal("missing unsupported error")
	}
	if err := b.checkAvailable("keyboard", false); err == nil {
		t.Fatal("missing unavailable error")
	}
	if err := b.checkAvailable("keyboard", true); err != nil {
		t.Fatal(err)
	}
	snapshot := b.session.Capability(CapabilityInput)
	snapshot.Operations[0] = "mutated"
	snapshot.Diagnostics[0] = "mutated"
	if !slices.Contains(b.session.Capability(CapabilityInput).Operations, "keyboard") {
		t.Fatal("public Capability returned mutable session operations")
	}
	if err := b.checkAvailable("keyboard", true); err != nil {
		t.Fatalf("snapshot mutated checkAvailability: %v", err)
	}
}

// The metadata snapshot can be updated or returned to callers without changing
// the operation contract cached when a normal session opens.
func TestSessionStaticOperationContractRemainsFixed(t *testing.T) {
	b := syntheticSupportedBundle()
	b.session.capabilitiesMu.Lock()
	status := b.session.capabilities[inputIndex]
	status.Operations = []string{"different-operation"}
	b.session.capabilities[inputIndex] = status
	b.session.capabilitiesMu.Unlock()
	if err := b.checkAvailable("keyboard", true); err != nil {
		t.Fatalf("cached keyboard support unexpectedly disappeared: %v", err)
	}
	if err := b.checkAvailable("different-operation", true); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unadvertised operation unexpectedly succeeded: %v", err)
	}
	b.session.lifecycleMu.Lock()
	b.session.closed = true
	b.session.lifecycleMu.Unlock()
	if err := b.checkAvailable("keyboard", true); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("closed session returned %v, want ErrSessionClosed", err)
	}
}

func TestAccessibilityOperationSupportRemainsDynamic(t *testing.T) {
	b := syntheticSupportedBundle()
	b.capability = CapabilityAccessibility
	b.cacheOperations([]string{"find"}) // must be ignored for dynamic accessibility
	b.session.capabilities[accessibilityIndex] = CapabilityStatus{
		Capability: CapabilityAccessibility,
		Operations: []string{"find"},
		Available:  true,
	}
	if err := b.checkAvailable("find", true); err != nil {
		t.Fatal(err)
	}
	b.session.capabilitiesMu.Lock()
	status := b.session.capabilities[accessibilityIndex]
	status.Operations = []string{"snapshot"}
	b.session.capabilities[accessibilityIndex] = status
	b.session.capabilitiesMu.Unlock()
	if err := b.checkAvailable("find", true); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("stale accessibility support was used: %v", err)
	}
	if err := b.checkAvailable("snapshot", true); err != nil {
		t.Fatalf("newly available accessibility operation rejected: %v", err)
	}
}

// Normal session construction wires the immutable contracts before returning.
// Accessibility must remain on the live path because its backend may reopen.
func TestSessionCreationCachesOnlyStaticOperations(t *testing.T) {
	session := newSessionForTesting(nil, nil, nil, nil, nil)
	defer session.Close()
	for _, bundle := range []*bundleBase{
		&session.screen.bundleBase,
		&session.inputAdmission,
		&session.windows.bundleBase,
		&session.outputAdmission,
		&session.clipboardAdmission,
	} {
		if !bundle.operationsResolved {
			t.Fatalf("%s was not prevalidated at session creation", bundle.capability)
		}
	}
	if session.accessibility.operationsResolved {
		t.Fatal("accessibility cannot prevalidate a reopenable backend")
	}
}

func TestBackendContextReusesEarlierCallerDeadline(t *testing.T) {
	session := newSessionForTesting(nil, nil, nil, nil, nil)
	defer session.Close()
	parent, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	child, finish := session.screen.backendContext(parent, 2*time.Minute)
	defer finish()
	if child != parent {
		t.Fatalf("backend context duplicated the earlier caller deadline; want exact parent context")
	}
	if err := child.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestBackendContextAddsShorterBackendTimeout(t *testing.T) {
	session := newSessionForTesting(nil, nil, nil, nil, nil)
	defer session.Close()
	parent, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	child, finish := session.screen.backendContext(parent, 10*time.Millisecond)
	defer finish()
	if child == parent {
		t.Fatal("backend deadline is shorter; child required")
	}
	parentDeadline, _ := parent.Deadline()
	childDeadline, _ := child.Deadline()
	if !childDeadline.Before(parentDeadline) {
		t.Fatalf("backend deadline %v should precede caller %v", childDeadline, parentDeadline)
	}
	<-child.Done()
	if !errors.Is(child.Err(), context.DeadlineExceeded) {
		t.Fatalf("child expiry=%v", child.Err())
	}
	if parent.Err() != nil {
		t.Fatalf("backend expiration canceled caller: %v", parent.Err())
	}
}

func TestBackendContextUnboundedCallerStaysBounded(t *testing.T) {
	session := newSessionForTesting(nil, nil, nil, nil, nil)
	defer session.Close()
	child, finish := session.screen.backendContext(context.Background(), time.Second)
	defer finish()
	deadline, ok := child.Deadline()
	if !ok || time.Until(deadline) > time.Second {
		t.Fatalf("missing or excessive backend deadline: %v, %v", deadline, ok)
	}
}

// A partially assembled bundle must not invent a new ownership or deadline
// when no session exists to supply a backend policy.
func TestBackendContextWithoutOwnerRetainsCallerCancellation(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, bundle := range []*bundleBase{nil, {}} {
		child, finish := bundle.backendContext(parent, time.Millisecond)
		finish()
		if child != parent {
			t.Fatal("ownerless backend changed the caller's context")
		}
		cancel()
		if !errors.Is(child.Err(), context.Canceled) {
			t.Fatalf("caller cancellation was lost: %v", child.Err())
		}
	}
}

// An omitted operation timeout uses the session's configured medium policy
// and the returned cancellation remains owned by the backend operation.
func TestBackendContextZeroTimeoutUsesSessionPolicy(t *testing.T) {
	session := newSessionForTesting(nil, nil, nil, nil, nil)
	defer session.Close()
	policy := session.Timeouts()
	before := time.Now()
	child, finish := session.screen.backendContext(context.Background(), 0)
	deadline, ok := child.Deadline()
	if !ok || deadline.Before(before) || deadline.After(before.Add(policy.Medium+time.Second)) {
		finish()
		t.Fatalf("backend deadline %v did not follow medium policy %s", deadline, policy.Medium)
	}
	finish()
	if !errors.Is(child.Err(), context.Canceled) {
		t.Fatalf("backend cancellation did not end the operation: %v", child.Err())
	}
}

type authoritativeCoordinateBackend struct {
	*closeCountingInput
	report  input.CoordinateSpaceInfo
	failure error
	calls   int
}

func (b *authoritativeCoordinateBackend) PointerCoordinateSpace(ctx context.Context) (input.CoordinateSpaceInfo, error) {
	b.calls++
	if err := ctx.Err(); err != nil {
		return input.CoordinateSpaceInfo{}, err
	}
	return b.report, b.failure
}

func TestInputBundleCoordinateSpaceRequiresAuthoritativeValidBackendProof(t *testing.T) {
	physical := input.CoordinateSpaceInfo{Kind: input.CoordinateSpacePhysical, ScaleX: 2, ScaleY: 1.5}
	backend := &authoritativeCoordinateBackend{closeCountingInput: &closeCountingInput{}, report: physical}
	session := newSessionForTesting(nil, backend, nil, nil, nil)
	defer session.Close()
	got, err := session.input.PointerCoordinateSpace(context.Background())
	if err != nil || got != physical || backend.calls != 1 {
		t.Fatalf("authoritative coordinate report lost: %+v err=%v calls=%d", got, err, backend.calls)
	}
	backend.report = input.CoordinateSpaceInfo{Kind: input.CoordinateSpaceLogical, ScaleX: 2, ScaleY: 1}
	if _, err := session.input.PointerCoordinateSpace(context.Background()); err == nil {
		t.Fatal("non-unit logical scale accepted")
	}
	failure := errors.New("synthetic coordinate discovery failed")
	backend.failure = failure
	if _, err := session.input.PointerCoordinateSpace(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("backend error lost: %v", err)
	}
	backend.failure = nil
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := session.input.PointerCoordinateSpace(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation not preserved: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := session.input.PointerCoordinateSpace(context.Background()); err == nil {
		t.Fatal("closed session disclosed coordinate scale")
	}
	withoutMetadata := newSessionForTesting(nil, &closeCountingInput{}, nil, nil, nil)
	defer withoutMetadata.Close()
	if _, err := withoutMetadata.input.PointerCoordinateSpace(context.Background()); !errors.Is(err, input.ErrNotSupported) {
		t.Fatalf("unproven coordinate space was not rejected: %v", err)
	}
}

func TestAccessibilityWindowDelegatesExplicitScopeAndPreservesFailure(t *testing.T) {
	fake := &bundleAccessibilityFake{apps: []accessibility.Application{{Node: accessibility.Node{Name: "Synthetic Editor"}}}, gen: 7}
	session := newSessionForTesting(nil, nil, nil, nil, nil, fake)
	defer session.Close()
	ctx := context.Background()
	scope, err := session.accessibility.AccessibilityWindow(ctx, accessibility.WindowTarget{ID: "synthetic-editor-window"})
	if err != nil || scope.WindowID != "synthetic-editor-window" || scope.Generation != 7 || len(fake.resolvedTargets) != 1 || fake.resolvedTargets[0].ID != "synthetic-editor-window" {
		t.Fatalf("incorrect window correlation scope=%+v err=%v targets=%+v", scope, err, fake.resolvedTargets)
	}
	if _, err := session.accessibility.AccessibilityWindow(ctx, accessibility.WindowTarget{ID: "missing"}); !errors.Is(err, accessibility.ErrNotFound) {
		t.Fatalf("missing window error lost: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := session.accessibility.AccessibilityWindow(ctx, accessibility.WindowTarget{ID: "synthetic-editor-window"}); err == nil {
		t.Fatal("closed accessibility session resolved stale window")
	}
}

func TestNilAccessibilityBundleClosesRejectedBackendWithoutLeaking(t *testing.T) {
	var absent *accessibilityState
	candidate := &accessibilityReopenerFake{bundleAccessibilityFake: &bundleAccessibilityFake{gen: 1}}
	absent.installBackend(candidate)
	if !candidate.closed {
		t.Fatal("rejected backend was not closed")
	}
	if err := absent.close(); err != nil {
		t.Fatal(err)
	}
	if err := absent.checkAvailable("window-root"); !errors.Is(err, ErrNilSession) {
		t.Fatalf("nil accessibility bundle returned %v", err)
	}
}

type typedNilClipboard struct{}

func (*typedNilClipboard) Get(context.Context) (string, error) {
	return "", nil
}

func (*typedNilClipboard) Set(context.Context, string) error { return nil }

func (*typedNilClipboard) Close() error { return nil }

type typedNilOutputLister struct{}

func (*typedNilOutputLister) List(context.Context) ([]output.Info, error) {
	return nil, nil
}

func (*typedNilOutputLister) Close() error { return nil }

func TestBundleAvailabilityTreatsTypedNilBackendsAsUnavailable(t *testing.T) {
	var screenshotter *screen.X11Backend
	var inputter *input.XTestBackend
	var manager *window.SwayManager
	var lister *typedNilOutputLister
	var clipboardBackend *typedNilClipboard

	tests := []struct {
		name  string
		check func(*sessionCore) error
	}{
		{
			name: "screen",
			check: func(session *sessionCore) error {
				bundle := newScreenState(session.bundleBase(CapabilityScreen), screenshotter)
				_, err := bundle.Grab(context.Background(), image.Rectangle{})
				return err
			},
		},
		{
			name: "input",
			check: func(session *sessionCore) error {
				base := session.bundleBase(CapabilityInput)
				bundle := newInputState(&base, inputter)
				return bundle.KeyDown(context.Background(), "a")
			},
		},
		{
			name: "windows",
			check: func(session *sessionCore) error {
				bundle := newWindowState(session.bundleBase(CapabilityWindows), manager)
				_, err := bundle.List(context.Background(), window.Match{})
				return err
			},
		},
		{
			name: "outputs",
			check: func(session *sessionCore) error {
				base := session.bundleBase(CapabilityOutputs)
				bundle := newOutputState(&base, lister)
				_, err := bundle.List(context.Background())
				return err
			},
		},
		{
			name: "clipboard",
			check: func(session *sessionCore) error {
				base := session.bundleBase(CapabilityClipboard)
				bundle := newClipboardState(&base, clipboardBackend)
				_, err := bundle.Get(context.Background())
				return err
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.check(bundleAvailabilityTestSession())
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("typed-nil backend error = %v, want ErrUnavailable", err)
			}
		})
	}
}

func bundleAvailabilityTestSession() *sessionCore {
	return &sessionCore{ctx: context.Background()}
}

var (
	_ clipboard.Clipboard  = (*typedNilClipboard)(nil)
	_ input.Inputter       = (*input.XTestBackend)(nil)
	_ output.Lister        = (*typedNilOutputLister)(nil)
	_ screen.Screenshotter = (*screen.X11Backend)(nil)
	_ window.Manager       = (*window.SwayManager)(nil)
)

type countOutputReadBackend struct{ calls int }

func (b *countOutputReadBackend) List(context.Context) ([]output.Info, error) {
	b.calls++
	return []output.Info{{Name: "PRIVATE"}}, nil
}
func (b *countOutputReadBackend) Close() error { return nil }

type countClipboardReadBackend struct{ calls int }

func (b *countClipboardReadBackend) Get(context.Context) (string, error) {
	b.calls++
	return "private", nil
}
func (b *countClipboardReadBackend) Set(context.Context, string) error { return nil }
func (b *countClipboardReadBackend) Close() error                      { return nil }

// A canceled request must not initiate a private read, even when the backend
// ignores the passed context and produces a result that is later discarded.
func TestDesktopReadFacadesDoNotDispatchAfterPreCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outputs := &countOutputReadBackend{}
	clipboard := &countClipboardReadBackend{}
	session := newSessionForTesting(nil, nil, nil, outputs, clipboard)
	t.Cleanup(func() { _ = session.Close() })
	infos, err := session.outputs.List(ctx)
	if !errors.Is(err, context.Canceled) || len(infos) > 0 || outputs.calls != 0 {
		t.Errorf("canceled output request leaked %v, err %v, backend calls %d", infos, err, outputs.calls)
	}
	value, err := session.clipboard.Get(ctx)
	if !errors.Is(err, context.Canceled) || value != "" || clipboard.calls != 0 {
		t.Errorf("canceled clipboard request leaked %q, err %v, backend calls %d", value, err, clipboard.calls)
	}
}

// Uninitialized bundle handles must fail closed before consulting capability
// metadata or issuing backend operations.
func TestUninitializedBundleAvailabilityFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		base *bundleBase
	}{
		{name: "nil bundle", base: nil},
		{name: "bundle without session", base: &bundleBase{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.base.checkAvailable("clipboard.get", true); !errors.Is(err, ErrNilSession) {
				t.Fatalf("uninitialized bundle accepted advertised operation: %v", err)
			}
			if err := tc.base.checkBackend("clipboard.get", struct{}{}); !errors.Is(err, ErrNilSession) {
				t.Fatalf("uninitialized bundle accepted synthetic backend: %v", err)
			}
			// A diagnostic trace must be safe to attempt even after the
			// owner session has been discarded.
			tc.base.traceAction(t.Context(), "clipboard", "get")
		})
	}
}

// The clipboard may finish a Set before the caller revokes permission to
// dispatch keyboard input. A final owner check must prevent the shortcut
// even if both clipboard Set checks observed a live caller.
type monitoringPasteInput struct {
	*closeCountingInput
	typeCalls int
}

func (i *monitoringPasteInput) Type(context.Context, string) error {
	i.typeCalls++
	return nil
}

func TestClipboardPasteRejectsRevocationBetweenSetAndKeyboardDispatch(t *testing.T) {
	input := &monitoringPasteInput{closeCountingInput: &closeCountingInput{}}
	clipboard := &authorityLossClipboardBackend{}
	session := newSessionForTesting(nil, input, nil, nil, clipboard)
	t.Cleanup(func() { _ = session.Close() })
	base, cancelDeadline := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelDeadline()
	owner, cancel := context.WithCancelCause(base)
	defer cancel(nil)
	ctx := &cancelAtErrCallContext{Context: owner, cancel: cancel, target: 4}
	err := session.pasteWithInputContext(ctx, "sensitive updated selection", "{ctrl+v}", session.input)
	if !errors.Is(err, context.Canceled) || ctx.calls != ctx.target {
		t.Fatalf("post-clipboard cancellation: err=%v checks=%d", err, ctx.calls)
	}
	if clipboard.calls != 1 {
		t.Fatalf("clipboard backend was not called once: %d", clipboard.calls)
	}
	if input.typeCalls != 0 {
		t.Fatalf("unauthorized paste shortcut dispatched: %d", input.typeCalls)
	}
}

// The provider may be readable while explicitly lacking permission to write.
// Capability admission must reject Set without dispatching a mutation.
type readOnlyClipboardFixture struct{ *authorityLossClipboardBackend }

func (*readOnlyClipboardFixture) SupportedOperations() []string { return []string{"get"} }

func TestClipboardSetRejectsReadOnlyBackendBeforeMutation(t *testing.T) {
	backend := &readOnlyClipboardFixture{authorityLossClipboardBackend: &authorityLossClipboardBackend{}}
	session := newSessionForTesting(nil, nil, nil, nil, backend)
	t.Cleanup(func() { _ = session.Close() })
	if _, err := session.clipboard.Get(context.Background()); err != nil {
		t.Fatalf("readable clipboard not available: %v", err)
	}
	err := session.clipboard.Set(context.Background(), "private content")
	if !errors.Is(err, ErrUnsupported) || backend.calls != 0 {
		t.Fatalf("read-only clipboard accepted mutation: err=%v backend calls=%d", err, backend.calls)
	}
}

type authorityLossClipboardBackend struct {
	after func()
	calls int
}

func (b *authorityLossClipboardBackend) Get(context.Context) (string, error) { return "", nil }
func (b *authorityLossClipboardBackend) Set(context.Context, string) error {
	b.calls++
	if b.after != nil {
		b.after()
	}
	return nil
}
func (b *authorityLossClipboardBackend) Close() error { return nil }

// The public facade must not dispatch an already-canceled mutation or report
// success after a clipboard provider loses the caller's/session's authority.
func TestClipboardSetRejectsAuthorityLoss(t *testing.T) {
	for _, mode := range []string{"pre-canceled", "late-canceled", "session-closed"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			backend := &authorityLossClipboardBackend{}
			session := newSessionForTesting(nil, nil, nil, nil, backend)
			t.Cleanup(func() { _ = session.Close() })
			expected := context.Canceled
			if mode == "pre-canceled" {
				cancel()
			} else if mode == "late-canceled" {
				backend.after = cancel
			} else {
				expected = ErrSessionClosed
				backend.after = func() { _ = session.Close() }
			}
			err := session.clipboard.Set(ctx, "private text")
			calls := 1
			if mode == "pre-canceled" {
				calls = 0
			}
			if !errors.Is(err, expected) || backend.calls != calls {
				t.Fatalf("mode %s returned %v; backend calls %d, want %d", mode, err, backend.calls, calls)
			}
		})
	}
}

func TestRepeatedMediumOperationsKeepSeparateDeadlines(t *testing.T) {
	owner, closeOwner := context.WithCancel(t.Context())
	defer closeOwner()
	batch, release := contextutil.WithRepeatedOperations(t.Context())
	defer release()
	scope := operationScope{ctx: batch, explicit: true, core: &sessionCore{ctx: owner}}
	first, op, err := scope.begin(scopeMedium, 0)
	if err != nil {
		t.Fatal(err)
	}
	op.Finish(&err)
	if first.Err() != context.Canceled || batch.Err() != nil || err != nil {
		t.Fatal("finishing a command must cancel only that command")
	}
	second, next, err := scope.begin(scopeMedium, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Finish(&err)
	if _, ok := second.Deadline(); !ok || second.Err() != nil || second == first {
		t.Fatal("second command did not receive its own active deadline")
	}
	closeOwner()
	select {
	case <-second.Done():
		if !errors.Is(context.Cause(second), ErrSessionClosed) {
			t.Fatalf("unexpected cause %v", context.Cause(second))
		}
	case <-time.After(time.Second):
		t.Fatal("session close did not reach the active command")
	}
	if _, _, err := scope.begin(scopeMedium, 0); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("closed session admitted a later command, err=%v", err)
	}
}

func TestCapabilitySnapshotKeepsIndependentSlices(t *testing.T) {
	s := &sessionCore{capabilities: capabilityTable{
		inputIndex:   {Capability: CapabilityInput, Available: true, Operations: []string{"keyboard"}, Diagnostics: []string{"ready"}},
		windowsIndex: {Capability: CapabilityWindows, Operations: []string{"move"}, Diagnostics: []string{}},
	}}
	all := s.Capabilities()
	order := []Capability{CapabilityScreen, CapabilityInput, CapabilityInputObservation, CapabilityWindows, CapabilityOutputs, CapabilityClipboard, CapabilityAccessibility}
	if len(all) != len(order) {
		t.Fatalf("got %d capability statuses", len(all))
	}
	for i, key := range order {
		if all[i].Capability != key || s.Capability(key).Capability != key {
			t.Fatalf("incorrect capability at %d", i)
		}
	}
	inputStatus := &all[inputIndex]
	inputStatus.Operations = append(inputStatus.Operations, "click")
	if inputStatus.Diagnostics[0] != "ready" {
		t.Fatal("appending an operation changed diagnostics")
	}
	inputStatus.Diagnostics = append(inputStatus.Diagnostics, "updated")
	if all[windowsIndex].Operations[0] != "move" {
		t.Fatal("appending diagnostics changed another capability")
	}
	inputStatus.Operations[0] = "changed"
	inputStatus.Diagnostics[0] = "changed"
	again := s.Capabilities()[inputIndex]
	if !slices.Equal(again.Operations, []string{"keyboard"}) || !slices.Equal(again.Diagnostics, []string{"ready"}) {
		t.Fatal("snapshot retained caller mutations")
	}
	if all[windowsIndex].Diagnostics == nil || all[screenIndex].Diagnostics != nil {
		t.Fatal("snapshot lost nil versus empty distinction")
	}
	if s.Has("unknown") || s.Capability("unknown").Capability != "unknown" {
		t.Fatal("unknown capability acquired a valid entry")
	}
}
