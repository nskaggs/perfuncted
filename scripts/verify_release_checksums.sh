#!/usr/bin/env bash
# Require one valid checksum per standalone archive; check every listed asset.
# Also used by the nonpublishing GoReleaser snapshot smoke.
set -euo pipefail
[[ $# == 2 && "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-next)?$ ]] || exit 2
version=$1
cd -- "$2"
amd="perfuncted_${version}_linux_amd64.tar.gz"
arm="perfuncted_${version}_linux_arm64.tar.gz"
source="perfuncted-${version}.tar.gz"
awk -v a="$amd" -v b="$arm" -v c="$source" '
  NF != 2 || length($1) != 64 || $1 !~ /^[0-9a-fA-F]+$/ { bad=1; next }
  $2 != a && $2 != b && $2 != c { bad=1; next }
  { count[$2]++ }
  END { exit (bad || count[a] != 1 || count[b] != 1 || count[c] > 1) }
' checksums.txt || { echo "Incomplete, duplicate, or invalid release checksum manifest" >&2; exit 1; }
sha256sum --check --strict checksums.txt
