## pf a11y fill

Replace a unique accessible control's editable text

```
pf a11y fill [flags]
```

### Options

```
      --allow-sensitive[=true|false]   include protected text and values
      --app string                     accessible application name substring
      --attribute stringArray          required attribute key=value (repeatable)
      --expect-text string             independently observe this accessible text after dispatch; does not prove causation
  -h, --help[=true|false]              help for fill
      --json[=true|false]              write machine-readable JSON
      --max-depth int                  maximum tree depth
      --max-nodes int                  maximum nodes
      --max-text-bytes int             maximum UTF-8 text bytes per node
      --max-total-bytes int            hard maximum serialized snapshot bytes
      --name string                    accessible name substring
      --name-exact string              exact accessible name (case-insensitive)
      --pid int32                      exact application process ID
      --role string                    accessible role substring
      --role-exact string              exact accessible role (case-insensitive)
      --state stringArray              required accessible state (repeatable)
      --text string                    accessible text substring
      --timeout duration               maximum duration of a verified action (default 5s)
      --value string                   replacement text (required; empty clears the control)
      --visible-only[=true|false]      exclude invisible/off-screen nodes
      --window string                  exact managed window title
      --window-contains string         unique managed window title substring
      --window-id string               managed window ID
```

### Options inherited from parent commands

```
      --input-backend string                     input backend: auto or remote-desktop (authorized Wayland portal/EIS) (default "auto")
      --nested[=true|false]                      start and target a new nested Wayland session
      --remember-input-permission[=true|false]   request persistent authorization for remote-desktop input
      --sync[=true|false]                        sync after observable mutating commands when supported
      --trace-actions[=true|false]               print each API action to stderr as it runs
      --trace-delay duration                     sleep after each traced action
```

### SEE ALSO

* [pf a11y](pf_a11y.md)	 - Inspect and operate the AT-SPI accessibility tree

