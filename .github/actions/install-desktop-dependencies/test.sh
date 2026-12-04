#!/usr/bin/env bash
set -euo pipefail
action_dir="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"

cat > "$tmp/bin/sudo" <<'MOCK'
#!/usr/bin/env bash
exec "$@"
MOCK
cat > "$tmp/bin/timeout" <<'MOCK'
#!/usr/bin/env bash
[[ "$1" == --kill-after=10s && "$2" == 210s ]] || exit 2
shift 2
exec "$@"
MOCK
cat > "$tmp/bin/apt-get" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$CALLS"
if [[ " $* " == *" --download-only "* ]]; then
  if [[ "$MODE" == exhausted ]] || { [[ "$MODE" != success ]] && grep -q 'azure\.archive\.ubuntu\.com' "$MIRROR_SOURCE"; }; then
    exit 124
  fi
fi
MOCK
chmod +x "$tmp/bin/"*
export PATH="$tmp/bin:$PATH"
export PACKAGES=$'sway\n\nfeatherpad\n'

run_case() {
  local mode="$1" layout="$2" expected_downloads="$3" expected_installs="$4"
  local root="$tmp/$mode-$layout"
  mkdir -p "$root/sources.list.d"
  export MODE="$mode" CALLS="$root/calls"
  local source="$root/sources.list.d/ubuntu.sources"
  if [[ "$layout" == mirrorlist ]]; then
    export MIRROR_SOURCE="$root/apt-mirrors.txt"
    printf '%s\n' 'http://azure.archive.ubuntu.com/ubuntu/ priority:1' 'https://security.ubuntu.com/ubuntu/' > "$MIRROR_SOURCE"
    printf '%s\n' 'URIs: mirror+file:/etc/apt/apt-mirrors.txt' > "$source"
  else
    export MIRROR_SOURCE="$source"
    printf '%s\n' 'URIs: http://azure.archive.ubuntu.com/ubuntu https://security.ubuntu.com/ubuntu' > "$source"
  fi
  printf '%s\n' 'Suites: resolute resolute-updates' 'Components: main universe' 'Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg' >> "$source"
  local result=0
  bash "$action_dir/install.sh" "$root" > "$root/output" 2>&1 || result=$?
  if [[ "$expected_installs" == 1 && "$result" != 0 ]] || [[ "$expected_installs" == 0 && "$result" != 124 ]]; then
    cat "$root/output" >&2
    echo "Unexpected installer status $result for $mode/$layout" >&2
    return 1
  fi
  [[ "$(grep -c -- ' --download-only ' "$CALLS")" == "$expected_downloads" ]]
  [[ "$(grep -c -- ' --no-download ' "$CALLS" || true)" == "$expected_installs" ]]
  if [[ "$mode" == success ]]; then
    grep -q 'azure.archive.ubuntu.com' "$MIRROR_SOURCE"
  else
    ! grep -q 'azure.archive.ubuntu.com' "$MIRROR_SOURCE"
    grep -q 'https://archive.ubuntu.com/ubuntu' "$MIRROR_SOURCE"
  fi
  grep -q 'https://security.ubuntu.com/ubuntu' "$MIRROR_SOURCE"
  grep -qx 'Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg' "$source"
  grep -qx 'Suites: resolute resolute-updates' "$source"
  if [[ "$layout" == mirrorlist ]]; then
    grep -qx 'URIs: mirror+file:/etc/apt/apt-mirrors.txt' "$source"
    if [[ "$mode" != success ]]; then
      grep -qx 'https://archive.ubuntu.com/ubuntu/ priority:1' "$MIRROR_SOURCE"
    fi
  fi
  echo "PASS: $mode/$layout"
}

run_case success direct 1 1
run_case fallback direct 2 1
run_case success mirrorlist 1 1
run_case fallback mirrorlist 2 1
run_case exhausted mirrorlist 2 0
