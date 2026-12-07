#!/usr/bin/env python3
"""Benchmark every visible Cobra command's help and isolated X11 operations.

Help coverage is not operation coverage. Unknown operations are explicitly
listed, never silently counted as a successful desktop test.
"""
import argparse
import base64
from contextlib import ExitStack, contextmanager
import csv
import ctypes
import hashlib
import json
import mmap
import os
from pathlib import Path
import random
import re
import resource
import select
import shutil
import signal
import socket
import statistics
import struct
import subprocess as sp
import tempfile
import time
import zlib
from x11_fixture import setup_authority
from host_pressure import host_pressure

HERE = Path(__file__).resolve().parent
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--binary", required=True, type=Path)
parser.add_argument("--reference", type=Path, help="alternate binary for interleaved comparisons")
parser.add_argument("--single-build", action="store_true", help="use the reference for fixture setup only")
parser.add_argument("--out", required=True, type=Path)
parser.add_argument("--reps", type=int, default=5)
scope = parser.add_mutually_exclusive_group()
scope.add_argument("--help-only", action="store_true")
scope.add_argument("--operation-only", action="store_true", help="skip repeated help timings")
parser.add_argument("--case", action="append", help="command path with optional #VARIANT; repeat to reuse the fixture")
parser.add_argument("--compact", action="store_true", help="print timings for the selected commands only")
parser.add_argument("--record-failures", action="store_true",
                    help="report failed operations in trial evidence without failing the grouped runner")
parser.add_argument("--ocr-layout", choices=("sparse", "dense"), default="sparse",
                    help="text density for the find text workload")
parser.add_argument("--legacy-x11-title", action="store_true",
                    help="verify window active with only a legacy WM_NAME property")
parser.add_argument("--lifecycle-background", type=int, choices=(0, 24), default=0,
                    help="number of additional managed clients for window lifecycle workloads")
parser.add_argument("--a11y-background", type=int, choices=(0, 24), default=0,
                    help="number of additional AT-SPI provider processes")
parser.add_argument("--a11y-controls", type=int, choices=(0, 24), default=0,
                    help="number of additional controls in the target accessible tree")
parser.add_argument("--exact-a11y-result", action="store_true",
                    help="compare the complete a11y apps, find or tree result against the reference output")
parser.add_argument("--executable-cache", choices=("normal", "warm", "cold"), default="normal",
                    help="verify cache residency of a private executable copy before each trial")
parser.add_argument("--x11-capture-size", choices=("1920x1080", "3840x2160"),
                    help="run only verified PNG capture variants on a larger Xvfb display")
parser.add_argument("--matched-session-owner", action="store_true",
                    help="time each stop client with an owner from the same build")
args = parser.parse_args()
if args.reps < 1:
    parser.error("--reps must be positive")
if args.compact and not args.case:
    parser.error("--compact requires --case")
if args.executable_cache != "normal" and not args.case:
    parser.error("--executable-cache requires --case")
requested = {}
for case in args.case or ():
    name, separator, variant = case.partition("#")
    path = tuple(name.split())
    if not path or (separator and not variant):
        parser.error(f"invalid case: {case!r}")
    requested.setdefault(path, set()).add(variant if separator else None)
selected = set(requested) if requested else None
if args.matched_session_owner and (selected != {("session", "stop")} or args.help_only):
    parser.error("--matched-session-owner requires only the live session stop case")
if args.x11_capture_size and (args.help_only or not requested or any(
        path not in (("screen", "grab"), ("screen", "grab-region")) or variants != {"X11 pixel parity"}
        for path, variants in requested.items())):
    parser.error("--x11-capture-size requires selected X11 pixel parity PNG captures")
x11_size = args.x11_capture_size or "1280x720"
x11_width, x11_height = map(int, x11_size.split("x"))
if args.legacy_x11_title and (selected != {("window", "active")} or args.help_only):
    parser.error("--legacy-x11-title requires the live window active case")
exact_cases = {("a11y", "apps"), ("a11y", "find"), ("a11y", "tree")}
if args.exact_a11y_result and (not selected or not selected & exact_cases or not args.reference or args.help_only):
    parser.error("--exact-a11y-result requires a live a11y apps, find or tree case with --reference")
out = args.out.resolve()
out.mkdir(parents=True, exist_ok=False)
binaries = {"candidate": str(args.binary.resolve())}
if args.reference:
    binaries["reference"] = str(args.reference.resolve())
for binary in binaries.values():
    if not os.access(binary, os.X_OK):
        parser.error(f"not executable: {binary}")
order_seed = int(os.environ.get("PF_BENCH_ORDER_SEED", "42"))
rng = random.Random(order_seed)
env = os.environ.copy()
for key in ("DISPLAY", "WAYLAND_DISPLAY", "WAYLAND_SOCKET", "SWAYSOCK", "XAUTHORITY",
            "DBUS_SESSION_BUS_ADDRESS", "KDE_FULL_SESSION", "XDG_CURRENT_DESKTOP",
            "GNOME_DESKTOP_SESSION_ID", "AT_SPI_BUS", "ATSPI_BUS_ADDRESS",
            "AT_SPI_BUS_ADDRESS", "DBUS_STARTER_ADDRESS", "DBUS_STARTER_BUS_TYPE",
            "GTK_MODULES", "PF_TRACE_ACTIONS", "PF_TRACE_DELAY",
            "PF_X11_INPUT_DELAY", "PF_WAYLAND_KEY_DELAY"):
    env.pop(key, None)
env.update(LC_ALL="C", XDG_SESSION_TYPE="x11", GDK_BACKEND="x11", NO_AT_BRIDGE="1")
records = []
peer_tools = {}
executable_copies = {}
raw = (out / "trials.jsonl").open("w", buffering=1)
metadata = {k: {"sha256": hashlib.file_digest(open(v, "rb"), "sha256").hexdigest(), "path": v}
            for k, v in binaries.items()}
(out / "metadata.json").write_text(json.dumps({"binaries": metadata, "repetitions": args.reps,
    "seed": order_seed, "ocr_layout": args.ocr_layout, "lifecycle_background": args.lifecycle_background,
    "a11y_background": args.a11y_background, "a11y_controls": args.a11y_controls,
    "exact_a11y_result": args.exact_a11y_result,
    "executable_cache": args.executable_cache,
    "legacy_x11_title": args.legacy_x11_title, "matched_session_owner": args.matched_session_owner,
    "x11_capture_dimensions": x11_size,
    "host": os.uname()._asdict() if hasattr(os.uname(), "_asdict") else list(os.uname()),
    "timing": {
        "duration_ms": "time through command completion or stream teardown",
        "observed_ms": "time until an explicit stream or application event",
        "cpu_ms": "user and system CPU time of the measured child command",
        "user_cpu_ms": "user CPU time of the measured child command",
        "system_cpu_ms": "system CPU time of the measured child command",
        "major_faults": "major page faults charged to the measured child command",
        "verified_ms": "time through final semantic verification",
    }}, indent=2) + "\n")

def call(cmd, timeout=10, **kw):
    return sp.run(cmd, env=env, capture_output=True, timeout=timeout, **kw)

def checked(cmd, **kw):
    r = call(cmd, **kw)
    if r.returncode:
        raise RuntimeError(f"{cmd[0]}: {r.stderr.decode(errors='replace')[:400]}")
    return r.stdout

def prepare_executable(source, row):
    if args.executable_cache == "normal":
        return source
    copy = executable_copies.get(source)
    if copy is None:
        directory = out / "executables" / str(len(executable_copies))
        directory.mkdir(parents=True)
        copy = directory / Path(source).name
        shutil.copy2(source, copy)
        with copy.open("rb") as file:
            os.fsync(file.fileno())
        executable_copies[source] = copy
    row["executable_copy"] = str(copy)
    page_size = mmap.PAGESIZE
    with copy.open("rb") as file:
        stat = os.fstat(file.fileno())
        length = stat.st_size
        row["executable_identity"] = {"device": stat.st_dev, "inode": stat.st_ino, "size": length}
        pages = (length + page_size - 1) // page_size
        cold = args.executable_cache == "cold"
        wanted = 0 if cold else pages
        checks = []
        libc = ctypes.CDLL(None, use_errno=True)
        # A just-exited child can still hold references to executable pages.
        # Leave time for release before retrying cold setup. Keep every cache
        # observation and start the operation timer only after verification.
        for delay in (0, 0.002, 0.008, 0.025, 0.065) if cold else (0,):
            if delay:
                time.sleep(delay)
            if cold:
                os.posix_fadvise(file.fileno(), 0, 0, os.POSIX_FADV_DONTNEED)
            with mmap.mmap(file.fileno(), length, access=mmap.ACCESS_COPY) as mapping:
                if not cold:
                    _ = mapping[::page_size]
                with memoryview(mapping) as memory:
                    address = ctypes.addressof(ctypes.c_char.from_buffer(memory))
                residency = (ctypes.c_ubyte * pages)()
                if libc.mincore(ctypes.c_void_p(address), ctypes.c_size_t(length), residency) != 0:
                    errno = ctypes.get_errno()
                    raise OSError(errno, os.strerror(errno))
            resident = sum(page & 1 for page in residency)
            checks.append(resident)
            if resident == wanted:
                break
        row["executable_residency_checks"] = checks
    row["executable_pages"] = pages
    row["executable_resident_pages"] = resident
    if resident != wanted:
        raise RuntimeError(f"executable cache is {resident}/{pages} pages, expected {wanted}/{pages}")
    return str(copy)

def inventory(binary):
    result = set()
    def visit(path):
        if path in result:
            return
        result.add(path)
        s = checked([binary, *path, "--help"]).decode(errors="replace")
        match = re.search(r"^Available Commands:\n(.*?)(?:\n\n|\Z)", s, re.M | re.S)
        if match and path != ("help",):
            for line in match[1].splitlines():
                m = re.match(r"^\s{2}([a-zA-Z0-9_-]+)\s+", line)
                if m:
                    child = (*path, m[1])
                    if selected is None or any(child == case[:len(child)] for case in selected):
                        visit(child)
    visit(())
    return result

trees = {k: inventory(v) for k, v in binaries.items()}
paths = sorted(set.union(*trees.values()))
if selected is not None:
    unknown = selected.difference(paths)
    if unknown:
        parser.error("unknown command path: " + ", ".join(" ".join(case) for case in sorted(unknown)))
    paths = sorted(selected)
(out / "inventory.json").write_text(json.dumps({k: [list(p) for p in sorted(v)] for k, v in trees.items()}, indent=2)+"\n")

def trial(label, command, argv, scope, verify, prep=lambda: None, iteration=0, timeout=10, variant=None,
          stream=None, executable=None):
    row = {"binary": label, "command": " ".join(command) or "<root>",
           "scope": scope, "iteration": iteration, "warmup": iteration == 0,
           "variant": variant, "ok": False, "duration_ms": None}
    if callable(argv):
        row["argv_key"] = list(command)
    phase = "setup"
    try:
        prep()
        if callable(argv):
            argv = argv()
        row["argv"] = list(argv)
        if executable is not None:
            row["executable"] = executable
        cmd = [prepare_executable(executable or binaries[label], row), *argv]
        row["host_before"] = host_pressure()
        before_usage = resource.getrusage(resource.RUSAGE_CHILDREN)
        phase = "operation"
        start = time.perf_counter_ns()
        try:
            if stream is None:
                r = call(cmd, timeout=timeout)
            else:
                r, delivered = stream(cmd, timeout)
                if delivered is not None:
                    row["observed_ms"] = (delivered - start)/1e6
        finally:
            row["duration_ms"] = (time.perf_counter_ns() - start)/1e6
            after_usage = resource.getrusage(resource.RUSAGE_CHILDREN)
            row["user_cpu_ms"] = 1000 * (after_usage.ru_utime - before_usage.ru_utime)
            row["system_cpu_ms"] = 1000 * (after_usage.ru_stime - before_usage.ru_stime)
            row["cpu_ms"] = row["user_cpu_ms"] + row["system_cpu_ms"]
            row["major_faults"] = after_usage.ru_majflt - before_usage.ru_majflt
            row["involuntary_switches"] = after_usage.ru_nivcsw - before_usage.ru_nivcsw
        row.update(exit_code=r.returncode, stdout_bytes=len(r.stdout),
                   stdout_sha256=hashlib.sha256(r.stdout).hexdigest())
        if r.returncode:
            raise RuntimeError("exit %d: %s" % (r.returncode, r.stderr.decode(errors="replace")[-500:]))
        verified_event = verify(r.stdout)
        if type(verified_event) is int:
            require(start <= verified_event <= time.perf_counter_ns(), "fixture timestamp outside trial")
            row["observed_ms"] = (verified_event - start)/1e6
        row["verified_ms"] = (time.perf_counter_ns() - start)/1e6
        row["ok"] = True
    except Exception as exc:
        row.setdefault("argv", list(command))
        row["error"] = str(exc) or type(exc).__name__
        row["failure_phase"] = phase
        if isinstance(exc, sp.TimeoutExpired) and exc.stderr:
            row["stderr_tail"] = exc.stderr[-500:].decode(errors="replace")
    row["host_after"] = host_pressure()
    records.append(row)
    raw.write(json.dumps(row)+"\n")

def benchmark(path, argv, scope, verify, prep=lambda: None, timeout=10, variant=None, stream=None, peer=None,
              prepare_arm=None):
    labels = [k for k in binaries if path in trees[k] and (not args.single_build or k == "candidate")]
    if peer is not None:
        peer_name, peer_argv, peer_verify, peer_stream = peer
        executable, *peer_args = peer_argv
        if len(peer_args) == 1 and callable(peer_args[0]):
            peer_args = peer_args[0]
        if executable not in peer_tools:
            with open(executable, "rb") as f:
                peer_tools[executable] = hashlib.file_digest(f, "sha256").hexdigest()
        labels.append(peer_name)
    for i in range(args.reps+1):
        rng.shuffle(labels)
        for k in labels:
            if peer is not None and k == peer_name:
                trial(k, path, peer_args, scope, peer_verify, prep, i, timeout, variant,
                      peer_stream, executable=executable)
            else:
                trial(k, path, argv, scope, verify, (lambda: prepare_arm(k)) if prepare_arm else prep,
                      i, timeout, variant, stream)

def require(pred, msg):
    if not pred:
        raise AssertionError(msg)

if not args.operation_only:
    for path in paths:
        benchmark(path, [*path, "--help"], "help", lambda b: require(b"Usage:" in b, "missing Usage"))

if not args.help_only and ("version",) in paths:
    def verify_version(stdout):
        require(re.fullmatch(rb"pf [^\n]+\n  commit:  [^\n]+\n  date:    [^\n]+\n  builtBy: [^\n]+\n", stdout),
                "incomplete version report")

    benchmark(("version",), ["version"], "operation", verify_version)

if not args.help_only and ("docs",) in paths:
    with tempfile.TemporaryDirectory(prefix="pf-docs-") as directory:
        dest = Path(directory) / "markdown"
        argv = ["docs", "--dir", str(dest)]

        def docs_manifest():
            return {p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in sorted(dest.glob("*.md"))}

        def reset_docs():
            if dest.exists():
                shutil.rmtree(dest)

        manifests = {}
        for label, binary in binaries.items():
            if ("docs",) not in trees[label]:
                continue
            reset_docs()
            checked([binary, *argv])
            manifests[label] = docs_manifest()
            require({"pf.md", "pf_docs.md"} <= manifests[label].keys(), "missing root or docs page")
        (out / "docs-manifest.json").write_text(json.dumps(manifests, indent=2) + "\n")

        active_label = [None]
        def prepare_arm(label):
            active_label[0] = label
            reset_docs()

        def verify_docs(stdout):
            require(stdout == f"Documentation generated in {dest}\n".encode(), "incorrect docs receipt")
            actual = docs_manifest()
            active_manifest = manifests[active_label[0]]
            changed = sorted(name for name in actual.keys() | active_manifest.keys()
                             if actual.get(name) != active_manifest.get(name))
            require(not changed, f"markdown output differs in {len(changed)} pages: {', '.join(changed[:6])}")

        benchmark(("docs",), argv, "operation", verify_docs, variant="write complete Markdown tree",
                  prepare_arm=prepare_arm)

named_controls = ("inspect", "attach", "stop")
named_paths = {("session", operation) for operation in ("start", *named_controls)}
if not args.help_only and named_paths.intersection(paths) and all(
        shutil.which(exe) for exe in ("sway", "dbus-daemon", "swaymsg")):
    @contextmanager
    def named_owner(cmd, timeout):
        logs = out/"named-start.log"
        label = "pf-bench-" + os.urandom(8).hex()
        with tempfile.TemporaryDirectory(prefix="pf-named-") as directory, logs.open("ab") as log:
            runtime = dict(env, HOME=directory, XDG_RUNTIME_DIR=directory, XDG_SESSION_TYPE="wayland",
                           XDG_CONFIG_HOME=directory+"/config", XDG_CACHE_HOME=directory+"/cache",
                           XDG_STATE_HOME=directory+"/state", XDG_DATA_HOME=directory+"/data")
            with sp.Popen([*cmd, "--name", label], env=runtime, stdout=sp.PIPE, stderr=log) as owner:
                try:
                    output = bytearray()
                    deadline = time.monotonic() + timeout
                    while output.count(b"\n") < 3 and len(output) < 16384:
                        remaining = deadline - time.monotonic()
                        if remaining <= 0 or not select.select([owner.stdout], [], [], remaining)[0]:
                            raise TimeoutError("named session did not report readiness")
                        data = os.read(owner.stdout.fileno(), 4096)
                        if not data:
                            raise RuntimeError("named session exited before readiness")
                        output.extend(data)
                    ready = time.perf_counter_ns()
                    def control(operation):
                        return json.loads(sp.check_output(
                            [cmd[0], "session", operation, label, "--output", "json"],
                            env=runtime, timeout=timeout))
                    attached = control("attach")
                    require(attached["name"] == label and attached["state"] == "ready",
                            "named owner identity mismatch")
                    named_env = attached["environment"]
                    xdg_dir = Path(named_env["XDG_RUNTIME_DIR"])
                    require(xdg_dir.name.startswith("perfuncted-xdg-"), "not a managed runtime")
                    with socket.socket(socket.AF_UNIX) as conn:
                        conn.settimeout(1)
                        conn.connect(str(xdg_dir/named_env["WAYLAND_DISPLAY"]))
                    sockets = list(xdg_dir.glob("sway-ipc.*.sock"))
                    require(len(sockets) == 1, "missing private Sway IPC socket")
                    displays = json.loads(sp.check_output(
                        ["swaymsg", "-s", str(sockets[0]), "-t", "get_outputs"], env=runtime, timeout=timeout))
                    require(any(row["active"] and row["rect"]["width"] == 1024
                                and row["rect"]["height"] == 768 for row in displays),
                            "requested headless output was not active")
                    yield owner, runtime, attached, control, output, ready
                finally:
                    if owner.poll() is None:
                        owner.send_signal(signal.SIGINT)
                        try:
                            owner.wait(timeout=4)
                        except sp.TimeoutExpired:
                            owner.kill()
                            owner.wait()

    def verify_named_stop(stopped, attached, owner, timeout):
        require(stopped == {"name": attached["name"], "id": attached["id"], "state": "stopped"},
                "wrong stop acknowledgment")
        require(owner.wait(timeout=timeout) == 0, "named owner failed during stop")
        require(not Path(attached["environment"]["XDG_RUNTIME_DIR"]).exists(), "named runtime survived stop")

    def named_start(cmd, timeout):
        with named_owner(cmd, timeout) as (owner, _, attached, control, output, ready):
            verify_named_stop(control("stop"), attached, owner, timeout)
            return sp.CompletedProcess(cmd, owner.returncode, output, b""), ready

    if ("session", "start") in paths:
        benchmark(("session", "start"), ["session", "start"], "operation", lambda _: None,
                  timeout=12, variant="named headless readiness and verified stop", stream=named_start)

    def benchmark_named_controls():
        owner_binary = binaries.get("reference", binaries["candidate"])
        timeout = 12
        with ExitStack() as fixture:
            owner = runtime = attached = control = None

            def start_owner(binary=owner_binary):
                nonlocal owner, runtime, attached, control
                owner, runtime, attached, control, _, _ = fixture.enter_context(
                    named_owner([binary, "session", "start"], timeout))

            def ensure_owner():
                if owner is None:
                    start_owner()
                require(owner.poll() is None, "named fixture exited before the client command")

            def run_client(cmd, limit):
                return sp.run(cmd, env=runtime, capture_output=True, timeout=limit), None

            def args_for(operation):
                return ["session", operation, attached["name"], "--output", "json"]

            try:
                if ("session", "inspect") in paths:
                    def verify_inspect(payload):
                        expected = {key: attached[key] for key in ("name", "id", "state")}
                        require(json.loads(payload) == expected, "wrong inspect identity or state")

                    benchmark(("session", "inspect"), lambda: args_for("inspect"), "operation", verify_inspect,
                              ensure_owner, timeout, stream=run_client)
                if ("session", "attach") in paths:
                    def verify_attach(payload):
                        require(json.loads(payload) == attached, "wrong attach identity, state or environment")

                    benchmark(("session", "attach"), lambda: args_for("attach"), "operation", verify_attach,
                              ensure_owner, timeout, stream=run_client)
            finally:
                if owner is not None and owner.poll() is None:
                    verify_named_stop(control("stop"), attached, owner, timeout)
            if ("session", "stop") in paths:
                def fresh_owner(label):
                    fixture.close()
                    start_owner(binaries[label] if args.matched_session_owner else owner_binary)

                def verify_stop(payload):
                    verify_named_stop(json.loads(payload), attached, owner, timeout)

                benchmark(("session", "stop"), lambda: args_for("stop"), "operation", verify_stop,
                          timeout=timeout, stream=run_client, prepare_arm=fresh_owner)

    if named_paths.intersection(paths) - {("session", "start")}:
        benchmark_named_controls()

recover_path = ("session", "recover")
if not args.help_only and recover_path in paths:
    def benchmark_named_recovery():
        with tempfile.TemporaryDirectory(prefix="pf-recovery-") as directory:
            helper = str(Path(directory)/"named-recovery-fixture")
            checked(["go", "build", "-o", helper, str(HERE/"named_recovery_fixture.go")],
                    timeout=30, cwd=HERE.parent.parent)
            label = None
            entry = None
            remaining = set()

            def prepare():
                nonlocal label, entry
                label = "pf-bench-" + os.urandom(8).hex()
                entry = Path(os.fsdecode(checked([helper, "create", label]).rstrip(b"\n")))
                remaining.add(label)
                require(entry.name == label and (entry/"record").is_file(), "missing published stale reservation")

            def verify(payload):
                require(json.loads(payload) == {"name": label, "state": "recovered", "id": ""},
                        "wrong recovery receipt")
                try:
                    entry.lstat()
                except FileNotFoundError:
                    remaining.remove(label)
                else:
                    raise AssertionError("recovered reservation still exists")

            try:
                benchmark(recover_path, lambda: [*recover_path, label, "--output", "json"],
                          "operation", verify, prepare, variant="published stale reservation")
            finally:
                for label in sorted(remaining):
                    checked([helper, "clean", label])

    benchmark_named_recovery()

if not args.help_only and (selected is None or selected.difference(named_paths | {recover_path, ("docs",), ("version",)})):
    # Use a private X11 server and disposable HOME/runtime. Never direct input,
    # clipboard mutation, window operations or session checks to the live desktop.
    for exe in ("Xvfb", "openbox", "xdotool", "xclip", "xsetroot"):
        if not shutil.which(exe):
            raise SystemExit("missing X11 fixture dependency: "+exe)
    with tempfile.TemporaryDirectory(prefix="pf-command-") as temp:
        env.update(HOME=temp, XDG_RUNTIME_DIR=temp, XDG_CONFIG_HOME=temp+"/config",
                   XDG_STATE_HOME=temp+"/state", XDG_DATA_HOME=temp+"/data",
                   XDG_CACHE_HOME=temp+"/cache", XDG_CURRENT_DESKTOP="Openbox",
                   BENCH_LOG=str(out/"fixture.events"))
        env["XAUTHORITY"] = setup_authority(temp)
        children = []
        def spawn(cmd, log):
            with (out/log).open("wb") as f:
                p = sp.Popen(cmd, env=env, stdout=f, stderr=f)
            children.append(p)
            return p
        def wait_for(fn, sec=1.5):
            deadline = time.monotonic()+sec
            while time.monotonic()<deadline:
                result = fn()
                if result:
                    return result
                time.sleep(.01)
            raise AssertionError("fixture verification timed out")
        def events():
            path = out/"fixture.events"
            if not path.exists():
                return []
            return [json.loads(line) for line in path.read_text().splitlines() if line.startswith("[") and line.endswith("]")]
        def mousepos():
            s = checked(["xdotool","getmouselocation","--shell"]).decode()
            v = dict(line.split("=",1) for line in s.splitlines())
            return int(v["X"]),int(v["Y"])
        try:
            with (out/"Xvfb.log").open("wb") as f:
                x = sp.Popen(["Xvfb","-displayfd","1","-screen","0",x11_size+"x24","-nolisten","tcp","-noreset",
                              "-auth",env["XAUTHORITY"]],
                             env=env, stdout=sp.PIPE, stderr=f)
            children.append(x)
            number = x.stdout.readline().decode().strip()
            require(number.isdecimal(), "Xvfb did not return display")
            env["DISPLAY"]=":"+number
            spawn(["openbox"], "openbox.log")
            time.sleep(.3)
            checked(["xsetroot","-solid","#123456"])
            if any(path in paths for path in (("screen", "grab"), ("screen", "grab-region"))):
                # Keep the focused GTK entry static across pixel-parity trials.
                settings = Path(env["XDG_CONFIG_HOME"])/"gtk-3.0"/"settings.ini"
                settings.parent.mkdir(parents=True, exist_ok=True)
                settings.write_text("[Settings]\ngtk-cursor-blink=false\n")
            fixture = HERE/"recipes/fixture-reset.py"
            spawn([os.sys.executable,str(fixture)],"fixture.log")
            wait_for(lambda:any(e[0]=="geometry" for e in events()),5)
            wid=checked(["xdotool","search","--onlyvisible","--name","^PF Benchmark Fixture$"]).decode().splitlines()[0]
            checked(["xdotool","windowactivate","--sync",wid])
            checked(["xdotool","windowmove",wid,"100","100"])
            time.sleep(.1)
            title="PF Benchmark Fixture"
            def selected_case(path, variant=None):
                p=tuple(path.split())
                variants = requested.get(p, {None})
                return p in paths and (None in variants or variant in variants)
            def op(path, more, verify, prep=lambda:None, timeout=10, variant=None, stream=None, peer=None):
                if selected_case(path, variant):
                    p=tuple(path.split())
                    argv = more if callable(more) else [*p,*more]
                    benchmark(p,argv,"operation",verify,prep,timeout,variant,stream,peer)
            def contains(text):
                return lambda b: require(text in b,"expected output: "+repr(text))
            def eq(value):
                return lambda b: require(b.strip()==value,"unexpected output: "+repr(b[:200]))
            def png(w,h):
                return lambda b: require(b.startswith(b"\x89PNG\r\n\x1a\n") and struct.unpack(">II",b[16:24])==(w,h),
                                         "PNG signature/dimensions")
            def recthash(b):
                require(re.fullmatch(rb"[0-9a-fA-F]{8}",b.strip()) is not None,"invalid hash")
            def reset_text():
                before=len(events())
                (out/"fixture.events.reset").touch()
                wait_for(lambda:any(e[0]=="reset" for e in events()[before:]))
            def text_is(s):
                return lambda b: wait_for(lambda: any(e[0]=="text" and e[1]==s for e in events()[mark[0]:]))
            mark=[0]
            def mark_events():
                mark[0]=len(events())
            def prep_text():
                reset_text()
                mark_events()
            def event_count(kind,count=1):
                return lambda b: wait_for(lambda:sum(e[0]==kind for e in events()[mark[0]:])>=count)
            def move_prep():
                checked(["xdotool","mousemove","300","250"])
                mark_events()
            def click_prep():
                checked(["xdotool","mousemove","200","230"])
                mark_events()
            op("info",[],contains(b"Capabilities"))
            op("session type",[],contains(b"host"))
            def verify_x11_outputs(payload):
                rows = [(entry["name"], entry["geometry"], entry["resolution_w"], entry["resolution_h"],
                         entry["primary"], entry["available"]) for entry in map(json.loads, payload.splitlines())]
                require(rows == [("screen", dict(x=0, y=0, w=1280, h=720), 1280, 720, False, True)],
                        f"unexpected Xvfb outputs: {rows}")

            def verify_xrandr_outputs(payload):
                connected = [line for line in payload.splitlines() if b" connected " in line]
                require(len(connected) == 1 and
                        re.match(rb"^screen connected 1280x720\+0\+0 ", connected[0]) is not None and
                        re.search(rb"^\s+1280x720\s+\S+\*", payload, re.M) is not None,
                        f"unexpected xrandr output: {connected}")

            xrandr = shutil.which("xrandr")
            output_peer = ("xrandr", [xrandr, "--current", "--query"], verify_xrandr_outputs, None) if xrandr else None
            op("output list", ["--output", "json"], verify_x11_outputs, peer=output_peer)
            op("window list",["--output","json"],contains(title.encode()))
            if args.legacy_x11_title:
                checked(["xprop", "-id", wid, "-remove", "_NET_WM_NAME"])
                checked(["xprop", "-id", wid, "-f", "WM_NAME", "8s", "-set", "WM_NAME", title])
                modern = checked(["xprop", "-id", wid, "_NET_WM_NAME"])
                legacy = checked(["xprop", "-id", wid, "WM_NAME"])
                require(b"not found" in modern, "the modern title property must be absent")
                require(legacy.strip() == f'WM_NAME(STRING) = "{title}"'.encode(),
                        "the legacy STRING title must match the fixture")
            active_title = eq(title.encode())
            op("window active",[],active_title,
               peer=("xdotool", [shutil.which("xdotool"), "getactivewindow", "getwindowname"], active_title, None))
            op("window active-info",[],contains(title.encode()))
            op("window find",["title="+title,"--json"],contains(title.encode()))
            op("window find-by-title",[title],contains(title.encode()))
            geometry_variant = "X11 verified frame"
            if selected_case("window get-geometry", geometry_variant):
                client = checked(["xwininfo", "-id", wid])
                extents = checked(["xprop", "-id", wid, "_NET_FRAME_EXTENTS"])
                (out/"frame-client.xwininfo").write_bytes(client)
                (out/"frame-extents.xprop").write_bytes(extents)

                def geometry_field(label):
                    match = re.search(rb"^ +"+label+rb": +(-?[0-9]+)$", client, re.M)
                    require(match is not None, f"missing {label!r} in xwininfo")
                    return int(match[1])

                frame = re.fullmatch(rb"_NET_FRAME_EXTENTS\(CARDINAL\) = ([0-9]+), ([0-9]+), ([0-9]+), ([0-9]+)", extents.strip())
                require(frame is not None, "Openbox frame extents are missing")
                left, right, top, bottom = map(int, frame.groups())
                expected_frame = dict(x=geometry_field(b"Absolute upper-left X")-left,
                                      y=geometry_field(b"Absolute upper-left Y")-top,
                                      w=geometry_field(b"Width")+left+right,
                                      h=geometry_field(b"Height")+top+bottom)

                def verify_frame(payload):
                    require(json.loads(payload) == dict(title=title, geometry=expected_frame),
                            f"unexpected X11 frame: {payload[:200]!r}")

                op("window get-geometry",["--id",wid,"--output","json"],verify_frame,variant=geometry_variant)
            op("window is-visible",[title],lambda b:require(bool(b.strip()),"missing visibility result"))
            op("window wait-for",["title="+title,"--timeout","1s"],contains(title.encode()))
            if {("window", "activate"), ("window", "activate-id")}.intersection(paths) and shutil.which("xmessage"):
                focus_decoy = spawn(["xmessage", "-title", "PF Focus Decoy", "Focus before each attempt"], "focus-decoy.log")
                decoy_match = "^PF Focus Decoy$"

                def decoy_window():
                    return call(["xdotool", "search", "--onlyvisible", "--name", decoy_match]).stdout.strip()

                decoy_id = wait_for(decoy_window).decode()
                xdotool = shutil.which("xdotool")

                def active_id():
                    return checked([xdotool, "getactivewindow"]).strip()

                def reset_focus():
                    checked([xdotool, "windowactivate", "--sync", decoy_id])
                    require(active_id() == decoy_id.encode(), "focus decoy never became active")

                def verify_focus(_):
                    require(active_id() == wid.encode(), "focus did not reach the target")

                op("window activate-id", [wid], verify_focus, reset_focus,
                   peer=("xdotool", [xdotool, "windowactivate", "--sync", wid], verify_focus, None))
                op("window activate", ["--window", title], verify_focus, reset_focus,
                   peer=("xdotool", [xdotool, "search", "--onlyvisible", "--name", "^"+re.escape(title)+"$",
                                     "windowactivate", "--sync", "%1"], verify_focus, None))
                focus_decoy.terminate()
                focus_decoy.wait(timeout=2)
            lifecycle_paths = {("window", name) for name in (
                "resize", "minimize", "maximize", "fullscreen", "unfullscreen",
                "close", "close-id", "wait-close",
            )} | {("launch",)}
            if lifecycle_paths.intersection(paths) and all(shutil.which(tool) for tool in ("xmessage", "xprop")):
                if args.lifecycle_background:
                    background = """
import sys
import gi
gi.require_version("Gtk", "3.0")
from gi.repository import Gtk
windows = []
for i in range(int(sys.argv[1])):
    window = Gtk.Window(title=f"PF Background Client {i:02d}")
    window.set_default_size(160, 96)
    window.show_all()
    windows.append(window)
Gtk.main()
"""
                    spawn([os.sys.executable, "-c", background, str(args.lifecycle_background)], "background-clients.log")
                    def background_managed():
                        ids = call(["xdotool", "search", "--onlyvisible", "--name",
                                    "^PF Background Client [0-9][0-9]$"]).stdout.split()
                        clients = re.findall(rb"0x([0-9a-fA-F]+)", checked(["xprop", "-root", "_NET_CLIENT_LIST"]))
                        return len(ids) == args.lifecycle_background and {int(i) for i in ids} <= {int(i, 16) for i in clients}
                    wait_for(background_managed, 5)
                lifecycle_title = "PF Lifecycle Fixture"
                lifecycle_match = "^" + lifecycle_title + "$"
                fixture_command = ["xmessage", "-title", lifecycle_title, "-geometry",
                                   "330x240+500+300", "-buttons", "Close", "Benchmark fixture"]
                close_fixture = """
import sys
import time
import gi
gi.require_version("Gtk", "3.0")
from gi.repository import Gtk

def record_close(_window, _event):
    print(f"closed {time.perf_counter_ns()}", flush=True)
    return False

window = Gtk.Window(title=sys.argv[1])
window.set_default_size(330, 240)
window.connect("delete-event", record_close)
window.connect("destroy", Gtk.main_quit)
window.show_all()
Gtk.main()
"""
                lifecycle_process = None
                lifecycle_native_id = None

                def lifecycle_ids():
                    return call(["xdotool", "search", "--name", lifecycle_match]).stdout.split()

                def lifecycle_id():
                    ids = lifecycle_ids()
                    require(len(ids)==1, f"expected one lifecycle window, got {ids}")
                    return ids[0].decode()

                def clear_lifecycle():
                    if lifecycle_process is not None and lifecycle_process.poll() is None:
                        lifecycle_process.terminate()
                        lifecycle_process.wait(timeout=2)
                    for identifier in lifecycle_ids():
                        checked(["xdotool", "windowclose", identifier.decode()])
                    wait_for(lambda:not lifecycle_ids())

                def open_lifecycle(command, log):
                    global lifecycle_process, lifecycle_native_id
                    clear_lifecycle()
                    lifecycle_process = spawn(command, log)
                    wait_for(lambda:len(lifecycle_ids())==1)
                    lifecycle_native_id = lifecycle_id()
                    wait_for(lambda: b"=" in window_property("_NET_FRAME_EXTENTS"))

                def prepare_lifecycle():
                    open_lifecycle(fixture_command, "window-lifecycle.log")

                def window_property(name):
                    return checked(["xprop", "-id", lifecycle_native_id, name])

                def states(*atoms, present=True):
                    return lambda _: wait_for(lambda:all(
                        (atom in window_property("_NET_WM_STATE")) == present for atom in atoms))

                def verify_resize(_):
                    def frame_size():
                        geom = checked(["xdotool","getwindowgeometry","--shell",lifecycle_id()])
                        width, height = (int(re.search(key + rb"=([0-9]+)", geom)[1])
                                         for key in (b"WIDTH", b"HEIGHT"))
                        extent = window_property("_NET_FRAME_EXTENTS").split(b"=", 1)[-1]
                        left, right, top, bottom = map(int, extent.split(b","))
                        return width + left + right, height + top + bottom
                    wait_for(lambda:frame_size()==(440,310))

                def prep_fullscreen():
                    prepare_lifecycle()
                    checked([binaries["reference"] if "reference" in binaries else binaries["candidate"],
                             "window","fullscreen","--id",lifecycle_id()])
                    states(b"_NET_WM_STATE_FULLSCREEN")(None)

                def prep_wait_close():
                    prepare_lifecycle()
                    spawn([os.sys.executable, "-c",
                           "import os, signal, sys, time; time.sleep(.08); os.kill(int(sys.argv[1]), signal.SIGTERM)",
                           str(lifecycle_process.pid)], "window-vanish.log")

                def lifecycle_gone(_):
                    wait_for(lambda:not lifecycle_ids())

                close_logs = 0
                close_log = None

                def prepare_graceful_close():
                    global close_logs, close_log
                    close_logs += 1
                    close_log = f"window-close-{close_logs:03d}.log"
                    open_lifecycle([os.sys.executable, "-c", close_fixture, lifecycle_title], close_log)
                    require(b"WM_DELETE_WINDOW" in window_property("WM_PROTOCOLS"),
                            "fixture cannot handle graceful close")
                    wait_for(lambda: int(lifecycle_native_id) in {
                        int(client, 16) for client in re.findall(
                            rb"0x[0-9a-fA-F]+", checked(["xprop", "-root", "_NET_CLIENT_LIST"]))
                    })

                def verify_graceful_close(_):
                    require(lifecycle_process.wait(timeout=2) == 0, "fixture terminated unsuccessfully")
                    lifecycle_gone(None)
                    close_events = re.findall(r"^closed ([0-9]+)$", (out/close_log).read_text(), re.MULTILINE)
                    require(len(close_events) == 1, "expected one application close event")
                    return int(close_events[0])

                def verify_pf_close(stdout):
                    require(stdout.strip() == f"close verified: {lifecycle_native_id}".encode(),
                            "missing verified close receipt")
                    return verify_graceful_close(stdout)

                op("window resize",["--title",lifecycle_title,"--w","440","--h","310"],
                   verify_resize,prepare_lifecycle)
                minimize = states(b"_NET_WM_STATE_HIDDEN")
                maximize = states(b"_NET_WM_STATE_MAXIMIZED_VERT", b"_NET_WM_STATE_MAXIMIZED_HORZ")
                fullscreen = states(b"_NET_WM_STATE_FULLSCREEN")
                unfullscreen = states(b"_NET_WM_STATE_FULLSCREEN", present=False)

                def prepare_fullscreen_target():
                    if lifecycle_process is None or lifecycle_process.poll() is not None:
                        prepare_lifecycle()
                    executable = shutil.which("wmctrl")
                    if executable is not None:
                        checked([executable, "-i", "-r", lifecycle_native_id, "-b", "remove,fullscreen"])
                    else:
                        reset = binaries.get("reference", binaries["candidate"])
                        checked([reset, "window", "unfullscreen", "--id", lifecycle_native_id])
                    unfullscreen(None)

                def wmctrl_state(change, verify):
                    executable = shutil.which("wmctrl")
                    if executable is None:
                        return None
                    return "wmctrl", [executable, "-F", "-r", lifecycle_title, "-b", change], verify, None

                op("window minimize",[lifecycle_title],minimize,prepare_lifecycle,variant="X11 window state",
                   peer=("xdotool", [shutil.which("xdotool"), "search", "--name", lifecycle_match,
                                     "windowminimize", "%1"], minimize, None))
                op("window maximize",[lifecycle_title],
                   maximize,prepare_lifecycle,variant="X11 window state",
                   peer=wmctrl_state("add,maximized_vert,maximized_horz", maximize))
                op("window fullscreen",[lifecycle_title],fullscreen,prepare_fullscreen_target,
                   variant="X11 window state",
                   peer=wmctrl_state("add,fullscreen", fullscreen))
                op("window unfullscreen",[lifecycle_title],unfullscreen,prep_fullscreen,
                   variant="X11 window state",
                   peer=wmctrl_state("remove,fullscreen", unfullscreen))
                wmctrl = shutil.which("wmctrl")
                title_close_peer = ("wmctrl", [wmctrl, "-F", "-c", lifecycle_title],
                                    verify_graceful_close, None) if wmctrl else None
                op("window close", [lifecycle_title], verify_graceful_close, prepare_graceful_close,
                   peer=title_close_peer)
                close_peer = ("wmctrl", [wmctrl, lambda: ["-i", "-c", lifecycle_native_id]],
                              verify_graceful_close, None) if wmctrl else None
                op("window close-id", lambda: ["window", "close-id", lifecycle_native_id, "--verify"],
                   verify_pf_close, prepare_graceful_close,
                   variant="X11 verified graceful close", peer=close_peer)
                op("window wait-close",["title="+lifecycle_title,"--poll","10ms","--timeout","1s"],
                   lifecycle_gone,prep_wait_close)
                op("launch",["--match","title="+json.dumps(lifecycle_title),"--timeout","3s","--",*fixture_command],
                   lambda b:require(b.strip()==lifecycle_id().encode(),"launched window ID differs"),
                   clear_lifecycle)
                clear_lifecycle()
                checked(["xdotool","windowactivate","--sync",wid])
            op("window cursor",[],lambda b:require(bool(b.strip()),"missing pointer coordinates"))
            op("desktop list",["--output","json"],lambda b:require(bool(json.loads(b)),"no desktops"))
            def verify_move(_):
                wait_for(lambda:mousepos()==(200,230))

            def verify_peer_location(payload):
                coordinates = re.findall(rb"^(X|Y)=(-?\d+)$", payload, re.M)
                require(coordinates == [(b"X", b"300"), (b"Y", b"250")],
                        f"unexpected xdotool pointer location: {coordinates}")

            op("input move",["--x","200","--y","230"],verify_move,move_prep,
               peer=("xdotool", [shutil.which("xdotool"), "mousemove", "--sync", "200", "230"], verify_move, None))
            op("input move-relative",["--dx","10","--dy","10"],lambda b:wait_for(lambda:mousepos()==(310,260)),move_prep)
            op("input location",[],eq(b"300,250"),move_prep,
               peer=("xdotool", [shutil.which("xdotool"), "getmouselocation", "--shell"], verify_peer_location, None))
            def verify_shift(payload, expected):
                observation = json.loads(payload)
                require(observation["kind"] == "key" and observation["name"] == "shift",
                        "wrong input state selector")
                require(observation["state"] == expected and observation["provider"] == "x11-core"
                        and observation["provenance"] == "unknown" and observation["observed_at"],
                        "wrong X11 Shift observation")

            def release_shift():
                checked(["xdotool", "keyup", "Shift_L", "Shift_R"])

            op("input state", ["--key", "shift"], lambda payload: verify_shift(payload, "released"), release_shift,
               variant="X11 released modifier")
            if selected_case("input state", "X11 held modifier"):
                try:
                    op("input state", ["--key", "shift"], lambda payload: verify_shift(payload, "pressed"),
                       lambda: checked(["xdotool", "keydown", "Shift_L"]), variant="X11 held modifier")
                finally:
                    release_shift()
            op("input coordinate-space",[],lambda b:require(bool(b.strip()),"missing coordinate space"))
            op("input click",["--x","200","--y","230"],event_count("up"),click_prep)
            op("input click-center",["--rect","190,220,210,240"],event_count("up"),click_prep)
            op("input click-screen",["--x","200","--y","230"],event_count("up"),click_prep)
            op("input click-window",["--window-id",wid,"--x","100","--y","130"],event_count("up"),click_prep)
            op("input double-click",["--x","200","--y","230"],event_count("up",2),click_prep)
            op("input drag-and-drop",["--x1","200","--y1","230","--x2","300","--y2","250"],event_count("up"),click_prep)
            op("type",["Hello 123"],text_is("Hello 123"),prep_text)
            op("input sendkeys",["Hello 123"],text_is("Hello 123"),prep_text)
            for direction in ["up","down","left","right"]:
                op("input scroll "+direction,["--clicks","1"],event_count("scroll"),click_prep)
            op("input sync",[],lambda b:require(mousepos()==(300,250),"pointer changed"),move_prep)
            if ("input", "hotkey", "listen") in paths:
                def collect_shortcut(cmd, timeout):
                    with sp.Popen(cmd, env=env, stdout=sp.PIPE, stderr=sp.PIPE) as listener:
                        driver = spawn([os.sys.executable, "-c",
                            "import os,time; time.sleep(.07); os.execlp('xdotool','xdotool','key','F9','F8')"],
                            "hotkey-driver.log")
                        output = bytearray()
                        delivered = None
                        try:
                            end = time.monotonic() + timeout
                            while output.count(b"\n") < 2 and len(output) < 16384:
                                remaining = end - time.monotonic()
                                if remaining <= 0 or not select.select([listener.stdout], [], [], remaining)[0]:
                                    break
                                data = os.read(listener.stdout.fileno(), 4096)
                                if not data:
                                    break
                                output.extend(data)
                            if output.count(b"\n") >= 2:
                                delivered = time.perf_counter_ns()
                        finally:
                            if listener.poll() is None:
                                listener.send_signal(signal.SIGINT)
                            try:
                                rest, stderr = listener.communicate(timeout=1)
                            except sp.TimeoutExpired:
                                listener.kill()
                                rest, stderr = listener.communicate()
                            require(driver.wait(timeout=1)==0,"shortcut stimulus failed")
                        return sp.CompletedProcess(cmd, listener.returncode, bytes(output)+rest, stderr), delivered

                def verify_shortcut(output):
                    events = [json.loads(line) for line in output.splitlines()]
                    require([(e["kind"],e["id"],e["transition"],e["source"]) for e in events] ==
                            [("hotkey","F8","press","x11-xi2"),("hotkey","F8","release","x11-xi2")],
                            "expected one F8 press and release")

                op("input hotkey listen",["--combo","F8","--event","both"],verify_shortcut,
                   timeout=.6,variant="observed X11 shortcut",stream=collect_shortcut)
            op("screen resolution",[],eq(b"1280x720"),
               peer=("xdotool", [shutil.which("xdotool"), "getdisplaygeometry"], eq(b"1280 720"), None))
            image_magick = shutil.which("import")
            pixel_peer = None
            if image_magick:
                def verify_peer_pixel(payload):
                    require(payload == bytes((18, 52, 86)), f"wrong root pixel: {payload[:32]!r}")

                pixel_peer = ("ImageMagick", [image_magick, "-window", "root", "-crop", "1x1+10+10",
                                            "-depth", "8", "RGB:-"], verify_peer_pixel, None)
            op("screen pixel",["--x","10","--y","10"],eq(b"R=18 G=52 B=86"),peer=pixel_peer)
            op("screen get-multiple-pixels",["--points","10,10;11,11"],contains(b"R=18 G=52 B=86"))
            op("screen get-all-pixels",[],lambda b:require(len(b)==1280*720*4 and b[(10*1280+10)*4:(10*1280+10)*4+4]==bytes([18,52,86,255]),"raw pixel size/value"))
            def benchmark_png_capture(path, flags, width, height, crop=None):
                variant = "X11 pixel parity"
                if not selected_case(path, variant):
                    return
                import gi
                gi.require_version("GdkPixbuf", "2.0")
                from gi.repository import GdkPixbuf

                peer = None
                expected = None

                def verify_capture(payload):
                    png(width, height)(payload)
                    loader = GdkPixbuf.PixbufLoader.new_with_type("png")
                    loader.write(payload)
                    loader.close()
                    image = loader.get_pixbuf()
                    pixels = image.get_pixels()
                    stride = image.get_rowstride()
                    channels = image.get_n_channels()
                    for y in range(height):
                        row = pixels[y*stride:y*stride+width*channels]
                        expected_row = expected[y*width*3:(y+1)*width*3]
                        if channels == 4:
                            require(row[3::4] == b"\xff" * width, f"unexpected alpha in row {y}")
                            require(all(row[c::4] == expected_row[c::3] for c in range(3)),
                                    f"pixel mismatch in row {y}")
                        else:
                            require(row == expected_row, f"pixel mismatch in row {y}")

                if crop is not None:
                    expected = bytes.fromhex("123456") * (width * height)
                if image_magick:
                    capture = [image_magick, "-window", "root"]
                    if crop is not None:
                        capture += ["-crop", crop]
                    capture += ["-depth", "8"]
                    observed = checked([*capture, "RGB:-"])
                    require(len(observed) == width * height * 3, "unexpected capture calibration dimensions")
                    if expected is not None:
                        require(observed == expected, "capture region differs from the fixture color")
                    expected = observed
                    peer = ("ImageMagick", [*capture, "PNG24:-"], verify_capture, None)
                if expected is not None:
                    op(path, flags, verify_capture, variant=variant, peer=peer)

            op("screen grab",["--out","-"],png(1280,720))
            op("screen grab-region",["--rect","0,0,20,20","--out","-"],png(20,20))
            benchmark_png_capture("screen grab", ["--out","-"], x11_width, x11_height)
            benchmark_png_capture("screen grab-region", ["--rect","0,0,20,20","--out","-"],
                                  20, 20, "20x20+0+0")
            op("screen grab-full-hash",[],recthash)
            op("screen wait-for-fn",["--rect","0,0,20,20","--predicate","opaque","--timeout","1s"],recthash)
            def solid_region_hash(color):
                return f"{zlib.crc32(bytes.fromhex(color + 'ff') * (20 * 20)):08x}".encode()
            hash_cases = ("screen hash", "screen wait-for-no-change", "screen wait-for-no-change-from",
                          "screen wait-for-settle", "find wait-for", "find wait-for-change",
                          "find wait-for-no-change", "find scan-for")
            if any(selected_case(case) for case in hash_cases) or selected_case("screen watch", "unchanged hash stream"):
                h = solid_region_hash("123456")
                initial = "0x" + h.decode()
                op("screen hash",["--rect","0,0,20,20"],eq(h))
                op("screen wait-for-no-change",["--rect","0,0,20,20","--poll","10ms","--stable","2"],eq(h))
                op("screen wait-for-no-change-from",["--rect","0,0,20,20","--poll","10ms","--stable","2","--initial",initial],eq(h))
                op("screen watch",["--rect","0,0,20,20","--poll","10ms","--duration","100ms"],contains(h),
                   variant="unchanged hash stream")
                op("find wait-for",["--rect","0,0,20,20","--hash",initial,"--timeout","1s"],eq(h))
                op("find wait-for-no-change",["--rect","0,0,20,20","--poll","10ms","--stable","2","--timeout","1s"],eq(h))
                op("find scan-for",["--rects","0,0,20,20","--wants",initial,"--timeout","1s"],contains(h))
            settle = selected_case("screen wait-for-settle")
            wait_for_change = selected_case("find wait-for-change")
            watch_pixels = selected_case("screen watch", "pixel stream")
            if settle or wait_for_change or watch_pixels:
                last_stimulus = None
                changed_hash = solid_region_hash("654321")

                def restore_background():
                    if last_stimulus is not None:
                        require(last_stimulus.wait(timeout=2) == 0, "screen change stimulus failed")
                    checked(["xsetroot", "-solid", "#123456"])

                def start_background_change():
                    global last_stimulus
                    restore_background()
                    last_stimulus = spawn(
                        [os.sys.executable, "-c",
                         "import os,time; time.sleep(.08); os.execlp('xsetroot','xsetroot','-solid','#654321')"],
                        "background-stimulus.log",
                    )

                if settle:
                    op("screen wait-for-settle",["--rect","0,0,20,20","--poll","10ms","--stable","2","--timeout","1s"],
                       eq(changed_hash),start_background_change)
                if wait_for_change:
                    op("find wait-for-change",["--rect","0,0,20,20","--initial",initial,"--poll","10ms","--timeout","1s"],
                       eq(changed_hash),start_background_change)
                if watch_pixels:
                    import gi
                    gi.require_version("GdkPixbuf", "2.0")
                    from gi.repository import GdkPixbuf

                    def verify_watch_pixels(output):
                        frames = [json.loads(line) for line in output.splitlines()]
                        require(len(frames)==2, f"expected two frames, got {len(frames)}")
                        first, second = frames
                        require(first["full_frame"] and first["base_frame_id"] is None and
                                second["full_frame"] and second["base_frame_id"] is None and
                                second["frame_id"]==first["frame_id"]+1 and
                                first["geometry_version"]==second["geometry_version"],
                                "unexpected frame relationship")
                        rect = {"Min":{"X":0,"Y":0},"Max":{"X":20,"Y":20}}
                        require(second["dirty_rects"]==[rect], "unexpected dirty rectangle")
                        for frame, color in zip(frames, (bytes.fromhex("123456"), bytes.fromhex("654321"))):
                            payloads = frame["pixels"]
                            require(len(payloads)==1 and payloads[0]["image_bounds"]==rect,
                                    "unexpected payload bounds")
                            data = base64.b64decode(payloads[0]["data"], validate=True)
                            loader = GdkPixbuf.PixbufLoader.new_with_type("png")
                            loader.write(data)
                            loader.close()
                            image = loader.get_pixbuf()
                            require(image.get_width()==20 and image.get_height()==20, "unexpected PNG size")
                            pixels = image.get_pixels()
                            stride, channels = image.get_rowstride(), image.get_n_channels()
                            expected = (color + (b"\xff" if channels==4 else b""))*20
                            require(all(pixels[y*stride:y*stride+20*channels]==expected for y in range(20)),
                                    "decoded watch pixels differ from the fixture")

                    op("screen watch",["--rect","0,0,20,20","--poll","10ms","--duration","180ms",
                                       "--changes","--output","json","--include-pixels"],
                       verify_watch_pixels,start_background_change,variant="pixel stream")
                restore_background()
            op("find color",["--color","123456","--rect","0,0,20,20"],eq(b"0,0"))
            if selected_case("find image"):
                import gi
                gi.require_version("GdkPixbuf", "2.0")
                from gi.repository import GdkPixbuf

                template = out/"template.png"
                image = GdkPixbuf.Pixbuf.new(GdkPixbuf.Colorspace.RGB, False, 8, 10, 10)
                image.fill(0x123456ff)
                image.savev(str(template), "png", [], [])
                op("find image",["--template",str(template),"--rect","0,0,20,20","--confidence","1"],
                   eq(b"match x=0 y=0 width=10 height=10 confidence=1.000000"))
            if ("find", "text") in paths and shutil.which("tesseract"):
                ocr_fixture = """import gi, sys
gi.require_version('Gtk', '3.0')
from gi.repository import Gtk
window = Gtk.Window(title='PF OCR Fixture')
window.fullscreen()
label = Gtk.Label()
label.set_markup('<span size="46000">Invoice paid</span>')
if sys.argv[1] == 'dense':
    grid = Gtk.Box(orientation=Gtk.Orientation.VERTICAL)
    rows = [
        'Customer support confirms your account is ready for use.',
        'Review open requests and respond to each team member.',
        'The delivery address is listed under account settings.',
        'Check the report before closing the current order.',
        'Each shipment includes the necessary return paperwork.',
        'Please retain the original receipt for your records.',
        'The project schedule includes two review sessions.',
        'The next statement will appear after the billing period.',
    ]
    for index, text in enumerate(rows):
        if index == len(rows)//2:
            grid.pack_start(label, True, True, 0)
        row = Gtk.Label()
        row.set_markup('<span size="21000">' + text + '</span>')
        grid.pack_start(row, True, True, 0)
    window.add(grid)
else:
    window.add(label)
window.show_all()
Gtk.main()
"""
                ocr = spawn([os.sys.executable, "-c", ocr_fixture, args.ocr_layout], "ocr-fixture.log")
                wait_for(lambda:call(["xdotool","search","--onlyvisible","--name","^PF OCR Fixture$"]).returncode==0)
                checked(["xdotool","search","--name","^PF OCR Fixture$","windowactivate","--sync"])
                time.sleep(.1)

                expected_ocr_rect = None

                def verify_ocr_rect(left, top, right, bottom):
                    require(300<left<right<980 and 270<top<bottom<450,
                            "recognized bounds outside the label")
                    if expected_ocr_rect is not None:
                        require((left, top, right, bottom) == expected_ocr_rect, "recognized rectangle differs")

                def verify_ocr(output):
                    result = json.loads(output)
                    matches = result["matches"]
                    require(result["provider"]=="tesseract" and len(matches)==1, "expected one recognized match")
                    match = matches[0]
                    rect = match["rect"]
                    require(match["text"]=="Invoice paid" and rect==match["pixel_rect"],
                            "recognized text or coordinate space differed")
                    verify_ocr_rect(rect["Min"]["X"], rect["Min"]["Y"], rect["Max"]["X"], rect["Max"]["Y"])

                peer = None
                if shutil.which("import"):
                    def ocr_pipeline(cmd, timeout):
                        split = cmd.index("--")
                        captured = call(cmd[:split], timeout=timeout)
                        if captured.returncode:
                            return captured, None
                        return call(cmd[split+1:], input=captured.stdout, timeout=timeout), None

                    def ocr_tsv_rect(output):
                        words = [row for row in csv.DictReader(output.decode().splitlines(), delimiter="\t")
                                 if row["level"] == "5" and row["text"]]
                        line = ("page_num", "block_num", "par_num", "line_num")
                        matches = [(a, b) for a, b in zip(words, words[1:])
                                   if a["text"] == "Invoice" and b["text"] == "paid"
                                   and all(a[key] == b[key] for key in line)]
                        require(len(matches) == 1, "expected one exact recognized phrase")
                        require(args.ocr_layout != "dense" or len(words) >= 40, "dense text is missing")
                        boxes = [tuple(int(word[key]) for key in ("left", "top", "width", "height"))
                                 for word in matches[0]]
                        return (min(x for x, _, _, _ in boxes), min(y for _, y, _, _ in boxes),
                                max(x+w for x, _, w, _ in boxes), max(y+h for _, y, _, h in boxes))

                    image_magick, tesseract = shutil.which("import"), shutil.which("tesseract")
                    peer_argv = [image_magick, "-window", "root", "-depth", "8", "-define",
                                 "png:compression-level=1", "PNG24:-", "--", tesseract,
                                 "stdin", "stdout", "--psm", "6", "-l", "eng", "tsv"]
                    calibration, _ = ocr_pipeline(peer_argv, 10)
                    require(calibration.returncode == 0, "OCR comparison pipeline failed to initialize")
                    expected_ocr_rect = ocr_tsv_rect(calibration.stdout)
                    verify_ocr_rect(*expected_ocr_rect)
                    peer = ("ImageMagick + Tesseract", peer_argv,
                            lambda output: verify_ocr_rect(*ocr_tsv_rect(output)), ocr_pipeline)
                    tools = {path: hashlib.file_digest(open(path, "rb"), "sha256").hexdigest()
                             for path in (image_magick, tesseract)}
                    (out/"ocr-peer-tools.json").write_text(json.dumps(tools, indent=2)+"\n")

                benchmark(("find", "text"), ["find", "text", "--query", "Invoice paid", "--rect", "0,0,1280,720",
                          "--provider", "tesseract", "--output", "json"], "operation", verify_ocr,
                          variant=f"{args.ocr_layout} OCR", peer=peer)
                ocr.terminate()
                ocr.wait(timeout=2)
                checked(["xdotool","windowactivate","--sync",wid])
            payload=b"pf benchmark clipboard"
            def clip_prep():
                checked(["xclip","-selection","clipboard","-i"],input=payload)
            # xclip forks an owner; direct pipes inherited by it can hang.
            def clipboard_owner(selection,data):
                p=sp.Popen(["xclip","-selection",selection,"-i"],env=env,stdin=sp.PIPE,stdout=sp.DEVNULL,stderr=sp.DEVNULL)
                p.communicate(data,timeout=2)
            def clip_read(selection="clipboard"):
                return checked(["xclip","-selection",selection,"-o"])
            if ("input", "select-file") in paths:
                chooser_title = "PF Benchmark File Picker"
                chooser_file = Path(temp)/"selection {café} %20.txt"
                chooser_file.write_text("fixture target")
                chooser_file.with_name(chooser_file.name+".old").write_text("fixture decoy")
                chooser_result = out/"chooser-selection.json"
                chooser_ready = out/"chooser-ready"
                chooser_process = []

                def stop_chooser():
                    if chooser_process and chooser_process[0].poll() is None:
                        chooser_process[0].terminate()
                        chooser_process[0].wait(timeout=2)

                def prepare_chooser():
                    stop_chooser()
                    chooser_result.unlink(missing_ok=True)
                    chooser_ready.unlink(missing_ok=True)
                    clipboard_owner("clipboard", payload)
                    chooser_process[:] = [spawn([os.sys.executable, str(HERE/"file_chooser_fixture.py"),
                                                 chooser_title, str(chooser_result), str(chooser_ready)],
                                                "chooser.log")]

                def chooser_ids():
                    r = call(["xdotool", "search", "--onlyvisible", "--name", "^"+chooser_title+"$"])
                    return r.stdout.decode().splitlines() if r.returncode == 0 else []

                def chooser_args():
                    wait_for(lambda:chooser_ready.is_file() and len(chooser_ids()) == 1)
                    chooser_id = chooser_ids()[0]
                    checked(["xdotool","windowactivate","--sync",chooser_id])
                    return ["input","select-file","--id",chooser_id,"--path",str(chooser_file)]

                def verify_chooser(_):
                    wait_for(lambda:chooser_result.is_file())
                    require(json.loads(chooser_result.read_bytes()) == str(chooser_file),
                            "GTK selected a different file")
                    require(not chooser_ids(), "chooser is still visible")
                    require(clip_read() == payload, "clipboard was not restored")

                op("input select-file", chooser_args, verify_chooser, prepare_chooser,
                   timeout=5, variant="verified GTK file and restored clipboard")
                stop_chooser()
                checked(["xdotool","windowactivate","--sync",wid])
            def clipboard_get(selection, expected, more, prep):
                def verify(data):
                    require(data == expected, "selection bytes differ: " + repr(data[:200]))

                executable = shutil.which("xclip")
                peer = ("xclip", [executable, "-selection", selection, "-out", "-target", "UTF8_STRING"],
                        verify, None) if executable else None
                op("selected-text" if selection == "primary" else "clipboard get", more, verify, prep, variant=selection, peer=peer)

            clipboard_get("clipboard",payload,[],lambda:clipboard_owner("clipboard",payload))
            clipboard_get("primary",b"primary only",[],
                          lambda:(clipboard_owner("clipboard",payload),clipboard_owner("primary",b"primary only")))
            op("clipboard set",["benchmark changed"],lambda b:require(clip_read()==b"benchmark changed","wrong selection"),
               lambda:clipboard_owner("clipboard",payload))
            script=out/"moves.pf"
            script.write_text("input move --x 200 --y 230\ninput move --x 300 --y 250\ninput location\n")
            op("run",[str(script)],contains(b"300,250"),click_prep)
            workflow_ops = ("status", "pause", "resume", "stop")
            def benchmark_workflow_controls():
                owner_binary = binaries.get("reference", binaries["candidate"])
                workflow_id = "pf-bench-" + Path(temp).name.removeprefix("pf-command-")
                workflow_owner = None
                location = b"200,230\n"
                workflow_script = out/"controlled.pf"
                workflow_script.write_text("input location\ninput sendkeys F8\ninput location\n")

                def workflow_call(operation):
                    return call([owner_binary, "workflow", operation, workflow_id, "--output", "json"], timeout=3)

                def workflow_status():
                    result = workflow_call("status")
                    return json.loads(result.stdout) if result.returncode == 0 else {}

                def workflow_result(payload, progress):
                    result = json.loads(payload)
                    require(result.get("id") == workflow_id and result.get("accepted") and
                            (result.get("state"), result.get("last_completed_step")) in progress,
                            f"unexpected workflow reply: {result}")
                    return result

                def await_workflow(state, completed, step=None):
                    def matching_status():
                        result = workflow_status()
                        if (result.get("id") == workflow_id and result.get("accepted") and
                                result.get("state") == state and result.get("last_completed_step") == completed and
                                (step is None or result.get("current_step") == step)):
                            return result
                        if workflow_owner.poll() is not None:
                            raise AssertionError("workflow owner exited before expected status: " +
                                                 (out/"workflow-owner.stderr").read_text(errors="replace")[-350:])
                        return None
                    return wait_for(matching_status, 3)

                def finish_workflow():
                    if workflow_owner is None:
                        return
                    if workflow_owner.poll() is None:
                        workflow_owner.terminate()
                        try:
                            workflow_owner.wait(timeout=3)
                        except sp.TimeoutExpired:
                            workflow_owner.kill()
                            workflow_owner.wait(timeout=3)

                def setup_workflow(operation):
                    nonlocal workflow_owner
                    finish_workflow()
                    checked(["xdotool", "mousemove", "200", "230"])
                    with (out/"workflow-owner.stdout").open("wb") as stdout, (out/"workflow-owner.stderr").open("wb") as stderr:
                        # Pace the middle key action so the fixture can observe
                        # a real running step before requesting a boundary.
                        owner_env = dict(env, PF_X11_INPUT_DELAY="300ms")
                        workflow_owner = sp.Popen([owner_binary, "run", "--workflow-id", workflow_id, str(workflow_script)],
                                                  env=owner_env, stdin=sp.DEVNULL, stdout=stdout, stderr=stderr)
                    await_workflow("running", 1, 2)
                    require((out/"workflow-owner.stdout").read_bytes() == location, "initial step output differs")
                    if operation in ("resume", "stop"):
                        pause = workflow_call("pause")
                        require(pause.returncode == 0, "workflow setup could not request pause")
                        verify_pause(pause.stdout)

                def verify_pause(payload):
                    workflow_result(payload, {("pause-requested", 1), ("pause-requested", 2), ("paused", 2)})
                    await_workflow("paused", 2, 3)
                    require((out/"workflow-owner.stdout").read_bytes() == location, "final step ran while paused")

                def verify_resume(payload):
                    workflow_result(payload, {("resuming", 2), ("running", 2), ("running", 3), ("completed", 3)})
                    require(workflow_owner.wait(timeout=3) == 0, "resumed workflow failed")
                    await_workflow("completed", 3)
                    require((out/"workflow-owner.stdout").read_bytes() == location*2, "resumed step output differs")

                def verify_stop(payload):
                    workflow_result(payload, {("stopped", 2)})
                    require(workflow_owner.wait(timeout=3) != 0, "canceled workflow exited successfully")
                    terminal = await_workflow("stopped", 2, 3)
                    require(terminal.get("current_step_phase") == "canceled" and
                            (out/"workflow-owner.stdout").read_bytes() == location,
                            "stop did not persist cancellation or ran the paused step")

                # Keep the workflow process controlled by the fixture, and
                # time only the client command for each operation.
                workflow_results = {
                    "status": lambda payload: workflow_result(payload, {("running", 1)}),
                    "pause": verify_pause, "resume": verify_resume, "stop": verify_stop,
                }
                try:
                    for operation, verify in workflow_results.items():
                        op(f"workflow {operation}", [workflow_id, "--output", "json"], verify,
                           lambda operation=operation: setup_workflow(operation))
                finally:
                    finish_workflow()
                    sp.run(["go", "run", str(HERE/"workflow_cleanup.go"), workflow_id],
                           cwd=HERE.parent.parent, check=True, timeout=30)
            if any(selected_case(f"workflow {operation}") for operation in workflow_ops):
                benchmark_workflow_controls()
            access_config = Path("/usr/share/defaults/at-spi2/accessibility.conf")
            if any(path[:1]==("a11y",) for path in paths) and shutil.which("dbus-daemon") and access_config.is_file():
                bus = str(Path(temp)/"session-bus")
                daemon = spawn(["dbus-daemon","--session","--nofork","--address=unix:path="+bus], "dbus.log")
                wait_for(lambda:Path(bus).exists() or daemon.poll() is not None)
                require(daemon.poll() is None, "private D-Bus fixture exited")
                env["DBUS_SESSION_BUS_ADDRESS"] = "unix:path="+bus
                access_bus = str(Path(temp)/"accessibility-bus")
                access_address = "unix:path="+access_bus
                env.update(AT_SPI_BUS_ADDRESS=access_address, ATSPI_BUS_ADDRESS=access_address)
                access_daemon = spawn(["dbus-daemon","--config-file="+str(access_config),
                                       "--nofork","--address="+access_address], "at-spi-dbus.log")
                wait_for(lambda:Path(access_bus).exists() or access_daemon.poll() is not None)
                require(access_daemon.poll() is None, "private AT-SPI bus exited")
                env.update(NO_AT_BRIDGE="0", GSETTINGS_BACKEND="memory",
                           BENCH_A11Y_LOG=str(out/"a11y.events"))
                a11y_fixture = """import gi, os, sys
gi.require_version('Gtk', '3.0')
from gi.repository import GLib, Gtk
GLib.set_prgname('pf-a11y-benchmark')
window = Gtk.Window(title='PF Accessibility Fixture')
box = Gtk.Box(orientation=Gtk.Orientation.VERTICAL)
window.add(box)
entry = Gtk.Entry(text='Initial content')
entry.get_accessible().set_name('Benchmark editor')
box.pack_start(entry, True, True, 0)
button = Gtk.Button(label='Benchmark apply')
box.pack_start(button, True, True, 0)
for index in range(int(sys.argv[1])):
    box.pack_start(Gtk.Button(label=f'Benchmark control {index + 1}'), True, True, 0)
log = open(os.environ['BENCH_A11Y_LOG'], 'a', buffering=1)
entry.connect('changed', lambda widget: print('text ' + widget.get_text(), file=log))
button.connect('clicked', lambda _: print('apply', file=log))
window.show_all()
entry.grab_focus()
Gtk.main()
"""
                decoy_fixture = a11y_fixture.replace("os.environ['BENCH_A11Y_LOG']", "os.devnull")
                decoys = [spawn([os.sys.executable, "-c", decoy_fixture.replace(
                                 'PF Accessibility Fixture', f'PF Accessibility Decoy {i}'), "0"],
                                f"a11y-decoy-{i}.log")
                          for i in range(args.a11y_background)]
                fixture_process = spawn([os.sys.executable, "-c", a11y_fixture, str(args.a11y_controls)],
                                        "a11y-fixture.log")
                expected_pids = {process.pid for process in [fixture_process, *decoys]}
                app_scope = ["--pid",str(fixture_process.pid),"--json"]
                editor = ["--name-exact","Benchmark editor"]
                apply_button = ["--name-exact","Benchmark apply"]

                def fixture_registered(output):
                    apps = json.loads(output)
                    return isinstance(apps, list) and expected_pids <= {app.get("pid") for app in apps}

                def application_ready():
                    try:
                        probe = call([binaries.get("reference", binaries["candidate"]),
                                      "a11y", "apps", "--json"], timeout=1.5)
                    except sp.TimeoutExpired:
                        return False
                    if probe.returncode == 0 and fixture_registered(probe.stdout):
                        (out/"a11y-applications.json").write_bytes(probe.stdout)
                        return next(app["id"]["busName"] for app in json.loads(probe.stdout)
                                    if app["pid"] == fixture_process.pid)
                    (out/"a11y-probe.log").write_bytes(probe.stdout+probe.stderr)
                    return False

                def verify_a11y_event(expected):
                    def verify(_):
                        path = out/"a11y.events"
                        wait_for(lambda:path.exists() and expected in path.read_text().splitlines())
                        path.write_text("")
                    return verify

                def reset_editor():
                    checked(["xdotool","key","--clearmodifiers","Ctrl+a","BackSpace"])
                    verify_a11y_event("text ")(None)

                fixture_bus = application_ready() or wait_for(application_ready, 5)
                if decoys:
                    def visible_accessibility_fixture():
                        probe = call(["xdotool", "search", "--onlyvisible", "--name", "^PF Accessibility Fixture$"])
                        ids = probe.stdout.decode().splitlines()
                        return ids[0] if probe.returncode == 0 and len(ids) == 1 else None

                    target = wait_for(visible_accessibility_fixture, 5)
                    checked(["xdotool", "windowactivate", "--sync", target])

                expected_editor = None
                absent_field = object()
                def verify_editor(output):
                    nodes = json.loads(output)
                    require(isinstance(nodes, list) and len(nodes) == 1, f"expected one editor: {nodes!r}"[:400])
                    node = nodes[0]
                    require(node["name"] == "Benchmark editor" and node["id"]["busName"] == fixture_bus and
                            node.get("text") == "Initial content", f"wrong editor: {node!r}"[:400])
                    if expected_editor is not None:
                        fields = node.keys() | expected_editor.keys()
                        changed = sorted(field for field in fields
                                         if node.get(field, absent_field) != expected_editor.get(field, absent_field))
                        require(not changed, f"editor differs from the reference in: {', '.join(changed)}")

                if args.exact_a11y_result and ("a11y", "find") in selected:
                    expected = checked([binaries["reference"], "a11y", "find", *app_scope, *editor])
                    verify_editor(expected)
                    expected_editor = json.loads(expected)[0]
                    (out / "a11y-reference-editor.json").write_bytes(expected)

                verify_tree = contains(b"Benchmark editor")
                if args.exact_a11y_result and ("a11y", "tree") in selected:
                    control_names = {f"Benchmark control {i + 1}" for i in range(args.a11y_controls)}

                    def normalize_tree(output):
                        tree = json.loads(output)
                        require(not tree.get("truncated"), "reference fixture tree was truncated")
                        nodes = tree["nodes"]
                        require(all(node["id"]["busName"] == fixture_bus for node in nodes),
                                "tree crossed the selected provider")
                        require(control_names | {"Benchmark editor", "Benchmark apply"} <=
                                {node.get("name") for node in nodes}, "tree lacks fixture controls")
                        tree.pop("capturedAt")
                        return tree

                    expected = checked([binaries["reference"], "a11y", "tree", *app_scope])
                    expected_tree = normalize_tree(expected)
                    (out / "a11y-reference-tree.json").write_bytes(expected)

                    def verify_tree(output):
                        actual = normalize_tree(output)
                        require(actual == expected_tree, "tree differs from the reference snapshot")

                expected_apps = None
                def verify_apps(output):
                    require(fixture_registered(output), "fixture process omitted")
                    if expected_apps is not None:
                        require(json.loads(output) == expected_apps, "ordered applications differ from the reference")

                if args.exact_a11y_result and ("a11y", "apps") in selected:
                    expected = checked([binaries["reference"], "a11y", "apps", "--json"])
                    verify_apps(expected)
                    expected_apps = json.loads(expected)
                    (out / "a11y-reference-applications.json").write_bytes(expected)

                op("a11y apps",["--json"],verify_apps)
                op("a11y tree",app_scope,verify_tree)
                op("a11y find",app_scope+editor,verify_editor,
                   variant=f"editor plus {args.a11y_controls} extra controls in one of {len(expected_pids)} AT-SPI providers")
                op("a11y wait",app_scope+editor+["--timeout","1s"],contains(b"Benchmark editor"))
                op("a11y text",app_scope+editor+["--value","Updated content"],
                   verify_a11y_event("text Updated content"),reset_editor)
                op("a11y action",app_scope+apply_button+["--action","click"],verify_a11y_event("apply"))
        finally:
            for p in reversed(children):
                if p.poll() is None: p.terminate()
            for p in reversed(children):
                try: p.wait(timeout=3)
                except sp.TimeoutExpired: p.kill(); p.wait()

raw.close()
(out/"peer-tools.json").write_text(json.dumps(peer_tools, indent=2)+"\n")
groups={}
for r in records:
    k=(r["binary"],r["command"],r["scope"],r["variant"] or "",tuple(r.get("argv_key",r["argv"])))
    groups.setdefault(k,[]).append(r)
summary=[]
for (binary,cmd,scope,variant,argv),rs in sorted(groups.items()):
    samples=[r["duration_ms"] for r in rs if not r["warmup"] and r["ok"]]
    failed=[r for r in rs if not r["ok"]]
    observed=[r["observed_ms"] for r in rs if not r["warmup"] and r["ok"] and "observed_ms" in r]
    verified=[r["verified_ms"] for r in rs if not r["warmup"] and r["ok"]]
    cpu=[r["cpu_ms"] for r in rs if not r["warmup"] and r["ok"]]
    faults=[r["major_faults"] for r in rs if not r["warmup"] and r["ok"]]
    summary.append({"binary":binary,"command":cmd,"scope":scope,"argv":argv,
                    "variant":variant or None,
                    "successful":len(samples),"attempts":sum(not r["warmup"] for r in rs),
                    "errors_including_warmup":len(failed),"median_ms":statistics.median(samples) if samples else None,
                    "observed_median_ms":statistics.median(observed) if observed else None,
                    "observed_p95_ms":sorted(observed)[(95*len(observed)+99)//100-1] if observed else None,
                    "verified_median_ms":statistics.median(verified) if verified else None,
                    "cpu_median_ms":statistics.median(cpu) if cpu else None,
                    "major_faults_median":statistics.median(faults) if faults else None,
                    "p95_ms":sorted(samples)[(95*len(samples)+99)//100-1] if samples else None,
                    "p99_ms":sorted(samples)[(99*len(samples)+99)//100-1] if samples else None,
                    "error":failed[0].get("error") if failed else None})
(out/"summary.json").write_text(json.dumps(summary,indent=2)+"\n")
with (out/"coverage.tsv").open("w") as f:
    f.write("binary\tcommand\thelp\toperation\n")
    for k in binaries:
        for p in sorted(trees[k]):
            cmd=" ".join(p) or "<root>"
            h=[r for r in summary if r["binary"]==k and r["command"]==cmd and r["scope"]=="help"]
            op=[r for r in summary if r["binary"]==k and r["command"]==cmd and r["scope"]=="operation"]
            def status(xs):
                return "unmeasured" if not xs else ("failed" if any(x["errors_including_warmup"] for x in xs) else "verified")
            f.write(f"{k}\t{cmd}\t{status(h)}\t{status(op)}\n")
if args.compact:
    for row in summary:
        median = f"{row['median_ms']:.3f}" if row["median_ms"] is not None else "unavailable"
        p95 = f"{row['p95_ms']:.3f}" if row["p95_ms"] is not None else "unavailable"
        scope = row["variant"] or row["scope"]
        if args.executable_cache != "normal":
            scope += f" with {args.executable_cache} executable pages"
        observed = ""
        if row["observed_median_ms"] is not None:
            observed = (f" | observed {row['observed_median_ms']:.3f} / "
                        f"{row['observed_p95_ms']:.3f} ms median/p95")
        elif row["variant"] in {"X11 window state", "X11 verified graceful close"} and row["verified_median_ms"] is not None:
            observed = f" | verified median {row['verified_median_ms']:.3f} ms"
        print(f"{row['command']} | {scope} | {row['binary']} | "
              f"{median} / {p95} ms median/p95 | "
              f"{row['successful']} verified, {row['errors_including_warmup']} errors{observed}")
else:
    for k in binaries:
        h=[r for r in summary if r["binary"]==k and r["scope"]=="help"]
        op=[r for r in summary if r["binary"]==k and r["scope"]=="operation"]
        print(f"{k}: {len(h)} help paths, {len({r['command'] for r in op})} operation paths, "
              f"{sum(r['successful'] for r in op)} verified measured operations, "
              f"{sum(r['errors_including_warmup'] for r in op)} operation errors (including warmup)")
print(out)
if selected is not None:
    unverified = [row for row in summary if row["successful"] == 0]
    if unverified and not args.record_failures:
        labels = ", ".join(f"{row['command']} {row['binary']} {row['scope']}" for row in unverified)
        raise SystemExit(f"No verified attempts for {labels}")
    if args.operation_only:
        measured = {(tuple(row["command"].split()), row["variant"]) for row in summary}
        measured_paths = {path for path, _ in measured}
        missing = [" ".join(path) + (f"#{variant}" if variant is not None else "")
                   for path, variants in requested.items() for variant in variants
                   if (variant is None and path not in measured_paths) or
                      (variant is not None and (path, variant) not in measured)]
        if missing:
            raise SystemExit("No operation measured for " + ", ".join(sorted(missing)))
if any(r["scope"]=="help" and not r["ok"] for r in records):
    raise SystemExit("one or more command help probes failed")
