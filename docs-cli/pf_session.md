## pf session

Session diagnostics and utilities

### Options

```
  -h, --help[=true|false]   help for session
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
* [pf session attach](pf_session_attach.md)	 - Manage named foreground headless sessions: attach
* [pf session check](pf_session_check.md)	 - Check if the current runtime environment is ready for automation
* [pf session cleanup](pf_session_cleanup.md)	 - Safely clean stale managed session runtimes
* [pf session inspect](pf_session_inspect.md)	 - Manage named foreground headless sessions: inspect
* [pf session list](pf_session_list.md)	 - Manage named foreground headless sessions: list
* [pf session recover](pf_session_recover.md)	 - Manage named foreground headless sessions: recover
* [pf session start](pf_session_start.md)	 - Start a headless sway session and print env vars
* [pf session stop](pf_session_stop.md)	 - Manage named foreground headless sessions: stop
* [pf session type](pf_session_type.md)	 - Print whether the current session is nested or host

