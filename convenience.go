package perfuncted

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/keymap"
	"github.com/nskaggs/perfuncted/v2/internal/sessioninput"
	"github.com/nskaggs/perfuncted/v2/internal/sessionwindow"
	"github.com/nskaggs/perfuncted/v2/window"
)

// OpenDefault opens a session requiring input and no other capabilities by
// default. Explicit optional input remains optional. Startup uses the selected
// target's startup timeout. Wayland authorization may be requested at startup.
func openDefault(opts ...Option) (*sessionCore, error) {
	cfg := openConfig{target: targetSelection{kind: TargetHost}}
	for _, opt := range opts {
		if opt != nil {
			if err := opt(&cfg); err != nil {
				return nil, err
			}
		}
	}
	if cfg.requests[inputIndex] == unrequested {
		cfg.requests[inputIndex] = capabilityRequired
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.target.config.Timeouts.WithDefaults().Startup)
	defer cancel()
	return openSession(ctx, func(dst *openConfig) error { *dst = cfg; return nil })
}

func (s *sessionCore) WithContext(ctx context.Context) *Session {
	return (&Session{core: s}).WithContext(ctx)
}
func (s *sessionCore) WithTimeout(d time.Duration) *Session {
	return (&Session{core: s}).WithTimeout(d)
}

// Step is an immutable description of an input operation or delay.
type Step struct {
	kind  string
	text  string
	x, y  int
	delay time.Duration
}

// Type constructs a literal-text step; braces and modifiers are not parsed.
func Type(text string) Step { return Step{kind: "type-literal", text: text} }

// Key constructs a single named-key step using the portable key vocabulary.
// SendKeys is available for backend-specific key names.
func Key(name string) Step { return Step{kind: "key", text: name} }

// Hotkey constructs a chord with modifiers followed by a key.
func Hotkey(keys ...string) Step { return Step{kind: "hotkey", text: strings.Join(keys, "+")} }

// SendKeys constructs a step using the input backend's explicit key syntax.
func SendKeys(sequence string) Step { return Step{kind: "type-keys", text: sequence} }

// Click constructs a primary-button click at desktop coordinates.
func Click(x, y int) Step { return Step{kind: "click", x: x, y: y} }

// Delay constructs a cancellable pause between steps.
func Delay(d time.Duration) Step { return Step{kind: "delay", delay: d} }

// StepError identifies a failed step by its zero-based index without recording
// the step's input text. The underlying cause is available via Unwrap.
type StepError struct {
	// Index is the zero-based position of the failed step.
	Index int
	// Operation names the step without exposing its arguments.
	Operation string
	// Err retains the underlying failure.
	Err error
	// MayHaveDispatched reports that input may have reached the desktop.
	MayHaveDispatched bool
}

func (e *StepError) Error() string {
	category := "operation failed"
	switch {
	case errors.Is(e.Err, ErrInvalidArgument):
		category = "invalid argument"
	case errors.Is(e.Err, ErrUnavailable):
		category = "capability unavailable"
	case errors.Is(e.Err, ErrWindowFocusUnverified):
		category = "window focus unverified"
	case errors.Is(e.Err, ErrUnsupported):
		category = "operation unsupported"
	case errors.Is(e.Err, ErrSessionClosed):
		category = "session closed"
	case errors.Is(e.Err, ErrWindowIdentityChanged):
		category = "selected window changed"
	case errors.Is(e.Err, context.Canceled):
		category = "canceled"
	case errors.Is(e.Err, context.DeadlineExceeded):
		category = "deadline exceeded"
	}
	message := fmt.Sprintf("step %d (%s): %s", e.Index+1, e.Operation, category)
	if e.MayHaveDispatched {
		message += "; input may have been dispatched"
	}
	return message
}
func (e *StepError) Unwrap() error { return e.Err }

func validToken(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	_, known := keymap.FromString(s)
	return known
}
func (step Step) validate(ctx context.Context) error {
	switch step.kind {
	case "type-literal", "click":
		return nil
	case "type-keys":
		if input.ValidateKeySequence(ctx, step.text) == nil {
			return nil
		}
	case "delay":
		if step.delay >= 0 {
			return nil
		}
	case "key":
		if validToken(step.text) {
			return nil
		}
	case "hotkey":
		return validateHotkey(ctx, step.text)
	}
	return ErrInvalidArgument
}

func validateHotkey(ctx context.Context, chord string) error {
	if len(chord) > 256 {
		return ErrInvalidArgument
	}
	parts := strings.Split(chord, "+")
	if len(parts) < 2 || len(parts) > 5 || !validToken(parts[len(parts)-1]) {
		return ErrInvalidArgument
	}
	for _, p := range parts[:len(parts)-1] {
		switch strings.ToLower(p) {
		case "ctrl", "control", "alt", "shift", "super", "meta", "win", "logo":
		default:
			return ErrInvalidArgument
		}
	}
	if input.ValidateKeySequence(ctx, "{"+chord+"}") != nil {
		return ErrInvalidArgument
	}
	return nil
}

// Do executes steps in order against the currently focused application. It
// preflights known requirements but cannot guarantee application acceptance or
// atomic focus, and does not retry failed input.
func (s *sessionCore) Do(steps ...Step) error {
	return (&Session{core: s}).Do(steps...)
}

// Type immediately sends literal text to the currently focused application.
func (s *sessionCore) Type(text string) error { return s.Do(Type(text)) }

// Key immediately sends one named key to the currently focused application.
func (s *sessionCore) Key(name string) error { return s.Do(Key(name)) }

func keyboardStepAllowance(delay time.Duration, steps []Step) time.Duration {
	if delay <= 0 {
		return 0
	}
	var extra time.Duration
	for _, step := range steps {
		switch step.kind {
		case "type-literal", "type-keys", "atomic-keys", "key", "hotkey":
			extra = contextutil.AddTimeoutAllowance(extra, contextutil.KeyboardPacingAllowance(delay, step.text))
		}
	}
	return extra
}

// operationContext resolves a whole batch's deadline.
func (s *Session) operationContext(steps ...Step) (context.Context, contextutil.OperationCompletion, error) {
	if s == nil || s.core == nil {
		return nil, contextutil.OperationCompletion{}, ErrNilSession
	}
	if err := s.core.ensureOpen(); err != nil {
		return nil, contextutil.OperationCompletion{}, err
	}
	return s.operationScope().begin(scopeBatch, keyboardStepAllowance(s.core.input.Handle().KeyboardPacing(), steps))
}

// Do executes steps after a single shared capability preflight.
func (s *Session) Do(steps ...Step) (result error) {
	ctx, op, err := s.operationContext(steps...)
	if err != nil {
		return err
	}
	defer op.Finish(&result)
	if err = s.core.preflightSteps(ctx, steps); err != nil {
		return errors.Join(s.core.ensureOpen(), err)
	}
	return s.core.runSteps(ctx, steps)
}

func (s *sessionCore) preflightSteps(ctx context.Context, steps []Step) error {
	for i, step := range steps {
		if err := ctx.Err(); err != nil {
			return &StepError{Index: i, Operation: step.kind, Err: err}
		}
		validationErr := step.validate(ctx)
		if err := ctx.Err(); err != nil {
			return &StepError{Index: i, Operation: step.kind, Err: err}
		}
		if validationErr != nil {
			return &StepError{Index: i, Operation: step.kind, Err: validationErr}
		}
		op := "keyboard"
		switch step.kind {
		case "delay":
			continue
		case "click":
			op = "click"
		case "type-literal":
			op = sessioninput.LiteralOperation(step.text)
		}
		if s.input == nil {
			return &StepError{Index: i, Operation: step.kind, Err: &CapabilityError{Capability: CapabilityInput, Operation: op, Err: ErrUnavailable}}
		}
		if err := s.input.CheckAvailable(op); err != nil {
			return &StepError{Index: i, Operation: step.kind, Err: err}
		}
	}
	return ctx.Err()
}

func (s *sessionCore) runSteps(ctx context.Context, steps []Step) error {
	return s.runStepsChecked(ctx, steps, nil, false)
}

// A guard observes the current target immediately before each input mutation.
// A failed guard is never an input dispatch and must not trigger a retry.
func (s *sessionCore) runStepsChecked(ctx context.Context, steps []Step, guard func(context.Context) error, guardLiteral bool) error {
	for i, step := range steps {
		if guard != nil && step.kind == "type-keys" {
			if err := s.runGuardedKeys(ctx, step, i, guard, guardLiteral); err != nil {
				return err
			}
			continue
		}
		if guardLiteral && step.kind == "type-literal" && step.text != "" {
			if err := s.runGuardedLiteral(ctx, step, i, guard); err != nil {
				return err
			}
			continue
		}
		if err := s.runCheckedStep(ctx, step, i, guard); err != nil {
			return err
		}
	}
	return nil
}

func (s *sessionCore) runCheckedStep(ctx context.Context, step Step, index int, guard func(context.Context) error) *StepError {
	if err := s.ensureOpen(); err != nil {
		return &StepError{Index: index, Operation: step.kind, Err: err}
	}
	if err := ctx.Err(); err != nil {
		return &StepError{Index: index, Operation: step.kind, Err: err}
	}
	var err error
	attempted := step.kind != "delay"
	if guard != nil && attempted && step.kind != "click" {
		text := step.text
		if step.kind == "key" || step.kind == "hotkey" {
			text = "{" + text + "}"
		}
		attempted, err = s.input.GuardedType(ctx, text, step.kind == "type-literal", guard)
		if errors.Is(err, contextutil.ErrKeyboardRecipientUnverified) {
			err = errors.Join(ErrWindowFocusUnverified, err)
		}
	} else {
		if guard != nil && step.kind == "click" {
			if guardErr := guard(ctx); guardErr != nil {
				return &StepError{Index: index, Operation: step.kind, Err: guardErr}
			}
		}
		err = s.runStep(ctx, step)
	}
	if closed := s.ensureOpen(); closed != nil {
		err = errors.Join(closed, err)
	} else if ctx.Err() != nil {
		err = errors.Join(ctx.Err(), err)
	}
	if err != nil {
		return &StepError{Index: index, Operation: step.kind, Err: err, MayHaveDispatched: attempted}
	}
	return nil
}

func (s *sessionCore) runStep(ctx context.Context, step Step) error {
	var err error
	switch step.kind {
	case "type-literal":
		err = s.input.TypeLiteral(ctx, step.text)
	case "type-keys", "atomic-keys":
		err = s.input.Type(ctx, step.text)
	case "key", "hotkey":
		err = s.input.Type(ctx, "{"+step.text+"}")
	case "click":
		err = s.input.MouseClick(ctx, step.x, step.y, 1)
	case "delay":
		timer := time.NewTimer(step.delay)
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-timer.C:
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	return err
}

// ErrWindowFocusUnverified means the requested window could not be observed
// as the active window. No input is sent after this error is detected.
var ErrWindowFocusUnverified = errors.New("perfuncted: window focus cannot be verified")

// ErrWindowIdentityChanged means fresh window metadata no longer matches the
// instance selected for the batch. A batch never re-resolves a different title
// match after selection.
var ErrWindowIdentityChanged = sessionwindow.ErrIdentityChanged

// WindowTarget is a lazy, non-owning, exact-title window selector.
// It does not activate anything until Do is invoked.
type WindowTarget struct {
	view  *Session
	title string
}

// Window selects a window by exact, case-insensitive title for a targeted batch.
// Pass Require(CapabilityWindows) to Open to enable this operation.
func (s *sessionCore) Window(title string) *WindowTarget {
	return (&Session{core: s}).Window(title)
}

// Window retains the view's cancellation and timeout configuration.
func (s *Session) Window(title string) *WindowTarget {
	if s == nil {
		return &WindowTarget{title: title}
	}
	copy := *s
	return &WindowTarget{view: &copy, title: title}
}

func windowTargetIdentity(current window.Info) error {
	if !current.Active {
		return ErrWindowFocusUnverified
	}
	return nil
}

// Do resolves a unique managed window, activates it once, waits for observed
// focus, and checks fresh target metadata before each input step. Focus and
// identity observations are point-in-time checks, not atomic input ownership.
// A compositor that cannot report Active or identity fails closed. Native ID
// recycling with identical published metadata cannot be ruled out; clients
// needing stronger guarantees should use the scoped accessibility locator.
//
//nolint:gocyclo // All identity, focus, lifecycle and dispatch gates fail closed independently.
func (t *WindowTarget) Do(steps ...Step) (result error) {
	if t == nil || t.view == nil || t.view.core == nil {
		return ErrNilSession
	}
	ctx, op, err := t.view.operationContext(steps...)
	if err != nil {
		return err
	}
	defer op.Finish(&result)
	s := t.view.core
	if strings.TrimSpace(t.title) == "" {
		return fmt.Errorf("window target: empty title: %w", ErrInvalidArgument)
	}
	if preflightErr := s.preflightWindowSteps(ctx, steps, false); preflightErr != nil {
		return preflightErr
	}
	if len(steps) == 0 {
		return nil
	}
	if availabilityErr := s.windows.checkAvailable("discover"); availabilityErr != nil {
		return availabilityErr
	}
	w, err := s.windows.Find(ctx, window.Match{TitleExact: t.title})
	if err != nil {
		return err
	}
	return s.runWindowSteps(ctx, w, steps, t.view.scope.timeout, true)
}

// Do runs the same guarded batch on the originally discovered window.
func (w *Window) Do(steps ...Step) error { return w.do(true, steps...) }

// DoActive dispatches guarded steps only while this window remains active.
// It leaves activation to the caller. It checks focus before each parsed
// key action or literal grapheme. Focus can change after a check, including
// during a grapheme. StepError reports whether a failed step may have sent input.
func (w *Window) DoActive(steps ...Step) error { return w.do(false, steps...) }

func (w *Window) do(activate bool, steps ...Step) (result error) {
	if w == nil || w.state == nil || w.state.id.session == nil {
		return ErrNilSession
	}
	s := w.state.id.session
	view := &Session{core: s, scope: w.scope}
	ctx, op, err := view.operationContext(steps...)
	if err != nil {
		return err
	}
	defer op.Finish(&result)
	if preflightErr := s.preflightWindowSteps(ctx, steps, !activate); preflightErr != nil {
		return preflightErr
	}
	if len(steps) == 0 {
		return nil
	}
	return s.runWindowSteps(ctx, w.state, steps, w.scope.timeout, activate)
}

func (s *sessionCore) preflightWindowSteps(ctx context.Context, steps []Step, guardLiteral bool) error {
	if err := s.preflightSteps(ctx, steps); err != nil {
		return err
	}
	for i, step := range steps {
		if step.kind == "type-keys" {
			if _, err := windowKeySequences(ctx, step.text, guardLiteral); err != nil {
				return &StepError{Index: i, Operation: step.kind, Err: errors.Join(ErrInvalidArgument, err)}
			}
		}
		if guardLiteral && step.kind == "type-literal" {
			if err := validateGuardedLiteral(ctx, step.text); err != nil {
				return &StepError{Index: i, Operation: step.kind, Err: err}
			}
		}
		if step.kind == "click" {
			return &StepError{Index: i, Operation: step.kind, Err: fmt.Errorf("window-targeted clicks have global coordinates, not a proven window-relative target: %w", ErrUnsupported)}
		}
	}
	return nil
}

func (s *sessionCore) verifyExpectedKeyboardFocus(ctx context.Context, selected window.Info) error {
	active, err := s.windows.Find(ctx, window.Match{Active: new(true)})
	if err != nil {
		return errors.Join(ErrWindowFocusUnverified, err)
	}
	observed := active.InitialInfo()
	if selected.Backend != observed.Backend || !sessionwindow.SameIdentity(selected, observed) {
		return errors.Join(ErrWindowFocusUnverified, ErrWindowIdentityChanged)
	}
	return windowTargetIdentity(observed)
}

func (s *sessionCore) runWindowSteps(ctx context.Context, w *windowState, steps []Step, override time.Duration, activate bool) error {
	selected := w.InitialInfo()
	// An ID and title alone cannot distinguish a recycled compositor handle.
	if selected.PID == 0 && selected.AppID == "" && selected.Class == "" {
		return fmt.Errorf("window target has no independent application identity: %w", ErrUnsupported)
	}
	guard := func(ctx context.Context) error {
		info, infoErr := w.Info(ctx)
		if infoErr != nil {
			return infoErr
		}
		return windowTargetIdentity(info)
	}

	if !activate {
		backend := selected.Backend
		if _, nativeX11 := s.windows.backend().(*window.X11Backend); nativeX11 {
			backend = "x11"
		}
		ctx = contextutil.WithKeyboardRecipient(ctx, contextutil.KeyboardRecipient{
			Backend: backend, SessionID: selected.SessionID, NativeID: selected.StableID(),
			AppID: selected.AppID, Class: selected.Class, PID: selected.PID,
		})
		return s.runStepsChecked(ctx, steps, func(ctx context.Context) error {
			return s.verifyExpectedKeyboardFocus(ctx, selected)
		}, true)
	}
	if _, err := w.Info(ctx); err != nil {
		return err
	}
	if err := w.Activate(ctx); err != nil {
		return err
	}

	// Activation is asynchronous on several compositors. Wait for an observed
	// focus change; never interpret a successful activation request as focus.
	focusBudget := s.Timeouts().Short
	if override > 0 {
		focusBudget = override
	}
	focusCtx, cancelFocus := context.WithTimeout(ctx, focusBudget)
	defer cancelFocus()
	err := w.waitActive(focusCtx, s.Timeouts().Poll)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("window target activation not observed: %w: %w", ErrWindowFocusUnverified, err)
		}
		return err
	}
	// runStepsChecked checks session authority before each operation, including
	// after an activation or observation that completes during session shutdown.
	return s.runStepsChecked(ctx, steps, guard, false)
}

// Type sends literal text.
func (s *Session) Type(text string) error { return s.immediate(Type(text)) }

// Key sends a named key.
func (s *Session) Key(name string) error { return s.immediate(Key(name)) }

// Hotkey sends a chord.
func (s *Session) Hotkey(keys ...string) error { return s.immediate(Hotkey(keys...)) }

// Click clicks the primary mouse button.
func (s *Session) Click(x, y int) error { return s.immediate(Click(x, y)) }

// WithContext returns a target with the selected operation context.
func (t *WindowTarget) WithContext(ctx context.Context) *WindowTarget {
	if t == nil {
		return nil
	}
	copy := *t
	copy.view = t.view.WithContext(ctx)
	return &copy
}

// WithTimeout returns a target with the selected operation timeout.
func (t *WindowTarget) WithTimeout(d time.Duration) *WindowTarget {
	if t == nil {
		return nil
	}
	copy := *t
	copy.view = t.view.WithTimeout(d)
	return &copy
}

// immediate gives single-step shortcuts the same default budget as Input.
func (s *Session) immediate(step Step) error {
	if s != nil && s.core != nil && s.scope.timeout == 0 {
		s = s.WithTimeout(contextutil.AddTimeoutAllowance(s.core.Timeouts().Short, keyboardStepAllowance(s.core.input.Handle().KeyboardPacing(), []Step{step})))
	}
	return s.Do(step)
}

// runGuardedKeys retains complete named chords and splits guarded literal runs
// at grapheme boundaries. A failed later guard records partial dispatch.
func (s *sessionCore) runGuardedKeys(ctx context.Context, step Step, index int, guard func(context.Context) error, guardLiteral bool) error {
	units, err := windowKeySequences(ctx, step.text, guardLiteral)
	if err != nil {
		return &StepError{Index: index, Operation: step.kind, Err: errors.Join(ErrInvalidArgument, err, ctx.Err())}
	}
	if guardLiteral {
		for _, unit := range units {
			if strings.HasPrefix(unit, "{") {
				continue
			}
			if err := validateGuardedLiteral(ctx, unit); err != nil {
				return &StepError{Index: index, Operation: step.kind, Err: err}
			}
			if err := s.input.PreflightLiteral(ctx, unit); err != nil {
				return &StepError{Index: index, Operation: step.kind, Err: err}
			}
		}
	}
	for i, unit := range units {
		var err *StepError
		if guardLiteral && !strings.HasPrefix(unit, "{") {
			err = s.runGuardedLiteralUnits(ctx, Type(unit), index, guard)
		} else {
			err = s.runCheckedStep(ctx, Step{kind: "atomic-keys", text: unit}, index, guard)
		}
		if err != nil {
			err.Operation = step.kind
			err.MayHaveDispatched = i > 0 || err.MayHaveDispatched
			return err
		}
	}
	return nil
}

func windowKeySequences(ctx context.Context, text string, guardLiteral bool) ([]string, error) {
	if guardLiteral {
		return input.AtomicKeySequencesWithLiteralTaps(ctx, text)
	}
	return input.AtomicKeySequences(ctx, text)
}

// A grapheme can contain arbitrarily many combining characters. Reject unusually
// large clusters during preflight so each dispatch unit has a fixed size bound.
const maxGuardedGraphemeBytes = 1024

func validateGuardedLiteral(ctx context.Context, text string) error {
	if !utf8.ValidString(text) {
		return fmt.Errorf("guarded literal text must be valid UTF-8: %w", ErrInvalidArgument)
	}
	clusters := graphemes.FromString(text)
	for clusters.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(clusters.Value()) > maxGuardedGraphemeBytes {
			return fmt.Errorf("guarded literal grapheme exceeds %d bytes: %w", maxGuardedGraphemeBytes, ErrInvalidArgument)
		}
	}
	return nil
}

// Each cluster is a separate literal dispatch. Focus can still change between
// an observation and an input event, including within a multi-codepoint cluster.
func (s *sessionCore) runGuardedLiteral(ctx context.Context, step Step, index int, guard func(context.Context) error) error {
	if err := s.input.PreflightLiteral(ctx, step.text); err != nil {
		return &StepError{Index: index, Operation: step.kind, Err: err}
	}
	if err := s.runGuardedLiteralUnits(ctx, step, index, guard); err != nil {
		return err
	}
	return nil
}

func (s *sessionCore) runGuardedLiteralUnits(ctx context.Context, step Step, index int, guard func(context.Context) error) *StepError {
	clusters := graphemes.FromString(step.text)
	sent := false
	for clusters.Next() {
		if err := s.runCheckedStep(ctx, Type(clusters.Value()), index, guard); err != nil {
			err.MayHaveDispatched = sent || err.MayHaveDispatched
			return err
		}
		sent = true
	}
	return nil
}
