#!/usr/bin/env bash
# Print whether this canonical stable tag is strictly newer than all published
# stable versions on stdin. Only the serialized release job calls this.
set -euo pipefail
stable='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
[[ $# == 1 && "$1" =~ $stable ]] || exit 2
candidate=$1
published=$(cat)
while IFS= read -r tag; do
  [[ "$tag" =~ $stable ]] || continue
  if [[ "$(printf '%s\n%s\n' "$candidate" "$tag" | LC_ALL=C sort -V | tail -1)" == "$tag" ]]; then
    echo false
    exit 0
  fi
done <<< "$published"
echo true
