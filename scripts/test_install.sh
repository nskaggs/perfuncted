#!/usr/bin/env bash
# Deterministic tests for the POSIX shell installer. No network or host installs.
set -euo pipefail

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
installer="$repo/scripts/install.sh"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/pf-install-test.XXXXXXXX")"
trap 'rm -rf -- "$tmp"' EXIT
export PF_KWIN_CAPTURE=no
mkdir -p "$tmp/bin" "$tmp/mockbin" "$tmp/releases"

cat > "$tmp/mockbin/uname" <<'EOF'
#!/bin/sh
case "$1" in
  -s) printf '%s\n' "${TEST_UNAME_S:-Linux}" ;;
  -m) printf '%s\n' "${TEST_UNAME_M:-x86_64}" ;;
  *) exit 2 ;;
esac
EOF

cat > "$tmp/mockbin/curl" <<'EOF'
#!/bin/sh
out=''
url=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) out=$2; shift 2 ;;
    -*) shift ;;
    *) url=$1; shift ;;
  esac
done
[ -n "$out" ] && [ -n "$url" ] || exit 2
case "$url" in
  https://api.github.com/repos/nskaggs/perfuncted/releases/latest)
    printf '{"tag_name":"%s"}\n' "${TEST_LATEST_VERSION:-v1.3.1}" > "$out"
    ;;
  https://github.com/nskaggs/perfuncted/releases/download/*/checksums.txt)
    [ "${TEST_CURL_FAIL:-}" != checksums ] || exit 22
    cp "$TEST_RELEASE_ROOT/checksums.txt" "$out"
    ;;
  https://github.com/nskaggs/perfuncted/releases/download/*/perfuncted-attestation.json)
    [ "${TEST_CURL_FAIL:-}" != attestation ] || exit 22
    printf '%s\n' 'fixture bundle' > "$out"
    ;;
  https://github.com/nskaggs/perfuncted/releases/download/*/perfuncted_*.tar.gz)
    [ "${TEST_CURL_FAIL:-}" != archive ] || exit 22
    cp "$TEST_RELEASE_ROOT/${url##*/}" "$out"
    ;;
  *) printf 'unexpected installer URL: %s\n' "$url" >&2; exit 2 ;;
esac
EOF

cat > "$tmp/mockbin/gh" <<'MOCK'
#!/bin/sh
case "$1" in
  api)
    [ "${TEST_GH_FAIL:-}" != source ] || exit 1
    printf '%s\n' 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
    ;;
  attestation)
    [ "${TEST_GH_FAIL:-}" != signature ] || exit 1
    [ "$2" = verify ] && [ -f "$3" ] || exit 2
    shift 3
    args="$*"
    case "$args" in *'--source-digest aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'*) ;; *) exit 2;; esac
    case "$args" in *'--cert-identity https://github.com/nskaggs/perfuncted/.github/workflows/release.yml@refs/tags/v1.3.1'*) ;; *) exit 2;; esac
    case "$args" in *'--deny-self-hosted-runners'*) ;; *) exit 2;; esac
    case "$args" in *'1170275346'*'perfuncted_1.3.1_linux_amd64.tar.gz'*) ;; *) exit 2;; esac
    if [ "${TEST_GH_FAIL:-}" = policy ]; then echo false; else echo true; fi
    ;;
  *) exit 2 ;;
esac
MOCK
chmod 755 "$tmp/mockbin/uname" "$tmp/mockbin/curl" "$tmp/mockbin/gh"

make_fixture() {
  local arch fixture_bin archive version=${1:-1.3.1}
  mkdir -p "$tmp/archive"
  : > "$tmp/releases/checksums.txt"
  for arch in amd64 arm64; do
    fixture_bin="$tmp/archive/pf"
    cat > "$fixture_bin" <<EOF
#!/bin/sh
# fixture architecture: $arch
[ "\$1" = version ] || exit 1
if [ -n "\${TEST_PUBLISH_DIRECTORY:-}" ]; then
  mkdir -- "\$TEST_PUBLISH_DIRECTORY" || exit 1
fi
printf 'pf %s\\n' "${TEST_BINARY_VERSION:-$version}"
exit "${TEST_BINARY_EXIT:-0}"
EOF
    chmod 755 "$fixture_bin"
    archive="perfuncted_${version}_linux_${arch}.tar.gz"
    tar -C "$tmp/archive" -czf "$tmp/releases/$archive" pf
    (cd "$tmp/releases" && sha256sum "$archive") >> "$tmp/releases/checksums.txt"
  done
}

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
check_version() {
  local dir=$1
  [ -x "$dir/pf" ] || fail "missing executable $dir/pf"
  [ "$("$dir/pf" version)" = 'pf 1.3.1' ] || fail "incorrect version"
}
run_installer() {
  env PATH="$tmp/mockbin:$PATH" TEST_RELEASE_ROOT="$tmp/releases" \
    PF_INSTALL_DIR="$tmp/bin" "$@" sh "$installer"
}
assert_failure() {
  local description=$1
  shift
  if "$@" >"$tmp/stdout" 2>"$tmp/stderr"; then
    fail "$description unexpectedly succeeded"
  fi
  printf 'PASS: %s\n' "$description"
}

make_fixture

run_installer env PF_VERSION=v1.3.1 >"$tmp/stdout"
check_version "$tmp/bin"
grep -q '# fixture architecture: amd64' "$tmp/bin/pf" || fail "amd64 selection"
printf 'PASS: pinned amd64 installation\n'

run_installer env PF_VERSION=1.3.1 >"$tmp/stdout"
check_version "$tmp/bin"
printf 'PASS: numeric version normalization and reinstall\n'

run_installer env -u PF_VERSION >"$tmp/stdout"
check_version "$tmp/bin"
printf 'PASS: latest stable resolution\n'

run_installer env PF_VERSION=v1.3.1 TEST_UNAME_M=aarch64 >"$tmp/stdout"
grep -q '# fixture architecture: arm64' "$tmp/bin/pf" || fail "arm64 selection"
printf 'PASS: arm64 selection\n'

run_installer env PF_VERSION=v1.3.1 PF_VERIFY=attestation >"$tmp/stdout" 2>"$tmp/stderr"
grep -Fq 'Verified SHA-256 and signed build provenance' "$tmp/stderr" || fail 'missing provenance confirmation'
check_version "$tmp/bin"
cp "$tmp/bin/pf" "$tmp/previous"
assert_failure 'invalid verification mode' run_installer env PF_VERIFY=invalid
assert_failure 'strict missing bundle' run_installer env PF_VERIFY=attestation PF_VERSION=v1.3.1 TEST_CURL_FAIL=attestation
assert_failure 'strict missing source commit' run_installer env PF_VERIFY=attestation PF_VERSION=v1.3.1 TEST_GH_FAIL=source
assert_failure 'strict signature failure' run_installer env PF_VERIFY=attestation PF_VERSION=v1.3.1 TEST_GH_FAIL=signature
assert_failure 'strict identity policy failure' run_installer env PF_VERIFY=attestation PF_VERSION=v1.3.1 TEST_GH_FAIL=policy
cmp -s "$tmp/bin/pf" "$tmp/previous" || fail 'failed attestation changed installed executable'
assert_failure 'unsupported OS' run_installer env PF_VERSION=v1.3.1 TEST_UNAME_S=Darwin
assert_failure 'unsupported architecture' run_installer env PF_VERSION=v1.3.1 TEST_UNAME_M=riscv64
assert_failure 'invalid version' run_installer env PF_VERSION='v1.3.1/../../bad'
assert_failure 'invalid GitHub latest response' run_installer env -u PF_VERSION TEST_LATEST_VERSION=invalid
assert_failure 'failed checksum download' run_installer env PF_VERSION=v1.3.1 TEST_CURL_FAIL=checksums
assert_failure 'failed archive download' run_installer env PF_VERSION=v1.3.1 TEST_CURL_FAIL=archive

printf '\ninvalid-data' >> "$tmp/releases/perfuncted_1.3.1_linux_amd64.tar.gz"
assert_failure 'corrupt archive checksum' run_installer env PF_VERSION=v1.3.1
cmp -s "$tmp/bin/pf" "$tmp/previous" || fail "checksum failure changed installed binary"
printf 'PASS: failed install preserves previous executable\n'

TEST_BINARY_EXIT=7 make_fixture
assert_failure 'version probe exits unsuccessfully after printing the expected version' run_installer env PF_VERSION=v1.3.1
cmp -s "$tmp/bin/pf" "$tmp/previous" || fail "failed version probe replaced executable"

unset TEST_BINARY_VERSION
TEST_BINARY_VERSION=2.0.0 make_fixture
assert_failure 'archive version mismatch' run_installer env PF_VERSION=v1.3.1
cmp -s "$tmp/bin/pf" "$tmp/previous" || fail "version mismatch replaced executable"
printf 'PASS: mismatched binary preserves previous executable\n'

make_fixture
mkdir -p -m 0755 "$tmp/home with spaces"
env PATH="$tmp/mockbin:$PATH" TEST_RELEASE_ROOT="$tmp/releases" \
  HOME="$tmp/home with spaces" PF_VERSION=v1.3.1 sh "$installer" >"$tmp/stdout"
check_version "$tmp/home with spaces/.local/bin"
if grep -Fq 'pf update' "$tmp/stdout"; then fail 'hint on pre-updater release'; fi
make_fixture 2.3.0
run_installer env PF_VERSION=v2.3.0 >"$tmp/stdout"
if grep -Fq 'pf update' "$tmp/stdout"; then fail 'hint on custom path'; fi
env PATH="$tmp/mockbin:$PATH" TEST_RELEASE_ROOT="$tmp/releases" \
  HOME="$tmp/home with spaces" PF_VERSION=v2.3.0 sh "$installer" >"$tmp/stdout"
if [ "$(id -u)" = 0 ]; then
  if grep -Fq 'pf update' "$tmp/stdout"; then fail 'hint on root install'; fi
else
  grep -Fxq 'To upgrade later, run `pf update`.' "$tmp/stdout" || fail 'missing upgrade hint'
fi
make_fixture
printf 'PASS: default user-local installation with spaces in HOME\n'
env PATH="$tmp/mockbin:$PATH" TEST_RELEASE_ROOT="$tmp/releases" \
  HOME="$tmp/home with spaces///" PF_VERSION=v1.3.1 sh "$installer" >"$tmp/stdout"
check_version "$tmp/home with spaces/.local/bin"
printf 'PASS: trailing slashes in HOME\n'
default_home="$tmp/home with spaces"
default_pf="$default_home/.local/bin/pf"
printf '#!/bin/sh\nprintf "pf 2.0.0\\n"\n' > "$default_pf"
assert_failure 'implicit downgrade rejected under installer lock' env -u PF_VERSION PATH="$tmp/mockbin:$PATH" TEST_RELEASE_ROOT="$tmp/releases" HOME="$default_home" sh "$installer"
grep -Fq 'refusing implicit downgrade' "$tmp/stderr" || fail 'missing downgrade diagnostic'
[ "$("$default_pf" version)" = 'pf 2.0.0' ] || fail 'implicit downgrade replaced newer binary'
env PATH="$tmp/mockbin:$PATH" TEST_RELEASE_ROOT="$tmp/releases" HOME="$default_home" PF_VERSION=v1.3.1 sh "$installer" >"$tmp/stdout"
check_version "$default_home/.local/bin"
chmod 0777 "$default_home"
assert_failure 'untrusted writable ancestor' env PATH="$tmp/mockbin:$PATH" TEST_RELEASE_ROOT="$tmp/releases" HOME="$default_home" PF_VERSION=v1.3.1 sh "$installer"
chmod 0755 "$default_home"

# An explicit update and a default-path installer must not replace each
# other's executable. The shared lock remains in place across installations.
default_bin="$tmp/home with spaces/.local/bin"
cp "$default_bin/pf" "$tmp/previous-default"
(
  flock -n 9
  assert_failure 'default installer respects updater lock' env PATH="$tmp/mockbin:$PATH" TEST_RELEASE_ROOT="$tmp/releases" \
    HOME="$tmp/home with spaces" PF_VERSION=v1.3.1 sh "$installer"
  grep -Fq 'another Perfuncted update or installation is running' "$tmp/stderr" || fail "missing lock diagnostic"
) 9>>"$default_bin/pf.update.lock"
cmp -s "$default_bin/pf" "$tmp/previous-default" || fail "locked installer replaced executable"
mv "$default_bin/pf.update.lock" "$default_bin/saved-lock"
ln -s "$default_bin/saved-lock" "$default_bin/pf.update.lock"
assert_failure 'default installer refuses symlink lock' env PATH="$tmp/mockbin:$PATH" TEST_RELEASE_ROOT="$tmp/releases" \
  HOME="$tmp/home with spaces" PF_VERSION=v1.3.1 sh "$installer"
rm "$default_bin/pf.update.lock"
mv "$default_bin/saved-lock" "$default_bin/pf.update.lock"

assert_failure 'relative installation path' run_installer env PF_VERSION=v1.3.1 PF_INSTALL_DIR=relative
mkdir -p "$tmp/is-a-dir/pf"
assert_failure 'existing directory named pf' run_installer env PF_VERSION=v1.3.1 PF_INSTALL_DIR="$tmp/is-a-dir"

publish_dir="$tmp/publish-race"
assert_failure 'directory created during version probe prevents publication' \
  run_installer env PF_VERSION=v1.3.1 PF_INSTALL_DIR="$publish_dir" TEST_PUBLISH_DIRECTORY="$publish_dir/pf"
[ -d "$publish_dir/pf" ] || fail "installer removed competing directory"
[ -z "$(find "$publish_dir" -type f -print -quit)" ] || fail "failed publication left a staged executable"

[ "$(sh "$installer" --help | grep -c 'PF_VERSION')" -eq 1 ] || fail "help output"
printf 'PASS: installer help\n'

if [ "${PF_TEST_REAL_RELEASE:-0}" = 1 ]; then
  live="$tmp/live"
  PF_VERSION=v1.3.1 PF_INSTALL_DIR="$live" sh "$installer"
  [ "$("$live/pf" version | head -n1)" = 'pf 1.3.1' ] || fail "published binary version"
  printf 'PASS: genuine v1.3.1 published release installation\n'
fi


cat > "$tmp/mockbin/kbuildsycoca6" <<'MOCK'
#!/bin/sh
[ "$1" = --noincremental ]
MOCK
chmod 755 "$tmp/mockbin/kbuildsycoca6"
export XDG_DATA_HOME="$tmp/kde-data"
kwin_unsupported_dir="$tmp/home with spaces/.local/bin"
printf '%s\n' 'previous installation' > "$kwin_unsupported_dir/pf"
cp "$kwin_unsupported_dir/pf" "$tmp/previous-kwin-bin"
assert_failure 'KWin opt-in rejects unsupported destination' run_installer env PF_VERSION=v1.3.1 PF_KWIN_CAPTURE=yes PF_INSTALL_DIR="$kwin_unsupported_dir"
grep -Fq 'Unsupported characters in executable path' "$tmp/stderr" || fail "missing KWin destination error"
cmp -s "$kwin_unsupported_dir/pf" "$tmp/previous-kwin-bin" || fail "failed KWin opt-in replaced executable"
test ! -e "$XDG_DATA_HOME/applications/io.github.nskaggs.perfuncted.desktop" || fail "failed KWin opt-in left authorization"

kwin_foreign_data="$tmp/kde-foreign"
kwin_foreign_bin="$tmp/foreign-bin"
mkdir -p "$kwin_foreign_data/applications" "$kwin_foreign_bin"
kwin_foreign_entry="$kwin_foreign_data/applications/io.github.nskaggs.perfuncted.desktop"
printf '%s\n' 'Name=Another application' >"$kwin_foreign_entry"
cp "$kwin_foreign_entry" "$tmp/previous-foreign-desktop"
cp "$tmp/previous-kwin-bin" "$kwin_foreign_bin/pf"
assert_failure 'KWin opt-in refuses a foreign desktop entry before upgrading' \
  run_installer env PF_VERSION=v1.3.1 PF_KWIN_CAPTURE=yes PF_INSTALL_DIR="$kwin_foreign_bin" XDG_DATA_HOME="$kwin_foreign_data"
cmp -s "$kwin_foreign_entry" "$tmp/previous-foreign-desktop" || fail "failed KWin opt-in changed foreign desktop entry"
cmp -s "$kwin_foreign_bin/pf" "$tmp/previous-kwin-bin" || fail "failed KWin opt-in replaced executable"

run_installer env PF_VERSION=v1.3.1 PF_KWIN_CAPTURE=yes >"$tmp/stdout"
entry="$XDG_DATA_HOME/applications/io.github.nskaggs.perfuncted.desktop"
grep -Fxq "Exec=$tmp/bin/pf" "$entry" || fail "KWin registration executable"
grep -Fxq 'X-KDE-DBUS-Restricted-Interfaces=org.kde.KWin.ScreenShot2' "$entry" || fail "KWin interface declaration"
run_installer env PF_VERSION=v1.3.1 PF_KWIN_CAPTURE=no >"$tmp/stdout"
test -f "$entry" || fail "same-path upgrade removed authorization"
env PATH="$tmp/mockbin:$PATH" sh "$installer" --remove-kwin
test ! -e "$entry" || fail "registration revocation"
env PATH="$tmp/mockbin:$PATH" sh "$installer" --authorize-kwin "$tmp/bin/pf"
test -f "$entry" || fail "existing binary registration"
mkdir -p "$tmp/link-bin"
ln -s "$tmp/bin/pf" "$tmp/link-bin/pf"
cp "$entry" "$tmp/previous-desktop"
assert_failure "symlinked KWin executable rejected" env PATH="$tmp/mockbin:$PATH" sh "$installer" --authorize-kwin "$tmp/link-bin/pf"
cmp -s "$entry" "$tmp/previous-desktop" || fail "symlink failure changed registration"
printf 'PASS: native KWin one-time registration and revocation\n'

printf 'Installer tests passed.\n'
