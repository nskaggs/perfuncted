//go:build linux

package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
)

type kwinWorkflowKey struct{}

type kwinStateAction uint8

const (
	kwinStateMinimize kwinStateAction = iota + 1
	kwinStateMaximize
	kwinStateFullscreen
	kwinStateUnfullscreen
	kwinStateRestore
	kwinActionClose
)

func workflowStateAction(action string) kwinStateAction {
	switch action {
	case kwinMinimizeAction:
		return kwinStateMinimize
	case kwinMaximizeAction:
		return kwinStateMaximize
	case kwinFullscreenAction(true):
		return kwinStateFullscreen
	case kwinFullscreenAction(false):
		return kwinStateUnfullscreen
	case kwinRestoreAction:
		return kwinStateRestore
	default:
		return 0
	}
}

type kwinWorkflowRequest struct {
	ctx   context.Context //nolint:containedctx // Admission uses the deadline of this exact command.
	value string
	reply chan string
}

type kwinWorkflow struct {
	ctx      context.Context //nolint:containedctx // The compositor script has the same lifetime as the workflow.
	startup  context.Context //nolint:containedctx // Checked startup uses the first command's deadline.
	manager  *KWinScriptManager
	actions  bool
	requests chan kwinWorkflowRequest
	ready    chan struct{}
	finished chan struct{}
	done     chan struct{}
	err      error
	stop     sync.Once

	mu     sync.Mutex
	active chan<- string
}

// WithCloseScript lets a serial close workflow reuse one authenticated script.
// Call finish once after the workflow returns and before closing the backend.
func (k *KWinScriptManager) WithCloseScript(ctx context.Context) (context.Context, func() error) {
	return k.withWindowWorkflow(ctx, false)
}

// WithActionScript lets serial state changes and exact-ID closes share one
// authenticated script. Call finish before closing k.
func (k *KWinScriptManager) WithActionScript(ctx context.Context) (context.Context, func() error) {
	return k.withWindowWorkflow(ctx, true)
}

func (k *KWinScriptManager) withWindowWorkflow(ctx context.Context, actions bool) (context.Context, func() error) {
	if k == nil || k.desktopOwner == "" {
		return ctx, nil
	}
	script := &kwinWorkflow{
		ctx:      ctx,
		manager:  k,
		actions:  actions,
		requests: make(chan kwinWorkflowRequest),
		ready:    make(chan struct{}),
		finished: make(chan struct{}),
		done:     make(chan struct{}),
	}
	return context.WithValue(ctx, kwinWorkflowKey{}, script), script.finish
}

func (s *kwinWorkflow) finish() error {
	s.stop.Do(func() { close(s.finished) })
	if s.startup == nil {
		return nil
	}
	<-s.done
	return s.err
}

func (s *kwinWorkflow) stopped() bool {
	select {
	case <-s.finished:
		return true
	default:
		return false
	}
}

func (s *kwinWorkflow) request(ctx context.Context, manager *KWinScriptManager, value string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.manager != manager {
		return "", errors.New("window/kwinscript: window workflow backend changed")
	}
	if s.startup == nil {
		s.startup = ctx
		go s.run()
	}
	request := kwinWorkflowRequest{ctx: ctx, value: value, reply: make(chan string, 1)}
	select {
	case s.requests <- request:
	case <-ctx.Done():
		return "", ctx.Err()
	case <-s.done:
		return "", errors.Join(errors.New("window/kwinscript: window workflow ended before request"), s.err)
	}
	select {
	case result := <-request.reply:
		return result, ctx.Err()
	case <-ctx.Done():
		return "", ctx.Err()
	case <-s.done:
		return "", errors.Join(errors.New("window/kwinscript: window workflow ended before acknowledgment"), s.err)
	}
}

func (s *kwinWorkflow) run() {
	defer close(s.done)
	owner := s.manager.desktopOwner
	result, err := s.manager.runScriptTransaction(s.ctx, kwinScriptOptions{expectedOwner: &owner, workflow: s}, func(f *os.File, destination, iface string) (int, error) {
		if s.actions {
			return fmt.Fprintf(f, kwinActionWorkflowScript, destination, iface, strconv.IntSize-1, kwinScriptIdentityChangedResult, kwinScriptFoundResult,
				kwinStateMinimize, kwinMinimizeAction,
				kwinStateMaximize, kwinMaximizeAction,
				kwinStateFullscreen, kwinFullscreenAction(true),
				kwinStateUnfullscreen, kwinFullscreenAction(false),
				kwinStateRestore, kwinRestoreAction,
				kwinActionClose, kwinScriptErrorPrefix)
		}
		return fmt.Fprintf(f, kwinCloseWorkflowScript, destination, iface, "false", "selected = w;",
			strconv.IntSize-1, kwinScriptErrorPrefix, kwinScriptErrorPrefix)
	})
	if result == kwinScriptIdentityChangedResult {
		err = errors.Join(err, errors.New("window/kwinscript: window workflow compositor changed"))
	}
	s.err = err
}

// nextWindowAction acknowledges the preceding request before admitting a new one.
// KWin can call this during script startup. Wait for the checked run reply
// before giving it permission to change any window.
func (r *pfReceiver) nextWindowAction(sender dbus.Sender, result string) (string, *dbus.Error) {
	if string(sender) != r.owner || r.workflow == nil {
		return "", dbus.NewError("org.freedesktop.DBus.Error.AccessDenied", []any{"unexpected KWin window workflow callback"})
	}
	s := r.workflow
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.ready:
	case <-s.finished:
		return "", nil
	case <-s.ctx.Done():
		return "", nil
	}
	if s.active != nil {
		s.active <- result
		s.active = nil
	}
	select {
	case request := <-s.requests:
		if request.ctx.Err() != nil {
			return "", nil
		}
		s.active = request.reply
		return request.value, nil
	case <-s.finished:
		return "", nil
	case <-s.ctx.Done():
		return "", nil
	}
}

func (s *kwinWorkflow) changeState(ctx context.Context, manager *KWinScriptManager, expected Info, action kwinStateAction) (string, error) {
	if expected.KWinOwner != manager.desktopOwner {
		return kwinScriptIdentityChangedResult, nil
	}
	request, err := json.Marshal(struct {
		ID     string
		PID    int32
		App    string
		Class  string
		Action kwinStateAction
	}{expected.StableID(), expected.PID, expected.AppID, expected.Class, action})
	if err != nil {
		return "", err
	}
	return s.request(ctx, manager, string(request))
}

func scriptActionOpcode(action string) kwinStateAction {
	switch action {
	case "minimize":
		return kwinStateMinimize
	case "maximize":
		return kwinStateMaximize
	case "fullscreen":
		return kwinStateFullscreen
	case "unfullscreen":
		return kwinStateUnfullscreen
	case "restore":
		return kwinStateRestore
	case "close":
		return kwinActionClose
	default:
		return 0
	}
}

// ActionScriptByID resolves an exact ID and applies the action in the same
// compositor callback. Callers operating on a previously resolved handle must
// use the matching-window methods, which revalidate that handle's identity.
func (k *KWinScriptManager) ActionScriptByID(ctx context.Context, id, action string) (bool, error) {
	workflow, ok := ctx.Value(kwinWorkflowKey{}).(*kwinWorkflow)
	if !ok || !workflow.actions || workflow.stopped() || len(id) != 38 || id[0] != '{' || id[37] != '}' {
		return false, nil
	}
	opcode := scriptActionOpcode(action)
	if opcode == 0 {
		return false, nil
	}
	request, err := json.Marshal(struct {
		ID     string
		Action kwinStateAction
	}{id, opcode})
	if err != nil {
		return true, err
	}
	result, err := workflow.request(ctx, k, string(request))
	if err != nil {
		return true, err
	}
	if opcode == kwinActionClose && result != "" && !strings.HasPrefix(result, kwinScriptErrorPrefix) {
		if result != kwinScriptFoundResult+id {
			return true, errors.New("window/kwinscript: close acknowledgment identity changed")
		}
		return true, nil
	}
	return true, kwinActionResultByID(id, result)
}

// Only the native UUID is immutable for the lifetime of a window. Recheck
// membership, type and uniqueness for each action, even on a cache hit.
const kwinActionWorkflowScript = `
var nativeIDs = typeof WeakMap === 'function' ? new WeakMap() : null;
function findWindow(target) {
    var wins = (typeof workspace.windowList === 'function') ? workspace.windowList() : workspace.clientList();
    var w = null;
    for (var i = 0, n = wins.length; i < n; i++) {
        var candidate = wins[i];
        var id = nativeIDs ? nativeIDs.get(candidate) : undefined;
        if (typeof id === 'undefined') {
            var internal = candidate.internalId;
            if (typeof internal === 'undefined') {
                id = String(candidate.windowId);
            } else {
                id = String(internal);
                if (nativeIDs) nativeIDs.set(candidate, id);
            }
        }
        if (id !== target || !candidate.normalWindow) continue;
        if (w) throw new Error('duplicate window identity');
        w = candidate;
    }
    return w;
}
function advance(prior) {
    callDBus(%q, '/', %q, 'NextWindowAction', prior, function(message) {
        if (!message) return;
        var result = '';
        try {
            var request = JSON.parse(message);
            var w = findWindow(request.ID);
            if (w) {
                ` + kwinCheckWindowGeometry + `
                var pid = Number(w.pid) || 0;
                if (typeof request.PID === 'undefined' && (!Number.isInteger(pid) || pid < 0 || pid > 2147483647)) {
                    throw new Error('invalid window PID');
                }
                if (typeof request.PID !== 'undefined' && (pid !== request.PID ||
                    String(w.resourceName || '') !== request.App || String(w.resourceClass || '') !== request.Class)) {
                    result = %q;
                } else {
                    result = %q;
                    switch (request.Action) {
                    case %d: %s break;
                    case %d: %s break;
                    case %d: %s break;
                    case %d: %s break;
                    case %d: %s break;
                    case %d: w.closeWindow(); result += request.ID; break;
                    default: throw new Error('unsupported window action');
                    }
                }
            }
        } catch (e) { result = %q + String(e); }
        advance(result);
    });
}
advance('');
`

const kwinCloseWorkflowScript = `
function nextClose(prior) {
    callDBus(%q, '/', %q, 'NextClose', prior, function(target) {
        if (!target) return;
        try {
            ` + kwinWindowSnapshotRows + kwinCloseSelectedWindow + `
            nextClose(result || JSON.stringify(rows));
        } catch (e) { nextClose(%q + String(e)); }
    });
}
nextClose('');
`
