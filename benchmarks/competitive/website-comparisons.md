# Performance comparisons

The website highlights selected task-specific median verified completion results from the December 6, 2026 development qualification on an Intel Core i7-2600 (x86-64). The measured builds were published checkpoints [6442ea3c](https://github.com/nskaggs/perfuncted/commit/6442ea3cfc93fca3913a9478da333b101e206bb5) and [70989f30](https://github.com/nskaggs/perfuncted/commit/70989f3067d5e3eb3ec671ab23d39b737f24e78f), both ancestors of 2.2.0, not a fresh run of the final release. Each listed comparison completed 31 verified trials per tool. Ratios compare peer median elapsed time to pf median elapsed time, including operation verification. Results vary by desktop and workload; these are selected comparisons, not an overall ranking.

| Task | Desktop | Peer / workload | pf (ms) | Peer (ms) |
| --- | --- | --- | ---: | ---: |
| Type text | Sway | wtype with 5 ms setup delay; 35 characters | 23.838 | 175.954 |
| Complete workflow | X11 | xdotool + ImageMagick; switch focus, type, inspect title and capture | 16.856 | 149.187 |
| Repeated window inventory | X11 | xdotool search/title; 100 inventories in one workflow | 26.087 | 874.871 |
| Window inventory | X11 | wmctrl; 25 clients | 4.207 | 7.553 |
| Window bounds | KDE Wayland | kdotool; 24-client fixture | 5.545 | 6.595 |
| Activate window by title | X11 | xdotool | 16.990 | 79.315 |
| Minimize window | X11 | xdotool; 24 background windows | 7.697 | 178.839 |
| Single key | Sway | wtype with 5 ms setup delay | 7.679 | 16.040 |
| Pointer movement and queries | X11 | xdotool chain; 100 moves and position queries | 15.570 | 40.510 |
| Set clipboard | Sway | wl-copy from stdin, automatic MIME detection; pf direct text argument | 18.455 | 181.778 |
| Screenshot | Sway | grim; 3840x2160 PNG | 560.591 | 834.219 |
| Screenshot | X11 | ImageMagick; 1920x1080 PNG | 169.698 | 371.158 |
| Small screenshot region | X11 | ImageMagick; 3840x2160 desktop | 4.456 | 322.733 |
| Read one pixel | X11 | ImageMagick | 3.794 | 41.822 |
| Read raw screen pixels | X11 | ImageMagick; 1920x1080 RGBA | 56.848 | 189.063 |
| Locate short text | X11 | ImageMagick + Tesseract; sparse text fixture | 182.785 | 251.660 |

The clipboard comparison is specifically against the stdin invocation; direct-argument wl-copy was slightly faster than pf in that fixture. The qualified keyboard comparison used paced wtype because plain wtype did not verify all attempts. A subsequent release-development keyboard comparison had incomplete delivery and does not establish a new timing ranking. The KDE comparison is against kdotool, not against the faster busctl alternative.

See the [qualification harness at the measured checkpoint](https://github.com/nskaggs/perfuncted/tree/6442ea3cfc93fca3913a9478da333b101e206bb5/benchmarks/competitive) and [current benchmark tooling](https://github.com/nskaggs/perfuncted/tree/main/benchmarks).

Additional published Benchctl results are recorded in [the current performance report](performance.md). The landing page also uses the following more recent command-latency medians (operation independently verified; three or five trials per arm, except the wait clock starts on mapping). These supersede the two screenshot numbers above for the landing page.

| Task | Desktop | Peer | pf (ms) | Peer (ms) | Trials/tool |
| --- | --- | --- | ---: | ---: | ---: |
| Find a managed window by exact title | X11 | xdotool | 4.35 | 16.21 | 5 |
| Wait for newly visible window | X11 | xdotool | 5.17 | 501.98 | 5 |
| Full 4K PNG | Sway | grim | 163.49 | 417.24 | 3 |
| Full 1080p PNG | X11 | ImageMagick | 71.67 | 253.23 | 3 |

The newer benchmark code includes post-2.2.0 development revisions. See the current report for scope and build revisions.
