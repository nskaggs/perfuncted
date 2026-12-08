Competitive benchmarks
======================

Compare Perfuncted with other Linux desktop automation tools and measure
changes to Perfuncted itself. Workloads cover input, window management,
clipboard, screenshots, accessibility, and CLI/session overhead in isolated
desktop fixtures. Timings are command completion latency; observable effects
are verified separately. Only verified comparable trials support conclusions.

For focused internal optimization, use benchmarks/benchctl/init.sh and Benchctl.
See benchmarks/benchctl/README.md. The existing suites below retain their
public competitive and extended qualification coverage.

Requirements: Linux, Git, the Go version in go.mod, Bash, Python 3 with
GI/GTK3, and the desktop tools for the selected suite (Xvfb, Openbox, xdotool,
xclip, wmctrl, ImageMagick, Sway, grim, wtype). KDE qualification also needs
KWin 6 and kdotool. See each runner's help for available options.

From the repository root:

    benchmarks/competitive/run.sh --revision HEAD --suite x11
    benchmarks/competitive/run.sh --revision HEAD --suite sway
    benchmarks/competitive/run.sh --list-cases

Compare a candidate with another Perfuncted binary built using identical flags:

    CGO_ENABLED=0 go build -ldflags='-s -w' -o /tmp/pf-candidate ./cmd/pf
    benchmarks/competitive/run.sh --binary /tmp/pf-candidate --reference /path/to/reference/pf --suite batch --case '100 moves single process'

Screen and confirm focused changes (the reference is an existing binary):

    benchmarks/competitive/iterate.sh --reference /path/to/reference/pf --out /tmp/pf-comparison --workload 'command:a11y apps'

For the complete qualification catalog and full checkpoint comparison:

    benchmarks/competitive/qualification.sh list
    benchmarks/competitive/qualification.sh /tmp/pf-qualification /tmp/pf-candidate /path/to/reference/pf /path/to/kdotool

Use new output directories. Keep results, binaries, logs, and host metadata
local; do not commit or publish raw evidence. Run on an otherwise quiet host.
Compare only equivalent workloads and verify correctness before interpreting
timings. The optional uinput suite requires passwordless sudo and uses an
exclusively grabbed virtual device. It is not equivalent to application-level
verification. The prototype suite is for the pinned reference only.
CLI comparisons require both binaries to expose the tested command and flags.
For a binary built before the CLI simplification, use the harness from that
revision for changed commands and retain those results with their revision.
The X11 fixture uses XTEST, which does not attest the input coordinate
space required by relative moves and physical or window-relative clicks.
These modes are outside the X11 timing inventory. The KDE verification
script and CLI contract tests cover compositor coordinates separately.

For Go microbenchmarks and CI desktop regression checks:

    just benchmark
    just performance-benchmark
    just desktop-benchmark

The desktop regression check builds a fixed source reference on the same
runner and retains no historical result files in the repository.
