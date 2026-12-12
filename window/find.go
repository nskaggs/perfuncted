package window

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/util"
)

func clampPoll(poll time.Duration) time.Duration {
	if poll <= 0 {
		return 10 * time.Millisecond
	}
	return poll
}

func find(ctx context.Context, m Manager, match Matcher, label string) (Info, error) {
	if err := util.CheckAvailable("window", m); err != nil {
		return Info{}, err
	}
	ctx = contextutil.Default(ctx)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return Info{}, err
	}
	for w, err := range m.IterateWindows(ctx) {
		if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
			return Info{}, ctxErr
		}
		if err != nil {
			return Info{}, err
		}
		if match.Matches(w) {
			return w, nil
		}
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return Info{}, err
	}
	return Info{}, fmt.Errorf("window matching %q not found: %w", label, ErrWindowNotFound)
}

// FindByTitle returns the first window whose title contains substr
// (case-insensitive). Error messages are standardized for callers.
func FindByTitle(ctx context.Context, m Manager, substr string) (Info, error) {
	if strings.TrimSpace(substr) == "" {
		return Info{}, fmt.Errorf("window: empty title selector: %w", ErrInvalidArgument)
	}
	return find(ctx, m, CompileMatch(Match{TitleContains: substr}), substr)
}

// FindByID returns the window with the given stable ID.
func FindByID(ctx context.Context, m Manager, id uint64) (Info, error) {
	if sway, ok := m.(*SwayManager); ok && sway != nil {
		return sway.findWindowInCurrentTree(ctx, id)
	}
	return find(ctx, m, CompileMatch(Match{ID: &id}), fmt.Sprintf("id=%d", id))
}

// WaitForMatchClose blocks until no window matches match, or ctx expires.
func WaitForMatchClose(ctx context.Context, m Manager, match Match, poll time.Duration) error {
	if err := match.Validate(); err != nil {
		return err
	}
	ctx = contextutil.Default(ctx)
	if err := util.CheckAvailable("window", m); err != nil {
		return err
	}
	compiled := CompileMatch(match)
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()

	for {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return fmt.Errorf("wait for window close %q: %w", match.String(), err)
		}
		// An absent window is successful completion, not an exceptional
		// lookup failure. Avoid building an unused formatted not-found error
		// (and a timer) for the common already-closed case.
		found := false
		for w, err := range m.IterateWindows(ctx) {
			if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
				return fmt.Errorf("wait for window close %q: %w", match.String(), ctxErr)
			}
			if err != nil {
				return err
			}
			if compiled.Matches(w) {
				found = true
				break
			}
		}
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return fmt.Errorf("wait for window close %q: %w", match.String(), err)
		}
		if !found {
			return nil
		}
		if ticker == nil {
			ticker = time.NewTicker(clampPoll(poll))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for window close %q: %w", match.String(), contextutil.ErrorWithCause(ctx))
		case <-ticker.C:
		}
	}
}
