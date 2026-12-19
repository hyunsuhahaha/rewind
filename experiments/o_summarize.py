#!/usr/bin/env python3
"""Tables for experiment O: median [min-max] per (policy, scenario, mode).
usage: o_summarize.py RESULTS_DIR   (holds default/results.jsonl, heavy/results.jsonl)"""
import json
import os
import statistics
import sys

root = sys.argv[1]
COLS = [("agent_disk_write_mb_in_fault", "관측자 디스크 쓰기, 장애 중 (MB)"),
        ("agent_write_syscalls_in_fault", "관측자 write syscall, 장애 중"),
        ("agent_cpu_s_in_fault", "관측자 CPU, 장애 중 (s)"),
        ("probe_p99_ms", "앱 프로브 p99 (ms)"),
        ("probe_max_ms", "앱 프로브 max (ms)"),
        ("seal_held_seconds", "보관 시간 (s)"),
        ("persist_seconds", "persist/seal 시간 (s)"),
        ("bundle_bytes", "산출물 (MB)")]
ORDER = ["off", "write", "raw", "auto"]


def fmt(v, k):
    if k == "bundle_bytes":
        v = [x / 2**20 for x in v]
    if not v:
        return "—"
    m = statistics.median(v)
    nd = 0 if k == "agent_write_syscalls_in_fault" else 2
    if len(v) == 1 or min(v) == max(v):
        return f"{m:.{nd}f}"
    return f"{m:.{nd}f} [{min(v):.{nd}f}–{max(v):.{nd}f}]"


for pol in ("default", "heavy"):
    p = os.path.join(root, pol, "results.jsonl")
    if not os.path.exists(p):
        continue
    rows = [json.loads(l) for l in open(p) if l.strip()]
    for scen in ("disk", "cpu"):
        sel = [r for r in rows if r["scenario"] == scen]
        if not sel:
            continue
        print(f"\n### policy={pol}, fault={scen}\n")
        print("| 방식 | n | " + " | ".join(c[1] for c in COLS) + " | 검증 통과 | 선택된 seal |")
        print("|---|---|" + "---|" * len(COLS) + "---|---|")
        for mode in ORDER:
            rs = [r for r in sel if r["mode"] == mode]
            if not rs:
                continue
            cells = [fmt([r[k] for r in rs if k in r and r[k] is not None], k) for k, _ in COLS]
            ver = "—" if mode == "off" else f"{sum(1 for r in rs if r.get('bundle_verified'))}/{len(rs)}"
            chosen = ", ".join(sorted({r.get("seal_mode", "") for r in rs} - {""})) or "—"
            print(f"| {mode} | {len(rs)} | " + " | ".join(cells) + f" | {ver} | {chosen} |")
