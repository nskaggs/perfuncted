#!/usr/bin/env bash
# Prepare a GTK window inside kwin-fixture.sh and verify its expected state.
set -euo pipefail
[[ $# == 5 ]] || { echo 'usage: kwin-window-fixture.sh OUT RUNNER CANDIDATE REFERENCE REPS' >&2; exit 2; }
out=$1 runner=$2 candidate=$3 reference=$4 reps=$5
background_count=${PF_KWIN_BENCH_BACKGROUND_WINDOWS:-0}
background=
app=
cleanup() {
    if [[ -n "$app" ]]; then kill "$app" 2>/dev/null || :; wait "$app" 2>/dev/null || :; fi
    if [[ -n "$background" ]]; then kill "$background" 2>/dev/null || :; wait "$background" 2>/dev/null || :; fi
}
trap cleanup EXIT
if (( background_count > 0 )); then
    GDK_BACKEND=wayland NO_AT_BRIDGE=1 /usr/bin/python3 - "$background_count" >"$out/background.log" 2>&1 <<'PY' &
import gi
import sys

gi.require_version('Gtk', '3.0')
from gi.repository import Gtk

windows = []
for index in range(int(sys.argv[1])):
    window = Gtk.Window(title=f'PF Background Window {index + 1}')
    window.set_default_size(160, 100)
    window.show_all()
    windows.append(window)
Gtk.main()
PY
    background=$!
    for i in {1..25}; do
        if "$reference" window list --output json >"$out/background-windows.json" 2>"$out/perfuncted.err" &&
           jq -e --argjson count "$background_count" 'length == $count' "$out/background-windows.json" >/dev/null; then
            break
        fi
        [[ -e /proc/$background ]] || { tail -15 "$out/background.log"; exit 1; }
        sleep .08
    done
    jq -e --argjson count "$background_count" 'length == $count' "$out/background-windows.json" >/dev/null
fi
fixture="$(dirname "$0")/recipes/fixture-reset.py"
workload=${PF_KWIN_BENCH_WINDOW_CASE:-active-window}
if [[ $workload == window-close || $workload == window-close-dispatch ]]; then
    missing='{00000000-0000-4000-8000-000000000001}'
    args=(window close-id "$missing")
    if [[ $workload == window-close ]]; then args+=(--verify); fi
    for build in candidate reference; do
        if ! "${!build}" "${args[@]}" >"$out/close-missing-$build.out" 2>"$out/close-missing-$build.err" &&
            [[ ! -s "$out/close-missing-$build.out" ]] && grep -Fq 'not found' "$out/close-missing-$build.err"; then
            printf '%s\n' verified >"$out/close-missing-$build.status"
        else
            printf '%s\n' failed >"$out/close-missing-$build.status"
        fi
    done
    if [[ $(<"$out/close-missing-candidate.status") != verified || $(<"$out/close-missing-reference.status") != verified ]]; then
        echo 'missing-ID close preflight failed' >&2; exit 1
    fi
    PF_KWIN_BENCH_CLOSE_FIXTURE="$fixture" "$runner" "$candidate" "$reference" "$reps" "$out" "$workload"
    "$reference" window list --output json >"$out/final-windows.json"
    jq -e --argjson count "$background_count" 'length == $count' "$out/final-windows.json" >/dev/null
    exit
fi
if [[ $workload == window-focus ]]; then
    (( background_count > 0 )) || { echo 'window-focus requires a background window' >&2; exit 2; }
    GDK_BACKEND=wayland NO_AT_BRIDGE=1 /usr/bin/python3 - "$out/gtk-focus.jsonl" >"$out/gtk.log" 2>&1 <<'PY' &
import gi
import json
import sys
import time

gi.require_version('Gtk', '3.0')
from gi.repository import Gtk

events = open(sys.argv[1], 'w', buffering=1)
window = Gtk.Window(title='PF Benchmark Fixture')
window.set_default_size(550, 350)
window.connect('notify::is-active', lambda w, _: events.write(
    json.dumps({'active': w.is_active(), 'ns': time.monotonic_ns()}) + '\n'))
window.show_all()
Gtk.main()
PY
else
    GDK_BACKEND=wayland NO_AT_BRIDGE=1 BENCH_LOG="$out/gtk-events.jsonl" /usr/bin/python3 "$fixture" >"$out/gtk.log" 2>&1 &
fi
app=$!
for i in {1..25}; do
    if "$reference" window active-info >"$out/expected-window.json" 2>"$out/perfuncted.err" &&
       jq -e '.Title == "PF Benchmark Fixture"' "$out/expected-window.json" >/dev/null; then break; fi
    [[ -e /proc/$app ]] || { tail -15 "$out/gtk.log"; exit 1; }
    sleep .08
done
id=$(jq -er '.NativeID' "$out/expected-window.json")
busctl --user --json=short call org.kde.KWin /KWin org.kde.KWin getWindowInfo s "$id" >"$out/kwin-window.json"
jq -en --argjson pid "$app" --slurpfile pf "$out/expected-window.json" --slurpfile kwin "$out/kwin-window.json" '
  $pf[0] as $p | $kwin[0].data[0] as $k |
  $p.Title == "PF Benchmark Fixture" and $p.PID == $pid and $p.Active and
  [$p.NativeID, $p.Title, $p.PID, $p.X, $p.Y, $p.W, $p.H] ==
  ([$k.uuid.data, $k.caption.data, $k.pid.data] +
   ([$k.x.data, $k.y.data, $k.width.data, $k.height.data] | map(trunc)))
' >/dev/null || { echo "KWin active window metadata differs ($out/kwin-window.json)" >&2; exit 1; }
if [[ $workload == window-list ]]; then
    "$reference" window list --output json >"$out/expected-windows.json"
    jq -e --argjson count "$background_count" --argjson foreground "$app" --arg background "${background:-0}" '
        length == $count + 1 and ([.[].NativeID] | unique | length) == $count + 1 and
        ([.[] | select(.Active) | [.Title, .PID]] == [["PF Benchmark Fixture", $foreground]]) and
        ([.[] | select(.PID == ($background | tonumber)) | .Title] | sort) ==
        ([range(1; $count + 1) | "PF Background Window \(.)"] | sort)
    ' "$out/expected-windows.json" >/dev/null || { echo 'GTK window inventory differs' >&2; exit 1; }
    mkdir "$out/kwin-window-inventory"
    index=0
    while IFS= read -r row; do
        window_id=$(jq -er '.NativeID' <<<"$row")
        evidence="$out/kwin-window-inventory/$((++index)).json"
        busctl --user --json=short call org.kde.KWin /KWin org.kde.KWin getWindowInfo s "$window_id" >"$evidence"
        jq -e --argjson pf "$row" '
            .data[0] as $k |
            [$pf.NativeID, $pf.Title, $pf.PID, $pf.X, $pf.Y, $pf.W, $pf.H] ==
            ([$k.uuid.data, $k.caption.data, $k.pid.data] +
             ([$k.x.data, $k.y.data, $k.width.data, $k.height.data] | map(trunc)))
        ' "$evidence" >/dev/null || { echo "KWin metadata differs for $window_id ($evidence)" >&2; exit 1; }
    done < <(jq -c '.[]' "$out/expected-windows.json")
fi
"$runner" "$candidate" "$reference" "$reps" "$out" "$workload"
if (( background_count > 0 )); then
    "$reference" window list --output json >"$out/final-windows.json"
    jq -e --argjson count "$((background_count + 1))" 'length == $count' "$out/final-windows.json" >/dev/null
fi
