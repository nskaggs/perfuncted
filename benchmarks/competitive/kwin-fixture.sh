#!/usr/bin/env bash
# Run the supplied command in a disposable KWin session. Use runlog --scratch.
set -euo pipefail
[[ $# -ge 2 && -d "$1" && -n "${TMPDIR:-}" ]] || {
  echo 'usage: kwin-fixture.sh EXISTING_OUTPUT_DIRECTORY COMMAND [ARGS...]' >&2
  exit 2
}
exec dbus-run-session -- bash -euc '
  scratch=$(mktemp -d "$TMPDIR/kwin.XXXXXX")
  pid=
  pipewire_pid=
  cleanup() {
    if [[ -n "$pid" ]]; then
      kill "$pid" 2>/dev/null || :
      wait "$pid" 2>/dev/null || :
    fi
    if [[ -n "$pipewire_pid" ]]; then
      kill "$pipewire_pid" 2>/dev/null || :
      wait "$pipewire_pid" 2>/dev/null || :
    fi
    rm -rf -- "$scratch"
  }
  trap cleanup EXIT
  export HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/config" XDG_DATA_HOME="$scratch/data" XDG_CACHE_HOME="$scratch/cache" XDG_STATE_HOME="$scratch/state" XDG_RUNTIME_DIR="$scratch/runtime" XDG_CURRENT_DESKTOP=KDE XDG_SESSION_TYPE=wayland WAYLAND_DISPLAY=pf-bench-kwin QT_QPA_PLATFORM=offscreen
  unset DISPLAY XAUTHORITY WAYLAND_SOCKET SESSION_MANAGER
  out=$1
  shift
  mkdir -m 700 "$HOME" "$XDG_RUNTIME_DIR"
  if [[ ${PF_KWIN_BENCH_PIPEWIRE:-0} == 1 ]]; then
    pipewire > "$out/pipewire.log" 2>&1 &
    pipewire_pid=$!
  fi
  kwin_wayland --virtual --no-lockscreen --socket "$WAYLAND_DISPLAY" --width 1024 --height 768 > "$out/kwin.log" 2>&1 &
  pid=$!
  dest=org.kde.KWin
  object=/VirtualDesktopManager
  iface=org.kde.KWin.VirtualDesktopManager
  for i in {1..35}; do
    if [[ -S "$XDG_RUNTIME_DIR/$WAYLAND_DISPLAY" ]] &&
       busctl --user get-property "$dest" "$object" "$iface" current >/dev/null 2>&1; then
      busctl --user call "$dest" "$object" "$iface" createDesktop us 1 "PF Fixture Café"
      busctl --user call "$dest" "$object" "$iface" createDesktop us 2 "PF Fixture 3"
      if [[ $1 == --desktop-matrix ]]; then
        shift
        for workload in inventory switch; do
          args=("$@")
          if [[ $workload == switch ]]; then args+=(switch); fi
          status=0
          "${args[@]}" > "$out/desktop-$workload.log" 2>&1 || status=$?
          printf "%s\n" "$status" > "$out/desktop-$workload.exit"
        done
        exit
      fi
      if [[ $1 == --window-query-matrix ]]; then
        shift
        fixture=$1 runner=$2 candidate=$3 reference=$4 reps=$5
        shift 5
        for workload; do
          case "$workload" in
            active-window|active-title|window-geometry|window-bounds|window-list) ;;
            *) echo "Not a read-only KWin query case: $workload" >&2; exit 2 ;;
          esac
          mkdir -- "$out/$workload"
          status=0
          PF_KWIN_BENCH_WINDOW_CASE="$workload" bash "$fixture" \
            "$out/$workload" "$runner" "$candidate" "$reference" "$reps" \
            > "$out/$workload.log" 2>&1 || status=$?
          printf "%s\n" "$status" > "$out/$workload.exit"
        done
        exit
      fi
      "$@"
      exit
    fi
    [[ -e /proc/$pid ]] || break
    sleep .1
  done
  tail -12 "$out/kwin.log" >&2
  exit 1
' _ "$@"
