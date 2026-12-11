#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'USAGE'
Usage: create_release.sh [-b BRANCH]
Build a local static pf binary from an explicitly published branch.
Official releases are created by GitHub Actions from stable vMAJOR.MINOR.PATCH
tags. Direct release publication and --replace are intentionally unsupported.
USAGE
}

branch=main
while [[ $# -gt 0 ]]; do
  case "$1" in
    -b|--branch)
      if [[ $# -lt 2 ]]; then usage >&2; exit 2; fi
      branch="$2"; shift 2;;
    -h|--help) usage; exit 0;;
    *) echo "Direct release publication is unsupported; use the tagged GitHub Actions workflow." >&2
       usage >&2; exit 2;;
  esac
done

repo_root=$(git rev-parse --show-toplevel)
ref="refs/heads/$branch"
if ! git -C "$repo_root" check-ref-format "$ref" ||
   ! published=$(git -C "$repo_root" ls-remote --exit-code origin "$ref"); then
  echo "Cannot resolve published branch $branch on origin." >&2
  exit 1
fi
read -r commit resolved_ref <<< "$published"
if [[ "$resolved_ref" != "$ref" || ! "$commit" =~ ^([[:xdigit:]]{40}|[[:xdigit:]]{64})$ ]]; then
  echo "Cannot resolve published branch $branch to a commit." >&2
  exit 1
fi

git -C "$repo_root" fetch --no-tags origin "$commit"
echo "Using commit $commit (branch: $branch)"
tmpdir=$(mktemp -d)
trap 'rm -rf -- "$tmpdir"' EXIT
git -C "$repo_root" archive "$commit" | tar -x -C "$tmpdir"
timestamp=$(date -u +"%Y-%m-%dT%H:%M:%SZ")
outdir="$repo_root/dist/local_linux_amd64"
mkdir -p "$outdir"
(
  cd "$tmpdir"
  GOWORK=off GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build \
    -ldflags "-s -w -X main.commit=${commit} -X main.date=${timestamp} -X main.builtBy=release-script" \
    -o "$outdir/pf" ./cmd/pf
)
echo "Built: $outdir/pf"
