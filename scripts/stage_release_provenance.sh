#!/usr/bin/env bash
# Prepare a stable, explicit manifest of existing release artifacts and the
# exact executables contained in the native archives. No new runtime features.
set -euo pipefail
if [[ $# != 4 || ! "$1" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Usage: $0 vMAJOR.MINOR.PATCH DIST FLATPAK NEW_OUTPUT_DIR" >&2
  exit 2
fi
version=${1#v}
dist=$2
flatpak=$3
out=$4
mkdir -- "$out"
for arch in amd64 arm64; do
  archive="perfuncted_${version}_linux_${arch}.tar.gz"
  cp -- "$dist/$archive" "$out/$archive"
  tar -xOzf "$out/$archive" pf > "$out/pf-linux-$arch"
  test -s "$out/pf-linux-$arch"
done
cp -- "$dist/checksums.txt" "$out/checksums.txt"
cp -- "$flatpak" "$out/perfuncted.flatpak"
test -s "$out/checksums.txt"
test -s "$out/perfuncted.flatpak"
(
  cd "$out"
  sha256sum "perfuncted_${version}_linux_amd64.tar.gz" \
    "perfuncted_${version}_linux_arm64.tar.gz" pf-linux-amd64 pf-linux-arm64 \
    checksums.txt perfuncted.flatpak > subjects.sha256
)
