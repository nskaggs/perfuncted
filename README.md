# Perfuncted

[![CI](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml/badge.svg)](https://github.com/nskaggs/perfuncted/actions/workflows/ci.yml)

Automate Linux desktop apps from the shell or Go. Find windows, type and click,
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
<summary>Go and Flatpak</summary>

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

This example opens FeatherPad, writes meeting notes, saves them, and checks the
file on disk. Install FeatherPad, add the Go module, and run the program:

```sh
go get github.com/nskaggs/perfuncted/v2
```

```go
package main

import (
    "context"
    "log"
    "os"
    "path/filepath"
    "time"

    "github.com/nskaggs/perfuncted/v2"
    "github.com/nskaggs/perfuncted/v2/window"
)

func main() {
    if err := writeNotes("meeting-notes.txt"); err != nil {
        log.Fatal(err)
    }
}

func writeNotes(path string) error {
    const notes = "Meeting notes\n\nConfirm the venue\nSend invitations\n"
    file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
    if err != nil {
        return err
    }
    if err := file.Close(); err != nil {
        return err
    }

    s, err := perfuncted.Open()
    if err != nil {
        return err
    }
    defer s.Close()
    s = s.WithTimeout(10 * time.Second)

    _, err = s.Launch(perfuncted.Command{Name: "featherpad", Args: []string{path}})
    if err != nil {
        return err
    }
    w, err := s.Windows().Wait(window.Match{TitleContains: filepath.Base(path)})
    if err != nil {
        return err
    }
    if err := w.Do(perfuncted.Type(notes), perfuncted.Hotkey("ctrl", "s")); err != nil {
        return err
    }

    return s.Wait(perfuncted.Predicate("notes saved", func(context.Context) (bool, error) {
        data, err := os.ReadFile(path)
        return string(data) == notes, err
    }))
}
```

For shell scripts, `pf run task.pf` runs a sequence of commands.
Use `pf --help` for commands, `pf docs` for the complete CLI reference,
or browse the [Go API](https://pkg.go.dev/github.com/nskaggs/perfuncted/v2).

## Contributing

[Contributing guide](CONTRIBUTING.md) · [Report an issue](https://github.com/nskaggs/perfuncted/issues)
