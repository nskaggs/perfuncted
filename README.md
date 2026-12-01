# perfuncted

[![CI](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml/badge.svg)](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml)

**Your Linux desktop, now scriptable.**

Perfuncted provides `pf`, a command-line tool for automating Linux desktop
applications. Capture screenshots, control windows, send keyboard and mouse
input, inspect application controls, and run repeatable workflows.

Works with X11 and supported Wayland desktops, including GNOME, KDE Plasma,
and Sway.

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

Inspect your desktop, find windows, and take a screenshot:

```sh
pf info
pf window list
pf window active-info
pf screen grab --out screenshot.png
```

### Automate a document

With KWrite installed, this example creates release notes, saves them, and
verifies the result:

```bash
set -euo pipefail
file=$(mktemp "$PWD/release-notes-XXXXXX.md")
kwrite "$file" &
id=$(pf window wait-for "$(basename "$file")" --timeout 15s | cut -f1)
pf --sync input sendkeys --window-id "$id" \
  'Release notes{enter}{enter}Tested on Linux{enter}{ctrl+s}'
pf window close-id "$id" --verify --verify-timeout 10s
printf 'Release notes\n\nTested on Linux\n' | cmp - "$file"
printf 'Saved %s\n' "$file"
```

### Common tasks

```sh
pf a11y apps
pf clipboard get
pf desktop list
pf window list
```

Run a sequence of commands with `pf run task.pf`.

## Capabilities

| Capability | Example commands |
| --- | --- |
| Windows and virtual desktops | `pf window list`, `pf window activate-id`, `pf desktop list` |
| Keyboard and pointer | `pf input type`, `pf input click-window`, `pf input move` |
| Screenshots and visual search | `pf screen grab`, `pf find image`, `pf find text` |
| Accessibility | `pf a11y apps`, `pf a11y wait`, `pf a11y action` |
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
