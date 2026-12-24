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

On Cinnamon, try `pf launch --x 100 --y 50 --w 1600 --h 900 --activate -- nemo --no-desktop "$HOME"`.
Cinnamon Wayland requires the running shell to expose `org.Cinnamon.Eval`.

Some terminals round down to whole cells. On X11, `pf launch` accounts for
resize increments the window reports. For a terminal like foot on Wayland,
you can allow a shortfall of up to 24 logical pixels in each dimension.

```sh
pf launch --w 901 --h 603 --size-tolerance 24 --json -- foot
```

Use `--json` to see the actual size. For an exact size with foot, omit
`--size-tolerance 24` and pass `--override=resize-by-cells=no` after `foot`.
Position and focus checks stay exact.

Explore more [examples](https://perfuncted.com/#capabilities), or use
`pf --help` to discover the commands.

Desktop capabilities and permissions vary. See the
[Wayland setup guide](https://perfuncted.com/wayland/) for GNOME and KDE.

## Go library

```sh
go get github.com/nskaggs/perfuncted/v2
```

[Go API reference](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2)

### Latest output preview

Use `pf output list` to find the compositor name. For example, if the only
output is `DP-1`, run `pf screen latest --name DP-1 --duration 10s`.
Each NDJSON record describes a complete image. Add `--include-pixels` to
receive a base64 PNG. A blocked pipe times out after one second.

| Target | Latest frame support |
| --- | --- |
| Sway, one named output at scale 1 with normal transform | Native Wayland image copy, up to 30 frames per second |
| Multiple outputs, rotated or scaled output | Rejected |
| GNOME and other desktops | Unavailable |
| Isolated window | Unavailable. Visible window captures may include overlays. |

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
A mapping change ends the stream. Select the output again to start a new one.

Sequence numbers start at one. Skips count accepted images superseded since
the previous read. Capture time is local completion time. The recorded mapping
describes those pixels and grants no authority for later input. Use
`Screen().Watch` or `pf screen watch --changes --json` for ordered deltas.

## Contributing

[Contributing](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues)

Apache 2.0. See [LICENSE](LICENSE).
