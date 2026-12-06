#!/usr/bin/env python3
"""Extract timing rows without losing failures, and verify historical statistics."""
import argparse
import json
import math
import pathlib
import statistics
import sys

def read_rows(root):
    for path in sorted(root.rglob("*.log")):
        if path.name != "results.log" and not path.name.endswith("results.log") and path.name not in ("yresults.log", "yresults2.log"):
            continue
        for lineno, line in enumerate(path.read_text(errors="replace").splitlines(), 1):
            if not line.startswith("{"):
                continue
            try:
                row = json.loads(line)
            except ValueError as e:
                raise ValueError(f"{path}:{lineno}: invalid JSON: {e}") from e
            if not isinstance(row, dict) or "samples" not in row:
                continue
            values = row["samples"]
            if len(values) != row["n"] or any(not isinstance(v, (int, float)) or not math.isfinite(v) or v < 0 for v in values):
                raise ValueError(f"{path}:{lineno}: invalid samples/count")
            if values:
                if abs(statistics.median(values)-row["median"]) > .001001:
                    raise ValueError(f"{path}:{lineno}: median mismatch")
                if sorted(values)[math.ceil(.95*len(values))-1] != row["p95"]:
                    raise ValueError(f"{path}:{lineno}: p95 mismatch")
            elif row["median"] is not None or row["p95"] is not None:
                raise ValueError(f"{path}:{lineno}: missing-sample result has statistics")
            yield dict(source=str(path.relative_to(root)), **row)

def print_compact(rows, directory):
    candidate = next(row for row in rows if row["tool"].startswith("pf") and row["tool"] != "pf reference")
    reference = next((row for row in rows if row["tool"] == "pf reference"), None)
    peers = [row for row in rows if not row["tool"].startswith("pf")]
    ranked = [row for row in peers if row["n"] and not row["errors"]]
    detail = " | ".join(
        f"{row['tool']} {row['median']}/{row['p95']} ms median/p95, {row['n']} verified, {row['errors']} errors"
        for row in rows
    )
    gap = ""
    outcomes = directory / "attempts.jsonl"
    observed = {}
    if outcomes.is_file():
        for line in outcomes.read_text().splitlines():
            attempt = json.loads(line)
            if (attempt.get("test", candidate["test"]) == candidate["test"] and
                not attempt["warmup"] and not attempt["error"] and attempt.get("observed_ms") is not None):
                observed.setdefault(attempt["tool"], []).append(attempt["observed_ms"])
    if candidate["test"] == "100 window lists single process":
        gap = " | different window semantics"
    elif ranked and candidate["n"] and not candidate["errors"]:
        if all(len(observed.get(row["tool"], [])) == row["n"] for row in [candidate, *ranked]):
            medians = {tool: statistics.median(values) for tool, values in observed.items()}
            fastest = min(ranked, key=lambda row: medians[row["tool"]])["tool"]
            gap = (f" | observed median {medians[candidate['tool']]:.3f} ms"
                   f" vs {fastest} {medians[fastest]:.3f} ms")
        else:
            fastest = min(ranked, key=lambda row: row["median"])
            gap = f" | command gap vs {fastest['tool']}: {candidate['median'] - fastest['median']:+.3f} ms"
    delta = ""
    if reference is not None:
        if candidate["n"] and candidate["n"] == reference["n"] and not (candidate["errors"] or reference["errors"]):
            timings = (candidate["median"], reference["median"])
            metric = "command"
            if all(len(observed.get(row["tool"], [])) == row["n"] for row in (candidate, reference)):
                timings = tuple(statistics.median(observed[row["tool"]]) for row in (candidate, reference))
                metric = "observed"
            delta = f" | {metric} change vs reference {timings[0]-timings[1]:+.3f} ms"
        else:
            delta = " | reference comparison has failed or missing attempts"
    print(f"{candidate['test']} | {detail}{gap}{delta} | evidence {directory}", file=sys.stderr)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("directory", type=pathlib.Path)
    p.add_argument("--output", type=pathlib.Path)
    expected_counts = {"x11": 18, "batch": 17, "batch-reference": 25, "sway-pointer": 7, "sway": 6, "prototype": 10, "uinput": 7}
    p.add_argument("--check-suite", choices=expected_counts)
    p.add_argument("--check-case", action="append", default=[])
    p.add_argument("--expected-rows", type=int)
    p.add_argument("--compact", action="store_true")
    p.add_argument("--allow-failed-peers", action="store_true")
    args = p.parse_args()
    rows = list(read_rows(args.directory))
    if not rows:
        sys.exit("No timing rows found")
    if args.check_case:
        if any(row["test"] not in args.check_case for row in rows):
            sys.exit("Timing matrix contains an unrequested case")
        for case in args.check_case:
            matching = [row for row in rows if row["test"] == case]
            tools = {row["tool"] for row in matching}
            if len(matching) != args.expected_rows or len(tools) != len(matching):
                sys.exit(f"Incomplete {case} matrix: {len(matching)} rows, {len(tools)} unique tools; expected {args.expected_rows}")
            if args.compact:
                print_compact(matching, args.directory)
    elif args.compact:
        print_compact(rows, args.directory)
    if args.check_suite:
        expected = expected_counts[args.check_suite]
        keys = {(r["mode"], r["test"], r["tool"]) for r in rows}
        if len(rows) != expected or len(keys) != expected:
            sys.exit(f"Incomplete {args.check_suite} matrix: {len(rows)} rows, {len(keys)} unique; expected {expected}")
        print(f"{args.check_suite}: {len(rows)} timing rows, {sum(r['n'] for r in rows)} successful measured samples, {sum(r['errors'] for r in rows)} errors (including warm-up)", file=sys.stderr)
    if args.output:
        with args.output.open("w") as f:
            for row in rows:
                f.write(json.dumps(row, sort_keys=True) + "\n")
    print("source\tmode\ttest\ttool\tsuccessful_samples\tmedian_ms\tp95_ms\terrors_including_warmup")
    for row in rows:
        print("\t".join(str(row.get(k, "")) for k in ("source", "mode", "test", "tool", "n", "median", "p95", "errors")))
    if args.check_case:
        unverified = [
            f"{row['test']} / {row['tool']}" for row in rows if row["n"] == 0 and not (
                args.allow_failed_peers and row["errors"] and row["tool"] not in ("pf", "pf reference")
            )
        ]
        if unverified:
            sys.exit(f"No verified attempts for {', '.join(unverified)}")

if __name__ == "__main__":
    main()
