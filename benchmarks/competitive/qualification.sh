#!/usr/bin/env bash
set -euo pipefail
umask 077

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
cd -- "$here/../.."

# One selector per operation and fixture. Metrics are attached to the same
# attempts by the runner. Old fixtures remain available for historical replay.
catalog() {
    local workload
    while IFS= read -r workload; do
        [[ $workload != 'batch:pointer location' ]] || continue
        printf 'focused\t%s\n' "$workload"
    done < <(bash "$here/run.sh" --list-cases)
    cat <<'EOF'
commands	command:version
commands	command:docs#write complete Markdown tree
commands	command:info
commands	command:session type
session-control	command:session start#named headless readiness and verified stop
session-control	command:session inspect
session-control	command:session attach
session-control	command:session stop
session-control	command:session recover#published stale reservation
commands	command:output list
commands	command:window list
commands	command:window active
commands	command:window active-info
commands	command:window find
commands	command:window find-by-title
commands	command:window get-geometry#X11 verified frame
commands	command:window is-visible
commands	command:window wait-for
commands	command:window activate
commands	command:window activate-id
commands	command:window resize
commands	command:window minimize#X11 window state
commands	command:window maximize#X11 window state
commands	command:window fullscreen#X11 window state
commands	command:window unfullscreen#X11 window state
commands	command:window close
commands	command:window close-id#X11 verified graceful close
commands	command:window wait-close
commands	command:launch
commands	command:input move
commands	command:input move-relative
commands	command:input location
commands	command:input state#X11 released modifier
commands	command:input state#X11 held modifier
commands	command:input click
commands	command:input click-center
commands	command:input click-screen
commands	command:input click-window
commands	command:input double-click
commands	command:input drag-and-drop
commands	command:input sendkeys
commands	command:input type
commands	command:input scroll down
commands	command:input scroll left
commands	command:input scroll right
commands	command:input scroll up
commands	command:input hotkey listen#observed X11 shortcut
commands	command:input select-file#verified GTK file and restored clipboard
commands	command:input sync
commands	command:screen resolution
commands	command:screen pixel
commands	command:screen get-multiple-pixels
commands	command:screen get-all-pixels
commands	command:screen grab#X11 pixel parity
commands	command:screen grab-region#X11 pixel parity
commands	command:screen grab-full-hash
commands	command:screen hash
commands	command:screen wait-for-fn
commands	command:screen wait-for-no-change
commands	command:screen wait-for-no-change-from
commands	command:screen wait-for-settle
commands	command:screen watch#unchanged hash stream
commands	command:screen watch#pixel stream
commands	command:find color
commands	command:find image
ocr-sparse	command:find text#sparse OCR
ocr-dense	command:find text#dense OCR
commands	command:find scan-for
commands	command:find wait-for
commands	command:find wait-for-change
commands	command:find wait-for-no-change
commands	command:clipboard get#clipboard
commands	command:clipboard get#primary
commands	command:clipboard set
commands	command:run
workflow	command:workflow status
workflow	command:workflow pause
workflow	command:workflow resume
workflow	command:workflow stop
a11y	command:a11y apps
a11y	command:a11y tree
a11y	command:a11y find#editor plus 0 extra controls in one of 1 AT-SPI providers
a11y	command:a11y wait
a11y	command:a11y text
a11y	command:a11y action
session-owner	command:session stop
legacy-title	command:window active
startup-cold	command:output list
startup-warm	command:output list
lifecycle-24	command:window resize
lifecycle-24	command:window minimize#X11 window state
lifecycle-24	command:window maximize#X11 window state
lifecycle-24	command:window fullscreen#X11 window state
lifecycle-24	command:window unfullscreen#X11 window state
lifecycle-24	command:window close
lifecycle-24	command:window close-id#X11 verified graceful close
lifecycle-24	command:window wait-close
lifecycle-24	command:launch
a11y-background	command:a11y apps
a11y-background	command:a11y tree
a11y-background	command:a11y find#editor plus 0 extra controls in one of 25 AT-SPI providers
a11y-background-controls	command:a11y tree
a11y-background-controls	command:a11y find#editor plus 24 extra controls in one of 25 AT-SPI providers
capture-1080	command:screen grab-region#X11 pixel parity
capture-2160	command:screen grab-region#X11 pixel parity
input-only	batch:1 moves single process
input-only	batch:100 moves single process
input-only	batch:1000 moves single process
input-only	batch:1 pointer queries single process
input-only	batch:100 pointer queries single process
input-only	batch:1000 pointer queries single process
input-only	batch:100 moves and pointer queries single process
kwin-desktops	kwin:desktop-inventory
kwin-desktops	kwin:desktop-switch
kwin-portal	kwin:portal-cancel
EOF
    for profile in kwin-0 kwin-2 kwin-24; do
        for workload in active-title active-window window-bounds window-geometry window-list; do
            printf '%s\tkwin:%s\n' "$profile" "$workload"
        done
    done
    printf 'kwin-2\tkwin:window-focus\n'
    printf 'kwin-24\tkwin:window-focus\n'
    for profile in kwin-0 kwin-24; do
        for workload in window-close window-close-dispatch; do
            printf '%s\tkwin:%s\n' "$profile" "$workload"
        done
    done
}

if [[ $# == 1 && $1 == list ]]; then
    catalog
    exit
fi
if [[ $# -lt 4 ]]; then
    echo 'Usage: qualification.sh OUT CANDIDATE ORIGINAL_BASELINE KDOTOOL [PROFILE ...]' >&2
    exit 2
fi
out=$(realpath -m -- "$1")
candidate=$(realpath -- "$2")
baseline=$(realpath -- "$3")
kdotool=$(realpath -- "$4")
shift 4
profiles=("$@")
reps=${PF_QUALIFICATION_TRIALS:-31}
[[ $reps =~ ^[0-9]+$ && $reps -ge 31 && $reps -le 200 ]] || exit 2
[[ -x $candidate && -x $baseline && -x $kdotool && $candidate != "$baseline" ]] || exit 2
mkdir -- "$out"
catalog > "$out/catalog.tsv"
mapfile -t available < <(cut -f1 "$out/catalog.tsv" | LC_ALL=C sort -u)
for profile in "${profiles[@]}"; do
    if ! grep -qxF -- "$profile" < <(printf '%s\n' "${available[@]}"); then
        echo "Unknown qualification profile $profile" >&2
        exit 2
    fi
done
if ((${#profiles[@]} == 0)); then
    profiles=("${available[@]}")
fi
mkdir -p -- evidence/competitive-champion
exec 9>"$PWD/evidence/competitive-champion/lock"
flock -n 9 || { echo 'Another managed benchmark owns the checkout.' >&2; exit 2; }
if [[ ! -e evidence/go.mod ]]; then
    (set -o noclobber; printf '%s\n' 'module perfuncted.local/benchmark-evidence' > evidence/go.mod)
fi
git rev-parse HEAD > "$out/revision"
sha256sum -- "$candidate" "$baseline" "$kdotool" > "$out/binaries.sha256"
go version -m "$candidate" "$baseline" > "$out/builds.txt"
printf '%s\n' "$reps" > "$out/trials"
export GOWORK=off
unset PF_KWIN_BENCH_BACKGROUND_WINDOWS PF_KWIN_BENCH_INVENTORY_SCRIPT
export PF_KWIN_BENCH_KDOTOOL=$kdotool
runner=$(mktemp "${TMPDIR:-/tmp}/pf-qualify-iterate.XXXXXXXX")
trap 'rm -f -- "$runner"' EXIT
go build -o "$runner" ./benchmarks/competitive/iterate
failed=0
mapfile -t selectors <<< "${PF_QUALIFICATION_WORKLOAD:-}"
for profile in "${profiles[@]}"; do
    options=()
    background=0
    case $profile in
        session-owner) options+=(--command-arg=--matched-session-owner) ;;
        legacy-title) options+=(--command-arg=--legacy-x11-title) ;;
        a11y-background*) options+=(--command-arg=--a11y-background=24 --command-arg=--exact-a11y-result)
            [[ $profile != a11y-background-controls ]] || options+=(--command-arg=--a11y-controls=24) ;;
        capture-1080) options+=(--command-arg=--x11-capture-size=1920x1080) ;;
        capture-2160) options+=(--command-arg=--x11-capture-size=3840x2160) ;;
        startup-*) options+=(--command-arg="--executable-cache=${profile#startup-}") ;;
        lifecycle-24) options+=(--command-arg=--lifecycle-background=24) ;;
        ocr-*) options+=(--command-arg="--ocr-layout=${profile#ocr-}") ;;
        input-only) options+=(--batch-input-only) ;;
        kwin-0|kwin-2|kwin-24) background=${profile#kwin-} ;;
    esac
    selected_workload=false
    while IFS=$'\t' read -r fixture workload; do
        [[ $fixture == "$profile" ]] || continue
        [[ -z ${PF_QUALIFICATION_WORKLOAD:-} ]] ||
            grep -qxF -- "$workload" < <(printf '%s\n' "${selectors[@]}") || continue
        selected_workload=true
        options+=(--workload "$workload@verified")
        case $workload in
            'kwin:window-close'|'kwin:window-close-dispatch'|'kwin:portal-cancel') options+=(--workload "$workload@received") ;;
            'sway:single key'|'sway:literal text 35 chars'|'sway:window close-id'|'sway:window activate-id'*|'command:find wait-for-change'|'command:screen watch#pixel stream'|'command:session start#named headless readiness and verified stop')
                options+=(--workload "$workload@observed") ;;
        esac
    done < "$out/catalog.tsv"
    if [[ $selected_workload == false ]]; then
        printf '%s\tno selected workloads\n' "$profile" | tee -a "$out/status.tsv"
        failed=1
        continue
    fi
    if PF_KWIN_BENCH_BACKGROUND_WINDOWS=$background "$runner" \
        --out "$out/$profile" --candidate "$candidate" --reference "$baseline" \
        --artifacts "$PWD/evidence/competitive-champion/artifacts" --measure --shared-host \
        --screen "$reps" "${options[@]}" > "$out/$profile.log" 2>&1; then
        printf '%s\t%s\n' "$profile" "$(tail -n 1 "$out/$profile.log")" | tee -a "$out/status.tsv"
    else
        printf '%s\trunner failed; see %s\n' "$profile" "$out/$profile.log" | tee -a "$out/status.tsv"
        failed=1
    fi
done
sha256sum --quiet -c "$out/binaries.sha256"
[[ $(git rev-parse HEAD) == "$(<"$out/revision")" ]] || exit 1
exit "$failed"
