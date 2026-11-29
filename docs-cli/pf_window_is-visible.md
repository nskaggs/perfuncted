## pf window is-visible

Return whether a title identifies one discoverable window

### Synopsis

Checks window discovery, not whether pixels are unobstructed, on screen, or unminimized. Multiple matching windows return an ambiguity error.

```
pf window is-visible <title> [flags]
```

### Options

```
  -h, --help[=true|false]   help for is-visible
```

### Options inherited from parent commands

```
      --input-backend string                     input backend: auto or remote-desktop (authorized Wayland portal/EIS) (default "auto")
      --json[=true|false]                        request JSON on commands supporting JSON output
      --nested[=true|false]                      start and target a new nested Wayland session
      --remember-input-permission[=true|false]   request persistent authorization for remote-desktop input
      --sync[=true|false]                        sync after observable mutating commands when supported
      --trace-actions[=true|false]               print each API action to stderr as it runs
      --trace-delay duration                     sleep after each traced action
```

### SEE ALSO

* [pf window](pf_window.md)	 - Window management

