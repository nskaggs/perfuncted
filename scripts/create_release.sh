#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<EOF
Usage: $0 [-b branch] [--replace] [version]

Create a GitHub release from HEAD of a branch (default: main) and attach a static pf binary.

Options:
  -b, --branch BRANCH   Branch to take commit from (default: main)
  -v, --version VERSION Release tag (positional or -v/--version). If omitted, the script only builds the binary.
  --replace             Replace existing release with same tag
  -h, --help            Show this help

Examples:
  $0 -b main v1.2.3
  $0 --version v1.2.3
EOF
}

branch=main
version=""
replace=false

# Parse args
while [[ $# -gt 0 ]]; do
  case "$1" in
    -b|--branch)
      branch="$2"; shift 2;;
    --replace)
      replace=true; shift;;
    -v|--version)
      version="$2"; shift 2;;
    -h|--help)
      usage; exit 0;;
    --)
      shift; break;;
    -*)
      echo "Unknown option: $1" >&2; usage; exit 1;;
    *)
      if [[ -z "$version" ]]; then version="$1"; shift; else echo "Extra positional arg: $1" >&2; usage; exit 1; fi;;
  esac
done

# Repo root
repo_root=$(git rev-parse --show-toplevel 2>/dev/null || true)
if [[ -z "${repo_root}" ]]; then
  echo "Not inside a git repository." >&2
  exit 1
fi

# Publishing uses GitHub CLI. A local build only needs Git and Go.
if [[ -n "$version" ]] && ! command -v gh >/dev/null 2>&1; then
  echo "gh CLI not found; please install and authenticate (gh auth login)." >&2
  exit 1
fi

resolve_release_repository() {
  local url host path
  local https_pattern='^https?://([[:alnum:]][[:alnum:].-]+)/(.*)$'
  local ssh_pattern='^ssh://([^/@:]+@)?([[:alnum:]][[:alnum:].-]+)(:[0-9]+)?/(.*)$'
  local scp_pattern='^([^/@:]+@)?([[:alnum:]][[:alnum:].-]+):([^/].*)$'
  url=$(git -C "$repo_root" remote get-url origin) || return 1
  if [[ "$url" =~ $https_pattern ]]; then
    host=${BASH_REMATCH[1]}
    path=${BASH_REMATCH[2]}
  elif [[ "$url" =~ $ssh_pattern ]]; then
    host=${BASH_REMATCH[2]}
    path=${BASH_REMATCH[4]}
  elif [[ "$url" =~ $scp_pattern ]]; then
    host=${BASH_REMATCH[2]}
    path=${BASH_REMATCH[3]}
  else
    return 1
  fi
  path=${path%/}
  path=${path%.git}
  [[ "$path" =~ ^[[:alnum:]-]+/[[:alnum:]_.-]+$ ]] || return 1
  printf '%s/%s\n' "$host" "$path"
}

if [[ -n "$version" ]] && ! release_repo=$(resolve_release_repository); then
  echo 'Cannot determine GitHub release repository from origin.' >&2
  exit 1
fi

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

verify_release_tag() {
  local tag_ref="refs/tags/$version" tags object observed_ref tag_object="" peeled=""
  if ! tags=$(git -C "$repo_root" ls-remote origin "$tag_ref" "$tag_ref^{}"); then
    echo "Cannot inspect release tag $version on origin." >&2
    return 1
  fi
  if [[ -z "$tags" ]]; then
    return 0
  fi
  while read -r object observed_ref; do
    if [[ ! "$object" =~ ^([[:xdigit:]]{40}|[[:xdigit:]]{64})$ ]]; then
      echo "Invalid object for release tag $version." >&2
      return 1
    fi
    case "$observed_ref" in
      "$tag_ref") tag_object="$object";;
      "$tag_ref^{}") peeled="$object";;
      *) echo "Unexpected ref while checking release tag $version." >&2; return 1;;
    esac
  done <<< "$tags"

  local tagged_commit="${peeled:-$tag_object}"
  if [[ -z "$tag_object" || "$tagged_commit" != "$commit" ]]; then
    echo "Release tag $version points to $tagged_commit, expected $commit." >&2
    return 1
  fi
}

if [[ -n "$version" ]]; then
  if [[ "$version" == -* ]] || ! git -C "$repo_root" check-ref-format "refs/tags/$version"; then
    echo "Invalid release tag $version." >&2
    exit 1
  fi
  verify_release_tag
fi

git -C "$repo_root" fetch --no-tags origin "$commit"

echo "Using commit $commit (branch: $branch)"

# Export the resolved published tree without registering another checkout.
tmpdir=$(mktemp -d)
cleanup() {
  rm -rf -- "$tmpdir"
}
trap cleanup EXIT

git -C "$repo_root" archive "$commit" | tar -x -C "$tmpdir"

# Build metadata
timestamp=$(date -u +"%Y-%m-%dT%H:%M:%SZ")
built_by="release-script"

ldflags="-s -w -X main.commit=${commit} -X main.date=${timestamp} -X main.builtBy=${built_by}"
if [[ -n "$version" ]]; then
  ldflags+=" -X main.version=${version}"
fi

outdir="$repo_root/dist/${version:-local}_linux_amd64"
mkdir -p "$outdir"

echo "Building static linux/amd64 binary..."
(
  cd "$tmpdir"
  GOWORK=off GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$ldflags" -o "${outdir}/pf" ./cmd/pf
)

echo "Built: ${outdir}/pf"

if [[ -z "$version" ]]; then
  echo "No version specified; build complete. Binary at ${outdir}/pf"
  exit 0
fi

# Create or replace GitHub release
# GitHub honors --target only when creating a tag. Check again after the build
# so a tag published during compilation cannot silently select another commit.
verify_release_tag
if gh release view "$version" --repo "$release_repo" >/dev/null 2>&1; then
  if [[ "$replace" == "true" ]]; then
    echo "Existing release ${version} found; deleting (replace mode)..."
    gh release delete --yes "$version" --repo "$release_repo"
  else
    echo "Release ${version} already exists. Use --replace to overwrite." >&2
    exit 1
  fi
fi

echo "Creating GitHub release ${version} targeted to ${commit} and uploading ${outdir}/pf..."
# Create release and upload asset
if gh release create "$version" "${outdir}/pf" --target "$commit" --title "$version" --notes "Release ${version} built from ${commit}" --repo "$release_repo"; then
  echo "Release created: $(gh release view "$version" --json url -q .url --repo "$release_repo")"
  exit 0
else
  echo "gh release create failed" >&2
  exit 1
fi
