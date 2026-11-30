# perfuncted

[![CI](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml/badge.svg)](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml)

**Your Linux desktop, now scriptable.**

Perfuncted provides `pf`, a command-line tool for automating Linux desktop
applications. Capture screenshots, control windows, send keyboard and mouse
input, inspect application controls, and build repeatable workflows with scripts.

Works with X11 and supported Wayland desktops, including GNOME and KDE Plasma.

## Install pf

Install the native Linux CLI (x86-64 or ARM64) with one command:

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | sh
```

The installer downloads the latest stable binary from GitHub Releases, checks
its SHA-256 checksum, and installs `pf` to `~/.local/bin` without sudo or a Go
toolchain. Rerun the same command to upgrade. If `~/.local/bin` is not on your
`PATH`, add it or run `~/.local/bin/pf` directly.

Pin a version or choose another installation directory:

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | PF_VERSION=v1.3.1 sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | PF_INSTALL_DIR="$HOME/bin" sh
```

The [installer source](scripts/install.sh) is available to inspect before
running. Alternatively, download the `linux_amd64` or `linux_arm64` tarball
directly from [GitHub Releases](https://github.com/nskaggs/perfuncted/releases).

Verify the installation with `pf version` and `pf info`.

### One-time KDE Wayland setup

For complete desktop capture, including native file pickers, authorize Perfuncted
for KWin screenshots once. The installer offers this on an interactive KDE
Wayland session. For an unattended installation, explicitly opt in:

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | PF_KWIN_CAPTURE=yes sh
```

Already installed using Go or a release archive? Register the existing binary:

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | sh -s -- --authorize-kwin "$(command -v pf)"
PF_SCREEN_BACKEND=kwin-shot2 pf info
```

KWin decides authorization through its normal application registry. Stable non-symlink executable paths are required for KWin registration. Same-path
upgrades retain the registration; no sudo, logout or security-policy change is
needed on the tested Plasma 6.6 installation. See [desktop permissions](docs/desktop.md#native-kwin-screen-capture) for revocation and Go applications.

### Other installation methods

**Go developers:** To build the stable CLI, unpack the
[v1.4.0 source archive](https://github.com/nskaggs/perfuncted/archive/refs/tags/v1.4.0.tar.gz)
and run `go install ./cmd/pf` from its root. For an unreleased v2 CLI, pin a
published commit:

```sh
go install github.com/nskaggs/perfuncted/v2/cmd/pf@b017d1970e86
```

**Flatpak:** Download `perfuncted.flatpak` from [GitHub Releases](https://github.com/nskaggs/perfuncted/releases), then run:

```sh
flatpak install --user ./perfuncted.flatpak
flatpak run io.github.nskaggs.perfuncted info
```

See [Flatpak setup and permissions](docs/flatpak.md) for more information.

## Quickstart

Use these commands with the stable `v1.4.0` release or a current build. Open a
disposable editor, run `pf window list`, and copy the editor's window ID.

```sh
pf info
pf window list
pf window activate-id ID --verify
pf window active-info
pf screen grab --out screenshot.png
```

Replace `ID` with the editor's ID. If activation or the active-window check
fails, use `pf info` and the [desktop support guide](docs/desktop.md) to check
backend support and permissions.

### Targeted input and accessibility on `main`

Build from `main` to try the newer commands. Resolve one window and reuse its ID
for input or accessibility:

```sh
id=$(pf window find 'title=Editor' --one --json | jq -er .NativeID) || exit 1
pf a11y click --window-id "$id" --role-exact button --name-exact Save --expect-text Saved
```

Use `pf input type "Hello" --window-id "$id"` for literal text. Accessible
`--name` and `--role` still accept substrings. Remove `--expect-text` when you
want a dispatch receipt only. The text check observes presence in the original
window and can succeed if the text was already there.

For a window screenshot on native X11 with XTEST input, save capture metadata
and use the PNG's pixel coordinates:

```sh
pf screen grab --window-id "$id" --out before.png --metadata before.json
pf input click-window --capture before.json --x 20 --y 30
```

The capture must be from the same desktop, and the target must still be active,
at the recorded geometry, and reachable at that point. The check cannot lock
the desktop. Keep the PNG and its metadata together. Without `--capture`,
`click-window --window-id "$id"` takes window-relative logical coordinates.

### Common Linux desktop automation tasks

- [Move `xdotool` and `wmctrl` window scripts to KDE Plasma Wayland](docs/desktop.md#move-xdotool-and-wmctrl-scripts-to-kde-plasma-wayland).
- [Capture screenshots on KDE Plasma Wayland](#one-time-kde-wayland-setup), including native file pickers after KWin authorization.
- [Find an image on screen](docs-cli/pf_find_image.md) when porting a visual automation script. Check [desktop support](docs/desktop.md) for capture and input on your compositor.
- [Inspect accessible controls](docs/accessibility.md) when automating a desktop app or testing a GUI workflow.

## Capabilities

| Capability | Example commands |
| --- | --- |
| Windows and virtual desktops | `pf window list`, `pf window activate-id`, `pf desktop list` |
| Keyboard and pointer | `pf input type`, `pf input click-window`, `pf input move` |
| Screen capture and visual search | `pf screen grab`, `pf find image`, `pf find text` |
| Accessibility | `pf a11y apps`, `pf a11y wait`, `pf a11y action` |
| Repeatable workflows | `pf run task.pf`, `pf workflow status` |
| Managed sessions | `pf session start`, `pf session check` |

Availability varies with compositor and permissions. Prefer stable window IDs,
explicit coordinate spaces, scoped semantic selectors and independently
observed postconditions.

## Desktop support

Perfuncted supports X11 and supported Wayland environments, including GNOME,
KDE Plasma and Sway. Run `pf info` to inspect available capabilities.
Wayland portals may require explicit consent; the GNOME native bridge may
require a logout and login.

For complete KDE capture, follow the [one-time KDE Wayland setup](#one-time-kde-wayland-setup).
Perfuncted automatically prefers authorized native KWin capture; otherwise
it may fall back to the Screenshot portal, which can omit its own dialogs.
See [desktop support](docs/desktop.md) and [Flatpak permissions](docs/flatpak.md).

## Go library

Stable v1.4.0 uses a patched X11 dependency included in its
[source archive](https://github.com/nskaggs/perfuncted/archive/refs/tags/v1.4.0.tar.gz).
Unpack the archive. From your Go project's root, add the replacement before
building. Replace the example path with the unpacked directory:

```sh
go mod edit -replace=github.com/jezek/xgb=/path/to/perfuncted-1.4.0/third_party/xgb
go get github.com/nskaggs/perfuncted@v1.4.0
```

```go
import "github.com/nskaggs/perfuncted"

func enter() error {
    s, err := perfuncted.OpenDefault()
    if err != nil { return err }
    defer s.Close()
    return s.Do(perfuncted.Type("Hello"), perfuncted.Key("tab"))
}
```

See the [stable Go guide](https://github.com/nskaggs/perfuncted/blob/v1.4.0/docs/go-api.md)
and [v1.4.0 API reference](https://pkg.go.dev/github.com/nskaggs/perfuncted@v1.4.0).
To try the unreleased v2 module, use the [v2 development guide](docs/go-api.md).

## Documentation

- [CLI command reference](docs-cli/pf.md)
- [Desktop automation and permissions](docs/desktop.md)
- [Accessibility automation](docs/accessibility.md)
- [Flatpak installation](docs/flatpak.md)
- [Contributing](CONTRIBUTING.md)

## License

Apache 2.0. See [LICENSE](LICENSE).

### CLI migration (v2)

`pf screen grab` and `pf screen grab-region` use the backend's full capture when
`--rect` is omitted. Pass `--rect 0,0,1920,1080` to keep the former fixed crop.
For a change stream, use `pf screen watch --changes --json`. The default stream
requires verified desktop coordinates. Pass `--rect` or select a window when
the backend cannot verify them.

`--window` selects an exact title. Use `--window-contains` for a unique
substring or `--window-id` for a stable ID. Existing positional window commands,
`--window-title`, and `--output json` retain their meanings.

`pf input type` always types literal text, including braces. Use `pf input sendkeys '{ctrl+s}'` for interpreted key syntax. Both accept `--stdin`; specify either stdin or one positional argument. In CLI and workflow commands, `input type -- "--stdin"` types the flag literally. The old `type-literal` command is removed. Targeted `sendkeys` checks focus between parser-defined actions, accepts portable named keys, and rejects explicit key holds. Use Go `Window.Do` for a guarded batch. Window activation verifies actual focus by default; `--verify=false` explicitly requests dispatch only.
