#!/usr/bin/env bash
# Initialize a focused, pinned campaign. No default extended qualification.
set -euo pipefail
if (( $# < 2 )); then
    echo 'usage: benchmarks/benchctl/init.sh STATE [--baseline FILE] desktop [CASE...] | legacy CASE... | sway CASE... | go PACKAGE BENCHMARK VERIFY_TEST ITERATIONS' >&2
    exit 2
fi
repo=$(cd "$(dirname "$0")/../.." && pwd)
state=$(realpath -m -- "$1"); shift
case "$state/" in "$repo/"*) echo 'Keep campaign state outside the checkout' >&2; exit 2;; esac
if [[ $1 == --baseline ]]; then
    [[ $# -ge 3 ]] || exit 2
    baseline=$(realpath -- "$2"); shift 2
else
    baseline=""
fi
mode=$1; shift
if [[ $mode == sway ]]; then
    [[ -n $baseline ]] || { echo 'Sway peer comparisons require --baseline FILE for fixture setup' >&2; exit 2; }
    set -- "$baseline" "$@"
fi
command -v benchctl >/dev/null
assets="$state.assets"
[[ ! -e "$state" && ! -e "$assets" ]] || { echo 'Use a new state directory' >&2; exit 2; }
mkdir -m 700 -p -- "$assets"
cd "$repo"
CGO_ENABLED=0 go build -trimpath -o "$assets/adapter" ./benchmarks/benchctl
"$assets/adapter" manifest "$mode" "$repo" "$@" > "$assets/config.json"
if [[ -n $baseline ]]; then
    benchctl init --state "$state" --config "$assets/config.json" --baseline "$baseline"
else
    benchctl init --state "$state" --config "$assets/config.json" --build
fi
