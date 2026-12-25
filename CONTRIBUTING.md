# Contributing

## Build and check a change

Use the Go toolchain specified in [go.mod](go.mod) and
[`just`](https://github.com/casey/just). Runtime checks need Linux.
Install the development tools with:

```sh
just install-dev-tools
```

Run `just precommit` while iterating and `just quality` before submitting.
Run integration checks sequentially because they share managed display and
temporary-session resources:

```sh
just test-integration
```

The display, Wayland, X11, D-Bus, clipboard, and test-application dependencies
are listed in [the CI workflow](.github/workflows/ci.yml).
The isolated file chooser test also needs KDialog and xdotool. Run it with
`go test -tags=integration ./cmd/pf -run TestSelectFileWithoutClientListOrClipboard -count=1 -v`.

Keep tests with their implementation component. Use separate files for distinct
components, build constraints, external test packages, independent harnesses,
and shared fixtures. Add tests for changed behavior, including relevant failures.

## Find the implementation

Follow `session.WithTimeout(timeout).Screen().Capture()` through
[session_operations.go](session_operations.go) and
[session_scope.go](session_scope.go).
[session.go](session.go) connects the capability owners.
Screen operations run through [internal/sessionscreen](internal/sessionscreen).
Window capture and guarded X11 clicks share [session_capture.go](session_capture.go).
Capture coordinates live in [screen/capture_metadata.go](screen/capture_metadata.go).

[scripts/cli-mapping.yaml](scripts/cli-mapping.yaml) supplies command names and
help text to [scripts/gen_cli](scripts/gen_cli). After changing the mapping,
regenerate the Go commands and check the API relationship:

```sh
just generate
just check-generate
just check-api-sync
```

## Documentation

Keep user instructions in [README.md](README.md) and contributor procedures here.
Describe current behavior, use public examples, and keep each explanation in
one place. Update examples when an API or command changes. Keep private notes,
plans, credentials, diagnostic logs, and machine identifiers outside tracked
content.

Command help is the source for the complete CLI reference. Generate a local
copy when needed:

```sh
just docs
# Choose another output directory:
just docs /tmp/perfuncted-cli-reference
```

Generated Markdown is local output and is not committed. `just check-api-sync`
generates fresh command details in a temporary directory before comparing them
with the public Go API. `just check-docs` checks help descriptions and Go
documentation. Use [compiled examples](example_external_test.go) when updating
the README.

## Desktop acceptance

Run ordinary tests before touching a desktop:

```sh
go test -count=1 ./...
go test -race ./input ./cmd/pf
go test ./cmd/pf -run '^$' -fuzz '^FuzzWindowRelativePoint$' -fuzztime=5s
```

Use disposable applications. Start with `pf info`, `pf output list`, and
`pf window list`. Record the selected backend, output geometry, scale,
and stable window IDs. Verify activation before sending input.

Test both the expected effect and rejection when the target is unavailable.
For a file chooser, check closure and clipboard restoration, then verify the
application's result. Record the compositor and configuration with the outcome.

Synthetic D-Bus and socket fixtures cover portal/EIS authorization, input
delivery, screenshot decoding, cancellation, revocation, and unsupported paths.
They validate protocol behavior. The isolated KDE test below exercises the
real consent UI. Attended checks still require a visible desktop and an operator.

To verify RemoteDesktop consent and actual input delivery on a visible
GNOME or KDE desktop, check allowed and denied requests,
cancellation, revocation, application restart, and explicitly enabled permission
restoration. GNOME bridge checks require the host bridge.

For live Firefox keyboard acceptance, use an authorized unlocked desktop:

```sh
PF_LIVE_KEYBOARD_TEST=1 PF_BIN="$(command -v pf)" go test -tags integration ./integration/live -run '^TestLiveFirefoxKeyboardRegression$' -v
```

This test creates a disposable window and checks its identity before input.
Run it without competing desktop activity. A successful backend dispatch or
protocol acknowledgement does not prove an application completed the task.

## Latest frame preview

For GNOME and KDE, use an isolated desktop with a working ScreenCast
portal and PipeWire. Open a test window with changing content and a
second window with a different color. Run `pf screen latest --portal
window --include-pixels`, select the test window and cover it. Decode
the PNGs and check the test content, `portal.source_type` and pixel bounds.
There must be no desktop mapping or window ID. Repeat with `--portal monitor`
and check the visible desktop instead. Test dismissal and cancellation in
the chooser, then stop an active share with the desktop indicator. Check
that reads end, queued images are discarded and the consumer exits.

Use a private headless Sway desktop to check `screen latest`. For example,
`just test-capture sway mixed-accept` selects one 125% output beside a
100% output. It tests mapping, slow readers, cancellation, resource use,
transient layout changes and unplugging the selected output.

Run `just test-capture sway window` to check isolated pixels under an
overlay, resize, closure and cleanup. Compare `reopen` and `toplevel`
for repeated and persistent capture of the same isolated window.

Use `fractional-accept` for a single 125% output or `multi-accept` for
two 100% outputs. Replace `accept` with `pairs` to compare five alternating
runs of warm region capture and native preview on the same session, then
reconstruct ordered Watch frames. Each run submits 300 changes at 10 Hz.
Compare coverage and final markers before comparing process CPU and
95th percentile submission-to-delivery time.

## Release acceptance

Run the display-specific gates used by CI:

```sh
just test-release-matrix headless-x11
just test-release-matrix nested-x11
just test-release-matrix headless-wayland
just test-release-matrix nested-wayland
```

Use a fresh test process for each acceptance pass with `-count=1`.
Keep independent visual and editor scenarios on fresh desktops. Run the regular
integration suite separately. Shared-desktop behavior needs its own evidence.

Run `just test-desktop-launch` for the full launch suite or select cases by
name, e.g. `just test-desktop-launch 'Xfce|LXQt'`. `just test-cinnamon`
runs both Cinnamon cases. Each case starts a private desktop with its own
home and D-Bus session. The tests exercise the listed window managers and
applications without starting a full login session.

| Cases | Window manager or compositor | Application |
| --- | --- | --- |
| Cinnamon-X11, Cinnamon-Wayland | Cinnamon with Muffin | Nemo |
| Xfce-X11, Xfce-Sway, Xfce-Labwc | Xfwm4, Sway, Labwc | Thunar |
| MATE-X11, Caja-Xwayland | Marco, Sway with Xwayland | Caja |
| LXQt-X11, LXQt-KWin, LXQt-Sway, LXQt-Labwc | Openbox, KWin Wayland, Sway, Labwc | PCManFM-Qt |
| KDE-X11, KDE-Wayland, GNOME, Sway | KWin X11, KWin Wayland, GNOME Shell, Sway | FeatherPad |

Install the selected applications and window managers, Mesa software rendering,
dbus-run-session, gdbus and GSettings. X11 needs Xvfb, xauth, xprop and Xterm
with the fixed font. Wayland needs foot and the appropriate GTK or Qt Wayland
plugins. Nested Cinnamon also needs Xvfb and xauth. GNOME needs Bubblewrap.
Only the Caja case on Sway needs Xwayland.

The tests verify placement and focus from a second CLI process, launch a
terminal, then reactivate and close the first window by ID. Labwc exposes
discovery without placement. Its tests check that move and resize requests
fail before starting the application and that discovery works separately.

For Linux desktop input changes, also run these receiver tests on a host with
the listed compositors. Each command starts a private D-Bus session and two
foot terminals. Missing prerequisites fail the requested test.

```sh
just test-native-desktop managed
just test-native-desktop sway
just test-native-desktop GNOME
PF_FIRST_MOVE=1 just test-native-desktop GNOME
just test-native-desktop KDE
```

Use a recent foot with `colors-dark`, Mesa software rendering, D-Bus utilities
and the desktop dependencies for the selected mode.

* Managed Sway checks the first click, wheel events and keyboard delivery.
  The terminal scroll multiplier is one so each notch produces one press.
  External Sway checks empty-seat refusal and a single-session sequence.
* GNOME Shell 51 needs Bubblewrap, GSettings and a virtual monitor. It starts
  on the desktop with hot corners enabled. The two cases exercise a first
  click and a separate first move in fresh sessions.
* KWin needs Xvfb, xdotool, ImageMagick, PipeWire, xdg-desktop-portal and its
  KDE backend. Only the private 1280×800 X server receives consent clicks.
  The test expects the English Remote Control dialog at the tested geometry
  and fails on unfamiliar layouts. It reads pixels from the outer display
  to avoid requesting a second portal grant for screenshots.

Check both the focused receiver and the decoy. The positive case requires
the expected button pair, focus change, exact input line, application colors
and clipboard text across independent commands.

| Surface | Required evidence |
| --- | --- |
| Go scripting and window steps | Editor content persisted and checked independently |
| Script completion and ID reuse | Success and failure receipts, file contents, PNG and hash results, no post-failure output |
| Clipboard | Native tools in both directions, whitespace, multiline text, and Unicode |
| Visual search and OCR | Independent positions and geometry, ordered results, successful no-match |
| Screen streams | Exact dirty regions on X11; reconstruction across Wayland redraws and resyncs |
| Timed movement and drag | Native event sequence, final position, cancellation release, unsupported coordinates rejected before dispatch |
| Pointer and global input observation | Independent X11 readback and event delivery, explicit unsupported Wayland results |
| Window capture | Identity, geometry, pixels, metadata, and redirected X11 capture under an occluder |
| Capture-based input | Native X11 events at the selected pixel; stale geometry rejected before pointer movement |
| Named sessions | Independent owners, attachment, distinct clipboard contents, rejected duplicates, complete shutdown |
| Accessibility | Real Qt/GTK state waits, scoped absence, verified mutations, and saved content |
| Workflow control | Real pause, resume, and stop; process protocol and stale-owner checks |
| Packaging | Static binary, GoReleaser smoke test, and verified release archives |

This inventory defines required scenarios, not universal coverage of every
method, flag, or desktop. GNOME/KWin native input, portal permissions, uinput,
and hardware-specific behavior require the relevant environment.

The [command coverage ledger](cmd/pf/testdata/release-command-coverage.tsv)
maps each runnable command to a named acceptance scenario and evidence tier.
The gate rejects missing or stale entries, unknown tiers, unmapped commands,
and absent test references:

```sh
just test-release-command-contracts
```

This gate also runs in `just quality`. It requires explicit passing events
from the named tests, including their subtests. Display, named-session, and
AT-SPI lanes likewise reject a zero exit status with no matching test.
Deterministic command contracts supplement desktop scenarios; they do not
claim a live pass for every backend. Native KDE acceptance is also required
by CI and the tagged-release workflow.

Run the KWin target capture check with a test binary named `pf` and the
`foot`, `kwin_wayland` and `kbuildsycoca6` dependencies:

```sh
go build -o /absolute/test/path/pf ./cmd/pf
PF_KDE_CLI_BINARY=/absolute/test/path/pf PF_KDE_CAPTURE_ACCEPTANCE=1 PF_KDE_TEST_OUTPUTS=2 scripts/verify-kde-wayland-automation.sh
```

The check grants capture permission in a private application registry. Two
native Wayland fixtures exercise full occlusion and decorated frame geometry.
It also checks focus, pointer position, visible stacking, and permission and
minimization refusals.

## Screenshot benchmarks

Measure `Screenshotter.Grab` separately from hashing, pixel conversion,
and optional PNG encoding. Real capture benchmarks require both the
`desktopbench` build tag and an explicit opt-in:

```sh
export GOWORK=off
export PERFUNCTED_CAPTURE_BENCH_REAL=1
CGO_ENABLED=0 go test -tags=desktopbench ./screen -run '^$' -bench '^BenchmarkCaptureX11$' -benchmem -benchtime=3x -count=3 -v
CGO_ENABLED=0 go test -tags=desktopbench . -run '^$' -bench '^BenchmarkDesktopCapture$' -benchmem -benchtime=3x -count=3 -v
```

The X11 benchmark starts a private Xvfb server and does not use the caller's
display. The root benchmark starts a private headless Sway session.
Neither stores screenshot pixels. Use `just desktop-benchmark` for the
ordinary headless Wayland performance lane.

Go's `ns/op`, `B/op`, and `allocs/op` cover the timed operation.
Warm full-frame and region runs collect 50 additional samples for min, median,
p95, and max. First-frame runs use fresh sessions and report a Go average;
the small sample count does not support p95. The Sway lane labels the concrete
backend and separates direct backend calls from the public session facade.

Publish the commit, runtime, compositor, geometry, and measurement method.
Missing providers are skipped or failed setup, never zero-latency results.
Omit host identifiers, raw pixels, window titles, portal URIs, and tokens.

Portal capture opens a new screenshot request for each frame, decodes the full
image, and then crops the requested region. Ext-image-copy backends retain
capture proxies between frames. Compare those lifecycles explicitly.
A headless run cannot establish whether user consent was prompted or retained.
Attended GNOME, KDE, and portal checks are separate from these benchmarks.

## Publish a release

The [release workflow](.github/workflows/release.yml) builds artifacts from
clean `vX.Y.Z` tags. Prerelease tags are excluded from GitHub release
publication. The workflow reruns quality checks and native KDE acceptance.
Releases include native and source archives
alongside checksums and provenance. Tag pushes prepare a
qualified draft; they never publish it.

Before tagging, run:

```sh
just quality
just test-integration
just test-release-static
```

Quality includes generated Go parity, help and API checks, external module
consumption, and command contract acceptance. The direct release verifier
also generates its own temporary command reference.

Use an annotated tag for curated release notes. The tag message supplies the
release body; lightweight tags use GitHub-generated notes. Lead with the
user-visible result, group related changes, and keep validation factual.
The comparison link supplies the full commit list.

After pushing the annotated stable tag, wait for the Release workflow and the
normal mainline CI run for the exact commit to succeed. The draft qualification
exercises actual uploaded artifacts, including both embedded verifiers, a strict
installer and a native atomic updater transaction using the genuine attestation.
It retains a tag/commit/checksum receipt in the successful run. Draft assets
are not publicly downloadable, so the integration tests supply downloaded
asset bytes through isolated fixture transports; signature verification is real.

To publish the already-qualified draft, explicitly dispatch the Release workflow
on main with the stable tag and successful draft qualification run ID. It
requires the matching successful mainline CI run, re-downloads the draft and
compares every asset to the qualification receipt before publishing. It never
rebuilds the artifacts. If anything fails, leave the release in draft. If code
changes are necessary after tagging, use a new version rather than moving a
release tag.

### Release provenance

Official stable releases are produced by the tagged GitHub Actions release
workflow, not by locally uploading a binary. The workflow builds and tests the
release, keeps it in draft, generates GitHub/Sigstore build attestations for
the archives, the exact native binaries they contain, the source archive,
and the checksum file, then verifies provenance and uploaded
bytes before publication. The DEB, RPM and Arch definitions remain available in
the GoReleaser configuration, but official releases skip nFPM. The embedded
updater verifier is tested against both signed archives before publishing. Published release assets must not be replaced; use a new version
to correct a release. Enable immutable releases in repository settings after
the draft-first workflow is deployed. The official standalone CLI embeds its verifier, used only for explicit
updates. No separate installed verifier or background service is required.
