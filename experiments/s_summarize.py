#!/usr/bin/env python3
"""Summarise experiment S, kernel history ring (results/s_kring): median [min-max].
The raw files were recorded under the working name "M": runs.jsonl exp M1/M2 =
S1/S2, ab.jsonl exp M3 / M4-padded / M5-object = S3 / S4 / S5."""
import json, os, statistics, sys
from collections import defaultdict

d = sys.argv[1] if len(sys.argv) > 1 else "results/s_kring"
runs = [json.loads(l) for l in open(os.path.join(d, "runs.jsonl"))]
ab_path = os.path.join(d, "ab.jsonl")
ab = [json.loads(l) for l in open(ab_path)] if os.path.exists(ab_path) else []


def mm(xs, fmt="{:.3f}"):
    xs = [x for x in xs if x is not None]
    if not xs:
        return "–"
    return f"{fmt.format(statistics.median(xs))} [{fmt.format(min(xs))}–{fmt.format(max(xs))}]"


s1 = defaultdict(list)
for r in runs:
    if r["exp"] in ("M1", "S1"):
        s1[r["condition"]].append(r)
base = statistics.median([r["bogo_ops_s"] for r in s1["none"]]) if s1["none"] else None

print("## S1 overhead (n per condition:", {k: len(v) for k, v in s1.items()}, ")\n")
print("| condition | switch ops/s | vs no agent | agent CPU cores | BPF CPU cores | BPF ns/run | seen/s | kept/s | user-space received |")
print("|---|---|---|---|---|---|---|---|---|")
for c in ["none", "user-sampled", "kernel-sampled", "kernel-full"]:
    rs = s1.get(c, [])
    if not rs:
        continue
    ops = [r["bogo_ops_s"] for r in rs]
    if c == "none":
        print(f"| {c} | {mm(ops, '{:,.0f}')} | | | | | | | |")
        continue
    rel = mm([(o / base - 1) * 100 for o in ops], "{:+.1f}%") if base else ""
    print(f"| {c} | {mm(ops, '{:,.0f}')} | {rel} | {mm([r['agent_cpu_cores'] for r in rs])} | {mm([r['bpf_cpu_cores'] for r in rs])} | "
          f"{mm([r['bpf_ns_per_run'] for r in rs], '{:.0f}')} | {mm([r['seen'] / r['wall_s'] for r in rs], '{:,.0f}')} | "
          f"{mm([r['kept'] / r['wall_s'] for r in rs], '{:,.0f}')} | {mm([r['received'] for r in rs], '{:,.0f}')} |")

print("\n## S1 freeze (manual trigger under load)\n")
print("| condition | pre s | post s | events | end | pre records | swap wait µs | pre copy ms | post copy ms | late dropped | incomplete | post record | verify |")
print("|---|---|---|---|---|---|---|---|---|---|---|---|---|")
for c in ["user-sampled", "kernel-sampled", "kernel-full"]:
    rs = s1.get(c, [])
    if not rs:
        continue
    inc = [r["incident"] for r in rs]
    kr = [i.get("kernel_ring") for i in inc]
    has = all(kr)
    g = lambda f: [f(k) for k in kr] if has else []
    print(f"| {c} | {mm([i['pre_seconds'] for i in inc], '{:.2f}')} | {mm([i['post_seconds'] for i in inc], '{:.2f}')} | "
          f"{mm([i['events'] for i in inc], '{:,.0f}')} | {','.join(sorted(set(i['end_reason'] for i in inc)))} | "
          f"{mm(g(lambda k: k['pre']['records']), '{:,.0f}')} | {mm(g(lambda k: k['pre']['wait_ns'] / 1e3), '{:.0f}')} | "
          f"{mm(g(lambda k: k['pre']['read_ns'] / 1e6), '{:.1f}')} | {mm(g(lambda k: k['post']['read_ns'] / 1e6), '{:.1f}')} | "
          f"{mm(g(lambda k: k['pre']['late_dropped'] + k['post']['late_dropped']), '{:.0f}')} | "
          f"{mm(g(lambda k: k['pre']['incomplete'] + k['post']['incomplete']), '{:.0f}')} | "
          f"{','.join(sorted(set(k['post_record'] for k in kr))) if has else '–'} | {sum(r['verify_ok'] for r in rs)}/{len(rs)} |")

s2 = defaultdict(list)
for r in runs:
    if r["exp"] in ("M2", "S2") and r.get("last"):
        s2[r["kernel_mb"]].append(r)
print("\n## S2 retention, kernel-full under the same load\n")
print("| kernel_mb / bank | kernel memory MiB (both banks) | records/CPU | seen/s | held s (shortest CPU) | held s (longest CPU) | capacity ÷ seen/s (all CPUs) |")
print("|---|---|---|---|---|---|---|")
for mb in sorted(s2):
    last = [r["last"] for r in s2[mb]]  # last sample under load: the ring has wrapped by then
    calc = [l["capacity"] / max(1, l["seen_per_s"]) for l in last]
    print(f"| {mb} | {mm([l['kernel_bytes'] / 2**20 for l in last], '{:.0f}')} | {mm([l['slots_per_cpu'] for l in last], '{:,.0f}')} | "
          f"{mm([l['seen_per_s'] for l in last], '{:,.0f}')} | {mm([l['min_retained_s'] for l in last])} | {mm([l['max_retained_s'] for l in last])} | {mm(calc)} |")

for exps, title in ((("M3", "S3"), "S3 alternating A/B (load only, 15 s, order alternated per pair)"),
                    (("M4-padded", "S4"), "S4 alternating A/B after padding kr_heads to a cache line"),
                    (("M5-object", "S5"), "S5 ring object vs plain object, both user store")):
    rs = [r for r in ab if r["exp"] in exps]
    if not rs:
        continue
    by = defaultdict(list)
    for r in rs:
        by[r["condition"]].append(r)
    print(f"\n## {title}\n")
    print("| condition | n | switch ops/s | BPF CPU cores | BPF ns/run | agent CPU cores |")
    print("|---|---|---|---|---|---|")
    for c, v in by.items():
        print(f"| {c} | {len(v)} | {mm([r['bogo_ops_s'] for r in v], '{:,.0f}')} | {mm([r['bpf_cpu_cores'] for r in v])} | "
              f"{mm([r['bpf_ns_per_run'] for r in v], '{:.0f}')} | {mm([r['agent_cpu_cores'] for r in v])} |")
    pairs = defaultdict(dict)
    for r in rs:
        pairs[r["pair"]][r["condition"]] = r["bogo_ops_s"]
    print("\nper pair switch ops/s:", {k: {c: round(x) for c, x in v.items()} for k, v in sorted(pairs.items())})
