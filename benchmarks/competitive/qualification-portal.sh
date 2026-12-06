#!/usr/bin/env bash
# Each attempt gets its own compositor and portal permission state.
set -euo pipefail
umask 077
[[ $# == 4 ]] || exit 2
out=$1 candidate=$2 baseline=$3 trials=$4
here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
runner=$out/portal-cancel
go build -o "$runner" "$here/portal_cancel.go"
export KDE_SESSION_VERSION=6 PF_KWIN_BENCH_PIPEWIRE=1
RANDOM=${PF_BENCH_ORDER_SEED:-43}
for ((i=0; i<=trials; i++)); do
    order=(candidate reference)
    if ((RANDOM % 2)); then
        order=(reference candidate)
    fi
    for arm in "${order[@]}"; do
        dir=$out/$i-$arm
        mkdir -- "$dir"
        binary=$candidate expectation=close
        if [[ $arm == reference ]]; then
            binary=$baseline expectation=no-close
        fi
        status=0
        PF_PORTAL_BENCH_ARM=$arm PF_PORTAL_BENCH_ITERATION=$i bash "$here/kwin-fixture.sh" \
            "$dir" bash "$here/kwin-portal-fixture.sh" "$dir" "$runner" "$binary" "$dir" "$expectation" \
            >"$dir/fixture.log" 2>&1 || status=$?
        if [[ -s $dir/portal-cancel-attempt.json ]]; then
            cat -- "$dir/portal-cancel-attempt.json"
        else
            warmup=false
            [[ $i != 0 ]] || warmup=true
            printf '{"binary":"%s","iteration":%d,"warmup":%s,"ok":false,"failure_phase":"setup","error":"portal fixture ended before recording the attempt (exit %d)"}\n' \
                "$arm" "$i" "$warmup" "$status"
        fi
    done
done >"$out/portal-cancel-attempts.jsonl"
