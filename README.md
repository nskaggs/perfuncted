# perfuncted

[![CI](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml/badge.svg)](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml)

**One fast tool for Linux desktop automation.**

One binary, one set of commands, across X11 and Wayland. Perfuncted brings
window management, keyboard and mouse input, screenshots, clipboard access,
accessibility and scripting together in `pf`.

- **Fast.** Faster than established tools on a range of common tasks, with the performance of dedicated utilities.
- **Capable.** Everything from individual commands to complete workflows.
- **Native.** Works across X11 and Wayland, with tested configurations spanning KDE Plasma, GNOME, Cinnamon, Xfce, MATE, LXQt and Sway. See [desktop compatibility](https://perfuncted.com/compatibility/).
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
executable. Interactive `pf version` checks GitHub at most once a day. Set
`PF_NO_UPDATE_CHECK=1` to disable it. There are no timers or background services.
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

Explore more [examples](https://perfuncted.com/#capabilities), or use
`pf --help` to discover the commands.

Desktop capabilities and permissions vary. See the
[Wayland setup guide](https://perfuncted.com/wayland/) for GNOME and KDE.

## Desktop compatibility

Perfuncted supports X11 and Wayland, including KDE Plasma, GNOME, Cinnamon, Xfce, MATE, LXQt and Sway. Capabilities vary by compositor and desktop permissions.

We test native X11 and Wayland configurations, as well as nested and headless desktops.

[Desktop compatibility](https://perfuncted.com/compatibility/) · [Release acceptance tests](CONTRIBUTING.md#release-acceptance)

## Go library

```sh
go get github.com/nskaggs/perfuncted/v2
```

[Go API reference](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2)

## Contributing

[Contributing](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues)

Apache 2.0. See [LICENSE](LICENSE).
