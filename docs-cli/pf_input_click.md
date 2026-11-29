## pf input click

Click a mouse button at coordinates

```
pf input click [flags]
```

### Options

```
      --button int          1=left 2=middle 3=right (default 1)
      --delay string        delay between clicks (default "0")
  -h, --help[=true|false]   help for click
      --repeat int          repeat count (default 1)
      --x int               x coordinate
      --y int               y coordinate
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

* [pf input](pf_input.md)	 - Mouse and keyboard injection

