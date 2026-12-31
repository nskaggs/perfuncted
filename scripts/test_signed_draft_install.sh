#!/usr/bin/env bash
# Exercise the real installer and real GitHub verifier against exact draft
# staged assets in a disposable HOME. Draft URLs cannot be accessed anonymously,
# so only the three transport reads are supplied from the qualified assets.
set -euo pipefail
[[ $# == 2 && "$1" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || exit 2
tag=$1
assets=$(realpath -- "$2")
version=${tag#v}
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64) arch=arm64 ;;
  *) exit 2 ;;
esac
archive="perfuncted_${version}_linux_${arch}.tar.gz"
root=$(mktemp -d)
trap 'rm -rf -- "$root"' EXIT
mkdir -m 0700 "$root/home" "$root/bin" "$root/tampered"
cat >"$root/bin/curl" <<'MOCK'
#!/bin/sh
set -eu
url=''
out=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) out=$2; shift 2 ;;
    https://*) url=$1; shift ;;
    *) shift ;;
  esac
done
prefix="https://github.com/nskaggs/perfuncted/releases/download/$PF_DRAFT_TAG/"
case "$url" in "$prefix"*) ;; *) exit 2 ;; esac
name=${url#"$prefix"}
case "$name" in
  checksums.txt|perfuncted-attestation.json|"$PF_DRAFT_ARCHIVE") ;;
  *) exit 2 ;;
esac
[ -n "$out" ] && [ -f "$PF_DRAFT_ASSETS/$name" ] || exit 2
cp -- "$PF_DRAFT_ASSETS/$name" "$out"
MOCK
chmod 700 "$root/bin/curl"
run_install() {
  env HOME="$root/home" PATH="$root/bin:$PATH" \
    PF_DRAFT_TAG="$tag" PF_DRAFT_ARCHIVE="$archive" PF_DRAFT_ASSETS="$1" \
    PF_VERSION="$tag" PF_VERIFY=attestation PF_KWIN_CAPTURE=no \
    sh scripts/install.sh
}
target="$root/home/.local/bin/pf"
# Ensure the test always exercises the real installation and verifier.
run_install "$assets"
tar -xOzf "$assets/$archive" pf | cmp "$target" -
"$target" version | sed -n '1p' | grep -Fx "pf $version"
cp -- "$target" "$root/expected"
# Matching unsigned checksums are not sufficient: change the archive and
# recompute its manifest, but retain the genuine, now-invalid signed proof.
cp -- "$assets/$archive" "$assets/perfuncted-attestation.json" "$root/tampered/"
printf 'tamper' >>"$root/tampered/$archive"
(cd "$root/tampered" && sha256sum -- "$archive" >checksums.txt)
if run_install "$root/tampered" >"$root/tampered.log" 2>&1; then
  echo 'Strict installer accepted a tampered draft' >&2
  exit 1
fi
cat "$root/tampered.log"
grep -Fq 'signed release attestation verification failed' "$root/tampered.log"
cmp "$root/expected" "$target"
echo 'PASS: genuine signed draft installer, tamper rejection, existing binary preserved'
