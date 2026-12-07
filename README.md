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
pf screen grab --window-id "$WINDOW_ID" --background --out window.png --metadata window.json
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
pf window move --title Dolphin --x 120 --y 80
pf window activate --window-contains Dolphin
pf input move --x 420 --y 260
pf input click --x 420 --y 260
pf a11y find --app Dolphin --role button --name Back
pf a11y click --app Dolphin --role button --name Back
pf input sendkeys '{ctrl+l}'
pf screen grab --out screenshot.png
```

`pf input type` sends literal keyboard input without changing the clipboard.
Use `pf input paste` to explicitly set the clipboard and paste text. If the
input backend cannot directly type a payload (for example Unicode on native
GNOME), typing fails instead of silently pasting.

`pf clipboard get` reads copied text; `pf selected-text` reads highlighted
text published by applications to the desktop primary selection, without
changing the ordinary clipboard.

Run a sequence of commands from a regular file with `pf run task.pf`, or use
`pf run -` to read commands from standard input.

## Capabilities

| Capability | Example commands |
| --- | --- |
| Windows and virtual desktops | `pf window list`, `pf window activate-id`, `pf desktop list` |
| Keyboard and pointer | `pf input type`, `pf input click-window`, `pf input move` |
| Screenshots and visual search | `pf screen grab`, `pf find image`, `pf find text` |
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

## Contributing

[Contributing](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues)

## License

Apache 2.0. See [LICENSE](LICENSE).
