#!/usr/bin/env bash
# Real KDE Wayland native CLI acceptance using a private KWin compositor.
set -euo pipefail
if [[ "$(printenv PF_KDE_PRIVATE_SESSION || echo 0)" != 1 ]]; then
  exec dbus-run-session -- env PF_KDE_PRIVATE_SESSION=1 "$0"
fi
PF_BIN=$PF_KDE_CLI_BINARY
[[ "$PF_BIN" = /* && -x "$PF_BIN" ]] || { echo "PF_KDE_CLI_BINARY needs an executable absolute path" >&2; exit 2; }
for tool in kwin_wayland foot python3 busctl; do command -v "$tool" >/dev/null || exit 2; done
workdir=$(mktemp -d /var/tmp/pf-kde-e2e.XXXXXX)
runtime=$(mktemp -d /tmp/pf-kde.XXXXXX)
chmod 700 "$runtime"
kwin_pid=""
foot_pid=""
cover_pid=""
cleanup() {
  rc=$?
  if ((rc != 0)); then
    echo "KDE acceptance failed, rc=$rc" >&2
    tail -25 "$workdir/kwin.log" >&2 || :
    tail -15 "$workdir/foot.log" >&2 || :
    [[ ! -f "$workdir/cover.log" ]] || tail -15 "$workdir/cover.log" >&2
    cat "$workdir/error" >&2 || :
  fi
  if [[ -n "$cover_pid" ]]; then kill "$cover_pid" 2>/dev/null || :; wait "$cover_pid" 2>/dev/null || :; fi
  if [[ -n "$foot_pid" ]]; then kill "$foot_pid" 2>/dev/null || :; wait "$foot_pid" 2>/dev/null || :; fi
  if [[ -n "$kwin_pid" ]]; then kill "$kwin_pid" 2>/dev/null || :; wait "$kwin_pid" 2>/dev/null || :; fi
  rm -rf -- "$workdir" "$runtime"
}
trap cleanup EXIT

export XDG_RUNTIME_DIR="$runtime" XDG_CURRENT_DESKTOP=KDE XDG_SESSION_TYPE=wayland
export WAYLAND_DISPLAY=wayland-pf-acceptance
export XDG_CONFIG_HOME="$workdir/config" XDG_DATA_HOME="$workdir/data" XDG_CACHE_HOME="$workdir/cache"
mkdir -p "$XDG_CONFIG_HOME" "$XDG_DATA_HOME" "$XDG_CACHE_HOME"
unset DISPLAY XAUTHORITY
if [[ "${PF_KDE_CAPTURE_ACCEPTANCE:-0}" == 1 ]]; then
  command -v kbuildsycoca6 >/dev/null
  python3 -c 'from PIL import Image'
  # A minimal headless KWin installation may not provide applications.menu.
  # KApplicationTrader resolves restricted interfaces through the service
  # registry, so give this private desktop a deterministic application menu.
  export XDG_MENU_PREFIX=pf-
  mkdir -p "$XDG_CONFIG_HOME/menus"
  cat > "$XDG_CONFIG_HOME/menus/pf-applications.menu" <<'MENU'
<!DOCTYPE Menu PUBLIC "-//freedesktop//DTD Menu 1.0//EN"
  "http://www.freedesktop.org/standards/menu-spec/1.0/menu.dtd">
<Menu>
  <Name>Applications</Name>
  <DefaultAppDirs/>
  <Include><Filename>io.github.nskaggs.perfuncted.desktop</Filename></Include>
</Menu>
MENU
  # Authorize only the test executable inside the disposable application
  # registry. The binary must be named pf, just like the installed CLI.
  scripts/install.sh --authorize-kwin "$PF_BIN"
  cp "$PF_BIN" "$workdir/unregistered-pf"
fi
QT_QPA_PLATFORM=offscreen kwin_wayland --virtual --no-lockscreen --socket "$WAYLAND_DISPLAY" --width 1024 --height 768 --output-count "${PF_KDE_TEST_OUTPUTS:-1}" > "$workdir/kwin.log" 2>&1 &
kwin_pid=$!
for _ in $(seq 1 100); do
  test -S "$runtime/$WAYLAND_DISPLAY" && break
  kill -0 "$kwin_pid" 2>/dev/null || exit 3
  sleep .15
done
test -S "$runtime/$WAYLAND_DISPLAY"
foot --app-id=pf-kde-acceptance --title=pf-kde-acceptance -e sh -c 'sleep 90' > "$workdir/foot.log" 2>&1 &
foot_pid=$!

state() { "$PF_BIN" window list --json > "$workdir/windows.json" 2> "$workdir/error"; }
expect_state() {
  local key=$1 want=$2
  for _ in $(seq 1 60); do
    if state && python3 -c '
import json,sys
rows=json.load(open(sys.argv[1]))
matches=[w for w in rows if w["Title"]=="pf-kde-acceptance"]
expected={"true":True,"false":False}.get(sys.argv[3],sys.argv[3])
assert len(matches)==1 and matches[0].get(sys.argv[2])==expected
' "$workdir/windows.json" "$key" "$want" 2>/dev/null; then return; fi
    sleep .15
  done
  echo "Window never attained $key=$want" >&2
  cat "$workdir/windows.json" >&2 || :
  exit 1
}

expect_state Title pf-kde-acceptance
if [[ "${PF_KDE_CAPTURE_ACCEPTANCE:-0}" == 1 ]]; then
  if PF_SCREEN_BACKEND=kwin-shot2 "$workdir/unregistered-pf" screenshot --window pf-kde-acceptance --background \
      --out "$workdir/unauthorized.png" 2> "$workdir/error"; then
    echo "Unregistered binary captured a restricted KWin frame" >&2
    exit 1
  fi
  grep -qi 'NoAuthorized\|authorized\|permission' "$workdir/error"
  test ! -e "$workdir/unauthorized.png"
  echo "PASS: unregistered binary refused without publishing pixels"
fi
"$PF_BIN" info --json > "$workdir/info.json"
python3 -c '
import json,sys
r=json.load(open(sys.argv[1]))
assert "KDE" in r["compositor"] and "Wayland" in r["compositor"]
assert r["capabilities"]["windows"]["supported"]
' "$workdir/info.json"
if [[ "${PF_KDE_CAPTURE_ACCEPTANCE:-0}" == 1 ]]; then
  PF_SCREEN_BACKEND=kwin-shot2 "$PF_BIN" info --json > "$workdir/kwin-info.json"
  python3 -c 'import json,sys;s=json.load(open(sys.argv[1]))["capabilities"]["screen"];assert s["supported"] and "background-capture" in s["operations"], s' "$workdir/kwin-info.json"
fi
echo "PASS: genuine KDE Wayland window discovery and capabilities"

"$PF_BIN" window minimize --window pf-kde-acceptance
expect_state Minimized true
"$PF_BIN" window activate --window pf-kde-acceptance --verify --verify-timeout 5s
expect_state Active true
expect_state Minimized false
echo "PASS: true minimize, restore and verified focus"

"$PF_BIN" window keep-below --window pf-kde-acceptance on
expect_state KeepBelow true
"$PF_BIN" window keep-below --window pf-kde-acceptance off
expect_state KeepBelow false
"$PF_BIN" window keep-above --window pf-kde-acceptance on
expect_state KeepAbove true
"$PF_BIN" window keep-above --window pf-kde-acceptance off
expect_state KeepAbove false
"$PF_BIN" window fullscreen --window pf-kde-acceptance
expect_state Fullscreen true
"$PF_BIN" window unfullscreen --window pf-kde-acceptance
expect_state Fullscreen false
echo "PASS: keep-above/below, fullscreen and unfullscreen"

if python3 -c 'import json,sys;w=json.load(open(sys.argv[1]))[0];assert not w["Shadeable"]' "$workdir/windows.json"; then
  if "$PF_BIN" window shade --window pf-kde-acceptance on > "$workdir/shade-out" 2> "$workdir/shade-err"; then
    echo "Disallowed native Wayland shading falsely succeeded" >&2; exit 1
  fi
  grep -q 'not shadeable' "$workdir/shade-err"
else
  "$PF_BIN" window shade --window pf-kde-acceptance on
  expect_state Shaded true
  "$PF_BIN" window shade --window pf-kde-acceptance off
  expect_state Shaded false
fi
echo "PASS: shadeability correctly enforced"

# Demonstrate native custom tiling and undo against the real compositor. A
# geometry-only emulation must never count as a successful tile assignment.
"$PF_BIN" window tile --window pf-kde-acceptance --x 256 --y 256
expect_state Tiled true
"$PF_BIN" window float --window pf-kde-acceptance
expect_state Tiled false
echo "PASS: real KWin custom tile assignment and floating restore"

"$PF_BIN" desktop list --json > "$workdir/desktops.json"
busctl --user call org.kde.KWin /VirtualDesktopManager org.kde.KWin.VirtualDesktopManager createDesktop us 1 "PF Acceptance"
"$PF_BIN" desktop list --json > "$workdir/desktops.json"
new_id=$(python3 -c 'import json,sys;d=json.load(open(sys.argv[1]));ids=[x["id"] for x in d if x["name"]=="PF Acceptance"];assert len(ids)==1;print(ids[0])' "$workdir/desktops.json")
"$PF_BIN" window set-desktop --window pf-kde-acceptance "$new_id"
expect_state DesktopIDs "$new_id"
"$PF_BIN" desktop switch "$new_id"
"$PF_BIN" desktop list --json > "$workdir/desktops.json"
python3 -c 'import json,sys;d=json.load(open(sys.argv[1]));assert any(x["id"]==sys.argv[2] and x["current"] for x in d)' "$workdir/desktops.json" "$new_id"
"$PF_BIN" window activate --window pf-kde-acceptance --verify --verify-timeout 5s
echo "PASS: virtual desktop creation, assignment, switch and focus"

# Invalid desktop IDs must fail without changing the current desktop or the
# assigned desktop of the real window.
bad_id=perfuncted-nonexistent-desktop-uuid
if "$PF_BIN" desktop switch "$bad_id" > "$workdir/bad-switch" 2> "$workdir/bad-switch-err"; then
  echo "Unknown desktop falsely accepted" >&2; exit 1
fi
if "$PF_BIN" window set-desktop --window pf-kde-acceptance "$bad_id" > "$workdir/bad-assign" 2> "$workdir/bad-assign-err"; then
  echo "Window moved to unknown desktop" >&2; exit 1
fi
expect_state DesktopIDs "$new_id"
"$PF_BIN" desktop list --json > "$workdir/desktops.json"
python3 -c 'import json,sys;d=json.load(open(sys.argv[1]));assert any(x["id"]==sys.argv[2] and x["current"] for x in d)' "$workdir/desktops.json" "$new_id"
echo "PASS: invalid desktop IDs cannot alter window placement or active desktop"

cursor=$("$PF_BIN" cursor --compositor)
[[ "$cursor" =~ ^-?[0-9]+,-?[0-9]+$ ]] || exit 1
if python3 -c 'import json,sys;r=json.load(open(sys.argv[1]));assert r["capabilities"]["input"]["supported"]' "$workdir/info.json" 2>/dev/null; then
  input_cursor=$("$PF_BIN" cursor)
  [[ "$cursor" == "$input_cursor" ]] || { echo "KWin cursor vs cursor mismatch" >&2; exit 1; }
  if "$PF_BIN" move --dx 6 --dy 4 > "$workdir/move-out" 2> "$workdir/move-err"; then
    [[ "$cursor" != "$("$PF_BIN" cursor --compositor)" ]] || { echo "Unverified pointer motion falsely succeeded" >&2; exit 1; }
  fi
fi
echo "PASS: compositor-backed cursor reading and verified-only relative input"

if [[ "${PF_KDE_CAPTURE_ACCEPTANCE:-0}" == 1 ]]; then
  # Foot renamed its colors section in newer versions.
  colors_section=colors
  if foot --check-config -o colors-dark.background=303090 >/dev/null 2>&1; then
    colors_section=colors-dark
  fi
  # Both fixtures are native Wayland terminals. Use solid, distinct fills
  # and an empty shell command to ensure no application output changes.
  kill "$foot_pid"
  wait "$foot_pid" || :
  foot --app-id=pf-capture-target --title=pf-kde-acceptance --fullscreen \
    -o csd.preferred=server -o "$colors_section.background=303090" -o cursor.style=underline -e sleep 90 > "$workdir/foot.log" 2>&1 &
  foot_pid=$!
  expect_state Fullscreen true
  expect_state Active true
  target=$(
    python3 -c 'import json,sys; print(next(w["NativeID"] for w in json.load(open(sys.argv[1])) if w["Active"]))' "$workdir/windows.json"
  )
  screen_grab() {
    PF_SCREEN_BACKEND=kwin-shot2 "$PF_BIN" screenshot --id "$target" "$@" 2> "$workdir/error"
  }
  screen_grab --background --out "$workdir/uncovered.png"
  foot --app-id=pf-capture-cover --title=pf-capture-cover --fullscreen \
    -o "$colors_section.background=903030" -o cursor.style=underline -e sleep 90 > "$workdir/cover.log" 2>&1 &
  cover_pid=$!
  expect_state Active false
  cp "$workdir/windows.json" "$workdir/before.json"
  cursor=$("$PF_BIN" cursor --compositor)
  screen_grab --out "$workdir/desktop.png"
  screen_grab --background --out "$workdir/covered.png" --metadata "$workdir/covered.json"
  state
  [[ "$cursor" == "$("$PF_BIN" cursor --compositor)" ]]
  screen_grab --out "$workdir/desktop-after.png"
  python3 - "$workdir" "$target" <<'PYTEST'
import json, pathlib, sys
from PIL import Image

d = pathlib.Path(sys.argv[1])
metadata = json.loads((d / "covered.json").read_text())
assert metadata["window_id"] == sys.argv[2], metadata
assert metadata["mode"] == "background-kwin-frame", metadata
assert metadata["state"] == "unknown" and "input_mapping" not in metadata, metadata
assert metadata["geometry_source"] == "kwin-logical-frame-geometry", metadata
assert metadata["pixel_scale_x"] == metadata["pixel_scale_y"] == 1, metadata
with Image.open(d / "uncovered.png") as uncovered, Image.open(d / "covered.png") as covered, Image.open(d / "desktop.png") as desktop:
    assert uncovered.size == covered.size == desktop.size
    center = tuple(v // 2 for v in covered.size)
    assert covered.convert("RGB").getpixel(center) == (48, 48, 144)
    assert desktop.convert("RGB").getpixel(center) == (144, 48, 48)
    # Foot redraws its own text caret when focus changes. Compare the
    # rest of the frame and independently observe the topmost desktop.
    region = (0, 32, covered.width, covered.height)
    assert uncovered.convert("RGB").crop(region).tobytes() == covered.convert("RGB").crop(region).tobytes()
    with Image.open(d / "desktop-after.png") as after:
        assert desktop.crop(region).tobytes() == after.crop(region).tobytes()

def observed_state(path):
    return sorted((w["NativeID"], w["Active"], w["Fullscreen"], w["DesktopIDs"],
                   w["X"], w["Y"], w["W"], w["H"]) for w in json.loads(path.read_text()))

assert observed_state(d / "before.json") == observed_state(d / "windows.json")
PYTEST
  echo "PASS: fully occluded KWin target pixels and provenance with unchanged focus, cursor, and window state"

  "$PF_BIN" window unfullscreen --window pf-kde-acceptance
  expect_state Fullscreen false
  expect_state Active false
  screen_grab --background --out "$workdir/decorated.png" --metadata "$workdir/decorated.json"
  python3 - "$workdir" "$target" <<'PYTEST'
import json, pathlib, sys
from PIL import Image

d = pathlib.Path(sys.argv[1])
metadata = json.loads((d / "decorated.json").read_text())
w = next(w for w in json.loads((d / "windows.json").read_text()) if w["NativeID"] == sys.argv[2])
rect = metadata["screen_rect"]
assert rect == {"Min": {"X": w["X"], "Y": w["Y"]},
                "Max": {"X": w["X"] + w["W"], "Y": w["Y"] + w["H"]}}, metadata
with Image.open(d / "decorated.png") as frame:
    assert frame.size == (w["W"], w["H"])
    pixels = frame.convert("RGB")
    assert pixels.getpixel((frame.width // 2, frame.height // 2)) == (48, 48, 144)
    assert pixels.getpixel((frame.width // 2, 8)) != (48, 48, 144)
PYTEST
  echo "PASS: covered decorated target maps to its full KWin frame"

  "$PF_BIN" window minimize --window pf-kde-acceptance
  expect_state Minimized true
  if screen_grab --background --out "$workdir/minimized.png"; then
    echo "Background capture of minimized window falsely succeeded" >&2
    exit 1
  fi
  grep -qi 'minimized' "$workdir/error"
  test ! -e "$workdir/minimized.png"
  echo "PASS: minimized target refused without publishing pixels"
fi

echo "KDE WAYLAND ACCEPTANCE PASSED"
