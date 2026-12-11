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

Available for x86-64 and ARM64. The installer verifies the release and installs
`pf` to `~/.local/bin`. Rerun it to update.

Starting with the next release, find native DEB, RPM, and Arch packages for x86-64 and ARM64 in
[GitHub Releases](https://github.com/nskaggs/perfuncted/releases).
Install and upgrade them using your distribution’s package manager.

For Flatpak, download `perfuncted.flatpak` from GitHub Releases:

```sh
flatpak install --user ./perfuncted.flatpak
flatpak run io.github.nskaggs.perfuncted info
```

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

Explore more [examples](https://perfuncted.com/#capabilities), or use
`pf --help` to discover the commands.

Desktop capabilities and permissions vary. See the
[Wayland setup guide](https://perfuncted.com/wayland/) for GNOME and KDE.

## Go library

```sh
go get github.com/nskaggs/perfuncted/v2
```

[Go API reference](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2)

## Contributing

[Contributing](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues)

Apache 2.0. See [LICENSE](LICENSE).
