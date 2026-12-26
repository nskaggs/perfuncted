# perfuncted

[![CI](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml/badge.svg)](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml)

**One fast tool for Linux desktop automation.**

One binary, one set of commands, across X11 and Wayland. Perfuncted brings
window management, keyboard and mouse input, screenshots, clipboard access,
accessibility and scripting together in `pf`.

- **Fast.** Faster than established tools on a range of common tasks, with the performance of dedicated utilities.
- **Capable.** Everything from individual commands to complete workflows.
- **Native.** Works across X11 and supported Wayland desktops, including KDE Plasma, GNOME and Sway.
- **Scriptable.** A simple command-line interface and a Go library.

[Website](https://perfuncted.com/) · [Examples](https://perfuncted.com/#capabilities) · [Documentation](https://perfuncted.com/docs/) · [Performance](https://perfuncted.com/performance/)

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | sh
```

Available for x86-64 and ARM64. The default installer checks SHA-256 over HTTPS
and installs `pf` to `~/.local/bin`. For an independently authenticated first
installation, use a trusted installation of GitHub CLI (`gh`) and run the
installer from a reviewed or trusted copy of the script:

```sh
PF_VERIFY=attestation sh install.sh
```

Strict mode requires a signed release attestation (v2.3.0 and later) and fails
without installing if verification fails. It never falls back to checksums.

Official standalone releases beginning with v2.3.0 support explicit updates:

```sh
pf update --check    # Check for a newer stable release
pf update            # Verify and install the latest stable release
```

Self-updating is limited to user-owned official binaries at `~/.local/bin/pf`.
Updates authenticate the official GitHub release archive before replacing the
executable. There are no automatic update checks, timers, or background services.
For other installation methods, upgrade using the original method.


Go installations are also available. See the
[installation guide](https://perfuncted.com/#install) and
[GitHub Releases](https://github.com/nskaggs/perfuncted/releases).

## Quickstart

```sh
pf info
pf window list
pf launch --x 100 --y 50 --w 1000 --h 700 --activate -- dolphin --new-window
pf screenshot --out screenshot.png
```

To bind a window action to a shortcut, use `--active`. For example, on KDE
Plasma, press Meta+T to check your tile layout. If the center tile covers
the middle of a 5120×2160 display at 100% scale with its origin at (0, 0),
this command moves the focused window into it.

```sh
pf window tile --active --x 2560 --y 1080
```

Use any point inside the tile in global logical coordinates. Each action
selects the focused window once, even when other windows share its title.
Use `--id` to keep targeting the same window across commands.

On Cinnamon, try `pf launch --x 100 --y 50 --w 1600 --h 900 --activate -- nemo --no-desktop "$HOME"`.
Cinnamon Wayland requires the running shell to expose `org.Cinnamon.Eval`.

By default, `pf launch` verifies the requested size exactly. On X11, if a
window reports resize increments, `pf` also accepts the size rounded down
to the nearest increment. Use `--json` to see the actual size.

On Wayland, foot can round floating windows down to whole cells. For exact
sizes, set `resize-by-cells=no` under `[main]` in `foot.ini`, or try it
for one launch.

```sh
pf launch --w 901 --h 603 --json -- foot --override=resize-by-cells=no
```

Explore more [examples](https://perfuncted.com/#capabilities), or use
`pf --help` to discover the commands.

Desktop capabilities and permissions vary. See the
[Wayland setup guide](https://perfuncted.com/wayland/) for GNOME and KDE.

### Bind mouse gestures to application shortcuts

Let your gesture tool or desktop binding run one command when a chord ends. Use
`gesture active up` for the focused window or `gesture under-pointer up` for the
window beneath the pointer. Replace `up` with `down`, `left`, or `right` to close
the current tab, go back one tab, or advance one tab. No discovery click is needed.

Check `pf window active --json` and `pf window under-pointer --json` to see which
`Class` your apps report. Edit the allowlist and shortcuts for your setup. The
example opens a browser tab or creates a file in VS Code. Save it as `gesture.go`,
build with `go build -o gesture gesture.go`, and use the full executable path in
each binding. The binding needs `pf` on its PATH in your desktop session.

<details>
<summary>Go example for a browser and VS Code</summary>

```go
package main

import (
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"strings"
)

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: gesture active|under-pointer up|down|left|right")
	}
	mode, direction := os.Args[1], os.Args[2]
	guard := map[string]string{"active": "--expect-active", "under-pointer": "--expect-pointer"}[mode]
	if guard == "" {
		log.Fatal("unknown target mode")
	}
	query := exec.Command("pf", "window", mode, "--json")
	query.Stderr = os.Stderr
	raw, err := query.Output()
	if err != nil {
		log.Fatal(err)
	}
	var w struct{ Class string }
	if err := json.Unmarshal(raw, &w); err != nil {
		log.Fatal(err)
	}
	shortcuts := map[string]string{"down": "{ctrl+w}", "left": "{ctrl+pageup}", "right": "{ctrl+pagedown}"}
	switch strings.ToLower(w.Class) {
	case "firefox", "google-chrome", "konqbrowser":
		shortcuts["up"] = "{ctrl+t}"
	case "code":
		shortcuts["up"] = "{ctrl+n}"
	default:
		log.Fatalf("no bindings for %q", w.Class)
	}
	key := shortcuts[direction]
	if key == "" {
		log.Fatal("unknown direction")
	}
	cmd := exec.Command("pf", "--input-backend", "remote-desktop", "key", guard, string(raw), key)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		log.Fatal(err)
	}
}
```

</details>

On KDE Wayland the example requests input through the desktop portal. On native
X11 remove the two arguments `"--input-backend", "remote-desktop",`. Use a fresh
snapshot for each gesture. A class chooses a shortcut. The identity in the JSON
selects the specific window, even when two windows share that class.

* `--expect-active` checks the focused window without requesting activation.
* `--expect-pointer` accepts only named keys and chords such as `{ctrl+t}`.
  It checks the pointer target again before requesting input.
  Moving to a different window before this check cancels dispatch. Moving the
  pointer during consent leaves the chosen target pinned. After approval,
  `pf` checks the identity again, requests activation if necessary, waits for
  focus and guards key delivery. Failure stops the command.

Pointer lookup requires KWin's window hit test or a native X11 window manager
that lists the client in `_NET_CLIENT_LIST` with an explicit normal window type.
An inherited `WAYLAND_SOCKET` is unsupported. X11 frame decorations alone are insufficient. An unsupported desktop, an empty
hit or an ambiguous target produces an error. There is no active-window fallback.

Focus checks and delivery are separate operations. Focus can still race with
dispatch, and a reused ID with identical public metadata between invocations
cannot be distinguished. A successful command reports dispatch only.

## Go library

```sh
go get github.com/nskaggs/perfuncted/v2
```

[Go API reference](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2)

### Latest frame preview

Use `pf output list` to find the compositor name. For example, if the selected
output is `DP-1`, run `pf screen latest --name DP-1 --duration 10s`.
To preview one Sway window, use its decimal ID from `pf window list`.
For example, run `pf screen latest --id 5 --duration 10s` for window 5.
Each NDJSON record describes a complete image. Add `--include-pixels` to
receive a base64 PNG. The CLI accepts up to 12 MiB of PNG data per frame
before base64 encoding. A blocked pipe times out after one second. If the
duration expires during startup or streaming, the last record gives the reason.

| Target | Latest frame support |
| --- | --- |
| Sway, one named output with normal transform or a 90°, 180° or 270° rotation, including fractional and mixed scales | Native Wayland image copy, up to 30 frames per second |
| Mirrored output transform | Rejected |
| GNOME and KDE with a ScreenCast portal | One monitor or window selected in the desktop chooser |
| Sway window with a foreign toplevel identifier and image copy support | Isolated window pixels, up to 30 frames per second |

On GNOME or KDE, run `pf screen latest --portal monitor --duration 1m` or
`pf screen latest --portal window --duration 1m`. Choose one source and
approve sharing in the desktop dialog. The duration includes selection.
Stop sharing from the desktop or cancel the command to end the preview.
This requires a session bus, a ScreenCast portal, PipeWire and
`gst-launch-1.0` with `pipewiresrc` supporting `on-disconnect=error`,
`queue`, `videoconvert`, `pngenc` and `fdsink`.

In Go, open with `perfuncted.Optional(perfuncted.CapabilityScreen)` and call
`session.Screen().WithContext(ctx).LatestPortal("window")` or use `"monitor"`.
The desktop grants preview access separately from screenshot access.
`frame.Portal` (JSON `portal`) reports the confirmed source type and current
pixel bounds. The desktop controls scaling, padding and decorations. A
virtual display can also supply irregular timestamps and delay updates. A
covered window may stop updating. Resizing can retain the original raster
or end the stream if the PipeWire link is removed. To resume after
disconnection, start a new preview and select the source again. No output name,
window ID or desktop coordinates are verified. These frames cannot authorize
guarded input. The strict name and ID selectors never open the chooser.

In Go, pass a window from the same session to
`session.Screen().WithContext(ctx).LatestWindow(w)`. Open the session with
screen and window access. The compositor supplies the window's own pixels
even when another window covers it. The image excludes compositor decorations.
`frame.Window` reports the window ID, compositor session and pixel bounds.
There is no desktop mapping. A resize that changes the buffer, a layout
change or closing the window ends the stream. The stream never substitutes
a visible desktop crop.

For a Go preview, pass a session with screen access and a function that draws
the image. The producer keeps one pending image while the preview draws.

```go
func preview(ctx context.Context, session *perfuncted.Session, name string, draw func(image.Image)) error {
    stream, err := session.Screen().WithContext(ctx).Latest(name)
    if err != nil {
        return err
    }
    defer stream.Close()
    for {
        frame, err := stream.Next(ctx)
        if err != nil {
            return err
        }
        draw(frame.Image)
    }
}
```

Cancel the parent context or close the session to stop capture. A deadline
on a separate context passed to `Next` ends only that read. The CLI reports
normal cancellation or expiry in a final `reason` record and errors on stderr.
On Sway, select an output only where the compositor allows image copy. The stream
keeps native pixels and reports the scale and logical desktop bounds. It
never switches to another output or to periodic screenshots.
A mapping change ends the stream. Select the output again to start a new one.

Sequence numbers start at one. Skips count accepted images superseded since
the previous read. Capture time is local completion time. The recorded mapping
describes those pixels and grants no authority for later input. Use
`Screen().Watch` or `pf screen watch --changes --json` for ordered deltas.

## Contributing

[Contributing](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues)

Apache 2.0. See [LICENSE](LICENSE).
