"""Linux host-pressure context sampled outside timed operations."""
import math
import os

def host_pressure():
    if os.environ.get("PF_BENCH_SHARED_HOST") != "true":
        return None
    out = {}
    for name in ("cpu", "memory", "io"):
        try:
            with open("/proc/pressure/" + name, encoding="ascii") as f:
                fields = f.readline().split()
            if not fields or fields[0] != "some":
                continue
            values = dict(field.split("=", 1) for field in fields[1:])
            avg, total = float(values["avg10"]), int(values["total"])
            if math.isfinite(avg) and 0 <= avg <= 100 and total >= 0:
                out[name] = {"avg10_pct": avg, "total_us": total}
        except (OSError, ValueError, KeyError):
            continue
    return out
