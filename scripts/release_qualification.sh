#!/usr/bin/env bash
# A qualification receipt binds the exact release asset set to a
# stable tag and source commit. Promotion compares against a successful run's
# receipt; it never builds replacement artifacts.
set -euo pipefail
[[ $# == 5 && "$2" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ && "$3" =~ ^[0-9a-f]{40}$ ]] || {
  echo "Usage: $0 record|verify|verify-remote vMAJOR.MINOR.PATCH COMMIT ASSET_DIR_OR_METADATA RECEIPT_DIR" >&2
  exit 2
}
mode=$1
tag=$2
commit=$3
assets_dir=$(realpath -- "$4")
receipt=$(realpath -m -- "$5")
version=${tag#v}
assets=(checksums.txt perfuncted-attestation.json
  "perfuncted-${version}.tar.gz"
  "perfuncted_${version}_linux_amd64.tar.gz"
  "perfuncted_${version}_linux_arm64.tar.gz")

if [[ "$mode" == verify || "$mode" == verify-remote ]]; then
  [[ "$(cat "$receipt/tag")" == "$tag" && "$(cat "$receipt/commit")" == "$commit" ]] || {
    echo 'Qualification receipt tag or source commit mismatch' >&2
    exit 1
  }
fi

if [[ "$mode" == verify-remote ]]; then
  # GitHub computes asset digests; compare metadata without downloading bytes.
  # Require the complete expected uploaded set; missing digests fail closed.
  remote=$(jq -er --arg tag "$tag" --argjson count "${#assets[@]}" '
    select(.tagName == $tag and .isDraft == true and .isPrerelease == false)
    | .assets
    | select(type == "array" and length == $count and all(.[];
        .state == "uploaded" and (.size | type == "number" and . > 0)
        and (.digest | type == "string" and test("^sha256:[0-9a-f]{64}$"))
        and (.name | type == "string" and test("^[A-Za-z0-9_.-]+$"))))
    | sort_by(.name)[] | "\(.digest | ltrimstr("sha256:"))  \(.name)"
  ' "$assets_dir")
  printf "%s\n" "$remote" | cmp <(LC_ALL=C sort -k2 "$receipt/sha256sums") -
  exit
fi

# Refuse extra entries, subdirectories, symlinks, and missing/empty artifacts.
diff -u <(printf '%s\n' "${assets[@]}" | LC_ALL=C sort) \
  <(find "$assets_dir" -mindepth 1 -maxdepth 1 -printf '%f\n' | LC_ALL=C sort)
for name in "${assets[@]}"; do
  [[ -f "$assets_dir/$name" && ! -L "$assets_dir/$name" && -s "$assets_dir/$name" ]] || {
    echo "Invalid release asset $name" >&2
    exit 1
  }
done
case "$mode" in
  record)
    mkdir -- "$receipt"
    printf '%s\n' "$tag" >"$receipt/tag"
    printf '%s\n' "$commit" >"$receipt/commit"
    (cd "$assets_dir" && sha256sum -- "${assets[@]}") >"$receipt/sha256sums"
    ;;
  verify)
    # Regenerate in a fixed order, rather than accepting arbitrary receipt paths.
    (cd "$assets_dir" && sha256sum -- "${assets[@]}") | cmp "$receipt/sha256sums" -
    ;;
  *) exit 2 ;;
esac
