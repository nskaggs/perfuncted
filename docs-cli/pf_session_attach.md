## pf session attach

Manage named foreground headless sessions: attach

```
pf session attach NAME [flags]
```

### Options

```
  -h, --help[=true|false]        help for attach
      --output string            plain|json (default "plain")
      --print-env[=true|false]   emit shell exports (also the plain-output default)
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

* [pf session](pf_session.md)	 - Session diagnostics and utilities

