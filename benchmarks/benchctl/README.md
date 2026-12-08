# Benchctl performance campaigns

Use Benchctl for focused implementation performance work. Perfuncted owns
the workload and correctness oracle; Benchctl owns paired measurement,
screening, confirmation, champion promotion, provenance and receipts.
Benchctl is optional and is not a product, build or public CI dependency.

From the repository root, with the current Benchctl on PATH:

    benchmarks/benchctl/init.sh /tmp/pf-campaign desktop pointer-move
    benchctl try --state /tmp/pf-campaign --build --label "reduce pointer round trips" --promote
    benchctl status --state /tmp/pf-campaign
    benchctl compare --state /tmp/pf-campaign --reference-label pf --peer xdotool=/usr/bin/xdotool --trials 11
    benchctl opportunities --report /tmp/pf-campaign/runs/compare-ID/comparison.json

Supply --baseline FILE immediately after the state path to retain an
existing reference binary rather than build the current source. Use a new
state directory outside the checkout when fixture inputs change.

The desktop profile uses a private authenticated Xvfb/Openbox display,
two managed windows with overlapping titles, and independent native X11 verification of focus,
inventory and pointer state. The session is reused within each stage,
with a verified reset before every invocation. The service is stopped
and its owner identity monitored; it never targets the user's desktop.
Available cases: active-title, window-find, window-find-substring,
window-find-ambiguous, window-list, pointer-query,
pointer-move. Select window-wait-appear explicitly to measure time from
mapping a new managed window to returning its independently verified ID.
Select pointer-click explicitly to verify a left-button press and release
at the same point inside a known X11 client. Select pointer-scroll or
pointer-scroll-batch to verify 1 or 32 wheel-up steps with the pointer
already inside that client. Select pointer-drag to verify a press,
a direct move while the button is held, and release at the destination.
Select keyboard-key or keyboard-type explicitly to verify balanced key
presses and releases in order on the focused X11 client.
Select clipboard-paste to verify Unicode text in a newly focused GTK entry.
The xdotool arm sets the clipboard with xclip and reads back the exact
selection before dispatching the shortcut. This case requires xclip and
the system Python with GTK 3 bindings for the existing GTK fixture.
The xdotool adapter has no equivalent full window inventory;
this is a capability difference, not a timing. Window discovery compares
the verified exact target ID or complete matching ID set, not identical output schemas.
The xdotool protocol requires the manifest-pinned executable and the verified
3.20160805.1 capability contract; other versions fail closed.

For Sway peer comparisons, supply a retained Perfuncted executable for
fixture setup and select cases for a single peer:

    benchmarks/benchctl/init.sh /tmp/pf-sway-peer --baseline /path/to/pf sway 'window activate --id 25 clients'
    benchctl compare --state /tmp/pf-sway-peer --reference-label pf --peer swaymsg=/usr/bin/swaymsg --trials 5

The Sway profile reuses the isolated Sway fixture and its verification.
It accepts swaymsg for focus, close, pointer and selected inventory cases,
wl-paste for clipboard reads, and grim for full PNG captures. The main
metric is command latency, gated on successful fixture verification.
Verified, observed, and CPU durations are retained when the fixture
provides them. The pinned setup build stays fixed across candidate changes.

For other existing focused fixtures, use explicit case selections:

    benchmarks/benchctl/init.sh /tmp/pf-command legacy 'command:window active#X11 title'
    benchmarks/benchctl/init.sh /tmp/pf-batch legacy 'batch:pointer location'
    benchmarks/benchctl/init.sh /tmp/pf-sway legacy 'sway:active window title'

Select an explicit #variant when a command has multiple variants.
The adapter retains existing independently verified fixture evidence
and accepts exactly one measured Perfuncted trial plus its warmup, not
a legacy median or unverified sample. These fixtures still perform their
own setup; use the reusable desktop profile where it covers the workload.

Native Go benchmarks can use:

    benchmarks/benchctl/init.sh STATE go PACKAGE BENCHMARK VERIFY_TEST ITERATIONS

The exact benchmark and independent named correctness test are required.
The manifest gates ns/op with allocation and byte-count nonregression.
Keep the existing public competitive and CI regression entry points for
full cross-compositor reports and KWin/portal-specific qualification.
Do not run those extended suites automatically for a focused change.

Campaign initialization resolves the effective Go toolchain once, pins its
driver, compiler/linker/assembler and other tool binaries, and uses an
explicit clean build environment with automatic toolchain selection disabled.
The legacy fixture contract also records available and absent executable
dependencies under its fixed PATH; it refuses to download dependencies
during a measured trial. Reinitialize after changing the toolchain or
installing/upgrading a fixture dependency.
