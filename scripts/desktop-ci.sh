#!/usr/bin/env bash
# Measure a fixed source reference and current code on the same host.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"
out=${1:?usage: scripts/desktop-ci.sh OUTPUT_DIRECTORY}
mkdir -p -- "$out"
out=$(cd "$out" && pwd)
reference=b525396128d168db23956608bc3ab066ee8e5789
if ! git cat-file -e "$reference^{commit}" 2>/dev/null; then
    git fetch --no-tags --depth=1 origin "$reference"
fi
reference_dir=$(mktemp -d)
trap 'rm -rf -- "$reference_dir"' EXIT
git archive "$reference" | tar -x -C "$reference_dir"
export GOWORK=off CGO_ENABLED=0 PERFUNCTED_CAPTURE_BENCH_REAL=1
core=(go test -tags=desktopbench . -run '^$' -benchmem -benchtime=3x -count=3 -v)
# A few frames let process-wide setup and first-frame allocations dominate
# this warm-path measurement. Use the same longer interval on both versions.
region=(go test -tags=desktopbench . -run '^$' -bench '^BenchmarkDesktopRegionHash$' -benchmem -benchtime=300ms -count=3 -v)
window=(go test -tags=desktopbench . -run '^$' -bench '^BenchmarkDesktopWindowListActivate$' -benchmem -benchtime=500ms -count=3 -timeout=5m)
(cd "$reference_dir" && "${core[@]}" -bench '^BenchmarkDesktop(OpenClose|InputClickType)$') | tee "$out/desktop-reference.txt"
"${core[@]}" -bench '^BenchmarkDesktop(OpenClose|Capture|InputClickType|AccessibilitySnapshot|AccessibilityAction)$' | tee "$out/desktop-benchmarks.txt"
(cd "$reference_dir" && "${region[@]}") | tee -a "$out/desktop-reference.txt"
"${region[@]}" | tee -a "$out/desktop-benchmarks.txt"
(cd "$reference_dir" && "${window[@]}") | tee "$out/desktop-window-reference.txt"
"${window[@]}" | tee "$out/desktop-window-current.txt"
# Reject missing trials, even if a test command returned success after skipping.
for results in desktop-reference.txt desktop-benchmarks.txt; do
    for name in OpenClose RegionHash InputClickType; do
        test "$(grep -c "^BenchmarkDesktop${name}-" "$out/$results")" -eq 3
    done
done
for results in desktop-window-reference.txt desktop-window-current.txt; do
    test "$(grep -c '^BenchmarkDesktopWindowListActivate-' "$out/$results")" -eq 3
done
