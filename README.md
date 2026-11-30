# Perfuncted

[![CI](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml/badge.svg)](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml)

Perfuncted automates Linux desktop applications from the command line or Go.
Find windows, send keyboard and pointer input, capture screenshots, and work
with accessible controls.

[Install](#install) · [Try it](#try-it) · [Common tasks](#common-tasks) · [Use Go](#use-go) · [Contributing](#contributing)

## Install

Install the native Linux CLI for x86-64 or ARM64:

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | sh
pf info
```

The installer checks the download's SHA-256 checksum and installs `pf` to
`~/.local/bin`. It needs neither sudo nor Go. Add that directory to your
`PATH` if needed. Rerun the installer to update.

You can also inspect the [installer](scripts/install.sh) or download a binary
from [Releases](https://github.com/nskaggs/perfuncted/releases).

Perfuncted works with X11 and supported Wayland desktops, including GNOME,
KDE Plasma, and Sway. `pf info` reports the available capabilities and selected
backends. Support depends on the operation and desktop permissions.

<details>
<summary>Desktop permissions</summary>

On GNOME, the native CLI installs its bundled Shell bridge when a capability
needs it. Log out and back in if GNOME needs to load the extension.

On KDE Wayland, authorize native KWin screenshots to include desktop dialogs.
The installer offers this in an interactive session. To register an existing
installation:

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | sh -s -- --authorize-kwin "$(command -v pf)"
PF_SCREEN_BACKEND=kwin-shot2 pf info
```

Use a stable executable path, not a symlink. KWin grants capture permission to
that executable; Go applications need their own application registration.
Remove the registration with:

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | sh -s -- --remove-kwin
```

Wayland portals may ask permission for screenshots or input. To request an
interactive RemoteDesktop input session:

```sh
pf --input-backend remote-desktop info
```

Add `--remember-input-permission` only when you want to request persistent
permission. An XTest input backend can control X11 and XWayland windows;
it cannot control native Wayland windows.

</details>

<details>
<summary>Install with Go</summary>

```sh
go install github.com/nskaggs/perfuncted/v2/cmd/pf@latest
```

Go installs the executable in `GOBIN`, or `GOPATH/bin` when `GOBIN` is unset.

</details>

<details>
<summary>Install with Flatpak</summary>

Download `perfuncted.flatpak` from
[Releases](https://github.com/nskaggs/perfuncted/releases), then run:

```sh
flatpak install --user ./perfuncted.flatpak
flatpak run io.github.nskaggs.perfuncted info
flatpak run io.github.nskaggs.perfuncted session check
flatpak run io.github.nskaggs.perfuncted screen grab --out - > screenshot.png
```

Use `flatpak run io.github.nskaggs.perfuncted` wherever an example uses `pf`.
Flatpak does not install a separate host `pf` command. Redirecting PNG output
writes the screenshot through your shell, without granting folder access.

Pipe a script into the sandbox, or grant access to one directory for that run:

```sh
cat task.pf | flatpak run io.github.nskaggs.perfuncted run -
flatpak run --filesystem="$PWD":ro io.github.nskaggs.perfuncted run "$PWD/task.pf"
flatpak run --filesystem="$PWD" io.github.nskaggs.perfuncted screen grab --out "$PWD/screenshot.png"
```

The `:ro` grant permits reads. The writable grant permits screenshots in that
directory. For a persistent grant, use `flatpak override --user`; inspect
grants with `--show` and remove all user overrides for this application with
`--reset io.github.nskaggs.perfuncted`.

To install an updated downloaded bundle:

```sh
flatpak install --user --reinstall ./perfuncted.flatpak
```

Application data and user overrides are preserved. Flatpak targets the existing
desktop. Use the native CLI for managed headless or nested desktops. GNOME's
bridge must be installed on the host through the native CLI; Flatpak cannot
install the host extension. Where the desktop supports it, request input
permission with `--input-backend remote-desktop`.

</details>

## Try it

Open a disposable editor window. List the windows and copy its ID:

```sh
pf window list
```

Replace the value below with that ID, then enter some text and capture the window:

```sh
id='PASTE_WINDOW_ID'
pf window activate-id "$id"
pf input type "Hello from Perfuncted" --window-id "$id"
pf screen grab --window-id "$id" --out screenshot.png
```

The text should appear in the editor and the screenshot should appear in your
current directory. If a command fails, stop and check its error before sending
more input. Use `pf --help` or a command's `--help` for its full options.

## Common tasks

### Choose a window

Reuse the ID from `pf window list` while the window remains open:

```sh
pf window get-geometry --id "$id" --output json
pf window move --id "$id" --x 100 --y 100
pf window resize --id "$id" --w 1000 --h 700
```

IDs belong to the current desktop session. Discover them again after a window
closes or the session changes. A window ID does not lock keyboard focus.

For input, capture, and accessibility, `--window` selects an exact title,
`--window-contains` selects a unique title substring, and `--window-id`
selects an ID. Window management also accepts positional title substrings.
A title must identify one window; use an ID when titles change or repeat.

Activation verifies focus by default. `--verify=false` requests dispatch
without waiting for focus. Most mutations report dispatch, not the final app
state. When completion is uncertain, inspect the result before repeating an
action.

### Enter text and send shortcuts

```sh
pf input type 'Invoice {A} + tax' --window-id "$id"
pf input sendkeys '{ctrl+s}' --window-id "$id"
printf '%s' 'Text from a script' | pf input type --stdin --window-id "$id"
```

`type` enters literal text. `sendkeys` interprets key sequences. Both accept
one text argument or `--stdin`. Use `pf input type -- "--stdin"` to type the
flag itself.

Targeted input checks focus before dispatch. A successful input command does
not prove the application accepted or saved the text. On X11, a character
missing from the active keymap can be unsupported.

### Capture and search the screen

```sh
pf screen grab --out desktop.png
pf screen grab --rect 0,0,800,600 --out region.png
pf screen grab --window-id "$id" --out window.png --metadata window.json
```

A window capture shows its visible desktop rectangle, so overlapping windows
may appear. Minimized or clipped windows can be unavailable. Keep the PNG and
its metadata together when using capture coordinates for input.

On native X11 with XTEST, click a pixel from a window capture:

```sh
pf input click-window --capture window.json --x 20 --y 30
```

This checks the recorded desktop, window, geometry, focus, and hit target
before dispatch. It cannot lock the desktop or prove the application acted.
Without `--capture`, `click-window --window-id "$id"` takes window-relative
logical coordinates.

Use `--background` on `screen grab` for a supported, already redirected X11
window buffer. It does not activate the window. The buffer can be stale;
unavailable background capture returns an error.

`pf find image` searches for a template and `pf find text` uses OCR.
Their `--help` output lists the inputs and matching options. For a stream
of changed screen regions:

```sh
pf screen watch --rect 0,0,800,600 --changes --json
```

Whole-desktop change streams need verified desktop coordinates. Choose a region
or window when the backend cannot provide them.

### Move and click

`pf input click` uses backend-native global coordinates.
`pf input coordinate-space` reports that coordinate system.
`click-window` uses logical window coordinates; `click-screen` converts
screenshot pixels only when the output mapping is known. These spaces can differ
on scaled desktops. Multi-output screenshot conversion is rejected when the
mapping is ambiguous.

Immediate motion is the default. Use `--duration` for smooth movement:

```sh
pf input move --from-x 100 --from-y 100 --x 800 --y 450 --duration 500ms --easing ease-in-out
pf input drag-and-drop --x1 100 --y1 100 --x2 800 --y2 450 --duration 700ms
```

Smooth motion needs a verified backend coordinate space. When the backend
cannot read the pointer position, supply both origin coordinates.
Use the command's `--help` for curve, variation, and repeatable path options.

### Use accessible controls

Accessibility selects controls by their exposed names and roles.
Start by listing applications and inspecting the target:

```sh
pf a11y apps
pf a11y tree --app Editor
pf a11y wait --window-id "$id" --role-exact button --name-exact Save --until enabled --timeout 5s
pf a11y click --window-id "$id" --role-exact button --name-exact Save --expect-text Saved --timeout 5s --json
```

Replace the app and control names with values from the accessibility tree.
`--name-exact` and `--role-exact` match whole values without case sensitivity.
`--name` and `--role` match substrings. Multiple matching controls are an error.

`--expect-text` checks for text in the selected window. It can succeed when
the text was already present. `--expect-state changed` compares the selected
control with its state before the action. Verification confirms the condition
was observed; it does not establish what caused it. A timeout preserves the
dispatch receipt and never repeats the action.

Waits can check presence, absence, focus, visibility, enabled state, or a
changed value. They follow the original control and verify fresh accessibility
data. An accessible visibility state does not prove the control is unobscured.
Sensitive values stay redacted unless explicitly requested.

For a native file chooser, use:

```sh
pf input select-file --id "$chooser_id" --path /absolute/path/to/file
```

Set `chooser_id` to the chooser's window ID. The helper checks the file,
uses the clipboard to enter its path, waits for the chooser to close, and
restores the previous clipboard text. Check the result in the app to confirm
the file was accepted.

### Run scripts and observe input

```sh
pf run task.pf
pf workflow status
```

A `.pf` script contains CLI commands without the leading `pf`.
Use `pf run --help` for script input and `pf workflow --help` for controlling
an active workflow. Use `pf session --help` for managed desktop sessions.

Input observation is separate from input injection. On supported native X11
sessions, listen for a named shortcut or query a key or mouse button:

```sh
pf input hotkey listen --combo F8 --event press --timeout 30s
pf input state --key shift
pf input state --button left
```

Cancel a listener with Ctrl+C. Observation reports logical server state,
which can include synthetic input. Unsupported desktops return an error.

## Use Go

Add the module to your project:

```sh
go get github.com/nskaggs/perfuncted/v2
```

This complete program finds an editor by its exact title and types into it.
Replace `Editor` with your window's title:

```go
package main

import (
    "log"
    "time"

    "github.com/nskaggs/perfuncted/v2"
    "github.com/nskaggs/perfuncted/v2/window"
)

func main() {
    if err := enterText(); err != nil {
        log.Fatal(err)
    }
}

func enterText() error {
    s, err := perfuncted.Open(perfuncted.Require(
        perfuncted.CapabilityWindows,
        perfuncted.CapabilityInput,
    ))
    if err != nil {
        return err
    }
    defer s.Close()

    w, err := s.Windows().Find(window.Title("Editor"))
    if err != nil {
        return err
    }
    return w.WithTimeout(5 * time.Second).Do(
        perfuncted.Type("Hello from Perfuncted"),
        perfuncted.Key("enter"),
    )
}
```

### Sessions and deadlines

A session owns its desktop resources. Close it when finished.
`Open()` attempts input, screen, windows, outputs, and clipboard without
interactive authorization. Use `Require` for capabilities the program needs
and `Optional` for capabilities it can do without. Explicit selections replace
the default set. Accessibility and input observation need an explicit selection.

Use `WithHeadless()` or `WithNested()` when opening a managed isolated desktop.
Use `WithStartupContext(ctx)` to bound startup.

Session handles, windows, and locators support `WithContext(ctx)` and
`WithTimeout(duration)`. They share the underlying session.
Timeouts start at each call; a batch timeout covers the whole batch.
The earlier caller deadline wins. A subscription's setup timeout does not
limit its established lifetime; close it or cancel its context when finished.

### Selected windows and results

A resolved window retains its identity when its title changes.
`w.Do(...)` activates that window, waits for focus, and checks the target before
each input step. Missing targets, ambiguity, and lost focus return errors.
`Type` is literal text, `Key` is a named key, and `Hotkey` is a chord.
`StepError` identifies a failed batch step.

Use `s.Screen().WithContext(ctx).GrabRegionHash(region)` for a bounded region
hash, or `w.Capture()` for a window image and metadata.
Use `w.ClickCaptured(capture, point, button)` for capture pixel coordinates
when the capture supplies supported native input mapping.

For semantic actions, require `CapabilityAccessibility`, obtain a control
with `w.Locator(accessibility.Selector{RoleExact: "button", NameExact: "Save"})`,
and use `WithContext(ctx).ClickAndWait(w.TextContains("Saved"))`.
Import selectors from `github.com/nskaggs/perfuncted/v2/accessibility`.
`Click`, `Fill`, and `Invoke` return dispatch receipts; the corresponding
wait operations also return observation evidence. Uncertain actions are not
automatically repeated.

The [Go API reference](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2)
contains the complete types, methods, conditions, and errors.

## Contributing

[Contributing guide](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues) · [Report a security issue](SECURITY.md)
