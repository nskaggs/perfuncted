Competitive benchmark reproduction
==================================

Run from the repository root:

    benchmarks/competitive/run.sh
    benchmarks/competitive/run.sh --revision HEAD --suite x11
    benchmarks/competitive/run.sh --suite uinput

Use --help for all options. Default builds the pinned December 4, 2026
baseline in a disposable directory; no source checkout changes. The desktop
suites need Go, Python 3 with GI/GTK3, Xvfb/Openbox, xdotool, xclip, ImageMagick,
Sway, grim, wtype, and wmctrl (downloaded if absent on Debian/Ubuntu).
The optional privileged uinput suite uses a new exclusively grabbed ydotool
virtual device and does not send input into the live desktop.

historical/2026-12-04/ preserves original logs and original scripts, including
failed attempts, sample arrays and tool versions. Verify archived files:

    (cd benchmarks/competitive/historical/2026-12-04 && sha256sum -c SHA256SUMS)

Recalculate summaries:

    python3 benchmarks/competitive/summarize.py benchmarks/competitive/historical/2026-12-04/raw

The historical scripts report command completion time, then verify observable
state, NOT end-to-end time to acceptance. Failures are retained; successful
sample arrays exclude failed and warm-up trials, whereas errors can include
warm-ups. Kernel uinput observations cannot be directly compared with
application-verified desktop observations. Different window-search semantics,
PNG encoder settings, fixture failures and host load must be qualified.
The historical prototype changes only XTest's fixed delay in an extracted
source archive; it is not production code.

Local development plan: plans/2026-12-04-competitive-performance.md.

Current-worktree candidate using release linkage and stripping:

    CGO_ENABLED=0 go build -ldflags='-s -w' -o /tmp/pf-candidate ./cmd/pf
    benchmarks/competitive/run.sh --binary /tmp/pf-candidate
    benchmarks/competitive/run.sh --binary /tmp/pf-candidate --suite batch --batch-input-only

Record the same build configuration for the reference when evaluating code
changes. The historical replay retains its original build configuration.

Focused iterations:

    runlog --scratch -- benchmarks/competitive/run.sh --binary /tmp/pf-candidate --suite batch \
        --batch-input-only --case '100 moves single process' --reps 20 --compact \
        --batch-reference /path/to/previous/pf --out /path/to/new/results

Run short comparisons in the foreground. The command returns
one compact result and a Runlog receipt. Use a durable completion wait for
long dependencies only when no independent work remains.

Use iterate.sh to screen several workloads for one code change:

    runlog --scratch -- bash benchmarks/competitive/iterate.sh \
        --reference /path/to/previous/pf --out /path/to/new/results \
        --workload 'command:a11y apps' --workload 'command:a11y find' \
        --command-arg=--a11y-background=24 --command-arg=--exact-a11y-result

The runner builds the worktree candidate once with release linkage and
retains both executables and their hashes. With --candidate it uses an
existing executable. Command workloads share one isolated fixture per
stage, as do KWin desktop-inventory and desktop-switch when selected together.
KWin keeps separate attempts, logs and exit statuses for each workload.
Ordinary, primary and large Sway clipboard reads share one compositor when
selected together. The fixture installs and verifies the large selection
after the small reads and before timing large reads. Each workload retains
separate warmups, timing rows, exact-byte checks and seeded tool order.
The batch X11 clipboard reads share one Xvfb fixture and set the requested
selection before each attempt. Each workload retains its own warmups and
exact-byte verification.
Workflow status, pause, resume and stop use a uniquely named script on a
private Xvfb display. Each client acts on a fresh owner from the reference
build. Verification checks step progress, resumed output and persisted
cancellation. Pause verification includes the remaining time on a deliberately
paced key action. The fixture recovers its workflow reservation on exit.
Sway and batch workloads reuse the retained executable pair. Their screens
time only the candidate and reference, with the same fixture checks.
Confirmation times the peers alongside both builds. Cases execute serially
to avoid contesting CPU time during measurements.
In Sway keyboard candidate confirmations, a wtype arm ends after its first
failed attempt. A peer with any failure cannot rank. The fixture retains
that attempt and records the skipped repetitions in
skipped-peer-attempts.jsonl. Dedicated scorecard measurements run all trials.
Keyboard verification reads the GTK event log from the start of each
attempt. It retains the full log, checks the exact final text, and records
the application's event timestamp. The scorecard distinguishes these
attempts from historical runs that scanned the full log.

Use SUITE:CASE with command, batch, sway, or kwin. Select measured command
latency by default, or append @observed or @verified when the fixture records
that metric for both builds and its peers. Cases that record child CPU
time also accept @cpu, including the KWin suite. Selecting @cpu and @command
for the same case reports two measurements from one set of attempts.
KWin CPU rows also retain the measured command's peak resident memory
median and p95 in KiB, with the count of verified attempts that supplied it.
These fields appear in decision.json and the corresponding measurements in
the scorecard. Memory samples are diagnostic and do not affect promotion.
For example, use
'sway:window close-id@observed', 'kwin:desktop-switch@verified', or
'command:clipboard get#primary'. Use #VARIANT for command cases that emit
multiple scenarios. KWin accepts desktop-inventory, desktop-switch and the
window cases below. Set PF_KWIN_BENCH_BACKGROUND_WINDOWS and
PF_KWIN_BENCH_KDOTOOL when required by the selected KWin workload.

By default, the seven-trial screen sends a candidate to confirmation when
at least one targeted workload has a faster paired median. Any confirmed
improvement can qualify for promotion regardless of its size.
Confirmation uses 31 fresh trials per workload and a different recorded
tool-order seed. Use --gain-workload to declare which cases can trigger
promotion. Every selected case still guards against regression. Acceptance
requires a confirmed gain and evidence that each selected workload is
within the 5% regression margin. The verdict
uses exact paired sign probabilities and retains the thresholds and evidence
in decision.json. Candidate-only verification failures or demonstrated
regressions reject a change. Failed fixture preparation, missing measurements,
or unclear comparisons return inconclusive. The peer column reports the
fastest fully verified external peer on the selected metric. Acceptance
compares the edit against its reference revision. Incomplete peer attempts
cannot support a peer comparison. The candidate and reference must both
verify, and fixture runner failures still invalidate a candidate decision.
Use --screen, --confirm and --regression-percent to adjust the gate.
Use --gain-percent only to ask whether a specific improvement is supported.
Set --confirm 0 for screening only. Each invocation retains raw attempts
and runner logs.
Candidate iterations with byte-identical executables retain the matching
digests and return inconclusive before starting fixtures. Scorecard
measurements still run when the supplied executables are identical.

Repeat --gain-workload with selected workloads to declare where a gain
should appear. Every selected workload still checks correctness and
nonregression. A demonstrated regression ends screening before confirmation.

The compact line identifies the candidate and reference medians, paired
candidate time change, verified pair count, and fastest verified peer when
available. Negative time changes indicate a faster candidate.
The X11 command suite compares pointer moves with xdotool at the same final
coordinates and compares both X11 selections with xclip using exact UTF-8 bytes.
The authenticated X11 active-title comparison also supports a legacy title
fixture with `--command-arg=--legacy-x11-title` and
`--workload 'command:window active@command'`. It requires xprop, verifies
that the window has only a legacy STRING title, and records a separate
scorecard row.
The X11 command case 'window get-geometry#X11 verified frame' checks the
exact title and frame, using the client dimensions and root position from
xwininfo plus Openbox frame extents from xprop. It retains both observations.
Focused runs return a failure status if any selected tool has zero verified
attempts and still preserve the timing rows, errors and raw evidence.
For X11 and Sway move workloads it also compares application-observed completion,
excluding the log reading and final pointer check used to verify each trial.
Keep the output directory for the exact binaries, per-attempt results, and
fixture logs. The per-attempt log includes both command latency and elapsed
time through verification. Omit --case to run the full batch matrix.
The batch cases '1 window inventory single process', '100 window inventories
single process', and '1000 window inventories single process' check the
expected number of records and the focused X11 window's ID and title on
every record. They compare Perfuncted builds performing complete inventories.
The Sway case 'window geometry 25 clients' verifies the exact target caption
and compositor rectangle against swaymsg. It first checks that each Perfuncted
build rejects a missing window ID.
The same options work for the exact Sway cases 'single key',
'literal text 35 chars', 'move pointer', 'move + click', 'full PNG 1280x720',
and 'full PNG 3840x2160'. Use --reference to interleave a previous build in
either focused suite. The Sway key cases check the text seen by the
application. The PNG cases require a fresh output file for each attempt and
compare the SHA-256 of its decoded RGBA pixels against a grim reference.
The keyboard cases record default wtype and a separate run that gives the
application time to receive the virtual keyboard's map before key delivery.
The paced command's latency includes that delay. Failed attempts remain in
the evidence and an incomplete peer is excluded from verified rankings.
Select both keyboard cases to share one compositor and application.
The fixture clears the text entry and verifies the exact result for every
attempt, with an independent tool order for each workload.
The focused Sway cases 'clipboard read', 'clipboard read primary', and
'clipboard read large' compare exact UTF-8 bytes against wl-paste. The
fixture keeps different text in the clipboard and the primary selection.
The Sway 'clipboard set' case measures replacement of an existing selection
and verifies the exact new bytes and unchanged primary selection. It compares
wl-copy reading stdin with MIME inference, reading stdin with an explicit MIME
type, and taking a text argument with an explicit MIME type. Its verification
timing includes the independent reader used to observe the replacement. The
scorecard ranks peers on
@observed and @verified. @command still records raw timings and compares
Perfuncted revisions, since wl-copy can return before the selection is readable.
The 'clipboard set empty' case requires a successful read of zero bytes and
checks that the primary selection still holds its original text.
The Sway 'output list', 'output list 2 scaled displays', and 'output list 2
fractional displays' cases compare output names, active state, logical
coordinates, native mode, scale, and rotation against swaymsg. The fractional
case uses a rotated 1.25× display at negative coordinates and checks
Perfuncted's exact scale ratio. The X11 'output list' command case uses xrandr.
The focused Sway case 'output list 2 Xwayland displays' compares the X11
backend with xrandr on an authenticated, persistent Xwayland server inside
the isolated headless compositor. It verifies both output names, primary
flags and geometry against the configured positions, and checks the backend,
availability, resolution and scale in Perfuncted's output.
The 'screen resolution 2 Xwayland displays' case uses the same fixture to
verify the full 2560×720 root resolution against xwininfo when both displays
are active.
The Sway 'window list 25 clients' case checks the exact native ID, title,
application ID, PID, geometry, focus and fullscreen state against swaymsg.
The Sway 'active window title' cases check the exact focused title distilled
from the compositor's tree and the title printed by `pf window active`.
The 25-client variant also checks the full native inventory in each peer reply.
The Sway 'window activate-id' case starts with a different focused window
and verifies receipt of a compositor focus event for the target as well as
the active window ID in a fresh tree. Both Perfuncted builds must first
reject an unknown ID and leave the current focus unchanged.
The 'window activate-id 25 clients' variant also verifies that 23 background
windows remain present and unfocused.
The 'window activate-id already focused' variant verifies the same target
before and after the request. It measures verified completion without
requiring a new focus event. The two-window variants share a compositor
when selected together, with separate initial focus, preflights, and trials.
The Sway 'window close-id' case starts a fresh GTK client for each attempt.
It compares `pf` and `swaymsg` targeting the same native ID, timestamps GTK
receiving the graceful close, and confirms the window disappeared. A setup
check also verifies that both Perfuncted builds reject an unknown target ID.
Sway activation and close rank peers on @observed and @verified. Perfuncted
waits for verification before returning, so @command compares revisions and
retains raw timings for all tools.
The X11 'window close-id' command case compares verified `pf` close with
`wmctrl -ic`. Both must close the same fresh fixture gracefully. The raw
results include the timestamp at which GTK handles the close, command time,
child CPU time, and time through the shared disappearance check. It uses the
same peer ranking metrics as the Sway close case.
Use `--operation-only` with `commands.py --case` to skip repeated help timing
while retaining command discovery and live verification.
The focused X11 move and pointer-query cases accept counts of 1, 100, and
1000. They verify ordered motion events or each reported coordinate.
The motion verifier checks for late GTK events at 1 ms intervals. The
observed metric uses the event timestamp and the verified metric includes
the complete sequence and final pointer-position check.
The '100 moves and pointer queries single process' case verifies both the
motion observed by the fixture and the location reported after each move.
Focused PNG and raw RGBA cases at 1920x1080 and 3840x2160 record output
bytes and compare exact pixels against ImageMagick. Window geometry uses
an undecorated target so both tools report the same bounds. The plain
25-client listing case checks every native ID and title for both tools.
The current focused X11 batch and command fixtures use an ephemeral private
Xauthority file for the isolated server. Candidate, reference, and competitors
use the same authenticated connection setup.

KWin desktop inventory requires kwin_wayland, busctl, and dbus-run-session.
Build the runner from benchmarks/competitive/kwin_desktop.go. Pass an existing
private results directory to both the fixture and runner:

    runlog --scratch -- bash benchmarks/competitive/kwin-fixture.sh PATH_TO_RESULTS \
        PATH_TO_RUNNER PATH_TO_CANDIDATE PATH_TO_REFERENCE 32 PATH_TO_RESULTS

The runner rotates which of three desktops is active. Every attempt checks
stable IDs, exact names, order, and active status against the fixture.
Append switch to measure desktop switching. The runner checks the starting
desktop, the CLI receipt, and the resulting compositor state. Use - in place
of PATH_TO_REFERENCE for a baseline comparison against busctl alone.
The scorecard compares busctl on @verified, which times both tools through
the same final state check. @command compares Perfuncted revisions and keeps
the raw busctl timing, which ends when the property setter returns.

To compare active-window snapshots, use the same runner through the GTK
fixture. It verifies the expected window against KWin D-Bus, then compares
each complete CLI snapshot with that fixture state:

    runlog --scratch -- bash benchmarks/competitive/kwin-fixture.sh PATH_TO_RESULTS \
        bash "$PWD/benchmarks/competitive/kwin-window-fixture.sh" PATH_TO_RESULTS \
        PATH_TO_RUNNER PATH_TO_CANDIDATE PATH_TO_REFERENCE 36

Set PF_KWIN_BENCH_BACKGROUND_WINDOWS=24 on the Runlog command to measure
the same focused window with 24 verified background windows. To compare the
complete active snapshot with kdotool, set KDE_SESSION_VERSION=6,
PF_KWIN_BENCH_KDOTOOL to the pinned executable, and
PF_KWIN_BENCH_INVENTORY_SCRIPT to the absolute path of kwin-window-inventory.js.
Set PF_KWIN_BENCH_WINDOW_CASE=window-geometry to measure the geometry lookup by
native ID. Each trial verifies the full rectangle and title, and both
binaries must reject an unknown window ID before timing begins.
Use PF_KWIN_BENCH_WINDOW_CASE=window-bounds for the plain output that
contains only frame coordinates. Both cases include a busctl comparison.
Set PF_KWIN_BENCH_KDOTOOL and KDE_SESSION_VERSION=6 to also compare window
bounds with kdotool's geometry for the same native window ID.
Use PF_KWIN_BENCH_WINDOW_CASE=window-list for the full window inventory.
The fixture checks every GTK window's native ID, title, PID and geometry
against KWin D-Bus before timing. D-Bus decimal coordinates are truncated
to match the CLI's integer coordinates. Each trial verifies the full inventory.
For KWin queries, @command measures command completion and @verified includes
the fixture's output comparison. Failed attempts omit verified time.
When a run selects more than one KWin window query, each stage starts one
isolated compositor for the query group. Each case still creates and verifies
its own GTK windows and retains separate receipts, logs, and raw attempts.
Set PF_KWIN_BENCH_INVENTORY_SCRIPT to the absolute path of
kwin-window-inventory.js to compare all of those fields with kdotool.
Use PF_KWIN_BENCH_WINDOW_CASE=active-title with KDE_SESSION_VERSION=6 and
PF_KWIN_BENCH_KDOTOOL set to the absolute path of a pinned kdotool binary.
Each attempt checks the exact title and compares with one chained
kdotool getactivewindow getwindowname invocation.
Use PF_KWIN_BENCH_WINDOW_CASE=window-focus with the same kdotool settings
and at least one background window. Each attempt checks the starting focus,
records the fixture's GTK focus transition on the monotonic clock, and
confirms that the compositor still reports the exact requested native ID.
The report shows both time to GTK focus and time to verified completion.
Use kwin:window-close@verified with the same kdotool settings to compare
graceful close requests. Each tool gets a fresh GTK process. The fixture waits
for GTK to report focus, checks its PID and native window ID before timing,
then requires a successful GTK exit
and an independent KWin observation that the exact window disappeared. Both
Perfuncted builds must also reject a missing ID before timing. Select
@received for time to GTK's close-request event and @observed for time to
GTK process exit. Use kwin:window-close-dispatch@command
to compare request return times without Perfuncted's optional disappearance
wait. The dispatch fixture still requires the same independent checks after
the command exits. The window-close @command timing includes Perfuncted's
internal wait and is excluded from competitor rankings.
Raw KWin command attempts include child CPU time, peak RSS and major page faults.
Raw close attempts also count the active-window probes issued after GTK starts
recording events. Probes run before the command timer starts.

The Screenshot portal cancellation benchmark starts KWin, PipeWire and the
desktop portal on one private session bus. It interrupts the CLI when the
portal returns the pending request handle, checks that no PNG was written,
and records whether D-Bus observed Request.Close for that exact handle.
Use a fresh fixture for each trial because a pending permission dialog can
hold up subsequent requests. Build the runner from portal_cancel.go:

    runlog --scratch -- env PF_KWIN_BENCH_PIPEWIRE=1 \
        bash benchmarks/competitive/kwin-fixture.sh PATH_TO_RESULTS \
        bash "$PWD/benchmarks/competitive/kwin-portal-fixture.sh" PATH_TO_RESULTS \
        PATH_TO_RUNNER PATH_TO_CANDIDATE PATH_TO_RESULTS close

Use no-close for a reference revision that leaves clean-up to disconnect.
Dispatch is timed independently of the CLI exiting. The benchmark neither
grants capture permission nor measures the portal's dialog-dismissal time.

Every visible command path: startup/help inventory plus supported isolated
X11 operation scenarios. Use a new output directory; --reference interleaves
a second binary and --reps controls measured attempts:

    /usr/bin/python3 benchmarks/competitive/commands.py --binary /tmp/pf-candidate --out /tmp/pf-command-results --reps 30

Use --case 'a11y find' with --a11y-background 24 to measure selection by PID
among 25 providers. Each provider has an editor with the same accessible
name. The result must include exactly the editor from the selected provider's
bus name and its expected text. Use --a11y-controls 24 to enlarge the target
application's tree independently. With --reference, add --exact-a11y-result
to check every returned editor field, the ordered 'a11y apps' list, or the
complete 'a11y tree' snapshot. The tree comparison ignores its capture
timestamp. The runner saves the reference JSON alongside the trial log.

For startup measurements, add --case 'output list' --operation-only and
choose --executable-cache cold or --executable-cache warm. Both modes use
private copies of the same binaries. Cold mode evicts each copy's file pages
before a trial and warm mode reads those pages. The runner verifies residency
before starting the timer and records resident page counts and child major
faults. The display server and shared libraries stay warm in both modes.

The X11 'screen grab' and 'screen grab-region' pixel-parity variants
decode every PNG and verify color and opacity for every pixel. They compare
against ImageMagick when available. The full scene uses a stable GTK window
and a raw RGB calibration, and the region uses a known background color.
Select a pixel-parity variant with --command-arg=--x11-capture-size=1920x1080
or --command-arg=--x11-capture-size=3840x2160 for larger Xvfb displays.
The scorecard keeps each display size separate. Raw trials include PNG size
and SHA-256 as well as elapsed time and CPU time.

The X11 'screen wait-for-settle' and 'find wait-for-change' cases change the
root background while the command is running and check the returned hash
against the changed frame. The streaming case checks the original and
changed PNG pixels in the observed records.
When xmessage and xprop are available, the matrix also checks real window
resize, minimize, maximize, fullscreen, launch, and close operations. The
state cases compare against xdotool or available wmctrl, using the same
window-manager property to verify both tools. Add --lifecycle-background 24
to measure title resolution with 24 additional managed clients. The AT-SPI
rows use an isolated session bus, accessibility bus, and GTK app.
The X11 activation cases give a separate window focus before each attempt
and confirm the requested target became active for both pf and xdotool.
The OCR case verifies a rendered GTK label when Tesseract is available.
With ImageMagick installed it interleaves root-window capture and Tesseract
TSV recognition, and checks the exact recognized words and rectangle.
Pass --case 'find text' --ocr-layout dense to measure the same phrase among
several rows of surrounding text.
The native GTK file picker checks that the application accepted the exact
requested file, including its Unicode name, and that the original clipboard
text was restored.
The named headless session case captures both time to the start receipt and
total lifecycle time, checks the private Wayland output using Sway IPC, and
verifies that the matching stop receipt follows runtime cleanup.
The named session inspect and attach cases time client operations against one
ready owner. Every stop attempt starts a fresh owner. Both builds use the
same owner executable and verify the session identity, the exact attach
environment, or runtime removal as appropriate.
The recover workload publishes a uniquely named reservation from a short-lived
Go fixture, verifies recovery of that reservation, and checks its removal.

Read trials.jsonl, summary.json, coverage.tsv and inventory.json. A complete
help inventory is NOT complete live-operation coverage. Record unsupported
and unmeasured paths; do not count them as passing. Full handoff:
plans/2026-12-04-competitive-performance-handoff.md.

Pacing settings: PF_X11_INPUT_DELAY=0 (formerly 50ms) and
PF_WAYLAND_KEY_DELAY=0 (formerly 10ms). Accept Go durations from 0 to 1s.
To reproduce compatibility pacing, set 50ms or 10ms respectively before
opening the selected backend. The new defaults retain cleanup and the
Wayland compositor delivery barrier.

Checkpoint qualification
========================

Keep qualification reports and raw results in the ignored evidence/ directory.

List the maintained competitive acceptance inventory:

    bash benchmarks/competitive/qualification.sh list

Each row names an operation and a fixture. The 720p pixel-parity capture
checks the full PNG against ImageMagick, while large-display full PNG
workloads use the batch fixture and their region workloads use the command
fixture. The one-shot pointer lookup uses the X11 command fixture. Scripted
query counts and verified window inventories retain independent fixtures.
KWin desktop inventory and switching share one fixture. Window query
profiles vary background window count. The matched session-stop profile
starts the owner from the same build as its client. The session-control
profile uses one reference owner to isolate client overhead.

The old X11 and Sway recipes, XTEST delay prototype, and raw history stay
available for replay. The kernel uinput recipe measures ydotool alone on
an exclusively grabbed device. That recipe supplies no Perfuncted arm
or comparable application-observed result. The maintained desktop suite uses
application-observed input fixtures instead. The
Go package and desktop CI benchmarks provide additional regression checks
with their own pre-existing calibration.

Run on an isolated display fixture with the same released Go version,
architecture, linkage, and strip settings for both executables. Retain the
original baseline executable and its source revision. Build the candidate
once from the frozen production source:

    GOWORK=off CGO_ENABLED=0 go build -buildvcs=false -ldflags='-s -w' \
        -o /path/to/frozen-pf ./cmd/pf
    runlog --scratch -- bash benchmarks/competitive/qualification.sh \
        /path/to/new/results /path/to/frozen-pf /path/to/original-pf /path/to/kdotool

Keep build and raw evidence outside Git. If retaining Go source snapshots in
a repository-local evidence directory, put a separate go.mod at its root to
keep snapshots outside the product module. Keep the frozen build, retained
hashes, build information, validation receipts, and original trial files.

The runner uses 31 randomized pairs plus one warm-up by default. Set
PF_QUALIFICATION_TRIALS to request more pairs before a run. The command
records child CPU time, command latency, independently verified elapsed
time and available observed milestones for the same attempts. CPU excludes
the independently running compositor, persistent owners and verifier.
Every pair records CPU, memory and I/O PSI before and after each arm. The
shared-host gate checks the pretrial CPU pressure difference, with a
10 percentage point limit. Ineligible attempts remain in raw evidence.
Run the timing profiles separately from test and build traffic.

The portal runs a fresh KWin, PipeWire and portal for each arm. It verifies
the correct pending handle, cancellation and absence of the PNG for both
builds. The frozen build additionally verifies Request.Close for that
handle. The original baseline lacks explicit Request.Close, so its
dispatch timing is unsupported. The paired elapsed comparison covers
completion with the documented cleanup behavior for each build.

Pass profile names after kdotool to rerun only affected profiles in a new
evidence directory. Set PF_QUALIFICATION_WORKLOAD to one exact catalog
selector or several newline-separated selectors. Keep previous runs when retrying
or investigating a failed fixture. Generate a report with:

    bash benchmarks/competitive/iterate.sh qualification --check \
        --catalog <(bash benchmarks/competitive/qualification.sh list) \
        /path/to/initial/results /path/to/additional/results > /path/to/report.md

List newer targeted reruns after the original roots. The report requires
the same executable pair, counts each operation once, and shows the metrics
separately. It distinguishes unsupported original CLI features, fixture
failures, missing measurements and host pressure mismatches. It uses a
5% regression margin with Holm correction across verified paired metrics.
There is no minimum gain. Publish only after correctness, integration,
regression and benchmark qualification. After verifying the published tip:

    bash benchmarks/competitive/champion.sh adopt-qualified \
        /path/to/frozen-pf /path/to/initial/results /path/to/additional/results

Use --archive REF before the candidate when publishing a squash. The archive
must contain the recorded champion and its final tree must match the
published checkpoint exactly. Adoption rebuilds and compares the exact
binary, preserves the original baseline, and adds qualification results
to the champion scorecard. Add --portable to the report command for a
version suitable for the repository without local paths.

Managed champion
----------------

Use a clean checkout at the accepted revision and initialize once with the
original baseline executable and the exact accepted champion executable. An
optional history root imports prior decision.json reports from its immediate
subdirectories without copying logs or executables.

    bash benchmarks/competitive/champion.sh init /path/to/original/pf /path/to/champion/pf
    bash benchmarks/competitive/champion.sh scorecard
    bash benchmarks/competitive/champion.sh gaps 8

Use gaps to rank workloads where a verified peer is ahead by the matched
latency ratio. Each row identifies the comparison evidence and whether it
used the current champion or an earlier executable.
Gap listings reuse the current scorecard. Use scorecard to rebuild after
editing an existing imported report outside the managed benchmark.
Use coverage to count tracked fixture rows with original baseline evidence,
current champion evidence and matched peer timings by suite. The report
separates current wins, ties and losses from historical comparisons. It
summarizes recorded rows and does not infer coverage of unrecorded workloads.

The scorecard lives under the ignored evidence/competitive-champion directory.
It identifies workloads by selector and fixture settings, and retains sample
counts, p95, exact binary hashes when available, and paths to raw evidence.
Decisions and scorecards also retain an empirical p99 for each tool with
at least 100 verified measurements and no missing trials.
Blank columns identify measurements still needed. Past verified measurements
are retained separately when the current champion has not run that workload.
Rows with a contemporaneous peer are ordered by descending champion-to-peer
median ratio. A newer champion-only run cannot displace a matched result.
Use measure to fill missing baseline or champion rows when both
binaries support the fixture. Use measure --champion-only to time the current
champion once per trial alongside available peers, with the same executable
available for fixture setup. These scorecard runs produce no paired statistics.
Selecting several X11 pointer query workloads shares one Xvfb fixture per
stage. Each workload retains its own attempts and verifies its own output.
When one executable has operation failures, the scorecard can reuse other
executables' complete measurements from the same fixture. Incomplete
measurements stay blank. After a promotion, the scorecard retains the last
verified head-to-head result in separate columns with its Perfuncted binary
digest. Open gaps can be prioritized while the current champion is awaiting
measurement.
The gap report ranks each workload and fixture once by the ratio of Perfuncted
to peer time. It prefers current champion evidence and verified completion
when choosing among metrics with a measured peer lead. Historical gaps are
labeled and can appear at the top when the lead is large. Use
`champion.sh gaps --by-ms` to rank by the absolute time difference,
`--champion-only` to require current champion evidence, or `--all-metrics`
to show each metric. The full scorecard retains historical matched results.

    bash benchmarks/competitive/champion.sh measure --screen 7 \
        --workload 'sway:output list' --workload 'sway:output list 2 scaled displays'

For an experiment, declare every changed source file explicitly. The runner
compares the worktree against the current committed champion, and advances the
champion only after confirmation. An accepted change is committed locally
with the supplied message. Each run links to a deduplicated source patch in
the ignored evidence directory so its candidate can be revisited later.
A rejected or inconclusive change restores exactly
its declared files after verifying they did not change during the benchmark.
Interrupted commands leave the edits in place. Keep the index empty while the
runner owns the source files.

    bash benchmarks/competitive/champion.sh try --message "Improve output discovery" \
        output/wayland.go -- --workload 'sway:output list'

To evaluate an earlier candidate on additional workloads, reapply its retained
source patch and pass `try --reuse-run RUN_ID --message MESSAGE`. The harness
checks the patch, unchanged production source, champion digest and candidate
digest before timing the retained executable. The new run links to the original
binary evidence and records fresh attempts for the selected workloads.

To confirm a promising screen retained with --confirm 0, reapply its patch
and use try --reuse-screen RUN_ID. Repeat the screen's workload, screen
count, fixture, and decision flags, and set --confirm to a larger trial
count. The original receipt remains unchanged. The new decision references
that screen and collects fresh confirmation attempts without rebuilding
the candidate or repeating its screen.

Binaries are stored once per SHA-256 and retained run paths are linked to the
same immutable executable. Each run retains its own decision and raw attempts.
Warm and cold executable fixtures use private inodes during measurement.
Their raw attempts record device, inode, size, and page residency. After the
fixture exits, managed runs link the copies to the shared executable store.
Benchmark builds omit embedded Git checkout metadata. The decision still
records the checkout revision and the exact executable digests. Use
`champion.sh rebuild` once from a clean champion checkout when adopting the
build flags or changing toolchains. It keeps the champion commit and original
baseline and retains the old executable and measurements.
An interrupted promotion leaves promotion.pending with the previous commit,
accepted tree, winning binary digest and run ID. Reconcile those identities
before starting another run. The managed commands make no remote ref changes.

Existing archives can reclaim duplicate immutable executables and fixture
scripts. The default previews eligible paths. Add --apply to replace only
byte-identical files with matching permissions and ownership with hard links.
Run this when the selected archive is idle. Raw attempts and decision files
retain independent copies.

    bash benchmarks/competitive/iterate.sh dedup evidence/PREVIOUS_RUNS

Shared-host comparisons
-----------------------
Use --shared-host to measure each selected workload's command latency and
child CPU time in the same attempts. Either can establish a gain when no
specific gain workload is given. With --gain-workload, name @cpu explicitly
to let CPU improvements trigger promotion. An unsuffixed gain workload
targets command latency. Repeat the flag to target both metrics. Every
selected metric guards promotion, including any explicit @verified or
@observed metric. This mode
also records Linux CPU/memory/I/O PSI before and after each timed operation.
Shared-host scorecard measurements also report verified completion from
the same attempts, including when the selected latency metric is an earlier
milestone.
By default, a measured pair differing by more than 10 percentage points of
pre-operation CPU avg10 pressure, or missing that evidence, makes the
comparison inconclusive. A competitor must also clear the same gate
against each verified Perfuncted arm to enter the scorecard. Reports retain
per-peer mismatch and missing counts. Override with --max-cpu-pressure-delta-pct N
(-1 disables the pressure gate, not resource recording). All attempts and
correctness failures remain retained. PSI includes the benchmark itself;
child CPU excludes independently running desktop services and compositors.
Fixtures that measure both components retain user_cpu_ms and system_cpu_ms
on the same attempt as cpu_ms. Per-tool CPU rows in decision.json summarize
the two component medians and the number of verified measurements containing
both. The medians are computed independently. Promotion uses total CPU and
the selected latency metrics.
Use comparable new measurements for the shared-host mode, not historical
latency-only receipts. Neither CPU time nor PSI substitutes for verified
completion latency.
