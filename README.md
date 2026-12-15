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

Explore more [examples](https://perfuncted.com/#capabilities), or use
`pf --help` to discover the commands.

Desktop capabilities and permissions vary. See the
[Wayland setup guide](https://perfuncted.com/wayland/) for GNOME and KDE.

On native X11 and Wayland sessions with the wlroots virtual pointer, use
`pf move --dx=-20 --dy=10` for relative motion and omit coordinates from
`pf click` to click at the current pointer. X11 checks relative destinations
in root pixels. The wlroots backend sends compositor-logical deltas and lacks
cursor readback, so an explicit `--verify` reports unsupported before moving.
`pf click --button 3 --repeat 2 --delay 50ms` right-clicks twice without moving.
The existing `pf drag` accepts `--button 1` (left, the default), `2` (middle),
or `3` (right).

On a Perfuncted-managed headless Sway desktop, standalone `pf click` and
`pf scroll` can create the first pointer. They wait for Sway to send pointer
focus to a client before sending button or wheel events. A coordinate click positions the
pointer first. If no client receives focus within two seconds, the command
fails without sending a button or wheel event. Standalone `pf key` also waits for focus
when it adds the first keyboard.

The managed session reads Sway's libwayland server diagnostics in memory
and stores only focus serials in its private runtime directory. Server
stderr is excluded from the session log. On other single-seat wlroots
desktops, standalone clicks and scrolling still require an existing pointer.
Scroll counts specify wheel notches. Applications can scale how far each notch scrolls.

In `pf key`, braces select a named key, a single character or a combination.
An unknown name rejects the sequence before typing a prefix. Use `pf type`
for literal text containing braces.

On wlroots, virtual keyboard and pointer devices belong to the Wayland
connection. Separate `pf input keydown`/`keyup` or `mousedown`/`mouseup`
processes cannot maintain one hold. On normal close, the backend releases
its held buttons and keys before disconnecting. Use a single Go session, or
`pf run - --input-only` with explicit key-down and key-up syntax for keyboard holds.
With the wlroots virtual pointer, releasing a button requires the session that
pressed it. On X11 and wlroots, clicking a button held by the same input session
returns an error and preserves the hold.

On native X11 with XInput 2.1 or later, separate commands such as
`pf input keydown shift` and `pf input keyup shift` share one hold on the
normal XTEST keyboard. A process observes the hold until release, replacement,
or disconnection. A release is refused if another input source overlapped
the hold or the original press can no longer be verified.

## Go library

```sh
go get github.com/nskaggs/perfuncted/v2
```

[Go API reference](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2)

## Contributing

[Contributing](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues)

Apache 2.0. See [LICENSE](LICENSE).
