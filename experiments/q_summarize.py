#!/usr/bin/env python3
"""Summarize experiment Q (trace join) into results/q_trace_join/summary.md.

usage: q_summarize.py RESULTS_DIR   (holds join/results.jsonl and overhead/results.jsonl)
"""
import json
import os
import statistics
import sys

root = sys.argv[1]


def load(p):
    return [json.loads(l) for l in open(p, encoding="utf-8") if l.strip()]


def med(v):
    v = [x for x in v if x is not None]
    return statistics.median(v) if v else None


def rng(v, fmt="{:.2f}"):
    v = [x for x in v if x is not None]
    if not v:
        return "-"
    return f"{fmt.format(statistics.median(v))} ({fmt.format(min(v))}~{fmt.format(max(v))})"


out = ["# Experiment Q: trace join results", ""]
join = load(os.path.join(root, "join", "results.jsonl"))
out += ["## Q1: kernel waits joined to spans (median, range over reps)", "",
        "| features | fault | precision | runs | triggered | verify | trigger after fault (s) | CPU wait found | CPU wait misattributed | I/O wait found | I/O wait misattributed | slow spans | cause named | named & correct | baseline spans blamed |",
        "|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"]
FEATS = ("base", "waits", "ring")
for feats in FEATS:
  for fault in ("cpu", "disk"):
    for prec in ("thread", "process"):
        rs = [r for r in join if r["fault"] == fault and r["precision"] == prec and r.get("feats", "base") == feats]
        if not rs:
            continue
        trig = sum(r.get("triggered", False) for r in rs)
        ver = sum(r.get("verify_ok") is True for r in rs)
        out.append(f"| {feats} | {fault} | {prec} | {len(rs)} | {trig}/{len(rs)} | {ver}/{trig} | {rng([r.get('trigger_after_fault_s') for r in rs], '{:.1f}')} | "
                   f"{rng([r.get('cpu_coverage') for r in rs])} | {rng([r.get('cpu_excess_share') for r in rs])} | {rng([r.get('block_coverage') for r in rs])} | {rng([r.get('io_excess_share') for r in rs])} | "
                   f"{rng([r.get('fault_slow') for r in rs], '{:.0f}')} | {rng([r.get('fault_named') for r in rs])} | {rng([r.get('fault_named_correct') for r in rs])} | "
                   f"{rng([r.get('baseline_attributed') for r in rs], '{:.4f}')} |")
out += ["", "Confusion (truth -> REWIND) of slow spans in the fault phase, summed over reps:", ""]
for feats in FEATS:
  for fault in ("cpu", "disk"):
    for prec in ("thread", "process"):
        tot = {}
        for r in join:
            if r["fault"] == fault and r["precision"] == prec and r.get("feats", "base") == feats:
                for k, v in (r.get("fault_confusion") or {}).items():
                    tot[k] = tot.get(k, 0) + v
        if tot:
            out.append(f"- {feats} / {fault} / {prec}: " + ", ".join(f"{k} {v}" for k, v in sorted(tot.items(), key=lambda x: -x[1])))
ov_p = os.path.join(root, "overhead", "results.jsonl")
if os.path.exists(ov_p):
    ov = load(ov_p)
    out += ["", "## Q2: flag cost and runtime toggle (median, range over reps)", "",
            "| condition | runs | spans/s offered | agent CPU % | BPF kernel CPU % | agent RSS MB | spans held | events received by agent | receiver |", "|---|---|---|---|---|---|---|---|---|"]
    for c in ("off", "ingest", "trigger", "waits", "ringnd", "ring"):
        rs = [r for r in ov if r["cond"] == c]
        if rs:
            codes = {}
            for r in rs:
                for k, v in r["export_status"].items():
                    codes[k] = codes.get(k, 0) + v
            out.append(f"| {c} | {len(rs)} | {rng([r['spans_per_s'] for r in rs], '{:.0f}')} | {rng([r['agent_cpu_pct'] for r in rs])} | {rng([r.get('bpf_cpu_pct') for r in rs])} | "
                       f"{rng([r['rss_kb'] / 1024 for r in rs], '{:.1f}')} | {rng([r['spans_held'] for r in rs], '{:.0f}')} | "
                       f"{rng([(r.get('kernel') or {}).get('events_received') for r in rs], '{:.0f}')} | {codes} |")
    out += ["", "Runtime toggle (PATCH /api/control while running):", ""]
    for r in ov:
        if r["toggle"]:
            out.append(f"- rep {r['rep']}: " + json.dumps(r["toggle"]))
open(os.path.join(root, "summary.md"), "w", encoding="utf-8").write("\n".join(out) + "\n")
print("\n".join(out))
