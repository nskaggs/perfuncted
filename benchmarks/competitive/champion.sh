#!/usr/bin/env bash
set -euo pipefail
umask 077

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
cd -- "$here/../.."
root=$PWD
state=$root/evidence/competitive-champion
iterate=$here/iterate.sh
mkdir -p -- "$state/"{artifacts,runs,sources}
exec 9>"$state/lock"
flock -n 9 || { printf '%s\n' 'Another managed benchmark owns the checkout.' >&2; exit 2; }

fail() { printf '%s\n' "$*" >&2; exit 2; }
digest() { sha256sum < "$1" | cut -d ' ' -f 1; }

install_binary() {
    local src=$1 sha=$2 target=$state/artifacts/$2 pending
    [[ -f $src && -x $src ]] || fail "Expected an executable at $src"
    if [[ ! -f $target ]]; then
        pending=$(mktemp -- "$state/artifacts/.binary.XXXXXXXX")
        install -m 500 -- "$src" "$pending"
        [[ $(digest "$pending") == "$sha" ]] || fail "Source executable changed during retention."
        mv -T -- "$pending" "$target"
    fi
    [[ $(digest "$target") == "$sha" ]] || fail "Stored executable changed at $target"
}

refresh_scorecard() {
    local extra=()
    if [[ -s $state/history ]]; then
        extra=(--history "$(<"$state/history")")
    fi
    if [[ -s $state/qualification-history ]]; then
        local history
        while IFS= read -r history; do
            extra+=(--history "$history")
        done < "$state/qualification-history"
    fi
    "$iterate" scorecard --baseline-sha "$baseline" --champion-sha "$champion" \
        --history "$state/runs" "${extra[@]}" --out "$state/scorecard.json"
}

scorecard_is_current() {
    local scorecard=$state/scorecard.json
    [[ -s $scorecard && ! $state/runs -nt $scorecard &&
       ! $state/champion -nt $scorecard && ! $state/baseline -nt $scorecard &&
       ! $here/iterate/scorecard.go -nt $scorecard &&
       ! $state/history -nt $scorecard && ! $state/qualification-history -nt $scorecard ]] || return 1
    if [[ -s $state/history ]]; then
        local history
        history=$(<"$state/history")
        [[ -d $history && ! $history -nt $scorecard ]] || return 1
    fi
    jq -e --arg baseline "$baseline" --arg champion "$champion" '
        .BaselineSHA == $baseline and .ChampionSHA == $champion and (.Workloads | type == "array")
    ' "$scorecard" >/dev/null
}

mode=${1:-}
[[ -n $mode ]] || fail 'Use init, rebuild, adopt-qualified, scorecard, coverage, gaps, measure, or try. See benchmarks/competitive/README.txt.'
shift
if [[ $mode == init ]]; then
    [[ $# == 2 || $# == 3 ]] || fail 'Use init BASELINE_EXECUTABLE CHAMPION_EXECUTABLE [HISTORICAL_RUN_ROOT].'
    [[ ! -e $state/champion ]] || fail 'Champion state already exists.'
    [[ $# != 3 || -d $3 ]] || fail "Missing history directory at $3"
    [[ -z $(git status --porcelain) ]] || fail 'Initialize from the clean champion checkout.'
    baseline=$(digest "$1")
    champion=$(digest "$2")
    revision=$(git rev-parse HEAD)
    install_binary "$1" "$baseline"
    install_binary "$2" "$champion"
    printf '%s\n' "$baseline" > "$state/baseline"
    if [[ $# == 3 ]]; then
        realpath -- "$3" > "$state/history"
    fi
    printf '%s %s\n' "$revision" "$champion" > "$state/champion.pending"
    mv -T -- "$state/champion.pending" "$state/champion"
    refresh_scorecard
    printf 'Champion %s | scorecard %s\n' "$revision" "$state/scorecard.json"
    exit
fi

[[ -s $state/baseline && -s $state/champion ]] || fail 'Initialize the local champion first.'
baseline=$(<"$state/baseline")
read -r revision champion < "$state/champion"
head=$(git rev-parse HEAD)
if [[ $mode == adopt-qualified ]]; then
    archive=
    if [[ ${1:-} == --archive ]]; then
        [[ $# -ge 4 ]] || fail 'Use adopt-qualified [--archive REF] CANDIDATE QUALIFICATION_ROOT [PROFILE_RUN_ROOT ...].'
        archive=$(git rev-parse --verify --end-of-options "$2^{commit}")
        shift 2
    fi
    [[ $# -ge 2 ]] || fail 'Use adopt-qualified [--archive REF] CANDIDATE QUALIFICATION_ROOT [PROFILE_RUN_ROOT ...].'
    [[ -z $(git status --porcelain) ]] || fail 'Adopt from the clean qualified checkout.'
    [[ ! -e $state/promotion.pending ]] || fail "Reconcile $state/promotion.pending first."
    if [[ -n $archive ]]; then
        git merge-base --is-ancestor "$revision" "$archive" ||
            fail 'The archive must preserve the recorded champion.'
        [[ $(git rev-parse "$head^{tree}") == "$(git rev-parse "$archive^{tree}")" ]] ||
            fail 'The published tree differs from the qualified archive.'
    else
        git merge-base --is-ancestor "$revision" "$head" || fail 'The recorded champion must be an ancestor.'
    fi
    export GOWORK=off
    git merge-base --is-ancestor "$head" origin/main || fail 'Fetch the published checkpoint before adoption.'
    candidate=$(realpath -- "$1")
    shift
    candidate_sha=$(digest "$candidate")
    [[ $(digest "$state/artifacts/$baseline") == "$baseline" ]] || fail 'Original baseline is missing or changed.'
    pending=$(mktemp -- "$state/artifacts/.qualified-build.XXXXXXXX")
    trap 'rm -f -- "$pending" "$state/qualification-history.pending" "$state/champion.pending" "$state/report.pending"' EXIT
    "$iterate" qualification --check --candidate-sha "$candidate_sha" --reference-sha "$baseline" \
        --catalog <(bash "$here/qualification.sh" list) "$@" \
        >"$state/report.pending"
    "$iterate" build "$pending"
    [[ $(digest "$pending") == "$candidate_sha" && $(git rev-parse HEAD) == "$head" && -z $(git status --porcelain) ]] ||
        fail 'Rebuilt published source differs from the frozen qualified executable.'
    install_binary "$candidate" "$candidate_sha"
    {
        if [[ -s $state/qualification-history ]]; then
            cat -- "$state/qualification-history"
        fi
        for path; do realpath -- "$path"; done
    } | LC_ALL=C sort -u >"$state/qualification-history.pending"
    mv -T -- "$state/qualification-history.pending" "$state/qualification-history"
    mv -T -- "$state/report.pending" "$state/qualification-report.md"
    printf '%s %s\n' "$head" "$candidate_sha" >"$state/champion.pending"
    mv -T -- "$state/champion.pending" "$state/champion"
    champion=$candidate_sha
    refresh_scorecard
    printf 'Qualified champion %s | SHA-256 %s\n' "$head" "$champion"
    exit
fi
if [[ $mode == scorecard ]]; then
    [[ $# == 0 ]] || fail 'Use scorecard without arguments.'
    refresh_scorecard
    jq -r '
        (["workload", "fixture", "baseline ms", "champion ms", "peer", "peer ms", "champion/peer",
          "last matched pf SHA", "last matched peer", "last matched pf/peer"] | @tsv),
        (.Workloads[] | [.Workload, .Fixture, (.Baseline.Median // ""),
            (.Champion.Median // ""), (.FastestPeer.Tool // ""), (.FastestPeer.Median // ""), (.Gap // ""),
            ((.LastMatch.Perfuncted.Digest // "")[0:12]), (.LastMatch.Peer.Tool // ""), (.LastMatch.Gap // "")] | @tsv)
    ' "$state/scorecard.json"
    exit
fi
if [[ $mode == gaps ]]; then
    rank=ratio
    champion_only=false
    all_metrics=false
    while [[ ${1:-} == --* ]]; do
        case $1 in
            --by-ms) rank=ms ;;
            --champion-only) champion_only=true ;;
            --all-metrics) all_metrics=true ;;
            *) fail 'Use gaps [--by-ms] [--champion-only] [--all-metrics] [LIMIT], from 1 to 999.' ;;
        esac
        shift
    done
    limit=${1:-8}
    [[ $# -le 1 && $limit =~ ^[1-9][0-9]{0,2}$ ]] || fail 'Use gaps [--by-ms] [--champion-only] [--all-metrics] [LIMIT], from 1 to 999.'
    scorecard_is_current || refresh_scorecard
    jq -r --arg sha "$champion" --arg rank "$rank" --argjson limit "$limit" \
        --argjson champion_only "$champion_only" --argjson all_metrics "$all_metrics" '
        def matched:
            if .Gap then
                {gap: .Gap, pf: .Champion, peer: .FastestPeer}
            elif .LastMatch then
                {gap: .LastMatch.Gap, pf: .LastMatch.Perfuncted, peer: .LastMatch.Peer}
            else empty end;
        def metric_priority:
            {"verified": 0, "observed": 1, "received": 2, "command": 3, "cpu": 4};
        ([.Workloads[] | {workload: .Workload, fixture: .Fixture} + matched
            | select(.gap > 1 and ($champion_only == false or .pf.Digest == $sha))
            | (.workload | capture("^(?<operation>.*)@(?<metric>[^@]+)$")) as $workload
            | . + {operation: $workload.operation, metric: $workload.metric}]
            | if $all_metrics then .
              else group_by([.operation, .fixture])
                  | map(min_by([(.pf.Digest != $sha), (metric_priority[.metric] // 5)])) end
            | map(.gap_ms = (.pf.Median - .peer.Median))
            | sort_by((if $rank == "ms" then -.gap_ms else -.gap end),
                (if .pf.Digest == $sha then 0 else 1 end), .workload, .fixture)
            | .[:$limit]) as $rows
        | (["workload", "pf/peer", "gap ms", "pf ms", "peer", "peer ms", "pf binary", "fixture", "evidence"] | @tsv),
          ($rows[] | [.workload, (.gap * 100 | round / 100), (.gap_ms * 1000 | round / 1000), .pf.Median,
            .peer.Tool, .peer.Median, (if .pf.Digest == $sha then "champion"
                else "historical " + .pf.Digest[0:12] end), .fixture, .pf.Evidence] | @tsv)
    ' "$state/scorecard.json"
    exit
fi
if [[ $mode == coverage ]]; then
    [[ $# == 0 ]] || fail 'Use coverage without arguments.'
    scorecard_is_current || refresh_scorecard
    jq -r '
        def count(p): map(select(p)) | length;
        def summarize($suite):
            [$suite, length, count(.Baseline != null), count(.Champion != null),
             count(.Gap != null), count(.Gap != null and .Gap < 1),
             count(.Gap != null and .Gap == 1), count(.Gap != null and .Gap > 1),
             count(.Gap == null and .LastMatch != null)] | @tsv;
        (["suite", "tracked fixtures", "baseline measured", "champion measured",
          "champion matched", "champion ahead", "tie", "peer ahead", "historical match only"] | @tsv),
        (.Workloads | group_by(.Workload | split(":")[0])[]
            | summarize(.[0].Workload | split(":")[0])),
        (.Workloads | summarize("all"))
    ' "$state/scorecard.json"
    exit
fi

# Harness changes and XGB regeneration inputs can follow the champion. The
# generated XGB source is part of the production tree and must still match.
if [[ $head != "$revision" ]]; then
    git merge-base --is-ancestor "$revision" "$head" &&
        git diff --quiet "$revision" "$head" -- . ':(exclude)benchmarks/competitive' \
            ':(exclude)third_party/xgb/upstream.json' ':(exclude)third_party/xgb/patches' ||
        fail "HEAD has diverged from the recorded champion $revision"
fi
for sha in "$baseline" "$champion"; do
    [[ $(digest "$state/artifacts/$sha") == "$sha" ]] || fail "Missing or changed executable $sha"
done
[[ ! -e $state/promotion.pending ]] || fail "Interrupted promotion. Reconcile $state/promotion.pending first."

if [[ $mode == rebuild ]]; then
    [[ $# == 0 ]] || fail 'Use rebuild without arguments.'
    [[ -z $(git status --porcelain) ]] || fail 'Rebuild from the clean champion checkout.'
    pending=$(mktemp -- "$state/artifacts/.champion-build.XXXXXXXX")
    trap 'rm -f -- "$pending"' EXIT
    "$iterate" build "$pending"
    [[ $(git rev-parse HEAD) == "$head" && -z $(git status --porcelain) ]] ||
        fail 'Checkout changed during the champion build.'
    champion=$(digest "$pending")
    install_binary "$pending" "$champion"
    printf '%s %s\n' "$revision" "$champion" > "$state/champion.pending"
    mv -T -- "$state/champion.pending" "$state/champion"
    refresh_scorecard
    printf 'Champion %s rebuilt | SHA-256 %s\n' "$revision" "$champion"
    exit
fi

paths=()
reuse_run=
reuse_screen=false
case $mode in
    measure) ;;
    try)
        if [[ ${1:-} == --reuse-run || ${1:-} == --reuse-screen ]]; then
            if [[ $1 == --reuse-screen ]]; then reuse_screen=true; fi
            reuse_run=${2:-}
            [[ $reuse_run =~ ^[0-9]{8}T[0-9]{6}\.[0-9]{9}Z$ ]] || fail 'Use a managed benchmark run ID.'
            shift 2
        fi
        [[ $# -ge 4 && $1 == --message && -n $2 ]] || fail 'Use try [--reuse-run RUN_ID | --reuse-screen RUN_ID] --message MESSAGE PATH... -- BENCHMARK_FLAGS.'
        message=$2
        shift 2
        while [[ $# -gt 0 && $1 != -- ]]; do
            [[ $1 != /* && $1 != -* && $1 != .* && $1 != ../* && $1 != *'/../'* && $1 != *'/..' ]] ||
                fail "Use an exact repository-relative source path: $1"
            [[ $1 != evidence && $1 != evidence/* ]] || fail "Benchmark evidence stays outside Git: $1"
            paths+=("$1")
            shift
        done
        [[ $# -gt 0 && ${#paths[@]} -gt 0 ]] || fail 'Declare candidate paths and add a -- before benchmark flags.'
        shift
        git diff --cached --quiet || fail 'Start with an empty index so the candidate can be committed independently.'
        ;;
    *) fail "Unknown champion action $mode" ;;
esac
for arg in "$@"; do
    case ${arg%%=*} in
        -out|--out|-reference|--reference|-candidate|--candidate|-artifacts|--artifacts|-measure|--measure|-single-build|--single-build|-screen-evidence|--screen-evidence|--)
            fail "The managed benchmark owns option $arg" ;;
    esac
done

run_id=$(date -u '+%Y%m%dT%H%M%S.%NZ')
out=$state/runs/$run_id
if [[ $mode == measure ]]; then
    reference=$baseline
    measurement=(--measure)
    if [[ ${1:-} == --champion-only ]]; then
        reference=$champion
        measurement+=(--single-build)
        shift
    fi
    "$iterate" --candidate "$state/artifacts/$champion" --reference "$state/artifacts/$reference" \
        --artifacts "$state/artifacts" --out "$out" "${measurement[@]}" "$@"
    refresh_scorecard
    exit
fi

# Build trees with a private index to detect undeclared or concurrent source edits.
index=$(mktemp -- "${TMPDIR:-/tmp}/pf-champion-index.XXXXXXXX")
rm -- "$index"
pending_source=
trap 'rm -f -- "$index" "$index.lock" ${pending_source:+"$pending_source"}' EXIT
snapshot() {
    [[ -z $(git ls-files --cached --others --exclude-standard -- evidence) ]] ||
        fail 'Benchmark evidence is visible to Git. Restore the evidence ignore rule.'
    GIT_INDEX_FILE=$index git read-tree "$head" &&
        GIT_INDEX_FILE=$index git add -A &&
        GIT_INDEX_FILE=$index git write-tree
}
before=$(snapshot)
mapfile -d '' -t changed < <(git diff-tree -r --no-renames --name-only -z "$head" "$before")
[[ ${#paths[@]} == "${#changed[@]}" ]] || fail 'Declare every changed source file and only those files.'
tracked=() added=()
for path in "${changed[@]}"; do
    declared=false
    for wanted in "${paths[@]}"; do
        if [[ $wanted == "$path" ]]; then declared=true; break; fi
    done
    "$declared" || fail "Undeclared changed path $path"
    if git cat-file -e "$head:$path" 2>/dev/null; then
        tracked+=("$path")
    else
        added+=("$path")
    fi
done

base_tree=$(git rev-parse "$head^{tree}")
source_name=$base_tree-$before.patch
source_patch() {
    git diff --binary --full-index --no-ext-diff --no-textconv --no-renames "$base_tree" "$before" --
}
candidate_args=()
if [[ -n $reuse_run ]]; then
    retained=$state/runs/$reuse_run
    [[ -s $retained/decision.json && -s $retained/source.patch ]] || fail 'The retained run has no decision or source patch.'
    old_head=$(jq -er .checkout_head "$retained/decision.json")
    old_candidate=$(jq -er .binary_sha256.candidate "$retained/decision.json")
    old_reference=$(jq -er .binary_sha256.reference "$retained/decision.json")
    [[ $old_head =~ ^[[:xdigit:]]{40}$ && $old_candidate =~ ^[[:xdigit:]]{64}$ && $old_reference == "$champion" ]] ||
        fail 'The retained run must identify its candidate and use the current champion executable as reference.'
    git merge-base --is-ancestor "$old_head" "$head" &&
        git diff --quiet "$old_head" "$head" -- . ':(exclude)benchmarks/competitive' ||
        fail 'Production source changed since the retained run. Build a new candidate.'
    source_link=$(readlink -- "$retained/source.patch")
    source_name=${source_link#../../sources/}
    [[ $source_name =~ ^[[:xdigit:]]{40}-[[:xdigit:]]{40}\.patch$ && $source_link == "../../sources/$source_name" ]] ||
        fail 'The retained run lacks a managed source patch link.'
    source_patch | cmp -s -- "$state/sources/$source_name" - ||
        fail 'The current candidate patch differs from the retained run.'
    candidate=$state/artifacts/$old_candidate
    [[ -x $candidate && $(digest "$candidate") == "$old_candidate" ]] || fail 'The retained candidate binary is missing or changed.'
    candidate_args=(--candidate "$candidate")
    if $reuse_screen; then
        candidate_args+=(--screen-evidence "$retained/decision.json")
    fi
elif [[ ! -s $state/sources/$source_name ]]; then
    pending_source=$(mktemp -- "$state/sources/.patch.XXXXXXXX")
    source_patch > "$pending_source"
    [[ -s $pending_source ]] || fail 'The candidate source patch is empty.'
    mv -T -- "$pending_source" "$state/sources/$source_name"
    pending_source=
fi
status=0
"$iterate" --reference "$state/artifacts/$champion" --artifacts "$state/artifacts" --out "$out" "${candidate_args[@]}" "$@" || status=$?
if [[ -d $out ]]; then
    ln -s -- "../../sources/$source_name" "$out/source.patch"
    if [[ -n $reuse_run ]]; then ln -s -- "../$reuse_run" "$out/binary-from"; fi
fi
(( status == 0 )) || exit "$status"
verdict=$(jq -er .verdict "$out/decision.json")
[[ $(git rev-parse HEAD) == "$head" && $(snapshot) == "$before" ]] &&
    git diff --cached --quiet || fail "Source or index changed during the run. Candidate left intact. Evidence $out"
case $verdict in
    accept)
        winner=$(jq -er .binary_sha256.candidate "$out/decision.json")
        [[ $(digest "$state/artifacts/$winner") == "$winner" ]] || fail 'The accepted executable is unavailable.'
        printf '%s %s %s %s\n' "$head" "$before" "$winner" "$run_id" > "$state/promotion.pending"
        if (( ${#added[@]} )); then git --literal-pathspecs add -- "${added[@]}"; fi
        git --literal-pathspecs commit --only -m "$message" -- "${paths[@]}"
        [[ $(git rev-parse 'HEAD^{tree}') == "$before" ]] || fail "Committed source differs from accepted candidate."
        printf '%s %s\n' "$(git rev-parse HEAD)" "$winner" > "$state/champion.pending"
        mv -T -- "$state/champion.pending" "$state/champion"
        rm -- "$state/promotion.pending"
        champion=$winner
        ;;
    reject|inconclusive)
        if (( ${#tracked[@]} )); then
            git --literal-pathspecs restore --source="$head" --worktree -- "${tracked[@]}"
        fi
        if (( ${#added[@]} )); then rm -- "${added[@]}"; fi
        ;;
    *) fail "Unexpected verdict $verdict" ;;
esac
refresh_scorecard
