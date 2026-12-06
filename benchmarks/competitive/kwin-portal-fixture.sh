#!/usr/bin/env bash
# Start the screenshot portal on the fixture's private session bus.
set -euo pipefail
[[ $# -ge 2 && -d "$1" ]] || { echo 'usage: kwin-portal-fixture.sh OUT COMMAND [ARGS...]' >&2; exit 2; }
out=$1
shift
export QT_QPA_PLATFORM=wayland NO_AT_BRIDGE=1
dbus-update-activation-environment HOME XDG_CONFIG_HOME XDG_CACHE_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_RUNTIME_DIR XDG_CURRENT_DESKTOP XDG_SESSION_TYPE WAYLAND_DISPLAY QT_QPA_PLATFORM NO_AT_BRIDGE
/usr/libexec/xdg-desktop-portal --verbose >"$out/portal.log" 2>&1 &
portal=$!
cleanup() {
    kill "$portal" 2>/dev/null || :
    wait "$portal" 2>/dev/null || :
}
trap cleanup EXIT
for i in {1..25}; do
    if owner=$(busctl --user --json=short call org.freedesktop.DBus /org/freedesktop/DBus org.freedesktop.DBus GetNameOwner s org.freedesktop.portal.Desktop 2>/dev/null) &&
       owner=$(jq -er 'select(.type == "s") | .data[0]' <<<"$owner") &&
       busctl --user --timeout=.5s get-property "$owner" /org/freedesktop/portal/desktop org.freedesktop.portal.Screenshot version >"$out/portal-version.txt" 2>"$out/portal-probe.err"; then
        "$@"
        exit
    fi
    kill -0 "$portal" 2>/dev/null || break
    sleep .1
done
tail -15 "$out/portal.log" >&2
exit 1
