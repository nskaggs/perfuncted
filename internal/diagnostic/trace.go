package diagnostic

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

type Tracer struct {
	w      io.Writer
	logger *slog.Logger
	delay  time.Duration
	// outputMu keeps history and output in the same order. History readers
	// only take historyMu, so a slow output sink cannot block diagnostics.
	outputMu  sync.Mutex
	historyMu sync.Mutex
	history   []string
}

const traceHistoryLimit = 256

func NewTracer(w io.Writer, logger *slog.Logger, delay time.Duration) *Tracer {
	if w == nil && logger == nil {
		return nil
	}
	return &Tracer{w: w, logger: logger, delay: delay}
}

func (t *Tracer) Tracef(ctx context.Context, action, format string, args ...any) {
	if t == nil || (t.w == nil && t.logger == nil) {
		return
	}
	var msg strings.Builder
	msg.WriteString(action)
	if format != "" {
		msg.WriteByte(' ')
		fmt.Fprintf(&msg, format, args...)
	}
	t.emit(ctx, action, strings.TrimSpace(msg.String()))
}

// TraceOperation records a literal operation name without formatting arguments.
func (t *Tracer) TraceOperation(ctx context.Context, action, operation string) {
	if t == nil || (t.w == nil && t.logger == nil) {
		return
	}
	t.emit(ctx, action, strings.TrimSpace(action+" "+operation))
}

func (t *Tracer) emit(ctx context.Context, action, text string) {

	t.outputMu.Lock()
	t.historyMu.Lock()
	t.history = append(t.history, text)
	if len(t.history) > traceHistoryLimit {
		t.history = t.history[len(t.history)-traceHistoryLimit:]
	}
	t.historyMu.Unlock()
	if t.logger != nil {
		t.logger.Debug("perfuncted trace", "action", action, "message", text)
	}
	if t.w != nil {
		_, _ = fmt.Fprintln(t.w, text)
	}
	t.outputMu.Unlock()
	if t.delay > 0 {
		select {
		case <-contextutil.Default(ctx).Done():
		case <-time.After(t.delay):
		}
	}
}

func (t *Tracer) Recent() []string {
	if t == nil {
		return nil
	}
	t.historyMu.Lock()
	defer t.historyMu.Unlock()
	return append([]string(nil), t.history...)
}
