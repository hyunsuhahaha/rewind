#!/usr/bin/env python3
"""Summarise experiment T (results/t_fault/runs.jsonl) into summary.md.
python3 experiments/t_summarize.py [results/t_fault]"""
import json, os, statistics, sys

D = sys.argv[1] if len(sys.argv) > 1 else "results/t_fault"
runs = [json.loads(l) for l in open(os.path.join(D, "runs.jsonl"), encoding="utf-8")]
COND = ["user-sampled", "kernel-sampled", "user-full", "kernel-full"]
FAULT = ["none", "stall5", "stall30", "throttle10"]


def med(xs, fmt="{:,.0f}"):
    xs = [x for x in xs if x is not None]
    if not xs:
        return "–"
    return f"{fmt.format(statistics.median(xs))} [{fmt.format(min(xs))}–{fmt.format(max(xs))}]"


def per_second(r):
    """1 s counts from the fault start (bins start 5 s before it) up to the freeze"""
    b = r["bins_100ms_from_t0_minus_5s"][50:]
    return [sum(b[i:i + 10]) for i in range(0, len(b), 10)]


def empty_seconds(r):
    if r["fault"] == "none":
        return None
    s = per_second(r)
    full = s[:-1] if len(s) > 1 else s  # the last bin is partial (ends at the freeze)
    return sum(1 for x in full if x == 0)


out = [f"## T: history kept when the agent is impaired (n per cell: reps={max(r['rep'] for r in runs) + 1})", "",
       "ref = rate measured by the agent before the fault (sampled: kept ev/s, full: all measured ev/s). "
       "onset = events kept in the first 1 s after the fault started; last = events in the 1 s before the freeze; "
       "empty = whole seconds between fault start and freeze with no event kept.", "",
       "| condition | fault | n | ref ev/s | governor before→after | onset 1 s | onset ÷ ref | last 1 s | last ÷ ref | empty s | history kept s | newest gap ms | trigger→freeze s | kernel lost | verify |",
       "|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"]
for f in FAULT:
    for c in COND:
        rs = [r for r in runs if r["condition"] == c and r["fault"] == f and not r.get("error")]
        err = [r for r in runs if r["condition"] == c and r["fault"] == f and r.get("error")]
        if not rs and not err:
            continue
        ref = [r["ref_rate"] for r in rs]
        gov = sorted({f"{r['before']['governor_level']}→{r.get('after_governor_level')}" for r in rs})
        lost = [sum((r.get("kernel_lost") or {}).values()) for r in rs]
        out.append("| " + " | ".join([
            c, f, f"{len(rs)}" + (f" (+{len(err)} error)" if err else ""), med(ref), ", ".join(gov),
            med([r["n_onset_1s"] for r in rs]) if f != "none" else "–",
            med([r["n_onset_1s"] / r["ref_rate"] for r in rs if r["ref_rate"]], "{:.3f}") if f != "none" else "–",
            med([r["n_last_1s"] for r in rs]),
            med([r["n_last_1s"] / r["ref_rate"] for r in rs if r["ref_rate"]], "{:.3f}"),
            med([empty_seconds(r) for r in rs]),
            med([r["oldest_s"] for r in rs], "{:.2f}"),
            med([r["newest_gap_s"] * 1e3 for r in rs if r["newest_gap_s"] is not None], "{:.1f}"),
            med([r["trigger_to_freeze_s"] for r in rs], "{:.3f}"),
            med(lost),
            f"{sum(1 for r in rs if r.get('verify_ok'))}/{len(rs)}"]) + " |")
out += ["", "### per-second events kept from the fault start to the freeze (rep 0)", ""]
for f in FAULT[1:]:
    for c in COND:
        r = next((r for r in runs if r["condition"] == c and r["fault"] == f and r["rep"] == 0 and not r.get("error")), None)
        if r:
            out.append(f"- {c} {f}: {per_second(r)}")
errs = [r for r in runs if r.get("error")]
if errs:
    out += ["", "### errors", ""] + [f"- {r['condition']} {r['fault']} rep {r['rep']}: {r['error']}" for r in errs]
open(os.path.join(D, "summary.md"), "w", encoding="utf-8", newline="\n").write("\n".join(out) + "\n")
print("\n".join(out))
