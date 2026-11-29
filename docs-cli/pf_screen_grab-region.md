## pf screen grab-region

Capture a specific screen region or the entire desktop

### Synopsis

Captures a specific screen region and outputs it as a PNG. Without --rect,
it captures the entire desktop.
If --out is not provided or is '-', the PNG data is written to stdout.
Otherwise, it is saved to the specified file.

```
pf screen grab-region [flags]
```

### Options

```
  -h, --help[=true|false]   help for grab-region
      --out string          output path or '-' for stdout (default "-")
      --rect string         x0,y0,x1,y1 (default: entire desktop)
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

* [pf screen](pf_screen.md)	 - Screen capture operations

