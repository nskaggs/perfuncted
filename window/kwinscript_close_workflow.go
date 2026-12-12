//go:build linux

package window

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/godbus/dbus/v5"
)

type kwinCloseScriptKey struct{}

type kwinCloseRequest struct {
	ctx   context.Context //nolint:containedctx // Admission uses the deadline of this exact command.
	id    string
	reply chan string
}

type kwinCloseScript struct {
	ctx      context.Context //nolint:containedctx // The compositor script has the same lifetime as the workflow.
	startup  context.Context //nolint:containedctx // Checked startup uses the first close's deadline.
	manager  *KWinScriptManager
	requests chan *kwinCloseRequest
	ready    chan struct{}
	finished chan struct{}
	done     chan struct{}
	err      error

	mu     sync.Mutex
	active *kwinCloseRequest
}

// WithCloseScript lets a serial close workflow reuse one authenticated script.
// Call finish once after the workflow returns and before closing the backend.
func (k *KWinScriptManager) WithCloseScript(ctx context.Context) (context.Context, func() error) {
	if k == nil || k.desktopOwner == "" {
		return ctx, nil
	}
	script := &kwinCloseScript{
		ctx:      ctx,
		manager:  k,
		requests: make(chan *kwinCloseRequest),
		ready:    make(chan struct{}),
		finished: make(chan struct{}),
		done:     make(chan struct{}),
	}
	return context.WithValue(ctx, kwinCloseScriptKey{}, script), script.finish
}

func (s *kwinCloseScript) finish() error {
	close(s.finished)
	if s.startup == nil {
		return nil
	}
	<-s.done
	return s.err
}

func (s *kwinCloseScript) request(ctx context.Context, manager *KWinScriptManager, id string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.manager != manager {
		return "", errors.New("window/kwinscript: close workflow backend changed")
	}
	if s.startup == nil {
		s.startup = ctx
		go s.run()
	}
	request := &kwinCloseRequest{ctx: ctx, id: id, reply: make(chan string, 1)}
	select {
	case s.requests <- request:
	case <-ctx.Done():
		return "", ctx.Err()
	case <-s.done:
		return "", errors.Join(errors.New("window/kwinscript: close workflow ended before request"), s.err)
	}
	select {
	case result := <-request.reply:
		return result, ctx.Err()
	case <-ctx.Done():
		return "", ctx.Err()
	case <-s.done:
		return "", errors.Join(errors.New("window/kwinscript: close workflow ended before acknowledgment"), s.err)
	}
}

func (s *kwinCloseScript) run() {
	defer close(s.done)
	owner := s.manager.desktopOwner
	result, err := s.manager.runScriptTransaction(s.ctx, kwinScriptOptions{expectedOwner: &owner, closeScript: s}, func(destination, iface string) string {
		return fmt.Sprintf(kwinCloseWorkflowScript, destination, iface, "false", "selected = w;",
			strconv.IntSize-1, kwinScriptErrorPrefix, kwinScriptErrorPrefix)
	})
	if result == kwinScriptIdentityChangedResult {
		err = errors.Join(err, errors.New("window/kwinscript: close workflow compositor changed"))
	}
	s.err = err
}

// NextClose acknowledges the preceding request before admitting a new one.
// KWin can call this during script startup. Wait for the checked run reply
// before giving it permission to change any window.
func (r *pfReceiver) NextClose(sender dbus.Sender, result string) (string, *dbus.Error) {
	if string(sender) != r.owner || r.closeScript == nil {
		return "", dbus.NewError("org.freedesktop.DBus.Error.AccessDenied", []any{"unexpected KWin close workflow callback"})
	}
	s := r.closeScript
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
		s.active.reply <- result
		s.active = nil
	}
	select {
	case request := <-s.requests:
		if request.ctx.Err() != nil {
			return "", nil
		}
		s.active = request
		return request.id, nil
	case <-s.finished:
		return "", nil
	case <-s.ctx.Done():
		return "", nil
	}
}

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
