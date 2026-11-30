# Go library on `main`

This guide covers the unreleased v2 Go API. For stable v1, see the
[installation instructions](../README.md#go-library).
To try v2 in a Go project, pin a published commit. For example:

```bash
go get github.com/nskaggs/perfuncted/v2@b017d1970e86
```

```go
import "github.com/nskaggs/perfuncted/v2"

func enter() error {
    s, err := perfuncted.Open()
    if err != nil { return err }
    defer s.Close()
    return s.Do(perfuncted.Type("Invoice {A} + tax"),
        perfuncted.Key("tab"), perfuncted.Type("12.34"))
}
```

By default, `Open()` attempts input, screen, windows, outputs and clipboard
noninteractively on a best-effort basis. Accessibility and input observation are opt-in.
Explicit Require or Optional options replace the default set, including an empty
selection. Use Require when a capability must be available.
`Type` sends literal text; `Key` sends a named key, `Hotkey` sends a chord,
and `SendKeys` explicitly interprets key syntax. The batch targets the
currently focused application and stops at the first error. A successful
dispatch does not prove the application accepted or saved the input.

On X11, literal Unicode text can fail when the character is absent from the active
X keymap; this is an input-backend limitation, not a shortcut parse.

For an exact-title, window-targeted sequence, request the window capability:

~~~go
s, err := perfuncted.Open(perfuncted.Require(perfuncted.CapabilityWindows, perfuncted.CapabilityInput))
if err != nil { return err }
defer s.Close()
return s.Window("Editor").Do(perfuncted.Type("Hello"), perfuncted.Key("tab"))
~~~

Window-targeted batches select exactly one window, activate it once, wait for
observed focus, and recheck the selected identity and active state before
each input step. Missing or ambiguous windows, missing identity metadata,
unsupported focus observation and focus loss fail closed without redirecting
subsequent input. Window focus is not an atomic lock, and a recycled native
ID with identical published metadata cannot be distinguished. For stronger
semantic scoping and independently verified outcomes, use
AccessibilityLocator.ClickAndWait or FillAndWait with a postcondition.

Use `s.WithContext(ctx).Do(...)` or `s.WithTimeout(duration).Do(...)` for a
bounded batch. `StepError` identifies the failed step and unwraps its cause.
For receipts, explicit desktop configuration, accessibility transactions, and
other advanced control, use the existing session bundles. In particular,
`AccessibilityLocator.ClickAndWait` returns action and observation evidence;
conditions such as `AccessibilityTextContains` can express a postcondition.

See the [Go API reference](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2).

## Migrating from v1 to v2

The v2 development module deliberately changes Go source compatibility to prevent callers from overwriting session-owned backends and process state. The v2 CLI and workflow input commands use type for literal text and sendkeys for interpreted sequences. Existing v1 consumers can keep their [v1.4.0 module and X11 replacement](../README.md#go-library). To test unreleased v2 code, pin the desired commit explicitly.

Change the module requirement and all Perfuncted imports (including subpackages) to `github.com/nskaggs/perfuncted/v2`. Replace the seven session capability fields with accessor calls:

| v1 field | v2 accessor | Return type |
| --- | --- | --- |
| `s.Screen` | `s.Screen()` | `ScreenBundle` |
| `s.Input` | `s.Input()` | `InputBundle` |
| `s.InputObservation` | `s.InputObservation()` | `InputObservationBundle` |
| `s.Windows` | `s.Windows()` | `WindowBundle` |
| `s.Outputs` | `s.Outputs()` | `OutputBundle` |
| `s.Clipboard` | `s.Clipboard()` | `ClipboardBundle` |
| `s.Accessibility` | `s.Accessibility()` | `AccessibilityBundle` |

For example, `s.Input.Type(ctx, text)` becomes `s.Input().WithContext(ctx).SendKeys(text)`. Variables and parameters holding pointers to capability bundles should now hold concrete bundle values. Bundles are non-owning handles; they cannot be assigned back into a session. Use `s.Has(capability)` or `s.Capability(capability)` for availability instead of comparing bundles to nil.

`Open` and `NewSessionForTesting` still return `*Session`. Copying a Session value aliases the private session; closing either copy closes the same session. Overwriting a wrapper does not redirect previously issued handles. Retain the original session reference and close it when finished.

`*Window` and `*Application` retain their pointer-shaped APIs. Copies preserve their original target or process identity; replacing a public wrapper does not replace the owning session's resource. A zero Session cannot authorize launching a process.

Domain types now have one canonical public spelling. Replace the former root aliases and companion constants in callers (including signatures, struct literals, and errors.Is checks):

| Former root name | Final v2 name |
| --- | --- |
| `MotionOptions`, `ValidateMotionOptions` | `input.MotionOptions`, `input.ValidateMotionOptions` |
| `InputActionReceipt` | `input.ActionReceipt` |
| `RemoteDesktopInputOptions` | `input.RemoteDesktopOptions` |
| `Capture`, `WindowCapture`, `WindowCaptureMode`, `WindowCaptureState` | Corresponding `screen` types |
| `WindowCapture*` constants and `ErrWindowCaptureMinimized`/`ErrWindowCaptureUnmapped` | Corresponding `screen` constants and errors |
| `WindowMatch` | `window.Match` |
| `WindowEvent`, `WindowEventKind` and window event constants | `window.Event`, `window.EventKind` and `window` constants |
| `AccessibilityActionReceipt` | `accessibility.ActionReceipt` |
| `ActionOutcomeStatus`, `ActionOutcomeProof`, and `ActionOutcome*` constants | Corresponding `accessibility` names |

The seven capability accessors, session-specific errors, WindowID, Window, Application and wait/convenience contracts retain their root names. These are source changes within unreleased v2; the keyboard CLI changes described above apply; serialized data formats remain unchanged.

To return to v1, restore the original module path, version and capability field calls. Existing v1 tags and installed CLI releases are unchanged.

### Operation scopes and startup

`Open(opts...)` accepts optional `WithStartupContext(ctx)` for the startup
phase only. A successful session has its own lifetime. Use `WithHeadless()`
or `WithNested()` for default isolated desktop configuration, or supply one
typed configuration value.

Each session-bound handle supports `WithContext(ctx)` and `WithTimeout(d)`.
They copy the handle's settings, not the desktop or process. Returned windows,
applications and locators inherit their selected scope. A positive timeout
replaces the ordinary operation default; zero restores that default. An
earlier caller deadline still wins, and backend safety limits remain in force.
Durations start at each call, not when the scope is created. An explicit
batch override covers the whole batch. Nil contexts and negative durations
are invalid. Closing any scoped Session closes the shared desktop, even
when its caller context has expired.

`Type(text)` on the session or input handle is literal. Use
`Input().SendKeys(sequence)` for interpreted syntax, and `Input().Click(x,y)`
for a left click (an optional button selects a different button). Use
`Windows().Find(window.Title("Editor"))` for a unique exact-title target.
An explicit zero-value window.Match{} matches any window; Find and Wait still require exactly one result. A blank window.Title helper is invalid. List() lists all windows.
Use a rich window.Match for other predicates. No match or ambiguity is an
error, not permission to act on an arbitrary target.

`Screen().Grab()` captures the whole desktop as an image; an explicit
rectangle selects a region. `Capture(rect)` retains region metadata.
Whole-desktop metadata is supported only when the backend can establish its
desktop rectangle authoritatively; otherwise Capture() returns an
unsupported error and the caller can use Grab().

Screen observation is available through the scoped Go API:

```go
watch, err := s.Screen().WithContext(ctx).Watch(perfuncted.ScreenWatchOptions{
    Region: image.Rect(0, 0, 800, 600),
    IncludePixels: true,
})
if err != nil { return err }
defer watch.Close()
for frame := range watch.Frames() {
    // Full frames replace the base; deltas reference the last delivered frame.
    // Optional image crops are owned by the consumer.
    _ = frame
}
return watch.Err()
```

Omit Region for desktop observation where the backend attests its desktop
coordinate mapping. X11, the native GNOME bridge, and single-output wlroots
screencopy support this with verified geometry. Use an explicit Region or set
Window to a bound handle for a visible desktop crop when whole-desktop
coordinates are unavailable. A single-output capture cannot describe a
multi-output desktop.
Each watch has independent delivery state. Slow consumers pause sampling rather
than drop required deltas. Close cancels the producer; session shutdown joins
all admitted producers. A scoped timeout bounds individual captures, not stream
lifetime. The default poll interval is 100 ms, and pixels are opt-in.

Long-lived subscriptions do not inherit a short operation deadline. A
positive timeout override bounds setup; the established stream is governed
by its explicit caller context and session lifetime. Window events are bounded, lossy notifications distributed by one session-owned reader to independent subscribers. A slow or canceled subscriber does not consume another subscriber's notifications. Canceling a scope closes only its subscription and discards unread notifications when it retires. Session or provider shutdown retires all subscriptions. Notifications already received cannot be recalled. Use fresh List or Info queries for authoritative state.

Verified accessibility transactions use the same overall deadline for target
resolution, dispatch and independent verification. Explicit state-wait
durations are not silently capped by the ordinary Long default; an earlier
explicit scope or parent deadline still applies. Failure bundles use a Long
overall default (or scoped override) and preserve the separate configured
Diagnostic budget for each backend artifact, so one stalled provider cannot
consume the entire collection budget. Diagnostic collection remains best effort,
including when gathering evidence after a failure.

A setup timeout rejects results that arrive after the deadline; it cannot
interrupt a provider method that does not accept a context (including the
window event source accessor). Canceling a window subscription discards
unread notifications when retirement completes, not atomically at the
instant cancellation is requested. Native input observation subscriptions
release their scoped setup resources when the provider terminates. Call
Close on every acquired observation subscription; custom providers without
a separate terminal signal depend on caller cancellation or explicit Close.

## Work with a window you already found

The resolved window retains the original identity. You do not need to search
for its title again after it changes:

~~~go
w, err := s.Windows().Find(window.Title("Editor"))
if err != nil { return err }
if err := w.Do(perfuncted.Type("Hello"), perfuncted.Key("enter")); err != nil {
    return err
}
capture, err := w.Capture()
~~~

Import the `window` domain package for selectors. `w.Do` and
`s.Window("Editor").Do` share the same guarded input implementation.
`w.WaitActive()` observes focus without requesting activation. These are
point-in-time checks, not atomic input ownership. `w.Capture()` captures
the visible desktop rectangle (overlap may appear); it does not imply
authoritative screenshot-to-input mapping on every backend. When the capture
contains native X11 input mapping and XTEST is available, use
`w.ClickCaptured(capture, image.Pt(x, y), 1)` for image pixel coordinates.
It checks the same window, geometry, focus and X11 hit target before pressing.
The check is not atomic and does not verify that the application acted.

For accessibility, explicitly require the accessibility capability when
opening the session. A resolved window supplies the locator's scope and
safe default snapshot configuration:

~~~go
save := w.Locator(accessibility.Selector{RoleExact: "button", NameExact: "Save"})
receipt, evidence, err := save.WithContext(ctx).ClickAndWait(w.TextContains("Saved"))
~~~

Import the `accessibility` domain package for selectors. `NameExact` and
`RoleExact` match case-insensitively. `Name` and `Role` still match substrings.
`Click`, `Fill`
and `Invoke` return dispatch receipts, not proof of application effect.
For independent proof use `ClickAndWait`, `FillAndWait` or
`InvokeActionAndWait` with a caller-supplied condition. The bound locator
checks the original window identity even if the cached metadata has since
been refreshed. Uncertain dispatch is never automatically retried.
