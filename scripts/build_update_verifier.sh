#!/bin/sh
# Build private, embedded provenance verifiers. No helper is installed on PATH.
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
mkdir -p "$root/internal/selfupdate/build"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT HUP INT TERM
if [ "$#" -eq 0 ]; then set -- amd64 arm64; fi
for arch do
  case "$arch" in amd64|arm64) ;; *) exit 2;; esac
  (cd "$root/tools/pf-attest" && GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -mod=readonly -p 2 -trimpath -buildvcs=false -ldflags '-s -w' -o "$work/pf-attest" .)
  gzip -n -c "$work/pf-attest" > "$work/pf-attest.gz"
  mv -- "$work/pf-attest.gz" "$root/internal/selfupdate/build/pf-attest-linux-$arch.gz"
done
