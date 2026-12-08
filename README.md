# perfuncted

[![CI](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml/badge.svg)](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml)

**Your Linux desktop, now scriptable.**

Perfuncted provides `pf`, a command-line tool for automating Linux desktop
applications. Capture screenshots, control windows, send keyboard and mouse
input, inspect application controls, and run repeatable workflows.

Target specific windows and accessible controls instead of relying only on
screen coordinates. Inspect the result to verify what happened.

Works with X11 and supported Wayland desktops, including GNOME, KDE Plasma,
and Sway.

[Website and examples](https://perfuncted.com/) · [Documentation](https://perfuncted.com/docs/)

## Install pf

Install the native Linux CLI (x86-64 or ARM64):

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | sh
```

The installer downloads and verifies the latest release and installs `pf`
to `~/.local/bin`. Rerun it to update. Check your installation with:

```sh
pf version
pf info
```

You can also download a binary from
[GitHub Releases](https://github.com/nskaggs/perfuncted/releases).

### KDE Plasma Wayland

For native KWin screenshots, including file pickers, the installer offers
one-time registration. To enable it during unattended installation:

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | PF_KWIN_CAPTURE=yes sh
```

To capture a covered window, use its exact ID from `pf window list`:

```sh
pf screenshot --id "$WINDOW_ID" --background --out window.png --metadata window.json
```

The authorized KWin ScreenShot2 backend returns the window frame, including
decorations, at scale 1. The target must be mapped on the current desktop.
Metadata reports `background-kwin-frame` with unknown visibility. The capture
leaves focus unchanged and provides no input mapping.

### GNOME Wayland

The native CLI installs its bundled GNOME Shell integration when a GNOME
capability first needs it. Log out and back in once if prompted.
Flatpak uses the host installation.

### Other installation methods

**Go:**

```sh
go install github.com/nskaggs/perfuncted/v2/cmd/pf@latest
```

**Flatpak:** Download `perfuncted.flatpak` from
[GitHub Releases](https://github.com/nskaggs/perfuncted/releases), then run:

```sh
flatpak install --user ./perfuncted.flatpak
flatpak run io.github.nskaggs.perfuncted info
```

## Quickstart

With Dolphin open:

```sh
pf window list
pf window move --window Dolphin --x 120 --y 80
pf window activate --window-contains Dolphin
pf move --x 420 --y 260
pf click --x 420 --y 260
pf a11y find --app Dolphin --role button --name Back
pf a11y click --app Dolphin --role button --name Back
pf key '{ctrl+l}'
pf screenshot --out screenshot.png
```

`pf type` sends literal keyboard input without changing the clipboard.
Use `pf paste` to explicitly set the clipboard and paste text. If the
input backend cannot directly type a payload (for example Unicode on native
GNOME), typing fails instead of silently pasting.

`pf clipboard get` reads copied text; `pf clipboard selection` reads highlighted
text published by applications to the desktop primary selection, without
changing the ordinary clipboard.

A click without a mode uses the input backend’s pointer coordinates. Use
`pf click --screen --x X --y Y` for physical screen pixels, `--id ID` or
`--window TITLE` for window-relative coordinates, `--capture FILE` for image
pixels from window screenshot metadata, or `--rect X0,Y0,X1,Y1` for a rectangle
center. Use `pf move --dx DX --dy DY` for a relative move. Use
`pf click --x X --y Y --repeat 2 --delay 20ms` for a double click.

`pf screenshot --out -` writes PNG bytes to stdout. On a native host the
default file is `/tmp/pf-grab.png`. Flatpak defaults to stdout and needs a
redirect or explicit path. `pf screen pixels --all` writes packed RGBA.
Use `pf screen pixels --points "10,20;30,40" --json` for selected samples.

Visual hash results use the form `0x12345678` and can be passed directly to
`pf wait hash 0x12345678 --rect 0,0,100,100`. Use
`pf find color ff0000 --rect 0,0,100,100` to locate a color.

Use `pf wait predicate non-transparent --rect 0,0,100,100` to wait for any
pixel with nonzero alpha, or `non-zero` for any nonzero premultiplied RGBA
component. Pair each region directly with its expected hash using
`pf wait match 0,0,20,20=0x1234 30,30,50,50=0x5678`. For pairs beginning
with negative coordinates, place options first and use `--` before the pairs.
Stability counts must be positive.

Use `pf a11y text "Replacement" --window Editor --role entry` or the guarded
`pf a11y fill "Replacement" --window Editor --role entry`. Supply an explicit
empty string to clear a control. A window-scoped text presence wait defaults
to five seconds whether `--until present` is written or omitted.

Use `pf window active --json` for the active window’s structured identity.
`pf window wait title=Editor --until absent` waits until every match disappears.
`pf window list --json` and `pf output list --json` return JSON arrays.
For `pf window move`, supply at least one coordinate and omit an axis to keep
its current value. For `pf window resize`, supply both `--w` and `--h`.
`pf cursor --space` reports the input coordinate space, while
`pf cursor --compositor` requires a position from the window compositor.

Run a sequence of supported desktop commands with `pf run task.pf` or read it
from standard input with `pf run -`. See `pf run --help` for script syntax,
including window, keyboard, absolute pointer, screen, and inventory operations.
Use `type -- "--help"` to enter flag-shaped text. Give script window actions
`--id`, `--window`, or `--window-contains` to select a target explicitly.
`window select title=Editor` sets the target for subsequent actions without a selector.
`window find title=Editor` prints all matches without selecting one. Add
`--one` to require a unique match or `--json` for structured results.

## Capabilities

| Capability | Example commands |
| --- | --- |
| Windows and virtual desktops | `pf window list`, `pf window activate --id`, `pf desktop list` |
| Keyboard and pointer | `pf type`, `pf click`, `pf move` |
| Screenshots and visual search | `pf screenshot`, `pf find image`, `pf find text` |
| Accessibility | `pf a11y find`, `pf a11y click`, `pf a11y wait` |
| Scripts and workflows | `pf run`, `pf workflow status` |
| Managed sessions | `pf session start`, `pf session check` |

## Desktop support

Perfuncted works with X11 and supported Wayland environments. `pf info`
reports the capabilities available on your desktop.

GNOME may require logging out and back in after installing its native bridge.
KDE supports native KWin capture after registration. Other Wayland operations
may request permission through desktop portals.

## Go library

Perfuncted is also available as a Go library:

```sh
go get github.com/nskaggs/perfuncted/v2
```

See the [Go API reference](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2).

## Documentation

Use `pf --help` and `pf <command> --help` for command options.
Generate the complete CLI reference with `pf docs`.
See the [performance report](benchmarks/competitive/performance.md) for verified X11 and Wayland comparisons.

## Contributing

[Contributing](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues)

## License

Apache 2.0. See [LICENSE](LICENSE).
