## pf input click-window

Click a window-relative point or a pixel from a window capture

```
pf input click-window [flags]
```

### Options

```
      --button int          mouse button (default 1)
      --capture string      use window capture JSON metadata and image pixel coordinates (native X11/XTEST)
  -h, --help[=true|false]   help for click-window
      --id string           alias for --window-id
      --title string        unique window title substring
      --window-id string    stable ID from window discovery
      --x int               logical window-relative X (image pixel with --capture) (default -1)
      --y int               logical window-relative Y (image pixel with --capture) (default -1)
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

