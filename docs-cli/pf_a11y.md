## pf a11y

Inspect and operate the AT-SPI accessibility tree

### Options

```
  -h, --help[=true|false]   help for a11y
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

* [pf](pf.md)	 - perfuncted — screen automation CLI
* [pf a11y action](pf_a11y_action.md)	 - Invoke one semantic AT-SPI action and optionally verify its result
* [pf a11y apps](pf_a11y_apps.md)	 - List registered accessible applications
* [pf a11y at-point](pf_a11y_at-point.md)	 - Show the accessible object at screen coordinates
* [pf a11y click](pf_a11y_click.md)	 - Invoke a unique accessible control's default action
* [pf a11y events](pf_a11y_events.md)	 - Stream bounded AT-SPI invalidation events
* [pf a11y fill](pf_a11y_fill.md)	 - Replace a unique accessible control's editable text
* [pf a11y find](pf_a11y_find.md)	 - Find semantic nodes in one application or managed window
* [pf a11y focus](pf_a11y_focus.md)	 - Resolve one semantic node and request AT-SPI focus
* [pf a11y focused](pf_a11y_focused.md)	 - Show the currently focused accessible node
* [pf a11y raw](pf_a11y_raw.md)	 - Invoke one typed AT-SPI primitive with an explicit handle
* [pf a11y text](pf_a11y_text.md)	 - Resolve one editable semantic node and replace its text
* [pf a11y tree](pf_a11y_tree.md)	 - Capture a bounded tree for one application or managed window
* [pf a11y wait](pf_a11y_wait.md)	 - Wait for a scoped accessible control state

