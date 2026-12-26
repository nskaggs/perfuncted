#!/bin/sh
# Install the published Perfuncted Linux CLI without a compiler or sudo.
set -eu

usage() {
  cat <<'EOF'
Install pf from official GitHub Releases.

Usage: sh install.sh [--help]
       sh install.sh --authorize-kwin [ABSOLUTE_PF_PATH]
       sh install.sh --remove-kwin

Environment:
  PF_VERSION       Release tag to install; defaults to latest stable
  PF_INSTALL_DIR   Destination directory; defaults to $HOME/.local/bin
  PF_VERIFY        checksum (default) or attestation (requires a trusted gh)
  PF_KWIN_CAPTURE  yes/no/ask (default ask on KDE Wayland; unattended no)

Rerun the installer to upgrade. It does not modify shell profiles or use sudo.
EOF
}

die() {
  printf 'pf installer: %s\n' "$*" >&2
  exit 1
}


validate_kwin_executable_path() {
  # KWin needs an exact stable executable path without Exec field expansion.
  case "$1" in
    *[!a-zA-Z0-9_./-]*) die "Unsupported characters in executable path; install pf at a simple stable path" ;;
  esac
}

kwin_desktop_entry() {
  [ -n "${HOME:-}" ] || die 'HOME required'
  data_dir="${XDG_DATA_HOME:-$HOME/.local/share}"
  case "$data_dir" in /*) ;; *) die 'XDG_DATA_HOME must be absolute';; esac
  printf '%s/applications/io.github.nskaggs.perfuncted.desktop\n' "$data_dir"
}

validate_kwin_entry() {
  [ ! -L "$1" ] || die 'refusing symlink desktop entry'
  if [ -e "$1" ]; then
    [ -f "$1" ] || die 'refusing non-regular desktop entry'
    grep -Fxq 'Name=Perfuncted' "$1" && grep -Fxq 'X-KDE-DBUS-Restricted-Interfaces=org.kde.KWin.ScreenShot2' "$1" ||
      die 'refusing unrecognized desktop entry'
  fi
}

register_kwin() (
[ "$#" -le 1 ] || { usage >&2; exit 2; }
entry=$(kwin_desktop_entry)
dir=${entry%/*}
command -v kbuildsycoca6 >/dev/null || { echo 'KDE application registry unavailable (kbuildsycoca6)' >&2; exit 1; }
if [ "${1:-}" = --remove ]; then
  validate_kwin_entry "$entry"
  if [ -e "$entry" ]; then
    rm -- "$entry"
  fi
  kbuildsycoca6 --noincremental
  exit 0
fi
bin="${1:-$HOME/.local/bin/pf}"
case "$bin" in /*) ;; *) echo 'Executable path must be absolute' >&2; exit 1;; esac
[ ! -L "$bin" ] || die "KWin registration requires a stable, non-symlink pf executable; install pf at its permanent path"
bin=$(readlink -f -- "$bin")
validate_kwin_executable_path "$bin"
[ -f "$bin" ] && [ -x "$bin" ] && [ "$(basename "$bin")" = pf ] || { echo 'Installed pf executable required' >&2; exit 1; }
"$bin" version >/dev/null
mkdir -p -- "$dir"
validate_kwin_entry "$entry"
tmp=$(mktemp "$dir/.perfuncted.XXXXXXXX")
trap 'rm -f -- "$tmp"' EXIT HUP INT TERM
cat > "$tmp" <<DESKTOP
[Desktop Entry]
Type=Application
Name=Perfuncted
Comment=Owner-authorized desktop automation and screen capture
Exec=$bin
NoDisplay=true
Terminal=true
X-KDE-DBUS-Restricted-Interfaces=org.kde.KWin.ScreenShot2
DESKTOP
chmod 644 "$tmp"
mv -fT -- "$tmp" "$entry"
kbuildsycoca6 --noincremental
printf '%s\n' "Registered $bin for native KWin screenshots." 'Verify with PF_SCREEN_BACKEND=kwin-shot2 pf info; remove with install.sh --remove-kwin.'

)
case ${1:-} in
  --authorize-kwin) shift; register_kwin "$@"; exit $? ;;
  --remove-kwin) [ "$#" -eq 1 ] || die "too many arguments"; register_kwin --remove; exit $? ;;
  -h|--help) usage; exit 0 ;;
  '') ;;
  *) die "unknown argument: $1" ;;
esac

case ${PF_KWIN_CAPTURE:-ask} in yes|no|ask) ;; *) die "PF_KWIN_CAPTURE must be yes, no or ask";; esac
if [ "${PF_KWIN_CAPTURE:-ask}" = yes ]; then
  command -v kbuildsycoca6 >/dev/null || die "KDE application registry unavailable (kbuildsycoca6); no installation attempted"
fi
verify_mode=${PF_VERIFY:-checksum}
case "$verify_mode" in
  checksum) ;;
  attestation) command -v gh >/dev/null 2>&1 || die 'strict attestation verification requires a trusted gh installation' ;;
  *) die 'PF_VERIFY must be checksum or attestation' ;;
esac
[ "$(uname -s)" = Linux ] || die "only Linux releases are available"
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) die "unsupported CPU architecture: $(uname -m) (expected x86_64 or aarch64)" ;;
esac

if [ -n "${PF_INSTALL_DIR:-}" ]; then
  install_dir=$PF_INSTALL_DIR
else
  [ -n "${HOME:-}" ] || die "HOME is required unless PF_INSTALL_DIR is set"
  install_dir=$HOME/.local/bin
fi
case $install_dir in
  /*) ;;
  *) die "PF_INSTALL_DIR must be an absolute path" ;;
esac

# curl and wget both require HTTPS, including redirects.
download() {
  url=$1
  destination=$2
  if command -v curl >/dev/null 2>&1; then
    curl --proto '=https' --proto-redir '=https' --tlsv1.2 \
      --connect-timeout 15 --max-time 120 --retry 2 -fsSL \
      --output "$destination" "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget --https-only --secure-protocol=TLSv1_2 --quiet \
      --output-document="$destination" "$url"
  else
    die "curl or wget is required"
  fi
}

workdir=$(mktemp -d "${TMPDIR:-/tmp}/pf-install.XXXXXXXX") || die "cannot create temporary directory"
staged=''
cleanup() {
  if [ -n "$staged" ]; then rm -f -- "$staged"; fi
  rm -rf -- "$workdir"
}
trap cleanup 0
trap 'exit 1' 1 2 3 15

version=${PF_VERSION:-}
if [ -z "$version" ]; then
  download https://api.github.com/repos/nskaggs/perfuncted/releases/latest "$workdir/release.json" \
    || die "cannot find the latest GitHub release (set PF_VERSION to install a specific release)"
  version=$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$workdir/release.json" | sed -n '1p')
fi
case $version in
  v*) ;;
  *) version=v$version ;;
esac
printf '%s\n' "$version" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' \
  || die "invalid stable release version: $version"

asset=perfuncted_${version#v}_linux_${arch}.tar.gz
release_url=https://github.com/nskaggs/perfuncted/releases/download/$version

download "$release_url/checksums.txt" "$workdir/checksums.txt" \
  || die "cannot download checksums for $version"
download "$release_url/$asset" "$workdir/$asset" \
  || die "cannot download $asset"

expected=$(awk -v file="$asset" '$2 == file {print $1}' "$workdir/checksums.txt")
printf '%s\n' "$expected" | grep -Eq '^[[:xdigit:]]{64}$' \
  || die "missing or invalid SHA-256 checksum for $asset"
if command -v sha256sum >/dev/null 2>&1; then
  actual=$(sha256sum "$workdir/$asset" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
  actual=$(shasum -a 256 "$workdir/$asset" | awk '{print $1}')
else
  die "sha256sum or shasum is required to verify the download"
fi
[ "$actual" = "$expected" ] || die "SHA-256 checksum mismatch for $asset"


# The default HTTPS/checksum path stays compatible with historical releases
# and does not require another CLI. A trusted gh installation can independently
# authenticate the first pf binary; strict mode never falls back to checksums.
case "$verify_mode" in
  attestation)
    download "$release_url/perfuncted-attestation.json" "$workdir/perfuncted-attestation.json" \
      || die "cannot download signed attestation for $version"
    policy=$(printf 'any(.[]; .verificationResult.signature.certificate.sourceRepositoryIdentifier == "1170275346" and .verificationResult.signature.certificate.sourceRepositoryURI == "https://github.com/nskaggs/perfuncted" and .verificationResult.signature.certificate.runnerEnvironment == "github-hosted" and any(.verificationResult.statement.subject[]; .name == "%s" and .digest.sha256 == "%s"))' "$asset" "$actual")
    source=$(gh api --hostname github.com -H 'Accept: application/vnd.github.sha' "repos/nskaggs/perfuncted/commits/$version") \
      || die 'cannot resolve the release source commit'
    printf '%s\n' "$source" | grep -Eq '^[0-9a-f]{40}$' || die 'invalid release source commit'
    verified=$(gh attestation verify "$workdir/$asset" --hostname github.com \
      --repo nskaggs/perfuncted --bundle "$workdir/perfuncted-attestation.json" \
      --cert-identity "https://github.com/nskaggs/perfuncted/.github/workflows/release.yml@refs/tags/$version" \
      --cert-oidc-issuer https://token.actions.githubusercontent.com \
      --source-ref "refs/tags/$version" --source-digest "$source" --deny-self-hosted-runners \
      --predicate-type https://slsa.dev/provenance/v1 --format json --jq "$policy") \
      || die 'signed release attestation verification failed'
    [ "$verified" = true ] || die 'signed release attestation does not match the expected identity and artifact'
    printf '%s\n' 'Verified SHA-256 and signed build provenance.' >&2
    ;;
  checksum)
    printf '%s\n' 'Verified SHA-256 over HTTPS (no signed provenance check; set PF_VERIFY=attestation for strict verification).' >&2
    ;;
esac

# Resolve the standard destination lexically first (including trailing HOME
# slashes), then reject symlinked or untrusted ancestors. Custom destinations
# keep the caller's umask and installation ownership policy.
standard=no
default_dir=''
if [ -n "${HOME:-}" ]; then
  default_dir=$(realpath -ms -- "$HOME/.local/bin") || die 'cannot normalize default destination'
  install_lex=$(realpath -ms -- "$install_dir") || die 'cannot normalize destination'
  if [ "$install_lex" = "$default_dir" ] || [ "$(realpath -m -- "$install_dir")" = "$(realpath -m -- "$default_dir")" ]; then
    standard=yes
    [ "$(realpath -m -- "$install_dir")" = "$default_dir" ] || die 'refusing symlinked default installation directory'
    (umask 022; mkdir -p -- "$default_dir") || die "cannot create $default_dir"
  fi
fi
if [ "$standard" = no ]; then
  mkdir -p -- "$install_dir" || die "cannot create $install_dir"
fi
[ -d "$install_dir" ] && [ -w "$install_dir" ] || die "cannot write to $install_dir"

validate_default_directory() (
  [ "$(readlink -f -- "$install_dir")" = "$default_dir" ] || die 'default installation directory changed or is symlinked'
  uid=$(id -u)
  ancestor="$default_dir"
  while :; do
    [ -d "$ancestor" ] && [ ! -L "$ancestor" ] || die "unsafe installation ancestor $ancestor"
    owner=$(stat -c %u -- "$ancestor") || die "cannot inspect $ancestor"
    mode=$(stat -c %a -- "$ancestor") || die "cannot inspect $ancestor"
    if [ "$ancestor" = "$default_dir" ]; then
      [ "$owner" = "$uid" ] && [ "$((0$mode & 022))" -eq 0 ] || die 'unsafe default installation directory permissions'
    else
      { [ "$owner" = 0 ] || [ "$owner" = "$uid" ]; } || die "unsafe installation ancestor $ancestor"
      { [ "$((0$mode & 022))" -eq 0 ] || [ "$((0$mode & 01000))" -ne 0 ]; } || die "unsafe installation ancestor $ancestor"
    fi
    [ "$ancestor" != / ] || break
    ancestor=$(dirname -- "$ancestor")
  done
)
if [ "$standard" = yes ]; then
  validate_default_directory || exit 1
fi

# Pin the destination for the entire lock/stage/publish transaction. A rename
# of the original directory cannot redirect these operations to another one.
exec 8<"$install_dir" || die 'cannot open installation directory'
pinned_dir="/proc/$$/fd/8"
dir_identity=$(stat -Lc '%d:%i' -- "$pinned_dir") || die 'cannot identify installation directory'
check_destination() {
  [ "$(stat -Lc '%d:%i' -- "$install_dir")" = "$dir_identity" ] || die 'installation directory changed; retry installation'
  if [ "$standard" = yes ]; then
    validate_default_directory || exit 1
  fi
}
check_destination
[ ! -d "$pinned_dir/pf" ] || die "$install_dir/pf is a directory"

# Share the standalone updater's lock, relative to the held directory.
if [ "$standard" = yes ]; then
  command -v flock >/dev/null 2>&1 || die 'flock is required for the default standalone installation'
  update_lock="$pinned_dir/pf.update.lock"
  [ ! -L "$update_lock" ] || die 'refusing symlink update lock'
  if [ ! -e "$update_lock" ]; then
    (umask 077; set -C; : > "$update_lock") 2>/dev/null || :
  fi
  [ ! -L "$update_lock" ] && [ -f "$update_lock" ] \
    && [ "$(stat -c '%u:%h:%a' -- "$update_lock")" = "$(id -u):1:600" ] \
    || die 'unsafe update lock'
  exec 9>>"$update_lock"
  flock -n 9 || die 'another Perfuncted update or installation is running'
  check_destination
  # An implicit latest install must not undo a concurrent upgrade. Explicit
  # PF_VERSION selection remains the supported way to install an older release.
  if [ -z "${PF_VERSION:-}" ] && [ -f "$pinned_dir/pf" ] && [ ! -L "$pinned_dir/pf" ] && [ -x "$pinned_dir/pf" ] \
    && [ "$(stat -c %u -- "$pinned_dir/pf")" = "$(id -u)" ]; then
    current=$(timeout 5 "$pinned_dir/pf" version 2>/dev/null | head -c 512 | sed -n '1s/^pf //p')
    if printf '%s\n' "$current" | grep -Eq '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' \
      && [ "v$current" != "$version" ] \
      && [ "$(printf '%s\n%s\n' "v$current" "$version" | LC_ALL=C sort -V | tail -1)" = "v$current" ]; then
      die "refusing implicit downgrade from v$current to $version; set PF_VERSION explicitly to select an older release"
    fi
  fi
fi

# On KDE, offer the one-time capability grant; unattended installs must opt in.
case ${PF_KWIN_CAPTURE:-ask} in
  yes) kwin_register=yes ;;
  no) kwin_register=no ;;
  ask)
    kwin_register=no
    case ${XDG_CURRENT_DESKTOP:-}:${XDG_SESSION_TYPE:-} in
      *KDE*:wayland)
        if ( : </dev/tty ) 2>/dev/null; then
          printf '%s' 'Authorize Perfuncted for native KWin screen capture? [y/N] ' >/dev/tty
          IFS= read -r answer </dev/tty || answer=no
          case "$answer" in y|Y|yes|YES) kwin_register=yes;; esac
        fi ;;
    esac ;;
  *) die 'PF_KWIN_CAPTURE must be yes, no or ask' ;;
esac
if [ "$kwin_register" = yes ]; then
  command -v kbuildsycoca6 >/dev/null || die "KDE application registry unavailable (kbuildsycoca6); no executable replaced"
  kwin_install_dir=$(readlink -f -- "$install_dir") || die "cannot resolve $install_dir"
  validate_kwin_executable_path "$kwin_install_dir/pf"
fi

# Extract only the executable, not arbitrary paths from the archive. Stage on the
# destination filesystem, then atomically replace the previous installation.
staged=$(mktemp "$pinned_dir/.pf.XXXXXXXX") || die "cannot stage executable"
tar -xOzf "$workdir/$asset" pf > "$staged" || die "archive does not contain pf"
chmod 755 "$staged" || die "cannot make pf executable"
"$staged" version > "$workdir/version.txt" || die "downloaded pf cannot run"
installed_version=$(sed -n '1s/^pf //p' "$workdir/version.txt")
[ "$installed_version" = "${version#v}" ] \
  || die "binary reports version '$installed_version', expected '${version#v}'"
if [ "$kwin_register" = yes ]; then
  kwin_entry=$(kwin_desktop_entry)
  mkdir -p -- "${kwin_entry%/*}" || die 'cannot prepare the KWin desktop entry directory'
  validate_kwin_entry "$kwin_entry"
  [ -w "${kwin_entry%/*}" ] || die 'cannot write to the KWin desktop entry directory'
fi
# Publish to the exact entry even if a directory appeared after validation.
check_destination
mv -fT -- "$staged" "$pinned_dir/pf" || die "cannot install pf"
staged=''

printf 'Installed pf %s to %s/pf\n' "${version#v}" "$install_dir"
if [ "$standard" = yes ] && [ "$(id -u)" != 0 ] \
  && [ "$(printf '%s\n' v2.3.0 "$version" | LC_ALL=C sort -V | tail -1)" = "$version" ]; then
  printf '%s\n' 'To upgrade later, run `pf update`.'
fi
case :${PATH:-}: in
  *:"$install_dir":*) ;;
  *) printf 'Add %s to PATH to run pf directly.\n' "$install_dir" ;;
esac

if [ "$kwin_register" = yes ]; then
  register_kwin "$install_dir/pf"
fi
