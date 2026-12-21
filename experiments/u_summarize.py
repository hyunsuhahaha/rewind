#!/usr/bin/env python3
"""Summarise experiment U (results/u_ktrigger/runs.jsonl) into summary.md.
python3 experiments/u_summarize.py [results/u_ktrigger]"""
import json, os, statistics, sys

D = sys.argv[1] if len(sys.argv) > 1 else "results/u_ktrigger"
runs = [json.loads(l) for l in open(os.path.join(D, "runs.jsonl"), encoding="utf-8")]
COND = ["user-sampled", "kernel-full", "kernel-full-kt", "kernel-sampled-kt"]


def med(xs, fmt="{:,.0f}"):
    xs = [x for x in xs if x is not None]
    if not xs:
        return "–"
    return f"{fmt.format(statistics.median(xs))} [{fmt.format(min(xs))}–{fmt.format(max(xs))}]"


out = [f"## U: in-kernel trigger vs agent trigger, CPU overload + agent stopped (reps={max(r['rep'] for r in runs) + 1})", "",
       "T0 = overload start and agent SIGSTOP. trigger/freeze = seconds after T0. before/onset = events kept in [T0-1s, T0) / [T0, T0+1s) "
       "in the pre window (onset also in post). false fires = incidents in the 6 s of switch load before the fault.", "",
       "| condition | stall s | n | trigger after T0 s | freeze after T0 s | pre: before 1 s | pre: onset 1 s | post: onset 1 s | pre history s | false fires | verify |",
       "|---|---|---|---|---|---|---|---|---|---|---|"]
for stall in sorted({r["stall_s"] for r in runs}):
    for c in COND:
        rs = [r for r in runs if r["condition"] == c and r["stall_s"] == stall and not r.get("error")]
        err = [r for r in runs if r["condition"] == c and r["stall_s"] == stall and r.get("error")]
        if not rs and not err:
            continue
        out.append("| " + " | ".join([
            c, str(stall), f"{len(rs)}" + (f" (+{len(err)} error)" if err else ""),
            med([r["trigger_after_t0_s"] for r in rs], "{:.2f}"),
            med([r["freeze_after_t0_s"] for r in rs], "{:.2f}"),
            med([r["pre_before_1s"] for r in rs]), med([r["pre_onset_1s"] for r in rs]), med([r["post_onset_1s"] for r in rs]),
            med([r["pre_seconds"] for r in rs], "{:.2f}"),
            str(sum(r.get("incidents_before_fault") or 0 for r in rs)),
            f"{sum(1 for r in rs if r.get('verify_ok'))}/{len(rs)}"]) + " |")
out += ["", "### trigger records (rep 0)", ""]
for r in runs:
    if r["rep"] == 0 and not r.get("error"):
        tr = r["trigger"]
        out.append(f"- {r['condition']} stall {r['stall_s']}: {tr['type']} signal={tr['signal']} observed={tr['observed']:.0f} µs — {tr.get('note') or ''}")
errs = [r for r in runs if r.get("error")]
if errs:
    out += ["", "### errors", ""] + [f"- {r['condition']} stall {r['stall_s']} rep {r['rep']}: {r['error']}" for r in errs]
open(os.path.join(D, "summary.md"), "w", encoding="utf-8", newline="\n").write("\n".join(out) + "\n")
print("\n".join(out))
