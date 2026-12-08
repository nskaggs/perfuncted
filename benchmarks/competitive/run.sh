#!/usr/bin/env bash
# Run competitive suites in disposable, isolated sessions.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(git -C "$here" rev-parse --show-toplevel)
baseline=b647339c1027c94f3b9f6f1434bdbc8e3ce5fbd8
revision=HEAD
suite=all
out=
binary=
batch_input_only=0
batch_reference=
case_name=
case_names=()
reps=
compact=0
reuse_executables=0
declare -A focused_cases
register_cases() {
    local family=$1 rows=$2 name
    shift 2
    for name in "$@"; do focused_cases["$family:$name"]=$rows; done
}
register_cases batch 2 'pointer location' '1 pointer queries single process' '100 pointer queries single process' \
    '1000 pointer queries single process' '100 moves and pointer queries single process' '100 window lists single process' \
    'window geometry' 'window list 25 clients' 'window geometry 25 clients' 'clipboard read' 'clipboard read large' \
    'clipboard read primary' 'raw RGBA 1920x1080' 'raw RGBA 3840x2160' 'full PNG 1920x1080' 'full PNG 3840x2160'
register_cases batch 3 '1 moves single process' '100 moves single process' '1000 moves single process' 'window move'
register_cases batch 1 '1 window inventory single process' '100 window inventories single process' \
    '1000 window inventories single process'
register_cases sway 3 'single key' 'literal text 35 chars'
register_cases sway 4 'clipboard set' 'clipboard set empty' 'clipboard set large' 'clipboard set large and replace during paste'
register_cases sway 2 'full PNG 1280x720' 'full PNG 3840x2160' 'move pointer' 'move + click' \
    'clipboard read' 'clipboard read primary' 'clipboard read large' 'output list' 'output list 2 scaled displays' \
    'output list 2 fractional displays' 'output list 2 Xwayland displays' 'window list 25 clients' 'window geometry 25 clients' 'window activate --id' 'window activate --id 25 clients' \
    'window activate --id already focused' 'window close --id' 'active window title' 'active window title 25 clients' 'screen resolution 2 Xwayland displays'
if [[ $# == 1 && $1 == --list-cases ]]; then
    printf '%s\n' "${!focused_cases[@]}" | LC_ALL=C sort
    exit
fi
while (($#)); do
    case "$1" in
        --batch-input-only) batch_input_only=1; shift;;
        --reference|--batch-reference) batch_reference="${2:?missing reference binary}"; shift 2;;
        --case) case_names+=("${2:?missing case name}"); shift 2;;
        --reps) reps="${2:?missing repetition count}"; shift 2;;
        --compact) compact=1; shift;;
        --reuse-executables) reuse_executables=1; shift;;
        --binary) binary="${2:?missing binary}"; shift 2;;
        --revision) revision="${2:?missing revision}"; shift 2;;
        --suite) suite="${2:?missing suite}"; shift 2;;
        --out) out="${2:?missing output directory}"; shift 2;;
        --help|-h) cat <<'HELP'
Usage: benchmarks/competitive/run.sh [--revision REF] [--binary FILE] [--suite all|x11|batch|sway|sway-pointer|prototype|uinput] [--batch-input-only] [--batch-reference FILE] [--out NEW_DIRECTORY]
Default: HEAD and all applicable desktop suites.
Use --revision REF to select committed source. For a non-reference revision,
the prototype suite is skipped by 'all'; use --revision b647339c --suite prototype to reproduce the pinned reference.
Use --binary FILE for a prebuilt candidate (records SHA-256; skips prototype).
Use --batch-input-only with --suite batch and a binary supporting pf run --input-only.
Use --reference to compare with another pf binary.
Use --reuse-executables to link a retained --binary and optional --reference in each case.
Use --case NAME with --suite batch or sway to run one exact workload. Use --reps N to
override measured repetitions and --compact for one comparison line with full logs retained.
Repeat --case to share a fixture for batch pointer queries, batch or Sway
clipboard reads, Sway keyboard workloads, or Sway two-window activation.
Use --list-cases on its own to list the accepted focused batch and sway workloads.
uinput is opt-in: requires sudo -n and exclusively grabs the new virtual device.
Results go into a new private directory; no checkout changes or package installs.
HELP
        exit 0;;
        *) echo "Unknown argument: $1" >&2; exit 2;;
    esac
done
case_name=${case_names[0]:-}
if (( ${#case_names[@]} > 1 )) && [[ $suite == batch ]]; then
    declare -A seen_cases
    fixture_group=
    for selected_case in "${case_names[@]}"; do
        case "$selected_case" in
            'clipboard read'|'clipboard read primary'|'clipboard read large') group=clipboard;;
            'pointer location'|'1 pointer queries single process'|'100 pointer queries single process'|\
            '1000 pointer queries single process'|'100 moves and pointer queries single process') group=pointer;;
            *) echo "Case cannot share a focused batch run: $selected_case" >&2; exit 2;;
        esac
        if [[ -n $fixture_group && $group != "$fixture_group" ]]; then
            echo "Select X11 clipboard reads or X11 pointer query workloads" >&2; exit 2
        fi
        if [[ ${seen_cases[$selected_case]:-} ]]; then
            echo "Duplicate batch case: $selected_case" >&2
            exit 2
        fi
        seen_cases[$selected_case]=1
        fixture_group=$group
    done
elif (( ${#case_names[@]} > 1 )); then
    [[ $suite == sway ]] || { echo "Only batch or Sway cases can share a focused run" >&2; exit 2; }
    declare -A seen_cases
    fixture_group=
    for selected_case in "${case_names[@]}"; do
        case "$selected_case" in
            'clipboard read'|'clipboard read primary'|'clipboard read large') group=clipboard;;
            'single key'|'literal text 35 chars') group=keyboard;;
            'window activate --id'|'window activate --id already focused') group=focus;;
            *) echo "Case cannot share a focused Sway run: $selected_case" >&2; exit 2;;
        esac
        if [[ -n $fixture_group && $group != "$fixture_group" ]]; then
            echo "Select cases from a single Sway fixture group" >&2
            exit 2
        fi
        if [[ ${seen_cases[$selected_case]:-} ]]; then
            echo "Duplicate Sway case: $selected_case" >&2
            exit 2
        fi
        fixture_group=$group
        seen_cases[$selected_case]=1
    done
fi
case "$suite" in all|x11|batch|sway|sway-pointer|prototype|uinput) ;; *) echo "Unknown suite: $suite" >&2; exit 2;; esac
if [[ -n $case_name || -n $reps || $compact == 1 ]]; then
    [[ $suite == batch || ( $suite == sway && -n $case_name ) ]] || { echo "Use --suite batch or a focused --suite sway case" >&2; exit 2; }
    [[ $compact == 0 || -n $case_name ]] || { echo "--compact requires --case" >&2; exit 2; }
    [[ -z $reps || $reps =~ ^[1-9][0-9]*$ ]] || { echo "--reps requires a positive integer" >&2; exit 2; }
fi
if [[ -n $case_name ]]; then
    case_rows=${focused_cases["$suite:$case_name"]:-}
    [[ -n $case_rows ]] || { echo "Unknown $suite case: $case_name" >&2; exit 2; }
fi
if [[ $batch_input_only == 1 && $suite != batch ]]; then
    echo "--batch-input-only requires --suite batch" >&2; exit 2
fi
if [[ -n $batch_reference ]]; then
    [[ $suite == batch || ( $suite == sway && -n $case_name ) ]] || { echo "--reference requires a batch or focused sway run" >&2; exit 2; }
    batch_reference=$(realpath -- "$batch_reference")
    [[ -f $batch_reference && -x $batch_reference ]] || { echo "Not an executable: $batch_reference" >&2; exit 2; }
fi
revision=$(git -C "$repo" rev-parse --verify "$revision^{commit}")
if [[ -n $binary ]]; then
    binary=$(realpath -- "$binary")
    [[ -f $binary && -x $binary ]] || { echo "Not an executable: $binary" >&2; exit 2; }
    [[ $suite != prototype ]] || { echo "--binary cannot be used with prototype" >&2; exit 2; }
fi
if [[ $reuse_executables == 1 && -z $binary ]]; then
    echo '--reuse-executables requires a retained --binary file' >&2
    exit 2
fi
if [[ -n $out ]]; then
    mkdir -p -- "$(dirname "$out")"
    mkdir -m 700 -- "$out" || { echo "Output must be a new directory" >&2; exit 2; }
    out=$(cd "$out" && pwd)
else
    out=$(mktemp -d "${TMPDIR:-/tmp}/pf-competitive-XXXXXX")
fi
if [[ $compact == 0 ]]; then echo "Results: $out"; fi
src="$here/recipes"
export LC_ALL=C
# GTK fixtures must use the distro Python with GI bindings.
if [[ ${PF_BENCHCTL_PINNED_TOOLS:-} != 1 ]]; then
    export PATH="/usr/bin:/bin:$PATH"
fi
py=/usr/bin/python3
need() { for tool in "$@"; do command -v "$tool" >/dev/null || { echo "Missing dependency: $tool" >&2; exit 2; }; done; }
need "$py" git timeout
if [[ $suite != uinput ]]; then
    need go timeout
    "$py" -c 'import gi; gi.require_version("Gtk","3.0"); from gi.repository import Gtk'
fi
case "$suite" in all|x11|batch|prototype) need Xvfb openbox xdotool import xclip;; esac
case "$suite:$case_name" in all:|batch:|batch:'window move'|batch:'window list 25 clients'|batch:'window geometry 25 clients') need xprop;; esac
if [[ $case_name == 'full PNG '* ]]; then need convert; fi
if [[ $case_name == *'2 Xwayland displays' ]]; then need Xwayland xauth xrandr; fi
if [[ $case_name == 'screen resolution 2 Xwayland displays' ]]; then need xwininfo; fi
case "$suite" in all|sway|sway-pointer) need sway swaymsg wtype grim;; esac
{
    printf 'revision=%s\nsuite=%s\nstarted_utc=%s\n' "$revision" "$suite" "$(date -u +%FT%TZ)"
    if [[ -n $binary ]]; then printf "candidate_binary_sha256="; sha256sum "$binary" | cut -d " " -f1; printf "revision_field_is_reference_only=true\n"; fi
    printf "batch_input_only=%s\n" "$batch_input_only"
    if [[ -n $case_name ]]; then
        printf 'case=%s\n' "${case_names[@]}"
    else
        printf 'case=\n'
    fi
    printf 'reps_override=%s\n' "$reps"
    uname -srm
    lscpu | grep -E '^CPU\(s\):|^Model name:' || :
    go version 2>/dev/null || :
    dpkg-query -W xdotool ydotool wmctrl wtype sway openbox xvfb grim imagemagick xclip python3-gi gir1.2-gtk-3.0 2>/dev/null || :
} > "$out/environment.txt"
if [[ $suite != uinput ]]; then
    if [[ $reuse_executables == 1 ]]; then
        ln -s -- "$binary" "$out/pf"
    elif [[ -n $binary ]]; then
        cp -- "$binary" "$out/pf"
    else
        mkdir "$out/source"
        git -C "$repo" archive "$revision" | tar -x -C "$out/source"
        (cd "$out/source" && go build -o "$out/pf" ./cmd/pf)
    fi
fi
# Resolve missing optional packages without installing anything globally.
mkdir -p "$out/deps/usr/bin"
resolve() {
    local package=$1 tool=$2
    if command -v "$tool" >/dev/null; then
        ln -s "$(command -v "$tool")" "$out/deps/usr/bin/$tool"
    else
        if [[ ${PF_BENCHCTL_PINNED_TOOLS:-} == 1 ]]; then
            echo "Missing pinned dependency: $tool; initialize a new campaign after installing it" >&2
            exit 2
        fi
        need apt-get dpkg-deb
        (
            cd "$out/deps"
            apt-get download "$package"
            for deb in "${package}"_*.deb; do
                dpkg-deb -f "$deb" Package Version >> "$out/environment.txt"
                dpkg-deb -x "$deb" .
            done
        )
    fi
}
case "$suite:$case_name" in all:|batch:|batch:'window move'|batch:'window list 25 clients') resolve wmctrl wmctrl;; esac
if [[ -n $batch_reference ]]; then
    if [[ $reuse_executables == 1 ]]; then
        ln -s -- "$batch_reference" "$out/pf-reference"
    else
        cp -- "$batch_reference" "$out/pf-reference"
    fi
fi
if [[ $suite == batch || $suite == all ]]; then
    sha256sum "$out/pf" "$(command -v xdotool)" "$(command -v xclip)" >> "$out/environment.txt"
    if [[ -x $out/deps/usr/bin/wmctrl ]]; then sha256sum "$out/deps/usr/bin/wmctrl" >> "$out/environment.txt"; fi
fi
if [[ $suite == sway ]]; then
    sha256sum "$out/pf" "$(command -v swaymsg)" "$(command -v wtype)" "$(command -v grim)" >> "$out/environment.txt"
    if [[ $case_name == *'2 Xwayland displays' ]]; then
        sha256sum "$(command -v Xwayland)" "$(command -v xrandr)" >> "$out/environment.txt"
    fi
    if [[ $case_name == 'screen resolution 2 Xwayland displays' ]]; then
        sha256sum "$(command -v xwininfo)" >> "$out/environment.txt"
    fi
fi
if [[ -n $batch_reference ]]; then sha256sum "$out/pf-reference" >> "$out/environment.txt"; fi
if [[ $suite == uinput ]]; then
    resolve ydotool ydotool
    if [[ ! -e "$out/deps/usr/bin/ydotoold" ]]; then
        need ydotoold
        ln -s "$(command -v ydotoold)" "$out/deps/usr/bin/ydotoold"
    fi
    need sudo
    sudo -n true || { echo "uinput requires explicit noninteractive sudo authorization" >&2; exit 2; }
fi
# Exact archive scripts are retained; these derivatives split combined runs and
# avoid the known incomplete Sway keyboard fixture before the corrected retry.
prepare() {
    local name=$1
    mkdir "$out/$name"
    cp "$src/"*.py "$out/$name/"
    ln -s "$out/deps" "$out/$name/deps"
    if [[ -e "$out/pf" ]]; then ln -s "$out/pf" "$out/$name/pf"; fi
}
prepare_desktop() {
    prepare "$1"
    if [[ -n $batch_reference ]]; then
        ln -s "$out/pf-reference" "$out/$1/pf-reference"
    fi
    "$py" - "$out/$1" "$1" "$batch_input_only" <<'PY'
import pathlib,sys
d=pathlib.Path(sys.argv[1]); mode=sys.argv[2]; input_only=sys.argv[3]=="1"
if mode=='x11':
    p=d/'compare.py'; s=p.read_text()
    p.write_text(s.split('try:\n    env=clear_env(); runtime=',1)[0])
elif mode=='sway-pointer':
    p=d/'sway-compare.py'; s=p.read_text()
    p.write_text(s.replace('    for name,tools,prep,verify,reps in cases:\n',
        '    for name,tools,prep,verify,reps in cases:\n'
        "        if name not in ('window list','active window title','move pointer','move + click'): continue\n"))
if mode=='batch' and input_only:
    p=d/'batch-compare.py'; s=p.read_text()
    old="'pf run':p('run',str(f))"
    assert s.count(old)==3
    p.write_text(s.replace(old,"'pf run --input-only':p('run','--input-only',str(f))",2))
if mode in ('sway','sway-pointer'):
    p=d/('sway-final.py' if mode=='sway' else 'sway-compare.py')
    s=p.read_text()
    # Unix-domain socket paths have a small fixed length. Keep runtime paths
    # short even if the output directory is deeply nested.
    old='runtime=tempfile.mkdtemp(dir=d)'
    if s.count(old)!=1: raise SystemExit('unexpected Sway fixture runtime construction')
    s=s.replace(old, "runtime=tempfile.mkdtemp(prefix='pf-sway-',dir='/tmp')")
    s=s.replace('import os, subprocess', 'import shutil, os, subprocess',1)
    # Initialize before the try so an early failure is safe.
    s=s.replace('try:\n    env=clear_env(); runtime=', 'runtime=None\ntry:\n    env=clear_env(); runtime=',1)
    end='finally: cleanup()'
    assert s.rstrip().endswith(end)
    s=s.rstrip()[:-len(end)] + 'finally:\n    cleanup()\n    if runtime: shutil.rmtree(runtime,ignore_errors=True)\n'
    p.write_text(s)
PY
    if [[ $1 == batch ]]; then
        "$py" "$here/batch-fixture.py" "$out/$1" "$case_name" "$reps" "${case_names[@]:1}"
    fi
    if [[ $1 == sway && -n $case_name ]]; then
        "$py" "$here/sway-fixture.py" "$out/$1" "$reps" "${case_names[@]}"
    fi
}
failed=0
execute() {
    local name=$1 script=$2 limit=$3
    shift 3
    if [[ -n $case_name ]]; then
        local expected=$case_rows
        if [[ -n $batch_reference ]]; then expected=$((expected + 1)); fi
        if [[ -n $batch_reference ]] &&
            [[ ( $name == batch && ${PF_BATCH_BENCH_SCREEN:-} == true ) ||
               ( $name == sway && ${PF_SWAY_BENCH_SCREEN:-} == true ) ]]; then
            expected=2
        fi
        local selected_case
        local -a summary_args=(--expected-rows "$expected")
        for selected_case in "${case_names[@]}"; do summary_args+=(--check-case "$selected_case"); done
        if [[ $name == sway && ${PF_SWAY_BENCH_ALLOW_FAILED_KEYBOARD_PEERS:-} == true &&
              ( $case_name == 'single key' || $case_name == 'literal text 35 chars' ) ]]; then
            summary_args+=(--allow-failed-peers)
        fi
        if [[ $compact == 1 ]]; then summary_args+=(--compact); fi
        if (cd "$out/$name" && timeout --signal=TERM --kill-after=10 "$limit" "$@" "$py" -u "$script" > results.log 2>&1) &&
            "$py" "$here/summarize.py" "$out/$name" "${summary_args[@]}" > "$out/$name/summary.tsv"; then
            echo "$name measurement case complete (see error counts)" >> "$out/status.txt"
        else
            echo "$name incomplete measurement case ($out/$name/results.log)" | tee -a "$out/status.txt"
            failed=1
        fi
        return
    fi
    echo "Running $name"
    # timeout does not kill unrelated sessions; the script cleans up its children.
    if (cd "$out/$name" && timeout --signal=TERM --kill-after=10 "$limit" "$@" "$py" -u "$script" 2>&1 | tee results.log); then
        # Legacy scripts catch setup errors and may exit zero. A completed
        # measurement suite must have the entire expected tool/case matrix.
        local matrix=$name
        if [[ $name == batch && -n $batch_reference ]]; then matrix=batch-reference; fi
        if "$py" "$here/summarize.py" "$out/$name" --check-suite "$matrix" > "$out/$name/summary.tsv"; then
            echo "$name measurement matrix complete (see error counts)" >> "$out/status.txt"
        else
            echo "$name incomplete measurement matrix (see log)" | tee -a "$out/status.txt"
            failed=1
        fi
    else
        echo "$name incomplete (see log)" | tee -a "$out/status.txt"
        failed=1
    fi
}
run_desktop() {
    local name=$1 script=$2
    prepare_desktop "$name"
    execute "$name" "$script" 180
}
case "$suite" in all|x11) run_desktop x11 compare.py;; esac
case "$suite" in all|batch) run_desktop batch batch-compare.py;; esac
case "$suite" in all|sway-pointer) run_desktop sway-pointer sway-compare.py;; esac
case "$suite" in all|sway) run_desktop sway sway-final.py;; esac
if [[ $suite == prototype || ( $suite == all && $revision == "$baseline" && -z $binary ) ]]; then
    prepare prototype
    mkdir "$out/prototype-source"
    git -C "$repo" archive "$revision" | tar -x -C "$out/prototype-source"
    "$py" - "$out/prototype-source/input/xtest.go" <<'PY'
from pathlib import Path
import sys
p=Path(sys.argv[1]); s=p.read_text(); old='delay: 50 * time.Millisecond'
if s.count(old)!=1: sys.exit('Prototype requires exactly one baseline XTest delay; choose the pinned revision.')
p.write_text(s.replace(old,'delay: 0',1))
PY
    (cd "$out/prototype-source" && go build -o "$out/prototype/pf-fast" ./cmd/pf)
    execute prototype prototype-compare.py 180
elif [[ $suite == all ]]; then
    echo 'prototype skipped for supplied binary or non-baseline revision' >> "$out/status.txt"
fi
if [[ $suite == uinput ]]; then
    prepare uinput
    execute uinput ybench2.py 120 sudo -n --
fi
if [[ $compact == 1 ]]; then
    "$py" "$here/summarize.py" "$out" --output "$out/results.jsonl" > "$out/summary.tsv" || failed=1
else
    "$py" "$here/summarize.py" "$out" --output "$out/results.jsonl" | tee "$out/summary.tsv" || failed=1
    echo "Results: $out"
fi
exit "$failed"
