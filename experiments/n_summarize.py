#!/usr/bin/env python3
"""Summarise experiment N (raw seal) results: median [min-max] per mode.

usage: n_summarize.py results.jsonl [results.jsonl ...]
"""
import json
import statistics
import sys
from collections import defaultdict

COLS = [
    ("wall_s", "wall s", 3),
    ("cpu_s", "CPU s", 3),
    ("heap_peak_over_baseline_mb", "heap peak MB", 1),
    ("rss_peak_mb", "RSS peak MB", 1),
    ("wchar_mb", "write() MB", 1),
    ("output_mb", "on disk MB", 1),
    ("output_files", "files", 0),
]


def mode_of(r):
    m = r["mode"]
    if m == "materialize":
        src = "sealz" if "src=sealz" in r.get("label", "") else "seal"
        return "materialize(" + src + ")"
    return m


def fmt(v, d):
    return f"{v:.{d}f}" if d else str(int(v))


def main(paths):
    for path in paths:
        rows = [json.loads(l) for l in open(path) if l.strip()]
        errs = [r for r in rows if r.get("error")]
        by = defaultdict(list)
        for r in rows:
            if not r.get("error"):
                by[mode_of(r)].append(r)
        print(f"## {path}  ({len(rows)} runs, {len(errs)} errors)\n")
        print("| mode | n | " + " | ".join(c[1] for c in COLS) + " |")
        print("|---|---|" + "---|" * len(COLS))
        order = ["write", "seal", "sealz", "materialize(seal)", "materialize(sealz)"]
        for m in order:
            rs = by.get(m)
            if not rs:
                continue
            cells = []
            for key, _, d in COLS:
                v = [r[key] for r in rs]
                cells.append(f"{fmt(statistics.median(v), d)} [{fmt(min(v), d)}–{fmt(max(v), d)}]")
            print(f"| {m} | {len(rs)} | " + " | ".join(cells) + " |")
        w = by.get("write")
        if w:
            wc, ww = statistics.median(r["cpu_s"] for r in w), statistics.median(r["wall_s"] for r in w)
            print()
            for m in ("seal", "sealz"):
                rs = by.get(m)
                if rs:
                    sc, sw = statistics.median(r["cpu_s"] for r in rs), statistics.median(r["wall_s"] for r in rs)
                    print(f"- {m}: CPU {wc / sc:.1f}x less, wall {ww / sw:.1f}x less than write (medians)")
            shas = {r.get("analysis_sha256") for r in rows if r["mode"] in ("write", "materialize") and r.get("analysis_sha256")}
            print(f"- distinct analysis.json hashes across write and materialize runs: {len(shas)}")
        print()


if __name__ == "__main__":
    main(sys.argv[1:])
