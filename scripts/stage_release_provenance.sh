#!/usr/bin/env bash
# Stage the exact release assets and native executables for one attestation.
set -euo pipefail
if [[ $# != 4 || ! "$1" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Usage: $0 vMAJOR.MINOR.PATCH DIST FLATPAK NEW_OUTPUT_DIR" >&2
  exit 2
fi
version=${1#v}
dist=$2
flatpak=$3
out=$4
checker=$(cd -- "$(dirname -- "$0")" && pwd)/verify_release_checksums.sh
# Native packaging definitions remain available, but don't publish these formats.
shopt -s nullglob
packages=("$dist"/*.deb "$dist"/*.rpm "$dist"/*.pkg.tar.zst)
if (( ${#packages[@]} )); then
  echo "Unexpected native packages in release staging" >&2
  exit 1
fi
mkdir -- "$out"
for arch in amd64 arm64; do
  archive="perfuncted_${version}_linux_${arch}.tar.gz"
  cp -- "$dist/$archive" "$out/$archive"
  tar -xOzf "$out/$archive" pf > "$out/pf-linux-$arch"
  test -s "$out/pf-linux-$arch"
done
source="perfuncted-${version}.tar.gz"
cp -- "$dist/$source" "$out/$source"
cp -- "$dist/checksums.txt" "$out/checksums.txt"
cp -- "$flatpak" "$out/perfuncted.flatpak"
test -s "$out/$source"
test -s "$out/checksums.txt"
test -s "$out/perfuncted.flatpak"
(
  cd "$out"
  bash "$checker" "$version" .
  sha256sum "perfuncted_${version}_linux_amd64.tar.gz" \
    "perfuncted_${version}_linux_arm64.tar.gz" pf-linux-amd64 pf-linux-arm64 \
    "$source" checksums.txt perfuncted.flatpak > subjects.sha256
)
