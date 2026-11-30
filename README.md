# Perfuncted

[![CI](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml/badge.svg)](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml)

Automate Linux desktop apps from the command line. Find windows, type and click,
capture screenshots, read text with OCR, and work with accessible controls.
Use your desktop or run workflows in an isolated session.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/nskaggs/perfuncted/main/scripts/install.sh | sh
pf info
```

Installs `pf` to `~/.local/bin`. Works with X11 and supported Wayland desktops.
Rerun the installer to update.

<details>
<summary>Install with Go or Flatpak</summary>

```sh
go install github.com/nskaggs/perfuncted/v2/cmd/pf@latest
```

For Flatpak, download `perfuncted.flatpak` from
[Releases](https://github.com/nskaggs/perfuncted/releases):

```sh
flatpak install --user ./perfuncted.flatpak
flatpak run io.github.nskaggs.perfuncted info
```

</details>

## Automate an app

With FeatherPad installed, this opens a document, writes meeting notes, saves it,
and checks the result:

```bash
set -euo pipefail
file=$(mktemp "$PWD/meeting-notes-XXXXXX.txt")
featherpad --standalone "$file" &
id=$(pf window wait-for "$(basename "$file")" --timeout 10s | cut -f1)
pf --sync input sendkeys --window-id "$id" \
  'Meeting notes{enter}{enter}Confirm the venue{enter}Send invitations{enter}{ctrl+s}'
pf window close-id "$id" --verify --verify-timeout 10s
printf 'Meeting notes\n\nConfirm the venue\nSend invitations\n' | cmp - "$file"
printf 'Saved %s\n' "$file"
```

Use `pf --help` to explore commands, `pf run task.pf` to run a script, and
`pf docs` to generate the full command reference.

Also available as a [Go library](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2).

## Contributing

[Contributing guide](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues)
