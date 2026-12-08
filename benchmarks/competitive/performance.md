# Perfuncted performance

These measurements compare specific operations in isolated Xvfb/Openbox, Sway, and KWin 6 sessions. Each comparison used the same host and fixture for both tools. The fixture checked the result independently of the timed command. The table reports medians in milliseconds. Command latency includes process startup. The window appearance test starts its timer when the fixture maps the target.

| Desktop | Workload | Perfuncted | Peer | Samples per tool |
| --- | --- | ---: | --- | ---: |
| X11 | Find a managed window by exact title | 4.35 | xdotool 16.21 | 5 |
| X11 | Read geometry by ID with 25 clients | 2.58 | xdotool 2.55 | 3 |
| X11 | Query pointer position | 2.92 | xdotool 2.34 | 5 |
| X11 | Wait for a newly visible window | 5.17 | xdotool 501.98 | 5 |
| X11 | Move and deliver a left click | 2.90 | xdotool 2.51 | 5 |
| X11 | Drag with one direct movement | 3.77 | xdotool chained 3.21 | 3 |
| X11 | Move the pointer 100 times in one process | 7.73 | xdotool chained 10.11 | 3 |
| X11 | Deliver 32 wheel-up steps in one command | 5.61 | xdotool 4.76 | 5 |
| X11 | Deliver one key to the focused client | 3.09 | xdotool 2.63 | 5 |
| X11 | Type 35 characters into the focused client | 5.48 | xdotool 9.32 | 5 |
| X11 | Read a large clipboard selection | 6.52 | xclip 8.71 | 5 |
| X11 | Paste Unicode text into a GTK entry | 8.05 | xclip and xdotool 14.01 | 3 |
| X11 | Full 1920 × 1080 PNG | 71.67 | ImageMagick 253.23 | 3 |
| X11 | Full 3840 × 2160 PNG | 254.61 | ImageMagick 880.44 | 3 |
| X11 | Wait for an 8 × 8 pixel transition | 3.45 | X11 GetImage loop 3.07 | 5 |
| Sway | Activate a window by ID with 25 clients | 4.67 | swaymsg 1.69 | 5 |
| Sway | Read geometry by ID with 25 clients | 4.09 | swaymsg 3.46 | 3 |
| Sway | Move and deliver a left click | 4.15 | swaymsg 2.69 | 3 |
| Sway | Deliver a 60-pixel upward scroll to a Wayland client | 5.94 | Native virtual pointer 6.01 | 3 |
| Sway | Read 4,160,000 clipboard bytes | 12.43 | wl-paste 8.52 | 5 |
| Sway | Deliver one key to a GTK entry | 7.29 | wtype 11.03 | 3 |
| Sway | Type 35 characters into a GTK entry | 7.32 | wtype with 5 ms lead-in 172.89 | 3 |
| Sway | Full 1280 × 720 PNG | 30.25 | grim 59.11 | 3 |
| Sway | Full 3840 × 2160 PNG | 163.49 | grim 417.24 | 3 |
| Sway | Wait for an 8 × 8 pixel transition | 23.66 | grim loop 24.72 | 5 |
| KWin | Get a window's title and frame geometry by ID | 5.60 | busctl 3.73 | 5 |
| KWin | Get a window's frame bounds by ID | 5.45 | busctl 3.80 | 3 |
| KWin | Read the active window's title with three clients | 7.97 | kdotool 6.15 | 3 |
| KWin | List window metadata with three clients | 9.26 | kdotool running an inventory script 7.03 | 3 |
| KWin | Read a short Unicode clipboard selection | 9.91 | wl-paste 8.57 | 3 |
| KWin | Read 4,160,000 clipboard bytes | 13.42 | wl-paste 11.01 | 3 |
| KWin | Deliver one upward wheel notch after portal approval | 33.37 | libei 32.20 | 3 |
| KWin | Deliver an absolute drag after portal approval | 46.99 | libei 49.70 | 3 |
| KWin | Activate a window by ID, through verified focus | 9.23 | kdotool 10.02 | 3 |
| KWin | Request a graceful close by ID | 8.39 | kdotool 6.22 | 3 |
| KWin | List virtual desktops and identify the current one | 6.13 | busctl 3.96 | 5 |
| KWin | Switch virtual desktops | 5.82 | busctl 3.43 | 5 |
| KWin | Full 1024 × 768 PNG with a static dialog | 68.62 | Spectacle 425.10 | 3 |
| KWin | Full 3840 × 2160 PNG with a static dialog | 408.55 | Spectacle 933.82 | 3 |
| KWin | Hash an in-bounds 8 × 8 region | 16.09 | ScreenShot2 CaptureArea 8.89 | 5 |
| KWin | Wait for an in-bounds 8 × 8 pixel transition | 16.45 | ScreenShot2 CaptureArea loop 8.46 | 5 |

The suite checked window IDs, pointer coordinates, clipboard bytes, application input, or decoded screenshot pixels as appropriate. The pointer batch checked the final position. PNG encoding settings and output sizes can differ. For Sway typing, wtype without the keymap lead-in dropped characters in the fixture. The table uses the wtype invocation that delivered the complete string in every measured trial.

The KWin captures used ScreenShot2 authorization inside the test session. Spectacle ran in background mode with notifications suppressed. After one warmup per tool, each pair matched on 786,429 of 786,432 decoded pixels at 1024 × 768 and 8,294,396 of 8,294,400 at 3840 × 2160. At the differing pixels, the RGB channels differed by at most one level out of 255 and alpha matched.

The X11 and Sway visual-wait timers start immediately before launching the waiter and requesting the same solid-color change. Both tools check the same 8 × 8 region at 10 ms intervals and return the same verified pixel hash. The X11 peer uses the core GetImage request. The Sway peer decodes a region captured by grim at each sample.

KWin region hashing fell from 26.90 ms to 16.35 ms across 11 verified pairs by using the requested capture to verify authorization. The separate five-pair native comparison verified the same in-bounds pixels and hash. The native area method also returns pixels for fully off-screen regions. Perfuncted uses the physical workspace capture to preserve its crop coordinates, edge padding and out-of-bounds errors.

The KWin visual wait uses the same first capture for authorization and the first hash observation. That reduced the median from 25.17 ms to 16.46 ms across 11 verified pairs. The fixture switched between two virtual desktops and checked byte-exact crop parity in both scenes. A separate five-pair native workspace comparison measured 16.27 ms for Perfuncted and 17.80 ms for the native workspace loop. The area peer transfers only the requested rectangle, which accounts for the smaller in-bounds result.

The focus and desktop switch fixtures verified the final state for both commands. For Sway focus, Perfuncted validates the window before issuing the command and observes focus before returning. For the KWin switch, the Perfuncted CLI resolves the selector and confirms the transition. From invocation through the fixture's independent verification, the KWin switch medians were 9.70 ms for Perfuncted and 6.94 ms for busctl. The KWin queries include Perfuncted's Wayland compositor identification. For the Sway clipboard read, Perfuncted buffers the complete selection and checks its size before writing to standard output. The wl-paste command streams the selection.

The KWin focus test includes GTK observing focus and the command returning. For graceful close, the fixture measured 35.32 ms for Perfuncted and 32.78 ms for kdotool from invocation through independently verified window disappearance. With Perfuncted's explicit `--verify`, those medians were 36.84 ms and 32.58 ms in a separate run. The close requests were sent to newly created GTK clients that exited normally on both arms.

Searching eight KWin windows with the same exact title and returning their verified metadata fell from 37.03 ms to 15.37 ms across 11 pairs. Perfuncted refreshes the matching windows together and checks each refreshed identity against discovery. In a separate three-pair comparison, Perfuncted returned the eight identities and their metadata in 15.88 ms. The kdotool search returned the same eight identities in 9.31 ms.

On Sway, the eight-window lookup fell from 12.53 ms to 6.56 ms across 11 pairs after Perfuncted began refreshing all eight identities against one fresh tree. The subsequent three-pair comparison measured 7.30 ms for Perfuncted with full metadata and 6.51 ms for swaymsg with a title filter that returned the same IDs, PIDs, and titles. On X11, Perfuncted already returned the full metadata in 6.33 ms and xdotool returned the same eight IDs in 50.83 ms across three pairs.

Most measurements used code at `51d9c1ef`. The X11 wait result uses the client-list event change in `73f9f5b7`. A separate paired run showed a reduction from 71.44 ms to 7.86 ms in time from window mapping to a verified result across 11 confirmation pairs. The wait checks the predicate again on each event hint and still polls for changes outside the client list.

The X11 click row uses the direct click route in `95bf46d7`. The fixture observed the position and both button events in the target client. Command latency fell from 3.72 ms to 3.12 ms in an 11-pair confirmation run. The X11 keyboard rows use the direct keyboard route in `47c8f9ab`. The fixture checked each key press and release in order on the focused window. The separate typing confirmation run reduced the median from 5.52 ms to 4.99 ms over 11 pairs. The xdotool click and keyboard runs used zero configured event delay.

The direct X11 drag fixture observed the press, a motion event with the button held, and the release at the destination. The X11 wheel benchmark verified all 32 press and release pairs against an unpaced xdotool invocation. Checking both halves in one round trip per step in `17cf062c` reduced the wheel median from 6.85 ms to 5.49 ms across 11 confirmation pairs.

The X11 paste test used Perfuncted at `28560b07`. The peer wrote the selection with xclip, read the exact bytes back to verify availability, then dispatched the shortcut with xdotool. Timing through command return and independently observed entry contents was 19.44 ms for Perfuncted and 30.83 ms for the peer.

On Sway, reusing Perfuncted’s native clipboard owner for explicit paste reduced the median command time from 27.64 ms to 11.30 ms across 11 verified pairs. Timing through command return and GTK receiving the full Unicode payload went from 41.64 ms to 20.55 ms. The wl-copy and wtype combination failed to insert the payload in the same fixture, even when wl-paste could read back the selection.

On Sway, pointer-only startup in `96f016f0` reduced direct drag command latency from 7.86 ms to 5.64 ms across 11 pairs. GTK observed the press, motion while held, and release at the destination. The equivalent swaymsg sequence delivered both button events but omitted the held motion, so it has no comparable timing here. The X11 table uses a fresh comparison of the same Perfuncted change against xdotool.

Reusing pointer-only startup for `pf scroll up --clicks 4` reduced the median from 8.62 ms to 6.57 ms across 11 verified pairs on Sway. Both Perfuncted and the native peer send a continuous 60-pixel vertical axis event. Timing includes command completion and delivery of the axis event and its frame to the target Wayland client.

For the KWin clipboard tests, wl-copy published the same UTF-8 selection before each timed read. The fixture checked the selection before the timer and compared all output bytes after the command returned. As on Sway, Perfuncted checks the complete bounded transfer before writing output.
A separate KWin test started with a different selection, published short Unicode text, and read it back with an independent wl-paste process. Timing through verified readback was 22.94 ms for Perfuncted and 19.62 ms for wl-copy across three pairs. Perfuncted also reads the selection back before its command returns to verify that the new owner is serving the requested bytes. The 64 KiB test had large delays in both command execution and the separate consumer, so the short-text result is the only publication timing reported here.

In an isolated KWin session, each input command requested fresh Remote Desktop portal approval. The paste timer started when the fixture clicked Approve and ended after both command exit and GTK receiving the full Unicode text. Using Perfuncted's native clipboard owner with global flags before `paste` in `aa11cced` reduced the median from 70.46 ms to 53.72 ms across 11 paired trials. In a fresh three-pair comparison, Perfuncted took 47.97 ms and the peer took 45.87 ms. The peer used wl-copy, verified the exact bytes with wl-paste, and sent Ctrl+V through the portal's D-Bus keyboard API. A separate named-key check verified the exact resulting text for both paths. The three named-key pairs varied in which tool finished first.

The KWin scroll comparison timed from fresh portal approval through command exit and GTK receiving one upward wheel notch. Both Perfuncted and the native libei sender delivered the same discrete notch, 15-pixel axis displacement, and frame to the target Wayland client.

The same isolated KWin setup verified an absolute click and compared direct drag through EIS. Both drag commands were timed from portal approval through GTK release and command exit. The fixture checked the exact starting coordinates, press, held motion to the destination, and release. Both clients waited for EIS compositor acknowledgments around the drag. An earlier Perfuncted-only run measured 41.19 ms across three trials.

In a separate library benchmark, 100 absolute pointer moves took 9.37 ms after authorization and session setup, down from 10.74 ms across 11 paired trials. Each move still waited for its EIS acknowledgment. GTK verified the final coordinates in every trial.

These are small, workload-specific samples. See the [competitive fixture guide](README.txt) and [Benchctl guide](../benchctl/README.md) to reproduce the comparisons.
