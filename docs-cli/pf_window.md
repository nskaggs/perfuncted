## pf window

Window management

### Options

```
  -h, --help[=true|false]   help for window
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
* [pf window activate](pf_window_activate.md)	 - Bring a selected window to the foreground
* [pf window activate-id](pf_window_activate-id.md)	 - Activate a specific window even when titles are duplicated
* [pf window active](pf_window_active.md)	 - Print the title of the currently focused window
* [pf window active-info](pf_window_active-info.md)	 - Show compositor state of the active window as JSON
* [pf window close](pf_window_close.md)	 - Close a selected window
* [pf window close-id](pf_window_close-id.md)	 - Close a specific window even when titles are duplicated
* [pf window cursor](pf_window_cursor.md)	 - Query actual compositor cursor coordinates
* [pf window find](pf_window_find.md)	 - Find matching windows, or require exactly one with --one
* [pf window find-by-title](pf_window_find-by-title.md)	 - Find a window by title and print info
* [pf window float](pf_window_float.md)	 - Remove a window from native KWin tiling, restoring floating behavior
* [pf window fullscreen](pf_window_fullscreen.md)	 - Fullscreen a window by title or stable ID
* [pf window get-geometry](pf_window_get-geometry.md)	 - Print reported window geometry
* [pf window is-visible](pf_window_is-visible.md)	 - Return whether a title identifies one discoverable window
* [pf window keep-above](pf_window_keep-above.md)	 - Change KWin window stacking state
* [pf window keep-below](pf_window_keep-below.md)	 - Change KWin window stacking state
* [pf window list](pf_window_list.md)	 - List windows
* [pf window maximize](pf_window_maximize.md)	 - Maximize a window by title or stable ID
* [pf window minimize](pf_window_minimize.md)	 - Minimize a window by title or stable ID
* [pf window move](pf_window_move.md)	 - Move a window to absolute screen coordinates
* [pf window resize](pf_window_resize.md)	 - Resize a window
* [pf window set-desktop](pf_window_set-desktop.md)	 - Move a window to an existing virtual desktop
* [pf window shade](pf_window_shade.md)	 - Toggle true KWin titlebar shading where supported
* [pf window tile](pf_window_tile.md)	 - Place a window in an existing KWin custom tile at a compositor-logical point
* [pf window unfullscreen](pf_window_unfullscreen.md)	 - Exit fullscreen for a window by title or stable ID
* [pf window wait-close](pf_window_wait-close.md)	 - Wait until matching windows disappear
* [pf window wait-for](pf_window_wait-for.md)	 - Wait until a matching window appears
* [pf window watch](pf_window_watch.md)	 - Stream window list changes

