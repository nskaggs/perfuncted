## pf screen

Screen capture operations

### Options

```
  -h, --help[=true|false]   help for screen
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
* [pf screen get-all-pixels](pf_screen_get-all-pixels.md)	 - Capture the entire screen and output raw RGBA pixels to stdout
* [pf screen get-multiple-pixels](pf_screen_get-multiple-pixels.md)	 - Capture several pixels in one screen grab
* [pf screen grab](pf_screen_grab.md)	 - Capture the desktop, a screen region, or selected window as PNG
* [pf screen grab-full-hash](pf_screen_grab-full-hash.md)	 - Print the CRC32 hash of the full screen contents
* [pf screen grab-region](pf_screen_grab-region.md)	 - Capture a specific screen region or the entire desktop
* [pf screen hash](pf_screen_hash.md)	 - Print the CRC32 pixel hash of a screen region
* [pf screen pixel](pf_screen_pixel.md)	 - Print the RGB colour of a single pixel
* [pf screen resolution](pf_screen_resolution.md)	 - Print the screen resolution
* [pf screen wait-for-fn](pf_screen_wait-for-fn.md)	 - Wait for a screen region to satisfy a built-in predicate
* [pf screen wait-for-no-change](pf_screen_wait-for-no-change.md)	 - Wait for a screen region to stop changing
* [pf screen wait-for-no-change-from](pf_screen_wait-for-no-change-from.md)	 - Wait for a screen region to stop changing, starting from an initial hash
* [pf screen wait-for-settle](pf_screen_wait-for-settle.md)	 - Wait for a screen region to change and then settle
* [pf screen watch](pf_screen_watch.md)	 - Continuously observe changes in the desktop, a region, or a window

