## pf window activate

Bring a selected window to the foreground

```
pf window activate [pattern] [flags]
```

### Options

```
  -h, --help[=true|false]         help for activate
      --verify[=true|false]       verify actual window focus (default true)
      --verify-poll duration      verification polling interval (default 50ms)
      --verify-timeout duration   maximum time to verify focus (default 2s)
      --window string             unique exact case-insensitive window title
      --window-contains string    unique case-insensitive title substring
      --window-id string          stable native window ID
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

