#!/usr/bin/env python3
"""Prepare the current measurement fixture from the immutable batch replay."""

import pathlib
import sys


def replace(text, old, new):
    if text.count(old) != 1:
        raise ValueError(f"Unexpected archived batch fixture: {old!r}")
    return text.replace(old, new)


directory = pathlib.Path(sys.argv[1])
case_name, reps, *additional_cases = sys.argv[2:]
selected_cases = (case_name, *additional_cases) if case_name else ()
pointer_count = 100
if case_name.endswith("moves single process"):
    pointer_count = int(case_name.split()[0])
move_case = f"{pointer_count} moves single process"
query_counts = {
    name: int(name.split()[0])
    for name in selected_cases or ("100 pointer queries single process",)
    if name.partition(" ")[2] == "pointer queries single process"
}
fixture = directory / "fixture.py"
fixture_source = fixture.read_text()
fixture_source = replace(fixture_source, "import gi, os, json", "import gi, os, json, time")
fixture_source = replace(
    fixture_source, "log.write(json.dumps(a)+'\\n')",
    "log.write(json.dumps([time.monotonic_ns(), *a])+'\\n')",
)
if case_name.startswith(("full PNG ", "raw RGBA ")):
    width, height = map(int, case_name.split()[-1].split("x"))
    # Leave room for GTK's natural card height, including inter-card spacing.
    row_budget = 108
    fixture_source = replace(
        fixture_source,
        "w.show_all(); e.grab_focus(); Gtk.main()",
        f"""grid = Gtk.Grid(column_spacing=18, row_spacing=12, margin=16)
box.pack_start(grid, True, True, 0)
for row in range(({height} - 48) // {row_budget}):
    for column in range(({width} - 16) // 228):
        card = Gtk.Frame(label='Workspace %02d · %02d' % (row, column))
        card.set_size_request(210, 80)
        details = Gtk.Box(orientation=Gtk.Orientation.VERTICAL, spacing=6, margin=8)
        for metric in range(2):
            progress = Gtk.ProgressBar(show_text=True)
            progress.set_fraction(((row * 19 + column * 11 + metric * 23) % 83 + 8) / 100)
            details.pack_start(progress, False, True, 0)
        card.add(details)
        grid.attach(card, column, row, 1, 1)
Gtk.Settings.get_default().set_property('gtk-cursor-blink', False)
w.fullscreen()
w.show_all()
e.grab_focus()
def fullscreen_frame(clock):
    window = w.get_window()
    if (w.get_size() == ({width}, {height})
            and window.get_state() & Gdk.WindowState.FULLSCREEN):
        window.get_display().sync()
        out('fullscreen-frame', {width}, {height})
        clock.disconnect(frame_handler)

frame_clock = w.get_frame_clock()
frame_handler = frame_clock.connect('after-paint', fullscreen_frame)
Gtk.main()""",
    )
if case_name in ("window geometry", "window geometry 25 clients"):
    fixture_source = replace(
        fixture_source, "w.set_default_size(550,350)",
        "w.set_default_size(550,350); w.set_decorated(False)",
    )
if case_name.endswith("25 clients"):
    fixture_source = replace(
        fixture_source, "w.show_all(); e.grab_focus(); Gtk.main()",
        """other_windows = []
for i in range(24):
    other = Gtk.Window(title=f'Other client {i:02d}')
    other.set_default_size(160, 96)
    other.show_all()
    other_windows.append(other)
w.show_all(); e.grab_focus(); Gtk.main()""",
    )
if not case_name.startswith(("full PNG ", "raw RGBA ")):
    fixture_source = replace(
        fixture_source,
        "w.show_all(); e.grab_focus(); Gtk.main()",
        "w.show_all(); area.get_window().set_event_compression(False); e.grab_focus(); Gtk.main()",
    )
fixture.write_text(fixture_source)

script = directory / "batch-compare.py"
source = script.read_text()
source = "import re, resource\nfrom x11_fixture import setup_authority\n" + source
source = replace(source, "def wait_for(fn,seconds=4):", "def wait_for(fn,seconds=4,interval=.015):")
source = replace(source, "        time.sleep(.015)", "        time.sleep(interval)")
helper = pathlib.Path(__file__).with_name("x11_fixture.py")
(directory / helper.name).write_bytes(helper.read_bytes())
source = replace(
    source,
    "try:\n    env=clear_env();env.update(",
    "authority_dir = tempfile.TemporaryDirectory(prefix='pf-xauthority-')\n"
    "try:\n    env=clear_env();env['XAUTHORITY'] = setup_authority(authority_dir.name);env.update(",
)
source = replace(
    source, "'-nolisten','tcp'],stdout=s.PIPE",
    "'-nolisten','tcp','-auth',env['XAUTHORITY']],stdout=s.PIPE",
)
source = replace(
    source, "finally: cleanup()\n",
    "finally:\n    cleanup()\n    authority_dir.cleanup()\n",
)
source = replace(
    source,
    "    def ev(): return [json.loads(line) for line in logfile.read_text().splitlines() if line.startswith('[')]",
    """    def records_since(offset):
        with logfile.open('rb') as stream:
            stream.seek(offset)
            return [json.loads(line) for line in stream if line.endswith(b'\\n')]

    def ev():
        return [record[1:] for record in records_since(0)]""",
)
if pointer_count != 100:
    for line in source.splitlines():
        if "f.write_text(''.join(f'input move" in line or "xc=['xdotool']" in line:
            source = replace(source, line, line.replace("range(100)", f"range({pointer_count})"))
if case_name in ("window geometry", "window geometry 25 clients"):
    if case_name.endswith("25 clients"):
        source = replace(
            source, "    add('window geometry',",
            """    client_ids = checked(['xprop', '-root', '_NET_CLIENT_LIST'], env)
    assert len(re.findall(rb'0x[0-9a-f]+', client_ids)) == 25, client_ids
    add('window geometry 25 clients',""",
        )
    source = replace(
        source,
        f"    add({case_name!r},",
        f"""    expected_geometry = next(a[1:] for a in reversed(ev()) if a[0] == 'geometry')
    add({case_name!r},""",
    )
    source = replace(
        source,
        "                    if name=='clipboard read':",
        """                    if name == 'window geometry':
                        if tool.startswith('pf'):
                            x0, y0, x1, y1 = map(int, r.stdout.strip().split(b','))
                            geometry = [x0, y0, x1 - x0, y1 - y0]
                        else:
                            match = re.search(rb'Position: (-?[0-9]+),(-?[0-9]+).*?Geometry: ([0-9]+)x([0-9]+)',
                                              r.stdout, re.S)
                            if not match:
                                raise RuntimeError('missing xdotool geometry')
                            geometry = list(map(int, match.groups()))
                        assert geometry == expected_geometry, f'expected geometry {expected_geometry}, got {geometry}'
                    if name=='clipboard read':""".replace(
                        "name == 'window geometry'", f"name == {case_name!r}"),
    )
if case_name == "window list 25 clients":
    source = replace(
        source, "    add('window geometry',",
        """    client_ids = checked(['xprop', '-root', '_NET_CLIENT_LIST'], env)
    ids = {int(item, 16) for item in re.findall(rb'0x[0-9a-f]+', client_ids)}
    assert len(ids) == 25, client_ids
    titles = {b'PF Benchmark Fixture'} | {f'Other client {i:02d}'.encode() for i in range(24)}
    expected_clients = {(client, checked(x('getwindowname', str(client)), env).strip())
                        for client in ids}
    assert {title for _, title in expected_clients} == titles, expected_clients
    add('window list 25 clients', {'pf': p('window', 'list'), 'wmctrl': [wm, '-l']})
    add('window geometry',""",
    )
    source = replace(
        source, "                    if name=='clipboard read':",
        """                    if name == 'window list 25 clients':
                        lines = r.stdout.splitlines()
                        assert len(lines) == 25, f'expected 25 records, got {len(lines)}'
                        if tool.startswith('pf'):
                            pairs = [line.split(b'\\t', 2)[:2] for line in lines]
                        else:
                            pairs = [(parts[0], parts[3]) for line in lines
                                     if len(parts := line.split(maxsplit=3)) == 4]
                        assert {(int(client, 16), title) for client, title in pairs} == expected_clients
                    if name=='clipboard read':""",
    )
source = replace(
    source,
    next(line for line in source.splitlines() if line.startswith("    add('window move',")),
    f"""    if {case_name!r} in ('', 'window move'):
        frame = checked(['xprop', '-id', wid, '_NET_FRAME_EXTENTS'], env)
        left, _, top, _ = map(int, frame.decode().split('=', 1)[1].split(','))
        initial = next(a[3:] for a in reversed(ev()) if a[0] == 'geometry')
        start = [100 + left, 100 + top, *initial]
        target = [160 + left, 180 + top, *initial]

        def reset_window():
            checked(x('windowmove', wid, '100', '100'), env)
            wait_for(lambda: next(a[1:] for a in reversed(ev()) if a[0] == 'geometry') == start)

        def verify_window_move(before):
            try:
                return wait_for(lambda: next((stamp for stamp, kind, *values in records_since(before)
                                              if kind == 'geometry' and values == target), None), .5)
            except RuntimeError:
                actual = next(a[1:] for a in reversed(ev()) if a[0] == 'geometry')
                raise RuntimeError(f'expected client geometry {{target}}, observed {{actual}}') from None

        add('window move', {{'pf':p('window','move','--id',wid,'--x','160','--y','180'),
                            'xdotool':x('windowmove',wid,'160','180'),
                            'wmctrl':[wm,'-ir',hex(int(wid)),'-e','0,160,180,-1,-1']}},
            prep=reset_window, verify=verify_window_move, reps=10)""",
)
start = source.index("    add('100 moves single process',")
end = source.index("\n", start)
scope = "['--input-only']" if "'pf run --input-only'" in source else "[]"
source = source[:start] + f"""    expected_moves = [[200 + i % 2 * 100, 230] for i in range({pointer_count})]
    move_tools = {{'pf run' + (' --input-only' if {scope} else ''): p('run', *{scope}, str(f)),
                  'xdotool chain': xc}}
    def reset_pointer():
        checked(x('mousemove', '40', '40'), env)
        if pointer() != (40, 40):
            raise RuntimeError('pointer reset failed')

    def verify_moves(before):
        def motions():
            return [(stamp, values) for stamp, kind, *values in records_since(before) if kind == 'move']
        try:
            # The command can exit just before GTK delivers the last motion.
            # Sample readiness without adding a full 15 ms to verified latency.
            seen = wait_for(lambda: (records if len(records := motions()) >= {pointer_count} else None), 1, interval=.001)
        except RuntimeError:
            seen = motions()
        actual = [values for _, values in seen]
        if actual != expected_moves:
            mismatch = next((i for i, pair in enumerate(zip(actual, expected_moves))
                             if pair[0] != pair[1]), min(len(actual), {pointer_count}))
            raise RuntimeError(f'expected {pointer_count} ordered motions, observed {{len(actual)}}; first mismatch at {{mismatch}}')
        if pointer() != tuple(expected_moves[-1]):
            raise RuntimeError('final pointer position mismatch')
        return seen[-1][0]

    add({move_case!r}, move_tools, prep=reset_pointer, verify=verify_moves, reps=12)""" + source[end:]
if case_name == move_case:
    source = replace(
        source, f"    add({move_case!r}, move_tools,",
        f"""    move_tools['xdotool --sync chain'] = ['xdotool', *[part for i in range({pointer_count})
        for part in ('mousemove', '--sync', str(200 + i % 2 * 100), '230')]]
    add({move_case!r}, move_tools,""",
    )
query_start = source.index("    f=d/'queries.pf';")
query_end = source.index("    f=d/'windows.pf'", query_start)
source = source[:query_start] + f"""    query_counts = {query_counts!r}
    for query_name, count in query_counts.items():
        queries = d / f'queries-{{count}}.pf'
        queries.write_text('input location\\n' * count)
        query_args = {scope}
        add(query_name, {{'pf run' + (' --input-only' if query_args else ''): p('run', *query_args, str(queries)),
                         'xdotool chain': x(*(['getmouselocation'] * count))}},
            prep=reset_pointer, reps=12)
""" + source[query_end:]
if "100 moves and pointer queries single process" in selected_cases:
    source = replace(
        source, "    f=d/'windows.pf'",
        f"""    f=d/'move-queries.pf'
    f.write_text(''.join(f'input move --x {{x}} --y {{y}}\\ninput location\\n' for x, y in expected_moves))
    chain = [part for x, y in expected_moves for part in ('mousemove', str(x), str(y), 'getmouselocation')]
    add('100 moves and pointer queries single process',
        {{'pf run' + (' --input-only' if {scope} else ''): p('run', *{scope}, str(f)),
          'xdotool chain': x(*chain)}}, prep=reset_pointer, verify=verify_moves, reps=12)
    f=d/'windows.pf'""",
    )
if "pointer location" in selected_cases:
    source = replace(
        source, "    f=d/'windows.pf'",
        """    add('pointer location', {'pf': p('input', 'location'),
                             'xdotool': x('getmouselocation')}, prep=reset_pointer)
    f=d/'windows.pf'""",
    )
source = replace(source, "window list --output json\\n", "window list\\n")
inventory_runs = {
    "1 window inventory single process": 1,
    "100 window inventories single process": 100,
    "1000 window inventories single process": 1000,
}.get(case_name, 0)
source = replace(
    source,
    "'xdotool chain':x(*(['search','--onlyvisible','--name','^PF Benchmark Fixture$']*100))",
    "'xdotool search/title':x(*(['search','--onlyvisible','--name','^PF Benchmark Fixture$',"
    "'getwindowname','%1']*100))",
)
source = replace(
    source,
    "                    if name=='100 pointer queries single process': assert len(r.stdout.splitlines())>=100",
    f"""                    if name in query_counts or name == 'pointer location':
                        lines = r.stdout.splitlines()
                        count = query_counts.get(name, 1)
                        assert len(lines) == count, f'expected {{count}} pointer readings, got {{len(lines)}}'
                        if tool.startswith('pf'):
                            assert all(line == b'40,40' for line in lines), 'incorrect pointer coordinates'
                        else:
                            assert all(re.fullmatch(rb'x:40 y:40 screen:[0-9]+ window:[0-9]+', line)
                                       for line in lines), 'incorrect pointer coordinates'
                    if name == '100 moves and pointer queries single process':
                        lines = r.stdout.splitlines()
                        if tool.startswith('pf'):
                            assert lines == [f'{{x}},{{y}}'.encode() for x, y in expected_moves], 'incorrect ordered motion coordinates'
                        else:
                            readings = [re.fullmatch(rb'x:(-?[0-9]+) y:(-?[0-9]+) screen:[0-9]+ window:[0-9]+', line) for line in lines]
                            assert all(readings) and [list(map(int, match.groups())) for match in readings] == expected_moves, 'incorrect ordered motion coordinates'
                    if name == '100 window lists single process':
                        lines = r.stdout.splitlines()
                        assert len(lines) == 100, f'expected 100 window records, got {{len(lines)}}'
                        if tool.startswith('pf'):
                            prefix = f'{{hex(int(wid))}}\\tPF Benchmark Fixture\\t'.encode()
                            assert all(line.startswith(prefix) for line in lines), 'incorrect listed fixture window'
                        else:
                            assert all(line == b'PF Benchmark Fixture' for line in lines), 'incorrect listed fixture window'
                    if {inventory_runs} and name == {case_name!r}:
                        rows = r.stdout.splitlines()
                        assert len(rows) == {inventory_runs}, f'expected {inventory_runs} inventory rows, got {{len(rows)}}'
                        expected = [hex(int(wid)).encode(), b'PF Benchmark Fixture']
                        for row in rows:
                            fields = row.split(b'\\t')
                            assert fields[:2] == expected and b'active=true' in fields[2:], row""",
)
start = source.index("    checked(['xclip','-selection','clipboard','-i'],env) if False else None")
end = source.index("    rng=random.Random(42)", start)
source = source[:start] + """    clipboard_text = {
        'clipboard read': b'Perfuncted fixture clipboard 123',
        'clipboard read large': ('Perfuncted café 🙂\\n' * (1 << 16)).encode() + b'\\n',
        'clipboard read primary': 'Perfuncted primary café 🙂\\n'.encode(),
    }
    def set_clipboard(selection, text):
        owner = s.Popen(['xclip','-selection',selection,'-i'], env=env,
                        stdin=s.PIPE, stdout=s.DEVNULL, stderr=s.DEVNULL)
        owner.communicate(text, timeout=5)
        if owner.returncode:
            raise RuntimeError('clipboard fixture owner failed')

    for name, text in clipboard_text.items():
        selection = 'primary' if name.endswith('primary') else 'clipboard'
        args = ['selected-text'] if selection == 'primary' else ['clipboard', 'get']
        add(name, {'pf':p(*args), 'xclip':['xclip','-selection',selection,'-o']},
            prep=lambda selection=selection, text=text: set_clipboard(selection, text),
            reps=12 if name == 'clipboard read' else 8)
""" + source[end:]
if case_name.startswith(("full PNG ", "raw RGBA ")):
    resolution = case_name.split()[-1]
    w, h = map(int, resolution.split("x"))
    source = replace(source, "'1280x720x24'", repr(resolution + "x24"))
    source = replace(source, "        checked(x('windowmove',wid,'100','100'),env)\n", "")
    source = replace(
        source, "    time.sleep(.15)\n",
        f"    wait_for(lambda: ['fullscreen-frame', {w}, {h}] in ev())\n",
    )
if case_name.startswith("raw RGBA "):
    source = replace(
        source, "    rng=random.Random(42)",
        f"""    import hashlib
    native_capture = ['import','-window','root','-depth','8','RGBA:-']
    expected_pixels = checked(native_capture, env)
    assert len(expected_pixels) == {w * h * 4}
    expected_sha256 = hashlib.sha256(expected_pixels).digest()
    del expected_pixels
    add({case_name!r}, {{'pf': p('screen','get-all-pixels'), 'ImageMagick': native_capture}})
    rng=random.Random(42)""",
    )
    source = replace(
        source, "                    if name.startswith('full PNG'):",
        """                    if name.startswith('raw RGBA'):
                        assert hashlib.sha256(r.stdout).digest() == expected_sha256, 'raw RGBA pixels differ'
                        output_bytes = len(r.stdout)
                    if name.startswith('full PNG'):""",
    )
if case_name.startswith("full PNG "):
    source = replace(
        source,
        "    rng=random.Random(42)",
        f"""    import hashlib
    expected_png = d/'expected.png'
    candidate_png = d/'pf.png'
    native_png = d/'native.png'
    checked(['import', '-window', 'root', str(expected_png)], env)

    def pixels(path):
        header = path.read_bytes()[:24]
        assert header[:8] == b'\\x89PNG\\r\\n\\x1a\\n' and struct.unpack('>II', header[16:24]) == ({w}, {h})
        rgb = s.check_output(['convert', str(path), '-depth', '8', 'RGB:-'], env=env, timeout=10)
        assert len(rgb) == {w * h * 3}
        return hashlib.sha256(rgb).digest()

    expected_pixels = pixels(expected_png)
    add({case_name!r}, {{'pf': p('screen','grab','--out',str(candidate_png)),
                      'ImageMagick': ['import','-window','root',str(native_png)]}}, reps=8)
    rng=random.Random(42)""",
    )
    source = replace(
        source,
        """                        path=d/('pf.png' if tool=='pf' else 'native.png'); h=path.read_bytes()[:24]
                        assert h[:8]==b'\\x89PNG\\r\\n\\x1a\\n' and struct.unpack('>II',h[16:24])==(1280,720)""",
        """                        path = candidate_png if tool.startswith('pf') else native_png
                        assert pixels(path) == expected_pixels, 'screenshot pixels differ'
                        output_bytes = path.stat().st_size""",
    )
if inventory_runs:
    source = replace(
        source, "    rng=random.Random(42)",
        f"""    inventory_script = d/'inventory.pf'
    inventory_script.write_text('window list\\n' * {inventory_runs})
    add({case_name!r}, {{'pf run': p('run', str(inventory_script))}}, reps=8)

    rng=random.Random(42)""",
    )
source = replace(
    source,
    "    for name,tools,prep,verify,reps in cases:",
    f"""    reference = d / 'pf-reference'
    for name,tools,prep,verify,reps in cases:
        if {selected_cases!r} and name not in {selected_cases!r}:
            continue
        reps = {int(reps) if reps else 'reps'}
        if reference.is_file():
            candidate = next(label for label, command in tools.items() if command[0] == pf)
            if {bool(case_name)!r} and os.environ.get('PF_BATCH_BENCH_SCREEN') == 'true':
                tools = {{candidate: tools[candidate]}}
            tools['pf reference'] = [str(reference), *tools[candidate][1:]]""",
)
source = replace(
    source,
    "                    if name=='clipboard read': assert r.stdout.rstrip(b'\\n')==b'Perfuncted fixture clipboard 123'",
    """                    if name in clipboard_text:
                        assert r.stdout == clipboard_text[name], 'selection bytes differ'""",
)
source = replace(source, "r.stderr.decode(errors='replace')[:180]", "r.stderr.decode(errors='replace')[-350:]")
source = replace(
    source,
    "                try:\n                    prep(); before=len(ev()); t=time.perf_counter_ns(); r=run(tools[tool],env); elapsed=(time.perf_counter_ns()-t)/1e6",
    """                elapsed = None
                completion = None
                observed_ms = None
                cpu_ms = None
                user_cpu_ms = system_cpu_ms = None
                error = None
                host_before = None
                failure_phase = 'setup'
                output_bytes = None
                run_env = env
                parallelism = os.environ.get('PF_BENCH_CANDIDATE_GOMAXPROCS', '')
                if tools[tool][0] == pf and parallelism:
                    run_env = dict(env, GOMAXPROCS=parallelism)
                try:
                    prep(); before=logfile.stat().st_size
                    host_before = host_pressure()
                    usage_before = resource.getrusage(resource.RUSAGE_CHILDREN)
                    t=time.monotonic_ns()
                    failure_phase = 'operation'
                    try:
                        r=run(tools[tool],run_env)
                    finally:
                        elapsed=(time.monotonic_ns()-t)/1e6
                        usage_after = resource.getrusage(resource.RUSAGE_CHILDREN)
                        user_cpu_ms = 1000 * (usage_after.ru_utime - usage_before.ru_utime)
                        system_cpu_ms = 1000 * (usage_after.ru_stime - usage_before.ru_stime)
                        cpu_ms = user_cpu_ms + system_cpu_ms""",
)
source = replace(
    source, "                    verify(before)",
    """                    observed = verify(before)
                    if observed is not None:
                        observed_ms = max(elapsed, (observed - t) / 1e6)""",
)
source = replace(
    source,
    "                    if i: samples[tool].append(round(elapsed,3))",
    """                    completion = (time.monotonic_ns()-t)/1e6
                    if i: samples[tool].append(round(elapsed,3))""",
)
source = replace(
    source,
    "                except Exception as ex: errors[tool].append(str(ex)[:200])",
    """                except Exception as ex:
                    error = f'{type(ex).__name__}: {ex}'[:400]
                    errors[tool].append(error)
                finally:
                    with (d/'attempts.jsonl').open('a') as attempts:
                        attempts.write(json.dumps(dict(test=name, tool=tool, iteration=i,
                            warmup=i == 0, command_ms=elapsed, observed_ms=observed_ms,
                            verified_ms=completion, cpu_ms=cpu_ms,
                            user_cpu_ms=user_cpu_ms, system_cpu_ms=system_cpu_ms,
                            host_before=host_before, host_after=host_pressure(),
                            output_bytes=output_bytes, gomaxprocs=run_env.get('GOMAXPROCS'), error=error,
                            failure_phase=failure_phase if error else None)) + '\\n')""",
)
source = replace(source, "    rng=random.Random(42)",
                 "    rng=random.Random(int(os.environ.get('PF_BENCH_ORDER_SEED', '42')))")
script.write_text((pathlib.Path(__file__).resolve().parent / "host_pressure.py").read_text() + "\n" + source)
