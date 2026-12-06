#!/usr/bin/env python3
"""Prepare an isolated, focused Sway run from the archived replay."""

from pathlib import Path
import sys


def replace(text, old, new):
    if text.count(old) != 1:
        raise ValueError(f"Unexpected archived Sway fixture: {old!r}")
    return text.replace(old, new)


directory = Path(sys.argv[1])
repetitions, *cases = sys.argv[2:]
case = cases[0]
pointer_case = case in ("move pointer", "move + click")
keyboard_cases = ("single key", "literal text 35 chars")
keyboard_case = any(name in keyboard_cases for name in cases)
focus_case = case.startswith("window activate-id")
focus_background = 23 if case == "window activate-id 25 clients" else 0
close_case = case == "window close-id"
x11_resolution_case = case == "screen resolution 2 Xwayland displays"
xrandr_case = case == "output list 2 Xwayland displays" or x11_resolution_case
clipboard_write = case.startswith("clipboard set")
replace_during_paste = case == "clipboard set large and replace during paste"
title_case = case in ("active window title", "active window title 25 clients")
geometry_case = case == "window geometry 25 clients"
multi_window = geometry_case or case in ("window list 25 clients", "active window title 25 clients")
fixture = directory / "fixture-reset.py"
source = replace(
    fixture.read_text(), "w.show_all(); e.grab_focus();",
    "Gtk.Settings.get_default().set_property('gtk-cursor-blink', False)\nw.show_all(); e.grab_focus();",
)
if pointer_case:
    source = replace(source, "import gi, os, json", "import gi, os, json, time")
    source = replace(source, "json.dumps(a)", "json.dumps((*a, time.perf_counter_ns()))")
    source = replace(
        source, "w.show_all(); e.grab_focus();",
        "w.show_all(); area.get_window().set_event_compression(False); e.grab_focus();",
    )
    source = replace(
        source,
        "out('down',x.button)",
        "out('down',x.button,round(x.x_root),round(x.y_root)) if x.type == Gdk.EventType.BUTTON_PRESS else None",
    )
    source = replace(source, "out('up',x.button)",
                     "out('up',x.button,round(x.x_root),round(x.y_root))")
if keyboard_case:
    source = replace(source, "import gi, os, json", "import gi, os, json, time")
    source = replace(source, "out('text',w.get_text())",
                     "out('text',w.get_text(),time.perf_counter_ns())")
if multi_window or focus_background:
    background_count = focus_background or 24
    source = replace(
        source, "w.show_all(); e.grab_focus(); Gtk.main()",
        f"""background_clients = []
for index in range({background_count}):
    window = Gtk.Window(title=f'PF Background Client {{index:02d}}')
    window.set_default_size(160, 96)
    window.show_all()
    background_clients.append(window)
w.show_all(); e.grab_focus(); Gtk.main()""",
    )
if focus_case:
    source = replace(
        source, "w.show_all(); e.grab_focus(); Gtk.main()",
        """decoy = Gtk.Window(title='PF Focus Decoy')
decoy.set_default_size(200, 120)
decoy.show_all()
w.show_all(); e.grab_focus(); Gtk.main()""",
    )
fixture.write_text(source)

script = directory / "sway-final.py"
source = "import hashlib, resource\n" + script.read_text()
if keyboard_case:
    source = replace(
        source, "        for i in range(reps+1):",
        """        dropped_peers = set()
        stop_unrankable_peer = (
            name in ('single key', 'literal text 35 chars') and
            os.environ.get('PF_SWAY_BENCH_STOP_UNRANKABLE_KEYBOARD_PEERS') == 'true'
        )
        for i in range(reps+1):""",
    )
    source = replace(
        source, "            for tool in order:",
        """            for tool in order:
                # Keep shuffling the complete order so surviving arms retain
                # their original relative order and iteration identities.
                if tool in dropped_peers:
                    continue""",
    )
    source = replace(
        source,
        "    def reset_text():\n"
        "        before=len(ev()); pathlib.Path(str(logfile)+'.reset').touch()\n"
        "        wait_for(lambda: any(a[0]=='reset' for a in ev()[before:]),1)",
        """    def keyboard_events_after(offset):
        with logfile.open('rb') as events:
            events.seek(offset)
            return [json.loads(line) for line in events if line.startswith(b'[')]

    def verify_text(before, expected):
        def matched():
            latest = next((event for event in reversed(keyboard_events_after(before)) if event[0] == 'text'), None)
            if latest is not None and latest[1] == expected:
                return latest[2]
        return wait_for(matched, 1)

    def reset_text():
        before = logfile.stat().st_size
        pathlib.Path(str(logfile)+'.reset').touch()
        wait_for(lambda: any(event[0] == 'reset' for event in keyboard_events_after(before)), 1)""",
    )
    source = replace(source, "verify=lambda b:wait_for(lambda:textnow()==payload,1)",
                     "verify=lambda b:verify_text(b, payload)")
    source = replace(source, "verify=lambda b:wait_for(lambda:textnow()=='a',1)",
                     "verify=lambda b:verify_text(b, 'a')")
screen_size = (3840, 2160) if case == "full PNG 3840x2160" else (1280, 720)
if close_case:
    (directory / 'close-app.py').write_text('''import gi, time
gi.require_version('Gtk', '3.0')
from gi.repository import Gtk

def close_event(_window, _event):
    print(time.perf_counter_ns(), flush=True)
    return False

window = Gtk.Window(title='PF Close Target')
window.set_default_size(260, 180)
window.connect('delete-event', close_event)
window.connect('destroy', Gtk.main_quit)
window.show_all()
Gtk.main()
''')
    source = replace(
        source, "    rng=random.Random(42)",
        """    close_iteration = 0
    close_app = close_log = close_id = None

    def close_targets():
        pending = [json.loads(checked(sw('-t', 'get_tree', '-r'), env))]
        matches = []
        while pending:
            node = pending.pop()
            pending.extend(node['nodes'] + node['floating_nodes'])
            if node['name'] == 'PF Close Target' and node.get('pid'):
                matches.append((node['id'], node['pid']))
        return matches

    def prepare_close():
        nonlocal close_iteration, close_app, close_log, close_id
        if close_app is not None and close_app.poll() is None:
            close_app.terminate()
            close_app.wait(timeout=2)
        wait_for(lambda: not close_targets(), 2)
        close_iteration += 1
        close_log = f'close-app-{close_iteration:03d}.log'
        close_app = spawn(['python3', str(d/'close-app.py')], env, close_log)
        targets = wait_for(close_targets, 2)
        assert len(targets) == 1 and targets[0][1] == close_app.pid, targets
        close_id = str(targets[0][0])

    def verify_close(_):
        assert close_app.wait(timeout=2) == 0, 'GTK close failed'
        wait_for(lambda: not close_targets(), 2)
        events = (d/close_log).read_text().splitlines()
        assert len(events) == 1 and events[0].isdigit(), events
        return int(events[0])

    add('window close-id', {'pf': p('window', 'close-id', '{close_id}', '--verify'),
                            'swaymsg': sw('-r', '[con_id={close_id}] kill')},
        prep=prepare_close, verify=verify_close)

    rng=random.Random(42)""",
    )
if focus_case:
    source = "import queue, socket, threading\n" + source
    source = replace(
        source, "    rng=random.Random(42)",
        f"    focus_background = {focus_background}\n" + """    def focus_windows():
        pending = [json.loads(checked(sw('-t', 'get_tree', '-r'), env))]
        found = {}
        backgrounds = set()
        background_titles = {f'PF Background Client {i:02d}' for i in range(focus_background)}
        while pending:
            node = pending.pop()
            pending.extend(node['nodes'] + node['floating_nodes'])
            if node['name'] in ('PF Benchmark Fixture', 'PF Focus Decoy'):
                assert node['name'] not in found, 'duplicate focus fixture title'
                found[node['name']] = node['id'], node['focused']
            elif node['name'] in background_titles:
                assert not node['focused'], 'background window unexpectedly focused'
                backgrounds.add(node['name'])
        assert backgrounds == background_titles, 'background inventory differs'
        return found

    titles = ('PF Benchmark Fixture', 'PF Focus Decoy')
    def both_windows():
        rows = focus_windows()
        return rows if rows.keys() == set(titles) else None

    windows = wait_for(both_windows)
    target, decoy = (windows[title][0] for title in titles)
    focus_log = (d/'focus-events.jsonl').open('w', buffering=1)
    files.append(focus_log)
    subscription = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    files.append(subscription)
    subscription.connect(env['SWAYSOCK'])
    payload = b'["window"]'
    subscription.sendall(struct.pack('<6sII', b'i3-ipc', len(payload), 2) + payload)
    reported_focus = queue.Queue()

    def watch_focus():
        with subscription.makefile('rb') as stream:
            while header := stream.read(14):
                magic, size, kind = struct.unpack('<6sII', header)
                assert magic == b'i3-ipc' and size <= 4 * 1024 * 1024
                raw = stream.read(size)
                received = time.perf_counter_ns()
                assert len(raw) == size
                event = json.loads(raw)
                focus_log.write(json.dumps({'received_ns': received, 'event': event}) + '\\n')
                if kind == 2 or event.get('change') == 'focus':
                    reported_focus.put((received, event))

    threading.Thread(target=watch_focus, daemon=True).start()
    assert reported_focus.get(timeout=2)[1] == {'success': True}

    def reset_focus():
        initial = target if already_focused else decoy
        reply = json.loads(checked(sw('-r', f'[con_id={initial}] focus'), env))
        assert reply == [{'success': True}], reply
        expected = {titles[0]: (target, already_focused), titles[1]: (decoy, not already_focused)}
        assert focus_windows() == expected
        return expected

    def verify_focus(_):
        observed = None
        if not already_focused:
            while True:
                observed, event = reported_focus.get(timeout=1)
                if event['container']['id'] == target:
                    break
        assert focus_windows() == {titles[0]: (target, True), titles[1]: (decoy, False)}
        return observed

    # Run focus changes first so no already-focused setup event can precede
    # a measured focus change in the observer's queue.
    for focus_name in FOCUS_CASES:
        add(focus_name, {'pf': p('window', 'activate-id', '{focus_id}'),
                         'swaymsg': sw('-r', f'[con_id={target}] focus')},
            prep=reset_focus, verify=verify_focus)

    rng=random.Random(42)""".replace("FOCUS_CASES", repr(sorted(cases))),
    )
if multi_window:
    list_case = """
    add('window list 25 clients', {'pf': p('window', 'list', '--output', 'json'),
                                  'swaymsg': sw('-t', 'get_tree', '-r')})
""" if case == "window list 25 clients" else ""
    geometry_workload = """
    target, target_row = next((native_id, row) for native_id, row in expected_clients.items()
                              if row[0] == 'PF Benchmark Fixture')
    title, _, _, x_pos, y_pos, width, height, _, _ = target_row
    assert (x_pos, y_pos) == (100, 100) and width > 0 and height > 0, target_row
    geometry_args = ['window', 'get-geometry', '--id']
    missing = max(expected_clients) + 1
    for binary in (p()[0], str(d/'pf-reference')):
        if pathlib.Path(binary).exists():
            result = run([binary, *geometry_args, str(missing), '--output', 'json'], env)
            assert result.returncode == 1 and not result.stdout and b'not found' in result.stderr, result

    def verify_window_geometry(tool, output):
        result = json.loads(output)
        if tool == 'swaymsg':
            assert tree_windows(result)[target] == target_row, 'target Sway node changed'
        else:
            assert result == dict(title=title, geometry=dict(x=x_pos, y=y_pos, w=width, h=height)), result

    add('window geometry 25 clients',
        {'pf': p(*geometry_args, str(target), '--output', 'json'), 'swaymsg': sw('-t', 'get_tree', '-r')})
""" if geometry_case else ""
    source = replace(
        source, "    rng=random.Random(42)",
        """    def tree_windows(tree):
        pending, clients = [tree], {}
        while pending:
            node = pending.pop()
            children = node['nodes'] + node['floating_nodes']
            pending.extend(children)
            if children or node['type'] not in ('con', 'floating_con') or not node.get('pid'):
                continue
            assert node['id'] not in clients
            rect = node['rect']
            clients[node['id']] = (node['name'], node.get('app_id') or '', node['pid'],
                                   rect['x'], rect['y'], rect['width'], rect['height'],
                                   node['focused'], bool(node['fullscreen_mode']))
        return clients

    expected_titles = {'PF Benchmark Fixture'} | {f'PF Background Client {i:02d}' for i in range(24)}

    def current_clients():
        tree = json.loads(checked(sw('-t', 'get_tree', '-r'), env))
        clients = tree_windows(tree)
        if len(clients) == 25 and {row[0] for row in clients.values()} == expected_titles:
            return clients

    expected_clients = wait_for(current_clients)
    assert [row[0] for row in expected_clients.values() if row[-2]] == ['PF Benchmark Fixture']
    (d/'window-list-expected.json').write_text(json.dumps(expected_clients, indent=2))

    def verify_windows(tool, output):
        if tool == 'swaymsg':
            clients = tree_windows(json.loads(output))
        else:
            clients = {}
            for row in json.loads(output):
                native_id = int(row['NativeID'])
                assert native_id not in clients
                clients[native_id] = (row['Title'], row['AppID'], row['PID'],
                                      row['X'], row['Y'], row['W'], row['H'], row['Active'],
                                      row['Fullscreen'])
        assert clients == expected_clients, 'window inventory or metadata differs'

""" + list_case + geometry_workload + "    rng=random.Random(42)",
    )
if xrandr_case:
    source = "import re, secrets, select\n" + source
    source = replace(source, "WLR_HEADLESS_OUTPUTS='1'", "WLR_HEADLESS_OUTPUTS='2'")
    source = replace(source, "output * resolution 1280x720\\n",
                     "output * resolution 1280x720\\noutput HEADLESS-1 position 0 0\\n"
                     "output HEADLESS-2 position 1280 0\\n")
    source = replace(source, "    rng=random.Random(42)", """    auth = pathlib.Path(env['XDG_RUNTIME_DIR'])/'Xauthority'
    auth.touch(mode=0o600)
    cookie = secrets.token_hex(16)
    def add_authority(display):
        result = run(['xauth', '-f', str(auth), 'add', display, 'MIT-MAGIC-COOKIE-1', cookie], env)
        assert result.returncode == 0, 'could not write fixture Xauthority'

    add_authority(':0')
    read_fd, write_fd = os.pipe()
    try:
        xlog = (d/'xwayland.log').open('wb')
        files.append(xlog)
        processes.append(s.Popen(['Xwayland', '-rootless', '-noreset', '-nolisten', 'tcp', '-auth', str(auth),
                                  '-displayfd', str(write_fd)], env=env, pass_fds=(write_fd,),
                                 stdout=xlog, stderr=xlog))
    finally:
        os.close(write_fd)
    with os.fdopen(read_fd, 'rb', buffering=0) as ready:
        assert select.select([ready], [], [], 4)[0], 'Xwayland readiness timed out'
        display = ':' + str(int(ready.readline()))
    add_authority(display)
    env = {key: value for key, value in env.items()
           if key not in ('WAYLAND_DISPLAY', 'SWAYSOCK', 'XDG_CURRENT_DESKTOP')}
    env.update(DISPLAY=display, XAUTHORITY=str(auth), XDG_SESSION_TYPE='x11', GDK_BACKEND='x11')
    mode = 'X11/Xwayland'

    def xrandr_outputs(output):
        pattern = rb'^([^ ]+) connected (primary )?([0-9]+)x([0-9]+)([+-][0-9]+)([+-][0-9]+) '
        return sorted((name.decode(), bool(primary), int(x), int(y), int(w), int(h))
                      for name, primary, w, h, x, y in re.findall(pattern, output, re.M))

    baseline = wait_for(lambda: checked(['xrandr', '--current', '--query'], env))
    (d/'xrandr-expected.txt').write_bytes(baseline)
    expected = xrandr_outputs(baseline)
    assert sorted(row[2:] for row in expected) == [(0, 0, 1280, 720), (1280, 0, 1280, 720)], expected

    def verify_outputs(tool, output):
        if tool.startswith('pf'):
            entries = [json.loads(line) for line in output.splitlines()]
            assert all(row['backend'] == 'x11' and row['available'] and row['scale'] == 1 and
                       row['resolution_w'] == row['geometry']['w'] and
                       row['resolution_h'] == row['geometry']['h'] for row in entries), entries
            rows = sorted((row['name'], row['primary'], geom['x'], geom['y'], geom['w'], geom['h'])
                          for row in entries for geom in [row['geometry']])
        else:
            rows = xrandr_outputs(output)
        assert rows == expected, (tool, rows, expected)

    add('output list 2 Xwayland displays', {'pf': p('output', 'list', '--output', 'json'),
                                           'xrandr': ['xrandr', '--current', '--query']})

    rng=random.Random(42)""")
    if x11_resolution_case:
        source = replace(source, """    add('output list 2 Xwayland displays', {'pf': p('output', 'list', '--output', 'json'),
                                           'xrandr': ['xrandr', '--current', '--query']})""", """    env['LC_ALL'] = 'C'

    def verify_root_resolution(tool, output):
        if tool.startswith('pf'):
            assert output == b'2560x720\\n', (tool, output)
        else:
            dimensions = re.findall(rb'^ +(?:Width|Height): (\\d+)$', output, re.M)
            assert dimensions == [b'2560', b'720'], (tool, output)

    add('screen resolution 2 Xwayland displays', {'pf': p('screen', 'resolution'),
                                                  'xwininfo': ['xwininfo', '-root', '-stats']})""")
elif case.startswith("output list"):
    case_name = repr(case)
    fractional = case == "output list 2 fractional displays"
    scaled = fractional or case == "output list 2 scaled displays"
    second_output = ("output HEADLESS-2 position -576 -80 scale 1.25 transform 90\\n" if fractional else
                     "output HEADLESS-2 position 1280 0 scale 2 transform 90\\n")
    if scaled:
        source = replace(source, "WLR_HEADLESS_OUTPUTS='1'", "WLR_HEADLESS_OUTPUTS='2'")
        source = replace(
            source, "output * resolution 1280x720\\n",
            "output * resolution 1280x720\\n"
            "output HEADLESS-1 position 0 0\\n"
            + second_output,
        )
    source = replace(
        source, "    rng=random.Random(42)",
        """    add(""" + case_name + """, {'pf': p('output', 'list', '--output', 'json'),
                        'swaymsg': sw('-t', 'get_outputs', '-r')})

    def verify_outputs(tool, output):
        if tool.startswith('pf'):
            entries = [json.loads(line) for line in output.splitlines()]
            def scale(entry):
                ratio = entry['scale_numerator'] / entry['scale_denominator']
                assert entry['scale'] == (ratio if ratio.is_integer() else 0), entry
                if not ratio.is_integer():
                    assert (entry['scale_numerator'], entry['scale_denominator']) == (5, 4), entry
                return ratio
            assert all(entry['backend'] == 'wayland' for entry in entries), entries
            rows = [(entry['name'], entry['available'], entry['geometry'],
                     entry['resolution_w'], entry['resolution_h'], scale(entry),
                     entry.get('swaps_axes', False))
                    for entry in entries]
        else:
            rows = [(entry['name'], entry['active'], dict(x=entry['rect']['x'], y=entry['rect']['y'],
                     w=entry['rect']['width'], h=entry['rect']['height']),
                     entry['current_mode']['width'], entry['current_mode']['height'],
                     entry['scale'], entry['transform'] in ('90', '270', 'flipped-90', 'flipped-270'))
                    for entry in json.loads(output)]
        expected = [('HEADLESS-1', True, dict(x=0, y=0, w=1280, h=720), 1280, 720, 1, False)]
        if """ + repr(fractional) + """:
            expected.append(('HEADLESS-2', True, dict(x=-576, y=-80, w=576, h=1024), 1280, 720, 1.25, True))
        elif """ + repr(scaled) + """:
            expected.append(('HEADLESS-2', True, dict(x=1280, y=0, w=360, h=640), 1280, 720, 2, True))
        assert sorted(rows, key=lambda row: row[0]) == expected, f'output metadata differs: {rows}'

    rng=random.Random(42)""",
    )
if pointer_case:
    source = replace(
        source,
        "    def ev(): return [json.loads(line) for line in logfile.read_text().splitlines() if line.startswith('[')]",
        """    def ev(timed=False):
        events = [json.loads(line) for line in logfile.read_text().splitlines() if line.startswith('[')]
        return events if timed else [event[:-1] for event in events]""",
    )
    source = replace(
        source, "    cases=[]\n",
        """    pointer_log = (d/'fixture-pointer.log').open('wb')
    files.append(pointer_log)
    fixture_pointer = s.Popen(p('run', '--input-only', '-'), env=env, stdin=s.PIPE,
                              stdout=pointer_log, stderr=pointer_log)
    processes.append(fixture_pointer)
    def move_fixture_pointer(x, y, wait=True):
        before = len(ev())
        fixture_pointer.stdin.write(f'input move --x {x} --y {y}\\n'.encode())
        fixture_pointer.stdin.flush()
        if wait:
            expected = ['move', x - 100, y - 100]
            try:
                wait_for(lambda: expected in ev()[before:], 1)
            except RuntimeError as err:
                raise RuntimeError(f'pointer reset to {expected[1:]} failed') from err
            return expected[1:]

    move_fixture_pointer(340, 260, wait=False)
    time.sleep(.15)
    move_fixture_pointer(300, 250)
    # The fixture's undecorated floating window sits at compositor 100,100.
    expected_position = [100, 130]
    assert move_fixture_pointer(200, 230) == expected_position
    def prepare_pointer():
        # Recover even if the previous trial left the cursor at the reset point.
        move_fixture_pointer(340, 260)
        move_fixture_pointer(300, 250)
        time.sleep(.02)

    def verify_pointer(before, click):
        expected = [['move', *expected_position]]
        if click:
            expected.extend([['down', 1, *expected_position], ['up', 1, *expected_position]])
        def events():
            return [event for event in ev(timed=True)[before:] if event[0] in ('move', 'down', 'up')]
        try:
            wait_for(lambda: len(events()) >= len(expected), 1)
        except RuntimeError as err:
            raise RuntimeError(f'missing pointer events: {events()}') from err
        delivered = events()
        assert [event[:-1] for event in delivered] == expected, f'incorrect pointer events: {delivered}'
        return delivered[-1][-1]

    cases=[]
""",
    )
    source = replace(
        source,
        "prep=lambda:checked(p('input','move','--x','300','--y','250'),env),verify=lambda b:verify_event(b,'up'))",
        "prep=prepare_pointer,verify=lambda b:verify_pointer(b, True))",
    )
    source = replace(
        source,
        "prep=lambda:checked(p('input','move','--x','300','--y','250'),env),verify=lambda b: wait_for(lambda: pointer()==(200,230),1) if mode=='X11' else verify_event(b,'move'))",
        "prep=prepare_pointer,verify=lambda b:verify_pointer(b, False))",
    )
if clipboard_write or case in ("clipboard read", "clipboard read primary", "clipboard read large"):
    updated = repr("" if case == "clipboard set empty" else "Perfuncted clipboard update café 😀\n")
    if case == "clipboard set large" or replace_during_paste:
        # Exercise a multi-buffer transfer while staying below the Linux
        # per-argument limit for the CLI and the direct wl-copy competitor.
        updated += " * 2400"
    source = replace(
        source,
        "    rng=random.Random(42)",
        """    def set_selection(flags, payload):
        clipboard_log = (d/('owner-primary.log' if flags else 'owner-clipboard.log')).open('ab')
        files.append(clipboard_log)
        owner = s.Popen(['wl-copy', *flags, '--foreground', '--type', 'text/plain;charset=utf-8'],
                        env=env, stdin=s.PIPE, stdout=clipboard_log, stderr=clipboard_log)
        processes.append(owner)
        owner.stdin.write(payload)
        owner.stdin.close()
        wait_for(lambda: run(['wl-paste', *flags, '--no-newline', '--type', 'text'], env).stdout == payload)

    clipboard_text = 'Sway clipboard café 🙂\\n'.encode()
    primary_text = 'Sway primary selection ☀\\n'.encode()
    if not """ + repr(cases == ["clipboard read large"]) + """:
        set_selection([], clipboard_text)
    set_selection(['--primary'], primary_text)
    add('clipboard read', {'pf': p('clipboard', 'get'),
                           'wl-paste': ['wl-paste', '--no-newline', '--type', 'text']})
    add('clipboard read primary', {'pf': p('clipboard', 'get', '--primary'),
                                   'wl-paste': ['wl-paste', '--primary', '--no-newline', '--type', 'text']})
    add('clipboard read large', {'pf': p('clipboard', 'get'),
                                 'wl-paste': ['wl-paste', '--no-newline', '--type', 'text']})
    if """ + repr(clipboard_write) + """:
        updated = """ + updated + """
        updated_bytes = updated.encode()
        copy = ['wl-copy', '--type', 'text/plain;charset=utf-8', '--']
        paste = ['wl-paste', '--no-newline', '--type', 'text']
        write_log = (d/'clipboard-writes.log').open('wb')
        files.append(write_log)

        def run_clipboard_owner(argv, input_bytes=None):
            result = s.run(argv, env=env, input=input_bytes, stdout=write_log, stderr=write_log, timeout=2)
            return s.CompletedProcess(argv, result.returncode, b'', b'')

        def reset_clipboard():
            assert run_clipboard_owner([*copy, clipboard_text.decode()]).returncode == 0
            wait_for(lambda: checked(paste, env) == clipboard_text)

        def verify_paste_survives_replacement():
            import contextlib, select, signal
            # Pause this receiver while its streaming pipe is full, replace
            # the selection, then require the old reader to finish exactly.
            argv = ['wl-paste', '--no-newline', '--type', 'UTF8_STRING']
            old = s.Popen(argv, env=env, stdout=s.PIPE, stderr=write_log, start_new_session=True, pipesize=4096)
            try:
                readable, _, _ = select.select([old.stdout], [], [], 2)
                assert readable, 'old paste did not begin'
                first = os.read(old.stdout.fileno(), 1)
                assert first, 'old paste closed before replacement'
                reset_clipboard()
                time.sleep(.025)  # Let the old owner dispatch cancellation while the reader is blocked.
                tail, _ = old.communicate(timeout=2)
                assert old.returncode == 0 and first + tail == updated_bytes, 'paste truncated after selection replacement'
            finally:
                if old.poll() is None:
                    with contextlib.suppress(ProcessLookupError):
                        os.killpg(old.pid, signal.SIGKILL)
                    old.wait(timeout=2)
                old.stdout.close()

        def verify_clipboard_update(_):
            wait_for(lambda: checked(paste, env) == updated_bytes)
            observed = time.perf_counter_ns()
            if """ + repr(replace_during_paste) + """:
                verify_paste_survives_replacement()
            assert checked([*paste, '--primary'], env) == primary_text, 'primary selection was modified'
            return observed

        add(""" + repr(case) + """, {'pf': p('clipboard', 'set', '--', updated),
                              'wl-copy': [*copy, updated], 'wl-copy from stdin': ['wl-copy'],
                              'wl-copy explicit MIME from stdin': copy[:-1]},
            prep=reset_clipboard, verify=verify_clipboard_update)

    rng=random.Random(42)""",
    )
    source = replace(
        source, "                    if name=='active window title'",
        """                    if name in ('clipboard read', 'clipboard read primary', 'clipboard read large'):
                        expected_text = {
                            'clipboard read': clipboard_text,
                            'clipboard read primary': primary_text,
                            'clipboard read large': clipboard_large,
                        }[name]
                        assert r.stdout == expected_text, 'selection bytes differ'
                        output_bytes = len(r.stdout)
                    if name=='active window title'""",
    )
source = replace(
    source,
    "        if name not in ('literal text 35 chars','single key','full PNG 1280x720'):continue",
    f"""        if name not in {tuple(cases)!r}: continue
        already_focused = name == 'window activate-id already focused'
        clipboard_large = None
        if name == 'clipboard read large':
            clipboard_large = clipboard_text * 160000
            set_selection([], clipboard_large)
        rng.seed(int(os.environ.get('PF_BENCH_ORDER_SEED', '42')))
        reps = {int(repetitions) if repetitions else 'reps'}
        if 'wtype' in tools:
            command = tools['wtype']
            # wtype uploads the keymap before executing its argument list.
            # Let the app consume that map before sending the first key.
            tools['wtype -s 5 before input'] = [command[0], '-s', '5', *command[1:]]
        reference = d/'pf-reference'
        if reference.is_file():
            if os.environ.get('PF_SWAY_BENCH_SCREEN') == 'true':
                tools = {{'pf': tools['pf']}}
            tools['pf reference'] = [str(reference), *tools['pf'][1:]]
        if (name.startswith('window activate-id') or name == 'window close-id'):
            missing_id = str(2**63 - 1)
            is_activation = name.startswith('window activate-id')
            placeholder = '{{focus_id}}' if is_activation else '{{close_id}}'
            if is_activation:
                initial_focus = reset_focus()
            missing_attempts = {{}}
            for tool, command in tools.items():
                if tool.startswith('pf'):
                    try:
                        missing = run([part.replace(placeholder, missing_id) for part in command], env)
                        unchanged = not is_activation or focus_windows() == initial_focus
                        missing_attempts[tool] = {{'exit': missing.returncode,
                            'stdout': missing.stdout.decode(errors='replace'),
                            'stderr': missing.stderr.decode(errors='replace'),
                            'verified': unchanged and missing.returncode != 0 and
                                b'not found' in missing.stderr and not missing.stdout}}
                    except Exception as exc:
                        missing_attempts[tool] = {{'error': f'{{type(exc).__name__}}: {{exc}}', 'verified': False}}
            (d/(name.replace(' ', '-')+'-missing-id.json')).write_text(json.dumps(missing_attempts)+'\\n')
            assert all(attempt['verified'] for attempt in missing_attempts.values()), missing_attempts
        if name.startswith('full PNG'):
            checked(['grim', str(d/'expected.png')], env)
            expected_pixels = pixel_digest(d/'expected.png')""",
)
source = replace(
    source, "    rng=random.Random(42)",
    """    def pixel_digest(path):
        with path.open('rb') as png:
            header = png.read(24)
        assert header[:8] == b'\\x89PNG\\r\\n\\x1a\\n'
        assert struct.unpack('>II', header[16:24]) == (1280, 720)
        rgba = checked(['convert', str(path), '-alpha', 'on', '-depth', '8', 'RGBA:-'], env)
        assert len(rgba) == 1280 * 720 * 4
        return hashlib.sha256(rgba).hexdigest()

    rng=random.Random(42)""",
)
if screen_size == (3840, 2160):
    source = replace(source, "add('full PNG 1280x720'", "add('full PNG 3840x2160'")
    source = replace(source, "output * resolution 1280x720", "output * resolution 3840x2160")
    source = replace(source, "== (1280, 720)", f"== {screen_size!r}")
    source = replace(source, "== 1280 * 720 * 4", f"== {screen_size[0]} * {screen_size[1]} * 4")
source = replace(
    source, "                    if name.startswith('full PNG'):",
    """                    if name.startswith('full PNG'):
                        pixel_sha256 = pixel_digest(screenshot_path)
                        assert pixel_sha256 == expected_pixels, 'screenshot RGBA pixels differ'
                        output_bytes = screenshot_path.stat().st_size""",
)
start = source.index("                        path=d/('pf.png'")
end = source.index("                    if name=='active window title'", start)
source = source[:start] + source[end:]
source = replace(
    source,
    "                try:\n                    prep(); before=len(ev()); t=time.perf_counter_ns(); r=run(tools[tool],env); elapsed=(time.perf_counter_ns()-t)/1e6",
    """                elapsed = completion = observed = cpu_ms = output_bytes = error = None
                pixel_sha256 = None
                user_cpu_ms = system_cpu_ms = None
                host_before = None
                failure_phase = 'setup'
                try:
                    prep(); before = len(ev())
                    argv = tools[tool]
                    if name.startswith('full PNG'):
                        screenshot_path = pathlib.Path(argv[-1])
                        screenshot_path.unlink(missing_ok=True)
                    if name == 'window close-id':
                        argv = [part.replace('{close_id}', close_id) for part in argv]
                    if name.startswith('window activate-id'):
                        argv = [part.replace('{focus_id}', str(target)) for part in argv]
                    host_before = host_pressure()
                    usage_before = resource.getrusage(resource.RUSAGE_CHILDREN)
                    t = time.perf_counter_ns()
                    failure_phase = 'operation'
                    try:
                        if name.startswith('clipboard set') and tool.startswith('wl-copy'):
                            r = run_clipboard_owner(argv, updated_bytes if tool.endswith('stdin') else None)
                        else:
                            r = run(argv, env)
                    finally:
                        elapsed = (time.perf_counter_ns() - t) / 1e6
                        usage_after = resource.getrusage(resource.RUSAGE_CHILDREN)
                        user_cpu_ms = 1000 * (usage_after.ru_utime - usage_before.ru_utime)
                        system_cpu_ms = 1000 * (usage_after.ru_stime - usage_before.ru_stime)
                        cpu_ms = user_cpu_ms + system_cpu_ms""",
)
source = replace(
    source, "                    verify(before)",
    """                    verified_at = verify(before)
                    if name.startswith('output list'):
                        verify_outputs(tool, r.stdout)
                        output_bytes = len(r.stdout)
                    if name == 'screen resolution 2 Xwayland displays':
                        verify_root_resolution(tool, r.stdout)
                        output_bytes = len(r.stdout)
                    if name == 'window list 25 clients':
                        verify_windows(tool, r.stdout)
                        output_bytes = len(r.stdout)
                    if name == 'window geometry 25 clients':
                        verify_window_geometry(tool, r.stdout)
                        output_bytes = len(r.stdout)
                    if name.startswith('window activate-id'):
                        if tool.startswith('pf'):
                            assert r.stdout.strip() == f'activation verified: {target}'.encode(), r.stdout
                        else:
                            assert json.loads(r.stdout) == [{'success': True}], r.stdout
                        if not already_focused:
                            assert t <= verified_at <= time.perf_counter_ns(), 'invalid focus event timestamp'
                    if name == 'window close-id':
                        if tool.startswith('pf'):
                            assert r.stdout.strip() == f'close verified: {close_id}'.encode(), r.stdout
                        else:
                            assert json.loads(r.stdout) == [{'success': True}], r.stdout
                        assert t <= verified_at <= time.perf_counter_ns(), 'invalid close event timestamp'
                    if name in ('single key', 'literal text 35 chars'):
                        assert t <= verified_at <= time.perf_counter_ns(), 'invalid text event timestamp'
                        observed = (verified_at - t) / 1e6
                    elif verified_at is not None and (name.startswith('clipboard set') or name.startswith('window activate-id') or name in ('move pointer', 'move + click', 'window close-id')):
                        observed = (verified_at - t) / 1e6""",
)
if title_case:
    verify_inventory = (
        "\n        assert tree_windows(tree) == expected_clients, 'active-title inventory changed'"
        if multi_window else ""
    )
    source = replace(
        source,
        "    add('active window title',{'pf':p('window','active'),**({'xdotool':x('getactivewindow','getwindowname')} if mode=='X11' else {})})",
        "",
    )
    source = replace(
        source, "    rng=random.Random(42)",
        f"""    def focused_title(output):
        tree = json.loads(output){verify_inventory}
        pending, focused = [tree], []
        while pending:
            node = pending.pop()
            children = node['nodes'] + node['floating_nodes']
            pending.extend(children)
            if not children and node['focused'] and node['type'] in ('con', 'floating_con') and node.get('pid'):
                focused.append(node['name'])
        assert len(focused) == 1, focused
        return focused[0]

    expected_title = 'PF Benchmark Fixture'
    assert focused_title(checked(sw('-t', 'get_tree', '-r'), env)) == expected_title
    add({case!r}, {{'pf': p('window', 'active'), 'swaymsg': sw('-t', 'get_tree', '-r')}})

    rng=random.Random(42)""",
    )
    source = replace(
        source, "                    if name=='active window title': assert b'PF Benchmark Fixture' in r.stdout",
        """                    if name.startswith('active window title'):
                        title = (r.stdout.decode().removesuffix('\\n') if tool.startswith('pf')
                                 else focused_title(r.stdout))
                        assert title == expected_title, (tool, title)
                        output_bytes = len(r.stdout)""",
    )
source = replace(
    source,
    "                    if i: samples[tool].append(round(elapsed,3))\n"
    "                except Exception as ex: errors[tool].append(str(ex)[:200])",
    """                    completion = (time.perf_counter_ns() - t) / 1e6
                    if i: samples[tool].append(round(elapsed, 3))
                except Exception as ex:
                    error = f'{type(ex).__name__}: {ex}'[:400]
                    errors[tool].append(error)
                finally:
                    with (d/'attempts.jsonl').open('a') as attempts:
                        attempts.write(json.dumps(dict(test=name, tool=tool, iteration=i,
                            warmup=i == 0, command_ms=elapsed, observed_ms=observed, verified_ms=completion, cpu_ms=cpu_ms,
                            user_cpu_ms=user_cpu_ms, system_cpu_ms=system_cpu_ms,
                            host_before=host_before, host_after=host_pressure(),
                            output_bytes=output_bytes, pixel_sha256=pixel_sha256, error=error,
                            failure_phase=failure_phase if error else None)) + '\\n')""",
)
if keyboard_case:
    source = replace(
        source, "                    prep(); before = len(ev())",
        """                    prep()
                    before = (logfile.stat().st_size if name in ('single key', 'literal text 35 chars')
                              else len(ev()))""",
    )
    source = replace(
        source, "        for k,vs in samples.items():",
        """                if stop_unrankable_peer and tool.startswith('wtype') and error and i < reps:
                    # The peer requires a verified warmup and every measured
                    # repetition to rank. Keep the failed attempt above.
                    dropped_peers.add(tool)
                    with (d/'skipped-peer-attempts.jsonl').open('a') as skipped:
                        skipped.write(json.dumps(dict(test=name, tool=tool,
                            failed_iteration=i, first_skipped_iteration=i+1,
                            skipped_attempts=reps-i)) + '\\n')
        for k,vs in samples.items():""",
    )
source = replace(source, "    rng=random.Random(42)",
                 "    rng=random.Random(int(os.environ.get('PF_BENCH_ORDER_SEED', '42')))")
script.write_text((Path(__file__).resolve().parent / "host_pressure.py").read_text() + "\n" + source)
