## pf screen wait-for-settle

Wait for a screen region to change and then settle

### Synopsis

Captures a baseline hash, yields to the caller's surrounding action model,
then waits for the region to change and become stable again. The CLI version
uses a no-op action so it still works as a pure readiness probe.

```
pf screen wait-for-settle [flags]
```

### Options

```
  -h, --help[=true|false]   help for wait-for-settle
      --poll string         poll interval (default "100ms")
      --rect string         x0,y0,x1,y1 (default "0,0,100,100")
      --stable string       consecutive identical samples required (default "3")
      --timeout string      timeout duration (default "5s")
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

