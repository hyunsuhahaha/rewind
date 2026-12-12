"""Median and spread per condition; overhead relative to the 'none' condition."""
import csv
import json
import statistics as st
import sys

rows = list(csv.DictReader(open(sys.argv[1])))
conds = ["none", "normal", "incident", "continuous"]
metrics = [k for k in rows[0] if k not in ("rep", "cond")]
out = {"reps": len({r["rep"] for r in rows}), "conditions": {}}
for c in conds:
    rs = [r for r in rows if r["cond"] == c]
    if not rs:
        continue
    d = {}
    for m in metrics:
        v = sorted(float(r[m]) for r in rs)
        d[m] = {"median": round(st.median(v), 4), "min": v[0], "max": v[-1],
                "stdev": round(st.stdev(v), 4) if len(v) > 1 else 0}
    out["conditions"][c] = d
base = out["conditions"].get("none")
if base:
    out["relative_to_none"] = {}
    for c in conds[1:]:
        if c not in out["conditions"]:
            continue
        x = out["conditions"][c]
        out["relative_to_none"][c] = {
            "throughput_change_pct": round((x["throughput"]["median"] / base["throughput"]["median"] - 1) * 100, 2),
            "p95_change_pct": round((x["p95_us"]["median"] / base["p95_us"]["median"] - 1) * 100, 2),
            "p99_change_pct": round((x["p99_us"]["median"] / base["p99_us"]["median"] - 1) * 100, 2),
        }
print(json.dumps(out, indent=2))
